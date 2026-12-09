package repositories

import (
	"context"
	"errors"
	"marketlens-go-backend/internal/models"
	"time"

	"gorm.io/gorm"
)

func (r *Store) CreateCrawlerRun(ctx context.Context) (models.CrawlerRun, error) {
	now := time.Now()
	run := models.CrawlerRun{
		StartedAt: &now,
		Status:    "RUNNING",
	}

	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now()
		err := tx.Model(&models.CrawlerRun{}).
			Where("status = ?", "RUNNING").
			Updates(map[string]interface{}{
				"status":      "FAILED",
				"finished_at": &now,
			}).Error
		if err != nil {
			return err
		}

		if err := tx.Create(&run).Error; err != nil {
			return err
		}

		return nil
	})

	if err != nil {
		return models.CrawlerRun{}, err
	}

	return run, nil
}

// GetCrawlerRunStatus returns the status of the crawler run with this id,
// or gorm.ErrRecordNotFound if no such run is recorded.
func (r *Store) GetCrawlerRunStatus(ctx context.Context, id uint) (string, error) {
	var run models.CrawlerRun
	if err := r.db.WithContext(ctx).Select("status").First(&run, id).Error; err != nil {
		return "", err
	}
	return run.Status, nil
}

func (r *Store) CompleteCrawlerRun(ctx context.Context, id uint, status string) error {
	now := time.Now()
	res := r.db.WithContext(ctx).Model(&models.CrawlerRun{}).Where("id = ?", id).Updates(map[string]interface{}{
		"finished_at": &now,
		"status":      status, // 'COMPLETED' or 'FAILED'
	})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// ActiveManualSession returns when the newest running session that has saved
// jobs for the named source started, or nil if there is none. Only runs that
// started after since count, so a session that was abandoned long ago stops
// blocking the source. A manual source only receives jobs from manual uploads,
// so a running run with jobs for it is a manual upload session. A session that
// has not saved anything yet is not found.
func (r *Store) ActiveManualSession(ctx context.Context, sourceName string, since time.Time) (*time.Time, error) {
	var run models.CrawlerRun
	err := r.db.WithContext(ctx).
		Where("status = ? AND started_at > ?", "RUNNING", since).
		Where("EXISTS (SELECT 1 FROM meta_data m JOIN source s ON s.id = m.source_id "+
			"WHERE m.crawler_run_id = crawler_runs.id AND s.name = ? AND s.deleted_at IS NULL)", sourceName).
		Order("started_at DESC").
		Take(&run).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return run.StartedAt, nil
}
