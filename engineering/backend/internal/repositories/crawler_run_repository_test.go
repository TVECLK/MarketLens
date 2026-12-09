package repositories_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"gorm.io/gorm"

	"marketlens-go-backend/internal/models"
	"marketlens-go-backend/internal/repositories"
	"marketlens-go-backend/internal/testutil"
)

const idleWindow = 3 * time.Hour

func loadRun(t *testing.T, db *gorm.DB, id uint) models.CrawlerRun {
	t.Helper()
	var run models.CrawlerRun
	if err := db.First(&run, id).Error; err != nil {
		t.Fatalf("load run %d: %v", id, err)
	}
	return run
}

// setLastActivity moves a session's last activity into the past.
func setLastActivity(t *testing.T, db *gorm.DB, id uint, ago time.Duration) {
	t.Helper()
	at := time.Now().Add(-ago)
	if err := db.Model(&models.CrawlerRun{}).Where("id = ?", id).Update("last_activity_at", &at).Error; err != nil {
		t.Fatalf("set last activity: %v", err)
	}
}

func TestCrawlerRunDefaults(t *testing.T) {
	db := testutil.SetupTestDB(t)
	id := seedCrawlerRun(t, db)

	run := loadRun(t, db, id)
	if run.Kind != models.CrawlerRunKindCrawler || run.CreatedBy != models.CreatedByCrawler {
		t.Errorf("kind = %q, created_by = %q; want %q and %q", run.Kind, run.CreatedBy, models.CrawlerRunKindCrawler, models.CreatedByCrawler)
	}
	if run.SourceID != nil || run.LastActivityAt != nil {
		t.Errorf("a crawler run must have no source and no last activity: %+v", run)
	}
}

func TestStore_CreateCrawlerRun_OnlyFailsCrawlerRuns(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	ctx := context.Background()

	src := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
	session, _, err := store.CreateManualUploadSession(ctx, src, "alice", idleWindow)
	if err != nil {
		t.Fatalf("start session: %v", err)
	}
	oldCrawler, err := store.CreateCrawlerRun(ctx)
	if err != nil {
		t.Fatalf("first crawler run: %v", err)
	}

	newCrawler, err := store.CreateCrawlerRun(ctx)
	if err != nil {
		t.Fatalf("second crawler run: %v", err)
	}

	if got := loadRun(t, db, oldCrawler.ID); got.Status != "FAILED" || got.FinishedAt == nil {
		t.Errorf("the earlier crawler run is %q (finished %v), want FAILED", got.Status, got.FinishedAt)
	}
	if got := loadRun(t, db, session.ID); got.Status != "RUNNING" {
		t.Errorf("starting a crawler ended the upload session: status %q, want RUNNING", got.Status)
	}
	if got := loadRun(t, db, newCrawler.ID); got.Status != "RUNNING" || got.Kind != models.CrawlerRunKindCrawler || got.CreatedBy != models.CreatedByCrawler {
		t.Errorf("new crawler run = %+v", got)
	}
}

func TestStore_CreateManualUploadSession_LeavesOtherRunsAlone(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	ctx := context.Background()

	a := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
	b := seedSourceOf(t, db, "Lankadeepa", models.SourceTypeManual, true)

	crawler, err := store.CreateCrawlerRun(ctx)
	if err != nil {
		t.Fatalf("crawler run: %v", err)
	}
	sessionA, _, err := store.CreateManualUploadSession(ctx, a, "alice", idleWindow)
	if err != nil {
		t.Fatalf("session for the first source: %v", err)
	}
	sessionB, resumed, err := store.CreateManualUploadSession(ctx, b, "bob", idleWindow)
	if err != nil || resumed {
		t.Fatalf("session for the second source: err %v, resumed %v", err, resumed)
	}

	for name, id := range map[string]uint{"crawler run": crawler.ID, "first session": sessionA.ID, "second session": sessionB.ID} {
		if got := loadRun(t, db, id); got.Status != "RUNNING" {
			t.Errorf("%s status = %q, want RUNNING", name, got.Status)
		}
	}
	if sessionA.ID == sessionB.ID {
		t.Error("two sources must have two sessions")
	}
	got := loadRun(t, db, sessionB.ID)
	if got.Kind != models.CrawlerRunKindManualUpload || got.SourceID == nil || *got.SourceID != b || got.CreatedBy != "bob" || got.LastActivityAt == nil {
		t.Errorf("session = %+v, want a MANUAL_UPLOAD run for source %d owned by bob with a last activity", got, b)
	}
}

func TestStore_CreateManualUploadSession_SameSource(t *testing.T) {
	ctx := context.Background()

	t.Run("another user's active session refuses the start", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		src := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
		first, _, _ := store.CreateManualUploadSession(ctx, src, "alice", idleWindow)
		setLastActivity(t, db, first.ID, 20*time.Minute)

		_, _, err := store.CreateManualUploadSession(ctx, src, "bob", idleWindow)

		var busy *repositories.UploadSessionBusyError
		if !errors.As(err, &busy) {
			t.Fatalf("err = %v, want *UploadSessionBusyError", err)
		}
		if age := time.Since(busy.LastActivityAt); age < 19*time.Minute || age > 21*time.Minute {
			t.Errorf("busy error says the session was last active %v ago, want about 20 minutes", age)
		}
		if got := loadRun(t, db, first.ID); got.Status != "RUNNING" {
			t.Errorf("the refused start ended the other session: %q", got.Status)
		}
	})

	t.Run("the same user resumes their active session", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		src := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
		first, _, _ := store.CreateManualUploadSession(ctx, src, "alice", idleWindow)
		setLastActivity(t, db, first.ID, 2*time.Hour)

		again, resumed, err := store.CreateManualUploadSession(ctx, src, "alice", idleWindow)
		if err != nil || !resumed || again.ID != first.ID {
			t.Fatalf("got run %d, resumed %v, err %v; want run %d resumed", again.ID, resumed, err, first.ID)
		}
		if got := loadRun(t, db, first.ID); time.Since(*got.LastActivityAt) > time.Minute {
			t.Errorf("resuming did not refresh the last activity: %v", got.LastActivityAt)
		}
	})

	for _, user := range []string{"alice", "bob"} {
		t.Run("an idle session of "+user+" expires without closing vacancies", func(t *testing.T) {
			db := testutil.SetupTestDB(t)
			store := repositories.NewStore(db)
			src := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
			old, _, _ := store.CreateManualUploadSession(ctx, src, "alice", idleWindow)
			job := seedActiveJob(t, db, "driver", 1, &src, &old.ID, "bucket_a")
			setLastActivity(t, db, old.ID, idleWindow+time.Minute)

			fresh, resumed, err := store.CreateManualUploadSession(ctx, src, user, idleWindow)
			if err != nil || resumed || fresh.ID == old.ID {
				t.Fatalf("got run %d, resumed %v, err %v; want a new session", fresh.ID, resumed, err)
			}
			if got := loadRun(t, db, old.ID); got.Status != "FAILED" || got.FinishedAt == nil {
				t.Errorf("idle session is %q (finished %v), want FAILED", got.Status, got.FinishedAt)
			}
			if got := loadMeta(t, db, job); got.EndDate != nil {
				t.Errorf("expiring the idle session closed a vacancy (end date %v)", got.EndDate)
			}
		})
	}

	t.Run("a finished session does not block", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		src := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
		first, _, _ := store.CreateManualUploadSession(ctx, src, "alice", idleWindow)
		if err := store.CompleteCrawlerRun(ctx, first.ID, "COMPLETED"); err != nil {
			t.Fatalf("complete: %v", err)
		}

		next, resumed, err := store.CreateManualUploadSession(ctx, src, "bob", idleWindow)
		if err != nil || resumed || next.ID == first.ID {
			t.Fatalf("got run %d, resumed %v, err %v; want a new session", next.ID, resumed, err)
		}
	})
}

func TestCrawlerRuns_DatabaseRules(t *testing.T) {
	db := testutil.SetupTestDB(t)
	a := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
	b := seedSourceOf(t, db, "Lankadeepa", models.SourceTypeManual, true)

	upload := func(source *uint, status string) error {
		return db.Create(&models.CrawlerRun{Status: status, Kind: models.CrawlerRunKindManualUpload, SourceID: source, CreatedBy: "alice"}).Error
	}

	if err := upload(&a, "RUNNING"); err != nil {
		t.Fatalf("first running session: %v", err)
	}
	if err := upload(&a, "RUNNING"); err == nil {
		t.Error("two running sessions for the same source were accepted")
	}
	if err := upload(&b, "RUNNING"); err != nil {
		t.Errorf("a running session for another source was refused: %v", err)
	}
	if err := upload(&a, "FAILED"); err != nil {
		t.Errorf("a finished session next to a running one was refused: %v", err)
	}
	if err := upload(nil, "RUNNING"); err == nil {
		t.Error("an upload session without a source was accepted")
	}
	// Crawler runs are not limited to one per source, and have no source.
	if err := db.Create(&models.CrawlerRun{Status: "RUNNING"}).Error; err != nil {
		t.Errorf("a crawler run was refused: %v", err)
	}
}

func TestStore_GetUploadSessionAndTouch(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	ctx := context.Background()
	src := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
	session, _, _ := store.CreateManualUploadSession(ctx, src, "alice", idleWindow)
	setLastActivity(t, db, session.ID, time.Hour)

	if err := store.TouchSessionActivity(ctx, session.ID); err != nil {
		t.Fatalf("touch: %v", err)
	}
	got, err := store.GetUploadSession(ctx, session.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.CreatedBy != "alice" || got.SourceID == nil || *got.SourceID != src || time.Since(*got.LastActivityAt) > time.Minute {
		t.Errorf("session = %+v", got)
	}

	if _, err := store.GetUploadSession(ctx, 9999); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Errorf("unknown run: err = %v, want not found", err)
	}
	if err := store.TouchSessionActivity(ctx, 9999); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Errorf("touching an unknown run: err = %v, want not found", err)
	}
}
