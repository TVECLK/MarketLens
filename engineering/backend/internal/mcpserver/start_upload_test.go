package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gorm.io/gorm"

	"marketlens-go-backend/internal/models"
	"marketlens-go-backend/internal/repositories"
	"marketlens-go-backend/internal/service"
	"marketlens-go-backend/internal/testutil"
)

func startTestServices(t *testing.T) (*service.Services, *gorm.DB) {
	t.Helper()
	db := testutil.SetupTestDB(t)
	return service.NewServices(repositories.NewStore(db)), db
}

func seedManualSource(t *testing.T, db *gorm.DB, name string, sourceType models.SourceType) uint {
	t.Helper()
	src := models.Source{Name: name, Type: sourceType}
	if err := db.Create(&src).Error; err != nil {
		t.Fatalf("create source %q: %v", name, err)
	}
	if err := db.Model(&src).Update("is_active", true).Error; err != nil {
		t.Fatalf("activate source %q: %v", name, err)
	}
	return src.ID
}

// seedRunWithJob creates a run with the given status and start time and, if
// sourceID is not nil, one job of that source saved in it.
func seedRunWithJob(t *testing.T, db *gorm.DB, status string, startedAt time.Time, sourceID *uint) uint {
	t.Helper()
	run := models.CrawlerRun{Status: status, StartedAt: &startedAt}
	if err := db.Create(&run).Error; err != nil {
		t.Fatalf("create run: %v", err)
	}
	if sourceID != nil {
		job := models.JobPost{
			JobRole: "Driver", WorkMode: models.WorkModeOnsite, NoOfVacancies: 1,
			MetaData: models.JobMetaData{SourceID: sourceID, CrawlerRunID: &run.ID, PostedAt: time.Now()},
		}
		if err := db.Create(&job).Error; err != nil {
			t.Fatalf("create job: %v", err)
		}
	}
	return run.ID
}

func runCount(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	if err := db.Model(&models.CrawlerRun{}).Count(&n).Error; err != nil {
		t.Fatalf("count runs: %v", err)
	}
	return n
}

func runStatus(t *testing.T, db *gorm.DB, id uint) string {
	t.Helper()
	var run models.CrawlerRun
	if err := db.First(&run, id).Error; err != nil {
		t.Fatalf("load run %d: %v", id, err)
	}
	return run.Status
}

// startViaClient runs startUpload with the default window; see startViaClientWindow.
func startViaClient(t *testing.T, svcs *service.Services, canAsk bool, in startNewspaperUploadInput, forms ...*mcp.ElicitResult) (startNewspaperUploadOutput, error) {
	t.Helper()
	return startViaClientWindow(t, svcs, canAsk, in, defaultActiveSessionWindow, forms...)
}

// startViaClientWindow runs startUpload on an in-memory server whose client
// answers the forms with the given results, and returns the output.
func startViaClientWindow(t *testing.T, svcs *service.Services, canAsk bool, in startNewspaperUploadInput, window time.Duration, forms ...*mcp.ElicitResult) (startNewspaperUploadOutput, error) {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "probe"},
		func(ctx context.Context, req *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, any, error) {
			out, err := startUpload(ctx, req.Session, canAsk, svcs, in, window)
			if err != nil {
				return nil, nil, err
			}
			return nil, out, nil
		})
	session := connectInMemory(t, server, scriptedForms(forms...))
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "probe"})
	if err != nil {
		return startNewspaperUploadOutput{}, err
	}
	if res.IsError {
		return startNewspaperUploadOutput{}, &toolResultError{res}
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var out startNewspaperUploadOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	return out, nil
}

type toolResultError struct{ res *mcp.CallToolResult }

func (e *toolResultError) Error() string {
	var b strings.Builder
	for _, c := range e.res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func TestStartUpload_BlocksSecondSessionForSameSource(t *testing.T) {
	svcs, db := startTestServices(t)
	dailyNews := seedManualSource(t, db, "Daily News", models.SourceTypeManual)
	existing := seedRunWithJob(t, db, "RUNNING", time.Now().Add(-45*time.Minute), &dailyNews)
	before := runCount(t, db)

	out, err := startViaClient(t, svcs, false, startNewspaperUploadInput{Source: "Daily News", UserConfirmed: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Status != startSourceBusy {
		t.Fatalf("status = %q, want %q", out.Status, startSourceBusy)
	}
	if out.CrawlerRunID != 0 {
		t.Errorf("a run id %d was returned for a blocked start", out.CrawlerRunID)
	}
	if !strings.Contains(out.Message, "45 minutes ago") {
		t.Errorf("message does not say how long ago the other session started: %q", out.Message)
	}
	if got := runCount(t, db); got != before {
		t.Errorf("a run was created (%d runs, was %d)", got, before)
	}
	if got := runStatus(t, db, existing); got != "RUNNING" {
		t.Errorf("the other session was ended: its status is %q, want RUNNING", got)
	}
}

func TestStartUpload_Allowed(t *testing.T) {
	older := time.Now().Add(-4 * time.Hour) // outside the 3-hour window

	tests := []struct {
		name  string
		setup func(t *testing.T, db *gorm.DB, dailyNews, lankadeepa uint)
	}{
		{"no other session", func(t *testing.T, db *gorm.DB, dn, ld uint) {}},
		{"another source is being uploaded", func(t *testing.T, db *gorm.DB, dn, ld uint) {
			seedRunWithJob(t, db, "RUNNING", time.Now().Add(-10*time.Minute), &ld)
		}},
		{"the other session started over three hours ago", func(t *testing.T, db *gorm.DB, dn, ld uint) {
			seedRunWithJob(t, db, "RUNNING", older, &dn)
		}},
		{"the other session already finished", func(t *testing.T, db *gorm.DB, dn, ld uint) {
			seedRunWithJob(t, db, "COMPLETED", time.Now().Add(-10*time.Minute), &dn)
		}},
		{"the other session has saved nothing yet", func(t *testing.T, db *gorm.DB, dn, ld uint) {
			seedRunWithJob(t, db, "RUNNING", time.Now().Add(-10*time.Minute), nil)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svcs, db := startTestServices(t)
			dn := seedManualSource(t, db, "Daily News", models.SourceTypeManual)
			ld := seedManualSource(t, db, "Lankadeepa", models.SourceTypeManual)
			tt.setup(t, db, dn, ld)

			out, err := startViaClient(t, svcs, false, startNewspaperUploadInput{Source: "Daily News", UserConfirmed: true})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if out.Status != startStarted || out.CrawlerRunID == 0 || out.Source != "Daily News" {
				t.Fatalf("got %+v, want a started session for Daily News", out)
			}
			if got := runStatus(t, db, out.CrawlerRunID); got != "RUNNING" {
				t.Errorf("new run status = %q, want RUNNING", got)
			}
		})
	}
}

func TestStartUpload_QuestionNotAnswered(t *testing.T) {
	svcs, db := startTestServices(t)
	seedManualSource(t, db, "Daily News", models.SourceTypeManual)

	// A client without forms must say yes explicitly.
	_, err := startViaClient(t, svcs, false, startNewspaperUploadInput{Source: "Daily News"})
	if err == nil || !strings.Contains(err.Error(), "user_confirmed=true") {
		t.Errorf("want an error telling the model to ask and pass user_confirmed, got %v", err)
	}

	// Answering No on the form starts nothing.
	out, err := startViaClient(t, svcs, true, startNewspaperUploadInput{Source: "Daily News"}, accept(map[string]any{"decision": "No"}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Status != startCancelled {
		t.Errorf("status = %q, want %q", out.Status, startCancelled)
	}
	if got := runCount(t, db); got != 0 {
		t.Errorf("%d run(s) created, want 0", got)
	}
}

func TestStartUpload_ChoosingTheSource(t *testing.T) {
	t.Run("client without forms gets the list and nothing is created", func(t *testing.T) {
		svcs, db := startTestServices(t)
		seedManualSource(t, db, "Daily News", models.SourceTypeManual)
		seedManualSource(t, db, "Lankadeepa", models.SourceTypeManual)
		seedManualSource(t, db, "Rooster", models.SourceTypeAuto) // not offered

		out, err := startViaClient(t, svcs, false, startNewspaperUploadInput{UserConfirmed: true})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.Status != startChooseSource || len(out.Sources) != 2 {
			t.Fatalf("got %+v, want choose_source with the 2 manual sources", out)
		}
		if !strings.Contains(out.Message, "tappable") {
			t.Errorf("message does not carry the tappable-choice hint: %q", out.Message)
		}
		if got := runCount(t, db); got != 0 {
			t.Errorf("%d run(s) created, want 0", got)
		}
	})

	t.Run("client with forms picks the source in the box", func(t *testing.T) {
		svcs, db := startTestServices(t)
		seedManualSource(t, db, "Daily News", models.SourceTypeManual)
		seedManualSource(t, db, "Lankadeepa", models.SourceTypeManual)

		out, err := startViaClient(t, svcs, true, startNewspaperUploadInput{},
			accept(map[string]any{"decision": "Yes"}), accept(map[string]any{"source": "Lankadeepa"}))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.Status != startStarted || out.Source != "Lankadeepa" {
			t.Fatalf("got %+v, want a started session for Lankadeepa", out)
		}
	})

	t.Run("closing the source box starts nothing", func(t *testing.T) {
		svcs, db := startTestServices(t)
		seedManualSource(t, db, "Daily News", models.SourceTypeManual)

		out, err := startViaClient(t, svcs, true, startNewspaperUploadInput{},
			accept(map[string]any{"decision": "Yes"}), &mcp.ElicitResult{Action: "cancel"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.Status != startCancelled {
			t.Errorf("status = %q, want %q", out.Status, startCancelled)
		}
		if got := runCount(t, db); got != 0 {
			t.Errorf("%d run(s) created, want 0", got)
		}
	})

	t.Run("no manual sources", func(t *testing.T) {
		svcs, _ := startTestServices(t)
		out, err := startViaClient(t, svcs, false, startNewspaperUploadInput{UserConfirmed: true})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.Status != startNoSources {
			t.Errorf("status = %q, want %q", out.Status, startNoSources)
		}
	})

	t.Run("an unknown or automatic source is refused", func(t *testing.T) {
		svcs, db := startTestServices(t)
		seedManualSource(t, db, "Rooster", models.SourceTypeAuto)
		for _, name := range []string{"Nope", "Rooster"} {
			_, err := startViaClient(t, svcs, false, startNewspaperUploadInput{Source: name, UserConfirmed: true})
			if err == nil {
				t.Errorf("source %q was accepted", name)
			}
		}
		if got := runCount(t, db); got != 0 {
			t.Errorf("%d run(s) created, want 0", got)
		}
	})
}

// TestStartUpload_WindowIsConfigurable checks that the window passed in decides
// whether an earlier session still blocks: the same 90-minute-old session blocks
// with a 3-hour window and does not with a 1-hour window.
func TestStartUpload_WindowIsConfigurable(t *testing.T) {
	tests := []struct {
		name       string
		window     time.Duration
		wantStatus string
	}{
		{"window longer than the session's age: blocked", 3 * time.Hour, startSourceBusy},
		{"window shorter than the session's age: allowed", time.Hour, startStarted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svcs, db := startTestServices(t)
			src := seedManualSource(t, db, "Daily News", models.SourceTypeManual)
			seedRunWithJob(t, db, "RUNNING", time.Now().Add(-90*time.Minute), &src)

			out, err := startViaClientWindow(t, svcs, false, startNewspaperUploadInput{Source: "Daily News", UserConfirmed: true}, tt.window)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if out.Status != tt.wantStatus {
				t.Errorf("status = %q, want %q", out.Status, tt.wantStatus)
			}
		})
	}
}

func TestWithActiveSessionWindow(t *testing.T) {
	tests := []struct {
		name string
		opts []Option
		want time.Duration
	}{
		{"default when no option is given", nil, defaultActiveSessionWindow},
		{"the option sets the window", []Option{WithActiveSessionWindow(90 * time.Minute)}, 90 * time.Minute},
		{"zero keeps the default", []Option{WithActiveSessionWindow(0)}, defaultActiveSessionWindow},
		{"negative keeps the default", []Option{WithActiveSessionWindow(-time.Hour)}, defaultActiveSessionWindow},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := options{activeSessionWindow: defaultActiveSessionWindow}
			for _, opt := range tt.opts {
				opt(&cfg)
			}
			if cfg.activeSessionWindow != tt.want {
				t.Errorf("window = %v, want %v", cfg.activeSessionWindow, tt.want)
			}
		})
	}
}
