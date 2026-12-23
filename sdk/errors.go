package tuxbuddy

import (
	"errors"
	"fmt"
	"time"
)

// Stable categories for errors.Is. Transport errors never include raw server
// responses, URLs, headers, agent output, or credential-provider error text.
var (
	ErrInvalidArgument = errors.New("tuxbuddy: invalid argument")
	ErrCredential      = errors.New("tuxbuddy: invalid or unavailable service credential")
	ErrUnauthorized    = errors.New("tuxbuddy: authentication failed")
	ErrForbidden       = errors.New("tuxbuddy: access denied")
	ErrNotFound        = errors.New("tuxbuddy: resource not found")
	ErrRateLimited     = errors.New("tuxbuddy: rate limited")
	ErrUnavailable     = errors.New("tuxbuddy: service unavailable")
	ErrInvalidResponse = errors.New("tuxbuddy: invalid response")
	ErrListChanged     = errors.New("tuxbuddy: paginated list changed")
	ErrActionFailed    = errors.New("tuxbuddy: command failed or timed out")
	ErrOutcomeUnknown  = errors.New("tuxbuddy: command outcome unknown")
	ErrNotReady        = errors.New("tuxbuddy: preflight blocked")
)

// Error exposes machine-readable failure data. Status is zero for Kitex.
// TraceID comes from the server and is omitted unless safe to display.
type Error struct {
	Op         string
	Status     int
	Code       int
	TraceID    string
	RetryAfter time.Duration
	Kind       error
}

func (e *Error) Error() string {
	s := fmt.Sprintf("%v (%s, status=%d, code=%d)", e.Kind, e.Op, e.Status, e.Code)
	if e.TraceID != "" {
		s += " trace=" + e.TraceID
	}
	return s
}

func (e *Error) Unwrap() error { return e.Kind }

// ServiceError classifies a transport status and Manage business code.
// An HTTP failure always takes precedence over a contradictory payload.
func ServiceError(op string, status, code int) *Error {
	e := &Error{Op: op, Status: status, Code: code, Kind: ErrUnavailable}
	if status != 0 && (status < 200 || status >= 300) {
		switch status {
		case 400, 422:
			e.Kind = ErrInvalidArgument
		case 401:
			e.Kind = ErrUnauthorized
		case 403:
			e.Kind = ErrForbidden
		case 404:
			e.Kind = ErrNotFound
		case 429:
			e.Kind = ErrRateLimited
		default:
			if status < 500 && status != 408 {
				e.Kind = ErrInvalidResponse
			}
		}
		return e
	}
	switch code {
	case 1001:
		e.Kind = ErrInvalidArgument
	case 1002:
		e.Kind = ErrUnauthorized
	case 1003, 40301:
		e.Kind = ErrForbidden
	case 1004:
		e.Kind = ErrNotFound
	case 1008:
		e.Kind = ErrRateLimited
	case 0:
		e.Kind = ErrInvalidResponse
	}
	return e
}
