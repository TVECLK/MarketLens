package ingestion_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"

	"marketlens-go-backend/internal/ingestion"
	"marketlens-go-backend/internal/ingestion/mocks"
	"marketlens-go-backend/internal/llm"
	"marketlens-go-backend/internal/models"
)

func TestAskToPickOrSuggest(t *testing.T) {
	options := []ingestion.Option{{ID: 1, Name: "First"}, {ID: 2, Name: "Second"}}

	tests := []struct {
		name      string
		options   []ingestion.Option
		content   string
		wantID    uint
		wantName  string
		wantErr   error
		wantCalls int64
	}{
		{name: "accepts an id among the options", options: options, content: `{"id": 2}`, wantID: 2, wantCalls: 1},
		{name: "ignores a role name when an option was picked", options: options, content: `{"id": 1, "role_name": "Ignored"}`, wantID: 1, wantCalls: 1},
		{name: "none fits with a name", options: options, content: `{"id": 0, "role_name": "Prompt Engineer"}`, wantName: "Prompt Engineer", wantCalls: 1},
		{name: "a missing id means none fits", options: options, content: `{"role_name": "Prompt Engineer"}`, wantName: "Prompt Engineer", wantCalls: 1},
		{name: "null id means none fits", options: options, content: `{"id": null, "role_name": "Prompt Engineer"}`, wantName: "Prompt Engineer", wantCalls: 1},
		{name: "tidies whitespace in the name", options: options, content: `{"id": 0, "role_name": "  Prompt \n  Engineer  "}`, wantName: "Prompt Engineer", wantCalls: 1},
		{name: "none fits but no name gives no suggestion", options: options, content: `{"id": 0}`, wantCalls: 1},
		{name: "a blank name gives no suggestion", options: options, content: `{"id": 0, "role_name": "   "}`, wantCalls: 1},
		{name: "a name that is too long gives no suggestion", options: options, content: `{"id": 0, "role_name": "` + strings.Repeat("a", 256) + `"}`, wantCalls: 1},
		{name: "a name of exactly 255 characters is kept", options: options, content: `{"id": 0, "role_name": "` + strings.Repeat("a", 255) + `"}`, wantName: strings.Repeat("a", 255), wantCalls: 1},
		{
			// An id that was not offered is not the LLM saying "none of these".
			name: "a hallucinated id gives no match and no suggestion", options: options,
			content: `{"id": 999, "role_name": "Prompt Engineer"}`, wantCalls: 1,
		},
		{name: "handles a markdown-fenced response", options: options, content: "```json\n{\"id\": 0, \"role_name\": \"Drone Pilot\"}\n```", wantName: "Drone Pilot", wantCalls: 1},
		{
			// Unlike AskToPick, the LLM is still asked: the name is wanted.
			name: "no options still asks for the name", options: nil,
			content: `{"id": 0, "role_name": "Drone Pilot"}`, wantName: "Drone Pilot", wantCalls: 1,
		},
		{name: "no options and a made-up id gives no match", options: nil, content: `{"id": 5, "role_name": "X"}`, wantCalls: 1},
		{name: "unparseable content is a transient failure", options: options, content: "not json", wantErr: ingestion.ErrTransientExtractionFailure, wantCalls: 1},
		{name: "a non-string name is a transient failure", options: options, content: `{"id": 0, "role_name": 42}`, wantErr: ingestion.ErrTransientExtractionFailure, wantCalls: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int64
			client := mocks.NewMockLLM(t, func(string) string {
				calls.Add(1)
				return tt.content
			})

			id, name, err := ingestion.AskToPickOrSuggest(context.Background(), client, "some job", tt.options, "Test Level")

			if got := calls.Load(); got != tt.wantCalls {
				t.Errorf("LLM calls = %d, want %d", got, tt.wantCalls)
			}
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("error = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if id != tt.wantID || name != tt.wantName {
				t.Errorf("got (%d, %q), want (%d, %q)", id, name, tt.wantID, tt.wantName)
			}
		})
	}

	t.Run("an LLM outage is a transient failure", func(t *testing.T) {
		client := mocks.NewMockLLMStatus(t, 503)
		_, _, err := ingestion.AskToPickOrSuggest(context.Background(), client, "job", options, "Test Level")
		if !errors.Is(err, ingestion.ErrTransientExtractionFailure) {
			t.Errorf("error = %v, want ErrTransientExtractionFailure", err)
		}
	})

	t.Run("the prompt lists the options, the job and the rules", func(t *testing.T) {
		var prompt string
		client := mocks.NewMockLLM(t, func(p string) string { prompt = p; return `{"id": 1}` })
		ingestion.AskToPickOrSuggest(context.Background(), client, "Backend engineer", options, "Occupation Group")

		for _, want := range []string{"into a Occupation Group", "Backend engineer", "\n1: First\n", "\n2: Second\n", "role_name", "Title Case"} {
			if !strings.Contains(prompt, want) {
				t.Errorf("prompt is missing %q:\n%s", want, prompt)
			}
		}
	})

	t.Run("the prompt says so when there are no options", func(t *testing.T) {
		var prompt string
		client := mocks.NewMockLLM(t, func(p string) string { prompt = p; return `{"id": 0, "role_name": "X"}` })
		ingestion.AskToPickOrSuggest(context.Background(), client, "job", nil, "Occupation Group")
		if !strings.Contains(prompt, "(none defined yet)") {
			t.Errorf("prompt does not say no options exist:\n%s", prompt)
		}
	})
}

// walkLevels builds a walk of n levels whose Fetch always offers one option with
// the level's number as id; the last level may suggest names.
func walkLevels(n int, suggestLast bool, fetched *[]uint) []ingestion.Level {
	levels := make([]ingestion.Level, n)
	for i := range levels {
		i := i
		levels[i] = ingestion.Level{
			Name:        "Level" + itoa(i+1),
			SuggestName: suggestLast && i == n-1,
			Fetch: func(parent uint) ([]ingestion.Option, error) {
				if fetched != nil {
					*fetched = append(*fetched, parent)
				}
				return []ingestion.Option{{ID: uint(i + 1), Name: "Option"}}, nil
			},
		}
	}
	return levels
}

func TestWalkDetailed(t *testing.T) {
	ctx := context.Background()

	// answerByLevel replies to the prompt of each level by name.
	answerByLevel := func(answers map[string]string) mocks.Responder {
		return func(prompt string) string {
			for level, content := range answers {
				if strings.Contains(prompt, "into a "+level+".") {
					return content
				}
			}
			return `{"id": 0}`
		}
	}

	t.Run("a completed walk reports the final id and no stop", func(t *testing.T) {
		client := mocks.NewMockLLM(t, answerByLevel(map[string]string{"Level1": `{"id": 1}`, "Level2": `{"id": 2}`}))
		res, err := ingestion.WalkDetailed(ctx, client, "job", walkLevels(2, true, nil))
		if err != nil {
			t.Fatal(err)
		}
		if res != (ingestion.WalkResult{ID: 2}) {
			t.Errorf("result = %+v, want ID 2 only", res)
		}
	})

	t.Run("stopping at a plain level reports the level and its parent", func(t *testing.T) {
		client := mocks.NewMockLLM(t, answerByLevel(map[string]string{"Level1": `{"id": 1}`, "Level2": `{"id": 0}`}))
		res, err := ingestion.WalkDetailed(ctx, client, "job", walkLevels(3, true, nil))
		if err != nil {
			t.Fatal(err)
		}
		if res.ID != 0 || res.StoppedAt != "Level2" || res.ParentID != 1 || res.SuggestedName != "" {
			t.Errorf("result = %+v, want stopped at Level2 under parent 1, no name", res)
		}
	})

	t.Run("a plain level never yields a name, even if the LLM offers one", func(t *testing.T) {
		client := mocks.NewMockLLM(t, answerByLevel(map[string]string{"Level1": `{"id": 0, "role_name": "Sneaky"}`}))
		res, err := ingestion.WalkDetailed(ctx, client, "job", walkLevels(2, true, nil))
		if err != nil {
			t.Fatal(err)
		}
		if res.SuggestedName != "" || res.StoppedAt != "Level1" {
			t.Errorf("result = %+v, want a stop at Level1 with no name", res)
		}
	})

	t.Run("the suggesting level reports the proposed name and the parent id", func(t *testing.T) {
		client := mocks.NewMockLLM(t, answerByLevel(map[string]string{
			"Level1": `{"id": 1}`, "Level2": `{"id": 2}`, "Level3": `{"id": 0, "role_name": "Prompt Engineer"}`,
		}))
		res, err := ingestion.WalkDetailed(ctx, client, "job", walkLevels(3, true, nil))
		if err != nil {
			t.Fatal(err)
		}
		if res.ID != 0 || res.StoppedAt != "Level3" || res.ParentID != 2 || res.SuggestedName != "Prompt Engineer" {
			t.Errorf("result = %+v, want a suggestion under parent 2", res)
		}
	})

	t.Run("the next level is fetched with the id picked before it", func(t *testing.T) {
		var fetched []uint
		client := mocks.NewMockLLM(t, answerByLevel(map[string]string{"Level1": `{"id": 1}`, "Level2": `{"id": 2}`, "Level3": `{"id": 3}`}))
		if _, err := ingestion.WalkDetailed(ctx, client, "job", walkLevels(3, false, &fetched)); err != nil {
			t.Fatal(err)
		}
		if want := []uint{0, 1, 2}; len(fetched) != 3 || fetched[0] != want[0] || fetched[1] != want[1] || fetched[2] != want[2] {
			t.Errorf("fetch parents = %v, want %v", fetched, want)
		}
	})

	t.Run("a fetch failure is a transient failure", func(t *testing.T) {
		client := mocks.NewMockLLM(t, pickFirstListed)
		levels := []ingestion.Level{{Name: "L", Fetch: func(uint) ([]ingestion.Option, error) { return nil, errors.New("db down") }}}
		_, err := ingestion.WalkDetailed(ctx, client, "job", levels)
		if !errors.Is(err, ingestion.ErrTransientExtractionFailure) {
			t.Errorf("error = %v, want ErrTransientExtractionFailure", err)
		}
	})

	t.Run("an LLM failure at the suggesting level is returned", func(t *testing.T) {
		client := mocks.NewMockLLM(t, answerByLevel(map[string]string{"Level1": `{"id": 1}`, "Level2": "garbage"}))
		_, err := ingestion.WalkDetailed(ctx, client, "job", walkLevels(2, true, nil))
		if !errors.Is(err, ingestion.ErrTransientExtractionFailure) {
			t.Errorf("error = %v, want ErrTransientExtractionFailure", err)
		}
	})

	t.Run("Walk keeps returning just the id", func(t *testing.T) {
		client := mocks.NewMockLLM(t, answerByLevel(map[string]string{"Level1": `{"id": 1}`, "Level2": `{"id": 2}`}))
		id, err := ingestion.Walk(ctx, client, "job", walkLevels(2, false, nil))
		if err != nil || id != 2 {
			t.Errorf("Walk() = (%d, %v), want (2, nil)", id, err)
		}
		client = mocks.NewMockLLM(t, answerByLevel(map[string]string{"Level1": `{"id": 0}`}))
		id, err = ingestion.Walk(ctx, client, "job", walkLevels(2, false, nil))
		if err != nil || id != 0 {
			t.Errorf("Walk() on no match = (%d, %v), want (0, nil)", id, err)
		}
	})
}

func TestOccupationClassifier_ClassifyWithSuggestion(t *testing.T) {
	ctx := context.Background()
	const jobText = "Prompt engineer tuning LLM prompts"

	// pickUpTo answers the upper levels with the first listed option, and the
	// Occupation Group level with whatever last says.
	pickUpTo := func(last string, calls *atomic.Int64) mocks.Responder {
		return func(prompt string) string {
			if calls != nil {
				calls.Add(1)
			}
			if strings.Contains(prompt, "into a Occupation Group.") {
				return last
			}
			return pickFirstListed(prompt)
		}
	}

	run := func(t *testing.T, respond mocks.Responder, prepare func(db *gorm.DB)) (ingestion.OccupationResult, error) {
		t.Helper()
		db := setupDB(t)
		if prepare != nil {
			prepare(db)
		}
		return newOccupationClassifier(newServices(db), mocks.NewMockLLM(t, respond)).ClassifyWithSuggestion(ctx, jobText)
	}

	t.Run("a match returns the occupation group and no suggestion", func(t *testing.T) {
		res, err := run(t, pickUpTo(`{"id": 25121}`, nil), nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.ID != 25121 || res.NoFit() || res.SuggestedRole != "" || res.UnitGroupID != 0 {
			t.Errorf("result = %+v, want a plain match on 25121", res)
		}
	})

	t.Run("none fits under a unit group gives a suggestion", func(t *testing.T) {
		res, err := run(t, pickUpTo(`{"id": 0, "role_name": "Prompt Engineer"}`, nil), nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.ID != 0 || !res.NoFit() || res.SuggestedRole != "Prompt Engineer" || res.UnitGroupID != 2512 {
			t.Errorf("result = %+v, want a suggestion under unit group 2512", res)
		}
	})

	t.Run("a unit group with no occupation groups is still asked for the name", func(t *testing.T) {
		var calls atomic.Int64
		respond := func(prompt string) string {
			calls.Add(1)
			switch {
			case strings.Contains(prompt, "into a Unit Group."):
				return `{"id": 2513}`
			case strings.Contains(prompt, "into a Occupation Group."):
				return `{"id": 0, "role_name": "Drone Pilot"}`
			}
			return pickFirstListed(prompt)
		}
		// A second unit group with no occupation groups under the seeded minor group.
		addEmptyUnitGroup := func(db *gorm.DB) {
			if err := db.Create(&models.UnitGroup{ID: 2513, MinorGroupID: 251, Name: "Drone Operators", Code: "2513"}).Error; err != nil {
				t.Fatal(err)
			}
		}
		res, err := run(t, respond, addEmptyUnitGroup)
		if err != nil {
			t.Fatal(err)
		}
		if res.SuggestedRole != "Drone Pilot" || res.UnitGroupID != 2513 {
			t.Errorf("result = %+v, want a suggestion under the empty unit group 2513", res)
		}
		if got := calls.Load(); got != 5 {
			t.Errorf("LLM calls = %d, want 5 (the empty last level is asked too)", got)
		}
	})

	// A group name can keep doubled spaces (group creation does not collapse
	// them), while the proposed name always has them collapsed.
	for _, stored := range []string{"Backend  Software   Developer", "  backend software developer ", "Backend\tSoftware Developer"} {
		t.Run("a proposed name matches the existing group stored as "+strconv.Quote(stored), func(t *testing.T) {
			res, err := run(t, pickUpTo(`{"id": 0, "role_name": "Backend Software Developer"}`, nil), func(db *gorm.DB) {
				if err := db.Model(&models.OccupationGroup{}).Where("id = ?", 25121).Update("name", stored).Error; err != nil {
					t.Fatal(err)
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.ID != 25121 || res.NoFit() {
				t.Errorf("result = %+v, want a match on group 25121 and no suggestion", res)
			}
		})
	}

	t.Run("a different name under the unit group is still a suggestion", func(t *testing.T) {
		res, err := run(t, pickUpTo(`{"id": 0, "role_name": "Backend Software Tester"}`, nil), nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.ID != 0 || res.SuggestedRole != "Backend Software Tester" {
			t.Errorf("result = %+v, want a suggestion", res)
		}
	})

	t.Run("none fits and no name is a plain no-match", func(t *testing.T) {
		res, err := run(t, pickUpTo(`{"id": 0}`, nil), nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.ID != 0 || res.NoFit() || res.UnitGroupID != 0 {
			t.Errorf("result = %+v, want no match and no suggestion", res)
		}
	})

	t.Run("a hallucinated id is a plain no-match", func(t *testing.T) {
		res, err := run(t, pickUpTo(`{"id": 99999, "role_name": "Prompt Engineer"}`, nil), nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.ID != 0 || res.NoFit() {
			t.Errorf("result = %+v, want no match and no suggestion", res)
		}
	})

	t.Run("stopping above the unit group is not a suggestion", func(t *testing.T) {
		var calls atomic.Int64
		respond := func(prompt string) string {
			calls.Add(1)
			if strings.Contains(prompt, "into a Minor Group.") {
				return `{"id": 0, "role_name": "Prompt Engineer"}`
			}
			return pickFirstListed(prompt)
		}
		res, err := run(t, respond, nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.ID != 0 || res.NoFit() || res.UnitGroupID != 0 {
			t.Errorf("result = %+v, want no match and no suggestion", res)
		}
		if got := calls.Load(); got != 3 {
			t.Errorf("LLM calls = %d, want 3 (the walk ends at the Minor Group)", got)
		}
	})

	t.Run("upper levels still use the closest-match prompt", func(t *testing.T) {
		var upper, last string
		respond := func(prompt string) string {
			if strings.Contains(prompt, "into a Major Group.") {
				upper = prompt
			}
			if strings.Contains(prompt, "into a Occupation Group.") {
				last = prompt
				return `{"id": 25121}`
			}
			return pickFirstListed(prompt)
		}
		if _, err := run(t, respond, nil); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(upper, "closest match rather than fabricating") {
			t.Errorf("the Major Group prompt must keep forcing a pick:\n%s", upper)
		}
		if strings.Contains(last, "closest match rather than fabricating") || !strings.Contains(last, "role_name") {
			t.Errorf("the Occupation Group prompt must offer \"none fits\":\n%s", last)
		}
	})

	t.Run("an unparseable answer at the last level is a transient failure", func(t *testing.T) {
		_, err := run(t, pickUpTo("not json", nil), nil)
		if !errors.Is(err, ingestion.ErrTransientExtractionFailure) {
			t.Errorf("error = %v, want ErrTransientExtractionFailure", err)
		}
	})

	t.Run("an LLM outage is a transient failure", func(t *testing.T) {
		client := mocks.NewMockLLMStatus(t, 503)
		_, err := newOccupationClassifier(newServices(setupDB(t)), client).ClassifyWithSuggestion(ctx, jobText)
		if !errors.Is(err, ingestion.ErrTransientExtractionFailure) {
			t.Errorf("error = %v, want ErrTransientExtractionFailure", err)
		}
	})

	t.Run("Classify keeps returning just the id", func(t *testing.T) {
		db := setupDB(t)
		cls := func(c *llm.Client) *ingestion.OccupationClassifier {
			return newOccupationClassifier(newServices(db), c)
		}

		id, err := cls(mocks.NewMockLLM(t, pickUpTo(`{"id": 25121}`, nil))).Classify(ctx, jobText)
		if err != nil || id != 25121 {
			t.Errorf("Classify() = (%d, %v), want (25121, nil)", id, err)
		}
		id, err = cls(mocks.NewMockLLM(t, pickUpTo(`{"id": 0, "role_name": "Prompt Engineer"}`, nil))).Classify(ctx, jobText)
		if err != nil || id != 0 {
			t.Errorf("Classify() on a suggestion = (%d, %v), want (0, nil)", id, err)
		}
	})
}
