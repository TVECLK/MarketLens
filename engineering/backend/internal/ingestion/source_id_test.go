package ingestion_test

import (
	"net/http"
	"strings"
	"testing"

	"gorm.io/gorm"

	"marketlens-go-backend/internal/ingestion"
	"marketlens-go-backend/internal/models"
)

// swapSourceName renames the source and gives its old name to a new source, as
// an administrator could between validating a session and saving its jobs. It
// returns the ids of the original source and of the one that now holds the name.
func swapSourceName(t *testing.T, db *gorm.DB, name string) (original, newOwner uint) {
	t.Helper()
	src := models.Source{Name: name, Type: models.SourceTypeManual, IsActive: true}
	if err := db.Create(&src).Error; err != nil {
		t.Fatalf("create source: %v", err)
	}
	if err := db.Model(&models.Source{}).Where("id = ?", src.ID).Update("name", name+" (old)").Error; err != nil {
		t.Fatalf("rename source: %v", err)
	}
	other := models.Source{Name: name, Type: models.SourceTypeManual, IsActive: true}
	if err := db.Create(&other).Error; err != nil {
		t.Fatalf("create the source that takes the name: %v", err)
	}
	return src.ID, other.ID
}

func savedSourceIDs(t *testing.T, db *gorm.DB) []uint {
	t.Helper()
	var metas []models.JobMetaData
	if err := db.Find(&metas).Error; err != nil {
		t.Fatalf("load metadata: %v", err)
	}
	ids := make([]uint, 0, len(metas))
	for _, m := range metas {
		if m.SourceID != nil {
			ids = append(ids, *m.SourceID)
		}
	}
	return ids
}

// TestProcessBatch_SourceIDSurvivesRename checks that a job carrying its source
// id is saved under that source even if the source's name now belongs to
// another one; a job with only a name still follows the name, as crawlers do.
func TestProcessBatch_SourceIDSurvivesRename(t *testing.T) {
	newJob := rawJob("new-1", "Lanka Retail Group", "Store Manager", "Kandy, Sri Lanka",
		"Manage daily operations, staff scheduling, and inventory for our flagship retail outlet.", "Daily News", 100)

	t.Run("a new job is saved under the id's source", func(t *testing.T) {
		db := setupDB(t)
		original, newOwner := swapSourceName(t, db, "Daily News")
		svc := newIngestionService(t, db, extractionResponder(validExtractionJSON))
		job := newJob
		job.SourceID = original

		if failures := svc.ProcessBatch(t.Context(), []ingestion.RawJobInput{job}); len(failures) != 0 {
			t.Fatalf("unexpected failures: %+v", failures)
		}
		got := savedSourceIDs(t, db)
		if len(got) != 1 || got[0] != original {
			t.Errorf("saved under sources %v, want only the original source %d (not %d, which holds the name now)", got, original, newOwner)
		}
	})

	t.Run("a job with no id still follows the name", func(t *testing.T) {
		db := setupDB(t)
		original, newOwner := swapSourceName(t, db, "Daily News")
		svc := newIngestionService(t, db, extractionResponder(validExtractionJSON))

		if failures := svc.ProcessBatch(t.Context(), []ingestion.RawJobInput{newJob}); len(failures) != 0 {
			t.Fatalf("unexpected failures: %+v", failures)
		}
		got := savedSourceIDs(t, db)
		if len(got) != 1 || got[0] != newOwner {
			t.Errorf("saved under sources %v, want %d (the name's holder); %d is the renamed one", got, newOwner, original)
		}
	})

	t.Run("a duplicate is matched and re-stamped for the id's source", func(t *testing.T) {
		db := setupDB(t)
		original, _ := swapSourceName(t, db, "Daily News")
		stored := seedSourceJob(t, db, original, 100)
		svc := newIngestionService(t, db, func(string) string {
			t.Error("the LLM was called for a duplicate")
			return "{}"
		})
		dup := ceylonJob
		dup.JobID, dup.Source, dup.SourceID, dup.CrawlerRunID = "dup", "Daily News", original, 200

		if failures := svc.ProcessBatch(t.Context(), []ingestion.RawJobInput{dup}); len(failures) != 0 {
			t.Fatalf("unexpected failures: %+v", failures)
		}
		var meta models.JobMetaData
		if err := db.Where("job_post_id = ?", stored).First(&meta).Error; err != nil {
			t.Fatalf("load job: %v", err)
		}
		if meta.CrawlerRunID == nil || *meta.CrawlerRunID != 200 {
			t.Errorf("crawler_run_id = %v, want 200: the duplicate belongs to the id's source, so it is re-stamped", meta.CrawlerRunID)
		}
	})
}

// TestProcessBatch_SourceIDMustBeActive checks the id is validated like a name:
// an unknown, disabled or deleted source rejects the job with a 422 and nothing
// is saved.
func TestProcessBatch_SourceIDMustBeActive(t *testing.T) {
	tests := []struct {
		name   string
		change func(t *testing.T, db *gorm.DB, id uint) uint // returns the id to send
		want   string
	}{
		{"unknown id", func(t *testing.T, db *gorm.DB, id uint) uint { return 9999 }, "not registered"},
		{"disabled source", func(t *testing.T, db *gorm.DB, id uint) uint {
			if err := db.Model(&models.Source{}).Where("id = ?", id).Update("is_active", false).Error; err != nil {
				t.Fatalf("disable: %v", err)
			}
			return id
		}, "disabled"},
		{"deleted source", func(t *testing.T, db *gorm.DB, id uint) uint {
			if err := db.Delete(&models.Source{}, id).Error; err != nil {
				t.Fatalf("delete: %v", err)
			}
			return id
		}, "not registered"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := setupDB(t)
			src := models.Source{Name: "Daily News", Type: models.SourceTypeManual, IsActive: true}
			if err := db.Create(&src).Error; err != nil {
				t.Fatalf("create source: %v", err)
			}
			id := tt.change(t, db, src.ID)
			svc := newIngestionService(t, db, extractionResponder(validExtractionJSON))
			job := rawJob("j", "Lanka Retail Group", "Store Manager", "Kandy", "Manage daily operations and inventory for our flagship outlet.", "Daily News", 100)
			job.SourceID = id

			failures := svc.ProcessBatch(t.Context(), []ingestion.RawJobInput{job})
			if len(failures) != 1 || failures[0].StatusCode != http.StatusUnprocessableEntity || !strings.Contains(failures[0].Error, tt.want) {
				t.Fatalf("failures = %+v, want one 422 containing %q", failures, tt.want)
			}
			if got := countRows(t, db, &models.JobPost{}); got != 0 {
				t.Errorf("%d job(s) saved, want 0", got)
			}
		})
	}
}
