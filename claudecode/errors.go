package claudecode

import (
	"errors"
	"fmt"
	"strings"
)

// ErrNotSignedIn is worded with a status so failover treats it like a bad key.
var ErrNotSignedIn = errors.New("claude code: status 401: not signed in; sign in under System > LLM")

// apiFailure is what claude reports about a failed model request, on its
// assistant message and again on the result.
type apiFailure struct {
	kind   string // authentication_failed, billing_error, rate_limit, server_error, ...
	status int    // HTTP status, 0 when there was no response
	text   string
	limit  bool // the plan's usage limit is reached
}

// err words the failure the way llmpool and the task router classify errors: by
// "status NNN", with no status for a connection that failed.
func (f apiFailure) err() error {
	text := strings.TrimSpace(f.text)
	if text == "" {
		text = "the request failed"
	}
	status := f.status
	if status == 0 {
		switch f.kind {
		case "authentication_failed":
			return ErrNotSignedIn
		case "billing_error":
			status = 402
		case "rate_limit":
			status = 429
		}
	}
	if f.limit {
		// A spent plan does not recover within a retry: report it like spent credit.
		return fmt.Errorf("claude code: status 402: plan usage limit reached: %s", text)
	}
	if status == 0 {
		return fmt.Errorf("claude code: %s", text)
	}
	return fmt.Errorf("claude code: status %d: %s", status, text)
}
