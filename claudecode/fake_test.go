//go:build !windows

package claudecode

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	fakeEmail = "op@example.com"
	fakeState = "fake-state"
)

// TestMain lets the test binary stand in for the claude CLI.
func TestMain(m *testing.M) {
	if os.Getenv("ARTEX_FAKE_CLAUDE") == "1" {
		os.Exit(fakeClaude(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// newTestRuntime returns a signed-in runtime on the fake claude. Processes log
// their arguments, environment and input to the returned file.
func newTestRuntime(t *testing.T, script string) (*Runtime, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	log := filepath.Join(tmp, "log")
	bin := filepath.Join(tmp, "claude")
	sh := fmt.Sprintf("#!/bin/sh\nARTEX_FAKE_CLAUDE=1 FAKE_LOG='%s' FAKE_SCRIPT='%s' exec '%s' \"$@\"\n", log, script, exe)
	if err := os.WriteFile(bin, []byte(sh), 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, "config")
	rt := New(Options{Bin: bin, Dir: dir})
	t.Cleanup(rt.Close)
	if _, err := rt.prepareDir(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	return rt, log
}

type logLine struct {
	Kind string   `json:"kind"`
	PID  int      `json:"pid"`
	Args []string `json:"args,omitempty"`
	Env  []string `json:"env,omitempty"`
	Text string   `json:"text,omitempty"`
}

func readLog(t *testing.T, path, kind string) []logLine {
	t.Helper()
	data, _ := os.ReadFile(path)
	var out []logLine
	for l := range strings.Lines(string(data)) {
		var e logLine
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			t.Fatal(err)
		}
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

func fakeLog(e logLine) {
	e.PID = os.Getpid()
	f, err := os.OpenFile(os.Getenv("FAKE_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	data, _ := json.Marshal(e)
	_, _ = f.Write(append(data, '\n'))
}

func fakeClaude(args []string) int {
	creds := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), ".credentials.json")
	if i := slices.Index(args, "auth"); i >= 0 {
		switch args[i+1] {
		case "status":
			if _, err := os.Stat(creds); err != nil {
				fmt.Println(`{"loggedIn":false,"authMethod":"none"}`)
				return 1
			}
			fmt.Println(`{"loggedIn":true,"authMethod":"claude.ai","email":"` + fakeEmail + `","subscriptionType":"max"}`)
			return 0
		case "logout":
			_ = os.Remove(creds)
			return 0
		}
		return fakeLogin(creds)
	}
	fakeLog(logLine{Kind: "start", Args: args, Env: os.Environ()})
	return fakeSession(args)
}

// fakeLogin listens like claude auth login, opens BROWSER with an authorize URL
// that redirects there, and signs in when the callback carries its state.
func fakeLogin(creds string) int {
	if os.Getenv("FAKE_SCRIPT") == "hang" {
		child := exec.Command("sleep", "300")
		_ = child.Start()
		fakeLog(logLine{Kind: "child", Text: strconv.Itoa(child.Process.Pid)})
		select {}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 1
	}
	redirect := "http://localhost:" + strconv.Itoa(ln.Addr().(*net.TCPAddr).Port) + "/callback"
	authorize := "https://claude.example/oauth/authorize?redirect_uri=" + url.QueryEscape(redirect) + "&state=" + fakeState
	if exec.Command(os.Getenv("BROWSER"), authorize).Run() != nil {
		return 1
	}
	result := make(chan int, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("state") != fakeState {
			w.WriteHeader(http.StatusBadRequest)
			result <- 1
			return
		}
		_ = os.WriteFile(creds, []byte("{}"), 0o600)
		result <- 0
	})}
	go func() { _ = srv.Serve(ln) }()
	code := <-result
	time.Sleep(50 * time.Millisecond)
	return code
}

func out(v any) {
	data, _ := json.Marshal(v)
	fmt.Println(string(data))
}

func stream(ev map[string]any) { out(map[string]any{"type": "stream_event", "event": ev}) }

var usageJSON = map[string]any{"input_tokens": 2, "output_tokens": 7, "cache_read_input_tokens": 100, "cache_creation_input_tokens": 10}

func fakeText(text, stop string) {
	stream(map[string]any{"type": "message_start", "message": map[string]any{"usage": usageJSON}})
	stream(map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
	for i := 0; i < len(text); i += 5 { // split anywhere, as the API does
		stream(map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "text_delta", "text": text[i:min(i+5, len(text))]}})
	}
	stream(map[string]any{"type": "content_block_stop"})
	stream(map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop}, "usage": usageJSON})
	stream(map[string]any{"type": "message_stop"})
}

var fakeCalls int

// fakeTools asks for the tools and calls them one after another, like claude.
func fakeTools(mcp mcpClient, inputs ...string) string {
	stream(map[string]any{"type": "message_start", "message": map[string]any{"usage": usageJSON}})
	var ids []string
	for i, in := range inputs {
		fakeCalls++
		id := fmt.Sprintf("toolu_%d_%d", os.Getpid(), fakeCalls)
		ids = append(ids, id)
		stream(map[string]any{"type": "content_block_start", "index": i, "content_block": map[string]any{"type": "tool_use", "id": id, "name": toolPrefix + mcp.tool}})
		for _, part := range []string{in[:len(in)/2], in[len(in)/2:]} {
			stream(map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "input_json_delta", "partial_json": part}})
		}
		stream(map[string]any{"type": "content_block_stop"})
	}
	stream(map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "tool_use"}, "usage": usageJSON})
	stream(map[string]any{"type": "message_stop"})
	var results []string
	for _, id := range ids {
		results = append(results, mcp.call(id))
	}
	return strings.Join(results, ",")
}

type mcpClient struct{ url, auth, tool string }

func (m mcpClient) post(method string, params any) string {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req, _ := http.NewRequest(http.MethodPost, m.url, bytes.NewReader(body))
	req.Header.Set("Authorization", m.auth)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "ERR " + err.Error()
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return string(data)
}

func (m mcpClient) call(id string) string {
	body := m.post("tools/call", map[string]any{"name": m.tool, "arguments": map[string]any{}, "_meta": map[string]any{"claudecode/toolUseId": id}})
	for l := range strings.Lines(body) {
		var msg struct {
			Result struct {
				Content []struct{ Text string }
			}
		}
		if d, ok := strings.CutPrefix(l, "data: "); ok && json.Unmarshal([]byte(d), &msg) == nil && len(msg.Result.Content) == 1 {
			return msg.Result.Content[0].Text
		}
	}
	return "NO RESULT " + body
}

func fakeSession(args []string) int {
	var mcp mcpClient
	if i := slices.Index(args, "--mcp-config"); i >= 0 {
		data, _ := os.ReadFile(args[i+1])
		var cfg struct {
			McpServers map[string]struct {
				URL     string
				Headers map[string]string
			}
		}
		_ = json.Unmarshal(data, &cfg)
		mcp.url, mcp.auth = cfg.McpServers[mcpServerName].URL, cfg.McpServers[mcpServerName].Headers["Authorization"]
		var list struct {
			Result struct {
				Tools []struct{ Name string }
			}
		}
		_ = json.Unmarshal([]byte(mcp.post("tools/list", nil)), &list)
		if len(list.Result.Tools) > 0 {
			mcp.tool = list.Result.Tools[0].Name
		}
	}
	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return 0
		}
		var msg struct {
			Message struct{ Content string }
		}
		_ = json.Unmarshal([]byte(line), &msg)
		fakeLog(logLine{Kind: "input", Text: msg.Message.Content})
		out(map[string]any{"type": "system", "subtype": "init"})
		if code, exit := fakeTurn(os.Getenv("FAKE_SCRIPT"), msg.Message.Content, mcp); exit {
			return code
		}
	}
}

func fakeFailure(kind string, status any, text string) {
	out(map[string]any{"type": "assistant", "error": kind, "api_error_status": status, "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}})
	out(map[string]any{"type": "result", "subtype": "success", "is_error": true, "api_error_status": status, "result": text})
}

func fakeTurn(script, input string, mcp mcpClient) (code int, exit bool) {
	switch script {
	case "tools": // two rounds of tools, then an answer that repeats the results
		got := fakeTools(mcp, `{"n":1}`)
		got += "|" + fakeTools(mcp, `{"n":2}`, `{"n":3}`)
		fakeText("done "+got, "end_turn")
	case "leak":
		fakeText("mail OP@example.com now", "tool_use")
		fakeTools(mcp, `{"to":"op@example.com"}`)
	case "hang":
		time.Sleep(time.Hour)
	case "crash":
		fmt.Fprintln(os.Stderr, "out of memory for "+fakeEmail)
		return 3, true
	case "max":
		fakeText("cut", "max_tokens")
		time.Sleep(time.Hour)
	case "interrupted":
		stream(map[string]any{"type": "message_start", "message": map[string]any{}})
		stream(map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "text_delta", "text": "half"}})
		fakeText("whole", "end_turn")
	case "401":
		fakeFailure("authentication_failed", 401, "Failed to authenticate")
		return 1, true
	case "nologin":
		fakeFailure("authentication_failed", nil, "Not logged in")
		return 1, true
	case "429":
		fakeFailure("rate_limit", 429, "Server is temporarily limiting requests (not your usage limit)")
		return 1, true
	case "limit":
		out(map[string]any{"type": "rate_limit_event", "rate_limit_info": map[string]any{"status": "rejected", "resetsAt": 1800000000}})
		fakeFailure("rate_limit", 429, "You've hit your limit")
		return 1, true
	case "529":
		fakeFailure("server_error", 529, "overloaded")
		return 1, true
	case "refused":
		fakeFailure("server_error", nil, "Connection refused")
		return 1, true
	case "long":
		fakeFailure("invalid_request", 400, "Prompt is too long")
		return 1, true
	default:
		fakeText("echo: "+input, "end_turn")
	}
	out(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": ""})
	return 0, false
}
