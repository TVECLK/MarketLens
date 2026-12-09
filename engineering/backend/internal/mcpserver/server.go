package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"reflect"
	"strings"
	"time"

	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"marketlens-go-backend/internal/auth"
	"marketlens-go-backend/internal/httpserver"
	"marketlens-go-backend/internal/ingestion"
	"marketlens-go-backend/internal/service"
)

const (
	protectedResPath = "/.well-known/oauth-protected-resource/mcp"
)

// tokenInfoCtxKey carries the verified token's info from requireValidToken to
// bridgeTokenInfo within one HTTP request.
type tokenInfoCtxKey struct{}

// errMissingSubject rejects a token with no "sub" claim: the SDK only binds a
// session to its creator when TokenInfo.UserID is set, so an empty one would
// silently switch the session-hijacking check off.
var errMissingSubject = errors.New("token has no subject")

// Metadata holds the values needed for the OAuth protected-resource
// metadata endpoint and the WWW-Authenticate challenge header — loaded
// by the caller (see cmd/mcp/main.go) and passed in explicitly, not read
// from the environment here.
type Metadata struct {
	ResourceID    string
	IssuerURL     string
	PublicBaseURL string
}

func serveProtectedResourceMetadata(meta Metadata) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"resource":                 meta.ResourceID,
			"authorization_servers":    []string{meta.IssuerURL},
			"scopes_supported":         []string{"submit-newspaper-vacancies"},
			"bearer_methods_supported": []string{"header"},
		})
	}
}

// serverInstructions is sent to every MCP client on initialize. It explains
// how the read tools relate to each other, and carries the newspaper-upload
// workflow so the client shows the extracted jobs in the chat and waits for
// the user's go-ahead before anything is saved.
const serverInstructions = labourMarketInstructions + "\n\n" + newspaperInstructions

const labourMarketInstructions = `Labour market data tools - how they fit together:
- All counts are numbers of job vacancies (from job posts), not numbers of workers or employment. Describe them as vacancies.
- Statistics tools need from_date and to_date (YYYY-MM-DD). If the user does not give a period, use January 1 of the current year to today and tell them which period you used.
- Reference lists (get_experiences, get_provinces, get_job_types, get_employment_sectors, get_education_levels, get_formalities, get_genders, get_vocational_educations) only list the available values, with no counts. For vacancy counts by one of those dimensions use the matching get_*_by_level tool.
- Two classification hierarchies exist: 'occupation' (major-group > sub-major-group > minor-group > unit-group > occupation-group) and 'industry' (industry-sector > industry-division > industry-group > industry-class > industry-subclass). A level must belong to the standard it is used with. Use get_major_groups / get_industry_sectors to get top-level ids, and get_hierarchy_children to go one level down (the leaf levels have no children).
- To find a specific leaf (occupation group or industry subclass), drill down with get_hierarchy_children rather than paging through get_occupation_groups / get_industry_subclasses.
- get_occupations_by_date_range / get_industries_by_date_range give one count per top-level group, for an overview or to compare groups. To break down one specific group by province, gender, experience and so on, use the get_*_by_level tools with that group's level and id.
- get_all_skills_by_occupation and get_top_hiring_employers_by_occupation are occupation-only. get_vacancy_trend is national and not scoped to a level.
- Paginated tools return 'total'; the next page starts at offset + limit, and you stop when offset >= total. Omit limit to use the default.`

const newspaperInstructions = `Newspaper vacancy upload workflow. All vacancies of a newspaper are uploaded in ONE session. An image can hold around 100 ads, so its ads are extracted and submitted in batches of at most 10 vacancies per submit call. When the user wants to upload newspaper images:
1. Call start_newspaper_upload first. It asks the user whether they are ready (Yes / No form), then lets the user pick which newspaper (source) the images came from, then starts the session. The user may only choose a source it offers; never invent one. Results by status: cancelled (the user chose No, or closed the source box): stop, nothing was created. started: it returns crawler_run_id (the session id) and source; pass both to every submit_newspaper_vacancies call and to finish_newspaper_upload, and use the same source for the whole session. resumed: the user already had a session for this source and it continues; batches saved in it earlier are kept, and if you are unsure which batches were already submitted, submit them again (duplicates are recognised, so nothing is saved twice). Only the user who started a session can submit to or finish it. choose_source: the client cannot show the source box; ask the user to pick one of the returned names (see step 5), then call start_newspaper_upload again with source set, and with user_confirmed=true again if the Yes / No question was also asked in the chat. source_busy: another user has an upload session for this source in progress; tell the user, do not retry, and suggest asking the other person to finish it or trying again later (a session that stays idle is replaced). no_sources: tell the user: "If there is no matching source, you should add a source from the dashboard and then try again." If the tool says the client cannot show the Yes / No form, ask the user the question and call it again with user_confirmed=true only after their explicit yes. If any upload tool fails with a missing-scope error, the user is not allowed to upload newspaper vacancies: stop and tell them they do not have permission.
2. For each image: read it yourself and work through its ads in batches of at most 10, taking the next 10 ads each time. For each ad extract: employer, job role, location, description. Keep count of how many ads you saw on the image and how many you have submitted, and do not finish the session until every ad has been submitted.
3. ALWAYS show the batch you are about to submit in the chat, as a numbered table (employer, role, location, description) together with the chosen source. Write the table in your reply before you call submit_newspaper_vacancies, for every batch, so the user can read it before approving. Never call submit_newspaper_vacancies without having shown that batch's table first.
4. Call submit_newspaper_vacancies with crawler_run_id, source and the batch of jobs (at most 10 per call, one batch per call). Set more_jobs_from_this_image=true on every batch except the last batch of the current image, so the user is asked Continue or Finish only once per image; the result then has next_step continue and you submit the next batch straight away without asking. It shows the user a Yes / No / Edit form and saves only on Yes.
   - status cancelled (user chose No): stop. Nothing was saved.
   - status edits_requested (user chose Edit): apply the returned edits to the jobs (if none were given, or they are unclear or don't match any job, ask the user in the chat what they meant instead of guessing), show the updated numbered table in the chat, then call submit_newspaper_vacancies again with the updated jobs so the user confirms again.
   - status server_restarting (the server began shutting down before the user answered): nothing was saved. Tell the user, then call submit_newspaper_vacancies again with the same jobs after a short wait.
   - On success (the user chose Yes) the result has no status; it has 'submitted' (jobs sent), 'saved_count', 'failed_count', 'failed' and 'next_step'. Tell the user how many were saved (saved_count, which includes jobs that matched an existing duplicate) and list any that failed. If 'warning' is set (more than 10 jobs were sent, 'ignored_count' were dropped), submit the dropped jobs in the next call. Saving never closes earlier vacancies; that happens only when the session is finished.
   - 'next_step' tells you what to do: continue (the user chose Continue in the form): submit the next batch of the current image (repeat from step 2 with the same crawler_run_id and source), or ask for the next image if every ad of this one has been submitted. finished (the user chose Finish): the session is closed; 'finish.reconciled_stale_jobs' is how many earlier open vacancies of the source were closed because no batch of the session contained them, so if it is above 0 tell the user that many were closed; if 'finish.reconcile_note' is set, tell the user what it says. ask_user: the form could not be answered; ask the user whether to submit more or finish (see step 5), and to finish call finish_newspaper_upload with crawler_run_id and source. resubmit_failed: some jobs were not saved; tell the user and call submit_newspaper_vacancies again with those jobs corrected (nothing earlier was closed, so submitting only the failed jobs is fine). If 'interrupted' is true the upload was stopped before it finished: tell the user, and call submit_newspaper_vacancies again with this batch's jobs (jobs already saved are recognised as duplicates, so nothing is saved twice).
   - If a call fails because the session has ended (for example it was idle too long and another user started a session for the source), tell the user and start a new session with start_newspaper_upload, then submit ALL earlier batches of this upload again, not only the remaining ones: only jobs submitted in the new session stay open when it is finished. Jobs already saved are recognised as duplicates, so nothing is saved twice.
5. Asking the user when the client cannot show the server's own forms. Some clients cannot show the Yes / No, source, Yes / No / Edit and Continue / Finish forms; the tool then says so (or returns status choose_source, or next_step ask_user). Ask the same question in this order: first with your client's tappable multiple-choice question tool if you have one (for example AskUserQuestion), offering exactly the options the tool names (Yes / No; the source names; Yes / No / Edit; Continue / Finish); only if you have no such tool, or there are more options than it allows, write the options out in the chat and let the user reply. Then continue as if the form had been answered; for the confirmation, call submit_newspaper_vacancies again with user_confirmed=true, and for the start question call start_newspaper_upload again with user_confirmed=true, only after the user's explicit yes.
Never save without the user's explicit Yes, never finish a session the user did not ask to finish, and never set user_confirmed on your own.`

type options struct {
	sessionIdleWindow time.Duration
	formTimeout       time.Duration
	formsDisabled     bool
}

// Option changes a setting of the server built by New.
type Option func(*options)

// WithSessionIdleWindow sets how long a running newspaper upload session can go
// without saving a batch before another user may replace it. A zero or negative
// value keeps the default.
func WithSessionIdleWindow(d time.Duration) Option {
	return func(o *options) {
		if d > 0 {
			o.sessionIdleWindow = d
		}
	}
}

// WithFormTimeout sets how long one of the server's own forms (Yes / No, source
// select) may wait for the user. After that the question is asked in the chat
// instead, so a client that cannot really show forms does not hold the request
// open until a gateway cuts it. A zero or negative value keeps the default.
func WithFormTimeout(d time.Duration) Option {
	return func(o *options) {
		if d > 0 {
			o.formTimeout = d
		}
	}
}

// WithFormsDisabled stops the server showing its own forms to any client: every
// question is asked in the chat.
func WithFormsDisabled(disabled bool) Option {
	return func(o *options) {
		o.formsDisabled = disabled
	}
}

// verifyFunc verifies a raw bearer token and returns the token info the MCP
// SDK needs. Errors wrapping auth.ErrJWKSUnavailable become 503; any other
// error becomes 401.
type verifyFunc func(rawToken string) (*mcpauth.TokenInfo, error)

// newVerifyFunc adapts the JWT verifier. UserID is the token's subject, so the
// SDK can refuse a session id used by a different user.
func newVerifyFunc(verifier *auth.Verifier) verifyFunc {
	return func(rawToken string) (*mcpauth.TokenInfo, error) {
		claims, err := verifier.VerifyToken(rawToken)
		if err != nil {
			return nil, err
		}
		if claims.Subject == "" {
			return nil, errMissingSubject
		}
		if claims.ExpiresAt == nil {
			return nil, errors.New("token has no expiry")
		}
		return &mcpauth.TokenInfo{
			Scopes:     strings.Fields(claims.Scope),
			Expiration: claims.ExpiresAt.Time,
			UserID:     claims.Subject,
		}, nil
	}
}

// bearerChallenge is the WWW-Authenticate value for a 401. The MCP auth spec
// wants the resource metadata URL on every 401 so the client knows to log in
// again. A token that was sent but rejected (invalid or expired) also gets
// error="invalid_token" (RFC 6750); a request with no token gets none.
func bearerChallenge(publicBaseURL string, tokenRejected bool) string {
	challenge := `Bearer `
	if tokenRejected {
		challenge += `error="invalid_token", `
	}
	return challenge + `resource_metadata="` + publicBaseURL + protectedResPath + `"`
}

// requireValidToken verifies the bearer token on every request and keeps the
// token info in the request context for bridgeTokenInfo.
func requireValidToken(verify verifyFunc, publicBaseURL string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if !strings.HasPrefix(authHeader, "Bearer ") {
			w.Header().Set("WWW-Authenticate", bearerChallenge(publicBaseURL, false))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		rawToken := strings.TrimPrefix(authHeader, "Bearer ")

		info, err := verify(rawToken)
		if err != nil {
			log.Printf("mcp token verification failed: %v", err)
			if errors.Is(err, auth.ErrJWKSUnavailable) {
				// Not a login problem, so no challenge: sending clients to log
				// in again would only add load while the key set is down.
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("WWW-Authenticate", bearerChallenge(publicBaseURL, true))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		// The JWT verifier tolerates a token that expired up to 30 seconds ago
		// (clock-skew leeway), but the SDK checks the expiry again right after
		// this with no tolerance, and its 401 carries no WWW-Authenticate. That
		// is the usual way a client meets a 401 mid-session, and it is exactly
		// when it needs the challenge, so reject an expired token here, with it.
		if !info.Expiration.After(time.Now()) {
			w.Header().Set("WWW-Authenticate", bearerChallenge(publicBaseURL, true))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		ctx := context.WithValue(r.Context(), tokenInfoCtxKey{}, info)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// bridgeTokenInfo hands the already-verified token info to the MCP SDK for
// every request. The SDK then (a) passes the current request's token info to
// tool handlers, so scope checks never use a stale session's token, and (b)
// refuses a session id used by a different user. It does not verify the
// signature again, so requireValidToken owns the 401/503 responses. The SDK
// does re-check the expiry, strictly; requireValidToken rejects an expired
// token first, with the challenge, so that check can only fire for a token
// that expires in the instant between the two, and that 401 has no challenge.
func bridgeTokenInfo(next http.Handler) http.Handler {
	return mcpauth.RequireBearerToken(
		func(_ context.Context, _ string, r *http.Request) (*mcpauth.TokenInfo, error) {
			info, _ := r.Context().Value(tokenInfoCtxKey{}).(*mcpauth.TokenInfo)
			if info == nil {
				return nil, mcpauth.ErrInvalidToken
			}
			return info, nil
		}, nil)(next)
}

// New builds the MCP server and registers every read-only (GET-equivalent)
// tool against the given services.
//
// shutdown is cancelled when the process starts shutting down. A newspaper
// submission in progress then stops retrying and is cut off after
// drainWorkBudget, so it can close its crawler run and answer before
// shutdownGracePeriod runs out.
func New(shutdown context.Context, svcs *service.Services, ingestionSvc *ingestion.IngestionService, opts ...Option) *mcp.Server {
	cfg := options{sessionIdleWindow: defaultSessionIdleWindow, formTimeout: defaultFormTimeout}
	for _, opt := range opts {
		opt(&cfg)
	}

	server := mcp.NewServer(&mcp.Implementation{
		Name:    "marketlens-mcp",
		Version: "v1.0.0",
	}, &mcp.ServerOptions{Instructions: serverInstructions})

	registerLookupTools(server, svcs)
	registerHierarchyTools(server, svcs)
	registerAnalysisTools(server, svcs)
	registerManualUploadTools(server, shutdown, svcs, ingestionSvc, cfg.sessionIdleWindow, newFormPolicy(cfg.formTimeout, cfg.formsDisabled))

	return server
}

const (
	// The header timeout is the shared one, so slow connections cannot tie up
	// the server (Slowloris). There is deliberately no read or write timeout:
	// tool calls such as a newspaper submission run for minutes, and the SDK
	// holds long-lived SSE streams.
	readHeaderTimeout = httpserver.ReadHeaderTimeout
	idleTimeout       = 2 * time.Minute

	// sessionTimeout closes an MCP session that has received no request for
	// this long. The SDK default (zero) never closes one, so abandoned
	// sessions would pile up in memory. A client whose session expired gets
	// 404 on its next request and starts a new session, as the MCP spec
	// requires of clients.
	sessionTimeout = 30 * time.Minute

	// shutdownGracePeriod is how long in-flight requests get to finish after
	// SIGTERM: the shared grace period, kept below the platform's kill
	// deadline. A newspaper submission is held to drainWorkBudget of it, so it
	// cannot outlast the period.
	shutdownGracePeriod = httpserver.ShutdownGracePeriod
)

// StartHTTP serves the given MCP server over Streamable HTTP at addr
// (e.g. ":9090"), authenticating every request against verifier. When ctx is
// cancelled (SIGTERM) it stops accepting connections and gives in-flight
// requests shutdownGracePeriod to finish, so a newspaper submission is not
// cut off half-saved with its crawler run still open.
func StartHTTP(ctx context.Context, server *mcp.Server, verifier *auth.Verifier, meta Metadata, addr string) error {
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{SessionTimeout: sessionTimeout})

	tracker := newSessionTracker()

	mux := http.NewServeMux()
	mux.HandleFunc(protectedResPath, serveProtectedResourceMetadata(meta))
	mux.Handle("/mcp", requireValidToken(newVerifyFunc(verifier), meta.PublicBaseURL, bridgeTokenInfo(tracker.track(handler))))

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
	}
	return httpserver.ServeUntilDone(ctx, srv, ln, shutdownGracePeriod, func(drainCtx context.Context) {
		closeIdleSessions(drainCtx, server, tracker)
	})
}

func wrapIfList(v any) any {
	if v == nil {
		return v
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		return map[string]any{"items": v}
	case reflect.Map, reflect.Struct, reflect.Ptr:
		return v
	default:
		return map[string]any{"value": v}
	}
}

// emptyInput is used for tools that take no parameters at all.
type emptyInput struct{}

// registerNoArgTool registers a tool that takes no input and returns
// whatever the given repository call returns.
func registerNoArgTool[T any](server *mcp.Server, name, description string, fn func(ctx context.Context) (T, error)) {
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: description},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, any, error) {
			out, err := fn(ctx)
			if err != nil {
				return nil, nil, toolError(name, err)
			}
			return nil, wrapIfList(out), nil
		},
	)
}

// idInput is used for tools scoped to a single numeric id (e.g. an
// industry_sector id, a major_group id).
type idInput struct {
	ID uint `json:"id" jsonschema:"the numeric id to look up"`
}

// registerIDTool registers a tool that takes a single "id" parameter.
func registerIDTool[T any](server *mcp.Server, name, description string, fn func(ctx context.Context, id uint) (T, error)) {
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: description},
		func(ctx context.Context, _ *mcp.CallToolRequest, in idInput) (*mcp.CallToolResult, any, error) {
			out, err := fn(ctx, in.ID)
			if err != nil {
				return nil, nil, toolError(name, err)
			}
			return nil, wrapIfList(out), nil
		},
	)
}

// dateRangeInput is used for tools scoped to a from/to date window.
type dateRangeInput struct {
	FromDate string `json:"from_date" jsonschema:"start date, format YYYY-MM-DD. If the user gave no period, use January 1 of the current year and tell them the period you used"`
	ToDate   string `json:"to_date" jsonschema:"end date, format YYYY-MM-DD. If the user gave no period, use today"`
}

// plainGetAll adapts a CRUDService's unified GetAll (limit/offset/date-range
// all optional) to the no-arg shape registerNoArgTool expects, for the MCP
// lookup tools that always want the full, unfiltered list.
func plainGetAll[T any](getAll func(ctx context.Context, limit, offset int, fromDate, toDate *time.Time) ([]T, int64, error)) func(ctx context.Context) ([]T, error) {
	return func(ctx context.Context) ([]T, error) {
		items, _, err := getAll(ctx, 0, 0, nil, nil)
		return items, err
	}
}

func registerLookupTools(server *mcp.Server, svcs *service.Services) {
	// These are reference lists only (no counts). Each description points to
	// the matching get_*_by_level tool for vacancy counts, and uses "e.g."
	// examples rather than full value lists so they don't go stale when the
	// database changes.
	registerNoArgTool(server, "get_experiences",
		"List all experience levels (reference list only, no counts). For vacancy counts by experience level, use get_experience_by_level.",
		plainGetAll(svcs.Experiences.GetAll))

	registerNoArgTool(server, "get_provinces",
		"List all Sri Lankan provinces used for geo-tagging job posts (reference list only, no counts). For vacancy counts by province, use get_province_by_level.",
		plainGetAll(svcs.GeoData.GetAll))

	registerNoArgTool(server, "get_job_types",
		"List all job types, e.g. Full Time or Part Time (reference list only, no counts). For vacancy counts by job type, use get_job_type_by_level.",
		plainGetAll(svcs.JobTypes.GetAll))

	registerNoArgTool(server, "get_employment_sectors",
		"List all employment sectors, e.g. Government or Private (reference list only, no counts). For vacancy counts by employment sector, use get_employment_sector_by_level.",
		plainGetAll(svcs.EmploymentSectors.GetAll))

	registerNoArgTool(server, "get_education_levels",
		"List all education level categories (reference list only, no counts). For vacancy counts by education level, use get_education_by_level.",
		plainGetAll(svcs.EducationLevels.GetAll))

	registerNoArgTool(server, "get_formalities",
		"List all formality categories, i.e. formal vs informal sector (reference list only, no counts). For vacancy counts by formality, use get_formality_by_level.",
		plainGetAll(svcs.Formalities.GetAll))

	registerNoArgTool(server, "get_genders",
		"List all gender categories used in job postings (reference list only, no counts). For vacancy counts by gender, use get_gender_by_level.",
		plainGetAll(svcs.Genders.GetAll))

	registerNoArgTool(server, "get_vocational_educations",
		"List all vocational education (NVQ) levels (reference list only, no counts). For vacancy counts by vocational education level, use get_vocational_education_by_level.",
		plainGetAll(svcs.VocationalEducations.GetAll))
}
