package service

import (
	"context"
	"marketlens-go-backend/internal/models"
	"marketlens-go-backend/internal/repositories"
	"time"
)

// UploadSessionBusyError is returned when another user already has a running
// upload session for the source.
type UploadSessionBusyError = repositories.UploadSessionBusyError

// UploadSessionNotRunningError is returned when finishing an upload session that
// is no longer running.
type UploadSessionNotRunningError = repositories.UploadSessionNotRunningError

// CrawlerRunService fronts the Store's crawler-run tracking methods.
type CrawlerRunService struct {
	store *repositories.Store
}

func NewCrawlerRunService(store *repositories.Store) *CrawlerRunService {
	return &CrawlerRunService{store: store}
}

func (s *CrawlerRunService) CreateCrawlerRun(ctx context.Context) (models.CrawlerRun, error) {
	return s.store.CreateCrawlerRun(ctx)
}

// GetCrawlerRunStatus returns the status of a crawler run, or
// gorm.ErrRecordNotFound if no such run is recorded.
func (s *CrawlerRunService) GetCrawlerRunStatus(ctx context.Context, id uint) (string, error) {
	return s.store.GetCrawlerRunStatus(ctx, id)
}

// validCrawlerRunStatuses are the only values a caller may set via
// CompleteCrawlerRun — anything else (a typo, a stray value) is rejected
// instead of being written straight into the crawler_runs.status column,
// where other code relies on it only ever being RUNNING/COMPLETED/FAILED.
var validCrawlerRunStatuses = map[string]bool{
	"COMPLETED": true,
	"FAILED":    true,
}

func (s *CrawlerRunService) CompleteCrawlerRun(ctx context.Context, id uint, status string) error {
	if !validCrawlerRunStatuses[status] {
		return ValidationErrorf("status must be one of COMPLETED, FAILED")
	}
	return s.store.CompleteCrawlerRun(ctx, id, status)
}

// CreateManualUploadSession starts, resumes or refuses a newspaper upload
// session for the source; see the store method for the rules. It never touches
// any other run.
func (s *CrawlerRunService) CreateManualUploadSession(ctx context.Context, sourceID uint, userID string, idleWindow time.Duration) (models.CrawlerRun, bool, error) {
	return s.store.CreateManualUploadSession(ctx, sourceID, userID, idleWindow)
}

// GetUploadSession returns the crawler run with this id.
func (s *CrawlerRunService) GetUploadSession(ctx context.Context, id uint) (models.CrawlerRun, error) {
	return s.store.GetUploadSession(ctx, id)
}

// TouchSessionActivity records that the upload session was just used.
func (s *CrawlerRunService) TouchSessionActivity(ctx context.Context, id uint) error {
	return s.store.TouchSessionActivity(ctx, id)
}

// FinishUploadSession closes the vacancies of the session's own source that the
// upload session did not contain and marks the session COMPLETED, atomically
// and only if it is still running. The source is the one stored on the session.
// It returns the number of vacancies closed.
func (s *CrawlerRunService) FinishUploadSession(ctx context.Context, runID uint) (int64, error) {
	return s.store.FinishUploadSession(ctx, runID)
}
