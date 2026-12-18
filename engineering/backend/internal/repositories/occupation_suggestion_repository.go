package repositories

import (
	"context"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"marketlens-go-backend/internal/models"
)

// UpsertOccupationSuggestion records a role that has no matching occupation
// group yet. created reports whether a new row was inserted: false means a
// suggestion with the same name (ignoring case and surrounding whitespace)
// already existed, which is not an error. The unique index on
// lower(trim(name)) makes this safe when several batches suggest the same
// role at once, which is why the insert is an ON CONFLICT DO NOTHING and not
// a lookup followed by an insert.
func (r *Store) UpsertOccupationSuggestion(ctx context.Context, name string) (created bool, err error) {
	suggestion := models.OccupationSuggestion{Name: strings.TrimSpace(name)}
	res := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&suggestion)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// ListOccupationSuggestions returns every pending suggestion, newest first.
func (r *Store) ListOccupationSuggestions(ctx context.Context) ([]models.OccupationSuggestion, error) {
	var suggestions []models.OccupationSuggestion
	err := r.db.WithContext(ctx).Order("created_at DESC, id DESC").Find(&suggestions).Error
	return suggestions, err
}

// DeleteOccupationSuggestion removes one suggestion (a rejection). It
// returns gorm.ErrRecordNotFound if there is no such suggestion.
func (r *Store) DeleteOccupationSuggestion(ctx context.Context, id uint) error {
	res := r.db.WithContext(ctx).Delete(&models.OccupationSuggestion{}, id)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// CreateOccupationGroupWithSuggestion inserts the occupation group and, when
// suggestionID is given, deletes that suggestion, in one transaction: either
// both happen or neither does. A suggestion that is already gone is not an
// error, because the caller's intent (add the role) still holds. It returns
// ErrDuplicateOccupationGroup, and writes nothing, if the unit group already
// has an occupation group with the same name (ignoring case and surrounding
// whitespace).
func (r *Store) CreateOccupationGroupWithSuggestion(ctx context.Context, group *models.OccupationGroup, suggestionID *uint) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing int64
		err := tx.Model(&models.OccupationGroup{}).
			Where("unit_group_id = ? AND lower(trim(name)) = ?", group.UnitGroupID, strings.ToLower(strings.TrimSpace(group.Name))).
			Count(&existing).Error
		if err != nil {
			return err
		}
		if existing > 0 {
			return ErrDuplicateOccupationGroup
		}

		if err := tx.Create(group).Error; err != nil {
			return err
		}

		if suggestionID != nil {
			return tx.Delete(&models.OccupationSuggestion{}, *suggestionID).Error
		}
		return nil
	})
}
