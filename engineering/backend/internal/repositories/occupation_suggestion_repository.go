package repositories

import (
	"context"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"marketlens-go-backend/internal/models"
)

// normalizeRoleName is how two role names are judged to be the same role:
// case ignored, surrounding whitespace dropped and every run of whitespace
// inside collapsed to one space.
func normalizeRoleName(name string) string {
	return strings.ToLower(strings.Join(strings.Fields(name), " "))
}

// lockRoleName takes a transaction-scoped advisory lock keyed by the role
// name, held until the transaction ends. Recording a suggestion and adding the
// occupation group for the same role both take it, so they run one after the
// other and cannot miss each other's writes: without it, an approval could
// commit between the crawler's check and its insert, and the insert would
// bring back a suggestion for a role that now has a group.
//
// It is a no-op outside Postgres: SQLite, which the tests use, has no advisory
// locks and already runs one writer at a time.
func lockRoleName(tx *gorm.DB, name string) error {
	if tx.Dialector.Name() != "postgres" {
		return nil
	}
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", normalizeRoleName(name)).Error
}

// occupationGroupNameExists reports whether the unit group already has a
// (not deleted) occupation group named name, ignoring case and whitespace
// differences. The names are compared here, not in SQL, so spacing is judged
// the same way everywhere; one unit group has few occupation groups.
func occupationGroupNameExists(tx *gorm.DB, unitGroupID uint, name string) (bool, error) {
	var names []string
	err := tx.Model(&models.OccupationGroup{}).Where("unit_group_id = ?", unitGroupID).Pluck("name", &names).Error
	if err != nil {
		return false, err
	}
	want := normalizeRoleName(name)
	for _, existing := range names {
		if normalizeRoleName(existing) == want {
			return true, nil
		}
	}
	return false, nil
}

// UpsertOccupationSuggestion records a role that has no matching occupation
// group in unitGroupID yet. created reports whether a new row was inserted:
// false means there was nothing to add, because either a suggestion with the
// same name (ignoring case and surrounding whitespace) already existed, or an
// admin has added that role to the unit group since the caller found no match.
// Neither is an error.
//
// The unique index on lower(trim(name)) keeps one suggestion per role even
// when several batches suggest it at once, which is why the insert is an ON
// CONFLICT DO NOTHING and not a lookup followed by an insert. The check for an
// existing group and the insert run under lockRoleName, so a concurrent
// approval of the same role cannot slip between them. unitGroupID is only used
// for that check; a suggestion does not record it.
func (r *Store) UpsertOccupationSuggestion(ctx context.Context, name string, unitGroupID uint) (created bool, err error) {
	name = strings.TrimSpace(name)
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockRoleName(tx, name); err != nil {
			return err
		}
		exists, err := occupationGroupNameExists(tx, unitGroupID, name)
		if err != nil || exists {
			return err
		}
		suggestion := models.OccupationSuggestion{Name: name}
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&suggestion)
		created = res.RowsAffected > 0
		return res.Error
	})
	if err != nil {
		return false, err
	}
	return created, nil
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
// has an occupation group with the same name (ignoring case and whitespace
// differences).
//
// It holds lockRoleName for the group's name, so a crawler recording a
// suggestion for the same role either finishes first (and this deletes it) or
// starts after this commits (and sees the new group).
func (r *Store) CreateOccupationGroupWithSuggestion(ctx context.Context, group *models.OccupationGroup, suggestionID *uint) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockRoleName(tx, group.Name); err != nil {
			return err
		}

		exists, err := occupationGroupNameExists(tx, group.UnitGroupID, group.Name)
		if err != nil {
			return err
		}
		if exists {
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
