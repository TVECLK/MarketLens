package ingestion

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"marketlens-go-backend/internal/models"
	"marketlens-go-backend/internal/repositories"

	"gorm.io/gorm"
)

// MaxSeenIDs caps the external ids in one MarkListingsSeen call. The crawler
// sends 500 per call.
const MaxSeenIDs = 1000

// SeenResult is the outcome of one check-in chunk.
type SeenResult struct {
	// Known is how many distinct ids belong to an open job, which now
	// carries the check-in's crawler run.
	Known int
	// UnknownIDs are the ids the backend does not hold as an open job, in
	// the order they were sent, without repeats. The crawler opens these.
	UnknownIDs []string
}

// SeenError is a MarkListingsSeen failure with the HTTP status to answer
// with: 400 for a bad request, 422 for a run or source the check-in can
// never succeed for, 503 when a retry may help. Message is safe to send to
// the client; Cause, if set, is the underlying error, which is only logged.
type SeenError struct {
	StatusCode int
	Message    string
	Cause      error
}

func (e *SeenError) Error() string {
	if e.Cause != nil {
		return e.Message + ": " + e.Cause.Error()
	}
	return e.Message
}

func (e *SeenError) Unwrap() error { return e.Cause }

// MarkListingsSeen is the check-in for one chunk of ads a crawler found on
// the listing pages of source. Ads the backend already holds as open jobs get
// crawlerRunID, so reconciliation keeps them open without the crawler opening
// them again; the rest are returned for the crawler to open and batch-save.
// The run and source are checked the same way as for batch-save. Only a web
// crawler run (kind CRAWLER) and a crawled source can check in: a newspaper
// upload session must never stamp crawled jobs, and a newspaper source has no
// ads to list.
func (s *IngestionService) MarkListingsSeen(ctx context.Context, crawlerRunID uint, source string, externalIDs []string) (SeenResult, error) {
	ids, err := cleanExternalIDs(externalIDs)
	if err != nil {
		return SeenResult{}, err
	}

	if crawlerRunID == 0 {
		return SeenResult{}, &SeenError{StatusCode: http.StatusBadRequest, Message: "crawler_run_id is required"}
	}
	if failure := s.checkListingRun(ctx, crawlerRunID); failure != nil {
		return SeenResult{}, &SeenError{StatusCode: failure.StatusCode, Message: failure.Error}
	}
	src, failure := s.lookupSource(ctx, RawJobInput{Source: source})
	if failure != nil {
		return SeenResult{}, &SeenError{StatusCode: failure.StatusCode, Message: failure.Error}
	}
	if src.Type == models.SourceTypeManual {
		return SeenResult{}, &SeenError{
			StatusCode: http.StatusUnprocessableEntity,
			Message:    fmt.Sprintf("source %q is a manual source; only crawled sources can check in", source),
		}
	}

	found, err := s.jobPosts.MarkListingsSeen(ctx, crawlerRunID, src.ID, ids)
	if err != nil {
		status := http.StatusServiceUnavailable
		if errors.Is(err, repositories.ErrPermanentSaveFailure) {
			status = http.StatusUnprocessableEntity
		}
		return SeenResult{}, &SeenError{StatusCode: status, Message: "marking listings seen failed", Cause: err}
	}

	known := make(map[string]bool, len(found))
	for _, id := range found {
		known[id] = true
	}
	unknown := make([]string, 0, len(ids)-len(known))
	for _, id := range ids {
		if !known[id] {
			unknown = append(unknown, id)
		}
	}
	return SeenResult{Known: len(known), UnknownIDs: unknown}, nil
}

// checkListingRun reports why a check-in for the run must be rejected, or nil
// if the run exists, is RUNNING and is a web crawler run. It is
// checkCrawlerRun plus the kind check, in one query, and answers with the same
// messages: an unknown, finished or non-crawler run (e.g. a newspaper upload
// session) is 422 so the crawler does not retry it; a lookup failure is 503 so
// it does.
func (s *IngestionService) checkListingRun(ctx context.Context, id uint) *FailedJob {
	// GetUploadSession returns the run whatever its kind; the kind is checked here
	run, err := s.crawlerRuns.GetUploadSession(ctx, id)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return &FailedJob{StatusCode: http.StatusUnprocessableEntity, Error: fmt.Sprintf("crawler run %d does not exist", id)}
	}
	if err != nil {
		return &FailedJob{StatusCode: http.StatusServiceUnavailable, Error: fmt.Sprintf("looking up crawler run %d: %v", id, err)}
	}
	if run.Status != "RUNNING" {
		return &FailedJob{StatusCode: http.StatusUnprocessableEntity, Error: fmt.Sprintf("crawler run %d is not running (status %s)", id, run.Status)}
	}
	if run.Kind != models.CrawlerRunKindCrawler {
		return &FailedJob{StatusCode: http.StatusUnprocessableEntity, Error: fmt.Sprintf("crawler run %d is not a web crawler run (kind %s)", id, run.Kind)}
	}
	return nil
}

// cleanExternalIDs trims each id the same way batch-save does, so both
// compare the same stored value, and drops repeats while keeping the order.
// An empty list, an empty id, an id over maxExternalIDLength or more than
// MaxSeenIDs ids is a 400.
func cleanExternalIDs(externalIDs []string) ([]string, error) {
	if len(externalIDs) == 0 {
		return nil, &SeenError{StatusCode: http.StatusBadRequest, Message: "external_ids must not be empty"}
	}
	if len(externalIDs) > MaxSeenIDs {
		return nil, &SeenError{StatusCode: http.StatusBadRequest, Message: fmt.Sprintf("external_ids has more than %d ids", MaxSeenIDs)}
	}

	ids := make([]string, 0, len(externalIDs))
	seen := make(map[string]bool, len(externalIDs))
	for _, raw := range externalIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, &SeenError{StatusCode: http.StatusBadRequest, Message: "external_ids must not contain an empty id"}
		}
		if utf8.RuneCountInString(id) > maxExternalIDLength {
			return nil, &SeenError{StatusCode: http.StatusBadRequest, Message: fmt.Sprintf("external_ids has an id longer than %d characters", maxExternalIDLength)}
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, nil
}
