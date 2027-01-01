package ingestion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"marketlens-go-backend/internal/llm"
	"marketlens-go-backend/internal/models"
	"marketlens-go-backend/internal/repositories"
	"marketlens-go-backend/internal/service"

	"golang.org/x/text/language"
	"gorm.io/gorm"
)

// RawJobInput is one crawled job to run through ProcessBatch.
type RawJobInput struct {
	JobID        string
	Employer     string
	JobRole      string
	Location     string
	Description  string
	CrawlerRunID uint
	Source       string
	// SourceID, when set, identifies the source and is used instead of looking
	// Source up by name. Newspaper uploads set it: a name can be reassigned to a
	// different source between validating the session and saving the job, but
	// the id cannot. Crawlers leave it zero and keep the name lookup.
	SourceID uint
	// ExternalID is the ad's id on its source (an ikman slug, a topjobs job
	// number, ...), set by crawlers that crawl incrementally. A job with one
	// is listed in source_listing, so the next check-in finds it. Newspaper
	// uploads leave it empty.
	ExternalID string
}

// maxExternalIDLength caps ExternalID, in characters.
const maxExternalIDLength = 255

// tooLittleTextMessage is the error for a job whose text is shorter than
// one shingle, whether it is empty or just a character or two.
var tooLittleTextMessage = fmt.Sprintf(
	"job has too little text: employer, job_role, location and description together are under %d characters",
	shingleSize,
)

// ErrNoMatchingOccupation marks a job the occupation classification could not
// place: it reached a unit group, but none of that unit group's occupation
// groups fit, so the job may be a new role. The job is skipped, not saved,
// and the role is recorded as an occupation suggestion. Once an admin adds
// the role, a later crawl ingests the job normally. It is not a failure.
var ErrNoMatchingOccupation = errors.New("no matching occupation group")

// SkippedJobError is the ErrNoMatchingOccupation a job is skipped with, with
// what a log line needs.
type SkippedJobError struct {
	// Role is the role name suggested for the job.
	Role string
	// UnitGroupID is the unit group the job was placed in.
	UnitGroupID uint
	// NewSuggestion is true if this job created the suggestion, false if
	// nothing was added: another job had already suggested the same role, or an
	// admin added the role while this job was being classified (a later crawl
	// ingests the job).
	NewSuggestion bool
}

func (e *SkippedJobError) Error() string {
	return fmt.Sprintf("%v: suggested role %q under unit group %d", ErrNoMatchingOccupation, e.Role, e.UnitGroupID)
}

func (e *SkippedJobError) Unwrap() error { return ErrNoMatchingOccupation }

// FailedJob reports one job's save failure, keyed by the crawler-generated
// job_id. A job not present in a ProcessBatch response's failures either
// saved successfully or was a duplicate that got its crawler_run_id updated.
type FailedJob struct {
	JobID      string
	StatusCode int
	Error      string
}

// IngestionService processes a batch of crawled jobs end to end: MinHash
// + duplicate check for every job, then a per-job save or duplicate
// update (each new job extracted + classified first).
type IngestionService struct {
	jobPosts              *service.JobPostService
	sources               *service.SourceService
	crawlerRuns           *service.CrawlerRunService
	llmClient             *llm.Client
	model                 string
	metadataBuilder       *MetadataBuilder
	industryClassifier    *IndustryClassifier
	occupationClassifier  *OccupationClassifier
	occupationSuggestions *service.OccupationSuggestionService

	numPerm          int
	numBands         int
	jaccardThreshold float64
}

// NewIngestionService wires dedup, classification, and metadata
// together. industryClassifier, occupationClassifier, and
// metadataBuilder are built by the caller (each needs its own set of
// services). occupationSuggestions records the roles of jobs the occupation
// classification has no group for.
func NewIngestionService(
	jobPosts *service.JobPostService,
	sources *service.SourceService,
	crawlerRuns *service.CrawlerRunService,
	llmClient *llm.Client,
	model string,
	industryClassifier *IndustryClassifier,
	occupationClassifier *OccupationClassifier,
	occupationSuggestions *service.OccupationSuggestionService,
	metadataBuilder *MetadataBuilder,
	jaccardThreshold float64,
) *IngestionService {
	const numPerm = 128
	const numBands = 8

	return &IngestionService{
		jobPosts:              jobPosts,
		sources:               sources,
		crawlerRuns:           crawlerRuns,
		llmClient:             llmClient,
		model:                 model,
		metadataBuilder:       metadataBuilder,
		industryClassifier:    industryClassifier,
		occupationClassifier:  occupationClassifier,
		occupationSuggestions: occupationSuggestions,
		numPerm:               numPerm,
		numBands:              numBands,
		jaccardThreshold:      jaccardThreshold,
	}
}

// ProcessBatch runs the full pipeline for one crawl batch. Every job is
// attempted, sequentially and in its own DB transaction, regardless of
// whether earlier jobs in the batch failed. Only failures are returned;
// a job not present in the result saved successfully, was a duplicate
// that got its crawler_run_id updated, or was skipped because the occupation
// classification has no group for it yet (logged, and recorded as an
// occupation suggestion; see ErrNoMatchingOccupation).
func (s *IngestionService) ProcessBatch(ctx context.Context, rawJobs []RawJobInput) []FailedJob {
	var failures []FailedJob
	skipped := 0
	defer func() {
		if skipped > 0 {
			log.Printf("batch of %d jobs: %d skipped (no matching occupation group), %d failed", len(rawJobs), skipped, len(failures))
		}
	}()
	// A batch nearly always comes from one source, so look each source up once,
	// by id when the job carries one and by name otherwise.
	sourceChecks := make(map[string]*FailedJob)
	// The sources found by those lookups, and the type of every other source a
	// duplicate matched, so each is looked up once.
	sources := make(map[string]models.Source)
	sourceTypes := make(map[uint]models.SourceType)
	// Likewise a batch nearly always carries one crawler_run_id.
	runChecks := make(map[uint]*FailedJob)

	for _, raw := range rawJobs {
		jobData := JobData{
			Employer:    raw.Employer,
			JobRole:     raw.JobRole,
			Location:    raw.Location,
			Description: raw.Description,
		}

		// Checked first: it is plain string work, so a job with no
		// fingerprintable text costs no database lookup.
		if !hasUsableText(jobData) {
			log.Printf("ingestion: job %s rejected: %v", raw.JobID, ErrTooLittleText)
			failures = append(failures, FailedJob{
				JobID:      raw.JobID,
				StatusCode: http.StatusBadRequest,
				Error:      tooLittleTextMessage,
			})
			continue
		}

		externalID := strings.TrimSpace(raw.ExternalID)
		if utf8.RuneCountInString(externalID) > maxExternalIDLength {
			log.Printf("ingestion: job %s rejected: external_id is too long", raw.JobID)
			failures = append(failures, FailedJob{
				JobID:      raw.JobID,
				StatusCode: http.StatusBadRequest,
				Error:      fmt.Sprintf("external_id is longer than %d characters", maxExternalIDLength),
			})
			continue
		}

		// ids start at 1, so a missing crawler_run_id (decoded as 0) is
		// rejected here without a database lookup.
		if raw.CrawlerRunID == 0 {
			log.Printf("ingestion: job %s rejected: no crawler_run_id", raw.JobID)
			failures = append(failures, FailedJob{
				JobID:      raw.JobID,
				StatusCode: http.StatusBadRequest,
				Error:      "job has no crawler_run_id",
			})
			continue
		}

		// The run must exist and be RUNNING, or the save fails on the foreign key only after
		// the LLM work. A lookup error is 503 and not cached, so it is retried.
		runCheck, cached := runChecks[raw.CrawlerRunID]
		if !cached {
			runCheck = s.checkCrawlerRun(ctx, raw.CrawlerRunID)
			if runCheck == nil || runCheck.StatusCode != http.StatusServiceUnavailable {
				runChecks[raw.CrawlerRunID] = runCheck
			}
		}
		if runCheck != nil {
			log.Printf("ingestion: job %s rejected: %s", raw.JobID, runCheck.Error)
			failures = append(failures, FailedJob{
				JobID:      raw.JobID,
				StatusCode: runCheck.StatusCode,
				Error:      runCheck.Error,
			})
			continue
		}

		// Checked before dedup and the LLM so a disabled or unknown source
		// costs nothing and never touches existing jobs.
		srcKey := sourceKey(raw)
		check, cached := sourceChecks[srcKey]
		if !cached {
			var source models.Source
			source, check = s.lookupSource(ctx, raw)
			if check == nil || check.StatusCode != http.StatusServiceUnavailable {
				sourceChecks[srcKey] = check
				if check == nil {
					sources[srcKey] = source
				}
			}
		}
		if check != nil {
			failures = append(failures, FailedJob{
				JobID:      raw.JobID,
				StatusCode: check.StatusCode,
				Error:      check.Error,
			})
			continue
		}

		// Listing applies only to crawled ads: a newspaper upload has no ad id,
		// and its writes must go through the session-checked paths below.
		if sources[srcKey].Type == models.SourceTypeManual {
			externalID = ""
		}

		// An ad already stored as an open job only needs this run's id: no
		// dedup, no LLM. This makes a repeated save of the same ad cheap.
		if externalID != "" {
			restamped, err := s.jobPosts.RestampListedJob(ctx, sources[srcKey].ID, externalID, raw.CrawlerRunID)
			if err != nil {
				failures = append(failures, saveFailure(raw.JobID, fmt.Errorf("updating listed job: %w", err)))
				continue
			}
			if restamped {
				continue
			}
		}

		// hasUsableText passed above, so this only fails if the two ever
		// disagree; keep it as a safety net.
		sig, lshIndexes, err := GenerateMinHashAndLSH(jobData, s.numPerm, s.numBands)
		if err != nil {
			log.Printf("ingestion: job %s rejected: %v", raw.JobID, err)
			failures = append(failures, FailedJob{
				JobID:      raw.JobID,
				StatusCode: http.StatusBadRequest,
				Error:      tooLittleTextMessage,
			})
			continue
		}

		isDuplicate, matchedJobID, matchedSourceID, err := CheckDuplicate(ctx, s.jobPosts, lshIndexes, sig, raw.Location, s.jaccardThreshold, sources[srcKey].ID)
		if err != nil {
			failures = append(failures, FailedJob{
				JobID:      raw.JobID,
				StatusCode: http.StatusServiceUnavailable,
				Error:      fmt.Sprintf("checking duplicate: %v", err),
			})
			continue
		}
		if isDuplicate {
			// The job is already stored, so nothing is saved. It is re-stamped with
			// this run only if it belongs to this run's own source: another source's
			// run must not take over a job, or that source's reconcile would close
			// it while it is still live.
			restamp, err := s.shouldRestamp(ctx, sources[srcKey], matchedSourceID, sourceTypes)
			if err != nil {
				failures = append(failures, FailedJob{
					JobID:      raw.JobID,
					StatusCode: http.StatusServiceUnavailable,
					Error:      fmt.Sprintf("looking up the matched job's source: %v", err),
				})
				continue
			}
			// A job the run may not take over is not listed as this ad either:
			// a check-in would then stamp it with this run all the same.
			if !restamp {
				continue
			}
			// A crawled ad is also listed as the matched job, so the next
			// check-in finds it without opening the ad again.
			update := func(ctx context.Context, jobPostID, crawlerRunID uint) error {
				return s.jobPosts.UpdateListedDuplicateJob(ctx, jobPostID, crawlerRunID, sources[srcKey].ID, externalID)
			}
			// A newspaper upload's run is a session that can be replaced while this
			// batch is still being processed, so its writes re-check it under a lock.
			if sources[srcKey].Type == models.SourceTypeManual {
				update = s.jobPosts.UpdateDuplicateJobInSession
			}
			if err := update(ctx, matchedJobID, raw.CrawlerRunID); err != nil {
				statusCode := http.StatusServiceUnavailable
				if errors.Is(err, repositories.ErrPermanentSaveFailure) {
					statusCode = http.StatusUnprocessableEntity
				}
				failures = append(failures, FailedJob{
					JobID:      raw.JobID,
					StatusCode: statusCode,
					Error:      fmt.Sprintf("updating duplicate job: %v", err),
				})
			}
			continue
		}

		jobPost, err := s.extractAndClassify(ctx, raw, sig)
		var skip *SkippedJobError
		if errors.As(err, &skip) {
			skipped++
			s.logSkippedJob(raw, skip)
			continue
		}
		if err != nil {
			statusCode := http.StatusUnprocessableEntity
			if errors.Is(err, ErrTransientExtractionFailure) {
				statusCode = http.StatusServiceUnavailable
			}
			failures = append(failures, FailedJob{
				JobID:      raw.JobID,
				StatusCode: statusCode,
				Error:      fmt.Sprintf("job %q at %q: %v", raw.JobRole, raw.Employer, err),
			})
			continue
		}

		lshRecords := make([]models.LshIndex, 0, len(lshIndexes))
		for _, idx := range lshIndexes {
			lshRecords = append(lshRecords, models.LshIndex{
				BandNo:    idx.BandNo,
				BucketKey: idx.BucketKey,
			})
		}

		// A crawled ad is listed as the saved job (a no-op without an ad id)
		save := func(ctx context.Context, job *models.JobPost, lshRecords []models.LshIndex) error {
			return s.jobPosts.SaveListedJob(ctx, job, lshRecords, externalID)
		}
		if sources[srcKey].Type == models.SourceTypeManual {
			save = s.jobPosts.SaveOneJobInSession
		}
		if err := save(ctx, &jobPost, lshRecords); err != nil {
			statusCode := http.StatusServiceUnavailable
			if errors.Is(err, repositories.ErrPermanentSaveFailure) {
				statusCode = http.StatusUnprocessableEntity
			}
			failures = append(failures, FailedJob{
				JobID:      raw.JobID,
				StatusCode: statusCode,
				Error:      err.Error(),
			})
		}
	}

	return failures
}

// saveFailure reports a failed database write for a job: 422 if the
// repository marked it permanent (it would fail the same way on a retry),
// otherwise 503 so the crawler retries it.
func saveFailure(jobID string, err error) FailedJob {
	statusCode := http.StatusServiceUnavailable
	if errors.Is(err, repositories.ErrPermanentSaveFailure) {
		statusCode = http.StatusUnprocessableEntity
	}
	return FailedJob{JobID: jobID, StatusCode: statusCode, Error: err.Error()}
}

// checkCrawlerRun reports why jobs for the crawler run must be rejected, or
// nil if the run exists and is RUNNING. JobID is left for the caller to fill
// in. An unknown run, or one already COMPLETED or FAILED (including one a
// newer run marked FAILED), is 422 so the crawler does not retry it; a
// lookup failure is 503 so it does.
func (s *IngestionService) checkCrawlerRun(ctx context.Context, id uint) *FailedJob {
	status, err := s.crawlerRuns.GetCrawlerRunStatus(ctx, id)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return &FailedJob{StatusCode: http.StatusUnprocessableEntity, Error: fmt.Sprintf("crawler run %d does not exist", id)}
	}
	if err != nil {
		return &FailedJob{StatusCode: http.StatusServiceUnavailable, Error: fmt.Sprintf("looking up crawler run %d: %v", id, err)}
	}
	if status != "RUNNING" {
		return &FailedJob{StatusCode: http.StatusUnprocessableEntity, Error: fmt.Sprintf("crawler run %d is not running (status %s)", id, status)}
	}
	return nil
}

// sourceKey identifies the source of a job for the per-batch caches: its id if
// it carries one, otherwise its name.
func sourceKey(raw RawJobInput) string {
	if raw.SourceID != 0 {
		return "id:" + strconv.FormatUint(uint64(raw.SourceID), 10)
	}
	return "name:" + raw.Source
}

// lookupSource finds the job's source, or reports why jobs from it must be
// rejected (the *FailedJob is nil if the source is registered and active). The
// source is found by raw.SourceID when it is set, otherwise by name. JobID is
// left for the caller to fill in. Unknown/disabled sources are 4xx so the
// crawler does not retry them; a lookup failure is 503 so it does.
func (s *IngestionService) lookupSource(ctx context.Context, raw RawJobInput) (models.Source, *FailedJob) {
	var (
		source models.Source
		err    error
		label  string
	)
	if raw.SourceID != 0 {
		label = fmt.Sprintf("source %d", raw.SourceID)
		source, err = s.sources.GetSourceByID(ctx, raw.SourceID)
	} else {
		if strings.TrimSpace(raw.Source) == "" {
			return models.Source{}, &FailedJob{StatusCode: http.StatusBadRequest, Error: "job has no source"}
		}
		label = fmt.Sprintf("source %q", raw.Source)
		source, err = s.sources.GetSourceByName(ctx, raw.Source)
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return models.Source{}, &FailedJob{StatusCode: http.StatusUnprocessableEntity, Error: label + " is not registered"}
	}
	if err != nil {
		return models.Source{}, &FailedJob{StatusCode: http.StatusServiceUnavailable, Error: fmt.Sprintf("looking up %s: %v", label, err)}
	}
	if !source.IsActive {
		return models.Source{}, &FailedJob{StatusCode: http.StatusUnprocessableEntity, Error: label + " is disabled"}
	}
	return source, nil
}

// shouldRestamp decides whether a duplicate found in the incoming source's run
// is stamped with that run. It is when the matched job belongs to the same
// source (or has none), and when both sources are crawler sources, which keep
// their existing behaviour. When it belongs to a different source and either
// side is a manual (newspaper) source, it is left alone, so each source's
// reconcile only ever sees stamps from its own runs. typeCache holds the types
// of the sources already looked up in this batch.
func (s *IngestionService) shouldRestamp(ctx context.Context, incoming models.Source, matchedSourceID *uint, typeCache map[uint]models.SourceType) (bool, error) {
	if matchedSourceID == nil || *matchedSourceID == incoming.ID {
		return true, nil
	}
	matchedType, known := typeCache[*matchedSourceID]
	if !known {
		matched, err := s.sources.GetSourceByID(ctx, *matchedSourceID)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// The matched job's source is gone, so no reconcile will ever claim it.
			return true, nil
		}
		if err != nil {
			return false, err
		}
		matchedType = matched.Type
		typeCache[*matchedSourceID] = matchedType
	}
	return incoming.Type != models.SourceTypeManual && matchedType != models.SourceTypeManual, nil
}

// extractedJob is the shape the LLM is asked to return, matching Schema.
type extractedJob struct {
	JobType struct {
		Type string `json:"type"`
	} `json:"job_type"`
	WorkMode      string `json:"work_mode"`
	NoOfVacancies int    `json:"no_of_vacancies"`
	MetaData      struct {
		GeoData struct {
			Province string `json:"province"`
		} `json:"geo_data"`
		CountryCode           string  `json:"country_code"`
		JobMarket             string  `json:"job_market"`
		PostedAt              string  `json:"posted_at"`
		ConfidenceScore       float64 `json:"confidence_score"`
		FormalityID           uint    `json:"formality_id"`
		GenderID              uint    `json:"gender_id"`
		VocationalEducationID uint    `json:"vocational_education_id"`
		EmploymentSectorID    uint    `json:"employment_sector_id"`
		EducationLevelID      uint    `json:"education_level_id"`
		ExperienceID          uint    `json:"experience_id"`
	} `json:"meta_data"`
	Skills []struct {
		Skill string `json:"skill"`
	} `json:"skills"`
}

// extractAndClassify asks the LLM to fill in the fields not already
// known from the raw crawl, classifies industry + occupation, and
// assembles the final JobPost.
//
// employer/job_role/location/description/source come directly from the
// raw crawled input rather than being re-derived by the LLM.
func (s *IngestionService) extractAndClassify(ctx context.Context, raw RawJobInput, sig []uint32) (models.JobPost, error) {
	jobText := fmt.Sprintf(
		"Employer: %s\nJob Role: %s\nLocation: %s\nSource: %s\n\nDescription:\n%s",
		raw.Employer, raw.JobRole, raw.Location, raw.Source, raw.Description,
	)

	// Occupation first: a job with no group to go in is skipped, and that
	// should not cost the extraction LLM call.
	occupation, err := s.occupationClassifier.ClassifyWithSuggestion(ctx, jobText)
	if err != nil {
		return models.JobPost{}, fmt.Errorf("occupation classification: %w", err)
	}
	if occupation.NoFit() {
		created, err := s.occupationSuggestions.Suggest(ctx, occupation.SuggestedRole, occupation.UnitGroupID)
		if err != nil {
			if errors.Is(err, service.ErrValidation) {
				return models.JobPost{}, fmt.Errorf("recording occupation suggestion: %w", err)
			}
			return models.JobPost{}, fmt.Errorf("%w: recording occupation suggestion: %v", ErrTransientExtractionFailure, err)
		}
		return models.JobPost{}, &SkippedJobError{Role: occupation.SuggestedRole, UnitGroupID: occupation.UnitGroupID, NewSuggestion: created}
	}
	occupationGroupID := occupation.ID

	schema, instruction, options, err := s.metadataBuilder.Build(ctx)
	if err != nil {
		return models.JobPost{}, fmt.Errorf("building extraction schema: %w", err)
	}

	schemaJSON, err := json.Marshal(schema)
	if err != nil {
		return models.JobPost{}, fmt.Errorf("marshaling extraction schema: %w", err)
	}

	prompt := buildExtractionPrompt(instruction, schemaJSON, jobText)

	content, err := s.llmClient.Chat(ctx, prompt)
	if err != nil {
		return models.JobPost{}, fmt.Errorf("llm extraction call: %w", wrapLLMErr(err))
	}

	var extracted extractedJob
	if err := json.Unmarshal([]byte(stripJSONFences(content)), &extracted); err != nil {
		return models.JobPost{}, fmt.Errorf("%w: parsing llm extraction response: %v", ErrTransientExtractionFailure, err)
	}

	industrySubclassID, err := s.industryClassifier.Classify(ctx, jobText)
	if err != nil {
		return models.JobPost{}, fmt.Errorf("industry classification: %w", err)
	}

	postedAt, err := parsePostedAt(extracted.MetaData.PostedAt)
	if err != nil {
		return models.JobPost{}, fmt.Errorf("invalid posted_at date: %w", err)
	}

	skills := make([]models.Skill, 0, len(extracted.Skills))
	for _, sk := range extracted.Skills {
		if sk.Skill != "" {
			skills = append(skills, models.Skill{Skill: sk.Skill})
		}
	}

	formalityID := validateID("formality_id", extracted.MetaData.FormalityID, options.validFormalities)
	genderID := validateID("gender_id", extracted.MetaData.GenderID, options.validGenders)
	vocationalEducationID := validateID("vocational_education_id", extracted.MetaData.VocationalEducationID, options.validVocationalEducations)
	employmentSectorID := validateID("employment_sector_id", extracted.MetaData.EmploymentSectorID, options.validEmploymentSectors)
	educationLevelID := validateID("education_level_id", extracted.MetaData.EducationLevelID, options.validEducationLevels)
	experienceID := validateID("experience_id", extracted.MetaData.ExperienceID, options.validExperiences)
	crawlerRunID := raw.CrawlerRunID

	workMode := normalizeWorkMode(extracted.WorkMode)
	countryCode := normalizeCountryCode(extracted.MetaData.CountryCode)
	jobMarket, overridden := normalizeJobMarket(extracted.MetaData.JobMarket, countryCode)
	if overridden {
		log.Printf("ingestion: job %s: job_market %q contradicts country_code %q; using %q",
			raw.JobID, extracted.MetaData.JobMarket, countryCode, jobMarket)
	}

	// The save step looks the code up in the country table. A code that is
	// not there leaves the country empty instead of failing the job.
	var country *models.Country
	if countryCode != "" {
		country = &models.Country{Code: countryCode}
	}

	var geoData *models.GeoData
	if province := strings.TrimSpace(extracted.MetaData.GeoData.Province); province != "" && jobMarket == models.JobMarketLocal {
		geoData = &models.GeoData{Province: province}
	}

	// A job that carries its source id is saved under that id, which SaveOneJob
	// re-checks; otherwise the name is resolved at save time, as crawlers expect.
	var (
		sourceRef *models.Source
		sourceID  *uint
	)
	if raw.SourceID != 0 {
		id := raw.SourceID
		sourceID = &id
	} else {
		sourceRef = &models.Source{Name: raw.Source}
	}

	return models.JobPost{
		Employer:       &models.Employer{Name: raw.Employer},
		JobType:        &models.JobType{Type: extracted.JobType.Type},
		JobRole:        raw.JobRole,
		WorkMode:       workMode,
		JobDescription: raw.Description,
		Location:       raw.Location,
		NoOfVacancies:  extracted.NoOfVacancies,
		Skills:         skills,
		MetaData: models.JobMetaData{
			CrawlerRunID:          &crawlerRunID,
			GeoData:               geoData,
			JobMarket:             jobMarket,
			Country:               country,
			Source:                sourceRef,
			SourceID:              sourceID,
			AiVersion:             &models.AiVersion{Version: s.model},
			FormalityID:           nilIfZero(formalityID),
			GenderID:              nilIfZero(genderID),
			VocationalEducationID: nilIfZero(vocationalEducationID),
			EmploymentSectorID:    nilIfZero(employmentSectorID),
			EducationLevelID:      nilIfZero(educationLevelID),
			ExperienceID:          nilIfZero(experienceID),
			IndustrySubclassID:    nilIfZero(industrySubclassID),
			OccupationGroupID:     nilIfZero(occupationGroupID),
			PostedAt:              postedAt,
			ConfidenceScore:       extracted.MetaData.ConfidenceScore,
			MinhashSignature:      ToPQArray(sig),
		},
	}, nil
}

// logSkippedJob logs one job skipped because no occupation group fits it, with
// enough to find the job again, and a separate line the first time a role is
// suggested.
func (s *IngestionService) logSkippedJob(raw RawJobInput, skip *SkippedJobError) {
	log.Printf(
		"skipping job: no matching occupation group; suggested role %q under unit group %d (job_id=%q source=%q external_id=%q role=%q employer=%q crawler_run=%d)",
		skip.Role, skip.UnitGroupID, raw.JobID, raw.Source, raw.ExternalID, raw.JobRole, raw.Employer, raw.CrawlerRunID,
	)
	if skip.NewSuggestion {
		log.Printf("new occupation suggestion %q recorded", skip.Role)
	}
}

// normalizeWorkMode lower-cases and trims the LLM's work_mode and accepts
// only remote, onsite or hybrid. Anything else ("Remote ", "on-site", "")
// falls back to onsite: an invalid enum value would fail the insert, and
// the retries would each rerun the LLM extraction for nothing.
func normalizeWorkMode(raw string) models.WorkMode {
	switch m := models.WorkMode(strings.ToLower(strings.TrimSpace(raw))); m {
	case models.WorkModeRemote, models.WorkModeOnsite, models.WorkModeHybrid:
		return m
	}
	return models.WorkModeOnsite
}

// normalizeCountryCode turns the LLM's country code into the ISO 3166-1
// alpha-2 code the country table is keyed by, or "" when it is not a country.
//
// It accepts alpha-2, alpha-3 and numeric codes in any case, and replaces the
// codes ISO has retired, so "uk", "GBR" and "826" give "GB" and "BU" gives
// "MM". It gives "" for:
//   - an empty code, which the prompt asks for when the ad names no country;
//   - names and made-up codes such as "Sri Lanka" or "UAE";
//   - regions that are not countries: placeholders such as "ZZ", "QQ" and "AA",
//     and groups such as "EU" or "001". The job market is decided from the
//     code, so letting one through would make the job foreign.
//
// A real country that is missing from the country table still comes back as
// is. The table decides that when the job is saved.
func normalizeCountryCode(raw string) string {
	region, err := language.ParseRegion(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	region = region.Canonicalize()
	if !region.IsCountry() {
		return ""
	}
	return region.String()
}

// normalizeJobMarket decides the job market. When there is a country code it
// decides: Sri Lanka's code is local and any other is foreign, because the job
// market is where the work is performed and the code is the more specific
// answer to the same question. So the two fields can never disagree, and
// overridden reports that the LLM's own job_market (trimmed and lower-cased)
// was a valid one that said otherwise, for the caller to log.
//
// Without a code, the LLM's job_market is used when it is local or foreign, and
// anything else is local. The result is always a valid enum value, because an
// invalid one would fail the insert, and the retries would each rerun the LLM
// extraction for nothing. A contradiction is never an error for the same reason:
// the LLM answers the same way on a retry.
func normalizeJobMarket(raw, countryCode string) (market models.JobMarket, overridden bool) {
	given := models.JobMarket(strings.ToLower(strings.TrimSpace(raw)))
	validGiven := given == models.JobMarketLocal || given == models.JobMarketForeign

	if countryCode != "" {
		market = models.JobMarketForeign
		if countryCode == models.CountryCodeSriLanka {
			market = models.JobMarketLocal
		}
		return market, validGiven && given != market
	}
	if validGiven {
		return given, false
	}
	return models.JobMarketLocal, false
}

func parsePostedAt(raw string) (time.Time, error) {
	if raw == "" {
		return time.Now().UTC(), nil
	}
	return time.Parse(time.RFC3339, raw)
}

func validateID(field string, id uint, valid map[uint]struct{}) uint {
	if id == 0 {
		return 0
	}
	if _, ok := valid[id]; !ok {
		log.Printf("llm returned %s=%d, which was not among the offered options — treating as not set", field, id)
		return 0
	}
	return id
}

func nilIfZero(id uint) *uint {
	if id == 0 {
		return nil
	}
	return &id
}
