package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"gorm.io/gorm"

	"marketlens-go-backend/internal/models"
	"marketlens-go-backend/internal/repositories"
	"marketlens-go-backend/internal/service"
	"marketlens-go-backend/internal/testutil"
)

func newSuggestionService(t *testing.T) (*service.OccupationSuggestionService, *gorm.DB) {
	t.Helper()
	db := testutil.SetupTestDB(t)
	return service.NewServices(repositories.NewStore(db)).OccupationSuggestions, db
}

func seedUnitGroup(t *testing.T, db *gorm.DB) uint {
	t.Helper()
	major := models.MajorGroup{Name: "Professionals", Code: "2"}
	sub := models.SubMajorGroup{Name: "ICT Professionals", Code: "25"}
	minor := models.MinorGroup{Name: "Software Developers", Code: "251"}
	unit := models.UnitGroup{Name: "Software Developers", Code: "2512"}
	if err := db.Create(&major).Error; err != nil {
		t.Fatal(err)
	}
	sub.MajorGroupID = major.ID
	if err := db.Create(&sub).Error; err != nil {
		t.Fatal(err)
	}
	minor.SubMajorGroupID = sub.ID
	if err := db.Create(&minor).Error; err != nil {
		t.Fatal(err)
	}
	unit.MinorGroupID = minor.ID
	if err := db.Create(&unit).Error; err != nil {
		t.Fatal(err)
	}
	return unit.ID
}

func TestOccupationSuggestionService_Suggest(t *testing.T) {
	ctx := context.Background()

	t.Run("records a role and reports it as new", func(t *testing.T) {
		svc, _ := newSuggestionService(t)
		created, err := svc.Suggest(ctx, "  Prompt Engineer ", 0)
		if err != nil || !created {
			t.Fatalf("Suggest() = (%v, %v), want (true, nil)", created, err)
		}

		list, err := svc.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 || list[0].Name != "Prompt Engineer" {
			t.Errorf("List() = %+v, want one trimmed suggestion", list)
		}
	})

	t.Run("a repeated role is not new and not an error", func(t *testing.T) {
		svc, _ := newSuggestionService(t)
		if _, err := svc.Suggest(ctx, "Prompt Engineer", 0); err != nil {
			t.Fatal(err)
		}
		created, err := svc.Suggest(ctx, "PROMPT ENGINEER", 0)
		if err != nil || created {
			t.Errorf("Suggest() = (%v, %v), want (false, nil)", created, err)
		}
	})

	t.Run("a role the unit group already has is not recorded", func(t *testing.T) {
		svc, db := newSuggestionService(t)
		unitID := seedUnitGroup(t, db)
		if err := db.Create(&models.OccupationGroup{UnitGroupID: unitID, Name: "Prompt Engineer", Code: "1"}).Error; err != nil {
			t.Fatal(err)
		}

		created, err := svc.Suggest(ctx, "prompt engineer", unitID)
		if err != nil || created {
			t.Errorf("Suggest() = (%v, %v), want (false, nil)", created, err)
		}
		if list, _ := svc.List(ctx); len(list) != 0 {
			t.Errorf("suggestions = %d, want 0", len(list))
		}
	})

	t.Run("blank names are rejected", func(t *testing.T) {
		svc, _ := newSuggestionService(t)
		for _, name := range []string{"", "   ", "\t\n"} {
			_, err := svc.Suggest(ctx, name, 0)
			if !errors.Is(err, service.ErrValidation) {
				t.Errorf("Suggest(%q) error = %v, want ErrValidation", name, err)
			}
		}
	})

	t.Run("names longer than 255 characters are rejected", func(t *testing.T) {
		svc, _ := newSuggestionService(t)

		if _, err := svc.Suggest(ctx, strings.Repeat("a", 255), 0); err != nil {
			t.Errorf("255-character name error = %v, want nil", err)
		}
		_, err := svc.Suggest(ctx, strings.Repeat("b", 256), 0)
		if !errors.Is(err, service.ErrValidation) {
			t.Errorf("256-character name error = %v, want ErrValidation", err)
		}
	})

	t.Run("the length limit counts characters, not bytes", func(t *testing.T) {
		svc, _ := newSuggestionService(t)
		// 255 Sinhala letters are far more than 255 bytes but are allowed.
		if _, err := svc.Suggest(ctx, strings.Repeat("අ", 255), 0); err != nil {
			t.Errorf("error = %v, want nil", err)
		}
	})
}

func TestOccupationSuggestionService_ListAndReject(t *testing.T) {
	ctx := context.Background()
	svc, _ := newSuggestionService(t)

	for _, name := range []string{"Prompt Engineer", "Data Steward"} {
		if _, err := svc.Suggest(ctx, name, 0); err != nil {
			t.Fatal(err)
		}
	}
	list, err := svc.List(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("List() = (%d items, %v), want 2 items", len(list), err)
	}

	if err := svc.Reject(ctx, list[0].ID); err != nil {
		t.Fatalf("Reject() error = %v", err)
	}
	list, _ = svc.List(ctx)
	if len(list) != 1 {
		t.Errorf("after reject List() has %d items, want 1", len(list))
	}

	if err := svc.Reject(ctx, 999); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Errorf("Reject(unknown) error = %v, want gorm.ErrRecordNotFound", err)
	}
}

func TestOccupationSuggestionService_CreateOccupationGroup(t *testing.T) {
	ctx := context.Background()

	t.Run("adds the group and removes the suggestion", func(t *testing.T) {
		svc, db := newSuggestionService(t)
		unitID := seedUnitGroup(t, db)
		if _, err := svc.Suggest(ctx, "Prompt Engineer", 0); err != nil {
			t.Fatal(err)
		}
		list, _ := svc.List(ctx)

		group := models.OccupationGroup{UnitGroupID: unitID, Name: "Prompt Engineer", Code: "2512.9"}
		if err := svc.CreateOccupationGroup(ctx, &group, &list[0].ID); err != nil {
			t.Fatalf("CreateOccupationGroup() error = %v", err)
		}

		if group.ID == 0 {
			t.Error("group.ID = 0, want it filled in")
		}
		if list, _ = svc.List(ctx); len(list) != 0 {
			t.Errorf("suggestions left = %d, want 0", len(list))
		}
	})

	t.Run("the admin may rename the role; the suggestion is still removed by id", func(t *testing.T) {
		svc, db := newSuggestionService(t)
		unitID := seedUnitGroup(t, db)
		svc.Suggest(ctx, "Prompt Engineer", 0)
		list, _ := svc.List(ctx)

		group := models.OccupationGroup{UnitGroupID: unitID, Name: "AI Prompt Engineer", Code: "2512.9"}
		if err := svc.CreateOccupationGroup(ctx, &group, &list[0].ID); err != nil {
			t.Fatalf("CreateOccupationGroup() error = %v", err)
		}
		if list, _ = svc.List(ctx); len(list) != 0 {
			t.Errorf("suggestions left = %d, want 0", len(list))
		}
	})

	t.Run("without a suggestion it is the generic create and leaves suggestions alone", func(t *testing.T) {
		svc, db := newSuggestionService(t)
		unitID := seedUnitGroup(t, db)
		svc.Suggest(ctx, "Prompt Engineer", 0)

		group := models.OccupationGroup{UnitGroupID: unitID, Name: "Prompt Engineer", Code: "2512.9"}
		if err := svc.CreateOccupationGroup(ctx, &group, nil); err != nil {
			t.Fatalf("CreateOccupationGroup() error = %v", err)
		}
		if group.ID == 0 {
			t.Error("group.ID = 0, want it filled in")
		}
		if left, _ := svc.List(ctx); len(left) != 1 {
			t.Errorf("suggestions = %d, want 1 (untouched)", len(left))
		}
	})

	t.Run("without a suggestion it keeps the generic validation", func(t *testing.T) {
		svc, db := newSuggestionService(t)
		unitID := seedUnitGroup(t, db)

		for _, group := range []models.OccupationGroup{
			{UnitGroupID: unitID, Name: " ", Code: "1"},
			{UnitGroupID: unitID, Name: "X", Code: ""},
			{UnitGroupID: 999, Name: "X", Code: "1"},
		} {
			if err := svc.CreateOccupationGroup(ctx, &group, nil); !errors.Is(err, service.ErrValidation) {
				t.Errorf("CreateOccupationGroup(%+v) error = %v, want ErrValidation", group, err)
			}
		}
	})

	t.Run("without a suggestion a duplicate name is still allowed, as in the generic create", func(t *testing.T) {
		svc, db := newSuggestionService(t)
		unitID := seedUnitGroup(t, db)

		for _, code := range []string{"2512.1", "2512.2"} {
			group := models.OccupationGroup{UnitGroupID: unitID, Name: "Prompt Engineer", Code: code}
			if err := svc.CreateOccupationGroup(ctx, &group, nil); err != nil {
				t.Fatalf("CreateOccupationGroup(code %s) error = %v", code, err)
			}
		}
	})

	t.Run("validation failures write nothing", func(t *testing.T) {
		svc, db := newSuggestionService(t)
		unitID := seedUnitGroup(t, db)
		svc.Suggest(ctx, "Prompt Engineer", 0)
		list, _ := svc.List(ctx)

		tests := []struct {
			name  string
			group models.OccupationGroup
		}{
			{"missing name", models.OccupationGroup{UnitGroupID: unitID, Name: " ", Code: "1"}},
			{"missing code", models.OccupationGroup{UnitGroupID: unitID, Name: "X", Code: ""}},
			{"unit group does not exist", models.OccupationGroup{UnitGroupID: 999, Name: "X", Code: "1"}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				err := svc.CreateOccupationGroup(ctx, &tt.group, &list[0].ID)
				if !errors.Is(err, service.ErrValidation) {
					t.Errorf("error = %v, want ErrValidation", err)
				}
				if left, _ := svc.List(ctx); len(left) != 1 {
					t.Errorf("suggestions = %d, want 1 (must be untouched)", len(left))
				}
				var groups int64
				db.Model(&models.OccupationGroup{}).Count(&groups)
				if groups != 0 {
					t.Errorf("occupation groups = %d, want 0", groups)
				}
			})
		}
	})

	t.Run("duplicate name is ErrDuplicateOccupationGroup", func(t *testing.T) {
		svc, db := newSuggestionService(t)
		unitID := seedUnitGroup(t, db)
		first := models.OccupationGroup{UnitGroupID: unitID, Name: "Prompt Engineer", Code: "2512.1"}
		if err := svc.CreateOccupationGroup(ctx, &first, nil); err != nil {
			t.Fatal(err)
		}
		svc.Suggest(ctx, "Prompt Engineer", 0)
		list, _ := svc.List(ctx)

		again := models.OccupationGroup{UnitGroupID: unitID, Name: "prompt engineer", Code: "2512.2"}
		err := svc.CreateOccupationGroup(ctx, &again, &list[0].ID)

		if !errors.Is(err, service.ErrDuplicateOccupationGroup) {
			t.Errorf("error = %v, want ErrDuplicateOccupationGroup", err)
		}
		if left, _ := svc.List(ctx); len(left) != 1 {
			t.Errorf("suggestions = %d, want 1 (must be untouched)", len(left))
		}
	})

	t.Run("a database failure while checking the unit group is not a validation error", func(t *testing.T) {
		svc, db := newSuggestionService(t)
		sqlDB, _ := db.DB()
		sqlDB.Close()

		group := models.OccupationGroup{UnitGroupID: 1, Name: "X", Code: "1"}
		err := svc.CreateOccupationGroup(ctx, &group, nil)
		if err == nil || errors.Is(err, service.ErrValidation) {
			t.Errorf("error = %v, want a non-validation error", err)
		}
	})
}
