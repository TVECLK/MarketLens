package api

import (
	"errors"
	"marketlens-go-backend/internal/ingestion"
	"marketlens-go-backend/internal/repositories"
	"marketlens-go-backend/internal/service"
	"net/http"

	"github.com/gin-gonic/gin"
)

type batchSaveJobsResponse struct {
	Message     string            `json:"message"`
	Submitted   int               `json:"submitted"`
	FailedCount int               `json:"failed_count"`
	FailedJobs  []failedJobOutput `json:"failed_jobs"`
}

type failedJobOutput struct {
	JobID      string `json:"job_id"`
	StatusCode int    `json:"status_code"`
	Error      string `json:"error"`
}

func toFailedJobOutputs(failed []ingestion.FailedJob) []failedJobOutput {
	out := make([]failedJobOutput, len(failed))
	for i, f := range failed {
		out[i] = failedJobOutput{JobID: f.JobID, StatusCode: f.StatusCode, Error: f.Error}
	}
	return out
}

type batchSaveJobInput struct {
	JobID        string `json:"job_id"`
	Employer     string `json:"employer"`
	JobRole      string `json:"job_role"`
	Location     string `json:"location"`
	Description  string `json:"description"`
	CrawlerRunID uint   `json:"crawler_run_id"`
	Source       string `json:"source"`
	ExternalID   string `json:"external_id"`
}

func (h *Handler) BatchSaveJobsHandler(c *gin.Context) {
	var in []batchSaveJobInput
	if err := c.ShouldBindJSON(&in); err != nil {
		respondError(c, http.StatusBadRequest, "Invalid request body structural mapping", err)
		return
	}

	if len(in) == 0 {
		respondError(c, http.StatusBadRequest, "The job batch cannot be empty", nil)
		return
	}

	rawJobs := make([]ingestion.RawJobInput, len(in))
	for i, j := range in {
		rawJobs[i] = ingestion.RawJobInput{
			JobID:        j.JobID,
			Employer:     j.Employer,
			JobRole:      j.JobRole,
			Location:     j.Location,
			Description:  j.Description,
			CrawlerRunID: j.CrawlerRunID,
			Source:       j.Source,
			ExternalID:   j.ExternalID,
		}
	}

	failedJobs := h.ingestion.ProcessBatch(c.Request.Context(), rawJobs)

	c.JSON(http.StatusOK, batchSaveJobsResponse{Message: "Batch processed", Submitted: len(rawJobs), FailedCount: len(failedJobs), FailedJobs: toFailedJobOutputs(failedJobs)})
}

type markListingsSeenInput struct {
	CrawlerRunID uint     `json:"crawler_run_id"`
	Source       string   `json:"source"`
	ExternalIDs  []string `json:"external_ids"`
}

type markListingsSeenResponse struct {
	Known      int      `json:"known"`
	UnknownIDs []string `json:"unknown_ids"`
}

// MarkListingsSeenHandler is the crawler's check-in: it marks the ads of a
// listing sweep that are already stored as seen in this run, and answers
// with the ids the crawler still has to open and batch-save.
func (h *Handler) MarkListingsSeenHandler(c *gin.Context) {
	var in markListingsSeenInput
	if err := c.ShouldBindJSON(&in); err != nil {
		respondError(c, http.StatusBadRequest, "Invalid request body", err)
		return
	}

	result, err := h.ingestion.MarkListingsSeen(c.Request.Context(), in.CrawlerRunID, in.Source, in.ExternalIDs)
	if err != nil {
		var seenErr *ingestion.SeenError
		if errors.As(err, &seenErr) {
			respondError(c, seenErr.StatusCode, seenErr.Message, seenErr.Cause)
			return
		}
		respondError(c, http.StatusInternalServerError, "Failed to mark listings seen", err)
		return
	}

	c.JSON(http.StatusOK, markListingsSeenResponse{Known: result.Known, UnknownIDs: result.UnknownIDs})
}

type reconcileStaleVacanciesInput struct {
	CrawlerRunID uint     `json:"crawler_run_id" binding:"required"`
	Sources      []string `json:"sources"        binding:"required,min=1"`
}

type reconcileStaleVacanciesResponse struct {
	Message             string `json:"message"`
	ReconciledStaleJobs int64  `json:"reconciled_stale_jobs"`
}

func (h *Handler) ReconcileStaleVacanciesHandler(c *gin.Context) {
	var in reconcileStaleVacanciesInput
	if err := c.ShouldBindJSON(&in); err != nil {
		respondError(c, http.StatusBadRequest, "crawler_run_id and a non-empty sources list are required", err)
		return
	}

	closedCount, err := h.JobPosts.ReconcileStaleVacancies(c.Request.Context(), in.CrawlerRunID, in.Sources)
	if errors.Is(err, repositories.ErrNotCrawlerRun) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "crawler_run_id is not a crawler run"})
		return
	}
	if err != nil {
		if errors.Is(err, service.ErrRunNotRunning) {
			respondError(c, http.StatusConflict, "crawler run is not RUNNING; nothing was reconciled", err)
			return
		}
		respondRepoError(c, "Global snapshot reconciliation sweeping routine failed", err)
		return
	}

	c.JSON(http.StatusOK, reconcileStaleVacanciesResponse{Message: "System-wide stale vacancy cleanup sweep finalized", ReconciledStaleJobs: closedCount})
}
