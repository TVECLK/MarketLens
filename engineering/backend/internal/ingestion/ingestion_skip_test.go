package ingestion_test

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"

	"marketlens-go-backend/internal/ingestion"
	"marketlens-go-backend/internal/ingestion/mocks"
	"marketlens-go-backend/internal/models"
)

const noFitAnswer = `{"id": 0, "role_name": "Prompt Engineer"}`

// The ads differ enough not to be detected as duplicates of each other.
var (
	promptEngineerAd = ingestion.RawJobInput{
		JobID: "ad-1", Employer: "Acme AI Labs", JobRole: "Senior Prompt Engineer", Location: "Colombo 02",
		Description:  "Design, test and tune prompts for large language models used in customer support automation.",
		CrawlerRunID: 100, Source: "Ikman", ExternalID: "ikman-ad-1",
	}
	promptEngineerAd2 = ingestion.RawJobInput{
		JobID: "ad-2", Employer: "Northwind Analytics", JobRole: "Prompt Engineering Specialist", Location: "Kandy",
		Description:  "Own our prompt library, evaluate model answers and improve retrieval augmented generation pipelines.",
		CrawlerRunID: 100, Source: "Ikman", ExternalID: "ikman-ad-2",
	}
	backendAd = ingestion.RawJobInput{
		JobID: "ad-3", Employer: "Ceylon Software Solutions", JobRole: "Backend Developer", Location: "Colombo 03",
		Description:  "Go, PostgreSQL and Docker experience required for building REST services for a logistics platform.",
		CrawlerRunID: 100, Source: "Ikman", ExternalID: "ikman-ad-3",
	}
)

// occupationResponder answers extraction prompts with valid JSON (counting
// them), the Occupation Group prompt with finalAnswer, and every other
// classifier prompt with the first listed option.
func occupationResponder(finalAnswer func(prompt string) string, extractionCalls *atomic.Int64) mocks.Responder {
	return func(prompt string) string {
		switch {
		case strings.HasPrefix(prompt, "Extract structural data from"):
			if extractionCalls != nil {
				extractionCalls.Add(1)
			}
			return validExtractionJSON
		case strings.Contains(prompt, "into a Occupation Group."):
			return finalAnswer(prompt)
		}
		return `{"id": ` + itoa(mocks.FirstListedID(prompt)) + `}`
	}
}

func fixedAnswer(answer string) func(string) string { return func(string) string { return answer } }

// captureLog collects what is logged for the rest of the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

func suggestionNames(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var rows []models.OccupationSuggestion
	if err := db.Order("id ASC").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(rows))
	for i, r := range rows {
		names[i] = r.Name
	}
	return names
}

func TestProcessBatch_SkipsJobWithNoMatchingOccupation(t *testing.T) {
	t.Run("nothing is saved, only the role is recorded, and extraction is not paid for", func(t *testing.T) {
		db := setupDB(t)
		var extractions atomic.Int64
		svc := newIngestionService(t, db, occupationResponder(fixedAnswer(noFitAnswer), &extractions))

		failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{promptEngineerAd})

		if len(failed) != 0 {
			t.Fatalf("a skipped job is not a failure, got %+v", failed)
		}
		for name, model := range map[string]any{
			"job_post": &models.JobPost{}, "meta_data": &models.JobMetaData{},
			"lsh_index": &models.LshIndex{}, "source_listing": &models.SourceListing{},
			"employer": &models.Employer{},
		} {
			if n := countRows(t, db, model); n != 0 {
				t.Errorf("%s rows = %d, want 0 for a skipped job", name, n)
			}
		}
		if got := suggestionNames(t, db); len(got) != 1 || got[0] != "Prompt Engineer" {
			t.Errorf("suggestions = %v, want [Prompt Engineer]", got)
		}
		if got := extractions.Load(); got != 0 {
			t.Errorf("extraction LLM calls = %d, want 0", got)
		}
	})

	t.Run("it is logged with enough to find the job again", func(t *testing.T) {
		db := setupDB(t)
		logs := captureLog(t)
		svc := newIngestionService(t, db, occupationResponder(fixedAnswer(noFitAnswer), nil))

		svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{promptEngineerAd})

		out := logs.String()
		for _, want := range []string{
			"skipping job: no matching occupation group",
			`suggested role "Prompt Engineer"`, "unit group 2512",
			`job_id="ad-1"`, `source="Ikman"`, `external_id="ikman-ad-1"`,
			`role="Senior Prompt Engineer"`, `employer="Acme AI Labs"`, "crawler_run=100",
			`new occupation suggestion "Prompt Engineer" recorded`,
			"batch of 1 jobs: 1 skipped (no matching occupation group), 0 failed",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("log is missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("two ads for one role make one suggestion and log it as new once", func(t *testing.T) {
		db := setupDB(t)
		logs := captureLog(t)
		svc := newIngestionService(t, db, occupationResponder(fixedAnswer(`{"id": 0, "role_name": "prompt engineer"}`), nil))

		failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{promptEngineerAd, promptEngineerAd2})

		if len(failed) != 0 {
			t.Fatalf("failures = %+v, want none", failed)
		}
		if got := suggestionNames(t, db); len(got) != 1 {
			t.Errorf("suggestions = %v, want exactly one", got)
		}
		out := logs.String()
		if n := strings.Count(out, "skipping job:"); n != 2 {
			t.Errorf("skip log lines = %d, want 2", n)
		}
		if n := strings.Count(out, "new occupation suggestion"); n != 1 {
			t.Errorf("'new suggestion' log lines = %d, want 1", n)
		}
	})

	t.Run("a matched job in the same batch is still saved", func(t *testing.T) {
		db := setupDB(t)
		logs := captureLog(t)
		// Only the prompt engineering ad has no fit; the backend ad matches. The
		// check is on the job's own line, because the prompt's examples
		// mention "Prompt Engineer" too.
		answer := func(prompt string) string {
			if strings.Contains(prompt, "Job Role: Senior Prompt Engineer") {
				return noFitAnswer
			}
			return `{"id": 25121}`
		}
		svc := newIngestionService(t, db, occupationResponder(answer, nil))

		failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{promptEngineerAd, backendAd})

		if len(failed) != 0 {
			t.Fatalf("failures = %+v, want none", failed)
		}
		jobs := loadJobs(t, db)
		if len(jobs) != 1 || jobs[0].JobRole != "Backend Developer" {
			t.Fatalf("saved jobs = %+v, want only the backend job", jobs)
		}
		if jobs[0].MetaData.OccupationGroupID == nil || *jobs[0].MetaData.OccupationGroupID != 25121 {
			t.Errorf("occupation group = %v, want 25121", jobs[0].MetaData.OccupationGroupID)
		}
		if got := suggestionNames(t, db); len(got) != 1 {
			t.Errorf("suggestions = %v, want one", got)
		}
		if !strings.Contains(logs.String(), "batch of 2 jobs: 1 skipped (no matching occupation group), 0 failed") {
			t.Errorf("missing batch summary:\n%s", logs.String())
		}
	})

	t.Run("a batch with nothing skipped logs no summary", func(t *testing.T) {
		db := setupDB(t)
		logs := captureLog(t)
		svc := newIngestionService(t, db, occupationResponder(fixedAnswer(`{"id": 25121}`), nil))

		svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{backendAd})

		if strings.Contains(logs.String(), "batch of") {
			t.Errorf("unexpected batch summary:\n%s", logs.String())
		}
	})
}

// The point of skipping instead of saving: once an admin adds the role, the
// same ad ingests normally the next time the crawler sends it.
func TestProcessBatch_SkippedJobIsIngestedAfterTheRoleIsAdded(t *testing.T) {
	db := setupDB(t)
	svcs := newServices(db)
	ctx := context.Background()

	promptEngineerOption := regexp.MustCompile(`(\d+): Prompt Engineer\n`)
	answer := func(prompt string) string {
		if m := promptEngineerOption.FindStringSubmatch(prompt); m != nil {
			return `{"id": ` + m[1] + `}`
		}
		return noFitAnswer
	}
	svc := newIngestionService(t, db, occupationResponder(answer, nil))

	// First crawl: no group for the role yet.
	if failed := svc.ProcessBatch(ctx, []ingestion.RawJobInput{promptEngineerAd}); len(failed) != 0 {
		t.Fatalf("failures = %+v", failed)
	}
	if n := countRows(t, db, &models.JobPost{}); n != 0 {
		t.Fatalf("job_post rows = %d after the skip, want 0", n)
	}
	if n := countRows(t, db, &models.SourceListing{}); n != 0 {
		t.Fatalf("source_listing rows = %d after the skip, want 0 (so the next check-in reports the ad as unknown)", n)
	}

	// The admin adds the role, picking the suggestion.
	suggestions, err := svcs.OccupationSuggestions.List(ctx)
	if err != nil || len(suggestions) != 1 {
		t.Fatalf("List() = (%v, %v), want one suggestion", suggestions, err)
	}
	group := models.OccupationGroup{UnitGroupID: 2512, Name: "Prompt Engineer", Code: "25122"}
	if err := svcs.OccupationSuggestions.CreateOccupationGroup(ctx, &group, &suggestions[0].ID); err != nil {
		t.Fatalf("CreateOccupationGroup() error = %v", err)
	}

	// The crawler sends the same ad again.
	if failed := svc.ProcessBatch(ctx, []ingestion.RawJobInput{promptEngineerAd}); len(failed) != 0 {
		t.Fatalf("failures = %+v", failed)
	}

	jobs := loadJobs(t, db)
	if len(jobs) != 1 {
		t.Fatalf("saved jobs = %d, want 1", len(jobs))
	}
	if got := jobs[0].MetaData.OccupationGroupID; got == nil || *got != group.ID {
		t.Errorf("occupation group = %v, want the new group %d", got, group.ID)
	}
	if n := countRows(t, db, &models.SourceListing{}); n != 1 {
		t.Errorf("source_listing rows = %d, want 1", n)
	}
	if n := countRows(t, db, &models.OccupationSuggestion{}); n != 0 {
		t.Errorf("suggestions = %d, want 0 (deleted when the role was added)", n)
	}
}

// An admin can add the role while the LLM is still answering. The classifier
// checks the existing groups after the answer, so the job is matched to the new
// group and nothing is suggested. (The much shorter gap between that check and
// the insert is closed in the repository: see the upsert tests.)
func TestProcessBatch_RoleAddedWhileJobIsBeingClassified(t *testing.T) {
	db := setupDB(t)
	var added models.OccupationGroup
	// The admin adds the group at the moment the LLM answers "none fits".
	answer := func(string) string {
		added = models.OccupationGroup{UnitGroupID: 2512, Name: "Prompt Engineer", Code: "25122"}
		if err := db.Create(&added).Error; err != nil {
			t.Errorf("adding the group: %v", err)
		}
		return noFitAnswer
	}
	svc := newIngestionService(t, db, occupationResponder(answer, nil))

	failed := svc.ProcessBatch(context.Background(), []ingestion.RawJobInput{promptEngineerAd})

	if len(failed) != 0 {
		t.Fatalf("failures = %+v, want none", failed)
	}
	if got := suggestionNames(t, db); len(got) != 0 {
		t.Errorf("suggestions = %v, want none: the role already has a group", got)
	}
	jobs := loadJobs(t, db)
	if len(jobs) != 1 || jobs[0].MetaData.OccupationGroupID == nil || *jobs[0].MetaData.OccupationGroupID != added.ID {
		t.Fatalf("jobs = %+v, want one saved under the new group %d", jobs, added.ID)
	}
}

func TestProcessBatch_OccupationEdgeCases(t *testing.T) {
	ctx := context.Background()

	t.Run("a proposed name that is an existing group is a match, not a suggestion", func(t *testing.T) {
		db := setupDB(t)
		svc := newIngestionService(t, db, occupationResponder(fixedAnswer(`{"id": 0, "role_name": "backend software developer"}`), nil))

		failed := svc.ProcessBatch(ctx, []ingestion.RawJobInput{backendAd})

		if len(failed) != 0 {
			t.Fatalf("failures = %+v", failed)
		}
		jobs := loadJobs(t, db)
		if len(jobs) != 1 || jobs[0].MetaData.OccupationGroupID == nil || *jobs[0].MetaData.OccupationGroupID != 25121 {
			t.Fatalf("jobs = %+v, want one saved under occupation group 25121", jobs)
		}
		if got := suggestionNames(t, db); len(got) != 0 {
			t.Errorf("suggestions = %v, want none", got)
		}
	})

	// These end without a usable role name, so they are not "new role"
	// cases: the job is saved with no occupation group, as before.
	for name, answer := range map[string]string{
		"none fits but no name":      `{"id": 0}`,
		"a hallucinated id":          `{"id": 99999, "role_name": "Prompt Engineer"}`,
		"none fits and a blank name": `{"id": 0, "role_name": "  "}`,
	} {
		t.Run(name+" saves the job without an occupation group", func(t *testing.T) {
			db := setupDB(t)
			svc := newIngestionService(t, db, occupationResponder(fixedAnswer(answer), nil))

			failed := svc.ProcessBatch(ctx, []ingestion.RawJobInput{backendAd})

			if len(failed) != 0 {
				t.Fatalf("failures = %+v", failed)
			}
			jobs := loadJobs(t, db)
			if len(jobs) != 1 || jobs[0].MetaData.OccupationGroupID != nil {
				t.Fatalf("jobs = %+v, want one saved with a nil occupation group", jobs)
			}
			if got := suggestionNames(t, db); len(got) != 0 {
				t.Errorf("suggestions = %v, want none", got)
			}
		})
	}

	t.Run("a walk that stops above the unit group saves the job and suggests nothing", func(t *testing.T) {
		db := setupDB(t)
		respond := func(prompt string) string {
			switch {
			case strings.HasPrefix(prompt, "Extract structural data from"):
				return validExtractionJSON
			case strings.Contains(prompt, "into a Minor Group."):
				return `{"id": 0, "role_name": "Prompt Engineer"}`
			}
			return `{"id": ` + itoa(mocks.FirstListedID(prompt)) + `}`
		}
		svc := newIngestionService(t, db, respond)

		failed := svc.ProcessBatch(ctx, []ingestion.RawJobInput{backendAd})

		if len(failed) != 0 {
			t.Fatalf("failures = %+v", failed)
		}
		jobs := loadJobs(t, db)
		if len(jobs) != 1 || jobs[0].MetaData.OccupationGroupID != nil {
			t.Fatalf("jobs = %+v, want one saved with a nil occupation group", jobs)
		}
		if got := suggestionNames(t, db); len(got) != 0 {
			t.Errorf("suggestions = %v, want none", got)
		}
	})

	t.Run("failing to record the suggestion is retryable and saves nothing", func(t *testing.T) {
		db := setupDB(t)
		failWrites(t, db, "occupation_suggestion", errors.New("db down"))
		svc := newIngestionService(t, db, occupationResponder(fixedAnswer(noFitAnswer), nil))

		failed := svc.ProcessBatch(ctx, []ingestion.RawJobInput{promptEngineerAd})

		if len(failed) != 1 || failed[0].StatusCode != http.StatusServiceUnavailable || failed[0].JobID != "ad-1" {
			t.Fatalf("failures = %+v, want one 503 for ad-1", failed)
		}
		if n := countRows(t, db, &models.JobPost{}); n != 0 {
			t.Errorf("job_post rows = %d, want 0", n)
		}
	})

	t.Run("an LLM outage while classifying is retryable and records nothing", func(t *testing.T) {
		db := setupDB(t)
		svcs := newServices(db)
		client := mocks.NewMockLLMStatus(t, http.StatusServiceUnavailable)
		svc := ingestion.NewIngestionService(
			svcs.JobPosts, svcs.Sources, svcs.CrawlerRuns, client, "test-model",
			newIndustryClassifier(svcs, client), newOccupationClassifier(svcs, client),
			svcs.OccupationSuggestions, newMetadataBuilder(svcs, 0), 0.65,
		)

		failed := svc.ProcessBatch(ctx, []ingestion.RawJobInput{promptEngineerAd})

		if len(failed) != 1 || failed[0].StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("failures = %+v, want one 503", failed)
		}
		if got := suggestionNames(t, db); len(got) != 0 {
			t.Errorf("suggestions = %v, want none", got)
		}
	})
}

func TestSkippedJobError(t *testing.T) {
	err := error(&ingestion.SkippedJobError{Role: "Prompt Engineer", UnitGroupID: 2512, NewSuggestion: true})

	if !errors.Is(err, ingestion.ErrNoMatchingOccupation) {
		t.Error("a SkippedJobError must match ErrNoMatchingOccupation")
	}
	for _, want := range []string{"Prompt Engineer", "2512"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Error() = %q, want it to mention %q", err.Error(), want)
		}
	}
}
