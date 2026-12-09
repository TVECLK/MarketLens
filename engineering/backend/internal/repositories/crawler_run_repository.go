package repositories

import (
	"context"
	"errors"
	"fmt"
	"marketlens-go-backend/internal/models"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// CreateCrawlerRun starts a web crawler run. Only other running web crawler
// runs are marked FAILED: a newspaper upload session is never ended by a
// crawler starting.
func (r *Store) CreateCrawlerRun(ctx context.Context) (models.CrawlerRun, error) {
	now := time.Now()
	run := models.CrawlerRun{
		StartedAt: &now,
		Status:    "RUNNING",
		Kind:      models.CrawlerRunKindCrawler,
		CreatedBy: models.CreatedByCrawler,
	}

	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now()
		err := tx.Model(&models.CrawlerRun{}).
			Where("status = ? AND kind = ?", "RUNNING", models.CrawlerRunKindCrawler).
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

// UploadSessionBusyError means another user already has a running upload
// session for the source. LastActivityAt is when it was last used, or the zero
// time if that is not known (the database refused a concurrent start).
type UploadSessionBusyError struct {
	LastActivityAt time.Time
}

func (e *UploadSessionBusyError) Error() string {
	return "an upload session for this source is already in progress"
}

// lastActivity is when a session was last used: its last saved batch, or its
// start if it has saved nothing.
func lastActivity(run models.CrawlerRun) time.Time {
	if run.LastActivityAt != nil {
		return *run.LastActivityAt
	}
	if run.StartedAt != nil {
		return *run.StartedAt
	}
	return run.CreatedAt
}

// isUniqueViolation reports whether err is a unique constraint violation, from
// Postgres (SQLSTATE 23505) or from SQLite, which the tests use.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// CreateManualUploadSession starts a newspaper upload session for the source,
// owned by userID. It never touches any other run. If the source already has a
// running session:
//   - one idle for longer than idleWindow is marked FAILED, closing no
//     vacancies, and a new session is created;
//   - the same user's session that is still active is returned (resumed);
//   - another user's session that is still active is refused with
//     *UploadSessionBusyError.
//
// The database allows only one running session per source, so two starts at the
// same moment cannot both succeed. The one that loses reads the winning session
// and is treated like any other start against it: resumed if it is the
// caller's own, refused if it belongs to someone else. If the winner has ended
// in the meantime the start is tried once more; if that also cannot be
// resolved the result is a *UploadSessionBusyError with no last-activity time.
func (r *Store) CreateManualUploadSession(ctx context.Context, sourceID uint, userID string, idleWindow time.Duration) (models.CrawlerRun, bool, error) {
	const attempts = 2
	for attempt := 1; ; attempt++ {
		run, resumed, err := r.startManualUploadSessionOnce(ctx, sourceID, userID, idleWindow)
		if err == nil {
			return run, resumed, nil
		}
		var busy *UploadSessionBusyError
		if errors.As(err, &busy) {
			return models.CrawlerRun{}, false, err
		}
		if !isUniqueViolation(err) {
			return models.CrawlerRun{}, false, fmt.Errorf("starting upload session: %w", err)
		}

		run, resumed, retry, err := r.resolveStartConflict(ctx, sourceID, userID)
		if !retry {
			return run, resumed, err
		}
		if attempt == attempts {
			return models.CrawlerRun{}, false, &UploadSessionBusyError{}
		}
	}
}

// resolveStartConflict decides what a start that lost to a concurrent start
// returns. The failed transaction cannot be reused, so it reads the winning
// running session in a fresh query: the caller's own session is resumed,
// another user's makes the start busy, and no winner (it ended in between)
// asks for a retry.
func (r *Store) resolveStartConflict(ctx context.Context, sourceID uint, userID string) (run models.CrawlerRun, resumed, retry bool, err error) {
	var winner models.CrawlerRun
	findErr := r.db.WithContext(ctx).
		Where("status = ? AND kind = ? AND source_id = ?", "RUNNING", models.CrawlerRunKindManualUpload, sourceID).
		Take(&winner).Error
	if errors.Is(findErr, gorm.ErrRecordNotFound) {
		return models.CrawlerRun{}, false, true, nil
	}
	if findErr != nil {
		return models.CrawlerRun{}, false, false, fmt.Errorf("starting upload session: %w", findErr)
	}
	if winner.CreatedBy != userID {
		return models.CrawlerRun{}, false, false, &UploadSessionBusyError{LastActivityAt: lastActivity(winner)}
	}
	now := time.Now()
	if err := r.db.WithContext(ctx).Model(&models.CrawlerRun{}).Where("id = ?", winner.ID).
		Update("last_activity_at", &now).Error; err != nil {
		return models.CrawlerRun{}, false, false, fmt.Errorf("starting upload session: %w", err)
	}
	winner.LastActivityAt = &now
	return winner, true, false, nil
}

// startManualUploadSessionOnce is one attempt to start the session. It returns
// the database's unique violation as it is, for CreateManualUploadSession to
// resolve.
func (r *Store) startManualUploadSessionOnce(ctx context.Context, sourceID uint, userID string, idleWindow time.Duration) (run models.CrawlerRun, resumed bool, err error) {
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now()

		// Locks the running session's row. FinishUploadSession locks the same row,
		// so a session being finished cannot be replaced halfway, and a replaced
		// session cannot be finished afterwards.
		var existing models.CrawlerRun
		findErr := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("status = ? AND kind = ? AND source_id = ?", "RUNNING", models.CrawlerRunKindManualUpload, sourceID).
			Take(&existing).Error
		switch {
		case findErr == nil:
			last := lastActivity(existing)
			if now.Sub(last) <= idleWindow {
				if existing.CreatedBy != userID {
					return &UploadSessionBusyError{LastActivityAt: last}
				}
				if err := tx.Model(&models.CrawlerRun{}).Where("id = ?", existing.ID).
					Update("last_activity_at", &now).Error; err != nil {
					return err
				}
				existing.LastActivityAt = &now
				run, resumed = existing, true
				return nil
			}
			// Idle too long: it is abandoned. End it without closing any vacancy.
			if err := tx.Model(&models.CrawlerRun{}).Where("id = ?", existing.ID).
				Updates(map[string]interface{}{"status": "FAILED", "finished_at": &now}).Error; err != nil {
				return err
			}
		case errors.Is(findErr, gorm.ErrRecordNotFound):
		default:
			return findErr
		}

		run = models.CrawlerRun{
			StartedAt:      &now,
			Status:         "RUNNING",
			Kind:           models.CrawlerRunKindManualUpload,
			SourceID:       &sourceID,
			CreatedBy:      userID,
			LastActivityAt: &now,
		}
		return tx.Create(&run).Error
	})
	if err != nil {
		return models.CrawlerRun{}, false, err
	}
	return run, resumed, nil
}

// GetUploadSession returns the crawler run with this id, or
// gorm.ErrRecordNotFound. The caller checks its kind, source and owner.
func (r *Store) GetUploadSession(ctx context.Context, id uint) (models.CrawlerRun, error) {
	var run models.CrawlerRun
	if err := r.db.WithContext(ctx).First(&run, id).Error; err != nil {
		return models.CrawlerRun{}, err
	}
	return run, nil
}

// TouchSessionActivity records that the upload session was just used, so it is
// not treated as idle. A run that no longer exists is gorm.ErrRecordNotFound.
func (r *Store) TouchSessionActivity(ctx context.Context, id uint) error {
	now := time.Now()
	res := r.db.WithContext(ctx).Model(&models.CrawlerRun{}).Where("id = ?", id).Update("last_activity_at", &now)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// UploadSessionNotRunningError means the upload session is no longer RUNNING
// (it finished, or another user replaced it), so it must not close anything.
type UploadSessionNotRunningError struct {
	Status string
}

func (e *UploadSessionNotRunningError) Error() string {
	return "upload session is not running (status " + e.Status + ")"
}

// ErrNotUploadSession means the run is not a newspaper upload session with a
// source, so it cannot be finished as one.
var ErrNotUploadSession = errors.New("run is not an upload session")

// FinishUploadSession ends a newspaper upload session: in one transaction it
// locks the run, checks it is still RUNNING, closes the open jobs of the
// session's source that the session did not contain, and marks the run
// COMPLETED. The source is the source_id stored on the session when it started,
// not a name: a name can be reassigned to a different source in the meantime.
//
// Doing all of it under the lock matters: CreateManualUploadSession locks the
// same row to replace an idle session, so the two cannot interleave. Without
// it, a session replaced between the caller's status check and the reconcile
// would still close the vacancies its replacement just saved, since they carry
// another run id. A session that is not RUNNING closes nothing and returns
// *UploadSessionNotRunningError; a run that is not an upload session returns
// ErrNotUploadSession. It returns the number of vacancies closed.
func (r *Store) FinishUploadSession(ctx context.Context, runID uint) (int64, error) {
	var closed int64
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var run models.CrawlerRun
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&run, runID).Error; err != nil {
			return err
		}
		if run.Kind != models.CrawlerRunKindManualUpload || run.SourceID == nil {
			return ErrNotUploadSession
		}
		if run.Status != "RUNNING" {
			return &UploadSessionNotRunningError{Status: run.Status}
		}

		n, err := closeStaleVacanciesBySourceID(tx, runID, *run.SourceID)
		if err != nil {
			return err
		}
		closed = n

		now := time.Now()
		return tx.Model(&models.CrawlerRun{}).Where("id = ?", runID).
			Updates(map[string]interface{}{"status": "COMPLETED", "finished_at": &now}).Error
	})
	if err != nil {
		return 0, err
	}
	return closed, nil
}
