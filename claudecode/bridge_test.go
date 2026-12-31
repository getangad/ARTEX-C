//go:build !windows

package claudecode

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

func TestBridgeRejectsOtherTokens(t *testing.T) {
	srv, err := newBridgeServer()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.srv.Close()
	b := newBridge(nil)
	srv.add(b)
	for auth, want := range map[string]int{"": 401, "Bearer ": 401, "Bearer wrong": 401, b.token: 401, "Bearer " + b.token: 200} {
		req, _ := http.NewRequest(http.MethodPost, srv.url, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Authorization", auth)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%q: %d, want %d", auth, resp.StatusCode, want)
		}
	}
}

func TestBridgeHoldsAndDrops(t *testing.T) {
	srv, err := newBridgeServer()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.srv.Close()
	b := newBridge(nil)
	b.keepalive = 20 * time.Millisecond
	srv.add(b)
	call := func(ctx context.Context, id string) (string, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.url, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"_meta":{"claudecode/toolUseId":"`+id+`"}}}`))
		req.Header.Set("Authorization", "Bearer "+b.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		return string(data), err
	}
	time.AfterFunc(150*time.Millisecond, func() { b.answer("late", "yes", true) })
	got, err := call(context.Background(), "late")
	if err != nil || strings.Count(got, ": keepalive") < 3 || !strings.Contains(got, `"text":"yes"`) || !strings.Contains(got, `"isError":true`) {
		t.Errorf("late answer: %q, %v", got, err)
	}
	b.answer("early", "ready", false)
	if got, err := call(context.Background(), "early"); err != nil || !strings.Contains(got, "ready") {
		t.Errorf("early answer: %q, %v", got, err)
	}
	if b.dropped.Load() {
		t.Error("answered calls count as dropped")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, _ = call(ctx, "never")
	waitFor(t, "the dropped call is noticed", b.dropped.Load)
}

func TestBridgeToolNamesAndDescriptions(t *testing.T) {
	long := strings.Repeat("é", 2000) + "END"
	b := newBridge([]llm.ToolSchema{
		{Name: "ok_tool", Description: "short"},
		{Name: "mcp__" + strings.Repeat("x", 80), Description: "a"},
		{Name: "dots.and spaces", Description: long},
	})
	for _, tool := range b.tools {
		name := tool["name"].(string)
		if len(name) > maxToolName || !plainToolName.MatchString(name) || len(tool["description"].(string)) > maxToolDescription {
			t.Errorf("tool = %v", tool)
		}
	}
	for orig, alias := range b.aliases {
		if got := b.toolName(toolPrefix + alias); got != orig {
			t.Errorf("%s -> %s", alias, got)
		}
	}
	if !strings.Contains(b.notes, long) || strings.Contains(b.notes, "ok_tool") {
		t.Errorf("notes = %.80q", b.notes)
	}
}
