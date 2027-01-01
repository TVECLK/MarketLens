package api

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"syscall"

	"marketlens-go-backend/internal/repositories"
	"marketlens-go-backend/internal/service"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// messageResponse is the shared shape for endpoints that only report
// success as a human-readable message (Delete, crawler-run finalize) — a
// typed stand-in for the gin.H{"message": "..."} every one of those used.
type messageResponse struct {
	Message string `json:"message"`
}

// respondError logs the real error server-side and sends only a generic
// message to the client — returning err.Error() directly risks leaking
// database driver/internal details.
func respondError(c *gin.Context, status int, publicMessage string, err error) {
	if err != nil {
		log.Printf("%s: %v", publicMessage, err)
	}
	c.JSON(status, gin.H{"error": publicMessage})
}

// Postgres SQLSTATE codes (class 23 — Integrity Constraint Violation)
// that mean the request conflicts with existing data.
const (
	postgresUniqueViolation     = "23505"
	postgresForeignKeyViolation = "23503"
)

// isTransientDBFailure reports whether err is a database outage a retry can
// cure: a retryable Postgres error (see repositories.IsTransientDBError) or
// a failure with no SQLSTATE that is recognizably about the connection — a
// timeout, a refused or reset connection, a dropped driver connection or a
// connection closed mid-read. repositories.IsTransientDBError treats every
// error without a SQLSTATE as transient, which suits the ingestion retry
// loop but would turn any unexpected error here into a 503, so those are
// matched narrowly instead.
func isTransientDBFailure(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return repositories.IsTransientDBError(err)
	}
	var connErr *pgconn.ConnectError
	var netErr net.Error
	return errors.As(err, &connErr) ||
		errors.As(err, &netErr) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED)
}

// respondRepoError maps a repository/service error to the right HTTP
// status: a missing row (gorm.ErrRecordNotFound) is a 404, a rejected
// business rule (service.ErrValidation) is a 400, a duplicate occupation group
// is a 409, a unique or foreign key
// violation (duplicate name, deleting a row that is still referenced) is a
// 409, a transient database failure (a retryable Postgres error or a lost connection) is a 503 so the client may retry, and
// anything else is an unexpected server error (logged, 500).
func respondRepoError(c *gin.Context, publicMessage string, err error) {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": publicMessage + ": not found"})
		return
	}
	if errors.Is(err, service.ErrValidation) {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if errors.Is(err, service.ErrDuplicateOccupationGroup) {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case postgresUniqueViolation:
			c.JSON(http.StatusConflict, gin.H{"error": publicMessage + ": already exists"})
			return
		case postgresForeignKeyViolation:
			c.JSON(http.StatusConflict, gin.H{"error": publicMessage + ": conflicts with related records"})
			return
		}
	}
	if isTransientDBFailure(err) {
		respondError(c, http.StatusServiceUnavailable, publicMessage+": database temporarily unavailable", err)
		return
	}
	respondError(c, http.StatusInternalServerError, publicMessage, err)
}
