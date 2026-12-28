// Package safeerr keeps credentials out of the errors of notifiers, whose request URLs often contain them.
package safeerr

import (
	"context"
	"errors"
)

// ErrInvalidRequest replaces the error of a request that could not be built, which quotes the URL.
var ErrInvalidRequest = errors.New("invalid request")

var errRequestFailed = errors.New("request failed")

// Request returns an error to report in place of err, the error of http.Client.Do. That error and those it wraps may quote
// the URL or a redirect target, so only cancellation and timeouts are told apart, as context.Canceled and context.DeadlineExceeded.
func Request(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	default:
		return errRequestFailed
	}
}
