package api

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"marketlens-go-backend/internal/models"
)

type occupationSuggestionListResponse struct {
	Count       int                           `json:"count"`
	Suggestions []models.OccupationSuggestion `json:"suggestions"`
}

// GetOccupationSuggestionsHandler lists the job roles that crawled ads
// mention but the occupation classification does not have yet, newest first.
func (h *Handler) GetOccupationSuggestionsHandler(c *gin.Context) {
	items, err := h.OccupationSuggestions.List(c.Request.Context())
	if err != nil {
		respondRepoError(c, "Failed to retrieve occupation suggestions", err)
		return
	}
	// Never null in the JSON, so clients can always map over it.
	if items == nil {
		items = []models.OccupationSuggestion{}
	}
	c.JSON(http.StatusOK, occupationSuggestionListResponse{Count: len(items), Suggestions: items})
}

// RejectOccupationSuggestionHandler deletes a suggestion. Adding one as an
// occupation group goes through POST /occupation-groups with its
// suggestion_id instead.
func (h *Handler) RejectOccupationSuggestionHandler(c *gin.Context) {
	id, ok := parseIDParam(c, "id")
	if !ok {
		return
	}
	if err := h.OccupationSuggestions.Reject(c.Request.Context(), id); err != nil {
		respondRepoError(c, "Failed to reject occupation suggestion", err)
		return
	}
	c.JSON(http.StatusOK, messageResponse{Message: "Occupation suggestion rejected successfully"})
}
