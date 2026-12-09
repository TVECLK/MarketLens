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

func TestStore_FinishUploadSession(t *testing.T) {
	ctx := context.Background()

	t.Run("closes this source's stale jobs and completes the session together", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		dn := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
		ld := seedSourceOf(t, db, "Lankadeepa", models.SourceTypeManual, true)
		old, _, _ := store.CreateManualUploadSession(ctx, dn, "alice", idleWindow)
		if err := store.CompleteCrawlerRun(ctx, old.ID, "COMPLETED"); err != nil {
			t.Fatalf("complete: %v", err)
		}
		session, _, _ := store.CreateManualUploadSession(ctx, dn, "alice", idleWindow)

		stale := seedActiveJob(t, db, "stale", 1, &dn, &old.ID, "bucket_stale")
		inSession := seedActiveJob(t, db, "in session", 1, &dn, &session.ID, "bucket_in")
		otherSource := seedActiveJob(t, db, "other source", 1, &ld, &old.ID, "bucket_other")

		closed, err := store.FinishUploadSession(ctx, session.ID)
		if err != nil || closed != 1 {
			t.Fatalf("closed %d, err %v; want 1 closed", closed, err)
		}
		if loadMeta(t, db, stale).EndDate == nil {
			t.Error("the stale job was not closed")
		}
		if countRows(t, db, &models.LshIndex{}, "job_post_id = ?", stale) != 0 {
			t.Error("the stale job's LSH rows were not removed")
		}
		for name, id := range map[string]uint{"a job in the session": inSession, "another source's job": otherSource} {
			if loadMeta(t, db, id).EndDate != nil {
				t.Errorf("%s was closed", name)
			}
		}
		if got := loadRun(t, db, session.ID); got.Status != "COMPLETED" || got.FinishedAt == nil {
			t.Errorf("session = %q (finished %v), want COMPLETED", got.Status, got.FinishedAt)
		}
	})

	t.Run("a replaced session closes nothing, not even the replacement's vacancies", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		dn := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
		first, _, _ := store.CreateManualUploadSession(ctx, dn, "alice", idleWindow)
		alicesJob := seedActiveJob(t, db, "alice's", 1, &dn, &first.ID, "bucket_a")
		setLastActivity(t, db, first.ID, idleWindow+time.Hour)

		// Bob replaces the idle session and saves a vacancy before Alice finishes.
		second, _, err := store.CreateManualUploadSession(ctx, dn, "bob", idleWindow)
		if err != nil {
			t.Fatalf("bob's session: %v", err)
		}
		bobsJob := seedActiveJob(t, db, "bob's", 1, &dn, &second.ID, "bucket_b")

		closed, err := store.FinishUploadSession(ctx, first.ID)

		var notRunning *repositories.UploadSessionNotRunningError
		if !errors.As(err, &notRunning) || notRunning.Status != "FAILED" || closed != 0 {
			t.Fatalf("closed %d, err %v; want *UploadSessionNotRunningError with status FAILED and nothing closed", closed, err)
		}
		for name, id := range map[string]uint{"the replacement's vacancy": bobsJob, "the old session's own vacancy": alicesJob} {
			if loadMeta(t, db, id).EndDate != nil {
				t.Errorf("%s was closed", name)
			}
		}
		if got := loadRun(t, db, first.ID); got.Status != "FAILED" {
			t.Errorf("the replaced session is %q, want it left FAILED", got.Status)
		}
		if got := loadRun(t, db, second.ID); got.Status != "RUNNING" {
			t.Errorf("the replacement session is %q, want RUNNING", got.Status)
		}
	})

	t.Run("a finished session is refused and closes nothing", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		dn := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
		old, _, _ := store.CreateManualUploadSession(ctx, dn, "alice", idleWindow)
		if _, err := store.FinishUploadSession(ctx, old.ID); err != nil {
			t.Fatalf("first finish: %v", err)
		}
		other := seedCrawlerRun(t, db)
		job := seedActiveJob(t, db, "job", 1, &dn, &other, "bucket_a")

		closed, err := store.FinishUploadSession(ctx, old.ID)

		var notRunning *repositories.UploadSessionNotRunningError
		if !errors.As(err, &notRunning) || notRunning.Status != "COMPLETED" || closed != 0 {
			t.Fatalf("closed %d, err %v; want *UploadSessionNotRunningError with status COMPLETED", closed, err)
		}
		if loadMeta(t, db, job).EndDate != nil {
			t.Error("finishing a finished session closed a vacancy")
		}
	})

	t.Run("closes the session's stored source even if its name was reassigned", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		dn := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
		old, _, _ := store.CreateManualUploadSession(ctx, dn, "alice", idleWindow)
		if err := store.CompleteCrawlerRun(ctx, old.ID, "COMPLETED"); err != nil {
			t.Fatalf("complete: %v", err)
		}
		session, _, _ := store.CreateManualUploadSession(ctx, dn, "alice", idleWindow)
		staleOriginal := seedActiveJob(t, db, "stale, original source", 1, &dn, &old.ID, "bucket_a")

		// An administrator renames the session's source and gives its old name to a
		// different source, which also has a stale vacancy.
		if err := db.Model(&models.Source{}).Where("id = ?", dn).Update("name", "Daily News (old)").Error; err != nil {
			t.Fatalf("rename: %v", err)
		}
		newOwner := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
		staleOther := seedActiveJob(t, db, "stale, other source", 1, &newOwner, &old.ID, "bucket_b")

		closed, err := store.FinishUploadSession(ctx, session.ID)
		if err != nil || closed != 1 {
			t.Fatalf("closed %d, err %v; want 1 closed", closed, err)
		}
		if loadMeta(t, db, staleOriginal).EndDate == nil {
			t.Error("the session's own source was not reconciled")
		}
		if loadMeta(t, db, staleOther).EndDate != nil {
			t.Error("the source that now holds the old name had a vacancy closed")
		}
	})

	t.Run("a source that was disabled or deleted keeps its open jobs", func(t *testing.T) {
		for name, change := range map[string]func(db *gorm.DB, id uint) error{
			"disabled": func(db *gorm.DB, id uint) error {
				return db.Model(&models.Source{}).Where("id = ?", id).Update("is_active", false).Error
			},
			"deleted": func(db *gorm.DB, id uint) error { return db.Delete(&models.Source{}, id).Error },
		} {
			t.Run(name, func(t *testing.T) {
				db := testutil.SetupTestDB(t)
				store := repositories.NewStore(db)
				dn := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
				old, _, _ := store.CreateManualUploadSession(ctx, dn, "alice", idleWindow)
				if err := store.CompleteCrawlerRun(ctx, old.ID, "COMPLETED"); err != nil {
					t.Fatalf("complete: %v", err)
				}
				session, _, _ := store.CreateManualUploadSession(ctx, dn, "alice", idleWindow)
				stale := seedActiveJob(t, db, "stale", 1, &dn, &old.ID, "bucket_a")
				if err := change(db, dn); err != nil {
					t.Fatalf("change source: %v", err)
				}

				closed, err := store.FinishUploadSession(ctx, session.ID)
				if err != nil || closed != 0 {
					t.Fatalf("closed %d, err %v; want nothing closed", closed, err)
				}
				if loadMeta(t, db, stale).EndDate != nil {
					t.Error("a vacancy of a source that is no longer active was closed")
				}
			})
		}
	})

	t.Run("a web crawler run is not an upload session", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		dn := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
		other := seedCrawlerRun(t, db)
		job := seedActiveJob(t, db, "job", 1, &dn, &other, "bucket_a")
		crawler, err := store.CreateCrawlerRun(ctx)
		if err != nil {
			t.Fatalf("crawler run: %v", err)
		}

		closed, err := store.FinishUploadSession(ctx, crawler.ID)
		if !errors.Is(err, repositories.ErrNotUploadSession) || closed != 0 {
			t.Fatalf("closed %d, err %v; want ErrNotUploadSession and nothing closed", closed, err)
		}
		if loadMeta(t, db, job).EndDate != nil {
			t.Error("finishing a crawler run as an upload session closed a vacancy")
		}
		if got := loadRun(t, db, crawler.ID); got.Status != "RUNNING" {
			t.Errorf("the crawler run is %q, want it untouched (RUNNING)", got.Status)
		}
	})

	t.Run("an unknown run is not found", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		if _, err := store.FinishUploadSession(ctx, 9999); !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Errorf("err = %v, want not found", err)
		}
	})
}

// TestStore_ResolveStartConflict checks what a start returns after it lost to a
// concurrent start for the same source. The unique index allows only one
// running session per source, so the loser must read the winner and act on who
// owns it.
func TestStore_ResolveStartConflict(t *testing.T) {
	ctx := context.Background()

	t.Run("the winner is the caller's own session: it is resumed", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		src := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
		winner, _, _ := store.CreateManualUploadSession(ctx, src, "alice", idleWindow)
		setLastActivity(t, db, winner.ID, time.Hour)

		run, resumed, retry, err := store.ResolveStartConflictForTest(ctx, src, "alice")
		if err != nil || !resumed || retry || run.ID != winner.ID {
			t.Fatalf("run %d, resumed %v, retry %v, err %v; want session %d resumed", run.ID, resumed, retry, err, winner.ID)
		}
		if got := loadRun(t, db, winner.ID); time.Since(*got.LastActivityAt) > time.Minute {
			t.Errorf("last activity was not refreshed: %v", got.LastActivityAt)
		}
	})

	t.Run("the winner is another user's session: busy, with its last activity", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		src := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
		winner, _, _ := store.CreateManualUploadSession(ctx, src, "alice", idleWindow)
		setLastActivity(t, db, winner.ID, 12*time.Minute)

		_, resumed, retry, err := store.ResolveStartConflictForTest(ctx, src, "bob")

		var busy *repositories.UploadSessionBusyError
		if !errors.As(err, &busy) || resumed || retry {
			t.Fatalf("resumed %v, retry %v, err %v; want *UploadSessionBusyError", resumed, retry, err)
		}
		if age := time.Since(busy.LastActivityAt); age < 11*time.Minute || age > 13*time.Minute {
			t.Errorf("busy error says last active %v ago, want about 12 minutes", age)
		}
	})

	t.Run("no running winner: a retry is asked for", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		src := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
		other := seedSourceOf(t, db, "Lankadeepa", models.SourceTypeManual, true)
		ended, _, _ := store.CreateManualUploadSession(ctx, src, "alice", idleWindow)
		if err := store.CompleteCrawlerRun(ctx, ended.ID, "COMPLETED"); err != nil {
			t.Fatalf("complete: %v", err)
		}
		// A running session of another source is not a winner either.
		if _, _, err := store.CreateManualUploadSession(ctx, other, "alice", idleWindow); err != nil {
			t.Fatalf("other source's session: %v", err)
		}

		run, resumed, retry, err := store.ResolveStartConflictForTest(ctx, src, "alice")
		if err != nil || resumed || !retry || run.ID != 0 {
			t.Fatalf("run %d, resumed %v, retry %v, err %v; want a retry", run.ID, resumed, retry, err)
		}
	})
}

// replaceSession ends alice's idle session for the source and starts bob's, as
// happens when an abandoned session is taken over. It returns both sessions.
func replaceSession(t *testing.T, db *gorm.DB, store *repositories.Store, src uint) (first, second models.CrawlerRun) {
	t.Helper()
	ctx := context.Background()
	first, _, err := store.CreateManualUploadSession(ctx, src, "alice", idleWindow)
	if err != nil {
		t.Fatalf("first session: %v", err)
	}
	setLastActivity(t, db, first.ID, idleWindow+time.Hour)
	second, _, err = store.CreateManualUploadSession(ctx, src, "bob", idleWindow)
	if err != nil {
		t.Fatalf("replacement session: %v", err)
	}
	return first, second
}

func stampOf(t *testing.T, db *gorm.DB, jobID uint) uint {
	t.Helper()
	meta := loadMeta(t, db, jobID)
	if meta.CrawlerRunID == nil {
		t.Fatalf("job %d has no run stamp", jobID)
	}
	return *meta.CrawlerRunID
}

// TestStore_ReplacedSessionCannotStampJobs covers a batch that is still being
// processed when its idle session is replaced: its writes must be refused, or
// it would overwrite the replacement's stamps and the replacement's finish
// would close the vacancy.
func TestStore_ReplacedSessionCannotStampJobs(t *testing.T) {
	ctx := context.Background()

	t.Run("a stale re-stamp is refused and the replacement keeps the vacancy", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		src := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
		first, second := replaceSession(t, db, store, src)

		// The replacement submitted the same ad, so it holds the replacement's stamp.
		job := seedActiveJob(t, db, "ad J", 1, &src, &second.ID, "bucket_j")

		err := store.UpdateDuplicateJobInSession(ctx, job, first.ID)
		if !errors.Is(err, repositories.ErrPermanentSaveFailure) {
			t.Fatalf("err = %v, want a permanent save failure", err)
		}
		if got := stampOf(t, db, job); got != second.ID {
			t.Fatalf("stamp = %d, want %d: the ended session overwrote the replacement's stamp", got, second.ID)
		}

		closed, err := store.FinishUploadSession(ctx, second.ID)
		if err != nil || closed != 0 {
			t.Fatalf("finishing the replacement closed %d vacancies (err %v), want 0", closed, err)
		}
		if loadMeta(t, db, job).EndDate != nil {
			t.Error("the vacancy the replacement submitted was closed")
		}
	})

	t.Run("a stale save writes nothing", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		src := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
		first, _ := replaceSession(t, db, store, src)

		job := &models.JobPost{
			JobRole: "Driver", WorkMode: models.WorkModeOnsite,
			MetaData: models.JobMetaData{SourceID: &src, CrawlerRunID: &first.ID, PostedAt: time.Now()},
		}
		err := store.SaveOneJobInSession(ctx, job, nil)
		if !errors.Is(err, repositories.ErrPermanentSaveFailure) {
			t.Fatalf("err = %v, want a permanent save failure", err)
		}
		if got := countRows(t, db, &models.JobPost{}, "1 = 1"); got != 0 {
			t.Errorf("%d job(s) saved, want 0", got)
		}
	})

	t.Run("a running session can stamp and save", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		src := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
		_, second := replaceSession(t, db, store, src)
		older := seedCrawlerRun(t, db)
		stored := seedActiveJob(t, db, "stored", 1, &src, &older, "bucket_s")

		if err := store.UpdateDuplicateJobInSession(ctx, stored, second.ID); err != nil {
			t.Fatalf("re-stamp: %v", err)
		}
		if got := stampOf(t, db, stored); got != second.ID {
			t.Errorf("stamp = %d, want %d", got, second.ID)
		}
		job := &models.JobPost{
			JobRole: "Clerk", WorkMode: models.WorkModeOnsite,
			MetaData: models.JobMetaData{SourceID: &src, CrawlerRunID: &second.ID, PostedAt: time.Now()},
		}
		if err := store.SaveOneJobInSession(ctx, job, nil); err != nil {
			t.Fatalf("save: %v", err)
		}
	})

	t.Run("the plain writes used by crawlers do not check the run", func(t *testing.T) {
		db := testutil.SetupTestDB(t)
		store := repositories.NewStore(db)
		src := seedSourceOf(t, db, "Rooster", models.SourceTypeAuto, true)
		failed := seedCrawlerRun(t, db)
		if err := db.Model(&models.CrawlerRun{}).Where("id = ?", failed).Update("status", "FAILED").Error; err != nil {
			t.Fatalf("fail run: %v", err)
		}
		older := seedCrawlerRun(t, db)
		stored := seedActiveJob(t, db, "stored", 1, &src, &older, "bucket_s")

		if err := store.UpdateDuplicateJob(ctx, stored, failed); err != nil {
			t.Errorf("a crawler's re-stamp was refused: %v", err)
		}
		job := &models.JobPost{
			JobRole: "Clerk", WorkMode: models.WorkModeOnsite,
			MetaData: models.JobMetaData{SourceID: &src, CrawlerRunID: &failed, PostedAt: time.Now()},
		}
		if err := store.SaveOneJob(ctx, job, nil); err != nil {
			t.Errorf("a crawler's save was refused: %v", err)
		}
	})
}
