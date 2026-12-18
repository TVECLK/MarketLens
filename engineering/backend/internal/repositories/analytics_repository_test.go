package repositories_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"gorm.io/gorm"

	"marketlens-go-backend/internal/models"
	"marketlens-go-backend/internal/repositories"
	"marketlens-go-backend/internal/testutil"
)

// Every analytics query only reads and should count local jobs only, so the
// tests below share one data set:
//
//	foreign job, 7 vacancies, posted in August   (August has only a foreign job)
//	local job,   3 vacancies, posted in September
//	foreign job, 5 vacancies, posted in September
//
// All three are in occupation group A, industry subclass A and the Western
// province, and share one value of every lookup (gender, formality, ...).
// Occupation group B and industry subclass B have no jobs. The local job is
// onsite and the foreign ones are remote.

type dateRange struct{ from, to time.Time }

var (
	august    = dateRange{day(8, 1), day(8, 31)}
	september = dateRange{day(9, 1), day(9, 30)}
	augToSep  = dateRange{day(8, 1), day(9, 30)}
)

func day(month time.Month, d int) time.Time {
	return time.Date(2026, month, d, 0, 0, 0, 0, time.UTC)
}

// analyticsData holds the ids the tests need from the shared data set.
type analyticsData struct {
	occ occupationChain
	ind industryChain
}

func seedAnalyticsData(t *testing.T, db *gorm.DB) analyticsData {
	t.Helper()
	occ := seedOccupationChain(t, db, day(1, 1))
	ind := seedIndustryChain(t, db, day(1, 1))

	province := seedProvince(t, db, "Western")
	// Lookup breakdowns only list rows that existed by the end of their range,
	// so these are backdated like the hierarchies.
	created := day(1, 1)
	gender := models.Gender{GenderType: "Male", CreatedAt: created}
	formality := models.Formality{FormalityType: "Formal", CreatedAt: created}
	education := models.EducationLevel{Level: "Degree", CreatedAt: created}
	experience := models.Experience{Name: "1-3 years", CreatedAt: created}
	sector := models.EmploymentSector{Sector: "Private", CreatedAt: created}
	vocational := models.VocationalEducation{Level: "NVQ 4", CreatedAt: created}
	jobType := models.JobType{Type: "Full Time"}
	employer := models.Employer{Name: "Acme"}
	skill := models.Skill{Skill: "Go"}
	for _, v := range []interface{}{&gender, &formality, &education, &experience, &sector, &vocational, &jobType, &employer, &skill} {
		mustCreate(t, db, v)
	}

	seed := func(role string, vacancies int, scope models.JobScope, mode models.WorkMode, postedAt time.Time) {
		mustCreate(t, db, &models.JobPost{
			JobRole:       role,
			WorkMode:      mode,
			NoOfVacancies: vacancies,
			EmployerID:    &employer.ID,
			JobTypeID:     &jobType.ID,
			Skills:        []models.Skill{skill},
			MetaData: models.JobMetaData{
				OccupationGroupID:     &occ.groupAID,
				IndustrySubclassID:    &ind.subclassAID,
				GeoDataID:             &province,
				GenderID:              &gender.ID,
				FormalityID:           &formality.ID,
				EducationLevelID:      &education.ID,
				ExperienceID:          &experience.ID,
				EmploymentSectorID:    &sector.ID,
				VocationalEducationID: &vocational.ID,
				JobScope:              scope,
				Country:               models.CountryNotSpecified,
				PostedAt:              postedAt,
			},
		})
	}
	seed("august foreign", 7, models.JobScopeForeign, models.WorkModeRemote, day(8, 5).Add(12*time.Hour))
	seed("september local", 3, models.JobScopeLocal, models.WorkModeOnsite, day(9, 10).Add(12*time.Hour))
	seed("september foreign", 5, models.JobScopeForeign, models.WorkModeRemote, day(9, 12).Add(12*time.Hour))

	return analyticsData{occ: occ, ind: ind}
}

// levelCase names one row of a hierarchy: the query arguments that select it.
type levelCase struct {
	name     string
	standard string
	level    string
	id       uint
}

// allLevels lists every level of both hierarchies; each has the jobs above
// somewhere beneath it.
func (d analyticsData) allLevels() []levelCase {
	return []levelCase{
		{"occupation major group", "occupation", "major-group", d.occ.majorID},
		{"occupation sub-major group", "occupation", "sub-major-group", d.occ.subMajorID},
		{"occupation minor group", "occupation", "minor-group", d.occ.minorID},
		{"occupation unit group", "occupation", "unit-group", d.occ.unitID},
		{"occupation group", "occupation", "occupation-group", d.occ.groupAID},
		{"industry sector", "industry", "industry-sector", d.ind.sectorID},
		{"industry division", "industry", "industry-division", d.ind.divisionID},
		{"industry group", "industry", "industry-group", d.ind.groupID},
		{"industry class", "industry", "industry-class", d.ind.classID},
		{"industry subclass", "industry", "industry-subclass", d.ind.subclassAID},
	}
}

// ---------- GetTotalVacancyCount ----------

func TestStore_GetTotalVacancyCount(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	seedAnalyticsData(t, db)

	tests := []struct {
		name string
		rng  dateRange
		want int64
	}{
		{"counts local jobs and leaves out foreign ones", september, 3},
		{"a range with only foreign jobs counts zero", august, 0},
		{"a range covering both months counts local jobs only", augToSep, 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := store.GetTotalVacancyCount(context.Background(), tt.rng.from, tt.rng.to)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("expected %d vacancies, got %d", tt.want, got)
			}
		})
	}
}

// ---------- GetTotalJobCountByLevel ----------

func TestStore_GetTotalJobCountByLevel(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	data := seedAnalyticsData(t, db)

	// Every level goes through buildJobPostIDsForLevel, which carries the
	// scope filter for all the breakdown queries as well.
	for _, lvl := range data.allLevels() {
		tests := []struct {
			name string
			rng  dateRange
			want int64
		}{
			{"counts local jobs and leaves out foreign ones", september, 3},
			{"a range with only foreign jobs counts zero", august, 0},
		}
		for _, tt := range tests {
			t.Run(lvl.name+": "+tt.name, func(t *testing.T) {
				got, err := store.GetTotalJobCountByLevel(context.Background(), lvl.standard, lvl.level, lvl.id, tt.rng.from, tt.rng.to)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got != tt.want {
					t.Errorf("expected %d vacancies, got %d", tt.want, got)
				}
			})
		}
	}
}

func TestStore_GetTotalJobCountByLevel_Errors(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	data := seedAnalyticsData(t, db)

	tests := []struct {
		name         string
		standard     string
		level        string
		id           uint
		wantNotFound bool // the error must be gorm.ErrRecordNotFound
	}{
		{"unknown id", "occupation", "major-group", 9999, true},
		{"unknown level", "occupation", "no-such-level", data.occ.majorID, false},
		{"industry level under the occupation standard", "occupation", "industry-sector", data.ind.sectorID, false},
		{"occupation level under the industry standard", "industry", "major-group", data.occ.majorID, false},
		{"unknown standard", "no-such-standard", "major-group", data.occ.majorID, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := store.GetTotalJobCountByLevel(context.Background(), tt.standard, tt.level, tt.id, september.from, september.to)
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			if tt.wantNotFound != errors.Is(err, gorm.ErrRecordNotFound) {
				t.Errorf("expected not-found = %v, got error: %v", tt.wantNotFound, err)
			}
		})
	}
}

// ---------- GetJobCountByStandardDateRange ----------

func TestStore_GetJobCountByStandardDateRange(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	seedAnalyticsData(t, db)

	tests := []struct {
		name     string
		standard string
		rng      dateRange
		want     int64
	}{
		{"occupation: counts local jobs and leaves out foreign ones", "occupation", september, 3},
		{"occupation: a root with only foreign jobs is still listed with zero", "occupation", august, 0},
		{"industry: counts local jobs and leaves out foreign ones", "industry", september, 3},
		{"industry: a root with only foreign jobs is still listed with zero", "industry", august, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := store.GetJobCountByStandardDateRange(context.Background(), tt.standard, tt.rng.from, tt.rng.to)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != 1 {
				t.Fatalf("expected 1 root level, got %d: %+v", len(got), got)
			}
			if got[0].OpenJobCount != tt.want {
				t.Errorf("expected %d vacancies, got %d", tt.want, got[0].OpenJobCount)
			}
		})
	}

	t.Run("unknown standard", func(t *testing.T) {
		if _, err := store.GetJobCountByStandardDateRange(context.Background(), "no-such-standard", september.from, september.to); err == nil {
			t.Error("expected an error, got nil")
		}
	})
}

// ---------- GetLevelChildren ----------

func TestStore_GetLevelChildren(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	data := seedAnalyticsData(t, db)

	// The date and scope conditions are part of the LEFT JOIN, so a child
	// without local jobs stays in the result with a zero count. Each parent
	// lists all its children: one, except where the data set has two.
	tests := []struct {
		levelCase
		wantChildLevel string
		wantChildren   int
	}{
		{data.allLevels()[0], "sub-major-group", 1},
		{data.allLevels()[1], "minor-group", 1},
		{data.allLevels()[2], "unit-group", 1},
		{data.allLevels()[3], "occupation-group", 2},
		{data.allLevels()[5], "industry-division", 1},
		{data.allLevels()[6], "industry-group", 1},
		{data.allLevels()[7], "industry-class", 1},
		{data.allLevels()[8], "industry-subclass", 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ranges := []struct {
				name string
				rng  dateRange
				want int64 // vacancies summed over all children
			}{
				{"counts local jobs and leaves out foreign ones", september, 3},
				{"children with only foreign jobs are still listed with zero", august, 0},
			}
			for _, r := range ranges {
				t.Run(r.name, func(t *testing.T) {
					got, childLevel, err := store.GetLevelChildren(context.Background(), tt.standard, tt.level, tt.id, r.rng.from, r.rng.to)
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					if childLevel != tt.wantChildLevel {
						t.Errorf("expected child level %q, got %q", tt.wantChildLevel, childLevel)
					}
					if len(got) != tt.wantChildren {
						t.Fatalf("expected %d children, got %d: %+v", tt.wantChildren, len(got), got)
					}
					var total int64
					for _, child := range got {
						total += child.OpenJobCount
					}
					if total != r.want {
						t.Errorf("expected %d vacancies across the children, got %d", r.want, total)
					}
				})
			}
		})
	}
}

func TestStore_GetLevelChildren_SplitsCountsBetweenSiblings(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	data := seedAnalyticsData(t, db)

	got, _, err := store.GetLevelChildren(context.Background(), "occupation", "unit-group", data.occ.unitID, september.from, september.to)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	counts := make(map[uint]int64, len(got))
	for _, child := range got {
		counts[child.ID] = child.OpenJobCount
	}
	want := map[uint]int64{data.occ.groupAID: 3, data.occ.groupBID: 0}
	if !reflect.DeepEqual(counts, want) {
		t.Errorf("expected counts %v (group B has no jobs but is listed), got %v", want, counts)
	}
}

func TestStore_GetLevelChildren_Errors(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	data := seedAnalyticsData(t, db)

	tests := []struct {
		name         string
		standard     string
		level        string
		id           uint
		wantNotFound bool // the error must be gorm.ErrRecordNotFound
	}{
		{"unknown id", "occupation", "major-group", 9999, true},
		{"occupation leaf level has no children", "occupation", "occupation-group", data.occ.groupAID, false},
		{"industry leaf level has no children", "industry", "industry-subclass", data.ind.subclassAID, false},
		{"industry level under the occupation standard", "occupation", "industry-sector", data.ind.sectorID, false},
		{"occupation level under the industry standard", "industry", "major-group", data.occ.majorID, false},
		{"unknown standard", "no-such-standard", "major-group", data.occ.majorID, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := store.GetLevelChildren(context.Background(), tt.standard, tt.level, tt.id, september.from, september.to)
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			if tt.wantNotFound != errors.Is(err, gorm.ErrRecordNotFound) {
				t.Errorf("expected not-found = %v, got error: %v", tt.wantNotFound, err)
			}
		})
	}
}

// ---------- Breakdowns by level ----------

// countsByName turns breakdown rows into name -> vacancy count.
func countsByName[T any](rows []T, name func(T) string, count func(T) int64) map[string]int64 {
	out := make(map[string]int64, len(rows))
	for _, r := range rows {
		out[name(r)] = count(r)
	}
	return out
}

func TestStore_BreakdownsByLevel(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	data := seedAnalyticsData(t, db)
	majorID := data.occ.majorID

	type fetch func(ctx context.Context, rng dateRange) (map[string]int64, error)

	// A lookup breakdown lists every lookup row, so the shared value stays in
	// the August result with a zero. Skills and employers list only what the
	// jobs in range use, so they are empty in August.
	tests := []struct {
		name       string
		fetch      fetch
		wantSep    map[string]int64
		wantAugust map[string]int64
	}{
		{
			name: "job type",
			fetch: func(ctx context.Context, r dateRange) (map[string]int64, error) {
				rows, err := store.GetJobTypeByLevel(ctx, "occupation", "major-group", majorID, r.from, r.to)
				return countsByName(rows, func(x models.JobTypeJobCount) string { return x.Type }, func(x models.JobTypeJobCount) int64 { return x.OpenJobCount }), err
			},
			wantSep:    map[string]int64{"Full Time": 3},
			wantAugust: map[string]int64{"Full Time": 0},
		},
		{
			name: "vocational education",
			fetch: func(ctx context.Context, r dateRange) (map[string]int64, error) {
				rows, err := store.GetVocationalEducationByLevel(ctx, "occupation", "major-group", majorID, r.from, r.to)
				return countsByName(rows, func(x models.VocationalEducationJobCount) string { return x.Level }, func(x models.VocationalEducationJobCount) int64 { return x.OpenJobCount }), err
			},
			wantSep:    map[string]int64{"NVQ 4": 3},
			wantAugust: map[string]int64{"NVQ 4": 0},
		},
		{
			name: "gender",
			fetch: func(ctx context.Context, r dateRange) (map[string]int64, error) {
				rows, err := store.GetGenderByLevel(ctx, "occupation", "major-group", majorID, r.from, r.to)
				return countsByName(rows, func(x models.GenderJobCount) string { return x.GenderType }, func(x models.GenderJobCount) int64 { return x.OpenJobCount }), err
			},
			wantSep:    map[string]int64{"Male": 3},
			wantAugust: map[string]int64{"Male": 0},
		},
		{
			name: "formality",
			fetch: func(ctx context.Context, r dateRange) (map[string]int64, error) {
				rows, err := store.GetFormalityByLevel(ctx, "occupation", "major-group", majorID, r.from, r.to)
				return countsByName(rows, func(x models.FormalityJobCount) string { return x.FormalityType }, func(x models.FormalityJobCount) int64 { return x.OpenJobCount }), err
			},
			wantSep:    map[string]int64{"Formal": 3},
			wantAugust: map[string]int64{"Formal": 0},
		},
		{
			name: "education level",
			fetch: func(ctx context.Context, r dateRange) (map[string]int64, error) {
				rows, err := store.GetEducationLevelByLevel(ctx, "occupation", "major-group", majorID, r.from, r.to)
				return countsByName(rows, func(x models.EducationLevelJobCount) string { return x.Level }, func(x models.EducationLevelJobCount) int64 { return x.OpenJobCount }), err
			},
			wantSep:    map[string]int64{"Degree": 3},
			wantAugust: map[string]int64{"Degree": 0},
		},
		{
			name: "experience",
			fetch: func(ctx context.Context, r dateRange) (map[string]int64, error) {
				rows, err := store.GetExperienceByLevel(ctx, "occupation", "major-group", majorID, r.from, r.to)
				return countsByName(rows, func(x models.ExperienceJobCount) string { return x.Name }, func(x models.ExperienceJobCount) int64 { return x.OpenJobCount }), err
			},
			wantSep:    map[string]int64{"1-3 years": 3},
			wantAugust: map[string]int64{"1-3 years": 0},
		},
		{
			name: "employment sector",
			fetch: func(ctx context.Context, r dateRange) (map[string]int64, error) {
				rows, err := store.GetEmploymentSectorByLevel(ctx, "occupation", "major-group", majorID, r.from, r.to)
				return countsByName(rows, func(x models.EmploymentSectorJobCount) string { return x.Sector }, func(x models.EmploymentSectorJobCount) int64 { return x.OpenJobCount }), err
			},
			wantSep:    map[string]int64{"Private": 3},
			wantAugust: map[string]int64{"Private": 0},
		},
		{
			name: "province",
			fetch: func(ctx context.Context, r dateRange) (map[string]int64, error) {
				rows, err := store.GetProvinceByLevel(ctx, "occupation", "major-group", majorID, r.from, r.to)
				return countsByName(rows, func(x models.ProvinceJobCount) string { return x.Province }, func(x models.ProvinceJobCount) int64 { return x.OpenJobCount }), err
			},
			wantSep:    map[string]int64{"Western": 3},
			wantAugust: map[string]int64{"Western": 0},
		},
		{
			name: "skills",
			fetch: func(ctx context.Context, r dateRange) (map[string]int64, error) {
				rows, _, err := store.GetAllSkillsByOccupationLevel(ctx, "major-group", majorID, r.from, r.to, 0, 0)
				return countsByName(rows, func(x models.SkillDemand) string { return x.Skill }, func(x models.SkillDemand) int64 { return x.OpenJobCount }), err
			},
			wantSep:    map[string]int64{"Go": 3},
			wantAugust: map[string]int64{},
		},
		{
			name: "hiring employers",
			fetch: func(ctx context.Context, r dateRange) (map[string]int64, error) {
				rows, err := store.GetHiringEmployersByOccupationLevel(ctx, "major-group", majorID, r.from, r.to, 10)
				return countsByName(rows, func(x models.EmployerDemand) string { return x.Name }, func(x models.EmployerDemand) int64 { return x.OpenJobCount }), err
			},
			wantSep:    map[string]int64{"Acme": 3},
			wantAugust: map[string]int64{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name+": counts local jobs and leaves out foreign ones", func(t *testing.T) {
			got, err := tt.fetch(context.Background(), september)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.wantSep) {
				t.Errorf("expected %v, got %v", tt.wantSep, got)
			}
		})
		t.Run(tt.name+": a range with only foreign jobs counts zero", func(t *testing.T) {
			got, err := tt.fetch(context.Background(), august)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.wantAugust) {
				t.Errorf("expected %v, got %v", tt.wantAugust, got)
			}
		})
	}
}

// ---------- GetRemoteOnSiteHybridByLevel ----------

func TestStore_GetRemoteOnSiteHybridByLevel(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	data := seedAnalyticsData(t, db)

	// The foreign jobs are remote, so they would show up as remote vacancies
	// if the scope filter were missing.
	tests := []struct {
		name string
		rng  dateRange
		want models.RemoteOnSiteHybridCount
	}{
		{"counts local jobs and leaves out foreign ones", september, models.RemoteOnSiteHybridCount{OnSiteCount: 3}},
		{"a range with only foreign jobs counts zero", august, models.RemoteOnSiteHybridCount{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := store.GetRemoteOnSiteHybridByLevel(context.Background(), "occupation", "major-group", data.occ.majorID, tt.rng.from, tt.rng.to)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("expected %+v, got %+v", tt.want, got)
			}
		})
	}
}

// ---------- GetDashboardCardData ----------

func TestStore_GetDashboardCardData_CountsLocalJobsOnly(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	seedAnalyticsData(t, db)

	got, err := store.GetDashboardCardData(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The all-time count has no date range: the August foreign job (7) and the
	// September foreign job (5) are both left out.
	if got.AllTimeVacancyCount != 3 {
		t.Errorf("expected 3 all-time vacancies (local jobs only), got %d", got.AllTimeVacancyCount)
	}
}

// ---------- GetAllSkillsByOccupationLevel pagination ----------

func TestStore_GetAllSkillsByOccupationLevel_Pagination(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	data := seedAnalyticsData(t, db)

	// The data set uses one skill. The total counts skills, not pages.
	tests := []struct {
		name      string
		limit     int
		offset    int
		wantSkill []string
	}{
		{"first page", 1, 0, []string{"Go"}},
		{"page past the last skill is empty", 1, 1, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, total, err := store.GetAllSkillsByOccupationLevel(context.Background(), "major-group", data.occ.majorID, september.from, september.to, tt.limit, tt.offset)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if total != 1 {
				t.Errorf("expected a total of 1 skill, got %d", total)
			}
			var names []string
			for _, s := range got {
				names = append(names, s.Skill)
			}
			if !reflect.DeepEqual(names, tt.wantSkill) {
				t.Errorf("expected skills %v, got %v", tt.wantSkill, names)
			}
		})
	}
}

// ---------- Database failures ----------

func TestStore_Analytics_DatabaseFailure(t *testing.T) {
	db := testutil.SetupTestDB(t)
	store := repositories.NewStore(db)
	data := seedAnalyticsData(t, db)

	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("failed to get generic sql.DB: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("failed to close the database: %v", err)
	}

	ctx := context.Background()
	tests := []struct {
		name string
		call func() error
	}{
		{"GetTotalVacancyCount", func() error {
			_, err := store.GetTotalVacancyCount(ctx, september.from, september.to)
			return err
		}},
		{"GetDashboardCardData", func() error {
			_, err := store.GetDashboardCardData(ctx)
			return err
		}},
		{"GetJobCountByStandardDateRange", func() error {
			_, err := store.GetJobCountByStandardDateRange(ctx, "occupation", september.from, september.to)
			return err
		}},
		{"GetTotalJobCountByLevel", func() error {
			_, err := store.GetTotalJobCountByLevel(ctx, "occupation", "major-group", data.occ.majorID, september.from, september.to)
			return err
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.call(); err == nil {
				t.Error("expected an error from the closed database, got nil")
			}
		})
	}
}
