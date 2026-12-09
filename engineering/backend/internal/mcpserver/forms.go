package mcpserver

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// defaultFormTimeout is how long one of the server's own forms may wait for the
// user. The wait is part of the same HTTP request as the tool call, and a
// gateway in front of the server (Choreo's is 180 s) ends a request that takes
// too long, which the client reports as a lost connection. Without a limit, a
// client that says it can show forms but never answers one holds the request
// open until the gateway gives up. The time left after the wait is what the
// save itself gets, so keep this well below the gateway's limit.
const defaultFormTimeout = 90 * time.Second

// errFormTimeout is returned by elicit when the user did not answer a form in
// time. Each caller then falls back to asking in the chat, exactly as it does
// for a client that cannot show forms.
var errFormTimeout = errors.New("the form was not answered in time")

// formPolicy decides when the server's own forms are used and for how long.
// The zero value, and a nil policy, use the default timeout and never turn
// forms off.
type formPolicy struct {
	timeout  time.Duration // how long one form may wait for an answer
	disabled bool          // never show forms: every question is asked in the chat

	mu    sync.Mutex
	stuck map[*mcp.ServerSession]time.Time // sessions whose client did not answer a form
}

func newFormPolicy(timeout time.Duration, disabled bool) *formPolicy {
	if timeout <= 0 {
		timeout = defaultFormTimeout
	}
	return &formPolicy{timeout: timeout, disabled: disabled, stuck: make(map[*mcp.ServerSession]time.Time)}
}

func (p *formPolicy) formTimeout() time.Duration {
	if p == nil || p.timeout <= 0 {
		return defaultFormTimeout
	}
	return p.timeout
}

// usable reports whether the server's own forms should be shown to the caller's
// client. It is false when the client cannot show forms, when forms are turned
// off, and for the rest of a session whose client left a form unanswered: that
// client says it supports forms but they do not work, and trying again would
// only make the next call wait for the timeout again.
func (p *formPolicy) usable(req *mcp.CallToolRequest) bool {
	if !clientSupportsElicitation(req) {
		return false
	}
	if p == nil {
		return true
	}
	if p.disabled {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	_, stuck := p.stuck[req.Session]
	return !stuck
}

// markStuck remembers that the client of session left a form unanswered.
// Entries older than the MCP session timeout are dropped: by then the session
// is closed and cannot be used again.
func (p *formPolicy) markStuck(session *mcp.ServerSession) {
	if p == nil || session == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for s, at := range p.stuck {
		if now.Sub(at) > sessionTimeout {
			delete(p.stuck, s)
		}
	}
	p.stuck[session] = now
}

type formPolicyKey struct{}

// withFormPolicy returns a context that carries p to the form helpers, so the
// form functions keep their signatures.
func withFormPolicy(ctx context.Context, p *formPolicy) context.Context {
	return context.WithValue(ctx, formPolicyKey{}, p)
}

func formPolicyFrom(ctx context.Context) *formPolicy {
	p, _ := ctx.Value(formPolicyKey{}).(*formPolicy)
	return p
}

// elicit shows a form like session.Elicit, but gives up after the policy's
// timeout. A form left unanswered returns errFormTimeout and marks the session
// so its later questions go to the chat. A cancelled caller context (shutdown,
// or the client disconnecting) is not a timeout and is returned as it is.
func elicit(ctx context.Context, session *mcp.ServerSession, params *mcp.ElicitParams) (*mcp.ElicitResult, error) {
	p := formPolicyFrom(ctx)
	timeout := p.formTimeout()
	formCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, err := session.Elicit(formCtx, params)
	if err != nil && errors.Is(formCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		p.markStuck(session)
		log.Printf("upload form not answered within %s, asking in the chat instead for the rest of this session", timeout)
		return nil, errFormTimeout
	}
	return res, err
}

// logFormSupport records what the connected client says it can do, so that a
// client that declares forms but does not show them can be recognised in the
// logs. It logs nothing the user typed.
func logFormSupport(req *mcp.CallToolRequest, p *formPolicy) {
	if req == nil || req.Session == nil {
		return
	}
	name, version, declared := "unknown", "", "none"
	if ip := req.Session.InitializeParams(); ip != nil {
		if ip.ClientInfo != nil {
			name, version = ip.ClientInfo.Name, ip.ClientInfo.Version
		}
		if ip.Capabilities != nil && ip.Capabilities.Elicitation != nil {
			switch caps := ip.Capabilities.Elicitation; {
			case caps.Form != nil && caps.URL != nil:
				declared = "form+url"
			case caps.Form != nil:
				declared = "form"
			case caps.URL != nil:
				declared = "url-only"
			default:
				declared = "legacy"
			}
		}
	}
	log.Printf("upload client=%q version=%q elicitation=%s forms_used=%t", name, version, declared, p.usable(req))
}
