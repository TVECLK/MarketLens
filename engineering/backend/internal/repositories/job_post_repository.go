package repositories

import (
	"context"
	"errors"
	"fmt"
	"marketlens-go-backend/internal/models"
	"time"

	"gorm.io/gorm"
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

// SaveOneJob persists a single new job — employer/job_type/skills
// FirstOrCreate lookups, geo and source lookups, ai_version FirstOrCreate,
// the job itself, then its LSH records keyed off the job's real DB id —
// in its own transaction, isolated from every other job in the batch.
func (r *Store) SaveOneJob(ctx context.Context, job *models.JobPost, lshIndexRecords []models.LshIndex) error {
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
		//
		// A job that already carries its source id (newspaper uploads) is checked
		// by that id and keeps it: its name may have been reassigned to another
		// source since the session was validated.
		if job.MetaData.SourceID != nil {
			var source models.Source
			err := tx.First(&source, *job.MetaData.SourceID).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: source %d not registered",
					ErrPermanentSaveFailure, *job.MetaData.SourceID)
			} else if err != nil {
				return wrapSaveErr(err, "source lookup failed")
			}
			if !source.IsActive {
				return fmt.Errorf("%w: source %d is disabled",
					ErrPermanentSaveFailure, source.ID)
			}
		} else if job.MetaData.Source != nil && job.MetaData.Source.Name != "" {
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

		return nil
	})
}

// UpdateDuplicateJob records that an already-saved job was seen again in
// crawlerRunID, in its own transaction.
func (r *Store) UpdateDuplicateJob(ctx context.Context, jobPostID uint, crawlerRunID uint) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Table("meta_data").
			Where("job_post_id = ?", jobPostID).
			Update("crawler_run_id", crawlerRunID).Error; err != nil {
			return wrapSaveErr(err, "duplicate job update failed")
		}
		return nil
	})
}

func (r *Store) ReconcileStaleVacancies(ctx context.Context, currentRunID uint, sources []string) (int64, error) {
	// Nothing to reconcile without a source; skip the database round trip
	if len(sources) == 0 {
		return 0, nil
	}

	var affectedRows int64

	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var run models.CrawlerRun
		if err := tx.First(&run, currentRunID).Error; err != nil {
			return err
		}

		var err error
		affectedRows, err = closeStaleVacancies(tx, currentRunID, sources)
		return err
	})

	if err != nil {
		return 0, err
	}

	return affectedRows, nil
}

// closeStaleVacancies closes the open jobs of the named sources that are not
// stamped with currentRunID and removes their LSH rows. It runs inside the
// caller's transaction, so the caller can make it atomic with other changes.
//
// Only active, non-deleted sources are reconciled, whatever their type: a
// source disabled or deleted mid-run keeps its open jobs.
func closeStaleVacancies(tx *gorm.DB, currentRunID uint, sources []string) (int64, error) {
	return closeStale(tx, currentRunID,
		"source_id IN (SELECT id FROM source WHERE name IN ? AND is_active = ? AND deleted_at IS NULL)",
		sources, true)
}

// closeStaleVacanciesBySourceID is closeStaleVacancies for one source picked by
// its id. A name can be reassigned to a different source after a session
// started, so a manual upload session closes vacancies by the id it stored.
func closeStaleVacanciesBySourceID(tx *gorm.DB, currentRunID uint, sourceID uint) (int64, error) {
	return closeStale(tx, currentRunID,
		"source_id IN (SELECT id FROM source WHERE id = ? AND is_active = ? AND deleted_at IS NULL)",
		sourceID, true)
}

// closeStale closes the open jobs that match sourceCond (with sourceArgs) and
// are not stamped with currentRunID, and removes their LSH rows.
func closeStale(tx *gorm.DB, currentRunID uint, sourceCond string, sourceArgs ...interface{}) (int64, error) {
	now := time.Now()

	staleCond := "(crawler_run_id IS NULL OR crawler_run_id <> ?) AND end_date IS NULL AND " + sourceCond
	staleArgs := append([]interface{}{currentRunID}, sourceArgs...)
	stale := tx.Model(&models.JobMetaData{}).Select("job_post_id").Where(staleCond, staleArgs...)

	if err := tx.Where("job_post_id IN (?)", stale).Delete(&models.LshIndex{}).Error; err != nil {
		return 0, err
	}

	result := tx.Model(&models.JobMetaData{}).
		Where(staleCond, staleArgs...).
		Updates(map[string]interface{}{
			"end_date": &now,
		})
	if result.Error != nil {
		return 0, result.Error
	}

	return result.RowsAffected, nil
}
