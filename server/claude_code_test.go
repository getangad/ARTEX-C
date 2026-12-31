package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/claudecode"
	"github.com/Autumn-27/artex/db"
)

// useFakeClaude makes a script answer in place of the claude CLI. It is signed in
// while the file "in" exists beside it.
func useFakeClaude(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake claude is a shell script")
	}
	dir := t.TempDir()
	in := filepath.Join(dir, "in")
	script := `#!/bin/sh
case "$*" in
*"auth status"*)
  if [ -e '` + in + `' ]; then echo '{"loggedIn":true,"email":"op@example.com","subscriptionType":"max"}'; else echo '{"loggedIn":false}'; exit 1; fi;;
*"auth logout"*) rm -f '` + in + `';;
*"auth login"*) exec sleep 60;;
*)
  read -r line
  echo '{"type":"stream_event","event":{"type":"message_start","message":{"usage":{"input_tokens":1}}}}'
  echo '{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}'
  echo '{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"OK"}}}'
  echo '{"type":"stream_event","event":{"type":"content_block_stop","index":0}}'
  echo '{"type":"stream_event","event":{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}}'
  echo '{"type":"stream_event","event":{"type":"message_stop"}}'
  echo '{"type":"result","subtype":"success","is_error":false,"result":"OK"}'
  cat >/dev/null;;
esac
`
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(in, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rt := claudecode.New(claudecode.Options{Bin: bin, Dir: filepath.Join(dir, "config")})
	old := claudecode.Default()
	claudecode.SetDefault(rt)
	t.Cleanup(func() { claudecode.SetDefault(old); rt.Close() })
}

func serveJSON(t *testing.T, h http.HandlerFunc, method, body string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(method, "/", strings.NewReader(body)))
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestClaudeCodeLoginEndpoints(t *testing.T) {
	useFakeClaude(t)
	s := &Server{}
	state := func(v map[string]any) any {
		st, _ := v["status"].(map[string]any)
		return st["state"]
	}
	if code, v := serveJSON(t, s.getClaudeCode, "GET", ""); code != 200 || state(v) != "signed_in" {
		t.Fatalf("status: %d %v", code, v)
	}
	if code, v := serveJSON(t, s.logoutClaudeCode, "POST", ""); code != 200 || state(v) != "signed_out" {
		t.Fatalf("sign-out: %d %v", code, v)
	}
	code, login := serveJSON(t, s.startClaudeCodeLogin, "POST", "")
	if code != http.StatusCreated {
		t.Fatalf("start: %d %v", code, login)
	}
	if code, _ := serveJSON(t, s.startClaudeCodeLogin, "POST", ""); code != http.StatusConflict {
		t.Errorf("second start: %d", code)
	}
	cancel := func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("id", fmt.Sprint(login["id"]))
		s.cancelClaudeCodeLogin(w, r)
	}
	if code, v := serveJSON(t, cancel, "POST", ""); code != 200 || v["state"] != "canceled" {
		t.Errorf("cancel: %d %v", code, v)
	}
	if code, v := serveJSON(t, s.pgListModels, "POST", `{"provider":"claude-code"}`); code != 200 || fmt.Sprint(v["models"]) != fmt.Sprint(claudecode.Models) {
		t.Errorf("models: %d %v", code, v)
	}
}

// Changing a profile to Claude Code needs no key, drops the stored one, and never
// lends it to the connection test. Needs PostgreSQL (ARTEX_PG_DSN).
func TestClaudeCodeProfile(t *testing.T) {
	skipWithoutDSN(t)
	useFakeClaude(t)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	if m.pg == nil {
		db.SkipNoPG(t)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := New(ctx, m, t.TempDir(), t.TempDir(), t.TempDir())
	name := fmt.Sprintf("t-claude-code-%d", time.Now().UnixNano())
	id, err := m.pg.SaveProfile(&db.LLMProfile{Name: name, Format: "anthropic", Model: "m", BaseURL: "https://api.example.com", Proxy: "http://proxy.example.com:1", APIKey: "synthetic-key", UserAgent: "ua/1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM llm_profiles WHERE id=$1`, id) })
	save := func(extra map[string]any) (int, map[string]any) {
		t.Helper()
		body := map[string]any{"id": id, "name": name, "format": "claude-code", "model": "claude-opus-5-6", "reasoning_effort": "low"}
		for k, v := range extra {
			body[k] = v
		}
		data, _ := json.Marshal(body)
		return serveJSON(t, s.pgSaveProfile, "POST", string(data))
	}
	draft := fmt.Sprintf(`{"profile_id":%d,"provider":"claude-code","model":"claude-opus-5-6"}`, id)
	if code, v := serveJSON(t, s.testLLM, "POST", draft); code != 200 || v["ok"] != true || v["reply"] != "OK" {
		t.Fatalf("draft test over a keyed profile: %d %v", code, v)
	}
	for _, bad := range []map[string]any{{"api_key": "k"}, {"base_url": "https://api.example.com"}, {"proxy": "http://p.example.com:1"}} {
		if code, _ := save(bad); code != 400 {
			t.Errorf("save with %v: %d", bad, code)
		}
	}
	// The form still sends what it no longer shows.
	if code, v := save(map[string]any{"rate_per_second": 3, "user_agent": "ua/2", "prompt_cache_key_mode": "session", "session_header_mode": "custom", "session_header_key": "bad header"}); code != 200 {
		t.Fatalf("save: %d %v", code, v)
	}
	p, err := m.pg.ProfileByID(id)
	if err != nil || p == nil {
		t.Fatalf("stored profile: %v", err)
	}
	if p.Format != "claude-code" || p.APIKey != "" || p.BaseURL != "" || p.Proxy != "" || p.UserAgent != "" || p.RatePerSecond != 0 || p.ReasoningEffort != "low" {
		t.Fatalf("stored profile = %+v", p)
	}
	if code, v := serveJSON(t, s.testLLM, "POST", fmt.Sprintf(`{"profile_id":%d}`, id)); code != 200 || v["ok"] != true {
		t.Errorf("saved profile test: %d %v", code, v)
	}
	for range 3 {
		s.llmHealth.Trip(id, "status 401: not signed in", true)
	}
	s.resetClaudeHealth()
	if st, tracked := s.llmHealth.Snapshot()[id]; tracked {
		t.Errorf("health after a sign-in = %+v", st)
	}
	// Going back needs a key again: none is left to reuse.
	if _, v := serveJSON(t, s.testLLM, "POST", fmt.Sprintf(`{"profile_id":%d,"provider":"anthropic","model":"m"}`, id)); v["ok"] != false || !strings.Contains(fmt.Sprint(v["error"]), "no API key") {
		t.Errorf("test as anthropic: %v", v)
	}
}
