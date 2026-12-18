package olx

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrNotFound means the ad does not exist or was removed.
var ErrNotFound = errors.New("ad not found (removed or never existed)")

// BlockedError means OLX refused us (HTTP 403/401, or 429 after retries) and
// the client has stopped touching the network until Until.
type BlockedError struct {
	Status int
	Until  time.Time
	now    func() time.Time
}

func (e *BlockedError) Error() string {
	wait := time.Until(e.Until)
	if e.now != nil {
		wait = e.Until.Sub(e.now())
	}
	wait = wait.Round(time.Second)
	if wait < 0 {
		wait = 0
	}
	return fmt.Sprintf("OLX is refusing requests from this IP (HTTP %d). No requests will be sent for %s; "+
		"retrying sooner only extends the ban", e.Status, wait)
}

// APIError is an unexpected non-2xx answer.
type APIError struct {
	Status int
	Detail string
}

func (e *APIError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("OLX API error (HTTP %d): %s", e.Status, e.Detail)
	}
	return fmt.Sprintf("OLX API error (HTTP %d)", e.Status)
}

// isServeStale reports whether err justifies falling back to cached data.
func isServeStale(err error) bool {
	var b *BlockedError
	var a *APIError
	if errors.As(err, &b) {
		return true
	}
	if errors.As(err, &a) {
		return a.Status >= 500
	}
	// transport-level failure (timeout, DNS, reset) but not a cancellation
	return !errors.Is(err, ErrNotFound) && !errors.Is(err, errBadInput) &&
		!errors.Is(err, context.Canceled)
}

var errBadInput = errors.New("bad input")
