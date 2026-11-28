package agent

import (
	"errors"

	"github.com/creova-gif/smallcloud/daemon"
)

// Stable wire codes returned by MCP tools and /v1 handlers. Agents match on
// Code, never on message text.
const (
	CodeValidation     = "VALIDATION"
	CodeNotFound       = "NOT_FOUND"
	CodeDomainConflict = "DOMAIN_CONFLICT"
	CodeReleaseExists  = "RELEASE_EXISTS"
	CodeBudgetExceeded = "BUDGET_EXCEEDED"
	CodeSourceInvalid  = "SOURCE_INVALID"
	CodeSourceTooLarge = "SOURCE_TOO_LARGE"
	CodeSourceNotFound = "SOURCE_NOT_FOUND"
	CodeNoStandby      = "NO_STANDBY_RELEASE"
	CodeUnauthorized   = "UNAUTHORIZED"
	CodeUpstream       = "UPSTREAM"
)

// CodeForError maps daemon sentinel errors to a stable wire code. Unknown
// errors map to UPSTREAM — the generic catch-all for daemon-side failures.
func CodeForError(err error) string {
	switch {
	case errors.Is(err, daemon.ErrNoRouteFound),
		errors.Is(err, daemon.ErrSourceNotFound):
		return CodeNotFound
	case errors.Is(err, daemon.ErrDomainConflict):
		return CodeDomainConflict
	case errors.Is(err, daemon.ErrBudgetExceeded):
		return CodeBudgetExceeded
	case errors.Is(err, daemon.ErrSourceTooLarge):
		return CodeSourceTooLarge
	case errors.Is(err, daemon.ErrSourceInvalid):
		return CodeSourceInvalid
	case errors.Is(err, daemon.ErrNoStandbyRelease):
		return CodeNoStandby
	default:
		return CodeUpstream
	}
}
