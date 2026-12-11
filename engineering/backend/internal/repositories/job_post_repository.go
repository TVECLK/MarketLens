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

// lockRunningUploadSession is called inside the transaction of a job write made
// for a newspaper upload session. It reads the session's run row with a shared
// lock and refuses the write unless the session is still RUNNING. A batch can
// outlive its session: ingestion checks the run once per batch, so a batch that
// is still being processed when its idle session is replaced would otherwise
// keep stamping jobs with the ended session's id and overwrite the stamps of
// its replacement. CreateManualUploadSession takes the same row's update lock to
// replace a session, so a write that holds the shared lock finishes first, and a
// write that starts after the replacement sees FAILED and is refused. Many
// writes can share the lock at once. Only the *InSession writes call this, so
// web crawlers, whose runs are not upload sessions, are never checked or locked.
func lockRunningUploadSession(tx *gorm.DB, runID uint) error {
	var run models.CrawlerRun
	err := tx.Clauses(clause.Locking{Strength: "SHARE"}).
		Where("id = ? AND kind = ?", runID, models.CrawlerRunKindManualUpload).
		Take(&run).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return wrapSaveErr(err, "upload session lookup failed")
	}
	if run.Status != "RUNNING" {
		return fmt.Errorf("%w: upload session %d is no longer running", ErrPermanentSaveFailure, runID)
	}
	return nil
}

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

// SaveOneJob persists a single new job — employer/job_type/skills
// FirstOrCreate lookups, geo and source lookups, ai_version FirstOrCreate,
// the job itself, then its LSH records keyed off the job's real DB id —
// in its own transaction, isolated from every other job in the batch.
func (r *Store) SaveOneJob(ctx context.Context, job *models.JobPost, lshIndexRecords []models.LshIndex) error {
	return r.saveOneJob(ctx, job, lshIndexRecords, false, "")
}

// SaveListedJob is SaveOneJob for a crawled ad with an id on its source
// (externalID): the ad is listed as the saved job in source_listing. If the
// ad is already listed as an open job, that job is stamped with the job's
// crawler run instead and nothing new is saved. An empty externalID saves the
// job exactly as SaveOneJob does.
func (r *Store) SaveListedJob(ctx context.Context, job *models.JobPost, lshIndexRecords []models.LshIndex, externalID string) error {
	return r.saveOneJob(ctx, job, lshIndexRecords, false, externalID)
}

// SaveOneJobInSession is SaveOneJob for a newspaper upload session: the job is
// not saved unless the session its crawler_run_id names is still RUNNING,
// checked under a lock shared with the session's replacement.
func (r *Store) SaveOneJobInSession(ctx context.Context, job *models.JobPost, lshIndexRecords []models.LshIndex) error {
	return r.saveOneJob(ctx, job, lshIndexRecords, true, "")
}

func (r *Store) saveOneJob(ctx context.Context, job *models.JobPost, lshIndexRecords []models.LshIndex, inSession bool, externalID string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if inSession && job.MetaData.CrawlerRunID != nil {
			if err := lockRunningUploadSession(tx, *job.MetaData.CrawlerRunID); err != nil {
				return err
			}
		}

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

		// Listed ad: a save of the same ad running at the same time waits here
		// and then finds the job the first one saved, so the ad is never saved
		// as two jobs. Its job only needs this run's id.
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

		if listed {
			if err := upsertListing(tx, *job.MetaData.SourceID, externalID, job.ID); err != nil {
				return wrapSaveErr(err, "source_listing insert failed")
			}
		}

		return nil
	})
}

// UpdateDuplicateJob records that an already-saved job was seen again in
// crawlerRunID, in its own transaction.
func (r *Store) UpdateDuplicateJob(ctx context.Context, jobPostID uint, crawlerRunID uint) error {
	return r.updateDuplicateJob(ctx, jobPostID, crawlerRunID, false, 0, "")
}

// UpdateListedDuplicateJob is UpdateDuplicateJob for a crawled ad with an id
// on its source: the ad (sourceID, externalID) is also listed as the matched
// job, so the next check-in finds it without opening the ad again. If the ad
// is already listed on another open job, that job is restamped instead. An
// empty externalID updates the job exactly as UpdateDuplicateJob does.
func (r *Store) UpdateListedDuplicateJob(ctx context.Context, jobPostID uint, crawlerRunID uint, sourceID uint, externalID string) error {
	return r.updateDuplicateJob(ctx, jobPostID, crawlerRunID, false, sourceID, externalID)
}

// UpdateDuplicateJobInSession is UpdateDuplicateJob for a newspaper upload
// session: the write is refused unless the session is still RUNNING, checked
// under a lock shared with the session's replacement.
func (r *Store) UpdateDuplicateJobInSession(ctx context.Context, jobPostID uint, sessionRunID uint) error {
	return r.updateDuplicateJob(ctx, jobPostID, sessionRunID, true, 0, "")
}

func (r *Store) updateDuplicateJob(ctx context.Context, jobPostID uint, crawlerRunID uint, inSession bool, sourceID uint, externalID string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if inSession {
			if err := lockRunningUploadSession(tx, crawlerRunID); err != nil {
				return err
			}
		}
		// The ad may already be listed on another open job (an earlier run, or
		// a save running at the same time): that job is restamped instead, and
		// the ad stays listed on it.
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

// ErrNotCrawlerRun means the run is not a web crawler run, so it cannot be used
// to reconcile crawler sources. A newspaper upload session is reconciled only
// by FinishUploadSession, for its own source.
var ErrNotCrawlerRun = errors.New("run is not a crawler run")

// ReconcileStaleVacancies closes the open jobs of the named sources that
// currentRunID did not see. The run must be a web crawler run (kind CRAWLER):
// a newspaper upload session returns ErrNotCrawlerRun and closes nothing. It
// must also still be RUNNING: a finished run returns ErrRunNotRunning.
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
		if run.Kind != models.CrawlerRunKindCrawler {
			return ErrNotCrawlerRun
		}
		// A finished run must not close anything: a late or repeated reconcile
		// would close every job a newer run has stamped since.
		if run.Status != "RUNNING" {
			return fmt.Errorf("%w: run %d is %s", ErrRunNotRunning, currentRunID, run.Status)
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
// are not stamped with currentRunID, and removes their LSH rows and the ad
// listings that point to them.
func closeStale(tx *gorm.DB, currentRunID uint, sourceCond string, sourceArgs ...interface{}) (int64, error) {
	now := time.Now()

	staleCond := "(crawler_run_id IS NULL OR crawler_run_id <> ?) AND end_date IS NULL AND " + sourceCond
	staleArgs := append([]interface{}{currentRunID}, sourceArgs...)
	stale := tx.Model(&models.JobMetaData{}).Select("job_post_id").Where(staleCond, staleArgs...)

	if err := tx.Where("job_post_id IN (?)", stale).Delete(&models.LshIndex{}).Error; err != nil {
		return 0, err
	}

	// A closed job's ads are no longer listed, so an ad listed again later is
	// saved as a new job. Must run before end_date is set, while the stale
	// subquery still matches.
	if err := tx.Where("job_post_id IN (?)", stale).Delete(&models.SourceListing{}).Error; err != nil {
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
