package repositories

import (
	"context"
	"errors"
	"fmt"
	"marketlens-go-backend/internal/models"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (r *Store) GetJobsByBucketKeys(ctx context.Context, bucketKeys []string) ([]models.JobPost, error) {
	var jobs []models.JobPost

	err := r.db.WithContext(ctx).Distinct("job_post.*").
		Joins("JOIN lsh_index ON lsh_index.job_post_id = job_post.id").
		Joins("JOIN meta_data ON meta_data.job_post_id = job_post.id").
		Where("lsh_index.bucket_key IN ? AND meta_data.end_date IS NULL", bucketKeys).
		Preload("MetaData").
		Find(&jobs).Error

	if err != nil {
		return nil, err
	}
	return jobs, nil
}

// upsertListing records that the ad externalID on sourceID is stored as
// jobPostID. If the ad is already listed, the row is pointed at jobPostID:
// callers try RestampListedJob first, so an existing row here points at a
// job that has since closed, and the ad now belongs to the new one.
func upsertListing(tx *gorm.DB, sourceID uint, externalID string, jobPostID uint) error {
	listing := models.SourceListing{SourceID: sourceID, ExternalID: externalID, JobPostID: jobPostID}
	return tx.Omit("Source", "JobPost").Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "source_id"}, {Name: "external_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"job_post_id"}),
	}).Create(&listing).Error
}

// RestampListedJob is the fast path for an ad that is already stored: if the
// ad externalID on sourceID is listed and its job is still open, it sets that
// job's crawler_run_id and reports true. It reports false, with nothing
// changed, if the ad is not listed or its job has closed.
func (r *Store) RestampListedJob(ctx context.Context, sourceID uint, externalID string, crawlerRunID uint) (bool, error) {
	listed := r.db.WithContext(ctx).Model(&models.SourceListing{}).
		Select("job_post_id").
		Where("source_id = ? AND external_id = ?", sourceID, externalID)

	result := r.db.WithContext(ctx).Table("meta_data").
		Where("job_post_id IN (?) AND end_date IS NULL", listed).
		Update("crawler_run_id", crawlerRunID)
	if result.Error != nil {
		return false, wrapSaveErr(result.Error, "listed job update failed")
	}
	return result.RowsAffected > 0, nil
}

// MarkListingsSeen handles one check-in chunk for a source: every ad in
// externalIDs that is listed on an open job gives that job crawlerRunID, so
// reconciliation keeps it open. It returns the ids that were found, in no
// particular order; an ad that is not listed, or whose job has closed, is
// not found. Both steps run in one transaction.
func (r *Store) MarkListingsSeen(ctx context.Context, crawlerRunID, sourceID uint, externalIDs []string) ([]string, error) {
	if len(externalIDs) == 0 {
		return nil, nil
	}

	var found []string
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var listed []models.SourceListing
		if err := tx.Model(&models.SourceListing{}).
			Select("source_listing.external_id, source_listing.job_post_id").
			Joins("JOIN meta_data ON meta_data.job_post_id = source_listing.job_post_id").
			Where("source_listing.source_id = ? AND source_listing.external_id IN ? AND meta_data.end_date IS NULL",
				sourceID, externalIDs).
			Find(&listed).Error; err != nil {
			return err
		}
		if len(listed) == 0 {
			return nil
		}

		// Several ads can be listed on one job (merged ads); update it once.
		jobIDs := make([]uint, 0, len(listed))
		seenJob := make(map[uint]bool, len(listed))
		for _, l := range listed {
			found = append(found, l.ExternalID)
			if !seenJob[l.JobPostID] {
				seenJob[l.JobPostID] = true
				jobIDs = append(jobIDs, l.JobPostID)
			}
		}

		return tx.Table("meta_data").
			Where("job_post_id IN ? AND end_date IS NULL", jobIDs).
			Update("crawler_run_id", crawlerRunID).Error
	})
	if err != nil {
		return nil, wrapSaveErr(err, "marking listings seen failed")
	}
	return found, nil
}

// SaveOneJob persists a single new job — employer/job_type/skills
// FirstOrCreate lookups, geo and source lookups, ai_version FirstOrCreate,
// the job itself, then its LSH records keyed off the job's real DB id —
// in its own transaction, isolated from every other job in the batch.
// A non-empty externalID also records the job's ad in source_listing; it is
// skipped for a job without a source.
func (r *Store) SaveOneJob(ctx context.Context, job *models.JobPost, lshIndexRecords []models.LshIndex, externalID string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Employer (FirstOrCreate)
		if job.Employer != nil && job.Employer.Name != "" {
			var employer models.Employer
			if err := tx.Where(models.Employer{Name: job.Employer.Name}).
				FirstOrCreate(&employer).Error; err != nil {
				return wrapSaveErr(err, "employer lookup failed")
			}
			job.EmployerID = &employer.ID
		}
		job.Employer = nil

		// JobType (FirstOrCreate)
		if job.JobType != nil && job.JobType.Type != "" {
			var jt models.JobType
			if err := tx.Where(models.JobType{Type: job.JobType.Type}).
				FirstOrCreate(&jt).Error; err != nil {
				return wrapSaveErr(err, "job_type lookup failed")
			}
			job.JobTypeID = &jt.ID
		}
		job.JobType = nil

		// Skills (FirstOrCreate per skill)
		var linkedSkills []models.Skill
		for _, s := range job.Skills {
			if s.Skill == "" {
				continue
			}
			var skill models.Skill
			if err := tx.Where(models.Skill{Skill: s.Skill}).
				FirstOrCreate(&skill).Error; err != nil {
				return wrapSaveErr(err, fmt.Sprintf("skill '%s' lookup failed", s.Skill))
			}
			linkedSkills = append(linkedSkills, skill)
		}
		job.Skills = linkedSkills

		// Geo (lookup only, no create)
		if job.MetaData.GeoData != nil && job.MetaData.GeoData.Province != "" {
			var geo models.GeoData
			err := tx.Where("province = ?", job.MetaData.GeoData.Province).
				First(&geo).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: province '%s' not registered in geo_data",
					ErrPermanentSaveFailure, job.MetaData.GeoData.Province)
			} else if err != nil {
				return wrapSaveErr(err, "geo lookup failed")
			}
			job.MetaData.GeoDataID = &geo.ID
		}
		job.MetaData.GeoData = nil

		// Source (lookup only, no create: sources are created through the API).
		// Deleted sources are excluded by GORM's soft-delete filter. A disabled
		// source is rejected here too, so a source disabled mid-batch, or a
		// caller that skips ingestion's checkSource, can't save jobs for it.
		if job.MetaData.Source != nil && job.MetaData.Source.Name != "" {
			var source models.Source
			err := tx.Where("name = ?", job.MetaData.Source.Name).
				First(&source).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: source '%s' not registered",
					ErrPermanentSaveFailure, job.MetaData.Source.Name)
			} else if err != nil {
				return wrapSaveErr(err, "source lookup failed")
			}
			if !source.IsActive {
				return fmt.Errorf("%w: source '%s' is disabled",
					ErrPermanentSaveFailure, job.MetaData.Source.Name)
			}
			job.MetaData.SourceID = &source.ID
		}
		job.MetaData.Source = nil

		// AiVersion (FirstOrCreate)
		if job.MetaData.AiVersion != nil && job.MetaData.AiVersion.Version != "" {
			var av models.AiVersion
			if err := tx.Where(models.AiVersion{Version: job.MetaData.AiVersion.Version}).
				FirstOrCreate(&av).Error; err != nil {
				return wrapSaveErr(err, "ai_version lookup failed")
			}
			job.MetaData.AiVersionID = &av.ID
		}
		job.MetaData.AiVersion = nil

		// Save JobPost (cascades MetaData + join table)
		if err := tx.Create(job).Error; err != nil {
			return wrapSaveErr(err, "job insert failed")
		}

		for i := range lshIndexRecords {
			lshIndexRecords[i].JobPostID = job.ID
		}
		if len(lshIndexRecords) > 0 {
			if err := tx.Omit("JobPost").Create(&lshIndexRecords).Error; err != nil {
				return wrapSaveErr(err, "lsh_index insert failed")
			}
		}

		if externalID != "" && job.MetaData.SourceID != nil {
			if err := upsertListing(tx, *job.MetaData.SourceID, externalID, job.ID); err != nil {
				return wrapSaveErr(err, "source_listing insert failed")
			}
		}

		return nil
	})
}

// UpdateDuplicateJob records that an already-saved job was seen again in
// crawlerRunID, in its own transaction. A non-empty externalID also records
// the ad (on sourceID) in source_listing as this job, so the ad is known on
// later runs even though it was merged rather than saved.
func (r *Store) UpdateDuplicateJob(ctx context.Context, jobPostID, crawlerRunID, sourceID uint, externalID string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Table("meta_data").
			Where("job_post_id = ?", jobPostID).
			Update("crawler_run_id", crawlerRunID).Error; err != nil {
			return wrapSaveErr(err, "duplicate job update failed")
		}
		if externalID != "" {
			if err := upsertListing(tx, sourceID, externalID, jobPostID); err != nil {
				return wrapSaveErr(err, "source_listing insert failed")
			}
		}
		return nil
	})
}

// ReconcileStaleVacancies closes the open jobs of the given sources that were
// not seen in currentRunID, deleting their LSH and source_listing rows. Only
// active, non-deleted sources are reconciled. It returns how many jobs closed.
// currentRunID must be RUNNING: every open job not stamped with it is closed,
// so a finished or wrong run would close jobs that are still listed. An
// unknown run is gorm.ErrRecordNotFound, a finished one ErrRunNotRunning.
func (r *Store) ReconcileStaleVacancies(ctx context.Context, currentRunID uint, sources []string) (int64, error) {
	// Nothing to reconcile without a source; skip the database round trip
	if len(sources) == 0 {
		return 0, nil
	}

	var affectedRows int64
	now := time.Now()

	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var run models.CrawlerRun
		if err := tx.First(&run, currentRunID).Error; err != nil {
			return err
		}
		if run.Status != "RUNNING" {
			return fmt.Errorf("%w: run %d is %s", ErrRunNotRunning, currentRunID, run.Status)
		}

		// Only active, non-deleted sources are reconciled, whatever their type:
		// a source disabled or deleted mid-run keeps its open jobs.
		const staleCond = "(crawler_run_id IS NULL OR crawler_run_id <> ?) AND end_date IS NULL AND source_id IN (SELECT id FROM source WHERE name IN ? AND is_active = ? AND deleted_at IS NULL)"
		staleArgs := []interface{}{currentRunID, sources, true}
		stale := tx.Model(&models.JobMetaData{}).Select("job_post_id").Where(staleCond, staleArgs...)

		if err := tx.Where("job_post_id IN (?)", stale).Delete(&models.LshIndex{}).Error; err != nil {
			return err
		}

		// A closed job's ads are no longer known: if one is listed again, the
		// crawler opens it and it is saved as a new job. Deleted before the
		// update below, while the stale subquery still finds these jobs.
		if err := tx.Where("job_post_id IN (?)", stale).Delete(&models.SourceListing{}).Error; err != nil {
			return err
		}

		result := tx.Model(&models.JobMetaData{}).
			Where(staleCond, staleArgs...).
			Updates(map[string]interface{}{
				"end_date": &now,
			})
		if result.Error != nil {
			return result.Error
		}

		affectedRows = result.RowsAffected
		return nil
	})

	if err != nil {
		return 0, err
	}

	return affectedRows, nil
}
