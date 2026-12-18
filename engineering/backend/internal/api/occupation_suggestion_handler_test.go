package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"marketlens-go-backend/internal/models"
	"marketlens-go-backend/internal/repositories"
	"marketlens-go-backend/internal/service"
	"marketlens-go-backend/internal/testutil"
)

// suggestionTestEnv wires the real handlers to an in-memory database, without
// auth, so the tests cover the handler and service behavior. Route
// protection is covered separately by TestOccupationSuggestionRoutes_RequireAuth.
type suggestionTestEnv struct {
	db     *gorm.DB
	router *gin.Engine
	h      *Handler
}

func newSuggestionTestEnv(t *testing.T) *suggestionTestEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := testutil.SetupTestDB(t)
	h := NewHandler(nil, service.NewServices(repositories.NewStore(db)), nil)

	r := gin.New()
	r.GET("/occupation/suggestions", h.GetOccupationSuggestionsHandler)
	r.DELETE("/occupation/suggestions/:id", h.RejectOccupationSuggestionHandler)
	r.POST("/occupation-groups", h.CreateOccupationGroupHandler)
	return &suggestionTestEnv{db: db, router: r, h: h}
}

func (e *suggestionTestEnv) do(method, path string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		switch b := body.(type) {
		case string:
			buf.WriteString(b)
		default:
			_ = json.NewEncoder(&buf).Encode(b)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w
}

func (e *suggestionTestEnv) seedUnitGroup(t *testing.T) uint {
	t.Helper()
	major := models.MajorGroup{Name: "Professionals", Code: "2"}
	if err := e.db.Create(&major).Error; err != nil {
		t.Fatal(err)
	}
	sub := models.SubMajorGroup{MajorGroupID: major.ID, Name: "ICT", Code: "25"}
	if err := e.db.Create(&sub).Error; err != nil {
		t.Fatal(err)
	}
	minor := models.MinorGroup{SubMajorGroupID: sub.ID, Name: "Developers", Code: "251"}
	if err := e.db.Create(&minor).Error; err != nil {
		t.Fatal(err)
	}
	unit := models.UnitGroup{MinorGroupID: minor.ID, Name: "Software", Code: "2512"}
	if err := e.db.Create(&unit).Error; err != nil {
		t.Fatal(err)
	}
	return unit.ID
}

func (e *suggestionTestEnv) seedSuggestion(t *testing.T, name string) uint {
	t.Helper()
	s := models.OccupationSuggestion{Name: name}
	if err := e.db.Create(&s).Error; err != nil {
		t.Fatal(err)
	}
	return s.ID
}

func (e *suggestionTestEnv) suggestionCount(t *testing.T) int64 {
	t.Helper()
	var n int64
	e.db.Model(&models.OccupationSuggestion{}).Count(&n)
	return n
}

func TestGetOccupationSuggestionsHandler(t *testing.T) {
	t.Run("empty list is an empty array, not null", func(t *testing.T) {
		e := newSuggestionTestEnv(t)
		w := e.do(http.MethodGet, "/occupation/suggestions", nil)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		if string(raw["suggestions"]) != "[]" {
			t.Errorf("suggestions = %s, want []", raw["suggestions"])
		}
		if string(raw["count"]) != "0" {
			t.Errorf("count = %s, want 0", raw["count"])
		}
	})

	t.Run("lists pending suggestions, newest first", func(t *testing.T) {
		e := newSuggestionTestEnv(t)
		e.seedSuggestion(t, "Prompt Engineer")
		e.seedSuggestion(t, "Data Steward")

		w := e.do(http.MethodGet, "/occupation/suggestions", nil)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		var got occupationSuggestionListResponse
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Count != 2 || len(got.Suggestions) != 2 {
			t.Fatalf("got %+v, want 2 suggestions", got)
		}
		if got.Suggestions[0].Name != "Data Steward" {
			t.Errorf("first = %q, want the newest (Data Steward)", got.Suggestions[0].Name)
		}
		if got.Suggestions[0].ID == 0 || got.Suggestions[0].CreatedAt.IsZero() {
			t.Errorf("id and created_at must be set: %+v", got.Suggestions[0])
		}
	})

	t.Run("a database failure is a server error", func(t *testing.T) {
		e := newSuggestionTestEnv(t)
		sqlDB, _ := e.db.DB()
		sqlDB.Close()

		w := e.do(http.MethodGet, "/occupation/suggestions", nil)
		if w.Code < 500 {
			t.Errorf("status = %d, want a 5xx", w.Code)
		}
	})
}

func TestRejectOccupationSuggestionHandler(t *testing.T) {
	t.Run("deletes the suggestion", func(t *testing.T) {
		e := newSuggestionTestEnv(t)
		id := e.seedSuggestion(t, "Prompt Engineer")
		keep := e.seedSuggestion(t, "Data Steward")

		w := e.do(http.MethodDelete, "/occupation/suggestions/"+strconv.Itoa(int(id)), nil)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
		}
		var got messageResponse
		json.Unmarshal(w.Body.Bytes(), &got)
		if got.Message == "" {
			t.Error("message is empty")
		}
		var left []models.OccupationSuggestion
		e.db.Find(&left)
		if len(left) != 1 || left[0].ID != keep {
			t.Errorf("remaining = %+v, want only the other suggestion", left)
		}
	})

	t.Run("unknown id is 404", func(t *testing.T) {
		e := newSuggestionTestEnv(t)
		w := e.do(http.MethodDelete, "/occupation/suggestions/999", nil)
		if w.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", w.Code)
		}
	})

	t.Run("non-numeric id is 400", func(t *testing.T) {
		e := newSuggestionTestEnv(t)
		e.seedSuggestion(t, "Prompt Engineer")
		w := e.do(http.MethodDelete, "/occupation/suggestions/abc", nil)
		if w.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", w.Code)
		}
		if e.suggestionCount(t) != 1 {
			t.Error("nothing may be deleted on a bad id")
		}
	})
}

func TestCreateOccupationGroupHandler_WithSuggestion(t *testing.T) {
	t.Run("adds the group and removes the suggestion", func(t *testing.T) {
		e := newSuggestionTestEnv(t)
		unitID := e.seedUnitGroup(t)
		id := e.seedSuggestion(t, "Prompt Engineer")

		w := e.do(http.MethodPost, "/occupation-groups", map[string]any{
			"unit_group_id": unitID, "name": "Prompt Engineer", "code": "2512.9", "suggestion_id": id,
		})

		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201 (%s)", w.Code, w.Body.String())
		}
		var created models.OccupationGroup
		json.Unmarshal(w.Body.Bytes(), &created)
		if created.ID == 0 || created.Name != "Prompt Engineer" || created.UnitGroupID != unitID {
			t.Errorf("response = %+v", created)
		}
		if e.suggestionCount(t) != 0 {
			t.Error("the suggestion must be deleted with the group")
		}
	})

	t.Run("without suggestion_id it behaves as before", func(t *testing.T) {
		e := newSuggestionTestEnv(t)
		unitID := e.seedUnitGroup(t)
		e.seedSuggestion(t, "Prompt Engineer")

		w := e.do(http.MethodPost, "/occupation-groups", map[string]any{
			"unit_group_id": unitID, "name": "Prompt Engineer", "code": "2512.9",
		})

		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201 (%s)", w.Code, w.Body.String())
		}
		if e.suggestionCount(t) != 1 {
			t.Error("suggestions must be untouched without a suggestion_id")
		}
	})

	t.Run("duplicate name with a suggestion is 409 and keeps the suggestion", func(t *testing.T) {
		e := newSuggestionTestEnv(t)
		unitID := e.seedUnitGroup(t)
		e.db.Create(&models.OccupationGroup{UnitGroupID: unitID, Name: "Prompt Engineer", Code: "1"})
		id := e.seedSuggestion(t, "Prompt Engineer")

		w := e.do(http.MethodPost, "/occupation-groups", map[string]any{
			"unit_group_id": unitID, "name": "prompt engineer", "code": "2", "suggestion_id": id,
		})

		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409 (%s)", w.Code, w.Body.String())
		}
		if e.suggestionCount(t) != 1 {
			t.Error("the suggestion must survive a failed add")
		}
	})

	t.Run("unknown unit group is 400", func(t *testing.T) {
		e := newSuggestionTestEnv(t)
		id := e.seedSuggestion(t, "Prompt Engineer")

		w := e.do(http.MethodPost, "/occupation-groups", map[string]any{
			"unit_group_id": 999, "name": "Prompt Engineer", "code": "1", "suggestion_id": id,
		})

		if w.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", w.Code)
		}
		if e.suggestionCount(t) != 1 {
			t.Error("the suggestion must survive a failed add")
		}
	})

	t.Run("bad payloads are 400", func(t *testing.T) {
		e := newSuggestionTestEnv(t)
		for name, body := range map[string]any{
			"not json":          "{nope",
			"missing name":      map[string]any{"unit_group_id": 1, "code": "1"},
			"missing code":      map[string]any{"unit_group_id": 1, "name": "X"},
			"missing unit":      map[string]any{"name": "X", "code": "1"},
			"string suggestion": map[string]any{"unit_group_id": 1, "name": "X", "code": "1", "suggestion_id": "abc"},
		} {
			if w := e.do(http.MethodPost, "/occupation-groups", body); w.Code != http.StatusBadRequest {
				t.Errorf("%s: status = %d, want 400", name, w.Code)
			}
		}
	})
}

// The three routes must be registered (a clash with the :standard/:level
// wildcard routes would panic) and must refuse a request with no token.
func TestOccupationSuggestionRoutes_RequireAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := testutil.SetupTestDB(t)
	h := NewHandler(nil, service.NewServices(repositories.NewStore(db)), nil)
	r := gin.New()
	RegisterRoutes(r, h, nil)

	for _, tt := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/occupation/suggestions"},
		{http.MethodDelete, "/api/v1/occupation/suggestions/1"},
		{http.MethodPost, "/api/v1/occupation-groups"},
	} {
		req := httptest.NewRequest(tt.method, tt.path, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a token: status = %d, want 401", tt.method, tt.path, w.Code)
		}
	}
}
