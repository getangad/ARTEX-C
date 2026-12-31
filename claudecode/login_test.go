//go:build !windows

package claudecode

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func signedOutRuntime(t *testing.T, script string) (*Runtime, string) {
	t.Helper()
	rt, log := newTestRuntime(t, script)
	if err := os.Remove(filepath.Join(rt.opts.Dir, ".credentials.json")); err != nil {
		t.Fatal(err)
	}
	return rt, log
}

func waitLogin(t *testing.T, l Logins, state string) Login {
	t.Helper()
	var cur Login
	waitFor(t, "sign-in "+state, func() bool {
		cur, _ = l.Current(context.Background())
		return cur.State == state
	})
	return cur
}

func callback(t *testing.T, host, authorize, state string) int {
	t.Helper()
	port, err := CallbackPort(authorize)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get("http://" + net.JoinHostPort(host, strconv.Itoa(port)) + "/callback?code=abc&state=" + state)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestLoginSucceeds(t *testing.T) {
	rt, _ := signedOutRuntime(t, "")
	if st := rt.Status(context.Background(), false); st.State != SignedOut {
		t.Fatalf("before: %+v", st)
	}
	l, err := rt.Logins().Start(context.Background())
	if err != nil || l.State != LoginStarting {
		t.Fatalf("start = %+v, %v", l, err)
	}
	if _, err := rt.Logins().Start(context.Background()); !errors.Is(err, ErrLoginBusy) {
		t.Errorf("second start = %v", err)
	}
	l = waitLogin(t, rt.Logins(), LoginWaiting)
	if code := callback(t, "127.0.0.1", l.URL, fakeState); code != http.StatusOK {
		t.Fatalf("callback = %d", code)
	}
	if l = waitLogin(t, rt.Logins(), LoginSucceeded); l.URL != "" {
		t.Error("the sign-in URL is kept after the sign-in")
	}
	if st := rt.Status(context.Background(), false); st.State != SignedIn || st.Email != fakeEmail || st.SubscriptionType != "max" {
		t.Errorf("after: %+v", st)
	}
}

func TestLoginRelayAndWrongState(t *testing.T) {
	ip := nonLoopbackIPv4(t)
	rt, _ := signedOutRuntime(t, "")
	r := NewLoginRunner(rt, true)
	t.Cleanup(r.Close)
	if _, err := r.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	l := waitLogin(t, r, LoginWaiting)
	if code := callback(t, ip.String(), l.URL, "forged"); code != http.StatusBadRequest {
		t.Errorf("forged callback = %d", code)
	}
	if l = waitLogin(t, r, LoginFailed); !strings.Contains(l.Error, "claude auth login failed") {
		t.Errorf("failed = %+v", l)
	}
	if st := rt.Status(context.Background(), true); st.State != SignedOut {
		t.Errorf("status = %+v", st)
	}
}

func TestLoginCancelAndTimeout(t *testing.T) {
	rt, log := signedOutRuntime(t, "hang")
	r := NewLoginRunner(rt, false)
	t.Cleanup(r.Close)
	l, err := r.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "claude's child", func() bool { return len(readLog(t, log, "child")) == 1 })
	if _, err := r.Cancel(context.Background(), "nope"); !errors.Is(err, ErrLoginNotFound) {
		t.Errorf("cancel unknown = %v", err)
	}
	if l, err = r.Cancel(context.Background(), l.ID); err != nil || l.State != LoginCanceled {
		t.Fatalf("cancel = %+v, %v", l, err)
	}
	pid, _ := strconv.Atoi(readLog(t, log, "child")[0].Text)
	waitFor(t, "the child ends too", func() bool { return !running(pid) })

	r.timeout = 300 * time.Millisecond
	if _, err := r.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if l = waitLogin(t, r, LoginFailed); !strings.Contains(l.Error, "not finished within") {
		t.Errorf("timeout = %+v", l)
	}
}

// running is false for a zombie, which stays until init collects it.
func running(pid int) bool {
	if !alive(pid) {
		return false
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	return err != nil || !strings.Contains(string(stat), ") Z ")
}

func TestLoginService(t *testing.T) {
	rt, _ := signedOutRuntime(t, "")
	dir, _ := rt.prepareDir()
	tok, err := loginToken(dir)
	if err != nil || len(tok) != 64 {
		t.Fatalf("token = %q, %v", tok, err)
	}
	if again, _ := loginToken(dir); again != tok {
		t.Error("the token changed")
	}
	if info, _ := os.Stat(filepath.Join(dir, loginTokenFile)); info.Mode().Perm() != 0o600 {
		t.Errorf("token mode %v", info.Mode())
	}
	srv := httptest.NewServer(loginHandler(rt.Logins(), tok))
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/login", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("without a token: %d", resp.StatusCode)
	}
	c := &loginClient{base: srv.URL, dir: rt.prepareDir}
	if _, err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Start(context.Background()); !errors.Is(err, ErrLoginBusy) {
		t.Errorf("second start = %v", err)
	}
	l := waitLogin(t, c, LoginWaiting)
	if l, err = c.Cancel(context.Background(), l.ID); err != nil || l.State != LoginCanceled {
		t.Errorf("cancel = %+v, %v", l, err)
	}
	if _, err := c.Cancel(context.Background(), "nope"); !errors.Is(err, ErrLoginNotFound) {
		t.Errorf("cancel unknown = %v", err)
	}
	down := &loginClient{base: "http://127.0.0.1:1", dir: rt.prepareDir}
	if _, err := down.Current(context.Background()); !errors.Is(err, ErrLoginUnreachable) {
		t.Errorf("service down = %v", err)
	}
}

func TestCallbackPort(t *testing.T) {
	for u, want := range map[string]int{
		"https://claude.com/a?redirect_uri=http%3A%2F%2Flocalhost%3A54547%2Fcallback": 54547,
		"https://claude.com/a?redirect_uri=https%3A%2F%2Fevil.example%3A80%2Fcb":      0,
		"https://claude.com/a?redirect_uri=http%3A%2F%2Flocalhost%2Fcallback":         0,
	} {
		if port, err := CallbackPort(u); port != want || (want == 0) != (err != nil) {
			t.Errorf("CallbackPort(%q) = %d, %v", u, port, err)
		}
	}
}

func nonLoopbackIPv4(t *testing.T) net.IP {
	t.Helper()
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() && n.IP.To4() != nil {
			return n.IP
		}
	}
	t.Skip("no non-loopback IPv4 address")
	return nil
}
