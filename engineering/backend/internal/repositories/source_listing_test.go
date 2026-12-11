package repositories_test

import (
	"context"
	"sync"
	"testing"

	"gorm.io/gorm"

	"marketlens-go-backend/internal/models"
	"marketlens-go-backend/internal/repositories"
	"marketlens-go-backend/internal/testutil"
)

// Tests for the source_listing writes and reads made by batch-save:
// RestampListedJob, and the listing rows SaveListedJob and UpdateListedDuplicateJob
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

// ---------- SaveListedJob listing ----------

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
			if err := store.SaveListedJob(context.Background(), job, nil, tt.externalID); err != nil {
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

// ---------- UpdateListedDuplicateJob listing ----------

func TestStore_UpdateDuplicateJob_RecordsListing(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	jobSourceID := seedSource(t, db, "TopJobs")
	adSourceID := seedSource(t, db, "Ikman")
	oldRunID := seedCrawlerRun(t, db)
	newRunID := seedCrawlerRun(t, db)

	// The matched job came from TopJobs; the ad merged into it is on Ikman.
	jobID := seedActiveJob(t, db, "matched", 1, &jobSourceID, &oldRunID)

	if err := store.UpdateListedDuplicateJob(context.Background(), jobID, newRunID, adSourceID, "ikman-ad"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := listedJobID(t, db, adSourceID, "ikman-ad"); got != jobID {
		t.Errorf("want the ad listed on its own source as job %d, got %d", jobID, got)
	}
	if run := loadMeta(t, db, jobID).CrawlerRunID; run == nil || *run != newRunID {
		t.Errorf("want job's run %d, got %v", newRunID, run)
	}

	// A second merge of the same ad is harmless: still one row.
	if err := store.UpdateListedDuplicateJob(context.Background(), jobID, newRunID, adSourceID, "ikman-ad"); err != nil {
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

// ---------- Repeated and concurrent saves of one ad ----------

// newListedJobToSave is newJobToSave stamped with crawlerRunID, as ingestion
// builds it.
func newListedJobToSave(role string, crawlerRunID uint) *models.JobPost {
	job := newJobToSave(role)
	job.MetaData.CrawlerRunID = &crawlerRunID
	return job
}

// Two requests for one ad can both miss RestampListedJob before either
// commits. The later SaveListedJob must then find the earlier one's job rather
// than insert a second.
func TestStore_SaveOneJob_AdAlreadyListedIsNotSavedAgain(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	seedProvince(t, db, "Western")
	sourceID := seedSource(t, db, "Rooster")
	firstRunID := seedCrawlerRun(t, db)
	secondRunID := seedCrawlerRun(t, db)

	first := newListedJobToSave("Engineer", firstRunID)
	if err := store.SaveListedJob(context.Background(), first, nil, "ad-1"); err != nil {
		t.Fatalf("first save: %v", err)
	}
	second := newListedJobToSave("Engineer", secondRunID)
	if err := store.SaveListedJob(context.Background(), second, nil, "ad-1"); err != nil {
		t.Fatalf("second save: %v", err)
	}

	if n := countRows(t, db, &models.JobPost{}, ""); n != 1 {
		t.Fatalf("want 1 job after saving one ad twice, got %d", n)
	}
	if second.ID != 0 {
		t.Errorf("want the second job left unsaved (id 0), got id %d", second.ID)
	}
	if got := listedJobID(t, db, sourceID, "ad-1"); got != first.ID {
		t.Errorf("want the ad still listed as job %d, got %d", first.ID, got)
	}
	if run := loadMeta(t, db, first.ID).CrawlerRunID; run == nil || *run != secondRunID {
		t.Errorf("want the listed job re-stamped with run %d, got %v", secondRunID, run)
	}
}

// The same race with the saves truly concurrent: however they interleave,
// one ad is one open job.
func TestStore_SaveOneJob_ConcurrentSavesOfOneAdInsertOneJob(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	seedProvince(t, db, "Western")
	sourceID := seedSource(t, db, "Rooster")
	runID := seedCrawlerRun(t, db)

	const saves = 8
	var wg sync.WaitGroup
	errs := make(chan error, saves)
	start := make(chan struct{})
	for i := 0; i < saves; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- store.SaveListedJob(context.Background(), newListedJobToSave("Engineer", runID), nil, "ad-1")
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	if n := countRows(t, db, &models.JobMetaData{}, "end_date IS NULL"); n != 1 {
		t.Fatalf("want 1 open job after %d concurrent saves of one ad, got %d", saves, n)
	}
	var job models.JobPost
	if err := db.First(&job).Error; err != nil {
		t.Fatalf("loading job: %v", err)
	}
	if got := listedJobID(t, db, sourceID, "ad-1"); got != job.ID {
		t.Errorf("want the ad listed as job %d, got %d", job.ID, got)
	}
}

// A save and a merge of one ad can race the same way: the merge's duplicate
// check ran before the save committed. The merge must leave the ad on the
// saved job, or that job would stay open with no ad pointing at it.
func TestStore_UpdateDuplicateJob_AdListedOnAnotherOpenJob(t *testing.T) {
	tests := []struct {
		name string
		// closeListed ends the listed job first, as when an ad comes back
		// after reconciliation closed its job (and kept the row, say).
		closeListed bool
		wantOnMatch bool
	}{
		{name: "open listed job keeps the ad and is re-stamped"},
		{name: "ad listed on a closed job moves to the matched job", closeListed: true, wantOnMatch: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := testutil.SetupTestDB(t)
			store := repositories.NewStore(db)
			sourceID := seedSource(t, db, "Ikman")
			oldRunID := seedCrawlerRun(t, db)
			newRunID := seedCrawlerRun(t, db)

			listedID := seedActiveJob(t, db, "listed", 1, &sourceID, &oldRunID)
			matchedID := seedActiveJob(t, db, "matched", 1, &sourceID, &oldRunID)
			seedListing(t, db, sourceID, "ad-1", listedID)
			if tt.closeListed {
				endJob(t, db, listedID)
			}

			if err := store.UpdateListedDuplicateJob(context.Background(), matchedID, newRunID, sourceID, "ad-1"); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			wantListed, wantStamped, wantUntouched := listedID, listedID, matchedID
			if tt.wantOnMatch {
				wantListed, wantStamped, wantUntouched = matchedID, matchedID, listedID
			}
			if got := listedJobID(t, db, sourceID, "ad-1"); got != wantListed {
				t.Errorf("want the ad listed as job %d, got %d", wantListed, got)
			}
			if run := loadMeta(t, db, wantStamped).CrawlerRunID; run == nil || *run != newRunID {
				t.Errorf("want job %d re-stamped with run %d, got %v", wantStamped, newRunID, run)
			}
			if run := loadMeta(t, db, wantUntouched).CrawlerRunID; run == nil || *run != oldRunID {
				t.Errorf("want job %d left on run %d, got %v", wantUntouched, oldRunID, run)
			}
		})
	}
}
