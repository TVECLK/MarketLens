package service

import (
	"errors"
	"fmt"
	"marketlens-go-backend/internal/repositories"
)

// ErrRunNotRunning marks a request for a crawler run that is no longer
// RUNNING. Handlers map it to 409 Conflict. It is the repository's error
// re-exported, so handlers can match it without importing repositories.
var ErrRunNotRunning = repositories.ErrRunNotRunning

// ErrDuplicateOccupationGroup marks an occupation group whose name already
// exists under the same unit group. Handlers map it to 409 Conflict. It is
// the repository's error re-exported, like ErrRunNotRunning.
var ErrDuplicateOccupationGroup = repositories.ErrDuplicateOccupationGroup

// ErrValidation marks a request as rejected by a business rule (a required
// field was empty, a referenced parent id doesn't exist, ...) rather than
// failing because of the database. Handlers map it to 400 Bad Request
// instead of 500.
var ErrValidation = errors.New("validation failed")

// ValidationErrorf builds an error that errors.Is(err, ErrValidation) finds.
func ValidationErrorf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrValidation, fmt.Sprintf(format, args...))
}
