package ingestion

import (
	"context"
	"fmt"
	"log"
	"strings"

	"marketlens-go-backend/internal/llm"
	"marketlens-go-backend/internal/models"
	"marketlens-go-backend/internal/service"
)

// OccupationClassifier walks Major Group -> Sub Major Group -> Minor
// Group -> Unit Group -> Occupation Group, using the same services the
// HTTP/MCP layers use.
type OccupationClassifier struct {
	majorGroups      *service.CRUDService[models.MajorGroup]
	subMajorGroups   *service.CRUDService[models.SubMajorGroup]
	minorGroups      *service.CRUDService[models.MinorGroup]
	unitGroups       *service.CRUDService[models.UnitGroup]
	occupationGroups *service.CRUDService[models.OccupationGroup]
	llmClient        *llm.Client
}

func NewOccupationClassifier(
	majorGroups *service.CRUDService[models.MajorGroup],
	subMajorGroups *service.CRUDService[models.SubMajorGroup],
	minorGroups *service.CRUDService[models.MinorGroup],
	unitGroups *service.CRUDService[models.UnitGroup],
	occupationGroups *service.CRUDService[models.OccupationGroup],
	llmClient *llm.Client,
) *OccupationClassifier {
	return &OccupationClassifier{
		majorGroups:      majorGroups,
		subMajorGroups:   subMajorGroups,
		minorGroups:      minorGroups,
		unitGroups:       unitGroups,
		occupationGroups: occupationGroups,
		llmClient:        llmClient,
	}
}

// OccupationResult is the outcome of classifying one job.
type OccupationResult struct {
	// ID is the occupation_group_id, 0 if the job was not matched.
	ID uint
	// SuggestedRole is set only when the walk reached a unit group and no
	// occupation group under it fits the job: the job may be a new role the
	// classification does not have yet. UnitGroupID is that unit group. A walk
	// that stopped above the unit group, or where the LLM proposed no usable
	// name, leaves both empty: that is a plain "no match", not a new role.
	SuggestedRole string
	UnitGroupID   uint
}

// NoFit reports whether the job looks like a role the classification lacks.
func (r OccupationResult) NoFit() bool { return r.SuggestedRole != "" }

// Classify returns the final occupation_group_id, or 0 if no match was
// found at any level.
func (c *OccupationClassifier) Classify(ctx context.Context, jobText string) (uint, error) {
	res, err := c.ClassifyWithSuggestion(ctx, jobText)
	return res.ID, err
}

// ClassifyWithSuggestion is Classify, but when the job reaches a unit group
// and none of its occupation groups fit, it reports the role name the LLM
// proposed (see OccupationResult).
func (c *OccupationClassifier) ClassifyWithSuggestion(ctx context.Context, jobText string) (OccupationResult, error) {
	levels := []Level{
		{
			Name: "Major Group",
			Fetch: func(uint) ([]Option, error) {
				items, _, err := c.majorGroups.GetAll(ctx, 0, 0, nil, nil)
				if err != nil {
					return nil, err
				}
				return toOptions(items, func(i models.MajorGroup) (uint, string) { return i.ID, i.Name }), nil
			},
		},
		{
			Name: "Sub Major Group",
			Fetch: func(majorID uint) ([]Option, error) {
				items, err := c.subMajorGroups.GetByParent(ctx, majorID, nil, nil)
				if err != nil {
					return nil, err
				}
				return toOptions(items, func(i models.SubMajorGroup) (uint, string) { return i.ID, i.Name }), nil
			},
		},
		{
			Name: "Minor Group",
			Fetch: func(subMajorID uint) ([]Option, error) {
				items, err := c.minorGroups.GetByParent(ctx, subMajorID, nil, nil)
				if err != nil {
					return nil, err
				}
				return toOptions(items, func(i models.MinorGroup) (uint, string) { return i.ID, i.Name }), nil
			},
		},
		{
			Name: "Unit Group",
			Fetch: func(minorID uint) ([]Option, error) {
				items, err := c.unitGroups.GetByParent(ctx, minorID, nil, nil)
				if err != nil {
					return nil, err
				}
				return toOptions(items, func(i models.UnitGroup) (uint, string) { return i.ID, i.Name }), nil
			},
		},
		{
			Name:        "Occupation Group",
			SuggestName: true,
			Fetch: func(unitID uint) ([]Option, error) {
				items, err := c.occupationGroups.GetByParent(ctx, unitID, nil, nil)
				if err != nil {
					return nil, err
				}
				return toOptions(items, func(i models.OccupationGroup) (uint, string) { return i.ID, i.Name }), nil
			},
		},
	}

	walk, err := WalkDetailed(ctx, c.llmClient, jobText, levels)
	if err != nil {
		return OccupationResult{}, err
	}
	res := OccupationResult{ID: walk.ID}
	if walk.SuggestedName == "" {
		return res, nil
	}

	// The LLM said none of the listed groups fit but may still name one that
	// exists (a reworded title for the same occupation). That is a match, not
	// a new role: suggesting it would only end in a duplicate-name error when
	// an admin tried to add it.
	existing, err := c.occupationGroups.GetByParent(ctx, walk.ParentID, nil, nil)
	if err != nil {
		return OccupationResult{}, fmt.Errorf("%w: fetching occupation groups to check the suggested role: %v", ErrTransientExtractionFailure, err)
	}
	for _, g := range existing {
		// walk.SuggestedName already has its whitespace normalized (cleanRoleName),
		// while a stored name may keep doubled spaces, so normalize that side too.
		if strings.EqualFold(normalizeSpaces(g.Name), walk.SuggestedName) {
			log.Printf("llm proposed new role %q, which is the existing occupation group %d — using that group", walk.SuggestedName, g.ID)
			return OccupationResult{ID: g.ID}, nil
		}
	}

	res.SuggestedRole = walk.SuggestedName
	res.UnitGroupID = walk.ParentID
	return res, nil
}
