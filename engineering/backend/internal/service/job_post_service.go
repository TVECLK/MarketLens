package service

import (
	"context"
	"marketlens-go-backend/internal/models"
	"marketlens-go-backend/internal/repositories"
)

// JobPostService fronts the Store's job-post ingestion/dedup methods.
type JobPostService struct {
	store *repositories.Store
}

func NewJobPostService(store *repositories.Store) *JobPostService {
	return &JobPostService{store: store}
}

func (s *JobPostService) GetJobsByBucketKeys(ctx context.Context, bucketKeys []string) ([]models.JobPost, error) {
	return s.store.GetJobsByBucketKeys(ctx, bucketKeys)
}

func (s *JobPostService) SaveOneJob(ctx context.Context, job *models.JobPost, lshIndexRecords []models.LshIndex) error {
	return s.store.SaveOneJob(ctx, job, lshIndexRecords)
}

// SaveListedJob saves a crawled ad's job and lists the ad (externalID) as it.
func (s *JobPostService) SaveListedJob(ctx context.Context, job *models.JobPost, lshIndexRecords []models.LshIndex, externalID string) error {
	return s.store.SaveListedJob(ctx, job, lshIndexRecords, externalID)
}

// RestampListedJob stamps the open job a crawled ad is listed as with
// crawlerRunID, and reports whether there was one.
func (s *JobPostService) RestampListedJob(ctx context.Context, sourceID uint, externalID string, crawlerRunID uint) (bool, error) {
	return s.store.RestampListedJob(ctx, sourceID, externalID, crawlerRunID)
}

// MarkListingsSeen stamps the open jobs of the listed ads with crawlerRunID
// and returns the external ids that were found.
func (s *JobPostService) MarkListingsSeen(ctx context.Context, crawlerRunID, sourceID uint, externalIDs []string) ([]string, error) {
	return s.store.MarkListingsSeen(ctx, crawlerRunID, sourceID, externalIDs)
}

// SaveOneJobInSession saves a job for a newspaper upload session, only if that
// session is still running.
func (s *JobPostService) SaveOneJobInSession(ctx context.Context, job *models.JobPost, lshIndexRecords []models.LshIndex) error {
	return s.store.SaveOneJobInSession(ctx, job, lshIndexRecords)
}

// UpdateDuplicateJobInSession stamps a duplicate with a newspaper upload
// session's run, only if that session is still running.
func (s *JobPostService) UpdateDuplicateJobInSession(ctx context.Context, jobPostID, sessionRunID uint) error {
	return s.store.UpdateDuplicateJobInSession(ctx, jobPostID, sessionRunID)
}

func (s *JobPostService) UpdateDuplicateJob(ctx context.Context, jobPostID, crawlerRunID uint) error {
	return s.store.UpdateDuplicateJob(ctx, jobPostID, crawlerRunID)
}

// UpdateListedDuplicateJob is UpdateDuplicateJob that also lists a crawled ad
// (sourceID, externalID) as the matched job.
func (s *JobPostService) UpdateListedDuplicateJob(ctx context.Context, jobPostID, crawlerRunID, sourceID uint, externalID string) error {
	return s.store.UpdateListedDuplicateJob(ctx, jobPostID, crawlerRunID, sourceID, externalID)
}

func (s *JobPostService) ReconcileStaleVacancies(ctx context.Context, currentRunID uint, sources []string) (int64, error) {
	return s.store.ReconcileStaleVacancies(ctx, currentRunID, sources)
}
