package mcpserver

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// formTestTimeout is the form timeout the tests give the server: short enough
// to keep them fast, long enough that a client that answers is never cut off.
const formTestTimeout = 100 * time.Millisecond

// probeHangingForm runs fn as a tool on an in-memory server whose client says
// it can show forms but never answers one, as a client that declares support
// without really showing the form would. answers are the results the client
// gives to the first forms before it starts hanging. fn gets the context the
// real tools get, carrying a policy with formTestTimeout. It returns what fn
// returned and how long the tool call took.
func probeHangingForm(t *testing.T, policy *formPolicy, answers []*mcp.ElicitResult, fn func(ctx context.Context, req *mcp.CallToolRequest) (string, error)) (value, errText string, took time.Duration) {
	t.Helper()
	release := make(chan struct{})
	var asked atomic.Int32
	client := &mcp.ClientOptions{
		ElicitationHandler: func(ctx context.Context, _ *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			if i := int(asked.Add(1)) - 1; i < len(answers) {
				return answers[i], nil
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return &mcp.ElicitResult{Action: "cancel"}, nil
		},
	}

	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "probe"},
		func(ctx context.Context, req *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, any, error) {
			v, err := fn(withFormPolicy(ctx, policy), req)
			msg := ""
			if err != nil {
				msg = err.Error()
			}
			return nil, map[string]any{"v": v, "err": msg}, nil
		})
	session := connectInMemory(t, server, client)
	t.Cleanup(func() { close(release) })

	start := time.Now()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "probe"})
	took = time.Since(start)
	if err != nil {
		t.Fatalf("call tool: %v", err)
	}
	if res.IsError {
		t.Fatalf("probe returned an error result: %v", res.Content)
	}
	return stringField(t, res, "v"), stringField(t, res, "err"), took
}

// TestForms_UnansweredFormFallsBack checks that a form nobody answers ends in
// the same result as a client that cannot show forms, within the timeout,
// instead of holding the tool call open.
func TestForms_UnansweredFormFallsBack(t *testing.T) {
	jobs := []newspaperJob{{Employer: "Acme", JobRole: "Engineer", Location: "Colombo", Description: "Builds things"}}
	tests := []struct {
		name    string
		fn      func(ctx context.Context, req *mcp.CallToolRequest) (string, error)
		want    string // value fn reports
		wantErr string // error text fn reports
	}{
		{
			name: "start question: an error, so the model asks in the chat",
			fn: func(ctx context.Context, req *mcp.CallToolRequest) (string, error) {
				_, err := askYesNo(ctx, req.Session, startUploadQuestion, "Ready to proceed?")
				if errors.Is(err, errFormTimeout) {
					return "timeout", nil
				}
				return "other", err
			},
			want: "timeout",
		},
		{
			name: "source select: choose in chat",
			fn: func(ctx context.Context, req *mcp.CallToolRequest) (string, error) {
				status, source := askForSource(ctx, req.Session, []string{"Daily News"})
				if source != "" {
					return "chose " + source, nil
				}
				return status, nil
			},
			want: sourceInChat,
		},
		{
			name: "confirmation: an error, so the model asks in the chat",
			fn: func(ctx context.Context, req *mcp.CallToolRequest) (string, error) {
				_, _, err := confirmSubmission(ctx, req.Session, "Daily News", jobs, 0)
				if errors.Is(err, errFormTimeout) {
					return "timeout", nil
				}
				return "other", err
			},
			want: "timeout",
		},
		{
			name: "continue or finish: ask the user",
			fn: func(ctx context.Context, req *mcp.CallToolRequest) (string, error) {
				return askContinueOrFinish(ctx, req.Session, 3), nil
			},
			want: nextStepAskUser,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, errText, took := probeHangingForm(t, newFormPolicy(formTestTimeout, false), nil, tt.fn)
			if got != tt.want || errText != tt.wantErr {
				t.Errorf("got value %q, error %q; want value %q, error %q", got, errText, tt.want, tt.wantErr)
			}
			if took < formTestTimeout {
				t.Errorf("returned after %v, before the %v timeout", took, formTestTimeout)
			}
			if took > 5*time.Second {
				t.Errorf("took %v: the form was not cut off", took)
			}
		})
	}
}

// TestConfirmSubmission_EditFormUnanswered checks that a user who chose Edit
// and then did not answer the edits form gets the same result as a dismissed
// edits form: Edit with no text, so the model asks what to change in the chat.
func TestConfirmSubmission_EditFormUnanswered(t *testing.T) {
	jobs := []newspaperJob{{Employer: "Acme", JobRole: "Engineer", Location: "Colombo", Description: "Builds things"}}
	answers := []*mcp.ElicitResult{accept(map[string]any{"decision": confirmEdit})}
	got, errText, _ := probeHangingForm(t, newFormPolicy(formTestTimeout, false), answers,
		func(ctx context.Context, req *mcp.CallToolRequest) (string, error) {
			choice, edits, err := confirmSubmission(ctx, req.Session, "Daily News", jobs, 0)
			return choice + "|" + edits, err
		})
	if errText != "" || got != confirmEdit+"|" {
		t.Errorf("got %q, error %q; want %q with no error", got, errText, confirmEdit+"|")
	}
}

// TestForms_AnsweredFormIsNotCutOff checks that a form the user answers inside
// the timeout works as before.
func TestForms_AnsweredFormIsNotCutOff(t *testing.T) {
	answers := []*mcp.ElicitResult{accept(map[string]any{"decision": confirmYes})}
	got, errText, _ := probeHangingForm(t, newFormPolicy(formTestTimeout, false), answers,
		func(ctx context.Context, req *mcp.CallToolRequest) (string, error) {
			ok, err := askYesNo(ctx, req.Session, startUploadQuestion, "Ready to proceed?")
			if ok {
				return "yes", err
			}
			return "no", err
		})
	if errText != "" || got != "yes" {
		t.Errorf("got %q, error %q; want yes", got, errText)
	}
}

// TestForms_UnansweredFormTurnsFormsOffForTheSession checks that after a client
// leaves one form unanswered, the rest of that session uses the chat, so the
// next question does not wait for the timeout again.
func TestForms_UnansweredFormTurnsFormsOffForTheSession(t *testing.T) {
	policy := newFormPolicy(formTestTimeout, false)
	got, _, _ := probeHangingForm(t, policy, nil,
		func(ctx context.Context, req *mcp.CallToolRequest) (string, error) {
			before := policy.usable(req)
			_, err := askYesNo(ctx, req.Session, startUploadQuestion, "Ready to proceed?")
			if !errors.Is(err, errFormTimeout) {
				return "no timeout", err
			}
			after := policy.usable(req)
			if before && !after {
				return "turned off", nil
			}
			return "usable before=" + boolText(before) + " after=" + boolText(after), nil
		})
	if got != "turned off" {
		t.Errorf("got %q, want the session's forms turned off after the timeout", got)
	}
}

func boolText(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// TestFormPolicy_Usable checks when the server's own forms are used.
func TestFormPolicy_Usable(t *testing.T) {
	handler := func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "decline"}, nil
	}
	tests := []struct {
		name   string
		policy *formPolicy
		client *mcp.ClientOptions
		want   bool
	}{
		{"no policy, client with forms", nil, &mcp.ClientOptions{ElicitationHandler: handler}, true},
		{"policy, client with forms", newFormPolicy(0, false), &mcp.ClientOptions{ElicitationHandler: handler}, true},
		{"forms turned off, client with forms", newFormPolicy(0, true), &mcp.ClientOptions{ElicitationHandler: handler}, false},
		{"no policy, client without forms", nil, nil, false},
		{"policy, client without forms", newFormPolicy(0, false), nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
			mcp.AddTool(server, &mcp.Tool{Name: "probe"},
				func(ctx context.Context, req *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, any, error) {
					return nil, map[string]any{"ok": tt.policy.usable(req)}, nil
				})
			session := connectInMemory(t, server, tt.client)
			res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "probe"})
			if err != nil {
				t.Fatalf("call tool: %v", err)
			}
			if got := boolField(t, res, "ok"); got != tt.want {
				t.Errorf("usable = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestElicit_CancelledCallerIsNotATimeout checks that a caller that gives up
// (shutdown, or a client that disconnected) is not reported as an unanswered
// form: it must not turn the session's forms off.
func TestElicit_CancelledCallerIsNotATimeout(t *testing.T) {
	policy := newFormPolicy(10*time.Second, false)
	got, _, took := probeHangingForm(t, policy, nil,
		func(ctx context.Context, req *mcp.CallToolRequest) (string, error) {
			callerCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
			_, err := askYesNo(callerCtx, req.Session, startUploadQuestion, "Ready to proceed?")
			switch {
			case err == nil:
				return "no error", nil
			case errors.Is(err, errFormTimeout):
				return "timeout", nil
			case !policy.usable(req):
				return "forms turned off", nil
			}
			return "cancelled", nil
		})
	if got != "cancelled" {
		t.Errorf("got %q, want a plain cancellation that leaves forms on", got)
	}
	if took > 5*time.Second {
		t.Errorf("took %v: the caller's cancellation was not honoured", took)
	}
}

// TestStartUpload_UnansweredQuestionAsksInChat checks that when the start
// question is not answered, nothing is started and the error tells the model to
// ask the question in the chat. It stops before it reaches the database.
func TestStartUpload_UnansweredQuestionAsksInChat(t *testing.T) {
	_, errText, _ := probeHangingForm(t, newFormPolicy(formTestTimeout, false), nil,
		func(ctx context.Context, req *mcp.CallToolRequest) (string, error) {
			_, err := startUpload(ctx, req.Session, true, nil, startNewspaperUploadInput{}, "user-1", time.Hour)
			return "", err
		})
	for _, want := range []string{"not answered in time", startUploadQuestion, "user_confirmed=true", askFallbackHint} {
		if !strings.Contains(errText, want) {
			t.Errorf("error %q does not contain %q", errText, want)
		}
	}
}
