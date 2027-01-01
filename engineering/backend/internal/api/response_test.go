package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"marketlens-go-backend/internal/models"
	"marketlens-go-backend/internal/service"
)

func TestRespondRepoError_Status(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"missing row", gorm.ErrRecordNotFound, http.StatusNotFound},
		{"validation", service.ValidationErrorf("bad"), http.StatusBadRequest},
		{"duplicate occupation group", fmt.Errorf("create: %w", service.ErrDuplicateOccupationGroup), http.StatusConflict},
		{"unique violation", &pgconn.PgError{Code: "23505"}, http.StatusConflict},
		{"foreign key violation", &pgconn.PgError{Code: "23503"}, http.StatusConflict},
		{"transient db error", &pgconn.PgError{Code: "40001"}, http.StatusServiceUnavailable},
		{"connection reset", fmt.Errorf("query: %w", syscall.ECONNRESET), http.StatusServiceUnavailable},
		{"connection refused", &pgconn.ConnectError{}, http.StatusServiceUnavailable},
		{"dropped connection", fmt.Errorf("query: %w", io.ErrUnexpectedEOF), http.StatusServiceUnavailable},
		{"timeout", fmt.Errorf("query: %w", context.DeadlineExceeded), http.StatusServiceUnavailable},
		{"permanent postgres error", &pgconn.PgError{Code: "42P01"}, http.StatusInternalServerError},
		{"unexpected", errors.New("boom"), http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			respondRepoError(c, "Failed", tt.err)
			if w.Code != tt.want {
				t.Errorf("status = %d, want %d", w.Code, tt.want)
			}
		})
	}
}

// The market label rides along in every analytics response, including the
// dashboard card numbers, which keep their own fields at the top level.
func TestDashboardCardDataResponse_JSON(t *testing.T) {
	body, err := json.Marshal(dashboardCardDataResponse{
		JobMarket:         "local",
		DashboardCardData: models.DashboardCardData{SourceCount: 2, AllTimeVacancyCount: 30, IndustryCount: 4},
	})
	if err != nil {
		t.Fatalf("Marshal() error: %v", err)
	}
	const want = `{"job_market":"local","source_count":2,"all_time_vacancy_count":30,"industry_count":4}`
	if string(body) != want {
		t.Errorf("body = %s, want %s", body, want)
	}
}
