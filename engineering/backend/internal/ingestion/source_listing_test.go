package ingestion_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"gorm.io/gorm"

	"marketlens-go-backend/internal/ingestion"
	"marketlens-go-backend/internal/models"
)

// Tests for how ProcessBatch uses a job's ExternalID: the fast path for an ad
// already stored, and the source_listing rows recorded for saved and merged
// jobs.

func withExternalID(job ingestion.RawJobInput, jobID, externalID string, crawlerRunID uint) ingestion.RawJobInput {
	job.JobID = jobID
	job.ExternalID = externalID
	job.CrawlerRunID = crawlerRunID
	return job
}

// listingsBySourceName returns external_id -> job_post_id for one source.
func listingsBySourceName(t *testing.T, db *gorm.DB, sourceName string) map[string]uint {
	t.Helper()
	var source models.Source
	if err := db.Where("name = ?", sourceName).First(&source).Error; err != nil {
		t.Fatalf("loading source %q: %v", sourceName, err)
	}
	var listings []models.SourceListing
	if err := db.Where("source_id = ?", source.ID).Find(&listings).Error; err != nil {
		t.Fatalf("loading listings: %v", err)
	}
	out := make(map[string]uint, len(listings))
	for _, l := range listings {
		out[l.ExternalID] = l.JobPostID
	}
	return out
}

func TestProcessBatch_ExternalID_NewJobIsListed(t *testing.T) {
	db := setupDB(t)
	svc := newIngestionService(t, db, extractionResponder(validExtractionJSON))

	// Surrounding spaces are trimmed before the id is stored.
	job := withExternalID(ceylonJob, "new-1", "  ceylon-backend-77  ", 100)
	if failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{job}); len(failed) != 0 {
		t.Fatalf("ProcessBatch failed: %+v", failed)
	}

	jobs := loadJobs(t, db)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 job saved, got %d", len(jobs))
	}
	listings := listingsBySourceName(t, db, "Ikman")
	if got, ok := listings["ceylon-backend-77"]; !ok || got != jobs[0].ID {
		t.Errorf("expected the trimmed id listed as job %d, got %v", jobs[0].ID, listings)
	}
}

func TestProcessBatch_ExternalID_KnownAdTakesFastPath(t *testing.T) {
	db := setupDB(t)
	llmAllowed := true
	respond := func(prompt string) string {
		if !llmAllowed {
			t.Errorf("LLM called for an ad that is already stored")
		}
		return extractionResponder(validExtractionJSON)(prompt)
	}
	svc := newIngestionService(t, db, respond)

	first := withExternalID(ceylonJob, "first", "ceylon-backend-77", 100)
	if failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{first}); len(failed) != 0 {
		t.Fatalf("first batch failed: %+v", failed)
	}

	// The same ad in a later run, with text different enough that the
	// similarity check would not match it: only the id can find the job.
	llmAllowed = false
	again := first
	again.JobID = "again"
	again.CrawlerRunID = 200
	again.Employer = "A Completely Different Employer"
	again.Description = "Nothing in this text resembles the original advertisement at all."
	if failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{again}); len(failed) != 0 {
		t.Fatalf("second batch failed: %+v", failed)
	}

	jobs := loadJobs(t, db)
	if len(jobs) != 1 {
		t.Fatalf("expected the known ad to add no job, got %d jobs", len(jobs))
	}
	if run := jobs[0].MetaData.CrawlerRunID; run == nil || *run != 200 {
		t.Errorf("expected the job re-stamped with run 200, got %v", run)
	}
}

func TestProcessBatch_ExternalID_ClosedJobAdIsSavedAgain(t *testing.T) {
	db := setupDB(t)
	svc := newIngestionService(t, db, extractionResponder(validExtractionJSON))

	first := withExternalID(ceylonJob, "first", "ceylon-backend-77", 100)
	if failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{first}); len(failed) != 0 {
		t.Fatalf("first batch failed: %+v", failed)
	}
	if err := db.Model(&models.JobMetaData{}).Where("1 = 1").Update("end_date", gorm.Expr("CURRENT_TIMESTAMP")).Error; err != nil {
		t.Fatalf("closing the job: %v", err)
	}

	// Listed again after its job closed: saved as a new job, and the
	// listing moves to it.
	again := withExternalID(ceylonJob, "again", "ceylon-backend-77", 200)
	if failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{again}); len(failed) != 0 {
		t.Fatalf("second batch failed: %+v", failed)
	}

	jobs := loadJobs(t, db)
	if len(jobs) != 2 {
		t.Fatalf("expected a new job for the returning ad, got %d jobs", len(jobs))
	}
	listings := listingsBySourceName(t, db, "Ikman")
	if got := listings["ceylon-backend-77"]; got != jobs[1].ID {
		t.Errorf("expected the ad listed as the new job %d, got %d", jobs[1].ID, got)
	}
}

func TestProcessBatch_ExternalID_MergedAdIsListedOnMatchedJob(t *testing.T) {
	db := setupDB(t)
	svc := newIngestionService(t, db, extractionResponder(validExtractionJSON))

	// The original was saved without an id (e.g. a manual upload).
	if failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{ceylonJob}); len(failed) != 0 {
		t.Fatalf("seeding failed: %+v", failed)
	}

	repost := withExternalID(ceylonRepost, "dup-1", "ceylon-repost-12", 200)
	if failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{repost}); len(failed) != 0 {
		t.Fatalf("ProcessBatch failed: %+v", failed)
	}

	jobs := loadJobs(t, db)
	if len(jobs) != 1 {
		t.Fatalf("expected the repost merged into the original, got %d jobs", len(jobs))
	}
	listings := listingsBySourceName(t, db, "Ikman")
	if got := listings["ceylon-repost-12"]; got != jobs[0].ID {
		t.Errorf("expected the merged ad listed as job %d, got %v", jobs[0].ID, listings)
	}
}

// A crawled ad that matches a newspaper's job does not take it over (see
// shouldRestamp), so it is not listed as that job either: otherwise every
// check-in would stamp the newspaper's job with the crawler's run.
func TestProcessBatch_ExternalID_NotListedOnAnotherSourcesProtectedJob(t *testing.T) {
	const (
		storedRun   = 100
		incomingRun = 200
	)
	db := setupDB(t)
	if err := db.Create(&models.Source{Name: "Daily News", Type: models.SourceTypeManual, IsActive: true}).Error; err != nil {
		t.Fatalf("seed source: %v", err)
	}
	stored := seedSourceJob(t, db, sourceIDOf(t, db, "Daily News"), storedRun)

	svc := newIngestionService(t, db, func(string) string {
		t.Error("the LLM was called for a duplicate")
		return "{}"
	})
	ad := withExternalID(ceylonJob, "dup", "ceylon-backend-77", incomingRun)
	if failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{ad}); len(failed) != 0 {
		t.Fatalf("ProcessBatch failed: %+v", failed)
	}

	if listings := listingsBySourceName(t, db, "Ikman"); len(listings) != 0 {
		t.Errorf("expected the ad not to be listed, got %v", listings)
	}
	var meta models.JobMetaData
	if err := db.Where("job_post_id = ?", stored).First(&meta).Error; err != nil {
		t.Fatalf("load job: %v", err)
	}
	if meta.CrawlerRunID == nil || *meta.CrawlerRunID != storedRun {
		t.Errorf("the newspaper's job has run %v, want %d: it must be left alone", meta.CrawlerRunID, storedRun)
	}
}

func TestProcessBatch_ExternalID_TooLongIs400(t *testing.T) {
	db := setupDB(t)
	svc := newIngestionService(t, db, extractionResponder(validExtractionJSON))

	tooLong := withExternalID(ceylonJob, "job-long", strings.Repeat("x", 256), 100)
	failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{tooLong})

	if len(failed) != 1 || failed[0].JobID != "job-long" || failed[0].StatusCode != http.StatusBadRequest {
		t.Fatalf("expected job-long to fail with 400, got %+v", failed)
	}
	if n := countRows(t, db, &models.JobPost{}); n != 0 {
		t.Errorf("expected no job saved, got %d", n)
	}
}
