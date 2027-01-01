package repositories_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"marketlens-go-backend/internal/models"
	"marketlens-go-backend/internal/repositories"
	"marketlens-go-backend/internal/testutil"
)

// seedUnitGroup creates a major -> sub-major -> minor -> unit group chain and
// returns the unit group's id.
func seedUnitGroup(t *testing.T, db *gorm.DB) uint {
	t.Helper()
	major := models.MajorGroup{Name: "Professionals", Code: "2"}
	if err := db.Create(&major).Error; err != nil {
		t.Fatalf("creating major group: %v", err)
	}
	sub := models.SubMajorGroup{MajorGroupID: major.ID, Name: "ICT Professionals", Code: "25"}
	if err := db.Create(&sub).Error; err != nil {
		t.Fatalf("creating sub-major group: %v", err)
	}
	minor := models.MinorGroup{SubMajorGroupID: sub.ID, Name: "Software Developers", Code: "251"}
	if err := db.Create(&minor).Error; err != nil {
		t.Fatalf("creating minor group: %v", err)
	}
	unit := models.UnitGroup{MinorGroupID: minor.ID, Name: "Software Developers", Code: "2512"}
	if err := db.Create(&unit).Error; err != nil {
		t.Fatalf("creating unit group: %v", err)
	}
	return unit.ID
}

func seedSuggestion(t *testing.T, db *gorm.DB, name string) uint {
	t.Helper()
	s := models.OccupationSuggestion{Name: name}
	if err := db.Create(&s).Error; err != nil {
		t.Fatalf("creating suggestion %q: %v", name, err)
	}
	return s.ID
}

func countSuggestions(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	if err := db.Model(&models.OccupationSuggestion{}).Count(&n).Error; err != nil {
		t.Fatalf("counting suggestions: %v", err)
	}
	return n
}

func countOccupationGroups(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	if err := db.Model(&models.OccupationGroup{}).Count(&n).Error; err != nil {
		t.Fatalf("counting occupation groups: %v", err)
	}
	return n
}

func TestUpsertOccupationSuggestion(t *testing.T) {
	ctx := context.Background()

	t.Run("inserts a new role", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)

		created, err := store.UpsertOccupationSuggestion(ctx, "Prompt Engineer", 0)
		if err != nil {
			t.Fatalf("UpsertOccupationSuggestion() error = %v", err)
		}
		if !created {
			t.Error("created = false, want true for a new role")
		}
		if got := countSuggestions(t, db); got != 1 {
			t.Errorf("suggestion rows = %d, want 1", got)
		}
	})

	t.Run("same name again is not an error and adds no row", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		if _, err := store.UpsertOccupationSuggestion(ctx, "Prompt Engineer", 0); err != nil {
			t.Fatal(err)
		}

		created, err := store.UpsertOccupationSuggestion(ctx, "Prompt Engineer", 0)
		if err != nil {
			t.Fatalf("second UpsertOccupationSuggestion() error = %v", err)
		}
		if created {
			t.Error("created = true, want false for a repeated role")
		}
		if got := countSuggestions(t, db); got != 1 {
			t.Errorf("suggestion rows = %d, want 1", got)
		}
	})

	t.Run("ignores case and surrounding whitespace", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		if _, err := store.UpsertOccupationSuggestion(ctx, "Prompt Engineer", 0); err != nil {
			t.Fatal(err)
		}

		for _, variant := range []string{"prompt engineer", "  PROMPT ENGINEER  ", "\tPrompt Engineer\n"} {
			created, err := store.UpsertOccupationSuggestion(ctx, variant, 0)
			if err != nil {
				t.Fatalf("UpsertOccupationSuggestion(%q) error = %v", variant, err)
			}
			if created {
				t.Errorf("UpsertOccupationSuggestion(%q) created a duplicate row", variant)
			}
		}
		if got := countSuggestions(t, db); got != 1 {
			t.Errorf("suggestion rows = %d, want 1", got)
		}
	})

	t.Run("keeps the first spelling, trimmed", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		if _, err := store.UpsertOccupationSuggestion(ctx, "  Prompt Engineer ", 0); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertOccupationSuggestion(ctx, "PROMPT ENGINEER", 0); err != nil {
			t.Fatal(err)
		}

		var got models.OccupationSuggestion
		if err := db.First(&got).Error; err != nil {
			t.Fatal(err)
		}
		if got.Name != "Prompt Engineer" {
			t.Errorf("stored name = %q, want %q", got.Name, "Prompt Engineer")
		}
	})

	t.Run("different roles are separate rows", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		for _, name := range []string{"Prompt Engineer", "Data Steward"} {
			created, err := store.UpsertOccupationSuggestion(ctx, name, 0)
			if err != nil || !created {
				t.Fatalf("UpsertOccupationSuggestion(%q) = (%v, %v), want (true, nil)", name, created, err)
			}
		}
		if got := countSuggestions(t, db); got != 2 {
			t.Errorf("suggestion rows = %d, want 2", got)
		}
	})

	t.Run("a role that already has a group in the unit group is not suggested", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		unitID := seedUnitGroup(t, db)
		if err := db.Create(&models.OccupationGroup{UnitGroupID: unitID, Name: "Prompt  Engineer", Code: "1"}).Error; err != nil {
			t.Fatal(err)
		}

		// Same role, however it is cased or spaced.
		for _, name := range []string{"Prompt Engineer", "prompt engineer", "  PROMPT   ENGINEER "} {
			created, err := store.UpsertOccupationSuggestion(ctx, name, unitID)
			if err != nil {
				t.Fatalf("UpsertOccupationSuggestion(%q) error = %v", name, err)
			}
			if created {
				t.Errorf("UpsertOccupationSuggestion(%q) created a suggestion for an existing group", name)
			}
		}
		if got := countSuggestions(t, db); got != 0 {
			t.Errorf("suggestion rows = %d, want 0", got)
		}
	})

	t.Run("the same name under another unit group does not block the suggestion", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		unitID := seedUnitGroup(t, db)
		other := models.UnitGroup{MinorGroupID: 1, Name: "Other Unit", Code: "2513"}
		if err := db.Create(&other).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&models.OccupationGroup{UnitGroupID: other.ID, Name: "Prompt Engineer", Code: "1"}).Error; err != nil {
			t.Fatal(err)
		}

		// No fit under unitID is a real gap even though another unit group has the name.
		created, err := store.UpsertOccupationSuggestion(ctx, "Prompt Engineer", unitID)
		if err != nil || !created {
			t.Errorf("UpsertOccupationSuggestion() = (%v, %v), want (true, nil)", created, err)
		}
	})

	t.Run("a deleted group with the same name does not block the suggestion", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		unitID := seedUnitGroup(t, db)
		old := models.OccupationGroup{UnitGroupID: unitID, Name: "Prompt Engineer", Code: "1"}
		if err := db.Create(&old).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Delete(&old).Error; err != nil {
			t.Fatal(err)
		}

		created, err := store.UpsertOccupationSuggestion(ctx, "Prompt Engineer", unitID)
		if err != nil || !created {
			t.Errorf("UpsertOccupationSuggestion() = (%v, %v), want (true, nil)", created, err)
		}
	})

	t.Run("an unknown unit group has no groups to match, so the role is suggested", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		created, err := store.UpsertOccupationSuggestion(ctx, "Prompt Engineer", 999)
		if err != nil || !created {
			t.Errorf("UpsertOccupationSuggestion() = (%v, %v), want (true, nil)", created, err)
		}
	})

	t.Run("concurrent upserts of one role leave one row", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)

		var wg sync.WaitGroup
		var mu sync.Mutex
		createdCount := 0
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				created, err := store.UpsertOccupationSuggestion(ctx, "Prompt Engineer", 0)
				if err != nil {
					t.Errorf("UpsertOccupationSuggestion() error = %v", err)
					return
				}
				if created {
					mu.Lock()
					createdCount++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()

		if createdCount != 1 {
			t.Errorf("%d calls reported created, want exactly 1", createdCount)
		}
		if got := countSuggestions(t, db); got != 1 {
			t.Errorf("suggestion rows = %d, want 1", got)
		}
	})

	t.Run("a closed database is an error", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		sqlDB, _ := db.DB()
		sqlDB.Close()

		if _, err := store.UpsertOccupationSuggestion(ctx, "Prompt Engineer", 0); err == nil {
			t.Error("UpsertOccupationSuggestion() error = nil, want an error")
		}
	})
}

func TestListOccupationSuggestions(t *testing.T) {
	ctx := context.Background()

	t.Run("empty table gives an empty list", func(t *testing.T) {
		store := repositories.NewStore(testutil.SetupTestDB(t))
		got, err := store.ListOccupationSuggestions(ctx)
		if err != nil {
			t.Fatalf("ListOccupationSuggestions() error = %v", err)
		}
		if len(got) != 0 {
			t.Errorf("len = %d, want 0", len(got))
		}
	})

	t.Run("newest first", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		for i, name := range []string{"Oldest", "Middle", "Newest"} {
			s := models.OccupationSuggestion{Name: name, CreatedAt: base.Add(time.Duration(i) * time.Hour)}
			if err := db.Create(&s).Error; err != nil {
				t.Fatal(err)
			}
		}

		got, err := store.ListOccupationSuggestions(ctx)
		if err != nil {
			t.Fatalf("ListOccupationSuggestions() error = %v", err)
		}
		var names []string
		for _, s := range got {
			names = append(names, s.Name)
		}
		if want := "Newest,Middle,Oldest"; strings.Join(names, ",") != want {
			t.Errorf("order = %v, want %s", names, want)
		}
	})

	t.Run("equal timestamps fall back to newest id first", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		for _, name := range []string{"First", "Second"} {
			if err := db.Create(&models.OccupationSuggestion{Name: name, CreatedAt: at}).Error; err != nil {
				t.Fatal(err)
			}
		}

		got, err := store.ListOccupationSuggestions(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].Name != "Second" {
			t.Errorf("got %+v, want Second before First", got)
		}
	})

	t.Run("a closed database is an error", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		sqlDB, _ := db.DB()
		sqlDB.Close()

		if _, err := store.ListOccupationSuggestions(ctx); err == nil {
			t.Error("ListOccupationSuggestions() error = nil, want an error")
		}
	})
}

func TestDeleteOccupationSuggestion(t *testing.T) {
	ctx := context.Background()

	t.Run("deletes the row for real (no soft delete)", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		id := seedSuggestion(t, db, "Prompt Engineer")
		other := seedSuggestion(t, db, "Data Steward")

		if err := store.DeleteOccupationSuggestion(ctx, id); err != nil {
			t.Fatalf("DeleteOccupationSuggestion() error = %v", err)
		}

		var rows int64
		if err := db.Unscoped().Model(&models.OccupationSuggestion{}).Where("id = ?", id).Count(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if rows != 0 {
			t.Error("row still present after delete")
		}
		var kept int64
		db.Model(&models.OccupationSuggestion{}).Where("id = ?", other).Count(&kept)
		if kept != 1 {
			t.Error("another suggestion was deleted too")
		}
	})

	t.Run("a deleted role can be suggested again", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		id := seedSuggestion(t, db, "Prompt Engineer")
		if err := store.DeleteOccupationSuggestion(ctx, id); err != nil {
			t.Fatal(err)
		}

		created, err := store.UpsertOccupationSuggestion(ctx, "Prompt Engineer", 0)
		if err != nil || !created {
			t.Errorf("UpsertOccupationSuggestion() = (%v, %v), want (true, nil)", created, err)
		}
	})

	t.Run("unknown id is ErrRecordNotFound", func(t *testing.T) {
		store := repositories.NewStore(testutil.SetupTestDB(t))
		err := store.DeleteOccupationSuggestion(ctx, 999)
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Errorf("error = %v, want gorm.ErrRecordNotFound", err)
		}
	})

	t.Run("a closed database is an error", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		sqlDB, _ := db.DB()
		sqlDB.Close()

		err := store.DeleteOccupationSuggestion(ctx, 1)
		if err == nil || errors.Is(err, gorm.ErrRecordNotFound) {
			t.Errorf("error = %v, want a database error", err)
		}
	})
}

func TestCreateOccupationGroupWithSuggestion(t *testing.T) {
	ctx := context.Background()

	t.Run("creates the group and deletes the suggestion", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		unitID := seedUnitGroup(t, db)
		suggestionID := seedSuggestion(t, db, "Prompt Engineer")
		keep := seedSuggestion(t, db, "Data Steward")

		group := models.OccupationGroup{UnitGroupID: unitID, Name: "Prompt Engineer", Code: "2512.9"}
		if err := store.CreateOccupationGroupWithSuggestion(ctx, &group, &suggestionID); err != nil {
			t.Fatalf("CreateOccupationGroupWithSuggestion() error = %v", err)
		}

		if group.ID == 0 {
			t.Error("group.ID = 0, want the new id filled in")
		}
		if got := countOccupationGroups(t, db); got != 1 {
			t.Errorf("occupation groups = %d, want 1", got)
		}
		var remaining []models.OccupationSuggestion
		db.Find(&remaining)
		if len(remaining) != 1 || remaining[0].ID != keep {
			t.Errorf("remaining suggestions = %+v, want only the unrelated one", remaining)
		}
	})

	t.Run("without a suggestion id it only creates the group", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		unitID := seedUnitGroup(t, db)
		seedSuggestion(t, db, "Prompt Engineer")

		group := models.OccupationGroup{UnitGroupID: unitID, Name: "Prompt Engineer", Code: "2512.9"}
		if err := store.CreateOccupationGroupWithSuggestion(ctx, &group, nil); err != nil {
			t.Fatalf("CreateOccupationGroupWithSuggestion() error = %v", err)
		}
		if got := countOccupationGroups(t, db); got != 1 {
			t.Errorf("occupation groups = %d, want 1", got)
		}
		if got := countSuggestions(t, db); got != 1 {
			t.Errorf("suggestions = %d, want 1 (untouched)", got)
		}
	})

	t.Run("a suggestion that is already gone is not an error", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		unitID := seedUnitGroup(t, db)
		missing := uint(999)

		group := models.OccupationGroup{UnitGroupID: unitID, Name: "Prompt Engineer", Code: "2512.9"}
		if err := store.CreateOccupationGroupWithSuggestion(ctx, &group, &missing); err != nil {
			t.Fatalf("CreateOccupationGroupWithSuggestion() error = %v", err)
		}
		if got := countOccupationGroups(t, db); got != 1 {
			t.Errorf("occupation groups = %d, want 1", got)
		}
	})

	t.Run("duplicate name under the unit group writes nothing", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		unitID := seedUnitGroup(t, db)
		if err := db.Create(&models.OccupationGroup{UnitGroupID: unitID, Name: "Prompt Engineer", Code: "2512.1"}).Error; err != nil {
			t.Fatal(err)
		}
		suggestionID := seedSuggestion(t, db, "Prompt Engineer")

		// Same name, different case and spacing (also inside the name), different code.
		for _, name := range []string{"  prompt engineer ", "Prompt   Engineer"} {
			group := models.OccupationGroup{UnitGroupID: unitID, Name: name, Code: "2512.2"}
			err := store.CreateOccupationGroupWithSuggestion(ctx, &group, &suggestionID)
			if !errors.Is(err, repositories.ErrDuplicateOccupationGroup) {
				t.Fatalf("name %q: error = %v, want ErrDuplicateOccupationGroup", name, err)
			}
		}
		if got := countOccupationGroups(t, db); got != 1 {
			t.Errorf("occupation groups = %d, want 1", got)
		}
		if got := countSuggestions(t, db); got != 1 {
			t.Errorf("suggestions = %d, want 1 (the suggestion must survive)", got)
		}
	})

	t.Run("the same name under another unit group is allowed", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		unitID := seedUnitGroup(t, db)
		other := models.UnitGroup{MinorGroupID: 1, Name: "Other Unit", Code: "2513"}
		if err := db.Create(&other).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&models.OccupationGroup{UnitGroupID: unitID, Name: "Prompt Engineer", Code: "2512.1"}).Error; err != nil {
			t.Fatal(err)
		}

		group := models.OccupationGroup{UnitGroupID: other.ID, Name: "Prompt Engineer", Code: "2513.1"}
		if err := store.CreateOccupationGroupWithSuggestion(ctx, &group, nil); err != nil {
			t.Fatalf("CreateOccupationGroupWithSuggestion() error = %v", err)
		}
		if got := countOccupationGroups(t, db); got != 2 {
			t.Errorf("occupation groups = %d, want 2", got)
		}
	})

	t.Run("a soft-deleted group with the same name does not block", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		unitID := seedUnitGroup(t, db)
		old := models.OccupationGroup{UnitGroupID: unitID, Name: "Prompt Engineer", Code: "2512.1"}
		if err := db.Create(&old).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Delete(&old).Error; err != nil {
			t.Fatal(err)
		}

		group := models.OccupationGroup{UnitGroupID: unitID, Name: "Prompt Engineer", Code: "2512.1"}
		if err := store.CreateOccupationGroupWithSuggestion(ctx, &group, nil); err != nil {
			t.Fatalf("CreateOccupationGroupWithSuggestion() error = %v", err)
		}
	})

	t.Run("a failed insert keeps the suggestion", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		suggestionID := seedSuggestion(t, db, "Prompt Engineer")

		// No such unit group: the foreign key rejects the insert.
		group := models.OccupationGroup{UnitGroupID: 12345, Name: "Prompt Engineer", Code: "1"}
		err := store.CreateOccupationGroupWithSuggestion(ctx, &group, &suggestionID)

		if err == nil {
			t.Fatal("error = nil, want a foreign key error")
		}
		if errors.Is(err, repositories.ErrDuplicateOccupationGroup) {
			t.Fatalf("error = %v, want a database error, not a duplicate", err)
		}
		if got := countSuggestions(t, db); got != 1 {
			t.Errorf("suggestions = %d, want 1 (nothing may be deleted when the create fails)", got)
		}
		if got := countOccupationGroups(t, db); got != 0 {
			t.Errorf("occupation groups = %d, want 0", got)
		}
	})

	t.Run("a closed database is an error", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		sqlDB, _ := db.DB()
		sqlDB.Close()

		group := models.OccupationGroup{UnitGroupID: 1, Name: "X", Code: "1"}
		if err := store.CreateOccupationGroupWithSuggestion(ctx, &group, nil); err == nil {
			t.Error("error = nil, want an error")
		}
	})
}
