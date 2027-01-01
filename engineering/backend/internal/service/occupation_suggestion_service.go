package service

import (
	"context"
	"strings"
	"unicode/utf8"

	"marketlens-go-backend/internal/models"
	"marketlens-go-backend/internal/repositories"
)

// MaxOccupationSuggestionNameLen matches the name column's VARCHAR(255).
const MaxOccupationSuggestionNameLen = 255

// OccupationSuggestionService manages job roles that crawled ads mention but
// the occupation classification does not have yet.
type OccupationSuggestionService struct {
	store            *repositories.Store
	occupationGroups *CRUDService[models.OccupationGroup]
}

// NewOccupationSuggestionService takes the generic occupation group service
// so that adding a group without a suggestion goes through exactly the same
// create as the KPI hierarchy page.
func NewOccupationSuggestionService(store *repositories.Store, occupationGroups *CRUDService[models.OccupationGroup]) *OccupationSuggestionService {
	return &OccupationSuggestionService{store: store, occupationGroups: occupationGroups}
}

// Suggest records a role with no matching occupation group in unitGroupID.
// created is false when nothing was added: the same role (ignoring case and
// whitespace) is already waiting, or the role has been added to that unit group
// since the caller looked. Neither is an error.
func (s *OccupationSuggestionService) Suggest(ctx context.Context, name string, unitGroupID uint) (created bool, err error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return false, ValidationErrorf("name is required")
	}
	if utf8.RuneCountInString(name) > MaxOccupationSuggestionNameLen {
		return false, ValidationErrorf("name must be at most %d characters", MaxOccupationSuggestionNameLen)
	}
	return s.store.UpsertOccupationSuggestion(ctx, name, unitGroupID)
}

// List returns every pending suggestion, newest first.
func (s *OccupationSuggestionService) List(ctx context.Context) ([]models.OccupationSuggestion, error) {
	return s.store.ListOccupationSuggestions(ctx)
}

// Reject deletes a suggestion. It returns gorm.ErrRecordNotFound if there is
// no such suggestion.
func (s *OccupationSuggestionService) Reject(ctx context.Context, id uint) error {
	return s.store.DeleteOccupationSuggestion(ctx, id)
}

// CreateOccupationGroup adds an occupation group under a unit group.
//
// Without a suggestionID it is the generic occupation group create, unchanged.
//
// With a suggestionID it applies the same validation, then creates the group
// and deletes that suggestion in one transaction. This path is also stricter:
// a name that already exists under the unit group returns
// ErrDuplicateOccupationGroup, because approving a role that is already in
// the classification is the mistake worth catching. The generic create has no
// such check, so adding a duplicate through it is still allowed.
func (s *OccupationSuggestionService) CreateOccupationGroup(ctx context.Context, item *models.OccupationGroup, suggestionID *uint) error {
	if suggestionID == nil {
		return s.occupationGroups.Create(ctx, item)
	}
	if err := validateOccupationGroup(s.store)(ctx, item); err != nil {
		return err
	}
	return s.store.CreateOccupationGroupWithSuggestion(ctx, item, suggestionID)
}
