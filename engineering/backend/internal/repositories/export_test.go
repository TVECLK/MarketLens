package repositories

import (
	"context"

	"marketlens-go-backend/internal/models"
)

// ResolveStartConflictForTest exposes resolveStartConflict to the tests. The
// race it handles, two starts for one source at the same moment, cannot be
// reproduced reliably, so the tests check the decision made after the conflict.
func (r *Store) ResolveStartConflictForTest(ctx context.Context, sourceID uint, userID string) (models.CrawlerRun, bool, bool, error) {
	return r.resolveStartConflict(ctx, sourceID, userID)
}
