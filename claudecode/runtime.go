// Package claudecode lets an LLM profile use the operator's Claude Code login.
//
// ARTEX never reads, stores or sends the login: it runs the unmodified claude
// CLI, which signs in, keeps its credential in its own config directory and
// talks to Anthropic itself. claude's built-in tools are off. ARTEX's tools are
// offered to it over a loopback MCP server, so every tool still runs under
// ARTEX's own agent loop, permissions and sandbox.
package claudecode

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

const (
	defaultMaxProcesses = 6
	idleTTL             = 10 * time.Minute // between two turns of a conversation
	heldTTL             = 2 * time.Hour    // while ARTEX runs a tool
)

// Options configure the runtime.
type Options struct {
	Bin      string // the claude CLI; default "claude" on PATH
	Dir      string // claude's config directory, owner-only
	LoginURL string // the claude-login service; empty = sign in from this process
	MaxProcs int    // most claude processes at once; default 6
}

// OptionsFromEnv reads ARTEX_CLAUDE_BIN, ARTEX_CLAUDE_DIR, ARTEX_CLAUDE_LOGIN_URL
// and ARTEX_CLAUDE_MAX_PROCS.
func OptionsFromEnv(defaultDir string) Options {
	o := Options{Bin: os.Getenv("ARTEX_CLAUDE_BIN"), Dir: os.Getenv("ARTEX_CLAUDE_DIR"), LoginURL: os.Getenv("ARTEX_CLAUDE_LOGIN_URL")}
	if o.Dir == "" {
		o.Dir = defaultDir
	}
	o.MaxProcs, _ = strconv.Atoi(os.Getenv("ARTEX_CLAUDE_MAX_PROCS"))
	return o
}

// Runtime owns the claude processes and the login. There is one per server:
// providers are rebuilt whenever a profile changes, running conversations are not.
type Runtime struct {
	opts   Options
	status statusCache
	logins Logins

	mu       sync.Mutex
	server   *bridgeServer
	sessions map[*session]struct{}
	freed    chan struct{} // closed and replaced whenever a session may have become idle or gone
	closed   bool
	leaving  int // sign-outs under way; no process may start
	reaping  bool
}

func (rt *Runtime) block(n int) {
	rt.mu.Lock()
	rt.leaving += n
	rt.mu.Unlock()
}

func New(o Options) *Runtime {
	if o.Bin == "" {
		o.Bin = "claude"
	}
	if o.MaxProcs <= 0 {
		o.MaxProcs = defaultMaxProcesses
	}
	rt := &Runtime{opts: o, sessions: map[*session]struct{}{}, freed: make(chan struct{})}
	if o.LoginURL != "" {
		rt.logins = &loginClient{base: o.LoginURL, dir: rt.prepareDir}
	} else {
		rt.logins = NewLoginRunner(rt, false)
	}
	return rt
}

var (
	defaultMu sync.Mutex
	defaultRT *Runtime
)

// SetDefault installs the runtime that profiles use.
func SetDefault(rt *Runtime) {
	defaultMu.Lock()
	defaultRT = rt
	defaultMu.Unlock()
}

// Default is the installed runtime, or nil when this program has none.
func Default() *Runtime {
	defaultMu.Lock()
	defer defaultMu.Unlock()
	return defaultRT
}

// prepareDir creates claude's config directory, or closes it to other users.
func (rt *Runtime) prepareDir() (string, error) {
	if rt.opts.Dir == "" {
		return "", errors.New("claude code: no config directory is set")
	}
	dir, err := filepath.Abs(rt.opts.Dir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, os.Chmod(dir, 0o700)
}

// passedEnv is all a claude process gets of the server's environment. ARTEX's
// secrets, other Anthropic credentials (which would outrank the login), gateway
// addresses (which would receive it) and proxy settings are not on the list.
var passedEnv = []string{
	"PATH", "HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "TZ", "TMPDIR",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS",
	"SYSTEMROOT", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "TEMP", "TMP", "PATHEXT", // Windows
}

func (rt *Runtime) environ(dir string, extra ...string) []string {
	var env []string
	for _, k := range passedEnv {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	env = append(env,
		"CLAUDE_CONFIG_DIR="+dir,
		"ANTHROPIC_CONFIG_DIR="+filepath.Join(dir, "profiles"),
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_AUTOUPDATER=1",
	)
	return append(env, extra...)
}

func (rt *Runtime) command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, rt.opts.Bin, args...) //nolint:gosec // the operator's ARTEX_CLAUDE_BIN
	cmd.Env = rt.environ(dir)
	cmd.Dir = dir
	setProcessGroup(cmd)
	cmd.Cancel = func() error { killProcessGroup(cmd); return nil }
	cmd.WaitDelay = time.Second
	return cmd
}

// signalFreed wakes everyone waiting for a process slot. Callers hold rt.mu.
func (rt *Runtime) signalFreed() {
	close(rt.freed)
	rt.freed = make(chan struct{})
}

// resume claims the idle session that can continue the conversation, if any.
func (rt *Runtime) resume(id, fingerprint string, match func(*session) (continuation, bool)) (*session, continuation) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	for s := range rt.sessions {
		if s.busy || s.id != id || s.fingerprint != fingerprint || s.exited() || s.bridge.dropped.Load() {
			continue
		}
		if c, ok := match(s); ok {
			s.busy = true
			return s, c
		}
	}
	return nil, continuation{}
}

// reserve registers s once there is room for its process. A full house drops
// the conversation idle longest: it starts again from its history when needed.
func (rt *Runtime) reserve(ctx context.Context, s *session) error {
	for {
		rt.mu.Lock()
		if rt.closed {
			rt.mu.Unlock()
			return errors.New("claude code: shutting down")
		}
		if rt.leaving > 0 {
			rt.mu.Unlock()
			return ErrNotSignedIn
		}
		if rt.server == nil {
			srv, err := newBridgeServer()
			if err != nil {
				rt.mu.Unlock()
				return err
			}
			rt.server = srv
		}
		if len(rt.sessions) >= rt.opts.MaxProcs {
			var oldest *session
			for o := range rt.sessions {
				if !o.busy && (oldest == nil || o.lastUsed.Before(oldest.lastUsed)) {
					oldest = o
				}
			}
			if oldest != nil {
				delete(rt.sessions, oldest)
				go oldest.stop()
			}
		}
		if len(rt.sessions) < rt.opts.MaxProcs {
			rt.sessions[s] = struct{}{}
			if !rt.reaping {
				rt.reaping = true
				go rt.reap()
			}
			rt.mu.Unlock()
			return nil
		}
		wait := rt.freed
		rt.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// release makes s available for the conversation's next turn.
func (rt *Runtime) release(s *session) {
	rt.mu.Lock()
	s.busy, s.lastUsed = false, time.Now()
	_, kept := rt.sessions[s]
	rt.signalFreed()
	rt.mu.Unlock()
	if !kept { // stopAll ran meanwhile
		s.stop()
	}
}

// discard ends s and frees its slot.
func (rt *Runtime) discard(s *session) {
	rt.mu.Lock()
	delete(rt.sessions, s)
	rt.signalFreed()
	rt.mu.Unlock()
	s.stop()
}

func (rt *Runtime) reap() {
	for range time.Tick(30 * time.Second) {
		rt.mu.Lock()
		var stale []*session
		for s := range rt.sessions {
			ttl := idleTTL
			if !s.busy && len(s.pending) > 0 {
				ttl = heldTTL
			}
			if !s.busy && (s.exited() || time.Since(s.lastUsed) > ttl) {
				delete(rt.sessions, s)
				stale = append(stale, s)
			}
		}
		if len(stale) > 0 {
			rt.signalFreed()
		}
		done := rt.closed || len(rt.sessions) == 0
		if done {
			rt.reaping = false
		}
		rt.mu.Unlock()
		for _, s := range stale {
			s.stop()
		}
		if done {
			return
		}
	}
}

// stopAll ends every claude process.
func (rt *Runtime) stopAll() {
	rt.mu.Lock()
	all := rt.sessions
	rt.sessions = map[*session]struct{}{}
	rt.signalFreed()
	rt.mu.Unlock()
	var wg sync.WaitGroup
	for s := range all {
		wg.Go(s.stop)
	}
	wg.Wait()
}

// Close ends every claude process and a running sign-in.
func (rt *Runtime) Close() {
	rt.mu.Lock()
	rt.closed = true
	srv := rt.server
	rt.mu.Unlock()
	if r, ok := rt.logins.(*LoginRunner); ok {
		r.Close()
	}
	rt.stopAll()
	if srv != nil {
		if err := srv.srv.Close(); err != nil {
			slog.Debug("[claude-code] close bridge", "err", err)
		}
	}
}
