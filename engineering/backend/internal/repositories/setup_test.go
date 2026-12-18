package repositories_test

import (
	"testing"
	"time"

	"gorm.io/gorm"

	"marketlens-go-backend/internal/models"
)

// Seed and query helpers for the repositories package. The DB itself
// comes from testutil.SetupTestDB, shared with other packages' tests. The
// file name ends in _test.go so none of this is compiled into the
// production binary.

// ---------- Seed and query helpers ----------

// seedSource creates an active auto (crawler) source.
func seedSource(t *testing.T, db *gorm.DB, name string) uint {
	t.Helper()
	return seedSourceOf(t, db, name, models.SourceTypeAuto, true)
}

func seedSourceOf(t *testing.T, db *gorm.DB, name string, sourceType models.SourceType, isActive bool) uint {
	t.Helper()
	src := models.Source{Name: name, Type: sourceType}
	if err := db.Create(&src).Error; err != nil {
		t.Fatalf("failed to create source %q: %v", name, err)
	}
	// Set separately: Create skips is_active = false because of its default:true tag.
	if err := db.Model(&src).Update("is_active", isActive).Error; err != nil {
		t.Fatalf("failed to set is_active on source %q: %v", name, err)
	}
	return src.ID
}

func seedCrawlerRun(t *testing.T, db *gorm.DB) uint {
	t.Helper()
	run := models.CrawlerRun{Status: "RUNNING"}
	if err := db.Create(&run).Error; err != nil {
		t.Fatalf("failed to create crawler run: %v", err)
	}
	return run.ID
}

// seedActiveJob creates an active (end_date IS NULL) job with the given number
// of vacancies for the given source and crawler run, with one LSH row per bucket
// key. A nil sourceID or runID leaves that column NULL.
func seedActiveJob(t *testing.T, db *gorm.DB, role string, noOfVacancies int, sourceID, runID *uint, bucketKeys ...string) uint {
	t.Helper()
	job := models.JobPost{
		JobRole:       role,
		WorkMode:      models.WorkModeOnsite,
		NoOfVacancies: noOfVacancies,
		MetaData: models.JobMetaData{
			SourceID:     sourceID,
			CrawlerRunID: runID,
			PostedAt:     time.Now(),
		},
	}
	if err := db.Create(&job).Error; err != nil {
		t.Fatalf("failed to create job %q: %v", role, err)
	}
	for i, key := range bucketKeys {
		lsh := models.LshIndex{BucketKey: key, BandNo: i, JobPostID: job.ID}
		if err := db.Create(&lsh).Error; err != nil {
			t.Fatalf("failed to create lsh row %q for job %q: %v", key, role, err)
		}
	}
	return job.ID
}

func endJob(t *testing.T, db *gorm.DB, jobID uint) {
	t.Helper()
	now := time.Now()
	if err := db.Model(&models.JobMetaData{}).
		Where("job_post_id = ?", jobID).
		Update("end_date", &now).Error; err != nil {
		t.Fatalf("failed to end job %d: %v", jobID, err)
	}
}

func loadMeta(t *testing.T, db *gorm.DB, jobID uint) models.JobMetaData {
	t.Helper()
	var meta models.JobMetaData
	if err := db.Where("job_post_id = ?", jobID).First(&meta).Error; err != nil {
		t.Fatalf("failed to load meta data for job %d: %v", jobID, err)
	}
	return meta
}

func countRows(t *testing.T, db *gorm.DB, model interface{}, query string, args ...interface{}) int64 {
	t.Helper()
	var n int64
	tx := db.Model(model)
	if query != "" {
		tx = tx.Where(query, args...)
	}
	if err := tx.Count(&n).Error; err != nil {
		t.Fatalf("failed to count rows: %v", err)
	}
	return n
}

func jobIDs(jobs []models.JobPost) map[uint]bool {
	ids := make(map[uint]bool, len(jobs))
	for _, j := range jobs {
		ids[j.ID] = true
	}
	return ids
}

func seedProvince(t *testing.T, db *gorm.DB, province string) uint {
	t.Helper()
	geo := models.GeoData{Province: province}
	if err := db.Create(&geo).Error; err != nil {
		t.Fatalf("failed to create geo data %q: %v", province, err)
	}
	return geo.ID
}

// occupationChain holds the ids of one occupation hierarchy, one row per level,
// with two occupation groups that share a unit group.
type occupationChain struct {
	majorID, subMajorID, minorID, unitID, groupAID, groupBID uint
}

// seedOccupationChain creates the hierarchy with every row created at
// createdAt. Analytics queries only list levels that existed by the end of
// their date range, so callers backdate it to before that range.
func seedOccupationChain(t *testing.T, db *gorm.DB, createdAt time.Time) occupationChain {
	t.Helper()
	major := models.MajorGroup{Name: "Managers", Code: "1", CreatedAt: createdAt}
	mustCreate(t, db, &major)
	subMajor := models.SubMajorGroup{MajorGroupID: major.ID, Name: "Sub major", Code: "11", CreatedAt: createdAt}
	mustCreate(t, db, &subMajor)
	minor := models.MinorGroup{SubMajorGroupID: subMajor.ID, Name: "Minor", Code: "111", CreatedAt: createdAt}
	mustCreate(t, db, &minor)
	unit := models.UnitGroup{MinorGroupID: minor.ID, Name: "Unit", Code: "1111", CreatedAt: createdAt}
	mustCreate(t, db, &unit)
	groupA := models.OccupationGroup{UnitGroupID: unit.ID, Name: "Group A", Code: "11111", CreatedAt: createdAt}
	mustCreate(t, db, &groupA)
	groupB := models.OccupationGroup{UnitGroupID: unit.ID, Name: "Group B", Code: "11112", CreatedAt: createdAt}
	mustCreate(t, db, &groupB)
	return occupationChain{
		majorID: major.ID, subMajorID: subMajor.ID, minorID: minor.ID,
		unitID: unit.ID, groupAID: groupA.ID, groupBID: groupB.ID,
	}
}

// industryChain holds the ids of one industry hierarchy, one row per level,
// with two subclasses that share a class.
type industryChain struct {
	sectorID, divisionID, groupID, classID, subclassAID, subclassBID uint
}

// seedIndustryChain creates the hierarchy the way seedOccupationChain does.
func seedIndustryChain(t *testing.T, db *gorm.DB, createdAt time.Time) industryChain {
	t.Helper()
	sector := models.IndustrySector{Name: "Services", Code: "S", CreatedAt: createdAt}
	mustCreate(t, db, &sector)
	division := models.IndustryDivision{IndustrySectorID: sector.ID, Name: "Division", Code: "10", CreatedAt: createdAt}
	mustCreate(t, db, &division)
	group := models.IndustryGroup{IndustryDivisionID: division.ID, Name: "Group", Code: "101", CreatedAt: createdAt}
	mustCreate(t, db, &group)
	class := models.IndustryClass{IndustryGroupID: group.ID, Name: "Class", Code: "1011", CreatedAt: createdAt}
	mustCreate(t, db, &class)
	subclassA := models.IndustrySubclass{IndustryClassID: class.ID, Name: "Subclass A", Code: "10111", CreatedAt: createdAt}
	mustCreate(t, db, &subclassA)
	subclassB := models.IndustrySubclass{IndustryClassID: class.ID, Name: "Subclass B", Code: "10112", CreatedAt: createdAt}
	mustCreate(t, db, &subclassB)
	return industryChain{
		sectorID: sector.ID, divisionID: division.ID, groupID: group.ID, classID: class.ID,
		subclassAID: subclassA.ID, subclassBID: subclassB.ID,
	}
}

func mustCreate(t *testing.T, db *gorm.DB, v interface{}) {
	t.Helper()
	if err := db.Create(v).Error; err != nil {
		t.Fatalf("failed to create %T: %v", v, err)
	}
}
