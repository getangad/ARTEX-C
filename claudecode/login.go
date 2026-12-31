package claudecode

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Adapted from ARTEX-CC (AGPL-3.0), api/claude_login.go, for a single account.

const (
	LoginStarting  = "starting"
	LoginWaiting   = "waiting"
	LoginSucceeded = "succeeded"
	LoginFailed    = "failed"
	LoginCanceled  = "canceled"

	loginTimeout = 5 * time.Minute
	// loginTokenFile holds the bearer token the server sends to the claude-login
	// service. Both share claude's config directory, which is owner-only.
	loginTokenFile = "artex-login-token"
)

var (
	ErrLoginBusy        = errors.New("a Claude sign-in is already running")
	ErrLoginNotFound    = errors.New("no such Claude sign-in")
	ErrLoginUnreachable = errors.New("the claude-login service is not running; start it with: docker compose --profile claude up -d claude-login")
)

// Login is the current or last sign-in. URL is the authorize URL claude opened,
// with the login's state and PKCE challenge; it is kept only while the sign-in
// waits and is never logged.
type Login struct {
	ID        string `json:"id,omitempty"`
	State     string `json:"state,omitempty"`
	URL       string `json:"url,omitempty"`
	Error     string `json:"error,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
}

func (l Login) active() bool { return l.State == LoginStarting || l.State == LoginWaiting }

// Logins runs claude auth login, in this process or in the claude-login service.
type Logins interface {
	Start(ctx context.Context) (Login, error)
	Current(ctx context.Context) (Login, error)
	Cancel(ctx context.Context, id string) (Login, error)
}

// LoginRunner runs one claude auth login at a time, with BROWSER set to a
// LoginBrowser that hands it the authorize URL. With relay set it also forwards
// the callback port from this machine's other addresses, for the claude-login
// container. It never reads claude's output, so nothing claude prints about the
// sign-in reaches ARTEX.
type LoginRunner struct {
	rt      *Runtime
	relay   bool
	timeout time.Duration

	mu     sync.Mutex
	cur    Login
	cancel context.CancelFunc
	done   chan struct{}
}

func NewLoginRunner(rt *Runtime, relay bool) *LoginRunner {
	return &LoginRunner{rt: rt, relay: relay, timeout: loginTimeout}
}

func (r *LoginRunner) Current(context.Context) (Login, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cur, nil
}

func (r *LoginRunner) Start(context.Context) (Login, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur.active() {
		return r.cur, ErrLoginBusy
	}
	if _, err := exec.LookPath(r.rt.opts.Bin); err != nil {
		return Login{}, errors.New("the claude CLI is not installed on the server")
	}
	dir, err := r.rt.prepareDir()
	if err != nil {
		return Login{}, err
	}
	if runtime.GOOS == "windows" { // the BROWSER helper is a shell script
		return Login{}, fmt.Errorf("signing in from the web UI is not available on Windows; set CLAUDE_CONFIG_DIR to %s in a terminal and run: claude auth login", dir)
	}
	browser, err := NewLoginBrowser()
	if err != nil {
		return Login{}, err
	}
	// The sign-in outlives the request that starts it.
	ctx, cancel := context.WithTimeout(context.Background(), r.timeout)
	cmd := r.rt.command(ctx, dir, "auth", "login", "--claudeai")
	cmd.Env = append(cmd.Env, "BROWSER="+browser.Path)
	if err := cmd.Start(); err != nil {
		cancel()
		browser.Close()
		return Login{}, fmt.Errorf("start claude: %w", err)
	}
	id := make([]byte, 8)
	_, _ = rand.Read(id) // crypto/rand.Read never fails
	r.cur = Login{ID: hex.EncodeToString(id), State: LoginStarting, ExpiresAt: time.Now().UTC().Add(r.timeout).Format(time.RFC3339)}
	r.cancel, r.done = cancel, make(chan struct{})
	slog.Info("[claude-code] sign-in started", "login", r.cur.ID)
	go r.run(ctx, r.cur.ID, cmd, browser, r.done)
	return r.cur, nil
}

func (r *LoginRunner) update(id string, fn func(*Login)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur.ID == id {
		fn(&r.cur)
	}
}

func (r *LoginRunner) run(ctx context.Context, id string, cmd *exec.Cmd, browser *LoginBrowser, done chan struct{}) {
	defer close(done)
	defer browser.Close()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	urlCtx, stopURL := context.WithCancel(ctx)
	defer stopURL()
	opened := make(chan string, 1)
	go func() {
		if u, err := browser.WaitURL(urlCtx); err == nil {
			opened <- u
		}
	}()

	var waitErr, failure error
wait:
	for {
		select {
		case u := <-opened:
			port, err := CallbackPort(u)
			if err == nil && r.relay {
				err = browser.Relay(port)
			}
			if err != nil {
				failure = err
				killProcessGroup(cmd)
				waitErr = <-exited
				break wait
			}
			r.update(id, func(l *Login) { l.State, l.URL = LoginWaiting, u })
		case waitErr = <-exited: // canceling ctx kills claude, so this always comes
			break wait
		}
	}
	// claude's own children, such as the BROWSER script, may outlive it.
	killProcessGroup(cmd)

	state, msg := LoginFailed, ""
	switch {
	case failure != nil:
		msg = failure.Error()
	case waitErr != nil && errors.Is(ctx.Err(), context.Canceled):
		state = LoginCanceled
	case waitErr != nil && ctx.Err() != nil:
		msg = fmt.Sprintf("the sign-in was not finished within %s", r.timeout)
	case waitErr != nil:
		msg = "claude auth login failed: " + waitErr.Error()
	case r.rt.Status(context.Background(), true).State != SignedIn:
		msg = "claude reports no login after the sign-in"
	default:
		state = LoginSucceeded
	}
	r.update(id, func(l *Login) { l.State, l.Error, l.URL = state, msg, "" })
	slog.Info("[claude-code] sign-in finished", "login", id, "state", state, "error", msg)
}

// Cancel stops sign-in id and waits briefly for it to clean up. A finished
// sign-in is returned as it ended.
func (r *LoginRunner) Cancel(ctx context.Context, id string) (Login, error) {
	r.mu.Lock()
	if r.cur.ID == "" || r.cur.ID != id {
		r.mu.Unlock()
		return Login{}, ErrLoginNotFound
	}
	cancel, done := r.cancel, r.done
	r.mu.Unlock()
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
	case <-ctx.Done():
	}
	return r.Current(ctx)
}

// Close stops a running sign-in and waits for it to clean up.
func (r *LoginRunner) Close() {
	r.mu.Lock()
	cancel, done := r.cancel, r.done
	r.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

// loginToken reads the service's bearer token from dir, creating it when
// missing. The server and the service both call it, so the file is linked into
// place to let only one of them create it.
func loginToken(dir string) (string, error) {
	path := filepath.Join(dir, loginTokenFile)
	for range 2 {
		data, err := os.ReadFile(path) //nolint:gosec // in claude's config directory
		if err == nil {
			tok := strings.TrimSpace(string(data))
			if len(tok) < 32 {
				return "", fmt.Errorf("%s holds no token; delete it to generate one", path)
			}
			return tok, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		tmp, err := os.CreateTemp(dir, ".artex-login-token-*")
		if err != nil {
			return "", err
		}
		_, werr := tmp.WriteString(randomToken() + "\n")
		err = errors.Join(werr, tmp.Close())
		if err == nil {
			err = os.Link(tmp.Name(), path)
		}
		_ = os.Remove(tmp.Name())
		if err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("could not read %s", path)
}

// ServeLogins runs the claude-login service on addr until ctx ends.
func (rt *Runtime) ServeLogins(ctx context.Context, addr string) error {
	dir, err := rt.prepareDir()
	if err != nil {
		return err
	}
	token, err := loginToken(dir)
	if err != nil {
		return err
	}
	runner := NewLoginRunner(rt, true)
	defer runner.Close()
	srv := &http.Server{Addr: addr, Handler: loginHandler(runner, token), ReadHeaderTimeout: 10 * time.Second}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	slog.Info("[claude-code] claude-login service listening", "addr", addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func loginHandler(logins Logins, token string) http.Handler {
	reply := func(w http.ResponseWriter, l Login, err error) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if err != nil {
			w.WriteHeader(LoginErrorStatus(err))
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(l)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) {
		l, err := logins.Current(r.Context())
		reply(w, l, err)
	})
	mux.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		l, err := logins.Start(r.Context())
		reply(w, l, err)
	})
	mux.HandleFunc("POST /login/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		l, err := logins.Cancel(r.Context(), r.PathValue("id"))
		reply(w, l, err)
	})
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// LoginErrorStatus is the HTTP status that reports err.
func LoginErrorStatus(err error) int {
	switch {
	case errors.Is(err, ErrLoginBusy):
		return http.StatusConflict
	case errors.Is(err, ErrLoginNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrLoginUnreachable):
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

// loginClient forwards sign-ins to the claude-login service.
type loginClient struct {
	base string
	dir  func() (string, error)
}

var loginHTTP = &http.Client{
	Timeout:   20 * time.Second,
	Transport: &http.Transport{DisableKeepAlives: true}, // no proxy: the service is on the local network
}

func (c *loginClient) do(ctx context.Context, method, path string) (Login, error) {
	dir, err := c.dir()
	if err != nil {
		return Login{}, err
	}
	token, err := loginToken(dir)
	if err != nil {
		return Login{}, err
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.base, "/")+path, http.NoBody)
	if err != nil {
		return Login{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := loginHTTP.Do(req)
	if err != nil {
		slog.Debug("[claude-code] claude-login service", "err", err)
		return Login{}, ErrLoginUnreachable
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return Login{}, err
	}
	var l struct {
		Login
		Error string `json:"error"`
	}
	if err := json.NewDecoder(bytes.NewReader(data)).Decode(&l); err != nil {
		return Login{}, fmt.Errorf("claude-login service: unexpected answer (HTTP %d)", resp.StatusCode)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		l.Login.Error = l.Error
		return l.Login, nil
	case http.StatusConflict:
		return Login{}, ErrLoginBusy
	case http.StatusNotFound:
		return Login{}, ErrLoginNotFound
	}
	return Login{}, errors.New("claude-login service: " + l.Error)
}

func (c *loginClient) Start(ctx context.Context) (Login, error) {
	return c.do(ctx, http.MethodPost, "/login")
}

func (c *loginClient) Current(ctx context.Context) (Login, error) {
	return c.do(ctx, http.MethodGet, "/login")
}

func (c *loginClient) Cancel(ctx context.Context, id string) (Login, error) {
	return c.do(ctx, http.MethodPost, "/login/"+url.PathEscape(id)+"/cancel")
}
