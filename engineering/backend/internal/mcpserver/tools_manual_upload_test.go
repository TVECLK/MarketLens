package mcpserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"marketlens-go-backend/internal/ingestion"
	"marketlens-go-backend/internal/repositories"
	"marketlens-go-backend/internal/service"
)

func TestHasScope(t *testing.T) {
	withScopes := func(scopes ...string) *mcp.CallToolRequest {
		return &mcp.CallToolRequest{Extra: &mcp.RequestExtra{TokenInfo: &mcpauth.TokenInfo{Scopes: scopes}}}
	}
	tests := []struct {
		name string
		req  *mcp.CallToolRequest
		want bool
	}{
		{"nil request", nil, false},
		{"no extra", &mcp.CallToolRequest{}, false},
		{"no token info", &mcp.CallToolRequest{Extra: &mcp.RequestExtra{}}, false},
		{"scope present", withScopes("openid", submitNewspaperVacanciesScope), true},
		{"scope absent", withScopes("openid"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasScope(tt.req, submitNewspaperVacanciesScope); got != tt.want {
				t.Errorf("hasScope = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestClientSupportsElicitation(t *testing.T) {
	handler := func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "decline"}, nil
	}
	tests := []struct {
		name string
		opts *mcp.ClientOptions
		want bool
	}{
		{"no elicitation capability", nil, false},
		{"elicitation handler set", &mcp.ClientOptions{ElicitationHandler: handler}, true},
		{"form elicitation declared", &mcp.ClientOptions{
			ElicitationHandler: handler,
			Capabilities:       &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{Form: &mcp.FormElicitationCapabilities{}}},
		}, true},
		{"only URL elicitation declared", &mcp.ClientOptions{
			ElicitationHandler: handler,
			Capabilities:       &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{URL: &mcp.URLElicitationCapabilities{}}},
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
			mcp.AddTool(server, &mcp.Tool{Name: "probe"},
				func(_ context.Context, req *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, any, error) {
					return nil, map[string]any{"supports": clientSupportsElicitation(req)}, nil
				})
			session := connectInMemory(t, server, tt.opts)

			res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "probe"})
			if err != nil {
				t.Fatalf("call tool: %v", err)
			}
			if got := boolField(t, res, "supports"); got != tt.want {
				t.Errorf("clientSupportsElicitation = %v, want %v", got, tt.want)
			}
		})
	}

	t.Run("no request or session", func(t *testing.T) {
		if clientSupportsElicitation(nil) {
			t.Error("nil request reported as supporting elicitation")
		}
		if clientSupportsElicitation(&mcp.CallToolRequest{}) {
			t.Error("request without a session reported as supporting elicitation")
		}
	})
}

func TestConfirmationMessage(t *testing.T) {
	longDescription := strings.Repeat("Responsible for planning and delivery. ", 12) + "END-OF-DESCRIPTION"

	tests := []struct {
		name       string
		source     string
		jobs       []newspaperJob
		ignored    int
		want       []string
		wantAbsent []string
	}{
		{
			name:       "long description is shown in full",
			source:     "Daily News",
			jobs:       []newspaperJob{{Employer: "Acme", JobRole: "Engineer", Location: "Colombo", Description: longDescription}},
			want:       []string{`Save these 1 vacancies from "Daily News"?`, "1. Engineer - Acme (Colombo)", "END-OF-DESCRIPTION"},
			wantAbsent: []string{"…"},
		},
		{
			name:   "jobs are numbered in order",
			source: "Sunday Times",
			jobs: []newspaperJob{
				{Employer: "A", JobRole: "Clerk", Location: "Kandy", Description: "first"},
				{Employer: "B", JobRole: "Driver", Location: "Galle", Description: "second"},
			},
			want: []string{`Save these 2 vacancies from "Sunday Times"?`, "1. Clerk - A (Kandy)", "2. Driver - B (Galle)", "first", "second"},
		},
		{
			name:   "description whitespace is trimmed",
			source: "Daily News",
			jobs:   []newspaperJob{{Employer: "A", JobRole: "Clerk", Location: "Kandy", Description: "  \n padded text \n "}},
			want:   []string{"\n   padded text\n"},
		},
		{
			name:       "no warning when nothing was dropped",
			source:     "Daily News",
			jobs:       []newspaperJob{{Employer: "A", JobRole: "Clerk", Location: "Kandy", Description: "d"}},
			wantAbsent: []string{"Warning"},
		},
		{
			name:    "warning when jobs were dropped",
			source:  "Daily News",
			jobs:    []newspaperJob{{Employer: "A", JobRole: "Clerk", Location: "Kandy", Description: "d"}},
			ignored: 5,
			want:    []string{"Warning: 6 vacancies were sent but only the first 10 are processed", "remaining 5 were not included", `Save these 1 vacancies from "Daily News"?`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := confirmationMessage(tt.source, tt.jobs, tt.ignored)
			for _, w := range tt.want {
				if !strings.Contains(got, w) {
					t.Errorf("message does not contain %q:\n%s", w, got)
				}
			}
			for _, w := range tt.wantAbsent {
				if strings.Contains(got, w) {
					t.Errorf("message contains %q:\n%s", w, got)
				}
			}
		})
	}
}

func TestRetryDelay(t *testing.T) {
	tests := []struct {
		attempt int
		base    time.Duration // delay before jitter
	}{
		{1, manualUploadRetryBaseDelay},
		{2, 2 * manualUploadRetryBaseDelay},
		{3, 4 * manualUploadRetryBaseDelay},
	}
	for _, tt := range tests {
		t.Run("attempt "+string(rune('0'+tt.attempt)), func(t *testing.T) {
			low := time.Duration(float64(tt.base) * (1 - manualUploadRetryJitter))
			high := time.Duration(float64(tt.base) * (1 + manualUploadRetryJitter))
			for range 500 {
				if got := retryDelay(tt.attempt); got < low || got > high {
					t.Fatalf("retryDelay(%d) = %v, want within [%v, %v]", tt.attempt, got, low, high)
				}
			}
		})
	}
}

// scriptedForms is a client that answers each elicitation request with the next
// scripted result, as a real client would after the user acts on the form, and
// cancels any request beyond the script. A cancelled or declined form carries
// no content, which is what the SDK used to turn into an error.
func scriptedForms(results ...*mcp.ElicitResult) *mcp.ClientOptions {
	var mu sync.Mutex
	next := 0
	return &mcp.ClientOptions{
		ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			mu.Lock()
			defer mu.Unlock()
			i := next
			next++
			if i >= len(results) {
				return &mcp.ElicitResult{Action: "cancel"}, nil
			}
			return results[i], nil
		},
	}
}

func accept(content map[string]any) *mcp.ElicitResult {
	return &mcp.ElicitResult{Action: "accept", Content: content}
}

// TestConfirmSubmission_Dismissal checks how the confirmation form ends for
// each way a user can act on it. A dismissed form (cancel or decline, with no
// content) must read as No, not as an error, and nothing but an explicit Yes
// may approve an upload.
func TestConfirmSubmission_Dismissal(t *testing.T) {
	tests := []struct {
		name       string
		forms      []*mcp.ElicitResult
		wantChoice string
		wantEdits  string
	}{
		{"form cancelled, no content", []*mcp.ElicitResult{{Action: "cancel"}}, confirmNo, ""},
		{"form declined, no content", []*mcp.ElicitResult{{Action: "decline"}}, confirmNo, ""},
		{"accepted without choosing: never approves", []*mcp.ElicitResult{accept(map[string]any{})}, confirmNo, ""},
		{"accepted with Yes", []*mcp.ElicitResult{accept(map[string]any{"decision": confirmYes})}, confirmYes, ""},
		{"accepted with No", []*mcp.ElicitResult{accept(map[string]any{"decision": confirmNo})}, confirmNo, ""},
		{
			name:       "Edit, then the edits form is dismissed",
			forms:      []*mcp.ElicitResult{accept(map[string]any{"decision": confirmEdit}), {Action: "cancel"}},
			wantChoice: confirmEdit,
		},
		{
			name:       "Edit, then the edits form accepted without text",
			forms:      []*mcp.ElicitResult{accept(map[string]any{"decision": confirmEdit}), accept(map[string]any{})},
			wantChoice: confirmEdit,
		},
		{
			name:       "Edit with text: the text is trimmed",
			forms:      []*mcp.ElicitResult{accept(map[string]any{"decision": confirmEdit}), accept(map[string]any{"edits": "  job 2 location is Kandy  "})},
			wantChoice: confirmEdit,
			wantEdits:  "job 2 location is Kandy",
		},
	}
	jobs := []newspaperJob{{Employer: "Acme", JobRole: "Engineer", Location: "Colombo", Description: "Builds things"}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
			mcp.AddTool(server, &mcp.Tool{Name: "confirm_probe"},
				func(ctx context.Context, req *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, any, error) {
					choice, edits, err := confirmSubmission(ctx, req.Session, "Daily News", jobs, 0)
					if err != nil {
						return nil, nil, err
					}
					return nil, map[string]any{"choice": choice, "edits": edits}, nil
				})
			session := connectInMemory(t, server, scriptedForms(tt.forms...))

			res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "confirm_probe"})
			if err != nil {
				t.Fatalf("call tool: %v", err)
			}
			if res.IsError {
				t.Fatalf("a dismissed form came back as an error result: %v", res.Content)
			}
			if got := stringField(t, res, "choice"); got != tt.wantChoice {
				t.Errorf("choice = %q, want %q", got, tt.wantChoice)
			}
			if got := stringField(t, res, "edits"); got != tt.wantEdits {
				t.Errorf("edits = %q, want %q", got, tt.wantEdits)
			}
		})
	}
}

// TestAskForSource does the same for the source picker. A dismissed form must
// stop the workflow as "cancelled" and not fall back to asking in the chat,
// and only an accepted, offered name may select a source.
func TestAskForSource(t *testing.T) {
	names := []string{"Daily News", "Sunday Times"}
	tests := []struct {
		name       string
		forms      []*mcp.ElicitResult
		wantStatus string
		wantSource string
	}{
		{"form cancelled, no content", []*mcp.ElicitResult{{Action: "cancel"}}, sourceCancelled, ""},
		{"form declined, no content", []*mcp.ElicitResult{{Action: "decline"}}, sourceCancelled, ""},
		{"accepted without choosing: nothing is selected", []*mcp.ElicitResult{accept(map[string]any{})}, sourceInChat, ""},
		{"accepted with an offered source", []*mcp.ElicitResult{accept(map[string]any{"source": "Sunday Times"})}, sourceSelected, "Sunday Times"},
		{"accepted with a name that was not offered: nothing is selected", []*mcp.ElicitResult{accept(map[string]any{"source": "Made Up News"})}, sourceInChat, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
			mcp.AddTool(server, &mcp.Tool{Name: "source_probe"},
				func(ctx context.Context, req *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, any, error) {
					status, source := askForSource(ctx, req.Session, names)
					return nil, map[string]any{"status": status, "source": source}, nil
				})
			session := connectInMemory(t, server, scriptedForms(tt.forms...))

			res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "source_probe"})
			if err != nil {
				t.Fatalf("call tool: %v", err)
			}
			if got := stringField(t, res, "status"); got != tt.wantStatus {
				t.Errorf("status = %q, want %q", got, tt.wantStatus)
			}
			if got := stringField(t, res, "source"); got != tt.wantSource {
				t.Errorf("source = %q, want %q", got, tt.wantSource)
			}
		})
	}
}

func TestConfirmUnlessShuttingDown(t *testing.T) {
	tests := []struct {
		name                  string
		userAnswersYes        bool // the client answers the form at once
		shutdownBefore        bool // shutdown has already begun when the tool starts waiting
		shutdownWhenFormShown bool // shutdown begins once the client has received the form, while it is unanswered
		wantShuttingDown      bool
		wantConfirmed         bool
	}{
		{name: "user answers Yes before any shutdown", userAnswersYes: true, wantConfirmed: true},
		{name: "shutdown begins while the form is open and unanswered", shutdownWhenFormShown: true, wantShuttingDown: true},
		{name: "shutdown already begun when the tool starts waiting", shutdownBefore: true, wantShuttingDown: true},
	}
	jobs := []newspaperJob{{Employer: "Acme", JobRole: "Engineer", Location: "Colombo", Description: "Builds things"}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shutdown, beginShutdown := context.WithCancel(context.Background())
			defer beginShutdown()

			server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
			mcp.AddTool(server, &mcp.Tool{Name: "confirm_probe"},
				func(ctx context.Context, req *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, any, error) {
					choice, _, shuttingDown, err := confirmUnlessShuttingDown(ctx, shutdown, req.Session, "Daily News", jobs, 0)
					if err != nil {
						return nil, nil, err
					}
					return nil, map[string]any{"shutting_down": shuttingDown, "confirmed": choice == confirmYes}, nil
				})

			// A client that never answers keeps the form open until the test ends.
			// formShown is signalled when the form reaches the client, so shutdown
			// can be started at that moment and not after a guessed delay.
			release := make(chan struct{})
			defer close(release)
			formShown := make(chan struct{}, 1)
			session := connectInMemory(t, server, &mcp.ClientOptions{
				ElicitationHandler: func(ctx context.Context, _ *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
					select {
					case formShown <- struct{}{}:
					default:
					}
					if tt.userAnswersYes {
						return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"decision": confirmYes}}, nil
					}
					select {
					case <-release:
					case <-ctx.Done():
					}
					return &mcp.ElicitResult{Action: "decline"}, nil
				},
			})

			callCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			// Measured from the moment shutdown begins, or from the call when no
			// shutdown is involved.
			started := time.Now()
			if tt.shutdownBefore {
				beginShutdown()
			}

			type callOutcome struct {
				res *mcp.CallToolResult
				err error
			}
			outcome := make(chan callOutcome, 1)
			go func() {
				res, err := session.CallTool(callCtx, &mcp.CallToolParams{Name: "confirm_probe"})
				outcome <- callOutcome{res: res, err: err}
			}()

			if tt.shutdownWhenFormShown {
				select {
				case <-formShown:
				case <-time.After(3 * time.Second):
					t.Fatal("the form never reached the client, so there is no open form to shut down under")
				}
				started = time.Now()
				beginShutdown()
			}

			var res *mcp.CallToolResult
			select {
			case got := <-outcome:
				if got.err != nil {
					t.Fatalf("call tool: %v (the tool kept waiting for an answer that cannot arrive)", got.err)
				}
				res = got.res
			case <-time.After(4 * time.Second):
				t.Fatal("the tool did not return: it kept waiting for an answer that cannot arrive")
			}
			if elapsed := time.Since(started); elapsed > 2*time.Second {
				t.Errorf("tool took %v to return", elapsed)
			}

			if got := boolField(t, res, "shutting_down"); got != tt.wantShuttingDown {
				t.Errorf("shutting_down = %v, want %v", got, tt.wantShuttingDown)
			}
			if got := boolField(t, res, "confirmed"); got != tt.wantConfirmed {
				t.Errorf("confirmed = %v, want %v", got, tt.wantConfirmed)
			}
		})
	}
}

// scriptedProcessor stands in for the ingestion service: results decides what
// each ProcessBatch call returns (call is 1-based).
type scriptedProcessor struct {
	calls   int
	results func(call int, jobs []ingestion.RawJobInput) []ingestion.FailedJob
}

func (p *scriptedProcessor) ProcessBatch(_ context.Context, jobs []ingestion.RawJobInput) []ingestion.FailedJob {
	p.calls++
	return p.results(p.calls, jobs)
}

func TestProcessWithRetry(t *testing.T) {
	jobs := []ingestion.RawJobInput{{JobID: "j1"}, {JobID: "j2"}}
	transient := func(id string) ingestion.FailedJob {
		return ingestion.FailedJob{JobID: id, StatusCode: http.StatusServiceUnavailable, Error: "llm busy"}
	}
	permanent := func(id string) ingestion.FailedJob {
		return ingestion.FailedJob{JobID: id, StatusCode: http.StatusUnprocessableEntity, Error: "unextractable"}
	}
	quick := func(int) time.Duration { return time.Millisecond }

	tests := []struct {
		name           string
		results        func(call int, jobs []ingestion.RawJobInput) []ingestion.FailedJob
		delay          func(int) time.Duration
		shutdownBegun  bool
		cancelCtxAfter time.Duration // cancel the work context this long after starting; 0 means never
		shutdownAfter  time.Duration // begin shutdown this long after starting; 0 means never
		// shutdownInDelay begins shutdown from inside the delay function, so it
		// lands just after the loop's own shutdown check and just before the
		// wait: the timer is already due when the select runs.
		shutdownInDelay bool
		repeat          int // run the case this many times (default 1), for a race that needs many tries
		wantCalls       int
		wantFailures    int
		wantInterrupted bool
	}{
		{
			name:         "all jobs succeed first time",
			results:      func(int, []ingestion.RawJobInput) []ingestion.FailedJob { return nil },
			delay:        quick,
			wantCalls:    1,
			wantFailures: 0,
		},
		{
			name: "transient failure succeeds on retry",
			results: func(call int, _ []ingestion.RawJobInput) []ingestion.FailedJob {
				if call == 1 {
					return []ingestion.FailedJob{transient("j1")}
				}
				return nil
			},
			delay:        quick,
			wantCalls:    2,
			wantFailures: 0,
		},
		{
			name: "permanent failure is never retried",
			results: func(int, []ingestion.RawJobInput) []ingestion.FailedJob {
				return []ingestion.FailedJob{permanent("j1")}
			},
			delay:        quick,
			wantCalls:    1,
			wantFailures: 1,
		},
		{
			name: "transient failure on every attempt gives up after the retry limit",
			results: func(int, []ingestion.RawJobInput) []ingestion.FailedJob {
				return []ingestion.FailedJob{transient("j1")}
			},
			delay:        quick,
			wantCalls:    1 + manualUploadMaxRetries,
			wantFailures: 1,
		},
		{
			name: "permanent failure is kept while the transient one is retried",
			results: func(call int, _ []ingestion.RawJobInput) []ingestion.FailedJob {
				if call == 1 {
					return []ingestion.FailedJob{permanent("j1"), transient("j2")}
				}
				return nil
			},
			delay:        quick,
			wantCalls:    2,
			wantFailures: 1,
		},
		{
			name: "shutdown begun: transient failure is not retried",
			results: func(int, []ingestion.RawJobInput) []ingestion.FailedJob {
				return []ingestion.FailedJob{transient("j1")}
			},
			delay:           quick,
			shutdownBegun:   true,
			wantCalls:       1,
			wantFailures:    1,
			wantInterrupted: true,
		},
		{
			name:          "shutdown begun but nothing needs a retry: not interrupted",
			results:       func(int, []ingestion.RawJobInput) []ingestion.FailedJob { return nil },
			delay:         quick,
			shutdownBegun: true,
			wantCalls:     1,
			wantFailures:  0,
		},
		{
			name: "context ends during the retry wait",
			results: func(int, []ingestion.RawJobInput) []ingestion.FailedJob {
				return []ingestion.FailedJob{transient("j1")}
			},
			delay:           func(int) time.Duration { return time.Hour },
			cancelCtxAfter:  20 * time.Millisecond,
			wantCalls:       1,
			wantFailures:    1,
			wantInterrupted: true,
		},
		{
			// Shutdown during the wait must end it. The wait is an hour, so only
			// observing shutdown can end it; the loop below guards against a hang.
			name: "shutdown begins during the retry wait",
			results: func(int, []ingestion.RawJobInput) []ingestion.FailedJob {
				return []ingestion.FailedJob{transient("j1")}
			},
			delay:           func(int) time.Duration { return time.Hour },
			shutdownAfter:   20 * time.Millisecond,
			wantCalls:       1,
			wantFailures:    1,
			wantInterrupted: true,
		},
		{
			// The timer is due (zero wait) at the same moment shutdown begins, so
			// select may pick either; no retry may start whichever it picks.
			name: "timer and shutdown ready together: no retry starts",
			results: func(int, []ingestion.RawJobInput) []ingestion.FailedJob {
				return []ingestion.FailedJob{transient("j1")}
			},
			shutdownInDelay: true,
			repeat:          300,
			wantCalls:       1,
			wantFailures:    1,
			wantInterrupted: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for range max(tt.repeat, 1) {
				ctx, cancelCtx := context.WithCancel(context.Background())
				shutdown, beginShutdown := context.WithCancel(context.Background())

				if tt.cancelCtxAfter > 0 {
					time.AfterFunc(tt.cancelCtxAfter, cancelCtx)
				}
				if tt.shutdownAfter > 0 {
					time.AfterFunc(tt.shutdownAfter, beginShutdown)
				}
				if tt.shutdownBegun {
					beginShutdown()
				}
				delay := tt.delay
				if tt.shutdownInDelay {
					delay = func(int) time.Duration {
						beginShutdown()
						return 0
					}
				}

				proc := &scriptedProcessor{results: tt.results}
				type outcome struct {
					failures    []ingestion.FailedJob
					interrupted bool
				}
				done := make(chan outcome, 1)
				go func() {
					failures, interrupted := processWithRetry(ctx, shutdown, proc, jobs, delay)
					done <- outcome{failures, interrupted}
				}()

				// A hang here means the retry wait did not notice shutdown or the
				// cancelled context.
				var got outcome
				select {
				case got = <-done:
				case <-time.After(5 * time.Second):
					cancelCtx()
					beginShutdown()
					t.Fatal("processWithRetry did not return: the retry wait ignored shutdown or cancellation")
				}
				cancelCtx()
				beginShutdown()

				if proc.calls != tt.wantCalls {
					t.Fatalf("ProcessBatch calls = %d, want %d", proc.calls, tt.wantCalls)
				}
				if len(got.failures) != tt.wantFailures {
					t.Fatalf("failures = %d (%v), want %d", len(got.failures), got.failures, tt.wantFailures)
				}
				if got.interrupted != tt.wantInterrupted {
					t.Fatalf("interrupted = %v, want %v", got.interrupted, tt.wantInterrupted)
				}
			}
		})
	}
}

func TestUploadInterrupted(t *testing.T) {
	tests := []struct {
		name         string
		retryGaveUp  bool
		workCtxEnded bool
		failures     int
		want         bool
	}{
		{"finished cleanly", false, false, 0, false},
		{"some jobs rejected, nothing cut short: a normal partial failure", false, false, 2, false},
		{"retries were given up", true, false, 1, true},
		{"work context ended while jobs were still failing", false, true, 3, true},
		{"retries given up and the work context ended", true, true, 1, true},
		// The last save committed just before the budget ran out. Nothing is
		// left unprocessed, so this is not an interruption.
		{"every job saved, then the work context ended", false, true, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := uploadInterrupted(tt.retryGaveUp, tt.workCtxEnded, tt.failures); got != tt.want {
				t.Errorf("uploadInterrupted(retryGaveUp=%v, workCtxEnded=%v, failures=%d) = %v, want %v",
					tt.retryGaveUp, tt.workCtxEnded, tt.failures, got, tt.want)
			}
		})
	}
}

func TestReconcileFailedNote(t *testing.T) {
	tests := []struct {
		name         string
		workCtxEnded bool
		want         []string // text the note must contain
		wantAbsent   []string // text the note must not contain
	}{
		{
			name:       "database error: still advises finishing again",
			want:       []string{"vacancies were saved", "closing stale vacancies failed", "call finish_newspaper_upload again"},
			wantAbsent: []string{"ran out of time"},
		},
		{
			name:         "budget ran out: finishing again completes the job",
			workCtxEnded: true,
			want:         []string{"vacancies were saved", "closing stale vacancies failed", "ran out of time", "call finish_newspaper_upload again"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			note := reconcileFailedNote(tt.workCtxEnded)
			for _, w := range tt.want {
				if !strings.Contains(note, w) {
					t.Errorf("note %q does not contain %q", note, w)
				}
			}
			for _, w := range tt.wantAbsent {
				if strings.Contains(note, w) {
					t.Errorf("note %q contains %q", note, w)
				}
			}
		})
	}
}

func TestPublicFailureMessage(t *testing.T) {
	const raw = `ERROR: relation "meta_data" does not exist (SQLSTATE 42P01)`
	tests := []struct {
		name       string
		statusCode int
		rawError   string
		wantPrefix string
		wantExact  string // when set, the message must be exactly this: the raw text is kept
	}{
		{"400 is written by ingestion and kept", http.StatusBadRequest, "job has no usable text content", "", "job has no usable text content"},
		{"422 is a rejection", http.StatusUnprocessableEntity, raw, "rejected:", ""},
		{"503 is a temporary failure", http.StatusServiceUnavailable, raw, "not saved:", ""},
		{"any other status is generic", http.StatusInternalServerError, raw, "not saved:", ""},
		{"no status at all is generic", 0, raw, "not saved:", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := publicFailureMessage(ingestion.FailedJob{JobID: "j", StatusCode: tt.statusCode, Error: tt.rawError})
			if tt.wantExact != "" {
				if got != tt.wantExact {
					t.Errorf("message = %q, want %q", got, tt.wantExact)
				}
				return
			}
			if !strings.HasPrefix(got, tt.wantPrefix) {
				t.Errorf("message = %q, want it to start with %q", got, tt.wantPrefix)
			}
			if strings.Contains(got, "SQLSTATE") || strings.Contains(got, "meta_data") {
				t.Errorf("message %q leaks the raw error", got)
			}
		})
	}
}

// TestLogFailedJobs checks the real ingestion error reaches the server log,
// since the client no longer sees it and this is the only place the cause of a
// failed vacancy can be found.
func TestLogFailedJobs(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	logFailedJobs(42, []ingestion.FailedJob{
		{JobID: "manual-42-0", StatusCode: http.StatusServiceUnavailable, Error: `checking duplicate: relation "lsh_index" does not exist`},
		{JobID: "manual-42-1", StatusCode: http.StatusUnprocessableEntity, Error: "unextractable"},
	})

	logged := buf.String()
	for _, want := range []string{
		"run 42", "manual-42-0", "status 503", `relation "lsh_index" does not exist`,
		"manual-42-1", "status 422", "unextractable",
	} {
		if !strings.Contains(logged, want) {
			t.Errorf("log does not contain %q:\n%s", want, logged)
		}
	}
}

func TestNewSubmitOutput(t *testing.T) {
	jobsByID := map[string]newspaperJob{
		"a": {Employer: "Acme", JobRole: "Engineer"},
		"b": {Employer: "Beta", JobRole: "Clerk"},
		"c": {Employer: "Gamma", JobRole: "Driver"},
	}
	oneFailure := []ingestion.FailedJob{{JobID: "b", StatusCode: http.StatusUnprocessableEntity, Error: "unextractable"}}

	tests := []struct {
		name            string
		failures        []ingestion.FailedJob
		interrupted     bool
		wantSaved       int
		wantFailedCount int
		wantMessage     []string
		wantNotInMsg    []string // text the message must not contain
		wantFailedRoles []string
		wantErrPrefixes []string // how each failed entry's error starts: it tells a rejection from a temporary failure
		wantNoLeak      []string // text that must appear nowhere in the result
	}{
		{
			name:        "everything saved",
			wantSaved:   3,
			wantMessage: []string{"Vacancies processed"},
		},
		{
			name:            "one job failed",
			failures:        oneFailure,
			wantSaved:       2,
			wantFailedCount: 1,
			wantMessage:     []string{"Vacancies processed", "were not saved"},
			wantFailedRoles: []string{"Clerk"},
			wantErrPrefixes: []string{"rejected:"},
		},
		{
			name:            "interrupted upload tells the client to resubmit this batch",
			failures:        oneFailure,
			interrupted:     true,
			wantSaved:       2,
			wantFailedCount: 1,
			wantMessage:     []string{"stopped before it finished", "Submit this batch's jobs again", "submitting only the failed jobs is also fine"},
			wantNotInMsg:    []string{"were not processed"},
			wantFailedRoles: []string{"Clerk"},
			wantErrPrefixes: []string{"rejected:"},
		},
		{
			// A rejected job and one cut short both appear under failed. The
			// message must not call the rejected one unprocessed, and the entries
			// still read differently so the two can be told apart.
			name: "interrupted upload with one rejected job and one that did not finish",
			failures: []ingestion.FailedJob{
				{JobID: "b", StatusCode: http.StatusUnprocessableEntity, Error: "unextractable"},
				{JobID: "c", StatusCode: http.StatusServiceUnavailable, Error: "context canceled"},
			},
			interrupted:     true,
			wantSaved:       1,
			wantFailedCount: 2,
			wantMessage:     []string{"were not saved", "some were rejected", "others did not finish", "'error' says which", "rejected job will fail again"},
			wantNotInMsg:    []string{"were not processed"},
			wantFailedRoles: []string{"Clerk", "Driver"},
			wantErrPrefixes: []string{"rejected:", "not saved:"},
		},
		{
			// The reviewer's case: ingestion errors that wrap database text must
			// not reach the client, whatever their status.
			name: "database errors in failures are not shown",
			failures: []ingestion.FailedJob{
				{JobID: "a", StatusCode: http.StatusServiceUnavailable, Error: `checking duplicate: ERROR: relation "lsh_index" does not exist (SQLSTATE 42P01)`},
				{JobID: "b", StatusCode: http.StatusServiceUnavailable, Error: `looking up source "Daily News": dial tcp 10.0.0.5:5432: connection refused`},
				{JobID: "c", StatusCode: http.StatusUnprocessableEntity, Error: `job insert failed: ERROR: duplicate key value violates unique constraint "job_post_pkey" (SQLSTATE 23505)`},
			},
			wantSaved:       0,
			wantFailedCount: 3,
			wantMessage:     []string{"were not saved"},
			wantFailedRoles: []string{"Engineer", "Clerk", "Driver"},
			wantErrPrefixes: []string{"not saved:", "not saved:", "rejected:"},
			wantNoLeak:      []string{"lsh_index", "SQLSTATE", "10.0.0.5", "5432", "job_post_pkey", "relation", "constraint"},
		},
		{
			// The one message ingestion writes itself is safe, and useful to show.
			name:            "an ingestion-authored 400 message is kept",
			failures:        []ingestion.FailedJob{{JobID: "a", StatusCode: http.StatusBadRequest, Error: "job has no usable text content"}},
			wantSaved:       2,
			wantFailedCount: 1,
			wantMessage:     []string{"were not saved"},
			wantFailedRoles: []string{"Engineer"},
			wantErrPrefixes: []string{"job has no usable text content"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := newSubmitOutput("Daily News", 3, tt.failures, jobsByID, tt.interrupted)

			if out.Source != "Daily News" || out.Submitted != 3 {
				t.Errorf("source/submitted = %q/%d, want Daily News/3", out.Source, out.Submitted)
			}
			if out.SavedCount != tt.wantSaved || out.FailedCount != tt.wantFailedCount {
				t.Errorf("saved/failed = %d/%d, want %d/%d", out.SavedCount, out.FailedCount, tt.wantSaved, tt.wantFailedCount)
			}
			if out.Interrupted != tt.interrupted {
				t.Errorf("interrupted = %v, want %v", out.Interrupted, tt.interrupted)
			}
			for _, want := range tt.wantMessage {
				if !strings.Contains(out.Message, want) {
					t.Errorf("message %q does not contain %q", out.Message, want)
				}
			}
			for _, notWant := range tt.wantNotInMsg {
				if strings.Contains(out.Message, notWant) {
					t.Errorf("message %q contains %q", out.Message, notWant)
				}
			}
			var roles, errs []string
			for _, f := range out.Failed {
				roles = append(roles, f.JobRole)
				errs = append(errs, f.Error)
			}
			if strings.Join(roles, ",") != strings.Join(tt.wantFailedRoles, ",") {
				t.Errorf("failed roles = %v, want %v", roles, tt.wantFailedRoles)
			}
			if len(errs) != len(tt.wantErrPrefixes) {
				t.Fatalf("failed errors = %q, want %d entries", errs, len(tt.wantErrPrefixes))
			}
			for i, e := range errs {
				if !strings.HasPrefix(e, tt.wantErrPrefixes[i]) {
					t.Errorf("failed[%d].error = %q, want it to start with %q", i, e, tt.wantErrPrefixes[i])
				}
			}
			// Nothing from the raw ingestion errors may appear anywhere in what
			// the client receives: not in the message, not in any entry.
			everything := out.Message + " " + strings.Join(errs, " ")
			for _, secret := range tt.wantNoLeak {
				if strings.Contains(everything, secret) {
					t.Errorf("result leaks %q: %s", secret, everything)
				}
			}
		})
	}
}

func TestLimitJobs(t *testing.T) {
	build := func(n int) []newspaperJob {
		jobs := make([]newspaperJob, n)
		for i := range jobs {
			jobs[i] = newspaperJob{JobRole: fmt.Sprintf("role-%d", i)}
		}
		return jobs
	}
	tests := []struct {
		name        string
		n           int
		wantKept    int
		wantIgnored int
	}{
		{"fewer than the limit", 5, 5, 0},
		{"exactly the limit", 10, 10, 0},
		{"one over", 11, 10, 1},
		{"25 ads", 25, 10, 15},
		{"a hundred ads", 100, 10, 90},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kept, ignored := limitJobs(build(tt.n))
			if len(kept) != tt.wantKept || ignored != tt.wantIgnored {
				t.Fatalf("limitJobs(%d) = %d kept, %d ignored; want %d, %d", tt.n, len(kept), ignored, tt.wantKept, tt.wantIgnored)
			}
			for i, j := range kept {
				if want := fmt.Sprintf("role-%d", i); j.JobRole != want {
					t.Errorf("kept[%d] = %q, want %q: the order sent must be kept", i, j.JobRole, want)
				}
			}
		})
	}
}

func TestIgnoredWarning(t *testing.T) {
	got := ignoredWarning(15, 5)
	for _, w := range []string{"15 vacancies were sent", "only the first 10 are processed", "remaining 5 were not included", "next call"} {
		if !strings.Contains(got, w) {
			t.Errorf("warning %q does not contain %q", got, w)
		}
	}
}

func TestToolErrorUnlessUser(t *testing.T) {
	user := userErrorf("session %d has ended", 7)
	if got := toolErrorUnlessUser("submit", user); got.Error() != "session 7 has ended" {
		t.Errorf("user-facing error changed: %q", got)
	}
	internal := errors.New(`ERROR: relation "meta_data" does not exist`)
	got := toolErrorUnlessUser("submit", internal)
	if strings.Contains(got.Error(), "meta_data") {
		t.Errorf("internal error leaked: %q", got)
	}
}

// probeForm runs fn as a tool on an in-memory server whose client answers the
// one elicitation with result, and returns what fn reported.
func probeForm(t *testing.T, result *mcp.ElicitResult, fn func(ctx context.Context, session *mcp.ServerSession) (string, error)) string {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "probe"},
		func(ctx context.Context, req *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, any, error) {
			v, err := fn(ctx, req.Session)
			if err != nil {
				return nil, nil, err
			}
			return nil, map[string]any{"v": v}, nil
		})
	session := connectInMemory(t, server, scriptedForms(result))
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "probe"})
	if err != nil {
		t.Fatalf("call tool: %v", err)
	}
	if res.IsError {
		t.Fatalf("probe returned an error result: %v", res.Content)
	}
	return stringField(t, res, "v")
}

func TestAskYesNo(t *testing.T) {
	tests := []struct {
		name   string
		result *mcp.ElicitResult
		want   bool
	}{
		{"yes", accept(map[string]any{"decision": "Yes"}), true},
		{"no", accept(map[string]any{"decision": "No"}), false},
		{"declined", &mcp.ElicitResult{Action: "decline"}, false},
		{"cancelled", &mcp.ElicitResult{Action: "cancel"}, false},
		{"accepted without a choice", accept(map[string]any{}), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := probeForm(t, tt.result, func(ctx context.Context, s *mcp.ServerSession) (string, error) {
				ok, err := askYesNo(ctx, s, startUploadQuestion, "Ready to proceed?")
				return fmt.Sprint(ok), err
			})
			if got != fmt.Sprint(tt.want) {
				t.Errorf("askYesNo = %s, want %v", got, tt.want)
			}
		})
	}
}

func TestAskContinueOrFinish(t *testing.T) {
	tests := []struct {
		name   string
		result *mcp.ElicitResult
		want   string
	}{
		{"continue", accept(map[string]any{"decision": "Continue"}), nextStepContinue},
		{"finish", accept(map[string]any{"decision": "Finish"}), nextStepFinished},
		{"dismissed never finishes", &mcp.ElicitResult{Action: "cancel"}, nextStepAskUser},
		{"declined never finishes", &mcp.ElicitResult{Action: "decline"}, nextStepAskUser},
		{"unknown value never finishes", accept(map[string]any{"decision": "Maybe"}), nextStepAskUser},
		{"accepted without a choice", accept(map[string]any{}), nextStepAskUser},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := probeForm(t, tt.result, func(ctx context.Context, s *mcp.ServerSession) (string, error) {
				return askContinueOrFinish(ctx, s, 3), nil
			})
			if got != tt.want {
				t.Errorf("askContinueOrFinish = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestBatchSizeMatchesText keeps the batch size written in the instructions
// and tool text in step with maxJobsPerSubmit, since the model reads the text
// and the server enforces the constant.
func TestBatchSizeMatchesText(t *testing.T) {
	n := fmt.Sprint(maxJobsPerSubmit)
	for name, text := range map[string]string{
		"instructions":       newspaperInstructions,
		"start question":     startUploadQuestion,
		"over-limit warning": ignoredWarning(maxJobsPerSubmit+1, 1),
	} {
		if !strings.Contains(text, n) {
			t.Errorf("%s does not mention the batch size %s", name, n)
		}
	}
	if strings.Contains(newspaperInstructions, "20 vacancies") || strings.Contains(newspaperInstructions, "first 20") {
		t.Error("instructions still mention the old limit of 20")
	}
}

func TestNextStepAfterSave(t *testing.T) {
	// A nil request is a client that cannot show forms.
	if got := nextStepAfterSave(context.Background(), nil, true, 10); got != nextStepContinue {
		t.Errorf("more jobs from the image: next step = %q, want %q, with no form shown", got, nextStepContinue)
	}
	if got := nextStepAfterSave(context.Background(), nil, false, 10); got != nextStepAskUser {
		t.Errorf("last batch on a client without forms: next step = %q, want %q", got, nextStepAskUser)
	}
}

// TestMoreJobsFlagSkipsForm checks the flag through a real tool call: with
// more_jobs_from_this_image the client is never asked Continue or Finish, and
// without it the form is shown.
func TestMoreJobsFlagSkipsForm(t *testing.T) {
	for _, tt := range []struct {
		name      string
		more      bool
		wantAsked int
		wantStep  string
	}{
		{"more jobs from the image: no form", true, 0, nextStepContinue},
		{"last batch of the image: form shown", false, 1, nextStepFinished},
	} {
		t.Run(tt.name, func(t *testing.T) {
			asked := 0
			server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
			mcp.AddTool(server, &mcp.Tool{Name: "probe"},
				func(ctx context.Context, req *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, any, error) {
					return nil, map[string]any{"v": nextStepAfterSave(ctx, req, tt.more, 10)}, nil
				})
			session := connectInMemory(t, server, &mcp.ClientOptions{
				ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
					asked++
					return accept(map[string]any{"decision": "Finish"}), nil
				},
			})
			res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "probe"})
			if err != nil || res.IsError {
				t.Fatalf("call tool: %v %v", err, res)
			}
			if got := stringField(t, res, "v"); got != tt.wantStep {
				t.Errorf("next step = %q, want %q", got, tt.wantStep)
			}
			if asked != tt.wantAsked {
				t.Errorf("client was asked %d time(s), want %d", asked, tt.wantAsked)
			}
		})
	}
}

// TestFallbackHintReachesTheModel checks that every place that falls back from
// a form tells the model to try a tappable choice box before the chat.
func TestFallbackHintReachesTheModel(t *testing.T) {
	for _, w := range []string{"tappable", "AskUserQuestion", "in the chat"} {
		if !strings.Contains(askFallbackHint, w) {
			t.Errorf("askFallbackHint does not mention %q", w)
		}
	}
	if !strings.Contains(newspaperInstructions, "tappable multiple-choice question tool") {
		t.Error("instructions do not tell the model to try a tappable choice box first")
	}

	server := New(context.Background(), service.NewServices(repositories.NewStore(nil)), nil)
	session := connectInMemory(t, server, nil)
	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	for _, tool := range tools.Tools {
		switch tool.Name {
		case "start_newspaper_upload", "select_manual_source", "submit_newspaper_vacancies":
			if !strings.Contains(tool.Description, "tappable") {
				t.Errorf("%s description does not mention the tappable fallback", tool.Name)
			}
		}
	}
}

func TestShowBatchReminder(t *testing.T) {
	for _, w := range []string{"Before every call to submit_newspaper_vacancies", "numbered table", "before they approve"} {
		if !strings.Contains(showBatchReminder, w) {
			t.Errorf("reminder does not mention %q", w)
		}
	}
}

func TestInstructionsRequireBatchTable(t *testing.T) {
	for _, w := range []string{"ALWAYS show the batch", "before you call submit_newspaper_vacancies", "Never call submit_newspaper_vacancies without having shown that batch's table first"} {
		if !strings.Contains(newspaperInstructions, w) {
			t.Errorf("instructions do not contain %q", w)
		}
	}
	if strings.Contains(newspaperInstructions, "do not try to write out") {
		t.Error("instructions still discourage writing the ads out")
	}
}

func TestJobsStillToSubmit(t *testing.T) {
	tests := []struct {
		name    string
		more    bool
		ignored int
		want    bool
	}{
		{"nothing left", false, 0, false},
		{"the model said more jobs remain", true, 0, true},
		{"jobs were dropped by the batch limit", false, 1, true},
		{"jobs dropped and the model said more remain", true, 5, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := jobsStillToSubmit(tt.more, tt.ignored); got != tt.want {
				t.Errorf("jobsStillToSubmit(%v, %d) = %v, want %v", tt.more, tt.ignored, got, tt.want)
			}
		})
	}
}

// TestDroppedJobsNeverOfferFinish checks the whole decision: when the batch
// limit dropped jobs, the user is not asked Continue or Finish even though the
// model did not set more_jobs_from_this_image.
func TestDroppedJobsNeverOfferFinish(t *testing.T) {
	asked := 0
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "probe"},
		func(ctx context.Context, req *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, any, error) {
			ignored := 1 // eleven jobs sent, ten processed
			return nil, map[string]any{"v": nextStepAfterSave(ctx, req, jobsStillToSubmit(false, ignored), 10)}, nil
		})
	session := connectInMemory(t, server, &mcp.ClientOptions{
		ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			asked++
			return accept(map[string]any{"decision": "Finish"}), nil
		},
	})
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "probe"})
	if err != nil || res.IsError {
		t.Fatalf("call tool: %v %v", err, res)
	}
	if got := stringField(t, res, "v"); got != nextStepContinue {
		t.Errorf("next step = %q, want %q", got, nextStepContinue)
	}
	if asked != 0 {
		t.Errorf("the user was asked Continue or Finish %d time(s), want 0", asked)
	}
}
