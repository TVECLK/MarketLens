package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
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

func sourceByName(t *testing.T, db *gorm.DB, name string) models.Source {
	t.Helper()
	var src models.Source
	if err := db.Where("name = ?", name).First(&src).Error; err != nil {
		t.Fatalf("source %q: %v", name, err)
	}
	return src
}

// seedJobInRun saves one open job of the source, stamped with the run.
func seedJobInRun(t *testing.T, db *gorm.DB, sourceID, runID uint) uint {
	t.Helper()
	job := models.JobPost{
		JobRole: "Driver", WorkMode: models.WorkModeOnsite, NoOfVacancies: 1,
		MetaData: models.JobMetaData{SourceID: &sourceID, CrawlerRunID: &runID, PostedAt: time.Now()},
	}
	if err := db.Create(&job).Error; err != nil {
		t.Fatalf("create job: %v", err)
	}
	return job.ID
}

func jobEnded(t *testing.T, db *gorm.DB, jobID uint) bool {
	t.Helper()
	var meta models.JobMetaData
	if err := db.Where("job_post_id = ?", jobID).First(&meta).Error; err != nil {
		t.Fatalf("load job %d: %v", jobID, err)
	}
	return meta.EndDate != nil
}

func runCount(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	if err := db.Model(&models.CrawlerRun{}).Count(&n).Error; err != nil {
		t.Fatalf("count runs: %v", err)
	}
	return n
}

func loadRun(t *testing.T, db *gorm.DB, id uint) models.CrawlerRun {
	t.Helper()
	var run models.CrawlerRun
	if err := db.First(&run, id).Error; err != nil {
		t.Fatalf("load run %d: %v", id, err)
	}
	return run
}

func setLastActivity(t *testing.T, db *gorm.DB, id uint, ago time.Duration) {
	t.Helper()
	at := time.Now().Add(-ago)
	if err := db.Model(&models.CrawlerRun{}).Where("id = ?", id).Update("last_activity_at", &at).Error; err != nil {
		t.Fatalf("set last activity: %v", err)
	}
}

// startSession starts a session for the user directly, without any form.
func startSession(t *testing.T, svcs *service.Services, sourceID uint, user string) models.CrawlerRun {
	t.Helper()
	run, _, err := svcs.CrawlerRuns.CreateManualUploadSession(context.Background(), sourceID, user, defaultSessionIdleWindow)
	if err != nil {
		t.Fatalf("start session: %v", err)
	}
	return run
}

// startViaClient runs startUpload as the user with the default idle window; see
// startViaClientWindow.
func startViaClient(t *testing.T, svcs *service.Services, canAsk bool, in startNewspaperUploadInput, user string, forms ...*mcp.ElicitResult) (startNewspaperUploadOutput, error) {
	t.Helper()
	return startViaClientWindow(t, svcs, canAsk, in, user, defaultSessionIdleWindow, forms...)
}

// startViaClientWindow runs startUpload on an in-memory server whose client
// answers the forms with the given results, and returns the output.
func startViaClientWindow(t *testing.T, svcs *service.Services, canAsk bool, in startNewspaperUploadInput, user string, idle time.Duration, forms ...*mcp.ElicitResult) (startNewspaperUploadOutput, error) {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "probe"},
		func(ctx context.Context, req *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, any, error) {
			out, err := startUpload(ctx, req.Session, canAsk, svcs, in, user, idle)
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

func confirmedStart(source string) startNewspaperUploadInput {
	return startNewspaperUploadInput{Source: source, UserConfirmed: true}
}

func TestStartUpload_StartsAnOwnedSession(t *testing.T) {
	svcs, db := startTestServices(t)
	src := seedManualSource(t, db, "Daily News", models.SourceTypeManual)

	out, err := startViaClient(t, svcs, false, confirmedStart("Daily News"), "alice")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Status != startStarted || out.CrawlerRunID == 0 || out.Source != "Daily News" {
		t.Fatalf("got %+v, want a started session for Daily News", out)
	}
	run := loadRun(t, db, out.CrawlerRunID)
	if run.Status != "RUNNING" || run.Kind != models.CrawlerRunKindManualUpload || run.SourceID == nil || *run.SourceID != src || run.CreatedBy != "alice" {
		t.Errorf("run = %+v, want a RUNNING upload session for the source owned by alice", run)
	}
}

func TestStartUpload_OtherUsersSessionBlocks(t *testing.T) {
	svcs, db := startTestServices(t)
	src := seedManualSource(t, db, "Daily News", models.SourceTypeManual)
	existing := startSession(t, svcs, src, "alice")
	setLastActivity(t, db, existing.ID, 45*time.Minute)
	before := runCount(t, db)

	out, err := startViaClient(t, svcs, false, confirmedStart("Daily News"), "bob")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Status != startSourceBusy || out.CrawlerRunID != 0 {
		t.Fatalf("got %+v, want source_busy with no run", out)
	}
	if !strings.Contains(out.Message, "45 minutes ago") {
		t.Errorf("message does not say when the session was last used: %q", out.Message)
	}
	if strings.Contains(out.Message, "alice") {
		t.Errorf("message names the other user: %q", out.Message)
	}
	if got := runCount(t, db); got != before {
		t.Errorf("a run was created (%d runs, was %d)", got, before)
	}
	if got := loadRun(t, db, existing.ID); got.Status != "RUNNING" {
		t.Errorf("the other session was ended: %q", got.Status)
	}
}

func TestStartUpload_SameUserResumes(t *testing.T) {
	svcs, db := startTestServices(t)
	src := seedManualSource(t, db, "Daily News", models.SourceTypeManual)
	existing := startSession(t, svcs, src, "alice")
	before := runCount(t, db)

	out, err := startViaClient(t, svcs, false, confirmedStart("Daily News"), "alice")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Status != startResumed || out.CrawlerRunID != existing.ID {
		t.Fatalf("got %+v, want session %d resumed", out, existing.ID)
	}
	if got := runCount(t, db); got != before {
		t.Errorf("resuming created a run (%d runs, was %d)", got, before)
	}
}

func TestStartUpload_DoesNotEndOtherRuns(t *testing.T) {
	svcs, db := startTestServices(t)
	seedManualSource(t, db, "Daily News", models.SourceTypeManual)
	other := seedManualSource(t, db, "Lankadeepa", models.SourceTypeManual)
	otherSession := startSession(t, svcs, other, "bob")
	crawler, err := svcs.CrawlerRuns.CreateCrawlerRun(context.Background())
	if err != nil {
		t.Fatalf("crawler run: %v", err)
	}

	out, err := startViaClient(t, svcs, false, confirmedStart("Daily News"), "alice")
	if err != nil || out.Status != startStarted {
		t.Fatalf("got %+v, err %v; want a started session", out, err)
	}

	if got := loadRun(t, db, otherSession.ID); got.Status != "RUNNING" {
		t.Errorf("another source's session was ended: %q", got.Status)
	}
	if got := loadRun(t, db, crawler.ID); got.Status != "RUNNING" {
		t.Errorf("a web crawler run was ended: %q", got.Status)
	}
}

func TestStartUpload_IdleWindow(t *testing.T) {
	tests := []struct {
		name       string
		idle       time.Duration
		wantStatus string
	}{
		{"idle window longer than the session's idle time: blocked", 3 * time.Hour, startSourceBusy},
		{"idle window shorter than the session's idle time: replaced", time.Hour, startStarted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svcs, db := startTestServices(t)
			src := seedManualSource(t, db, "Daily News", models.SourceTypeManual)
			old := startSession(t, svcs, src, "alice")
			setLastActivity(t, db, old.ID, 90*time.Minute)
			job := seedJobInRun(t, db, src, old.ID)

			out, err := startViaClientWindow(t, svcs, false, confirmedStart("Daily News"), "bob", tt.idle)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if out.Status != tt.wantStatus {
				t.Fatalf("status = %q, want %q", out.Status, tt.wantStatus)
			}
			if tt.wantStatus == startStarted {
				if got := loadRun(t, db, old.ID); got.Status != "FAILED" {
					t.Errorf("the idle session is %q, want FAILED", got.Status)
				}
				if jobEnded(t, db, job) {
					t.Error("replacing the idle session closed one of its vacancies")
				}
			}
		})
	}
}

func TestStartUpload_QuestionNotAnswered(t *testing.T) {
	svcs, db := startTestServices(t)
	seedManualSource(t, db, "Daily News", models.SourceTypeManual)

	// A client without forms must say yes explicitly.
	_, err := startViaClient(t, svcs, false, startNewspaperUploadInput{Source: "Daily News"}, "alice")
	if err == nil || !strings.Contains(err.Error(), "user_confirmed=true") {
		t.Errorf("want an error telling the model to ask and pass user_confirmed, got %v", err)
	}

	// Answering No on the form starts nothing.
	out, err := startViaClient(t, svcs, true, startNewspaperUploadInput{Source: "Daily News"}, "alice", accept(map[string]any{"decision": "No"}))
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

		out, err := startViaClient(t, svcs, false, startNewspaperUploadInput{UserConfirmed: true}, "alice")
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

		out, err := startViaClient(t, svcs, true, startNewspaperUploadInput{}, "alice",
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

		out, err := startViaClient(t, svcs, true, startNewspaperUploadInput{}, "alice",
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
		out, err := startViaClient(t, svcs, false, startNewspaperUploadInput{UserConfirmed: true}, "alice")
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
			if _, err := startViaClient(t, svcs, false, confirmedStart(name), "alice"); err == nil {
				t.Errorf("source %q was accepted", name)
			}
		}
		if got := runCount(t, db); got != 0 {
			t.Errorf("%d run(s) created, want 0", got)
		}
	})
}

func TestCallerID(t *testing.T) {
	withUser := func(id string) *mcp.CallToolRequest {
		return &mcp.CallToolRequest{Extra: &mcp.RequestExtra{TokenInfo: &mcpauth.TokenInfo{UserID: id}}}
	}
	if got, err := callerID(withUser("alice")); err != nil || got != "alice" {
		t.Errorf("callerID = %q, %v; want alice", got, err)
	}
	for name, req := range map[string]*mcp.CallToolRequest{
		"nil request":   nil,
		"no extra":      {},
		"no token info": {Extra: &mcp.RequestExtra{}},
		"empty user id": withUser(""),
	} {
		if _, err := callerID(req); err == nil {
			t.Errorf("%s: want an error, got none", name)
		}
	}
}

func TestValidateSession(t *testing.T) {
	svcs, db := startTestServices(t)
	dailyNews := seedManualSource(t, db, "Daily News", models.SourceTypeManual)
	seedManualSource(t, db, "Lankadeepa", models.SourceTypeManual)
	session := startSession(t, svcs, dailyNews, "alice")
	crawler, err := svcs.CrawlerRuns.CreateCrawlerRun(context.Background())
	if err != nil {
		t.Fatalf("crawler run: %v", err)
	}
	finished := startSession(t, svcs, seedManualSource(t, db, "Sunday Times", models.SourceTypeManual), "alice")
	if err := svcs.CrawlerRuns.CompleteCrawlerRun(context.Background(), finished.ID, "COMPLETED"); err != nil {
		t.Fatalf("complete: %v", err)
	}

	tests := []struct {
		name    string
		runID   uint
		source  string
		user    string
		wantErr string // "" means valid
	}{
		{"the owner, the right source", session.ID, "Daily News", "alice", ""},
		{"another user", session.ID, "Daily News", "bob", "belongs to another user"},
		{"another source", session.ID, "Lankadeepa", "alice", "different source"},
		{"a web crawler run id", crawler.ID, "Daily News", "alice", "not an upload session"},
		{"an unknown run", 9999, "Daily News", "alice", "does not exist"},
		{"no run id", 0, "Daily News", "alice", "crawler_run_id is required"},
		{"a finished session is still valid here", finished.ID, "Sunday Times", "alice", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := sourceByName(t, db, tt.source)
			_, err := validateSession(context.Background(), svcs, tt.runID, source, tt.user)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Errorf("unexpected error: %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Errorf("error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestEnsureRunning(t *testing.T) {
	if err := ensureRunning(models.CrawlerRun{ID: 5, Status: "RUNNING"}); err != nil {
		t.Errorf("running session refused: %v", err)
	}
	for _, status := range []string{"FAILED", "COMPLETED"} {
		err := ensureRunning(models.CrawlerRun{ID: 5, Status: status})
		if err == nil {
			t.Errorf("%s session accepted", status)
			continue
		}
		for _, want := range []string{"upload session 5 has ended", "ALL earlier batches", "only jobs submitted in the new session stay open"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not contain %q", err, want)
			}
		}
	}
}

func TestFinishSession(t *testing.T) {
	budget := newDrainBudget(context.Background(), drainWorkBudget)

	t.Run("closes only this source's jobs that the session did not contain", func(t *testing.T) {
		svcs, db := startTestServices(t)
		dn := seedManualSource(t, db, "Daily News", models.SourceTypeManual)
		ld := seedManualSource(t, db, "Lankadeepa", models.SourceTypeManual)
		rooster := seedManualSource(t, db, "Rooster", models.SourceTypeAuto)
		old := startSession(t, svcs, dn, "alice")
		if err := svcs.CrawlerRuns.CompleteCrawlerRun(context.Background(), old.ID, "COMPLETED"); err != nil {
			t.Fatalf("complete: %v", err)
		}
		session := startSession(t, svcs, dn, "alice")

		staleSameSource := seedJobInRun(t, db, dn, old.ID)
		inSession := seedJobInRun(t, db, dn, session.ID)
		otherSource := seedJobInRun(t, db, ld, old.ID)
		crawlerJob := seedJobInRun(t, db, rooster, old.ID)

		out, err := finishSession(context.Background(), budget, svcs, session.ID, sourceByName(t, db, "Daily News"), "alice")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.ReconciledStaleJobs != 1 || out.ReconcileNote != "" {
			t.Errorf("out = %+v, want 1 job closed and no note", out)
		}
		if !jobEnded(t, db, staleSameSource) {
			t.Error("the stale job of this source was not closed")
		}
		for name, id := range map[string]uint{"a job in the session": inSession, "another source's job": otherSource, "a crawler source's job": crawlerJob} {
			if jobEnded(t, db, id) {
				t.Errorf("%s was closed", name)
			}
		}
		if got := loadRun(t, db, session.ID); got.Status != "COMPLETED" || got.FinishedAt == nil {
			t.Errorf("session = %q (finished %v), want COMPLETED", got.Status, got.FinishedAt)
		}

		again, err := finishSession(context.Background(), budget, svcs, session.ID, sourceByName(t, db, "Daily News"), "alice")
		if err != nil || !strings.Contains(again.Message, "already finished") {
			t.Errorf("finishing twice: %+v, %v; want it reported as already finished", again, err)
		}
	})

	t.Run("refuses the wrong user, source or kind and closes nothing", func(t *testing.T) {
		svcs, db := startTestServices(t)
		dn := seedManualSource(t, db, "Daily News", models.SourceTypeManual)
		seedManualSource(t, db, "Lankadeepa", models.SourceTypeManual)
		old := startSession(t, svcs, dn, "alice")
		if err := svcs.CrawlerRuns.CompleteCrawlerRun(context.Background(), old.ID, "COMPLETED"); err != nil {
			t.Fatalf("complete: %v", err)
		}
		session := startSession(t, svcs, dn, "alice")
		stale := seedJobInRun(t, db, dn, old.ID)
		crawler, _ := svcs.CrawlerRuns.CreateCrawlerRun(context.Background())

		tests := []struct {
			name   string
			runID  uint
			source string
			user   string
		}{
			{"another user", session.ID, "Daily News", "bob"},
			{"another source", session.ID, "Lankadeepa", "alice"},
			{"a web crawler run", crawler.ID, "Daily News", "alice"},
		}
		for _, tt := range tests {
			if _, err := finishSession(context.Background(), budget, svcs, tt.runID, sourceByName(t, db, tt.source), tt.user); err == nil {
				t.Errorf("%s: finish was accepted", tt.name)
			}
		}
		if jobEnded(t, db, stale) {
			t.Error("a refused finish closed a vacancy")
		}
		if got := loadRun(t, db, session.ID); got.Status != "RUNNING" {
			t.Errorf("a refused finish ended the session: %q", got.Status)
		}
	})

	t.Run("an ended session cannot be finished and closes nothing", func(t *testing.T) {
		svcs, db := startTestServices(t)
		dn := seedManualSource(t, db, "Daily News", models.SourceTypeManual)
		first := startSession(t, svcs, dn, "alice")
		stale := seedJobInRun(t, db, dn, first.ID)
		setLastActivity(t, db, first.ID, 4*time.Hour)
		if _, _, err := svcs.CrawlerRuns.CreateManualUploadSession(context.Background(), dn, "bob", defaultSessionIdleWindow); err != nil {
			t.Fatalf("bob replaces the idle session: %v", err)
		}

		_, err := finishSession(context.Background(), budget, svcs, first.ID, sourceByName(t, db, "Daily News"), "alice")
		if err == nil || !strings.Contains(err.Error(), "has ended") {
			t.Fatalf("error = %v, want the session-ended error", err)
		}
		if jobEnded(t, db, stale) {
			t.Error("finishing an ended session closed a vacancy")
		}
	})
}

func TestWithSessionIdleWindow(t *testing.T) {
	tests := []struct {
		name string
		opts []Option
		want time.Duration
	}{
		{"default when no option is given", nil, defaultSessionIdleWindow},
		{"the option sets the window", []Option{WithSessionIdleWindow(90 * time.Minute)}, 90 * time.Minute},
		{"zero keeps the default", []Option{WithSessionIdleWindow(0)}, defaultSessionIdleWindow},
		{"negative keeps the default", []Option{WithSessionIdleWindow(-time.Hour)}, defaultSessionIdleWindow},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := options{sessionIdleWindow: defaultSessionIdleWindow}
			for _, opt := range tt.opts {
				opt(&cfg)
			}
			if cfg.sessionIdleWindow != tt.want {
				t.Errorf("window = %v, want %v", cfg.sessionIdleWindow, tt.want)
			}
		})
	}
}

func TestBusyMessage(t *testing.T) {
	t.Run("a known last activity: another user's session", func(t *testing.T) {
		msg := busyMessage("Daily News", &service.UploadSessionBusyError{LastActivityAt: time.Now().Add(-30 * time.Minute)})
		for _, want := range []string{"Another user", "Daily News", "30 minutes ago", "Nothing was started"} {
			if !strings.Contains(msg, want) {
				t.Errorf("message %q does not contain %q", msg, want)
			}
		}
	})

	t.Run("an unknown last activity: nobody is blamed and the retry is explained", func(t *testing.T) {
		msg := busyMessage("Daily News", &service.UploadSessionBusyError{})
		for _, want := range []string{"already in progress", "Nothing was started", "call start_newspaper_upload again", "ask who else is uploading"} {
			if !strings.Contains(msg, want) {
				t.Errorf("message %q does not contain %q", msg, want)
			}
		}
		if strings.Contains(msg, "Another user") || strings.Contains(msg, "minutes ago") {
			t.Errorf("message %q assumes another user or a time it does not know", msg)
		}
	})
}

func TestBuildRawJobs(t *testing.T) {
	src := models.Source{ID: 7, Name: "Daily News", Type: models.SourceTypeManual, IsActive: true}
	jobs := []newspaperJob{
		{Employer: "Acme", JobRole: "Driver", Location: "Colombo", Description: "first"},
		{Employer: "Beta", JobRole: "Clerk", Location: "Kandy", Description: "second"},
	}

	raw, byID := buildRawJobs(42, 1234, src, jobs)

	if len(raw) != 2 || len(byID) != 2 {
		t.Fatalf("got %d raw jobs and %d labels, want 2 each", len(raw), len(byID))
	}
	for i, r := range raw {
		if r.SourceID != 7 || r.Source != "Daily News" || r.CrawlerRunID != 42 {
			t.Errorf("job %d = %+v, want the validated source's id 7 and name, and run 42", i, r)
		}
		if byID[r.JobID] != jobs[i] {
			t.Errorf("job %d: label %q maps to %+v, want %+v", i, r.JobID, byID[r.JobID], jobs[i])
		}
	}
	if raw[0].JobID == raw[1].JobID {
		t.Error("two jobs share an id")
	}
	// Another submission of the same session must not reuse the ids.
	again, _ := buildRawJobs(42, 5678, src, jobs)
	if again[0].JobID == raw[0].JobID {
		t.Error("two submissions of one session produced the same job id")
	}
}

func TestFinishErrorText(t *testing.T) {
	t.Run("a user-facing error keeps its guidance", func(t *testing.T) {
		err := userErrorf("upload session %d has ended - call start_newspaper_upload to start a new one", 7)
		if got := finishErrorText(err); got != err.Error() {
			t.Errorf("finishErrorText = %q, want %q", got, err.Error())
		}
	})

	t.Run("an internal error is replaced by a generic one", func(t *testing.T) {
		internal := errors.New(`ERROR: relation "crawler_runs" does not exist (SQLSTATE 42P01)`)
		got := finishErrorText(internal)
		for _, leaked := range []string{"crawler_runs", "SQLSTATE", "relation"} {
			if strings.Contains(got, leaked) {
				t.Errorf("finishErrorText = %q leaks %q", got, leaked)
			}
		}
		if got != "finish_newspaper_upload: internal error" {
			t.Errorf("finishErrorText = %q, want the generic internal error", got)
		}
	})
}

func TestErrorIfSessionEnded(t *testing.T) {
	svcs, db := startTestServices(t)
	src := seedManualSource(t, db, "Daily News", models.SourceTypeManual)
	running := startSession(t, svcs, src, "alice")
	setLastActivity(t, db, running.ID, 4*time.Hour)
	// bob replaces alice's idle session, so the first run is FAILED.
	replacement, _, err := svcs.CrawlerRuns.CreateManualUploadSession(context.Background(), src, "bob", defaultSessionIdleWindow)
	if err != nil {
		t.Fatalf("replacement: %v", err)
	}

	tests := []struct {
		name     string
		runID    uint
		failures int
		wantErr  bool
	}{
		{"no failures, ended session: nothing to explain", running.ID, 0, false},
		{"failures and an ended session", running.ID, 3, true},
		{"failures but the session is running: report them as they are", replacement.ID, 3, false},
		{"failures and the session cannot be read: report them as they are", 9999, 3, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := errorIfSessionEnded(context.Background(), svcs, tt.runID, tt.failures)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error: %v", err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "ALL earlier batches") {
				t.Errorf("error %q does not tell the model to resubmit everything", err)
			}
		})
	}
}
