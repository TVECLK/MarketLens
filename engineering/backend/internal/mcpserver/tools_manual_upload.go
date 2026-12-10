package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gorm.io/gorm"

	"marketlens-go-backend/internal/ingestion"
	"marketlens-go-backend/internal/models"
	"marketlens-go-backend/internal/service"
)

const submitNewspaperVacanciesScope = "submit-newspaper-vacancies"

// errMissingUploadScope is returned by both upload tools when the caller's
// token lacks the scope. The text tells the model to end the workflow.
var errMissingUploadScope = fmt.Errorf(
	"missing required scope: %s - this user is not allowed to upload newspaper vacancies. "+
		"Stop and tell the user they do not have permission", submitNewspaperVacanciesScope)

type newspaperJob struct {
	Employer    string `json:"employer" jsonschema:"employer/company name as printed in the ad"`
	JobRole     string `json:"job_role" jsonschema:"job title / role as printed in the ad"`
	Location    string `json:"location" jsonschema:"work location, city or region"`
	Description string `json:"description" jsonschema:"job description: responsibilities, requirements, benefits. MUST start with the newspaper's publication date as 'Posted on YYYY-MM-DD.' (e.g. 'Posted on 2021-03-14.'), read from the date printed on the newspaper (usually the page header). The system uses this date as the job's posting date for analytics. If the date is not visible, ask the user in the chat - never guess and never use today's date unless the issue really is today's"`
}

// maxJobsPerSubmit is how many vacancies one submit call may carry, so a call
// stays well inside the client's tool-call timeout. An image with more ads is
// submitted in several calls of the same session. Jobs beyond it are dropped
// with a warning, not rejected.
const maxJobsPerSubmit = 10

// showBatchReminder is repeated in the results the model reads right before it
// prepares a batch. The instructions already say it, but a reminder in the
// latest tool result is far more likely to be followed than text read once at
// the start of the conversation.
const showBatchReminder = "Before every call to submit_newspaper_vacancies, write the batch you are about to submit " +
	"in your reply as a numbered table (employer, role, location, description) with the source, so the user can read " +
	"it before they approve."

// askFallbackHint tells the model how to ask a question when the client cannot
// show the server's own form. It tries a tappable choice box first and the chat
// last, so the user still gets buttons wherever the client has them.
const askFallbackHint = "Ask it with your client's tappable multiple-choice question tool if you have one " +
	"(for example AskUserQuestion), offering exactly the options named here; if you have no such tool, " +
	"or there are more options than it allows, write the options out in the chat and let the user reply."

var startUploadQuestion = fmt.Sprintf("All job vacancies from this newspaper must be uploaded in a single session. "+
	"They are submitted in batches of at most %d vacancies. Are you ready to proceed?", maxJobsPerSubmit)

// startQuestionInChat is the error that makes the model ask the start question
// itself, because the form cannot be used (reason says why).
func startQuestionInChat(reason string) error {
	return userErrorf("%s. Ask the user: %q with the options Yes and No. %s "+
		"Then call this tool again with user_confirmed=true only after their explicit yes", reason, startUploadQuestion, askFallbackHint)
}

// confirmInChat is the error that makes the model ask for the confirmation
// itself, because the form cannot be used (reason says why). Nothing has been
// saved when it is returned.
func confirmInChat(reason string) error {
	return fmt.Errorf("%s: show the extracted jobs to the user in the chat, then ask "+
		"Save these vacancies? with the options Yes, No and Edit. %s "+
		"Call this tool again with user_confirmed=true only after their explicit yes", reason, askFallbackHint)
}

// defaultSessionIdleWindow is how long a running upload session can go without
// saving a batch before another user may replace it. A session that is idle for
// longer is treated as abandoned, since nothing else ever closes it. It can be
// changed with WithSessionIdleWindow (MCP_SESSION_IDLE_MINUTES).
const defaultSessionIdleWindow = 3 * time.Hour

// Values of startNewspaperUploadOutput.Status.
const (
	startStarted      = "started"
	startResumed      = "resumed"
	startCancelled    = "cancelled"
	startChooseSource = "choose_source"
	startSourceBusy   = "source_busy"
	startNoSources    = "no_sources"
)

type startNewspaperUploadInput struct {
	Source        string `json:"source,omitempty" jsonschema:"name of the manual source (newspaper) the images come from, exactly as listed by this tool. Leave empty on the first call: the user is asked to pick one, or the tool returns the list for you to ask"`
	UserConfirmed bool   `json:"user_confirmed,omitempty" jsonschema:"only needed when the client cannot show the question form (the tool then tells you so): set to true ONLY after you asked the user the question in the chat and they explicitly said yes. Never set this on your own."`
}

type startNewspaperUploadOutput struct {
	Status           string               `json:"status" jsonschema:"started, resumed, cancelled, choose_source, source_busy or no_sources"`
	CrawlerRunID     uint                 `json:"crawler_run_id,omitempty" jsonschema:"the upload session id: pass it to every submit_newspaper_vacancies call and to finish_newspaper_upload"`
	Source           string               `json:"source,omitempty" jsonschema:"the chosen source: use it for every submit and for finish"`
	Sources          []manualSourceOutput `json:"sources,omitempty" jsonschema:"the sources the user can pick from, when status is choose_source"`
	MaxJobsPerSubmit int                  `json:"max_jobs_per_submit,omitempty"`
	Message          string               `json:"message"`
}

type finishNewspaperUploadInput struct {
	CrawlerRunID uint   `json:"crawler_run_id" jsonschema:"the upload session id returned by start_newspaper_upload"`
	Source       string `json:"source" jsonschema:"name of the manual source chosen for this session, exactly as returned by start_newspaper_upload"`
}

type finishNewspaperUploadOutput struct {
	Message             string `json:"message"`
	Source              string `json:"source"`
	CrawlerRunID        uint   `json:"crawler_run_id"`
	ReconciledStaleJobs int64  `json:"reconciled_stale_jobs" jsonschema:"number of earlier open vacancies from this source that were closed because no image in this session contained them"`
	ReconcileNote       string `json:"reconcile_note,omitempty" jsonschema:"set if the session could not be finished: closing the earlier vacancies failed or ran out of time. The saved vacancies stay saved; call finish_newspaper_upload again"`
}

type submitNewspaperVacanciesInput struct {
	CrawlerRunID          uint           `json:"crawler_run_id" jsonschema:"the upload session id returned by start_newspaper_upload"`
	Source                string         `json:"source" jsonschema:"name of the manual source the user picked in start_newspaper_upload, exactly as returned by start_newspaper_upload (e.g. 'Daily News')"`
	Jobs                  []newspaperJob `json:"jobs" jsonschema:"one batch of job vacancies extracted from a newspaper image; at most 10 are processed, the rest are dropped with a warning"`
	MoreJobsFromThisImage bool           `json:"more_jobs_from_this_image,omitempty" jsonschema:"set true when this batch is NOT the last one of the current image (more ads on this image still have to be submitted): the user is then not asked Continue or Finish. Leave it false on the last batch of an image"`
	UserConfirmed         bool           `json:"user_confirmed,omitempty" jsonschema:"only needed when the client cannot show the confirmation form (the tool then tells you so): set to true ONLY after you have shown the jobs and source to the user and they explicitly approved them. Never set this on your own."`
}

// submitDecisionOutput is returned instead of a save result when the user
// answers the confirmation form with No or Edit.
type submitDecisionOutput struct {
	Status  string `json:"status" jsonschema:"cancelled, edits_requested or server_restarting"`
	Edits   string `json:"edits,omitempty" jsonschema:"the changes the user asked for, in their own words"`
	Message string `json:"message"`
}

const (
	confirmYes  = "Yes"
	confirmNo   = "No"
	confirmEdit = "Edit"
)

// clientSupportsElicitation reports whether the connected client can show a
// form to the user. It follows the SDK's own rule in ServerSession.Elicit:
// a client declaring only URL elicitation cannot do forms, while an empty
// elicitation declaration ({}) is legacy and means form support.
func clientSupportsElicitation(req *mcp.CallToolRequest) bool {
	if req == nil || req.Session == nil {
		return false
	}
	ip := req.Session.InitializeParams()
	if ip == nil || ip.Capabilities == nil || ip.Capabilities.Elicitation == nil {
		return false
	}
	caps := ip.Capabilities.Elicitation
	return caps.Form != nil || caps.URL == nil
}

// limitJobs keeps the first maxJobsPerSubmit jobs and reports how many were
// dropped. The order the model sent is kept.
func limitJobs(jobs []newspaperJob) (kept []newspaperJob, ignored int) {
	if len(jobs) <= maxJobsPerSubmit {
		return jobs, 0
	}
	return jobs[:maxJobsPerSubmit], len(jobs) - maxJobsPerSubmit
}

// ignoredWarning is the warning shown when a submission had more than
// maxJobsPerSubmit jobs.
func ignoredWarning(sent, ignored int) string {
	return fmt.Sprintf("%d vacancies were sent but only the first %d are processed; the remaining %d were not included. "+
		"Submit them in the next call before finishing, or earlier vacancies of this source may be closed when the upload is finished.",
		sent, maxJobsPerSubmit, ignored)
}

// confirmationMessage renders the jobs and source for the confirmation form.
// Descriptions are shown in full: the user is approving exactly what will be
// saved, so nothing may be cut off.
func confirmationMessage(source string, jobs []newspaperJob, ignored int) string {
	var b strings.Builder
	if ignored > 0 {
		fmt.Fprintf(&b, "Warning: %s\n\n", ignoredWarning(len(jobs)+ignored, ignored))
	}
	fmt.Fprintf(&b, "Save these %d vacancies from %q?\n\n", len(jobs), source)
	for i, j := range jobs {
		fmt.Fprintf(&b, "%d. %s - %s (%s)\n   %s\n", i+1, j.JobRole, j.Employer, j.Location, strings.TrimSpace(j.Description))
	}
	return b.String()
}

// formSchema builds the object schema of an elicitation form. It has no
// "required" list on purpose. The SDK checks the content a client returns
// against the schema before it reports the action, so a form that was
// cancelled or declined, which carries no content, would come back as an error
// instead of a dismissal. Each caller checks the fields it needs itself when
// the action is "accept", so a missing field can never approve an upload or
// choose a source.
func formSchema(properties map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": properties}
}

// How askForSource ended.
const (
	sourceSelected  = "selected"       // the user chose one of the offered sources
	sourceCancelled = "cancelled"      // the user dismissed the select box
	sourceInChat    = "choose_in_chat" // no usable answer: ask in the chat instead
)

// askForSource shows a select box of the source names and reports how it
// ended. A source is selected only if the user accepted and the value is one of
// names, so a missing or made-up value never selects anything. A dismissed form
// (cancel or decline, which carry no content) is sourceCancelled. If the form
// could not be shown or answered, or it was accepted without a valid choice,
// the result is sourceInChat.
func askForSource(ctx context.Context, session *mcp.ServerSession, names []string) (status, source string) {
	res, err := elicit(ctx, session, &mcp.ElicitParams{
		Message: "Select the newspaper this image came from. " + noMatchingSourceMessage,
		RequestedSchema: formSchema(map[string]any{
			"source": map[string]any{
				"type":  "string",
				"title": "Source",
				"enum":  names,
			},
		}),
	})
	if err != nil {
		return sourceInChat, ""
	}
	if res.Action != "accept" {
		return sourceCancelled, ""
	}
	if chosen, _ := res.Content["source"].(string); slices.Contains(names, chosen) {
		return sourceSelected, chosen
	}
	return sourceInChat, ""
}

// confirmSubmission shows a Yes / No / Edit select form. It returns the
// chosen option (confirmYes, confirmNo or confirmEdit) and, for Edit, the
// edits the user typed in a follow-up form. A declined or dismissed form
// counts as No, so nothing is ever saved without an explicit Yes.
func confirmSubmission(ctx context.Context, session *mcp.ServerSession, source string, jobs []newspaperJob, ignored int) (choice, edits string, err error) {
	res, err := elicit(ctx, session, &mcp.ElicitParams{
		Message: confirmationMessage(source, jobs, ignored),
		RequestedSchema: formSchema(map[string]any{
			"decision": map[string]any{
				"type":  "string",
				"title": "Save these vacancies?",
				"enum":  []string{confirmYes, confirmNo, confirmEdit},
			},
		}),
	})
	if err != nil {
		return "", "", err
	}
	if res.Action != "accept" {
		return confirmNo, "", nil
	}
	picked, _ := res.Content["decision"].(string)
	switch {
	case strings.EqualFold(picked, confirmYes):
		return confirmYes, "", nil
	case strings.EqualFold(picked, confirmEdit):
		// fall through to ask what to change
	default:
		return confirmNo, "", nil
	}

	res, err = elicit(ctx, session, &mcp.ElicitParams{
		Message: "What edits do you want to make to the extracted vacancies?",
		RequestedSchema: formSchema(map[string]any{
			"edits": map[string]any{
				"type":        "string",
				"title":       "Edits",
				"description": "Describe the changes, e.g. 'job 2 location is Kandy; remove job 4'",
			},
		}),
	})
	if errors.Is(err, errFormTimeout) {
		// The user chose Edit but did not answer the follow-up: same as a
		// dismissed edits form, the model asks what to change in the chat.
		return confirmEdit, "", nil
	}
	if err != nil {
		return "", "", err
	}
	if res.Action == "accept" {
		edits, _ = res.Content["edits"].(string)
	}
	return confirmEdit, strings.TrimSpace(edits), nil
}

// statusServerRestarting is returned when shutdown begins while the tool is
// still waiting for the user's confirmation.
const statusServerRestarting = "server_restarting"

// confirmUnlessShuttingDown asks the user to confirm, like confirmSubmission,
// but stops waiting as soon as shutdown begins and reports shuttingDown. The
// user's answer comes back to the server as a separate request, and shutdown
// closes the listener before it can arrive, so waiting on would only use up
// the grace period. Nothing has been saved at this point, so the caller can
// tell the client to retry. If the user answered first, the answer is
// returned as usual.
func confirmUnlessShuttingDown(ctx, shutdown context.Context, session *mcp.ServerSession, source string, jobs []newspaperJob, ignored int) (choice, edits string, shuttingDown bool, err error) {
	confirmCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(shutdown, cancel)
	defer stop()

	choice, edits, err = confirmSubmission(confirmCtx, session, source, jobs, ignored)
	if err != nil && shutdown.Err() != nil && ctx.Err() == nil {
		return "", "", true, nil
	}
	return choice, edits, false, err
}

type manualSourceOutput struct {
	ID   uint   `json:"id"`
	Name string `json:"name"`
}

const noMatchingSourceMessage = "If there is no matching source, you should add a source from the dashboard and then try again."

type failedVacancyOutput struct {
	JobRole  string `json:"job_role"`
	Employer string `json:"employer"`
	Error    string `json:"error"`
}

// Values of submitNewspaperVacanciesOutput.NextStep.
const (
	nextStepContinue = "continue"        // the user chose to submit more
	nextStepFinished = "finished"        // the user chose to finish and the session is closed
	nextStepAskUser  = "ask_user"        // no answer was collected: ask the user in the chat
	nextStepResubmit = "resubmit_failed" // some jobs were not saved: fix and submit them again
)

type submitNewspaperVacanciesOutput struct {
	Message      string                       `json:"message"`
	Source       string                       `json:"source"`
	CrawlerRunID uint                         `json:"crawler_run_id"`
	Submitted    int                          `json:"submitted" jsonschema:"number of jobs sent for processing, including any that failed; jobs dropped for the 10-job limit are not counted"`
	SavedCount   int                          `json:"saved_count" jsonschema:"number of jobs that did not fail: saved, or matched an existing duplicate"`
	FailedCount  int                          `json:"failed_count"`
	Failed       []failedVacancyOutput        `json:"failed,omitempty"`
	Warning      string                       `json:"warning,omitempty" jsonschema:"set if more than 10 jobs were sent: the rest were dropped; submit those dropped jobs in the next call"`
	IgnoredCount int                          `json:"ignored_count,omitempty" jsonschema:"number of jobs dropped because only the first 10 are processed"`
	Interrupted  bool                         `json:"interrupted,omitempty" jsonschema:"true if the upload was stopped before it finished; the jobs under 'failed' were not all rejected, some were never processed. Submit this batch's jobs again"`
	NextStep     string                       `json:"next_step" jsonschema:"continue, finished, ask_user or resubmit_failed"`
	Finish       *finishNewspaperUploadOutput `json:"finish,omitempty" jsonschema:"set when the user chose Finish: the result of closing the session"`
	FinishError  string                       `json:"finish_error,omitempty" jsonschema:"set if the user chose Finish but the session could not be finished; call finish_newspaper_upload"`
}

// hasScope reports whether the token on the current request carries scope.
// It reads the request's own token info, not the context: the context of a
// tool call comes from the session's first request, so its scopes can be stale.
func hasScope(req *mcp.CallToolRequest, scope string) bool {
	if req == nil {
		return false
	}
	extra := req.GetExtra()
	if extra == nil || extra.TokenInfo == nil {
		return false
	}
	return slices.Contains(extra.TokenInfo.Scopes, scope)
}

const (
	// manualUploadMaxRetries is how many times jobs that failed transiently
	// are re-submitted after the first attempt before they are given up on.
	manualUploadMaxRetries = 3
	// manualUploadRetryBaseDelay is the wait before the first retry; each
	// later retry doubles it (5s, 10s, 20s), long enough for typical LLM
	// rate-limit windows to clear.
	manualUploadRetryBaseDelay = 5 * time.Second
	// manualUploadRetryJitter spreads each wait by +/-20% so retries do not
	// land in lockstep.
	manualUploadRetryJitter = 0.2
)

// retryDelay is the exponential backoff wait before the given retry attempt
// (1-based), with jitter.
func retryDelay(attempt int) time.Duration {
	d := manualUploadRetryBaseDelay << (attempt - 1)
	jitter := 1 + manualUploadRetryJitter*(2*rand.Float64()-1)
	return time.Duration(float64(d) * jitter)
}

// batchProcessor is the part of the ingestion service processWithRetry uses.
type batchProcessor interface {
	ProcessBatch(ctx context.Context, jobs []ingestion.RawJobInput) []ingestion.FailedJob
}

// processWithRetry runs the batch, then re-runs only the jobs that failed
// with a transient (503) error, up to manualUploadMaxRetries times, waiting
// delay(attempt) before each. Permanent failures (4xx: bad input,
// unextractable job) are never retried. Whatever still fails afterwards is
// returned for reporting.
//
// interrupted is true when it gave up on retries early: because shutdown has
// begun, before or during a backoff wait (a retry could not finish in the
// grace period, so none is started), or because ctx ended. The failures it
// returns were not retried.
func processWithRetry(ctx, shutdown context.Context, svc batchProcessor, jobs []ingestion.RawJobInput, delay func(attempt int) time.Duration) (failures []ingestion.FailedJob, interrupted bool) {
	failures = svc.ProcessBatch(ctx, jobs)
	byID := make(map[string]ingestion.RawJobInput, len(jobs))
	for _, j := range jobs {
		byID[j.JobID] = j
	}

	for attempt := 1; attempt <= manualUploadMaxRetries; attempt++ {
		var retry []ingestion.RawJobInput
		var permanent []ingestion.FailedJob
		for _, f := range failures {
			if f.StatusCode == http.StatusServiceUnavailable {
				retry = append(retry, byID[f.JobID])
			} else {
				permanent = append(permanent, f)
			}
		}
		if len(retry) == 0 {
			return failures, false
		}
		if shutdown.Err() != nil {
			return failures, true
		}

		// Wait out the backoff, but give up the moment shutdown begins or the
		// work context ends: a wait that outlives either would only start a
		// retry that cannot finish in the grace period.
		timer := time.NewTimer(delay(attempt))
		select {
		case <-ctx.Done():
			timer.Stop()
			return failures, true
		case <-shutdown.Done():
			timer.Stop()
			return failures, true
		case <-timer.C:
		}
		// select picks at random when several cases are ready, so a timer that
		// fired together with a shutdown or cancellation can be the one chosen.
		if shutdown.Err() != nil || ctx.Err() != nil {
			return failures, true
		}

		log.Printf("retrying %d transiently failed manual job(s), attempt %d/%d", len(retry), attempt, manualUploadMaxRetries)
		failures = append(permanent, svc.ProcessBatch(ctx, retry)...)
	}
	return failures, false
}

// publicFailureMessage is what the client sees for a vacancy that was not
// saved. The ingestion error is not passed on: apart from the 400 messages
// ingestion writes itself ("job has no usable text content"), it wraps
// database, LLM and classification errors, which carry table and column names
// and other internals. The text starts with "rejected:" or "not saved:" so the
// two causes can still be told apart: a rejected vacancy will fail again until
// it is corrected, one that was not saved because of a temporary error can
// simply be submitted again. The real error is logged by logFailedJobs.
func publicFailureMessage(f ingestion.FailedJob) string {
	switch f.StatusCode {
	case http.StatusBadRequest:
		return f.Error
	case http.StatusUnprocessableEntity:
		return "rejected: this vacancy could not be processed, so it was not saved; correct it before submitting it again"
	case http.StatusServiceUnavailable:
		return "not saved: a temporary error stopped this vacancy being processed; it can be submitted again"
	default:
		return "not saved: this vacancy could not be processed"
	}
}

// logFailedJobs records the real ingestion error of every vacancy that was not
// saved. The client only sees publicFailureMessage, so this is the one place
// the cause of a failed vacancy can be found.
func logFailedJobs(runID uint, failures []ingestion.FailedJob) {
	for _, f := range failures {
		log.Printf("manual upload run %d: job %s not saved (status %d): %s", runID, f.JobID, f.StatusCode, f.Error)
	}
}

// newSubmitOutput builds the result of a submission from what processing
// returned. interrupted means the upload was stopped before it finished, so
// the jobs under 'failed' were not all rejected: some were never processed.
func newSubmitOutput(source string, submitted int, failures []ingestion.FailedJob, jobsByID map[string]newspaperJob, interrupted bool) submitNewspaperVacanciesOutput {
	out := submitNewspaperVacanciesOutput{
		Message:     "Vacancies processed. 'saved_count' jobs were saved or matched an existing duplicate; the jobs listed under 'failed' were not saved.",
		Source:      source,
		Submitted:   submitted,
		SavedCount:  submitted - len(failures),
		FailedCount: len(failures),
		Interrupted: interrupted,
	}
	if interrupted {
		out.Message = "The upload was stopped before it finished (the server is shutting down or the connection was lost). " +
			"'saved_count' jobs were saved or matched an existing duplicate. The jobs listed under 'failed' were not saved: " +
			"some were rejected, and others did not finish because the upload was stopped; each entry's 'error' says which. " +
			"Submit this batch's jobs again: jobs already saved are recognised as duplicates, so nothing is saved twice, " +
			"and a rejected job will fail again unless it is corrected first. Nothing earlier was closed, so submitting only the failed jobs is also fine."
	}
	for _, f := range failures {
		j := jobsByID[f.JobID]
		out.Failed = append(out.Failed, failedVacancyOutput{JobRole: j.JobRole, Employer: j.Employer, Error: publicFailureMessage(f)})
	}
	return out
}

// uploadInterrupted reports whether some jobs were not processed: retries were
// given up (retryGaveUp), or the work context ended while at least one job had
// failed. A work context that ended after every job had already succeeded is
// not an interruption: the vacancies are saved, and calling that a failed
// submission would make the client replay a list that was fully ingested.
func uploadInterrupted(retryGaveUp, workCtxEnded bool, failures int) bool {
	return retryGaveUp || (workCtxEnded && failures > 0)
}

// reconcileFailedNote is the reconcile_note when closing the earlier
// vacancies failed. workCtxEnded says the cause was the budget running out (or
// the connection being lost) and not a database error. Either way the session
// stays open, so calling finish_newspaper_upload again completes it.
func reconcileFailedNote(workCtxEnded bool) string {
	note := "vacancies were saved, but closing stale vacancies failed"
	if workCtxEnded {
		note += " because the server ran out of time or the connection was lost"
	}
	return note + "; call finish_newspaper_upload again to finish closing them"
}

// Crawler run statuses used by the upload session.
const (
	runStatusRunning   = "RUNNING"
	runStatusCompleted = "COMPLETED"
	runStatusFailed    = "FAILED"
)

// userFacingError is an error whose message is written for the model and the
// user, so toolErrorUnlessUser passes it on unchanged.
type userFacingError struct{ msg string }

func (e userFacingError) Error() string { return e.msg }

func userErrorf(format string, args ...any) error {
	return userFacingError{msg: fmt.Sprintf(format, args...)}
}

// toolErrorUnlessUser is toolError for helpers that mix user-facing errors
// (userErrorf) with internal ones: only the internal ones are hidden.
func toolErrorUnlessUser(publicMessage string, err error) error {
	var u userFacingError
	if errors.As(err, &u) {
		return err
	}
	return toolError(publicMessage, err)
}

// finishErrorText is the text of an error from finishing a session, safe to put
// in a tool result: a user-facing error keeps its guidance, and anything else
// (a database error, say) becomes a generic internal error and is logged, so
// table names and driver messages never reach the client.
func finishErrorText(err error) string {
	return toolErrorUnlessUser("finish_newspaper_upload", err).Error()
}

// callerID is the token subject of the user making the request. It owns the
// upload sessions the user starts, and only that user may submit to or finish
// them.
func callerID(req *mcp.CallToolRequest) (string, error) {
	if req != nil {
		if extra := req.GetExtra(); extra != nil && extra.TokenInfo != nil && extra.TokenInfo.UserID != "" {
			return extra.TokenInfo.UserID, nil
		}
	}
	return "", userErrorf("cannot tell who is calling: the access token has no user. Sign in again and retry")
}

// validateSession loads the upload session and checks it belongs to this call:
// it is a newspaper upload session (not a web crawler run), it is owned by the
// caller, and it is for the source named in the call. Run ids are sequential,
// so without these checks anyone could submit to or finish another user's
// session, or finish a session against the wrong source and close that
// source's vacancies. The session may be in any status; see ensureRunning.
func validateSession(ctx context.Context, svcs *service.Services, crawlerRunID uint, source models.Source, userID string) (models.CrawlerRun, error) {
	if crawlerRunID == 0 {
		return models.CrawlerRun{}, userErrorf("crawler_run_id is required - call start_newspaper_upload and use the crawler_run_id it returns")
	}
	run, err := svcs.CrawlerRuns.GetUploadSession(ctx, crawlerRunID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return models.CrawlerRun{}, userErrorf("upload session %d does not exist - call start_newspaper_upload to start a new one", crawlerRunID)
	}
	if err != nil {
		return models.CrawlerRun{}, err
	}
	if run.Kind != models.CrawlerRunKindManualUpload {
		return models.CrawlerRun{}, userErrorf("%d is not an upload session - use the crawler_run_id returned by start_newspaper_upload", crawlerRunID)
	}
	if run.CreatedBy != userID {
		return models.CrawlerRun{}, userErrorf("upload session %d belongs to another user", crawlerRunID)
	}
	if run.SourceID == nil || *run.SourceID != source.ID {
		return models.CrawlerRun{}, userErrorf("upload session %d is for a different source than %q - use the source returned by start_newspaper_upload", crawlerRunID, source.Name)
	}
	return run, nil
}

// sessionEndedError is the error for a session that is no longer running. A new
// session does not inherit the old one's batches, so everything has to be sent
// again: only jobs submitted in the new session stay open when it finishes.
func sessionEndedError(run models.CrawlerRun) error {
	return userErrorf("upload session %d has ended (status %s), for example because it was idle too long and another user started a session "+
		"for the source - call start_newspaper_upload to start a new one and submit ALL earlier batches of this upload again, not only the remaining ones: "+
		"only jobs submitted in the new session stay open when it is finished. Jobs already saved are recognised as duplicates, so nothing is saved twice",
		run.ID, run.Status)
}

// ensureRunning is validateSession plus the requirement that the session is
// still running.
func ensureRunning(run models.CrawlerRun) error {
	if run.Status != runStatusRunning {
		return sessionEndedError(run)
	}
	return nil
}

// manualSource looks a source up by name and checks it can take manual uploads.
func manualSource(ctx context.Context, svcs *service.Services, name string) (models.Source, error) {
	sourceName := strings.TrimSpace(name)
	if sourceName == "" {
		return models.Source{}, userErrorf("source is required - call start_newspaper_upload and use the source it returns")
	}
	source, err := svcs.Sources.GetSourceByName(ctx, sourceName)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return models.Source{}, userErrorf("source %q is not registered - call start_newspaper_upload and use the source it returns. %s", sourceName, noMatchingSourceMessage)
	}
	if err != nil {
		return models.Source{}, err
	}
	if source.Type != models.SourceTypeManual {
		return models.Source{}, userErrorf("source %q is not a manual source - call start_newspaper_upload and use the source it returns. %s", sourceName, noMatchingSourceMessage)
	}
	if !source.IsActive {
		return models.Source{}, userErrorf("source %q is disabled", sourceName)
	}
	return source, nil
}

// askYesNo shows a Yes / No form. Only an accepted Yes is true: a No, a
// declined form or a dismissed one are all false.
func askYesNo(ctx context.Context, session *mcp.ServerSession, message, title string) (bool, error) {
	res, err := elicit(ctx, session, &mcp.ElicitParams{
		Message: message,
		RequestedSchema: formSchema(map[string]any{
			"decision": map[string]any{
				"type":  "string",
				"title": title,
				"enum":  []string{confirmYes, confirmNo},
			},
		}),
	})
	if err != nil {
		return false, err
	}
	if res.Action != "accept" {
		return false, nil
	}
	picked, _ := res.Content["decision"].(string)
	return strings.EqualFold(picked, confirmYes), nil
}

const (
	choiceContinue = "Continue"
	choiceFinish   = "Finish"
)

// askContinueOrFinish asks whether to upload another image or finish the
// session. It returns nextStepAskUser if the form could not be shown, was
// dismissed, or was answered with something else: nothing is ever finished
// without an explicit Finish.
func askContinueOrFinish(ctx context.Context, session *mcp.ServerSession, saved int) string {
	res, err := elicit(ctx, session, &mcp.ElicitParams{
		Message: fmt.Sprintf("Saved %d vacancies. Submit more, or finish this upload? "+
			"Finishing closes earlier vacancies of this source that were not in any image of this session.", saved),
		RequestedSchema: formSchema(map[string]any{
			"decision": map[string]any{
				"type":  "string",
				"title": "What next?",
				"enum":  []string{choiceContinue, choiceFinish},
			},
		}),
	})
	if err != nil || res.Action != "accept" {
		return nextStepAskUser
	}
	picked, _ := res.Content["decision"].(string)
	switch {
	case strings.EqualFold(picked, choiceContinue):
		return nextStepContinue
	case strings.EqualFold(picked, choiceFinish):
		return nextStepFinished
	}
	return nextStepAskUser
}

// jobsStillToSubmit reports whether more jobs of the current image remain to be
// submitted: the model said so, or this batch had more jobs than the limit and
// the extra ones were dropped. Finish must not be offered then, because
// finishing would close earlier vacancies that match the dropped jobs and the
// ended session could no longer take them.
func jobsStillToSubmit(moreFromImage bool, ignored int) bool {
	return moreFromImage || ignored > 0
}

// nextStepAfterSave decides what follows a successful save. When more ads of the
// same image are still to be submitted there is nothing to ask: the next step is
// to continue. Otherwise the user is asked Continue or Finish, and if the client
// cannot show the form the model asks in the chat.
func nextStepAfterSave(ctx context.Context, req *mcp.CallToolRequest, moreFromImage bool, saved int) string {
	if moreFromImage {
		return nextStepContinue
	}
	if !formPolicyFrom(ctx).usable(req) {
		return nextStepAskUser
	}
	return askContinueOrFinish(ctx, req.Session, saved)
}

// finishSession ends an upload session: it closes the earlier open vacancies
// of the source that no batch of the session contained, then marks the run
// COMPLETED. If closing fails the run stays RUNNING so finishing can be
// repeated; a session already COMPLETED is reported as finished. The session
// must belong to the caller and to the source.
func finishSession(ctx context.Context, budget *drainBudget, svcs *service.Services, crawlerRunID uint, source models.Source, userID string) (finishNewspaperUploadOutput, error) {
	out := finishNewspaperUploadOutput{Source: source.Name, CrawlerRunID: crawlerRunID}

	run, err := validateSession(ctx, svcs, crawlerRunID, source, userID)
	if err != nil {
		return out, err
	}
	switch run.Status {
	case runStatusCompleted:
		out.Message = "This upload session was already finished."
		return out, nil
	case runStatusRunning:
	default:
		return out, sessionEndedError(run)
	}

	// Closing runs under the work context, so a database lock cannot keep it
	// going past the cutoff and use up the time reserved to answer. Closing the
	// vacancies and marking the session COMPLETED is one transaction that
	// re-checks the session is still running: if it was replaced since the check
	// above, nothing is closed.
	workCtx, cancelWork := budget.withCutoff(ctx)
	defer cancelWork()

	closed, err := svcs.CrawlerRuns.FinishUploadSession(workCtx, crawlerRunID)
	var notRunning *service.UploadSessionNotRunningError
	if errors.As(err, &notRunning) {
		if notRunning.Status == runStatusCompleted {
			out.Message = "This upload session was already finished."
			return out, nil
		}
		return out, sessionEndedError(models.CrawlerRun{ID: crawlerRunID, Status: notRunning.Status})
	}
	if err != nil {
		log.Printf("finishing manual run %d failed: %v", crawlerRunID, err)
		out.Message = "The vacancies are saved, but the upload could not be finished."
		out.ReconcileNote = reconcileFailedNote(workCtx.Err() != nil)
		return out, nil
	}
	out.ReconciledStaleJobs = closed
	out.Message = fmt.Sprintf("Upload finished. %d earlier vacancies of this source that were not in this session were closed.", closed)
	return out, nil
}

// busyMessage is what the model is told when a start is refused as busy. With a
// known last-activity time the session belongs to another user. Without one
// (two starts collided and the winner could not be identified) it is not known
// whose session it is, so the message does not blame anyone.
func busyMessage(sourceName string, busy *service.UploadSessionBusyError) string {
	if busy.LastActivityAt.IsZero() {
		return fmt.Sprintf("An upload session for %q is already in progress, or was started at this very moment. Nothing was started. "+
			"Tell the user, wait a moment and call start_newspaper_upload again; if this keeps happening, ask who else is uploading for this source.", sourceName)
	}
	return fmt.Sprintf("Another user has an upload session for %q in progress (last used %d minutes ago). Nothing was started, so their session is not affected. "+
		"Tell the user, and suggest asking them to finish it, or trying again later: a session that stays idle is replaced.",
		sourceName, int(time.Since(busy.LastActivityAt).Minutes()))
}

// startUpload runs the start of an upload session: the Yes / No question, the
// source, and creating, resuming or refusing the session. The database allows
// one running session per source, and starting one never ends any other run, so
// sessions for other sources and web crawler runs are not affected.
func startUpload(ctx context.Context, session *mcp.ServerSession, canAsk bool, svcs *service.Services, in startNewspaperUploadInput, userID string, idle time.Duration) (startNewspaperUploadOutput, error) {
	if canAsk {
		ready, err := askYesNo(ctx, session, startUploadQuestion, "Ready to proceed?")
		if errors.Is(err, errFormTimeout) {
			return startNewspaperUploadOutput{}, startQuestionInChat("the question form was not answered in time")
		}
		if err != nil {
			return startNewspaperUploadOutput{}, fmt.Errorf("could not get the user's answer, nothing was started: %w", err)
		}
		if !ready {
			return startNewspaperUploadOutput{Status: startCancelled, Message: "The user chose No. Nothing was started."}, nil
		}
	} else if !in.UserConfirmed {
		return startNewspaperUploadOutput{}, startQuestionInChat("this client cannot show a question form")
	}

	source, out, done, err := chooseStartSource(ctx, session, canAsk, svcs, in.Source)
	if err != nil || done {
		return out, err
	}

	run, resumed, err := svcs.CrawlerRuns.CreateManualUploadSession(ctx, source.ID, userID, idle)
	var busy *service.UploadSessionBusyError
	if errors.As(err, &busy) {
		return startNewspaperUploadOutput{
			Status:  startSourceBusy,
			Source:  source.Name,
			Message: busyMessage(source.Name, busy),
		}, nil
	}
	if err != nil {
		return startNewspaperUploadOutput{}, err
	}

	if resumed {
		return startNewspaperUploadOutput{
			Status:           startResumed,
			CrawlerRunID:     run.ID,
			Source:           source.Name,
			MaxJobsPerSubmit: maxJobsPerSubmit,
			Message: "You already had an upload session for " + source.Name + ", so it was resumed. Batches saved in it earlier are kept. " +
				"If you are not sure which batches were already submitted, submit them again: duplicates are recognised, so nothing is saved twice. " +
				"Submit with this crawler_run_id and source, one batch per call. " + showBatchReminder,
		}, nil
	}
	return startNewspaperUploadOutput{
		Status:           startStarted,
		CrawlerRunID:     run.ID,
		Source:           source.Name,
		MaxJobsPerSubmit: maxJobsPerSubmit,
		Message: "Upload session started for " + source.Name + ". Ask the user to upload the first image if they have not already. " +
			"Read its ads in batches of at most 10, then call submit_newspaper_vacancies with this crawler_run_id and source " +
			"for each batch, one batch per call. " + showBatchReminder,
	}, nil
}

// chooseStartSource finds the source for a new session. done is true when the
// result is already final (no sources, cancelled, or the list to ask the user).
func chooseStartSource(ctx context.Context, session *mcp.ServerSession, canAsk bool, svcs *service.Services, requested string) (source models.Source, out startNewspaperUploadOutput, done bool, err error) {
	if strings.TrimSpace(requested) != "" {
		source, err = manualSource(ctx, svcs, requested)
		return source, out, false, err
	}

	active := true
	sources, err := svcs.Sources.ListSources(ctx, string(models.SourceTypeManual), &active)
	if err != nil {
		return source, out, true, err
	}
	if len(sources) == 0 {
		return source, startNewspaperUploadOutput{
			Status:  startNoSources,
			Message: "There are no active manual sources. Add a source from the dashboard and then try again.",
		}, true, nil
	}
	names := make([]string, len(sources))
	list := make([]manualSourceOutput, len(sources))
	for i, s := range sources {
		names[i] = s.Name
		list[i] = manualSourceOutput{ID: s.ID, Name: s.Name}
	}

	if canAsk {
		switch status, chosen := askForSource(ctx, session, names); status {
		case sourceSelected:
			for _, s := range sources {
				if s.Name == chosen {
					return s, out, false, nil
				}
			}
		case sourceCancelled:
			return source, startNewspaperUploadOutput{
				Status:  startCancelled,
				Message: "The user did not select a source, so nothing was started. " + noMatchingSourceMessage,
			}, true, nil
		}
		// The form failed, or was accepted without a valid choice: fall through
		// to the chat list.
	}
	return source, startNewspaperUploadOutput{
		Status:  startChooseSource,
		Sources: list,
		Message: "Ask the user to pick one of these sources. " + askFallbackHint + " Then call this tool again with 'source' set. " + noMatchingSourceMessage,
	}, true, nil
}

// errorIfSessionEnded returns the session-ended error when some jobs of a batch
// failed and the session is no longer running, which is what happens to a batch
// still being processed when its idle session is replaced: its writes are
// refused. It returns nil when nothing failed, when the session is still
// running, or when the session cannot be read (the failures are then reported
// as they are).
func errorIfSessionEnded(ctx context.Context, svcs *service.Services, runID uint, failures int) error {
	if failures == 0 {
		return nil
	}
	run, err := svcs.CrawlerRuns.GetUploadSession(ctx, runID)
	if err != nil || run.Status == runStatusRunning {
		return nil
	}
	return sessionEndedError(run)
}

// buildRawJobs turns one batch into ingestion input. Every job carries the
// validated source's id as well as its name, so the job is saved under that
// source even if the name is reassigned meanwhile. Several images share one
// run, so job ids carry a per-submission part; they only label jobs in failure
// reports and are not stored.
func buildRawJobs(runID uint, batch int64, source models.Source, jobs []newspaperJob) ([]ingestion.RawJobInput, map[string]newspaperJob) {
	rawJobs := make([]ingestion.RawJobInput, len(jobs))
	jobsByID := make(map[string]newspaperJob, len(jobs))
	for i, j := range jobs {
		id := fmt.Sprintf("manual-%d-%d-%d", runID, batch, i)
		rawJobs[i] = ingestion.RawJobInput{
			JobID:        id,
			Employer:     j.Employer,
			JobRole:      j.JobRole,
			Location:     j.Location,
			Description:  j.Description,
			CrawlerRunID: runID,
			Source:       source.Name,
			SourceID:     source.ID,
		}
		jobsByID[id] = j
	}
	return rawJobs, jobsByID
}

// registerManualUploadTools registers the newspaper upload tools. shutdown is
// cancelled when the process starts shutting down; a submission in progress
// then stops retrying, and all ingestion is cut off drainWorkBudget after
// shutdown began, however late each submission started.
func registerManualUploadTools(server *mcp.Server, shutdown context.Context, svcs *service.Services, ingestionSvc *ingestion.IngestionService, sessionIdleWindow time.Duration, forms *formPolicy) {
	budget := newDrainBudget(shutdown, drainWorkBudget)

	mcp.AddTool(server, &mcp.Tool{
		Name: "start_newspaper_upload",
		Description: "Start a newspaper upload session. Call this FIRST, before any other upload tool. " +
			"It asks the user whether they are ready to upload all job vacancies of the newspaper in one session, " +
			"in batches of at most 10 (Yes / No form), then lets the user pick which newspaper (source) the images " +
			"came from, and starts the session. Results by 'status': 'cancelled' - the user chose No or closed the source " +
			"box: stop, nothing was created. 'started' - it returns 'crawler_run_id', the session id, and 'source': pass " +
			"both to every submit_newspaper_vacancies call and to finish_newspaper_upload. 'resumed' - the user already had " +
			"a session for this source and it continues: batches saved in it earlier are kept, and if unsure which were " +
			"submitted, submit them again (duplicates are recognised). 'choose_source' - the client " +
			"cannot show the source box: ask the user to pick one of the returned 'sources' (" + askFallbackHint + "), " +
			"then call this tool again with 'source' set (and user_confirmed=true if the Yes / No question was also " +
			"asked in chat). Never invent a source name. 'source_busy' - another user has an upload session for this source " +
			"in progress: tell the user, do not retry, and suggest they ask the other person to finish it or try again later " +
			"(a session that stays idle is replaced). " +
			"'no_sources' - tell the user to add a source from the dashboard and try again. If the client cannot show " +
			"the Yes / No form, this tool says so: ask the user the question (" + askFallbackHint + ") and call it " +
			"again with user_confirmed=true only after their explicit yes. If it fails with a missing-scope error, " +
			"the user may not upload newspaper vacancies: stop and tell them.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in startNewspaperUploadInput) (*mcp.CallToolResult, any, error) {
		if !hasScope(req, submitNewspaperVacanciesScope) {
			return nil, nil, errMissingUploadScope
		}
		userID, err := callerID(req)
		if err != nil {
			return nil, nil, err
		}
		ctx = withFormPolicy(ctx, forms)
		logFormSupport(req, forms)
		out, err := startUpload(ctx, req.Session, forms.usable(req), svcs, in, userID, sessionIdleWindow)
		if err != nil {
			return nil, nil, toolErrorUnlessUser("start_newspaper_upload", err)
		}
		return nil, out, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name: "submit_newspaper_vacancies",
		Description: "Submit one batch of job vacancies from a newspaper image, as part of an upload session started with " +
			"start_newspaper_upload, for deduplication, classification, and storage in the labour market database. " +
			"This tool does not read images itself - before calling it, read the uploaded newspaper image yourself and " +
			"extract each job's employer, role, location, and description.\n\n" +
			"Workflow: an image usually has more than 10 ads, so work through it in batches of at most 10: (1) extract the " +
			"next batch of jobs, (2) ALWAYS write the batch and the session's source in your reply as a numbered table " +
			"(employer, role, location, description) before you call this tool, so the user can read it before approving, " +
			"(3) call this tool with the session's crawler_run_id and source, one batch per call, then repeat for the next batch until " +
			"every ad on the image has been submitted. Set more_jobs_from_this_image=true on every batch except the last one " +
			"of the image, so the user is only asked Continue or Finish once per image. It shows the user a Yes / No / Edit form and saves only on Yes. At most " +
			"10 jobs are processed per call: extra jobs are dropped and the result has a 'warning' and 'ignored_count' - " +
			"submit the dropped jobs in the next call.\n\n" +
			"Results: status 'cancelled' means the user chose No - stop, nothing was saved. Status " +
			"'edits_requested' means the user chose Edit - apply their 'edits' to the jobs (if 'edits' " +
			"is empty, unclear or doesn't match any job, ask the user in chat what they meant instead of " +
			"guessing), show the updated jobs in the chat, then " +
			"call this tool again with the updated jobs so they confirm again. Status 'server_restarting' " +
			"means the server began shutting down before the user answered: nothing was saved, so tell " +
			"the user and call this tool again with the same jobs after a short wait. On success (the user " +
			"chose Yes) the result has no status; it has 'submitted' (jobs sent), 'saved_count', 'failed_count', 'failed' " +
			"and 'next_step' - tell the user how many were saved (saved_count, which includes jobs that matched an existing " +
			"duplicate) and list any that failed. This tool never closes earlier vacancies by itself; that happens only when the " +
			"session is finished. After saving it asks the user Continue or Finish, and 'next_step' says what to do: " +
			"'continue' - the user chose Continue: submit the next batch of the image, or ask for the next image when this one is done, " +
			"using the same crawler_run_id and source; " +
			"'finished' - the user chose Finish, the session is closed and 'finish.reconciled_stale_jobs' is how many earlier " +
			"vacancies of the source were closed (if above 0, tell the user; if 'finish.reconcile_note' is set, tell the user " +
			"what it says); 'ask_user' - the form could not be answered: ask the user whether to submit more or finish, " +
			"with the options Continue and Finish (" + askFallbackHint + ") and to finish call finish_newspaper_upload; 'resubmit_failed' - some jobs were not saved: tell the " +
			"user, and call this tool again with those jobs corrected (nothing earlier was closed, so resubmitting only the " +
			"failed jobs is fine). If 'interrupted' is true the upload was stopped before it finished: tell the user, and call " +
			"this tool again with this batch's jobs (jobs already saved are recognised as duplicates, so nothing is saved twice). " +
			"If it fails because the session has ended, tell the user, start a new session with start_newspaper_upload and submit ALL " +
			"earlier batches of this upload again, not only the remaining ones: only jobs submitted in the new session stay open " +
			"when it is finished (jobs already saved are recognised as duplicates). Only the user who started a session can submit to it.\n\n" +
			"If the client cannot show the form, this tool says so: then show the batch in the chat, ask the user " +
			"Yes / No / Edit (" + askFallbackHint + ") and call it again with user_confirmed=true only after their explicit yes.\n\n" +
			"IMPORTANT: never invent a source name - use the source returned by start_newspaper_upload.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in submitNewspaperVacanciesInput) (*mcp.CallToolResult, any, error) {
		// Checked first so the user is never asked to confirm a submission
		// that cannot be processed.
		if ingestionSvc == nil {
			return nil, nil, fmt.Errorf("newspaper vacancy submission is unavailable: the LLM is not configured on the MCP server.")
		}
		ctx = withFormPolicy(ctx, forms)

		if len(in.Jobs) == 0 {
			return nil, nil, fmt.Errorf("jobs list must not be empty - extract at least one job from the image first")
		}

		if !hasScope(req, submitNewspaperVacanciesScope) {
			return nil, nil, errMissingUploadScope
		}

		source, err := manualSource(ctx, svcs, in.Source)
		if err != nil {
			return nil, nil, toolErrorUnlessUser("submit_newspaper_vacancies", err)
		}
		userID, err := callerID(req)
		if err != nil {
			return nil, nil, err
		}
		run, err := validateSession(ctx, svcs, in.CrawlerRunID, source, userID)
		if err == nil {
			err = ensureRunning(run)
		}
		if err != nil {
			return nil, nil, toolErrorUnlessUser("submit_newspaper_vacancies", err)
		}
		// The user may take a while to review the batch, and ingestion may take
		// minutes: keep the session from looking idle in the meantime.
		if err := svcs.CrawlerRuns.TouchSessionActivity(ctx, run.ID); err != nil {
			return nil, nil, toolError("submit_newspaper_vacancies", err)
		}

		// Only the first maxJobsPerSubmit jobs are processed; the rest are dropped
		// with a warning, not rejected.
		jobs, ignored := limitJobs(in.Jobs)
		warning := ""
		if ignored > 0 {
			warning = ignoredWarning(len(in.Jobs), ignored)
		}

		// Confirm only after the cheap checks above, so the user is never asked
		// to approve a submission that would be rejected anyway.
		if forms.usable(req) {
			choice, edits, shuttingDown, err := confirmUnlessShuttingDown(ctx, shutdown, req.Session, source.Name, jobs, ignored)
			if errors.Is(err, errFormTimeout) {
				return nil, nil, confirmInChat("the confirmation form was not answered in time, so nothing was saved")
			}
			if err != nil {
				return nil, nil, fmt.Errorf("could not get the user's confirmation, nothing was saved: %w", err)
			}
			if shuttingDown {
				return nil, submitDecisionOutput{
					Status: statusServerRestarting,
					Message: "The server is restarting, so the confirmation could not be completed and nothing was saved. " +
						"Tell the user, then call this tool again with the same jobs after a short wait.",
				}, nil
			}
			switch choice {
			case confirmNo:
				return nil, submitDecisionOutput{
					Status:  "cancelled",
					Message: "The user chose No. The submission was cancelled and nothing was saved.",
				}, nil
			case confirmEdit:
				msg := "The user chose Edit. Apply their edits to the jobs, show the updated jobs in the chat, then call this tool again with the updated jobs. If the edits are unclear or don't match any job, ask the user in the chat what they meant before changing anything - don't guess."
				if edits == "" {
					msg = "The user chose Edit but gave no details. Ask them in the chat what to change, update the jobs, show them in the chat, then call this tool again."
				}
				return nil, submitDecisionOutput{Status: "edits_requested", Edits: edits, Message: msg}, nil
			}
		} else if !in.UserConfirmed {
			return nil, nil, confirmInChat("this client cannot show a confirmation form")
		}

		if err := svcs.CrawlerRuns.TouchSessionActivity(ctx, run.ID); err != nil {
			return nil, nil, toolError("submit_newspaper_vacancies", err)
		}

		runID := in.CrawlerRunID
		rawJobs, jobsByID := buildRawJobs(runID, time.Now().UnixNano(), source, jobs)

		// Ingestion is cut off at one fixed point after shutdown begins, so the
		// rest of the grace period is left to answer. A submission that got here
		// late has only the time that remains, or none.
		workCtx, cancelWork := budget.withCutoff(ctx)
		defer cancelWork()

		processor := newConcurrentProcessor(ingestionSvc, manualUploadConcurrency)
		failures, retryGaveUp := processWithRetry(workCtx, shutdown, processor, rawJobs, retryDelay)
		logFailedJobs(runID, failures)
		interrupted := uploadInterrupted(retryGaveUp, workCtx.Err() != nil, len(failures))

		out := newSubmitOutput(source.Name, len(rawJobs), failures, jobsByID, interrupted)
		out.CrawlerRunID = runID
		out.Warning = warning
		out.IgnoredCount = ignored

		// A failure may be because the session was replaced while this batch was
		// still being processed: say so, instead of listing per-job failures that
		// look like bad data.
		if err := errorIfSessionEnded(ctx, svcs, runID, len(failures)); err != nil {
			return nil, nil, err
		}

		// Some jobs were not saved: the model reports them and resubmits. Earlier
		// vacancies are only closed when the session is finished, so this is safe.
		if interrupted || len(failures) > 0 {
			out.Message += " " + showBatchReminder
			out.NextStep = nextStepResubmit
			return nil, out, nil
		}

		out.NextStep = nextStepAfterSave(ctx, req, jobsStillToSubmit(in.MoreJobsFromThisImage, ignored), out.SavedCount)
		if out.NextStep != nextStepFinished {
			out.Message += " " + showBatchReminder
		}
		if out.NextStep == nextStepFinished {
			fin, err := finishSession(ctx, budget, svcs, runID, source, userID)
			if err != nil {
				out.NextStep = nextStepAskUser
				out.FinishError = finishErrorText(err)
				return nil, out, nil
			}
			out.Finish = &fin
			if fin.ReconcileNote != "" {
				out.NextStep = nextStepAskUser
			}
		}
		return nil, out, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name: "finish_newspaper_upload",
		Description: "Finish a newspaper upload session: closes the earlier open vacancies of the source that no batch of " +
			"the session contained, and ends the session. Normally the user chooses Finish in the form shown by " +
			"submit_newspaper_vacancies and this is done for them. Call this tool only when the user asks to finish in the chat " +
			"(for example the client cannot show forms, or a submit result says to). Pass the session's crawler_run_id and the " +
			"source. Only the user who started the session can finish it. Calling it again for a finished session is harmless. The result has 'reconciled_stale_jobs' (how many " +
			"earlier vacancies were closed - tell the user if above 0) and, if set, 'reconcile_note' - tell the user what it " +
			"says and call this tool again.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in finishNewspaperUploadInput) (*mcp.CallToolResult, any, error) {
		if !hasScope(req, submitNewspaperVacanciesScope) {
			return nil, nil, errMissingUploadScope
		}
		source, err := manualSource(ctx, svcs, in.Source)
		if err != nil {
			return nil, nil, toolErrorUnlessUser("finish_newspaper_upload", err)
		}
		userID, err := callerID(req)
		if err != nil {
			return nil, nil, err
		}
		out, err := finishSession(ctx, budget, svcs, in.CrawlerRunID, source, userID)
		if err != nil {
			return nil, nil, toolErrorUnlessUser("finish_newspaper_upload", err)
		}
		return nil, out, nil
	})
}
