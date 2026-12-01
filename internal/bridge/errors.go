// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package bridge

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/dkorunic/artex-claude-code-bridge/internal/codemode"
	"github.com/dkorunic/artex-claude-code-bridge/internal/textutil"
)

// httpError carries the HTTP status the bridge should answer with.
type httpError struct {
	msg  string
	code int
}

// Error returns the message sent to the client.
func (e *httpError) Error() string { return e.msg }

// errRoundPanic is a round whose goroutine panicked (recovered and logged).
var errRoundPanic = errors.New("round failed unexpectedly")

// clientMessage is what a client may see about err. Only messages the bridge
// wrote for clients (httpError) pass through; anything else can carry paths
// or internals, so it is logged in full and summarised here.
func clientMessage(err error, timeout time.Duration) string {
	if he, ok := errors.AsType[*httpError](err); ok {
		return he.msg
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Sprintf("round timed out after %s", timeout)
	case errors.Is(err, context.Canceled):
		return "request canceled"
	case errors.Is(err, codemode.ErrBadCalls):
		return "the round's queued calls were rejected (details in the bridge log)"
	}

	return "internal bridge error (details in the bridge log)"
}

// claudeError maps a failed CLI round to an HTTP status, so ARTEX backs off on
// quota and overload instead of treating them as a dead endpoint.
func claudeError(apiStatus int, msg string) error {
	// The CLI's text (auth state, billing, gateway error bodies) stays in the
	// bridge log; the client gets a fixed message for the class.
	log.Printf("claude error (api status %d): %q", apiStatus, textutil.Truncate(msg, 2000))
	low := strings.ToLower(msg)
	switch {
	case apiStatus == 429 || strings.Contains(low, "rate limit") || strings.Contains(low, "usage limit") || strings.Contains(low, "extra usage"):
		return &httpError{code: http.StatusTooManyRequests, msg: "claude: rate or usage limit reached (details in the bridge log)"}
	case apiStatus == 529 || apiStatus == 503 || strings.Contains(low, "overloaded"):
		return &httpError{code: http.StatusServiceUnavailable, msg: "claude: upstream overloaded (details in the bridge log)"}
	case apiStatus == 404:
		return &httpError{code: http.StatusBadRequest, msg: "claude: unknown or unavailable model (details in the bridge log)"}
	}

	return &httpError{code: http.StatusBadGateway, msg: "claude: upstream error (details in the bridge log)"}
}
