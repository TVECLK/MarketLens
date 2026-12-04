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

func (s *JobPostService) RestampListedJob(ctx context.Context, sourceID uint, externalID string, crawlerRunID uint) (bool, error) {
	return s.store.RestampListedJob(ctx, sourceID, externalID, crawlerRunID)
}

func (s *JobPostService) MarkListingsSeen(ctx context.Context, crawlerRunID, sourceID uint, externalIDs []string) ([]string, error) {
	return s.store.MarkListingsSeen(ctx, crawlerRunID, sourceID, externalIDs)
}

func (s *JobPostService) SaveOneJob(ctx context.Context, job *models.JobPost, lshIndexRecords []models.LshIndex, externalID string) error {
	return s.store.SaveOneJob(ctx, job, lshIndexRecords, externalID)
}

func (s *JobPostService) UpdateDuplicateJob(ctx context.Context, jobPostID, crawlerRunID, sourceID uint, externalID string) error {
	return s.store.UpdateDuplicateJob(ctx, jobPostID, crawlerRunID, sourceID, externalID)
}

func (s *JobPostService) ReconcileStaleVacancies(ctx context.Context, currentRunID uint, sources []string) (int64, error) {
	return s.store.ReconcileStaleVacancies(ctx, currentRunID, sources)
}
