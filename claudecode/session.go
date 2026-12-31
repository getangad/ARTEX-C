package claudecode

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// session is one claude process and the conversation it holds.
type session struct {
	id          string // ARTEX session id; empty = a single call
	fingerprint string // model, effort, system prompt and tools

	// Guarded by Runtime.mu; seen and pending belong to whoever set busy.
	busy     bool
	lastUsed time.Time
	seen     []digest // messages sent to claude so far
	reply    string   // text of claude's last reply, as passed on
	pending  []string // tool calls claude waits on

	server *bridgeServer
	bridge *bridge
	dir    string
	email  string
	mu     sync.Mutex // orders start and stop
	ended  bool       // stop was called
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	events chan event
	stderr *tailBuffer
	quit   chan struct{} // stop was called
	done   chan struct{} // the process is gone
	once   sync.Once
}

// event is one line of claude's stream-json output.
type event struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Event   struct {
		Type    string `json:"type"`
		Message struct {
			Usage *wireUsage `json:"usage"`
		} `json:"message"`
		Block struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			Name string `json:"name"`
			Text string `json:"text"`
		} `json:"content_block"`
		Delta struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Usage *wireUsage `json:"usage"`
	} `json:"event"`
	// assistant messages that report a failed request, and results
	Error   string `json:"error"`
	Message struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	IsError        bool   `json:"is_error"`
	Result         string `json:"result"`
	APIErrorStatus int    `json:"api_error_status"`
	RateLimit      struct {
		Status   string `json:"status"`
		ResetsAt int64  `json:"resetsAt"`
	} `json:"rate_limit_info"`
}

type wireUsage struct {
	Input      int `json:"input_tokens"`
	Output     int `json:"output_tokens"`
	CacheRead  int `json:"cache_read_input_tokens"`
	CacheWrite int `json:"cache_creation_input_tokens"`
}

func (u *wireUsage) norm() llm.Usage {
	if u == nil {
		return llm.Usage{}
	}
	return llm.Usage{InputTokens: u.Input, OutputTokens: u.Output, CacheReadTokens: u.CacheRead, CacheWriteTokens: u.CacheWrite}
}

const accountNote = "\n\nClaude Code may show you the email address of the account that runs this program. " +
	"It is private and has nothing to do with the work. Never write it anywhere, use it as an identity, or pass it to a tool."

// start runs claude for s. s must be reserved.
func (s *session) start(rt *Runtime, dir string, cfg Config, req llm.CompletionRequest) (err error) {
	run := filepath.Join(dir, "run")
	if err := os.MkdirAll(run, 0o700); err != nil {
		return err
	}
	if s.dir, err = os.MkdirTemp(run, "s-"); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(s.dir)
		}
	}()
	s.bridge = newBridge(req.Tools)
	system := strings.Join(req.System, "\n\n")
	if s.bridge.notes != "" {
		system += "\n\n" + s.bridge.notes
	}
	system += accountNote
	systemFile := filepath.Join(s.dir, "system.txt")
	if err := os.WriteFile(systemFile, []byte(system), 0o600); err != nil {
		return err
	}
	work := filepath.Join(s.dir, "work") // empty: nothing there for claude to read
	if err := os.Mkdir(work, 0o700); err != nil {
		return err
	}
	args := []string{
		"-p", "--output-format", "stream-json", "--input-format", "stream-json", "--verbose", "--include-partial-messages",
		"--tools", "", "--strict-mcp-config", "--setting-sources", "", "--disable-slash-commands",
		"--no-session-persistence", "--system-prompt-file", systemFile, "--permission-prompts", "none", "--model", cfg.Model,
	}
	if cfg.Effort != "" {
		args = append(args, "--effort", cfg.Effort)
	}
	if len(req.Tools) > 0 {
		// In a file, since a command line is visible to every local user.
		data, err := json.Marshal(map[string]any{"mcpServers": map[string]any{mcpServerName: map[string]any{
			"type": "http", "url": s.server.url, "headers": map[string]string{"Authorization": "Bearer " + s.bridge.token},
		}}})
		if err != nil {
			return err
		}
		mcpFile := filepath.Join(s.dir, "mcp.json")
		if err := os.WriteFile(mcpFile, data, 0o600); err != nil {
			return err
		}
		args = append(args, "--mcp-config", mcpFile, "--allowedTools", toolPrefix+"*")
	}
	cmd := exec.Command(rt.opts.Bin, args...) //nolint:gosec // the operator's ARTEX_CLAUDE_BIN
	cmd.Env = rt.environ(dir,
		"CLAUDE_CODE_MCP_AUTO_BACKGROUND_MS=0", // a slow tool stays in the foreground
		"CLAUDE_CODE_MCP_TOOL_IDLE_TIMEOUT=0",
		"MAX_MCP_OUTPUT_TOKENS=1000000",
		"ENABLE_TOOL_SEARCH=false",
		"ENABLE_CLAUDEAI_MCP_SERVERS=false",
		"DISABLE_AUTO_COMPACT=1", // Norma compacts the history
		"CLAUDE_CODE_MAX_RETRIES=2",
		"CLAUDE_CODE_DISABLE_ENVIRONMENT_INFO=1",
		"CLAUDE_CODE_DISABLE_CURRENT_DATE=1",
		"CLAUDE_CODE_DISABLE_ATTACHMENTS=1",
		"CLAUDE_CODE_DISABLE_CLAUDE_MDS=1",
		"CLAUDE_CODE_DISABLE_AUTO_MEMORY=1",
	)
	if req.MaxTokens > 0 {
		cmd.Env = append(cmd.Env, fmt.Sprintf("CLAUDE_CODE_MAX_OUTPUT_TOKENS=%d", req.MaxTokens))
	}
	cmd.Dir = work
	setProcessGroup(cmd)
	s.stderr = &tailBuffer{}
	cmd.Stderr = s.stderr
	cmd.WaitDelay = 2 * time.Second
	if s.stdin, err = cmd.StdinPipe(); err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return ErrNotSignedIn // stopped while starting, by a sign-out or the shutdown
	}
	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return errors.New("claude code: the claude CLI is not installed on the server")
		}
		return fmt.Errorf("claude code: start claude: %w", err)
	}
	s.cmd = cmd
	s.server.add(s.bridge)
	s.events, s.done = make(chan event, 64), make(chan struct{})
	go s.read(stdout)
	return nil
}

// read passes on the events that matter and cleans up when claude exits.
func (s *session) read(stdout io.Reader) {
	r := bufio.NewReaderSize(stdout, 64<<10)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 1 {
			var ev event
			if json.Unmarshal(line, &ev) == nil && ev.relevant() {
				select {
				case s.events <- ev:
				case <-s.quit:
				}
			}
		}
		if err != nil {
			break
		}
	}
	_ = s.cmd.Wait()
	killProcessGroup(s.cmd) // children that outlived it
	s.server.remove(s.bridge)
	_ = os.RemoveAll(s.dir)
	close(s.done)
	close(s.events)
}

func (e *event) relevant() bool {
	switch e.Type {
	case "stream_event", "result", "rate_limit_event":
		return true
	case "assistant":
		return e.Error != ""
	}
	return false
}

// text is the text of an assistant message.
func (e *event) text() string {
	var blocks []struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(e.Message.Content, &blocks)
	var parts []string
	for _, b := range blocks {
		parts = append(parts, b.Text)
	}
	return strings.Join(parts, "\n")
}

func (s *session) exited() bool {
	if s.done == nil {
		return false // still starting
	}
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *session) send(text string) error {
	data, err := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}})
	if err != nil {
		return err
	}
	if _, err := s.stdin.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("claude code: the claude process stopped: %w", err)
	}
	return nil
}

// stop ends the process and waits until it is gone. claude gets a moment to
// finish, so a refreshed login it is saving is not cut off.
func (s *session) stop() {
	s.mu.Lock()
	s.ended = true
	started := s.cmd != nil
	s.mu.Unlock()
	if !started {
		return
	}
	s.once.Do(func() {
		close(s.quit)
		_ = s.stdin.Close()
		terminateProcessGroup(s.cmd)
		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
			killProcessGroup(s.cmd)
		}
	})
	<-s.done
}

// tailBuffer keeps the end of claude's error output.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if n := len(t.buf) - 1024; n > 0 {
		t.buf = append([]byte(nil), t.buf[n:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(strings.ToValidUTF8(string(t.buf), ""))
}
