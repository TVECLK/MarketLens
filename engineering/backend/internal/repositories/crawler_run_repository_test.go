package repositories_test

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	"marketlens-go-backend/internal/models"
	"marketlens-go-backend/internal/repositories"
	"marketlens-go-backend/internal/testutil"
)

// setRun sets a crawler run's status and start time.
func setRun(t *testing.T, db *gorm.DB, runID uint, status string, startedAt time.Time) {
	t.Helper()
	if err := db.Model(&models.CrawlerRun{}).Where("id = ?", runID).
		Updates(map[string]any{"status": status, "started_at": startedAt}).Error; err != nil {
		t.Fatalf("failed to update crawler run %d: %v", runID, err)
	}
}

func TestStore_ActiveManualSession(t *testing.T) {
	window := 3 * time.Hour
	now := time.Now()

	tests := []struct {
		name       string
		source     string // source asked about
		runStatus  string
		runStarted time.Time
		jobSource  string // source of the job saved in the run ("" = no job)
		want       bool
	}{
		{"running, recent, has jobs for the source", "Daily News", "RUNNING", now.Add(-30 * time.Minute), "Daily News", true},
		{"started just inside the window", "Daily News", "RUNNING", now.Add(-window + time.Minute), "Daily News", true},
		{"started outside the window: treated as abandoned", "Daily News", "RUNNING", now.Add(-window - time.Minute), "Daily News", false},
		{"running but nothing saved yet", "Daily News", "RUNNING", now.Add(-5 * time.Minute), "", false},
		{"jobs are for another source", "Daily News", "RUNNING", now.Add(-5 * time.Minute), "Lankadeepa", false},
		{"completed run", "Daily News", "COMPLETED", now.Add(-5 * time.Minute), "Daily News", false},
		{"failed run", "Daily News", "FAILED", now.Add(-5 * time.Minute), "Daily News", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := testutil.SetupTestDB(t)
			store := repositories.NewStore(db)

			asked := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
			other := seedSourceOf(t, db, "Lankadeepa", models.SourceTypeManual, true)
			runID := seedCrawlerRun(t, db)
			setRun(t, db, runID, tt.runStatus, tt.runStarted)

			switch tt.jobSource {
			case "Daily News":
				seedActiveJob(t, db, "job", 1, &asked, &runID, "bucket_a")
			case "Lankadeepa":
				seedActiveJob(t, db, "job", 1, &other, &runID, "bucket_a")
			}

			started, err := store.ActiveManualSession(context.Background(), tt.source, now.Add(-window))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := started != nil; got != tt.want {
				t.Fatalf("ActiveManualSession found a session = %v, want %v", got, tt.want)
			}
			if started != nil && started.Before(tt.runStarted.Add(-time.Second)) {
				t.Errorf("returned start time %v, want about %v", started, tt.runStarted)
			}
		})
	}
}

func TestStore_ActiveManualSession_NewestWins(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	now := time.Now()

	src := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
	older := seedCrawlerRun(t, db)
	newer := seedCrawlerRun(t, db)
	setRun(t, db, older, "RUNNING", now.Add(-2*time.Hour))
	setRun(t, db, newer, "RUNNING", now.Add(-10*time.Minute))
	seedActiveJob(t, db, "job a", 1, &src, &older, "bucket_a")
	seedActiveJob(t, db, "job b", 1, &src, &newer, "bucket_b")

	started, err := store.ActiveManualSession(context.Background(), "Daily News", now.Add(-3*time.Hour))
	if err != nil || started == nil {
		t.Fatalf("expected a session, got %v, err %v", started, err)
	}
	if started.Before(now.Add(-time.Hour)) {
		t.Errorf("returned the older session (%v), want the newest", started)
	}
}

func TestStore_ActiveManualSession_DeletedSource(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	now := time.Now()

	src := seedSourceOf(t, db, "Daily News", models.SourceTypeManual, true)
	runID := seedCrawlerRun(t, db)
	setRun(t, db, runID, "RUNNING", now.Add(-5*time.Minute))
	seedActiveJob(t, db, "job", 1, &src, &runID, "bucket_a")
	if err := db.Delete(&models.Source{}, src).Error; err != nil {
		t.Fatalf("soft delete: %v", err)
	}

	started, err := store.ActiveManualSession(context.Background(), "Daily News", now.Add(-3*time.Hour))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if started != nil {
		t.Error("a soft-deleted source must not block anyone")
	}
}
