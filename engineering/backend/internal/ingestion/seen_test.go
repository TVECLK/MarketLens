package ingestion_test

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"gorm.io/gorm"

	"marketlens-go-backend/internal/ingestion"
	"marketlens-go-backend/internal/models"
)

func TestMarkListingsSeen_KnownAndUnknown(t *testing.T) {
	db := setupDB(t)
	svc := newIngestionService(t, db, extractionResponder(validExtractionJSON))

	known := withExternalID(ceylonJob, "known", "ad-known", 100)
	if failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{known}); len(failed) != 0 {
		t.Fatalf("seeding failed: %+v", failed)
	}

	// Repeats and surrounding spaces are cleaned up; unknown ids keep the
	// order they were sent in.
	result, err := svc.MarkListingsSeen(context.Background(), 200, "Ikman",
		[]string{"ad-new-2", " ad-known ", "ad-new-1", "ad-new-2"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Known != 1 {
		t.Errorf("want 1 known, got %d", result.Known)
	}
	if want := []string{"ad-new-2", "ad-new-1"}; !reflect.DeepEqual(result.UnknownIDs, want) {
		t.Errorf("want unknown %v, got %v", want, result.UnknownIDs)
	}

	jobs := loadJobs(t, db)
	if run := jobs[0].MetaData.CrawlerRunID; run == nil || *run != 200 {
		t.Errorf("want the known job re-stamped with run 200, got %v", run)
	}
}

func TestMarkListingsSeen_AllKnownReturnsEmptyList(t *testing.T) {
	db := setupDB(t)
	svc := newIngestionService(t, db, extractionResponder(validExtractionJSON))

	known := withExternalID(ceylonJob, "known", "ad-known", 100)
	if failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{known}); len(failed) != 0 {
		t.Fatalf("seeding failed: %+v", failed)
	}

	result, err := svc.MarkListingsSeen(context.Background(), 200, "Ikman", []string{"ad-known"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// An empty list, not nil, so the JSON answer is [] rather than null.
	if result.UnknownIDs == nil || len(result.UnknownIDs) != 0 {
		t.Errorf("want an empty, non-nil unknown list, got %#v", result.UnknownIDs)
	}
}

func TestMarkListingsSeen_Rejected(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(t *testing.T, db *gorm.DB)
		runID      uint
		source     string
		ids        []string
		wantStatus int
		// wantCause: the database error is kept in Cause for the log, and
		// left out of Message, which is sent to the client.
		wantCause bool
	}{
		{name: "empty list", runID: 200, source: "Ikman", ids: nil, wantStatus: http.StatusBadRequest},
		{name: "too many ids", runID: 200, source: "Ikman", ids: make([]string, ingestion.MaxSeenIDs+1), wantStatus: http.StatusBadRequest},
		{name: "blank id", runID: 200, source: "Ikman", ids: []string{"ad-1", "  "}, wantStatus: http.StatusBadRequest},
		{name: "id too long", runID: 200, source: "Ikman", ids: []string{strings.Repeat("x", 256)}, wantStatus: http.StatusBadRequest},
		{name: "no crawler run", runID: 0, source: "Ikman", ids: []string{"ad-1"}, wantStatus: http.StatusBadRequest},
		{name: "no source", runID: 200, source: "", ids: []string{"ad-1"}, wantStatus: http.StatusBadRequest},
		{name: "unknown crawler run", runID: 999, source: "Ikman", ids: []string{"ad-1"}, wantStatus: http.StatusUnprocessableEntity},
		{
			name: "crawler run not running",
			setup: func(t *testing.T, db *gorm.DB) {
				if err := db.Model(&models.CrawlerRun{}).Where("id = ?", 200).Update("status", "COMPLETED").Error; err != nil {
					t.Fatalf("completing run: %v", err)
				}
			},
			runID: 200, source: "Ikman", ids: []string{"ad-1"}, wantStatus: http.StatusUnprocessableEntity,
		},
		{
			// A newspaper upload session must never stamp crawled jobs
			name: "newspaper upload session",
			setup: func(t *testing.T, db *gorm.DB) {
				src := models.Source{Name: "Daily News", Type: models.SourceTypeManual, IsActive: true}
				if err := db.Create(&src).Error; err != nil {
					t.Fatalf("seed source: %v", err)
				}
				run := models.CrawlerRun{ID: 300, Status: "RUNNING", Kind: models.CrawlerRunKindManualUpload, SourceID: &src.ID, CreatedBy: "uploader"}
				if err := db.Create(&run).Error; err != nil {
					t.Fatalf("seed upload session: %v", err)
				}
			},
			runID: 300, source: "Ikman", ids: []string{"ad-1"}, wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name: "newspaper source",
			setup: func(t *testing.T, db *gorm.DB) {
				if err := db.Create(&models.Source{Name: "Daily News", Type: models.SourceTypeManual, IsActive: true}).Error; err != nil {
					t.Fatalf("seed source: %v", err)
				}
			},
			runID: 200, source: "Daily News", ids: []string{"ad-1"}, wantStatus: http.StatusUnprocessableEntity,
		},
		{name: "unregistered source", runID: 200, source: "NoSuchSource", ids: []string{"ad-1"}, wantStatus: http.StatusUnprocessableEntity},
		{
			name: "disabled source",
			setup: func(t *testing.T, db *gorm.DB) {
				if err := db.Model(&models.Source{}).Where("name = ?", "Ikman").Update("is_active", false).Error; err != nil {
					t.Fatalf("disabling source: %v", err)
				}
			},
			runID: 200, source: "Ikman", ids: []string{"ad-1"}, wantStatus: http.StatusUnprocessableEntity,
		},
		{
			name: "database failure is retryable",
			setup: func(t *testing.T, db *gorm.DB) {
				// Breaks the look-up of listings, after the run and source checks.
				if err := db.Migrator().DropTable(&models.SourceListing{}); err != nil {
					t.Fatalf("dropping source_listing: %v", err)
				}
			},
			runID: 200, source: "Ikman", ids: []string{"ad-1"}, wantStatus: http.StatusServiceUnavailable,
			wantCause: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := setupDB(t)
			svc := newIngestionService(t, db, extractionResponder(validExtractionJSON))
			if tt.setup != nil {
				tt.setup(t, db)
			}

			_, err := svc.MarkListingsSeen(context.Background(), tt.runID, tt.source, tt.ids)

			var seenErr *ingestion.SeenError
			if !errors.As(err, &seenErr) {
				t.Fatalf("want a SeenError, got %v", err)
			}
			if seenErr.StatusCode != tt.wantStatus {
				t.Errorf("want status %d, got %d (%s)", tt.wantStatus, seenErr.StatusCode, seenErr.Message)
			}
			if tt.wantCause {
				if seenErr.Cause == nil {
					t.Error("want the database error kept in Cause")
				} else if strings.Contains(seenErr.Message, seenErr.Cause.Error()) {
					t.Errorf("client message must not contain the database error, got %q", seenErr.Message)
				}
			}
		})
	}
}
