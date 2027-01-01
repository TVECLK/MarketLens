package ingestion_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"marketlens-go-backend/internal/ingestion"
	"marketlens-go-backend/internal/ingestion/mocks"
	"marketlens-go-backend/internal/models"
)

// loadJobs returns every saved job, oldest first, with the relations the
// assertions read.
func loadJobs(t *testing.T, db *gorm.DB) []models.JobPost {
	t.Helper()

	var jobs []models.JobPost
	if err := db.Preload("MetaData").Preload("MetaData.Country").Preload("JobType").Preload("Skills").Order("id ASC").Find(&jobs).Error; err != nil {
		t.Fatalf("loading saved jobs: %v", err)
	}
	return jobs
}

// extractionResponder returns content for any prompt that looks like the
// extraction call (starts with the instruction template's opening line),
// and a classifier pick (mocks.FirstListedID) for anything else.
func extractionResponder(content string) mocks.Responder {
	return func(prompt string) string {
		if strings.HasPrefix(prompt, "Extract structural data from") {
			return content
		}
		return `{"id": ` + itoa(mocks.FirstListedID(prompt)) + `}`
	}
}

// validExtractionJSON is a complete, valid extraction response reused by
// tests that don't care about the extracted content itself.
const validExtractionJSON = `{
	"job_type": {"type": "Full Time"},
	"work_mode": "onsite",
	"no_of_vacancies": 1,
	"meta_data": {
		"geo_data": {"province": "Western"},
		"posted_at": "2026-09-01T00:00:00Z",
		"confidence_score": 0.9,
		"formality_id": 1,
		"gender_id": 3,
		"vocational_education_id": 1,
		"employment_sector_id": 1,
		"education_level_id": 3,
		"experience_id": 2
	},
	"skills": [{"skill": "Go"}]
}`

func rawJob(jobID, employer, role, location, description, source string, crawlerRunID uint) ingestion.RawJobInput {
	return ingestion.RawJobInput{
		JobID:        jobID,
		Employer:     employer,
		JobRole:      role,
		Location:     location,
		Description:  description,
		CrawlerRunID: crawlerRunID,
		Source:       source,
	}
}

// ceylonJob is the job several cases ingest first, so a reworded repost
// of it (ceylonRepost) is detected as a duplicate.
var (
	ceylonJob = rawJob("seed-1", "Ceylon Software Solutions", "Senior Backend Engineer", "Colombo 03, Sri Lanka",
		"Go, PostgreSQL and Docker experience required for our growing backend team.", "Ikman", 100)
	ceylonRepost = rawJob("dup-1", "Ceylon Software Solutions", "Senior Backend Engineer", "Colombo 03",
		"Go, PostgreSQL, and Docker experience required for our growing backend team!", "Ikman", 200)
)

// TestProcessBatch_Succeeds covers batches where every job is handled
// without a failure: the saved rows (and what was left unsaved) are what
// differ between cases.
func TestProcessBatch_Succeeds(t *testing.T) {
	tests := []struct {
		name    string
		respond mocks.Responder
		seed    []ingestion.RawJobInput // ingested first, to act as "already saved by a previous crawl"
		batch   []ingestion.RawJobInput
		// wantJobs is the total number of job rows after seed + batch.
		wantJobs int
		check    func(t *testing.T, jobs []models.JobPost)
	}{
		{
			name: "duplicate updates the existing job while a new job is extracted and saved",
			respond: extractionResponder(`{
				"job_type": {"type": "Full Time"},
				"work_mode": "onsite",
				"no_of_vacancies": 2,
				"meta_data": {
					"geo_data": {"province": "Western"},
					"posted_at": "2026-09-01T00:00:00Z",
					"confidence_score": 0.92,
					"formality_id": 1,
					"gender_id": 3,
					"vocational_education_id": 1,
					"employment_sector_id": 1,
					"education_level_id": 3,
					"experience_id": 2
				},
				"skills": [{"skill": "Go"}, {"skill": "PostgreSQL"}]
			}`),
			seed: []ingestion.RawJobInput{ceylonJob},
			batch: []ingestion.RawJobInput{
				ceylonRepost,
				rawJob("new-1", "Lanka Retail Group", "Store Manager", "Kandy, Sri Lanka",
					"Manage daily operations, staff scheduling, and inventory for our flagship retail outlet.", "TopJobs", 200),
			},
			wantJobs: 2, // the setup job + the new one; the repost adds nothing
			check: func(t *testing.T, jobs []models.JobPost) {
				// The duplicate re-stamps the original job with the new run.
				if run := jobs[0].MetaData.CrawlerRunID; run == nil || *run != 200 {
					t.Errorf("expected the duplicate to update the original job's CrawlerRunID to 200, got %v", run)
				}

				// The new job is fully extracted and classified.
				var saved *models.JobPost
				for i := range jobs {
					if jobs[i].Location == "Kandy, Sri Lanka" {
						saved = &jobs[i]
					}
				}
				if saved == nil {
					t.Fatal("new job (Kandy, Sri Lanka) not found among saved jobs")
				}
				if saved.JobType == nil || saved.JobType.Type != "Full Time" {
					t.Errorf("expected extracted job_type Full Time, got %+v", saved.JobType)
				}
				if len(saved.Skills) != 2 {
					t.Errorf("expected 2 extracted skills, got %d", len(saved.Skills))
				}
				if id := saved.MetaData.IndustrySubclassID; id == nil || *id != 62011 {
					t.Errorf("expected classified industry subclass id 62011, got %v", id)
				}
				if id := saved.MetaData.OccupationGroupID; id == nil || *id != 25121 {
					t.Errorf("expected classified occupation group id 25121, got %v", id)
				}
				if len(saved.MetaData.MinhashSignature) == 0 {
					t.Error("expected a stored MinHash signature on the new job")
				}
			},
		},
		{
			// Omitted ids and classifier misses must be stored as NULL, not as
			// a 0 that would break the foreign key.
			name: "omitted fields and classifier misses become nil, not a zero id",
			respond: func(prompt string) string {
				if strings.HasPrefix(prompt, "Extract structural data from") {
					return `{
						"job_type": {"type": "Full Time"},
						"no_of_vacancies": 1,
						"meta_data": {
							"geo_data": {"province": "Western"},
							"posted_at": "2026-09-01T00:00:00Z",
							"confidence_score": 0.5
						},
						"skills": []
					}`
				}
				return `{"id": 0}`
			},
			batch: []ingestion.RawJobInput{
				rawJob("job-1", "Test Co", "Tester", "Colombo", "Testing incomplete extraction handling", "Test", 1),
			},
			wantJobs: 1,
			check: func(t *testing.T, jobs []models.JobPost) {
				meta := jobs[0].MetaData
				if meta.FormalityID != nil {
					t.Errorf("expected FormalityID nil, got pointer to %d", *meta.FormalityID)
				}
				if meta.GenderID != nil {
					t.Errorf("expected GenderID nil, got pointer to %d", *meta.GenderID)
				}
				if meta.IndustrySubclassID != nil {
					t.Errorf("expected IndustrySubclassID nil, got pointer to %d", *meta.IndustrySubclassID)
				}
				if meta.OccupationGroupID != nil {
					t.Errorf("expected OccupationGroupID nil, got pointer to %d", *meta.OccupationGroupID)
				}
				if jobs[0].WorkMode != models.WorkModeOnsite {
					t.Errorf("expected WorkMode to default to 'onsite' when omitted, got %q", jobs[0].WorkMode)
				}
			},
		},
		{
			// A foreign job keeps its country, and carries no province even if
			// the LLM returned one.
			name: "foreign job stores its country and job market and has no province",
			respond: extractionResponder(strings.Replace(validExtractionJSON,
				`"geo_data": {"province": "Western"},`,
				`"geo_data": {"province": "Western"}, "country_code": "AE", "job_market": "foreign",`, 1)),
			batch: []ingestion.RawJobInput{
				rawJob("job-1", "Gulf Hospitality", "Hotel Waiter", "Dubai", "Overseas hotel vacancy recruited through a Colombo agency.", "Test", 1),
			},
			wantJobs: 1,
			check: func(t *testing.T, jobs []models.JobPost) {
				meta := jobs[0].MetaData
				if meta.JobMarket != models.JobMarketForeign {
					t.Errorf("expected JobMarket foreign, got %q", meta.JobMarket)
				}
				if meta.Country == nil || meta.Country.Code != "AE" {
					t.Errorf("expected the AE country, got %+v", meta.Country)
				}
				if meta.GeoDataID != nil {
					t.Errorf("expected no province for a foreign job, got GeoDataID %d", *meta.GeoDataID)
				}
			},
		},
		{
			// The country code decides the market, so the LLM's "local" is
			// overridden. The job is still saved, and as a foreign job it has no
			// province even though the LLM returned one.
			name: "a local job market with a foreign country is saved as foreign",
			respond: extractionResponder(strings.Replace(validExtractionJSON,
				`"geo_data": {"province": "Western"},`,
				`"geo_data": {"province": "Western"}, "country_code": "GB", "job_market": "local",`, 1)),
			batch: []ingestion.RawJobInput{
				rawJob("job-1", "London Care", "Care Assistant", "London", "Care vacancy that the LLM wrongly called local.", "Test", 1),
			},
			wantJobs: 1,
			check: func(t *testing.T, jobs []models.JobPost) {
				meta := jobs[0].MetaData
				if meta.JobMarket != models.JobMarketForeign {
					t.Errorf("expected JobMarket foreign, got %q", meta.JobMarket)
				}
				if meta.Country == nil || meta.Country.Code != "GB" {
					t.Errorf("expected the GB country, got %+v", meta.Country)
				}
				if meta.GeoDataID != nil {
					t.Errorf("expected no province for a foreign job, got GeoDataID %d", *meta.GeoDataID)
				}
			},
		},
		{
			// The country code decides the market the other way too, and a Sri
			// Lankan job keeps its province.
			name: "a foreign job market with Sri Lanka is saved as local",
			respond: extractionResponder(strings.Replace(validExtractionJSON,
				`"geo_data": {"province": "Western"},`,
				`"geo_data": {"province": "Western"}, "country_code": "LK", "job_market": "foreign",`, 1)),
			batch: []ingestion.RawJobInput{
				rawJob("job-1", "Colombo Foods", "Cook", "Colombo", "Colombo vacancy that the LLM wrongly called foreign.", "Test", 1),
			},
			wantJobs: 1,
			check: func(t *testing.T, jobs []models.JobPost) {
				meta := jobs[0].MetaData
				if meta.JobMarket != models.JobMarketLocal {
					t.Errorf("expected JobMarket local, got %q", meta.JobMarket)
				}
				if meta.Country == nil || meta.Country.Code != "LK" {
					t.Errorf("expected the LK country, got %+v", meta.Country)
				}
				if meta.GeoDataID == nil {
					t.Error("expected the Western province to be kept for a local job")
				}
			},
		},
		{
			// The LLM gave a code but no usable job market, so the job market follows the code.
			name: "job market is derived from the country code when the LLM omits it",
			respond: extractionResponder(strings.Replace(validExtractionJSON,
				`"geo_data": {"province": "Western"},`,
				`"geo_data": {"province": ""}, "country_code": "ae",`, 1)),
			batch: []ingestion.RawJobInput{
				rawJob("job-1", "Gulf Hospitality", "Hotel Waiter", "Dubai", "Overseas hotel vacancy with a lower-case country code.", "Test", 1),
			},
			wantJobs: 1,
			check: func(t *testing.T, jobs []models.JobPost) {
				meta := jobs[0].MetaData
				if meta.JobMarket != models.JobMarketForeign {
					t.Errorf("expected JobMarket foreign, got %q", meta.JobMarket)
				}
				if meta.Country == nil || meta.Country.Code != "AE" {
					t.Errorf("expected the lower-case code to resolve to the AE country, got %+v", meta.Country)
				}
			},
		},
		{
			// Fields the LLM left out fall back to local with no country, so the
			// insert never fails on the NOT NULL job_market column.
			name:    "omitted country code and job market become local with no country",
			respond: extractionResponder(validExtractionJSON),
			batch: []ingestion.RawJobInput{
				rawJob("job-1", "Test Co", "Tester", "Colombo", "Testing missing country handling", "Test", 1),
			},
			wantJobs: 1,
			check: func(t *testing.T, jobs []models.JobPost) {
				meta := jobs[0].MetaData
				if meta.JobMarket != models.JobMarketLocal {
					t.Errorf("expected JobMarket local, got %q", meta.JobMarket)
				}
				if meta.CountryID != nil {
					t.Errorf("expected no country, got CountryID %d", *meta.CountryID)
				}
				if meta.GeoDataID == nil {
					t.Error("expected the local job to keep its province")
				}
			},
		},
		{
			// A code that is not in the country table must not fail the job: the
			// job is saved with no country.
			name: "unknown country code saves the job with no country",
			respond: extractionResponder(strings.Replace(validExtractionJSON,
				`"geo_data": {"province": "Western"},`,
				`"geo_data": {"province": "Western"}, "country_code": "QQ", "job_market": "foreign",`, 1)),
			batch: []ingestion.RawJobInput{
				rawJob("job-1", "Test Co", "Tester", "Somewhere", "Testing a country code that is not in the country table.", "Test", 1),
			},
			wantJobs: 1,
			check: func(t *testing.T, jobs []models.JobPost) {
				meta := jobs[0].MetaData
				if meta.CountryID != nil {
					t.Errorf("expected no country for an unknown code, got CountryID %d", *meta.CountryID)
				}
				if meta.JobMarket != models.JobMarketForeign {
					t.Errorf("expected the LLM's foreign market to be kept, got %q", meta.JobMarket)
				}
			},
		},
		{
			// A placeholder is not a country, so it must not decide the market:
			// the LLM's "local" stands and the job is not turned foreign.
			name: "a placeholder country code does not make the job foreign",
			respond: extractionResponder(strings.Replace(validExtractionJSON,
				`"geo_data": {"province": "Western"},`,
				`"geo_data": {"province": "Western"}, "country_code": "ZZ", "job_market": "local",`, 1)),
			batch: []ingestion.RawJobInput{
				rawJob("job-1", "Test Co", "Tester", "Colombo", "Testing a placeholder country code that names no country.", "Test", 1),
			},
			wantJobs: 1,
			check: func(t *testing.T, jobs []models.JobPost) {
				meta := jobs[0].MetaData
				if meta.JobMarket != models.JobMarketLocal {
					t.Errorf("expected JobMarket local, got %q", meta.JobMarket)
				}
				if meta.CountryID != nil {
					t.Errorf("expected no country, got CountryID %d", *meta.CountryID)
				}
				if meta.GeoDataID == nil {
					t.Error("expected the local job to keep its province")
				}
			},
		},
		{
			name: "extraction response wrapped in a markdown code fence",
			respond: extractionResponder("```json\n" +
				strings.Replace(validExtractionJSON, `"onsite"`, `"remote"`, 1) + "\n```"),
			batch: []ingestion.RawJobInput{
				rawJob("job-1", "Fence Test Co", "Remote Analyst", "Colombo", "A job whose extraction response is wrapped in a markdown code fence.", "Test", 1),
			},
			wantJobs: 1,
			check: func(t *testing.T, jobs []models.JobPost) {
				if jobs[0].WorkMode != models.WorkModeRemote {
					t.Errorf("expected WorkMode 'remote' parsed from the fenced response, got %q", jobs[0].WorkMode)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := setupDB(t)
			svc := newIngestionService(t, db, tt.respond)

			if len(tt.seed) > 0 {
				if failed := svc.ProcessBatch(context.Background(), tt.seed); len(failed) != 0 {
					t.Fatalf("seeding failed: %+v", failed)
				}
			}
			if failed := svc.ProcessBatch(context.Background(), tt.batch); len(failed) != 0 {
				t.Fatalf("ProcessBatch failed: %+v", failed)
			}

			jobs := loadJobs(t, db)
			if len(jobs) != tt.wantJobs {
				t.Fatalf("expected %d job(s) saved, got %d", tt.wantJobs, len(jobs))
			}
			tt.check(t, jobs)
		})
	}
}

// TestProcessBatch_Failures covers batches where some jobs fail: which
// status each failure maps to (4xx = don't retry, 503 = retry), and that
// the jobs that didn't fail were still saved.
func TestProcessBatch_Failures(t *testing.T) {
	tests := []struct {
		name    string
		respond mocks.Responder // nil means extractionResponder(validExtractionJSON)
		seed    []ingestion.RawJobInput
		// setup runs after seeding and before the batch, to break something.
		setup func(t *testing.T, db *gorm.DB)
		batch []ingestion.RawJobInput
		// wantFailures maps JobID to the status code it must fail with. Any
		// job not listed must not fail.
		wantFailures map[string]int
		// wantJobs is the total number of job rows after seed + batch.
		wantJobs int
	}{
		{
			// The critical batch requirement: one job's extraction failure
			// must not abort the rest. job-2's response is garbage; job-1 and
			// job-3 must still be saved.
			name: "extraction failure on one job does not stop the rest of the batch",
			respond: func(prompt string) string {
				if strings.HasPrefix(prompt, "Extract structural data from") {
					if strings.Contains(prompt, "BadCo") {
						return "not valid json"
					}
					return validExtractionJSON
				}
				return `{"id": ` + itoa(mocks.FirstListedID(prompt)) + `}`
			},
			batch: []ingestion.RawJobInput{
				rawJob("job-1", "GoodCo Alpha", "Engineer", "Colombo", "A perfectly normal backend engineering role.", "Test", 1),
				rawJob("job-2", "BadCo", "Analyst", "Kandy", "A role whose extraction response will come back as garbage.", "Test", 1),
				rawJob("job-3", "GoodCo Beta", "Designer", "Galle", "A completely unrelated design role at a different company.", "Test", 1),
			},
			wantFailures: map[string]int{"job-2": http.StatusServiceUnavailable},
			wantJobs:     2,
		},
		{
			// A province missing from geo_data fails identically on every
			// retry, so it must map to 422.
			name: "permanent save failure is 422",
			setup: func(t *testing.T, db *gorm.DB) {
				if err := db.Where("province = ?", "Western").Delete(&models.GeoData{}).Error; err != nil {
					t.Fatalf("removing province: %v", err)
				}
			},
			batch: []ingestion.RawJobInput{
				rawJob("job-perm", "Permanent Fail Co", "Tester", "Colombo", "A job whose save will fail permanently.", "Test", 1),
			},
			wantFailures: map[string]int{"job-perm": http.StatusUnprocessableEntity},
			wantJobs:     0,
		},
		{
			name: "transient save failure is 503",
			setup: func(t *testing.T, db *gorm.DB) {
				failWrites(t, db, "job_post", errors.New("connection reset by peer"))
			},
			batch: []ingestion.RawJobInput{
				rawJob("job-transient", "Transient Fail Co", "Tester", "Colombo", "A job whose save will fail transiently.", "Test", 1),
			},
			wantFailures: map[string]int{"job-transient": http.StatusServiceUnavailable},
			wantJobs:     0,
		},
		{
			// A DB error that isn't a known-permanent one (here a timeout) is
			// retryable, so 503.
			name: "failing to update a duplicate is 503",
			seed: []ingestion.RawJobInput{ceylonJob},
			setup: func(t *testing.T, db *gorm.DB) {
				failWrites(t, db, "meta_data", errors.New("db timeout"))
			},
			batch:        []ingestion.RawJobInput{ceylonRepost},
			wantFailures: map[string]int{"dup-1": http.StatusServiceUnavailable},
			wantJobs:     1,
		},
		{
			// A foreign key violation (the crawler_run_id vanished after the
			// run check) fails identically on every retry, so it is 422, the
			// same as on the save path.
			name: "constraint violation updating a duplicate is 422",
			seed: []ingestion.RawJobInput{ceylonJob},
			setup: func(t *testing.T, db *gorm.DB) {
				failWrites(t, db, "meta_data", &pgconn.PgError{Code: "23503"})
			},
			batch:        []ingestion.RawJobInput{ceylonRepost},
			wantFailures: map[string]int{"dup-1": http.StatusUnprocessableEntity},
			wantJobs:     1,
		},
		{
			name: "unregistered source is 422",
			batch: []ingestion.RawJobInput{
				rawJob("job-1", "A Co", "Engineer", "Colombo", "Unknown source.", "NoSuchSource", 1),
			},
			wantFailures: map[string]int{"job-1": http.StatusUnprocessableEntity},
			wantJobs:     0,
		},
		{
			name: "disabled source is 422",
			setup: func(t *testing.T, db *gorm.DB) {
				if err := db.Model(&models.Source{}).Where("name = ?", "TopJobs").Update("is_active", false).Error; err != nil {
					t.Fatalf("disabling source: %v", err)
				}
			},
			batch: []ingestion.RawJobInput{
				rawJob("job-1", "B Co", "Designer", "Kandy", "Disabled source.", "TopJobs", 1),
			},
			wantFailures: map[string]int{"job-1": http.StatusUnprocessableEntity},
			wantJobs:     0,
		},
		{
			name: "job with no source is 400",
			batch: []ingestion.RawJobInput{
				rawJob("job-1", "C Co", "Analyst", "Galle", "No source given.", "", 1),
			},
			wantFailures: map[string]int{"job-1": http.StatusBadRequest},
			wantJobs:     0,
		},
		{
			name: "job with no usable text is 400",
			batch: []ingestion.RawJobInput{
				rawJob("job-1", "", "", "", "  ", "Test", 1),
			},
			wantFailures: map[string]int{"job-1": http.StatusBadRequest},
			wantJobs:     0,
		},
		{
			name: "job with no crawler_run_id is 400 and does not stop the rest of the batch",
			batch: []ingestion.RawJobInput{
				rawJob("job-1", "Lanka Retail Group", "Store Manager", "Kandy", "Manage daily operations.", "Test", 0),
				rawJob("job-2", "Ceylon Tea Traders", "Accountant", "Galle", "Maintain the books.", "Test", 1),
			},
			wantFailures: map[string]int{"job-1": http.StatusBadRequest},
			wantJobs:     1,
		},
		{
			// Under one shingle of text has no signature, so it must be
			// rejected rather than matched as a duplicate of the first such
			// job. Neither short job may be saved or merged into the other.
			name: "job with less text than one shingle is 400 and never a duplicate",
			batch: []ingestion.RawJobInput{
				rawJob("job-1", "A", "", "", "", "Test", 1),
				rawJob("job-2", "B", "", "", "", "Test", 1),
			},
			wantFailures: map[string]int{"job-1": http.StatusBadRequest, "job-2": http.StatusBadRequest},
			wantJobs:     0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			respond := tt.respond
			if respond == nil {
				respond = extractionResponder(validExtractionJSON)
			}

			db := setupDB(t)
			svc := newIngestionService(t, db, respond)

			if len(tt.seed) > 0 {
				if failed := svc.ProcessBatch(context.Background(), tt.seed); len(failed) != 0 {
					t.Fatalf("seeding failed: %+v", failed)
				}
			}
			if tt.setup != nil {
				tt.setup(t, db)
			}

			failed := svc.ProcessBatch(context.Background(), tt.batch)

			got := map[string]int{}
			for _, f := range failed {
				got[f.JobID] = f.StatusCode
			}
			if len(got) != len(tt.wantFailures) {
				t.Fatalf("expected failures %v, got %+v", tt.wantFailures, failed)
			}
			for jobID, wantStatus := range tt.wantFailures {
				if got[jobID] != wantStatus {
					t.Errorf("job %q: expected status %d, got %d (%+v)", jobID, wantStatus, got[jobID], failed)
				}
			}

			if n := countRows(t, db, &models.JobPost{}); n != int64(tt.wantJobs) {
				t.Errorf("expected %d job(s) saved, got %d", tt.wantJobs, n)
			}
		})
	}
}

// TestProcessBatch_LLMRejectsRequests checks that an LLM API rejecting
// every call is reported by status: a bad key or endpoint (401, 403, 404)
// or an outage is 503, so the crawler retries and keeps the job, while the
// LLM refusing the prompt itself (400) stays a 422 that the crawler drops.
func TestProcessBatch_LLMRejectsRequests(t *testing.T) {
	tests := []struct {
		name       string
		llmStatus  int
		wantStatus int
	}{
		{"401 bad or expired key is retryable", http.StatusUnauthorized, http.StatusServiceUnavailable},
		{"403 key without access is retryable", http.StatusForbidden, http.StatusServiceUnavailable},
		{"404 wrong URL or model is retryable", http.StatusNotFound, http.StatusServiceUnavailable},
		{"429 rate limit is retryable", http.StatusTooManyRequests, http.StatusServiceUnavailable},
		{"500 server error is retryable", http.StatusInternalServerError, http.StatusServiceUnavailable},
		{"400 rejected prompt is the job's fault", http.StatusBadRequest, http.StatusUnprocessableEntity},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := setupDB(t)
			svcs := newServices(db)
			client := mocks.NewMockLLMStatus(t, tt.llmStatus)
			svc := ingestion.NewIngestionService(
				svcs.JobPosts,
				svcs.Sources,
				svcs.CrawlerRuns,
				client,
				"test-model",
				newIndustryClassifier(svcs, client),
				newOccupationClassifier(svcs, client),
				svcs.OccupationSuggestions,
				newMetadataBuilder(svcs, 0),
				0.65,
			)

			failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{ceylonJob})

			if len(failed) != 1 {
				t.Fatalf("expected 1 failure, got %d (%+v)", len(failed), failed)
			}
			if failed[0].StatusCode != tt.wantStatus {
				t.Errorf("expected status %d, got %d (%s)", tt.wantStatus, failed[0].StatusCode, failed[0].Error)
			}
			if n := countRows(t, db, &models.JobPost{}); n != 0 {
				t.Errorf("expected no job saved, got %d", n)
			}
		})
	}
}

// TestProcessBatch_CrawlerRunMustExist checks that a crawler_run_id with no
// row in crawler_runs is rejected up front as a 422 (no retry), instead of
// failing on the foreign key after the LLM work, and that it does not stop
// a valid job in the same batch.
func TestProcessBatch_CrawlerRunMustExist(t *testing.T) {
	const unknownRunID = 9999

	db := setupDB(t)
	svc := newIngestionService(t, db, extractionResponder(validExtractionJSON))

	failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{
		rawJob("job-1", "Lanka Retail Group", "Store Manager", "Kandy", "Manage daily operations.", "Test", unknownRunID),
		rawJob("job-2", "Ceylon Tea Traders", "Accountant", "Galle", "Maintain the books.", "Test", 100),
	})

	if len(failed) != 1 || failed[0].JobID != "job-1" || failed[0].StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected only job-1 to fail with 422, got %+v", failed)
	}
	if !strings.Contains(failed[0].Error, "crawler run 9999 does not exist") {
		t.Errorf("unexpected error text: %q", failed[0].Error)
	}
	if n := countRows(t, db, &models.JobPost{}); n != 1 {
		t.Errorf("expected only the valid job saved, got %d", n)
	}
}

// TestProcessBatch_CrawlerRunMustBeRunning checks that jobs for a run that
// is already COMPLETED or FAILED are rejected as a 422 (no retry), while a
// RUNNING run in the same batch is still processed.
func TestProcessBatch_CrawlerRunMustBeRunning(t *testing.T) {
	db := setupDB(t)
	svc := newIngestionService(t, db, extractionResponder(validExtractionJSON))
	for id, status := range map[uint]string{300: "COMPLETED", 301: "FAILED"} {
		if err := db.Create(&models.CrawlerRun{ID: id, Status: status}).Error; err != nil {
			t.Fatalf("seeding crawler run %d: %v", id, err)
		}
	}

	failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{
		rawJob("job-1", "Lanka Retail Group", "Store Manager", "Kandy", "Manage daily operations.", "Test", 300),
		rawJob("job-2", "Ceylon Tea Traders", "Accountant", "Galle", "Maintain the books.", "Test", 301),
		rawJob("job-3", "Island Logistics", "Driver", "Matara", "Deliver goods across the south.", "Test", 100),
	})

	if len(failed) != 2 {
		t.Fatalf("expected job-1 and job-2 to fail, got %+v", failed)
	}
	for _, f := range failed {
		if f.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(f.Error, "is not running") {
			t.Errorf("job %s: expected 422 \"is not running\", got %d %q", f.JobID, f.StatusCode, f.Error)
		}
	}
	if n := countRows(t, db, &models.JobPost{}); n != 1 {
		t.Errorf("expected only the RUNNING-run job saved, got %d", n)
	}
}

// TestProcessBatch_CrawlerRunLookupFailure checks that a database error
// while looking the run up is a 503 (the crawler retries), not a 422, and
// that the failure is not cached: every job sharing the run id looks it up
// again.
func TestProcessBatch_CrawlerRunLookupFailure(t *testing.T) {
	db := setupDB(t)
	runQueries := countQueries(t, db, "crawler_runs")
	svc := newIngestionService(t, db, extractionResponder(validExtractionJSON))

	err := db.Callback().Query().Before("gorm:query").Register("test:fail:crawler_runs", func(tx *gorm.DB) {
		if tx.Statement.Table == "crawler_runs" {
			_ = tx.AddError(errors.New("connection reset"))
		}
	})
	if err != nil {
		t.Fatalf("registering query callback: %v", err)
	}

	failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{
		rawJob("job-1", "Lanka Retail Group", "Store Manager", "Kandy", "Manage daily operations.", "Test", 100),
		rawJob("job-2", "Ceylon Tea Traders", "Accountant", "Galle", "Maintain the books.", "Test", 100),
	})

	if len(failed) != 2 {
		t.Fatalf("expected two failures, got %+v", failed)
	}
	for _, f := range failed {
		if f.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("job %s: expected 503, got %d", f.JobID, f.StatusCode)
		}
	}
	if got := runQueries.Load(); got != 2 {
		t.Errorf("expected 2 crawler run lookups (a failed lookup is not cached), got %d", got)
	}
	if n := countRows(t, db, &models.JobPost{}); n != 0 {
		t.Errorf("expected no job saved, got %d", n)
	}
}

// TestProcessBatch_CrawlerRunLookedUpOncePerID checks the per-batch cache:
// jobs sharing a run id cost one lookup, and a different id costs another.
func TestProcessBatch_CrawlerRunLookedUpOncePerID(t *testing.T) {
	db := setupDB(t)
	runQueries := countQueries(t, db, "crawler_runs")
	svc := newIngestionService(t, db, extractionResponder(validExtractionJSON))

	svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{
		rawJob("job-1", "Lanka Retail Group", "Store Manager", "Kandy", "Manage daily operations.", "Test", 100),
		rawJob("job-2", "Ceylon Tea Traders", "Accountant", "Galle", "Maintain the books.", "Test", 100),
		rawJob("job-3", "Island Logistics", "Driver", "Matara", "Deliver goods across the south.", "Test", 200),
	})

	if got := runQueries.Load(); got != 2 {
		t.Errorf("expected 2 crawler run lookups (one per distinct id), got %d", got)
	}
}

// TestProcessBatch_TooLittleText checks that empty text and a character or
// two of text are rejected the same way: a 400 with one message, before any
// source or crawler run lookup. The bad source and run id prove that: the
// text error wins, so no lookup ran. A three-character job is accepted.
func TestProcessBatch_TooLittleText(t *testing.T) {
	const wantMsg = "job has too little text: employer, job_role, location and description together are under 3 characters"

	tests := []struct {
		name    string
		job     ingestion.RawJobInput
		wantErr bool
	}{
		{"all fields empty", rawJob("job-1", "", "", "", "", "NoSuchSource", 9999), true},
		{"whitespace only", rawJob("job-1", " ", "\t", "", "  ", "NoSuchSource", 9999), true},
		{"one character", rawJob("job-1", "A", "", "", "", "NoSuchSource", 9999), true},
		{"two characters", rawJob("job-1", "AB", "", "", "", "NoSuchSource", 9999), true},
		{"three characters is enough", rawJob("job-1", "ABC", "", "", "", "Test", 1), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := setupDB(t)
			svc := newIngestionService(t, db, extractionResponder(validExtractionJSON))

			failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{tt.job})

			if !tt.wantErr {
				if len(failed) != 0 {
					t.Fatalf("expected no failure, got %+v", failed)
				}
				return
			}
			if len(failed) != 1 || failed[0].StatusCode != http.StatusBadRequest {
				t.Fatalf("expected one 400 failure, got %+v", failed)
			}
			if failed[0].Error != wantMsg {
				t.Errorf("expected %q, got %q", wantMsg, failed[0].Error)
			}
		})
	}
}
