package repositories_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"marketlens-go-backend/internal/models"
	"marketlens-go-backend/internal/repositories"
)

// These tests need a real Postgres, because the advisory lock that serializes
// "add a role" and "record a suggestion for it" does not exist in SQLite, which
// the other tests use. They are skipped unless MARKETLENS_TEST_POSTGRES_DSN is
// set, for example:
//
//	docker run --rm -d --name mltest-pg -e POSTGRES_PASSWORD=test -p 55432:5432 postgres:16-alpine
//	MARKETLENS_TEST_POSTGRES_DSN='postgres://postgres:test@localhost:55432/postgres?sslmode=disable' \
//	  go test ./internal/repositories/ -run Postgres -v
//
// Everything is created in a schema of its own, dropped afterwards, so the
// database may be shared, but point it at a throwaway one anyway.

// openIsolatedPostgres returns a connection whose search_path is a fresh
// schema holding the tables these tests use, and the raw pool.
func openIsolatedPostgres(t *testing.T) (*gorm.DB, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("MARKETLENS_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set MARKETLENS_TEST_POSTGRES_DSN to run the tests that need a real Postgres")
	}

	schema := fmt.Sprintf("mltest_%d", time.Now().UnixNano())
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("opening postgres: %v", err)
	}
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatalf("creating schema: %v", err)
	}
	t.Cleanup(func() {
		admin.Exec("DROP SCHEMA " + schema + " CASCADE")
		admin.Close()
	})

	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parsing dsn: %v", err)
	}
	cfg.RuntimeParams["search_path"] = schema
	pool := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { pool.Close() })

	db, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("opening gorm: %v", err)
	}
	if err := db.AutoMigrate(
		&models.MajorGroup{}, &models.SubMajorGroup{}, &models.MinorGroup{}, &models.UnitGroup{},
		&models.OccupationGroup{}, &models.OccupationSuggestion{},
	); err != nil {
		t.Fatalf("migrating: %v", err)
	}
	// The index exactly as in sql/schema.sql.
	if err := db.Exec(`CREATE UNIQUE INDEX uq_occupation_suggestion_name ON occupation_suggestion (lower(btrim(name)))`).Error; err != nil {
		t.Fatalf("creating index: %v", err)
	}
	return db, pool
}

// holdRoleLock takes the advisory lock a role's name maps to, from a
// connection of the test's own, and returns the function that releases it.
// key must be the normalized name (lower case, single spaces).
func holdRoleLock(t *testing.T, pool *sql.DB, key string) (release func()) {
	t.Helper()
	ctx := context.Background()
	conn, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock(hashtextextended($1, 0))", key); err != nil {
		t.Fatalf("taking the lock: %v", err)
	}
	return func() {
		conn.ExecContext(ctx, "SELECT pg_advisory_unlock(hashtextextended($1, 0))", key)
		conn.Close()
	}
}

// finishesWithin reports whether done is closed within d.
func finishesWithin(done <-chan struct{}, d time.Duration) bool {
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

func TestPostgres_RoleLockSerializesSuggestionAndApproval(t *testing.T) {
	ctx := context.Background()

	// Each operation, for a role called name, as a function to run in the background.
	ops := map[string]func(store *repositories.Store, unitID uint, name string) error{
		"recording a suggestion": func(store *repositories.Store, unitID uint, name string) error {
			_, err := store.UpsertOccupationSuggestion(ctx, name, unitID)
			return err
		},
		"adding the occupation group": func(store *repositories.Store, unitID uint, name string) error {
			return store.CreateOccupationGroupWithSuggestion(ctx, &models.OccupationGroup{UnitGroupID: unitID, Name: name, Code: "1"}, nil)
		},
	}

	for opName, op := range ops {
		t.Run(opName+" waits while the role's lock is held, whatever the spelling", func(t *testing.T) {
			db, pool := openIsolatedPostgres(t)
			store := repositories.NewStore(db)
			unitID := seedUnitGroup(t, db)
			release := holdRoleLock(t, pool, "prompt engineer")
			released := false
			defer func() {
				if !released {
					release()
				}
			}()

			done := make(chan struct{})
			var opErr error
			go func() {
				defer close(done)
				opErr = op(store, unitID, "  Prompt   ENGINEER ")
			}()

			if finishesWithin(done, 500*time.Millisecond) {
				t.Fatal("finished while another session held the role's lock: it does not take the lock")
			}
			release()
			released = true
			if !finishesWithin(done, 10*time.Second) {
				t.Fatal("still blocked after the lock was released")
			}
			if opErr != nil {
				t.Errorf("error = %v", opErr)
			}
		})

		t.Run(opName+" is not held up by the lock of a different role", func(t *testing.T) {
			db, pool := openIsolatedPostgres(t)
			store := repositories.NewStore(db)
			unitID := seedUnitGroup(t, db)
			release := holdRoleLock(t, pool, "some other role")
			defer release()

			done := make(chan struct{})
			var opErr error
			go func() {
				defer close(done)
				opErr = op(store, unitID, "Prompt Engineer")
			}()

			if !finishesWithin(done, 10*time.Second) {
				t.Fatal("blocked by the lock of an unrelated role")
			}
			if opErr != nil {
				t.Errorf("error = %v", opErr)
			}
		})
	}
}

// Approving a suggestion while a crawler records the same role must never leave
// the role both added and pending.
func TestPostgres_ApprovalAndSuggestionNeverLeaveAStaleSuggestion(t *testing.T) {
	ctx := context.Background()
	db, _ := openIsolatedPostgres(t)
	store := repositories.NewStore(db)
	unitID := seedUnitGroup(t, db)

	const rounds = 100
	for i := 0; i < rounds; i++ {
		name := fmt.Sprintf("Role %d", i)
		suggestionID := seedSuggestion(t, db, name)

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			group := models.OccupationGroup{UnitGroupID: unitID, Name: name, Code: fmt.Sprintf("C%d", i)}
			if err := store.CreateOccupationGroupWithSuggestion(ctx, &group, &suggestionID); err != nil {
				t.Errorf("round %d: approving: %v", i, err)
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			if _, err := store.UpsertOccupationSuggestion(ctx, name, unitID); err != nil {
				t.Errorf("round %d: suggesting: %v", i, err)
			}
		}()
		close(start)
		wg.Wait()

		var groups, pending int64
		db.Model(&models.OccupationGroup{}).Where("name = ?", name).Count(&groups)
		db.Model(&models.OccupationSuggestion{}).Where("name = ?", name).Count(&pending)
		if groups != 1 {
			t.Fatalf("round %d: %d groups named %q, want 1", i, groups, name)
		}
		if pending != 0 {
			t.Fatalf("round %d: %q was added as a group but is still pending as a suggestion", i, name)
		}
	}
}

func TestPostgres_UpsertAndDuplicateCheckOnRealIndex(t *testing.T) {
	ctx := context.Background()
	db, _ := openIsolatedPostgres(t)
	store := repositories.NewStore(db)
	unitID := seedUnitGroup(t, db)

	created, err := store.UpsertOccupationSuggestion(ctx, "Prompt Engineer", unitID)
	if err != nil || !created {
		t.Fatalf("first upsert = (%v, %v), want (true, nil)", created, err)
	}
	// The same role, cased and padded differently: the lower(btrim(name)) index must refuse it.
	created, err = store.UpsertOccupationSuggestion(ctx, "  prompt engineer ", unitID)
	if err != nil || created {
		t.Errorf("second upsert = (%v, %v), want (false, nil)", created, err)
	}
	var n int64
	db.Model(&models.OccupationSuggestion{}).Count(&n)
	if n != 1 {
		t.Errorf("suggestion rows = %d, want 1", n)
	}

	if err := db.Create(&models.OccupationGroup{UnitGroupID: unitID, Name: "Data  Steward", Code: "1"}).Error; err != nil {
		t.Fatal(err)
	}
	created, err = store.UpsertOccupationSuggestion(ctx, "data steward", unitID)
	if err != nil || created {
		t.Errorf("upsert of an existing group's role = (%v, %v), want (false, nil)", created, err)
	}
}

// Two admins approving the same role at once (the occupation_group table has no
// unique constraint on the name) must produce exactly one group, and the loser
// must be told it is a duplicate.
func TestPostgres_ConcurrentApprovalsOfTheSameRoleCreateOneGroup(t *testing.T) {
	ctx := context.Background()
	db, _ := openIsolatedPostgres(t)
	store := repositories.NewStore(db)
	unitID := seedUnitGroup(t, db)

	const rounds = 50
	for i := 0; i < rounds; i++ {
		name := fmt.Sprintf("Role %d", i)
		suggestionID := seedSuggestion(t, db, name)
		// Different spellings of one role, as two admins might type it.
		names := []string{name, "  " + strings.ToUpper(name) + " "}

		start := make(chan struct{})
		errs := make([]error, len(names))
		var wg sync.WaitGroup
		for j, n := range names {
			wg.Add(1)
			go func(j int, n string) {
				defer wg.Done()
				<-start
				group := models.OccupationGroup{UnitGroupID: unitID, Name: n, Code: fmt.Sprintf("C%d-%d", i, j)}
				errs[j] = store.CreateOccupationGroupWithSuggestion(ctx, &group, &suggestionID)
			}(j, n)
		}
		close(start)
		wg.Wait()

		var ok, dup int
		for _, err := range errs {
			switch {
			case err == nil:
				ok++
			case errors.Is(err, repositories.ErrDuplicateOccupationGroup):
				dup++
			default:
				t.Fatalf("round %d: unexpected error: %v", i, err)
			}
		}
		var groups int64
		db.Model(&models.OccupationGroup{}).Where("lower(btrim(name)) = lower(?)", name).Count(&groups)
		if ok != 1 || dup != 1 || groups != 1 {
			t.Fatalf("round %d: %d succeeded, %d duplicate, %d groups named %q; want 1, 1, 1", i, ok, dup, groups, name)
		}
	}
}
