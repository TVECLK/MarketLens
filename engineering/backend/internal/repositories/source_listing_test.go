package repositories_test

import (
	"context"
	"testing"

	"gorm.io/gorm"

	"marketlens-go-backend/internal/models"
	"marketlens-go-backend/internal/repositories"
	"marketlens-go-backend/internal/testutil"
)

// Tests for the source_listing writes and reads made by batch-save:
// RestampListedJob, and the listing rows SaveOneJob and UpdateDuplicateJob
// record when given an external id.

func seedListing(t *testing.T, db *gorm.DB, sourceID uint, externalID string, jobPostID uint) {
	t.Helper()
	listing := models.SourceListing{SourceID: sourceID, ExternalID: externalID, JobPostID: jobPostID}
	if err := db.Create(&listing).Error; err != nil {
		t.Fatalf("failed to create listing %q: %v", externalID, err)
	}
}

// listedJobID returns the job the ad is listed as, or 0 if it is not listed.
func listedJobID(t *testing.T, db *gorm.DB, sourceID uint, externalID string) uint {
	t.Helper()
	var listings []models.SourceListing
	if err := db.Where("source_id = ? AND external_id = ?", sourceID, externalID).Find(&listings).Error; err != nil {
		t.Fatalf("failed to load listing %q: %v", externalID, err)
	}
	if len(listings) == 0 {
		return 0
	}
	return listings[0].JobPostID
}

// ---------- RestampListedJob ----------

func TestStore_RestampListedJob(t *testing.T) {
	tests := []struct {
		name          string
		externalID    string
		otherSource   bool // look the ad up on the other source
		closeJob      bool // end the listed job before the look-up
		wantRestamped bool
	}{
		{name: "listed ad with an open job is re-stamped", externalID: "ad-1", wantRestamped: true},
		{name: "unlisted ad is not found", externalID: "ad-unknown"},
		{name: "listed ad whose job has closed is not found", externalID: "ad-1", closeJob: true},
		{name: "same id on another source is not found", externalID: "ad-1", otherSource: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := testutil.SetupTestDB(t)
			store := repositories.NewStore(db)
			sourceID := seedSource(t, db, "Ikman")
			otherSourceID := seedSource(t, db, "TopJobs")
			oldRunID := seedCrawlerRun(t, db)
			newRunID := seedCrawlerRun(t, db)

			jobID := seedActiveJob(t, db, "listed", 1, &sourceID, &oldRunID)
			seedListing(t, db, sourceID, "ad-1", jobID)
			if tt.closeJob {
				endJob(t, db, jobID)
			}

			lookupSource := sourceID
			if tt.otherSource {
				lookupSource = otherSourceID
			}
			restamped, err := store.RestampListedJob(context.Background(), lookupSource, tt.externalID, newRunID)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if restamped != tt.wantRestamped {
				t.Errorf("want restamped=%t, got %t", tt.wantRestamped, restamped)
			}

			wantRun := oldRunID
			if tt.wantRestamped {
				wantRun = newRunID
			}
			if run := loadMeta(t, db, jobID).CrawlerRunID; run == nil || *run != wantRun {
				t.Errorf("want job's run %d, got %v", wantRun, run)
			}
		})
	}
}

// ---------- SaveOneJob listing ----------

func TestStore_SaveOneJob_RecordsListing(t *testing.T) {
	tests := []struct {
		name       string
		externalID string
		// listedOnClosedJob lists the ad on an older, closed job first, as
		// when an ad is listed again after its job was closed.
		listedOnClosedJob bool
		wantListed        bool
	}{
		{name: "external id records the ad as the new job", externalID: "ad-1", wantListed: true},
		{name: "ad listed on a closed job is moved to the new job", externalID: "ad-1", listedOnClosedJob: true, wantListed: true},
		{name: "no external id records nothing", externalID: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := testutil.SetupTestDB(t)
			store := repositories.NewStore(db)
			seedProvince(t, db, "Western")
			sourceID := seedSource(t, db, "Rooster")

			if tt.listedOnClosedJob {
				oldJobID := seedActiveJob(t, db, "old", 1, &sourceID, nil)
				endJob(t, db, oldJobID)
				seedListing(t, db, sourceID, tt.externalID, oldJobID)
			}

			job := newJobToSave("Engineer")
			if err := store.SaveOneJob(context.Background(), job, nil, tt.externalID); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			got := listedJobID(t, db, sourceID, tt.externalID)
			if tt.wantListed && got != job.ID {
				t.Errorf("want the ad listed as job %d, got %d", job.ID, got)
			}
			if n := countRows(t, db, &models.SourceListing{}, ""); !tt.wantListed && n != 0 {
				t.Errorf("want no listing rows, got %d", n)
			}
		})
	}
}

// ---------- UpdateDuplicateJob listing ----------

func TestStore_UpdateDuplicateJob_RecordsListing(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	jobSourceID := seedSource(t, db, "TopJobs")
	adSourceID := seedSource(t, db, "Ikman")
	oldRunID := seedCrawlerRun(t, db)
	newRunID := seedCrawlerRun(t, db)

	// The matched job came from TopJobs; the ad merged into it is on Ikman.
	jobID := seedActiveJob(t, db, "matched", 1, &jobSourceID, &oldRunID)

	if err := store.UpdateDuplicateJob(context.Background(), jobID, newRunID, adSourceID, "ikman-ad"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := listedJobID(t, db, adSourceID, "ikman-ad"); got != jobID {
		t.Errorf("want the ad listed on its own source as job %d, got %d", jobID, got)
	}
	if run := loadMeta(t, db, jobID).CrawlerRunID; run == nil || *run != newRunID {
		t.Errorf("want job's run %d, got %v", newRunID, run)
	}

	// A second merge of the same ad is harmless: still one row.
	if err := store.UpdateDuplicateJob(context.Background(), jobID, newRunID, adSourceID, "ikman-ad"); err != nil {
		t.Fatalf("unexpected error on repeat: %v", err)
	}
	if n := countRows(t, db, &models.SourceListing{}, ""); n != 1 {
		t.Errorf("want 1 listing row after a repeated merge, got %d", n)
	}
}

// ---------- MarkListingsSeen ----------

func TestStore_MarkListingsSeen(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	sourceID := seedSource(t, db, "Ikman")
	otherSourceID := seedSource(t, db, "TopJobs")
	oldRunID := seedCrawlerRun(t, db)
	newRunID := seedCrawlerRun(t, db)

	jobs := map[string]uint{
		"open":      seedActiveJob(t, db, "open", 1, &sourceID, &oldRunID),
		"merged":    seedActiveJob(t, db, "merged", 1, &sourceID, &oldRunID),
		"closed":    seedActiveJob(t, db, "closed", 1, &sourceID, &oldRunID),
		"other":     seedActiveJob(t, db, "other", 1, &otherSourceID, &oldRunID),
		"not-asked": seedActiveJob(t, db, "not-asked", 1, &sourceID, &oldRunID),
	}
	endJob(t, db, jobs["closed"])
	seedListing(t, db, sourceID, "ad-open", jobs["open"])
	// Two ads merged into one job.
	seedListing(t, db, sourceID, "ad-merged-1", jobs["merged"])
	seedListing(t, db, sourceID, "ad-merged-2", jobs["merged"])
	seedListing(t, db, sourceID, "ad-closed", jobs["closed"])
	// The same id on another source must not match.
	seedListing(t, db, otherSourceID, "ad-other", jobs["other"])
	seedListing(t, db, sourceID, "ad-not-asked", jobs["not-asked"])

	found, err := store.MarkListingsSeen(context.Background(), newRunID, sourceID,
		[]string{"ad-open", "ad-merged-1", "ad-merged-2", "ad-closed", "ad-other", "ad-new"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	gotFound := map[string]bool{}
	for _, id := range found {
		gotFound[id] = true
	}
	wantFound := map[string]bool{"ad-open": true, "ad-merged-1": true, "ad-merged-2": true}
	if len(gotFound) != len(wantFound) || len(found) != len(wantFound) {
		t.Errorf("want found %v, got %v", wantFound, found)
	}
	for id := range wantFound {
		if !gotFound[id] {
			t.Errorf("want %q found, got %v", id, found)
		}
	}

	wantRun := map[string]uint{
		"open":      newRunID,
		"merged":    newRunID,
		"closed":    oldRunID,
		"other":     oldRunID,
		"not-asked": oldRunID,
	}
	for label, id := range jobs {
		if run := loadMeta(t, db, id).CrawlerRunID; run == nil || *run != wantRun[label] {
			t.Errorf("%s: want run %d, got %v", label, wantRun[label], run)
		}
	}
}

func TestStore_MarkListingsSeen_NothingListed(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	sourceID := seedSource(t, db, "Ikman")
	runID := seedCrawlerRun(t, db)

	found, err := store.MarkListingsSeen(context.Background(), runID, sourceID, []string{"ad-1", "ad-2"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(found) != 0 {
		t.Errorf("want nothing found, got %v", found)
	}
}

// ---------- Cascades ----------

func TestSourceListing_DeletedWithItsJob(t *testing.T) {
	db := testutil.SetupTestDB(t)
	sourceID := seedSource(t, db, "Ikman")
	jobID := seedActiveJob(t, db, "listed", 1, &sourceID, nil)
	seedListing(t, db, sourceID, "ad-1", jobID)

	if err := db.Delete(&models.JobPost{}, jobID).Error; err != nil {
		t.Fatalf("failed to delete job: %v", err)
	}
	if n := countRows(t, db, &models.SourceListing{}, ""); n != 0 {
		t.Errorf("want the listing deleted with its job, got %d row(s)", n)
	}
}
