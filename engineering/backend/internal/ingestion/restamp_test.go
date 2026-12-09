package ingestion_test

import (
	"testing"
	"time"

	"gorm.io/gorm"

	"marketlens-go-backend/internal/ingestion"
	"marketlens-go-backend/internal/models"
)

// seedSourceJob stores a job for the given source, stamped with runID, whose
// text and fingerprint match the ceylonJob raw input, so a raw job with the same
// text is found as its duplicate.
func seedSourceJob(t *testing.T, db *gorm.DB, sourceID, runID uint) uint {
	t.Helper()
	text := ingestion.JobData{
		Employer: ceylonJob.Employer, JobRole: ceylonJob.JobRole,
		Location: ceylonJob.Location, Description: ceylonJob.Description,
	}
	sig, lsh, err := ingestion.GenerateMinHashAndLSH(text, numPerm, numBands)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	job := models.JobPost{
		JobRole:  ceylonJob.JobRole,
		Location: ceylonJob.Location,
		WorkMode: models.WorkModeOnsite,
		MetaData: models.JobMetaData{
			SourceID: &sourceID, CrawlerRunID: &runID,
			PostedAt: time.Now(), MinhashSignature: ingestion.ToPQArray(sig),
		},
	}
	if err := db.Create(&job).Error; err != nil {
		t.Fatalf("seed job: %v", err)
	}
	for i, l := range lsh {
		if err := db.Create(&models.LshIndex{BucketKey: l.BucketKey, BandNo: i, JobPostID: job.ID}).Error; err != nil {
			t.Fatalf("seed lsh: %v", err)
		}
	}
	return job.ID
}

func sourceIDOf(t *testing.T, db *gorm.DB, name string) uint {
	t.Helper()
	var src models.Source
	if err := db.Where("name = ?", name).First(&src).Error; err != nil {
		t.Fatalf("source %q: %v", name, err)
	}
	return src.ID
}

// TestProcessBatch_DuplicateRestamp checks the one thing that differs between
// sources: whether a duplicate is stamped with the new run. Duplicates are found
// across all sources, so nothing is ever saved twice, but a job is only taken
// over by a run of its own source, or between two crawler sources as before.
func TestProcessBatch_DuplicateRestamp(t *testing.T) {
	const (
		storedRun   = 100
		incomingRun = 200
	)
	tests := []struct {
		name         string
		storedSource string // source the already saved job belongs to
		storedType   models.SourceType
		incoming     string // source of the incoming duplicate
		incomingType models.SourceType
		wantRestamp  bool
	}{
		{"same crawler source: re-stamped as before", "Ikman", models.SourceTypeAuto, "Ikman", models.SourceTypeAuto, true},
		{"two crawler sources: re-stamped as before", "Ikman", models.SourceTypeAuto, "TopJobs", models.SourceTypeAuto, true},
		{"same newspaper: re-stamped", "Daily News", models.SourceTypeManual, "Daily News", models.SourceTypeManual, true},
		{"newspaper ad matching a crawler job: crawler job left alone", "Ikman", models.SourceTypeAuto, "Daily News", models.SourceTypeManual, false},
		{"crawler job matching a newspaper ad: newspaper job left alone", "Daily News", models.SourceTypeManual, "Ikman", models.SourceTypeAuto, false},
		{"newspaper ad matching another newspaper's job: left alone", "Lankadeepa", models.SourceTypeManual, "Daily News", models.SourceTypeManual, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := setupDB(t)
			for _, name := range []string{"Daily News", "Lankadeepa"} {
				if err := db.Create(&models.Source{Name: name, Type: models.SourceTypeManual, IsActive: true}).Error; err != nil {
					t.Fatalf("seed source %q: %v", name, err)
				}
			}
			stored := seedSourceJob(t, db, sourceIDOf(t, db, tt.storedSource), storedRun)

			// The text is a duplicate, so the LLM must never be called.
			svc := newIngestionService(t, db, func(string) string {
				t.Error("the LLM was called for a duplicate")
				return "{}"
			})
			incoming := ceylonJob
			incoming.JobID, incoming.Source, incoming.CrawlerRunID = "dup", tt.incoming, incomingRun

			if failures := svc.ProcessBatch(t.Context(), []ingestion.RawJobInput{incoming}); len(failures) != 0 {
				t.Fatalf("unexpected failures: %+v", failures)
			}

			if got := countRows(t, db, &models.JobPost{}); got != 1 {
				t.Fatalf("%d job rows, want 1: a duplicate must not be saved again", got)
			}
			var meta models.JobMetaData
			if err := db.Where("job_post_id = ?", stored).First(&meta).Error; err != nil {
				t.Fatalf("load job: %v", err)
			}
			want := uint(storedRun)
			if tt.wantRestamp {
				want = incomingRun
			}
			if meta.CrawlerRunID == nil || *meta.CrawlerRunID != want {
				t.Errorf("crawler_run_id = %v, want %d", meta.CrawlerRunID, want)
			}
		})
	}
}

// TestProcessBatch_PrefersOwnSourceDuplicate checks that when an ad matches
// both another source's job and a job of its own source, the own job is the one
// that is re-stamped, even if the other source's job is stored first. Otherwise
// finishing the session would close a vacancy the user just submitted.
func TestProcessBatch_PrefersOwnSourceDuplicate(t *testing.T) {
	const (
		storedRun   = 100
		incomingRun = 200
	)
	db := setupDB(t)
	if err := db.Create(&models.Source{Name: "Daily News", Type: models.SourceTypeManual, IsActive: true}).Error; err != nil {
		t.Fatalf("seed source: %v", err)
	}
	// The other source's job is stored first, so it is the first candidate.
	otherJob := seedSourceJob(t, db, sourceIDOf(t, db, "Ikman"), storedRun)
	ownJob := seedSourceJob(t, db, sourceIDOf(t, db, "Daily News"), storedRun)

	svc := newIngestionService(t, db, func(string) string {
		t.Error("the LLM was called for a duplicate")
		return "{}"
	})
	incoming := ceylonJob
	incoming.JobID, incoming.Source, incoming.CrawlerRunID = "dup", "Daily News", incomingRun

	if failures := svc.ProcessBatch(t.Context(), []ingestion.RawJobInput{incoming}); len(failures) != 0 {
		t.Fatalf("unexpected failures: %+v", failures)
	}

	runOf := func(jobID uint) uint {
		var meta models.JobMetaData
		if err := db.Where("job_post_id = ?", jobID).First(&meta).Error; err != nil || meta.CrawlerRunID == nil {
			t.Fatalf("load job %d: %v", jobID, err)
		}
		return *meta.CrawlerRunID
	}
	if got := runOf(ownJob); got != incomingRun {
		t.Errorf("the ad's own job has run %d, want %d: it was not re-stamped", got, incomingRun)
	}
	if got := runOf(otherJob); got != storedRun {
		t.Errorf("the other source's job has run %d, want %d: it must be left alone", got, storedRun)
	}
	if got := countRows(t, db, &models.JobPost{}); got != 2 {
		t.Errorf("%d job rows, want 2: a duplicate must not be saved again", got)
	}
}
