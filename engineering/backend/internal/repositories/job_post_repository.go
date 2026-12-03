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

// upsertListing lists the ad as jobPostID, replacing any existing listing.
func upsertListing(tx *gorm.DB, sourceID uint, externalID string, jobPostID uint) error {
	listing := models.SourceListing{SourceID: sourceID, ExternalID: externalID, JobPostID: jobPostID}
	return tx.Omit("Source", "JobPost").Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "source_id"}, {Name: "external_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"job_post_id"}),
	}).Create(&listing).Error
}

// lockListing serializes concurrent saves of one ad until tx ends (Postgres only).
func lockListing(tx *gorm.DB, sourceID uint, externalID string) error {
	if tx.Dialector.Name() != "postgres" {
		return nil
	}
	return tx.Exec("SELECT pg_advisory_xact_lock(CAST(? AS integer), hashtext(?))", sourceID, externalID).Error
}

// openListedJob returns the open job the ad is listed as, or 0 if none.
func openListedJob(tx *gorm.DB, sourceID uint, externalID string) (uint, error) {
	var ids []uint
	err := tx.Model(&models.SourceListing{}).
		Joins("JOIN meta_data ON meta_data.job_post_id = source_listing.job_post_id").
		Where("source_listing.source_id = ? AND source_listing.external_id = ? AND meta_data.end_date IS NULL",
			sourceID, externalID).
		Limit(1).
		Pluck("source_listing.job_post_id", &ids).Error
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	return ids[0], nil
}

// claimListing locks the ad and returns its open listed job (0 if none),
// restamping that job with crawlerRunID when given.
func claimListing(tx *gorm.DB, sourceID uint, externalID string, crawlerRunID *uint) (uint, error) {
	if err := lockListing(tx, sourceID, externalID); err != nil {
		return 0, wrapSaveErr(err, "source_listing lock failed")
	}
	listedJobID, err := openListedJob(tx, sourceID, externalID)
	if err != nil {
		return 0, wrapSaveErr(err, "source_listing lookup failed")
	}
	if listedJobID != 0 && crawlerRunID != nil {
		if err := tx.Table("meta_data").
			Where("job_post_id = ?", listedJobID).
			Update("crawler_run_id", *crawlerRunID).Error; err != nil {
			return 0, wrapSaveErr(err, "listed job update failed")
		}
	}
	return listedJobID, nil
}

// RestampListedJob stamps the ad's open listed job with crawlerRunID and
// reports whether one was found.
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

// MarkListingsSeen stamps the open jobs of the listed ads with crawlerRunID
// and returns the external ids that were found.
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

// SaveOneJob saves a new job with its lookups, LSH records and listing in one
// transaction. If the ad is already listed on an open job, it only restamps
// that job and leaves job.ID zero.
func (r *Store) SaveOneJob(ctx context.Context, job *models.JobPost, lshIndexRecords []models.LshIndex, externalID string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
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

		listed := externalID != "" && job.MetaData.SourceID != nil
		if listed {
			listedJobID, err := claimListing(tx, *job.MetaData.SourceID, externalID, job.MetaData.CrawlerRunID)
			if err != nil {
				return err
			}
			if listedJobID != 0 {
				return nil
			}
		}

		if job.Employer != nil && job.Employer.Name != "" {
			var employer models.Employer
			if err := tx.Where(models.Employer{Name: job.Employer.Name}).
				FirstOrCreate(&employer).Error; err != nil {
				return wrapSaveErr(err, "employer lookup failed")
			}
			job.EmployerID = &employer.ID
		}
		job.Employer = nil

		if job.JobType != nil && job.JobType.Type != "" {
			var jt models.JobType
			if err := tx.Where(models.JobType{Type: job.JobType.Type}).
				FirstOrCreate(&jt).Error; err != nil {
				return wrapSaveErr(err, "job_type lookup failed")
			}
			job.JobTypeID = &jt.ID
		}
		job.JobType = nil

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

		if job.MetaData.AiVersion != nil && job.MetaData.AiVersion.Version != "" {
			var av models.AiVersion
			if err := tx.Where(models.AiVersion{Version: job.MetaData.AiVersion.Version}).
				FirstOrCreate(&av).Error; err != nil {
				return wrapSaveErr(err, "ai_version lookup failed")
			}
			job.MetaData.AiVersionID = &av.ID
		}
		job.MetaData.AiVersion = nil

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

		if listed {
			if err := upsertListing(tx, *job.MetaData.SourceID, externalID, job.ID); err != nil {
				return wrapSaveErr(err, "source_listing insert failed")
			}
		}

		return nil
	})
}

// UpdateDuplicateJob restamps a matched job and lists the ad on it, unless the
// ad is already listed on another open job, which is restamped instead.
func (r *Store) UpdateDuplicateJob(ctx context.Context, jobPostID, crawlerRunID, sourceID uint, externalID string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if externalID != "" {
			listedJobID, err := claimListing(tx, sourceID, externalID, &crawlerRunID)
			if err != nil {
				return err
			}
			if listedJobID != 0 && listedJobID != jobPostID {
				return nil
			}
		}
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

// ReconcileStaleVacancies closes open jobs of active sources not seen in the
// RUNNING run currentRunID and returns how many closed.
func (r *Store) ReconcileStaleVacancies(ctx context.Context, currentRunID uint, sources []string) (int64, error) {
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

		const staleCond = "(crawler_run_id IS NULL OR crawler_run_id <> ?) AND end_date IS NULL AND source_id IN (SELECT id FROM source WHERE name IN ? AND is_active = ? AND deleted_at IS NULL)"
		staleArgs := []interface{}{currentRunID, sources, true}
		stale := tx.Model(&models.JobMetaData{}).Select("job_post_id").Where(staleCond, staleArgs...)

		if err := tx.Where("job_post_id IN (?)", stale).Delete(&models.LshIndex{}).Error; err != nil {
			return err
		}

		// Must run before end_date is set, while the stale subquery still matches.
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
