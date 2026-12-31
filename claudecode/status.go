package claudecode

import (
	"context"
	"encoding/json"
	"log/slog"
	"os/exec"
	"sync"
	"time"
)

// Adapted from ARTEX-CC (AGPL-3.0), api/claude_host.go.

const (
	SignedIn  = "signed_in"
	SignedOut = "signed_out"
	Unknown   = "unknown"

	// Reasons for Unknown.
	ReasonNoBinary    = "no_binary"
	ReasonCheckFailed = "check_failed"

	statusTTL     = 30 * time.Second
	statusTimeout = 15 * time.Second
)

// Status is what claude auth status reports. Signed in means a credential is
// present: the CLI does not check it with Anthropic.
type Status struct {
	State            string `json:"state"`
	Reason           string `json:"reason,omitempty"`
	Email            string `json:"email,omitempty"`
	OrgName          string `json:"org_name,omitempty"`
	SubscriptionType string `json:"subscription_type,omitempty"`
	CheckedAt        string `json:"checked_at"`
}

type statusCache struct {
	mu  sync.Mutex // held during a check, so callers share it
	cur Status
	at  time.Time
	// email of the last login seen. A failed check does not clear it: replies
	// must stay free of it even while the state is unknown.
	email string
}

// accountEmail is the last known address, or "".
func (rt *Runtime) accountEmail() string {
	rt.status.mu.Lock()
	defer rt.status.mu.Unlock()
	return rt.status.email
}

func (c *statusCache) forget() {
	c.mu.Lock()
	c.at = time.Time{}
	c.mu.Unlock()
}

// Status reports the login, at most statusTTL old unless force is set.
func (rt *Runtime) Status(ctx context.Context, force bool) Status {
	c := &rt.status
	c.mu.Lock()
	defer c.mu.Unlock()
	if !force && !c.at.IsZero() && time.Since(c.at) < statusTTL {
		return c.cur
	}
	// Not the caller's cancellation: the result is shared.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusTimeout)
	defer cancel()
	c.cur, c.at = rt.checkStatus(ctx), time.Now()
	if c.cur.State != Unknown {
		c.email = c.cur.Email
	}
	return c.cur
}

// SignedInCached reports whether the last check, of any age, found a login.
func (rt *Runtime) SignedInCached() bool {
	rt.status.mu.Lock()
	defer rt.status.mu.Unlock()
	return !rt.status.at.IsZero() && rt.status.cur.State == SignedIn
}

func (rt *Runtime) checkStatus(ctx context.Context) Status {
	st := Status{State: Unknown, CheckedAt: time.Now().UTC().Format(time.RFC3339)}
	if _, err := exec.LookPath(rt.opts.Bin); err != nil {
		st.Reason = ReasonNoBinary
		return st
	}
	dir, err := rt.prepareDir()
	if err != nil {
		slog.Warn("[claude-code] config directory is unusable", "err", err)
		st.Reason = ReasonCheckFailed
		return st
	}
	out, runErr := rt.command(ctx, dir, "--setting-sources", "", "auth", "status", "--json").Output()
	var res struct {
		LoggedIn         *bool  `json:"loggedIn"`
		Email            string `json:"email"`
		OrgName          string `json:"orgName"`
		SubscriptionType string `json:"subscriptionType"`
	}
	// claude exits 1 when signed out, so the output decides, not the error.
	if err := json.Unmarshal(out, &res); err != nil || res.LoggedIn == nil {
		slog.Warn("[claude-code] claude auth status failed", "err", runErr)
		st.Reason = ReasonCheckFailed
		return st
	}
	if !*res.LoggedIn {
		st.State = SignedOut
		return st
	}
	st.State, st.Email, st.OrgName, st.SubscriptionType = SignedIn, res.Email, res.OrgName, res.SubscriptionType
	return st
}

// SignOut ends every claude process and removes the login.
func (rt *Runtime) SignOut(ctx context.Context) error {
	dir, err := rt.prepareDir()
	if err != nil {
		return err
	}
	// No process may start until the login is gone: a retried call would load it
	// again, and could write a refreshed one back.
	rt.block(1)
	defer rt.block(-1)
	rt.stopAll()
	// Closing the page must not leave the account signed in.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusTimeout)
	defer cancel()
	err = rt.command(ctx, dir, "auth", "logout").Run()
	rt.status.forget()
	return err
}

// Logins runs the sign-in.
func (rt *Runtime) Logins() Logins { return rt.logins }
