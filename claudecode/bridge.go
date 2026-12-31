package claudecode

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/norma/llm"
)

const (
	mcpServerName = "artex"
	toolPrefix    = "mcp__" + mcpServerName + "__"
	// Claude Code cuts an MCP tool description at 2 KiB. A longer one is given in
	// full in the system prompt.
	maxToolDescription = 1900
	// Largest result Claude Code passes to the model whole (anthropic/maxResultSizeChars).
	maxToolResultChars = 500_000
	// A call that sends nothing is dropped after about five minutes.
	keepaliveInterval = 15 * time.Second
	maxToolName       = 64
)

var plainToolName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// bridge gives one claude process the tools of one ARTEX conversation. claude
// calls them over MCP; a call stays open until ARTEX has run the tool and sent
// the result with its next model request.
type bridge struct {
	token   string
	tools   []map[string]any
	names   map[string]string // name claude sees -> ARTEX name
	aliases map[string]string // ARTEX name -> name claude sees
	notes   string            // descriptions too long for MCP, for the system prompt

	keepalive time.Duration
	closed    chan struct{}
	closeOnce sync.Once

	// dropped is set when claude gave up on an open call. It then tells the model
	// the tool failed and goes on alone, so the conversation is no longer ARTEX's.
	dropped atomic.Bool

	mu    sync.Mutex
	calls map[string]*toolCall
}

// toolCall is one tool_use id. The result and claude's request for it may come
// in either order, and claude may ask again after a dropped connection.
type toolCall struct {
	done   chan struct{}
	result map[string]any
}

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // crypto/rand.Read never fails
	return hex.EncodeToString(b)
}

func newBridge(tools []llm.ToolSchema) *bridge {
	b := &bridge{
		token: randomToken(), names: map[string]string{}, aliases: map[string]string{},
		keepalive: keepaliveInterval, closed: make(chan struct{}), calls: map[string]*toolCall{},
	}
	var notes strings.Builder
	for i, t := range tools {
		alias := t.Name
		if _, taken := b.names[alias]; taken || len(alias) > maxToolName || !plainToolName.MatchString(alias) {
			alias = fmt.Sprintf("tool_%d", i)
		}
		b.names[alias], b.aliases[t.Name] = t.Name, alias
		desc := t.Description
		if alias != t.Name {
			desc = "(" + t.Name + ") " + desc
		}
		if len(desc) > maxToolDescription {
			fmt.Fprintf(&notes, "\n\n## %s\n%s", toolPrefix+alias, desc)
			desc = strings.ToValidUTF8(desc[:maxToolDescription-100], "") + "... (full description in the system prompt)"
		}
		schema := t.InputSchema
		if len(schema) == 0 {
			schema = map[string]any{"type": "object"}
		}
		b.tools = append(b.tools, map[string]any{
			"name": alias, "description": desc, "inputSchema": schema,
			"_meta": map[string]any{"anthropic/maxResultSizeChars": maxToolResultChars},
		})
	}
	if notes.Len() > 0 {
		b.notes = "# Full tool descriptions" + notes.String()
	}
	return b
}

// toolName is the ARTEX name of a tool claude called.
func (b *bridge) toolName(name string) string {
	name = strings.TrimPrefix(name, toolPrefix)
	if orig, ok := b.names[name]; ok {
		return orig
	}
	return name
}

func (b *bridge) call(id string) *toolCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.calls[id]
	if c == nil {
		c = &toolCall{done: make(chan struct{})}
		b.calls[id] = c
	}
	return c
}

const maxAnswerBytes = maxToolResultChars - 1000

func cutOutput(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return strings.ToValidUTF8(text[:limit], "") + "\n[output cut: too long]"
}

// answer hands claude the result of one call. Only the first answer counts.
func (b *bridge) answer(id, text string, isError bool) {
	text = cutOutput(text, maxAnswerBytes)
	c := b.call(id)
	b.mu.Lock()
	defer b.mu.Unlock()
	if c.result != nil {
		return
	}
	c.result = map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}, "isError": isError}
	close(c.done)
}

func (b *bridge) close() { b.closeOnce.Do(func() { close(b.closed) }) }

func (b *bridge) serve(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
	case http.MethodDelete:
		w.WriteHeader(http.StatusOK)
		return
	default: // no server-initiated stream
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			ProtocolVersion string         `json:"protocolVersion"`
			Meta            map[string]any `json:"_meta"`
		} `json:"params"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20)).Decode(&msg); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	if len(msg.ID) == 0 { // a notification
		w.WriteHeader(http.StatusAccepted)
		return
	}
	reply := map[string]any{"jsonrpc": "2.0", "id": msg.ID}
	switch msg.Method {
	case "initialize":
		reply["result"] = map[string]any{
			"protocolVersion": msg.Params.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": mcpServerName, "version": "1"},
		}
	case "ping":
		reply["result"] = map[string]any{}
	case "tools/list":
		reply["result"] = map[string]any{"tools": b.tools}
	case "tools/call":
		id, _ := msg.Params.Meta["claudecode/toolUseId"].(string)
		if id == "" {
			reply["error"] = map[string]any{"code": -32602, "message": "the call has no tool use id"}
			break
		}
		b.hold(w, r, reply, b.call(id))
		return
	default:
		reply["error"] = map[string]any{"code": -32601, "message": "method not found"}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(reply)
}

// hold keeps the call open until ARTEX has its result.
func (b *bridge) hold(w http.ResponseWriter, r *http.Request, reply map[string]any, c *toolCall) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	rc := http.NewResponseController(w)
	_ = rc.Flush()
	tick := time.NewTicker(b.keepalive)
	defer tick.Stop()
	for {
		select {
		case <-c.done:
			reply["result"] = c.result
			data, err := json.Marshal(reply)
			if err == nil {
				_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", data)
				_ = rc.Flush()
			}
			return
		case <-tick.C:
			if _, err := w.Write([]byte(": keepalive\n\n")); err != nil || rc.Flush() != nil {
				b.dropped.Store(true)
				return
			}
		case <-b.closed:
			return
		case <-r.Context().Done():
			b.dropped.Store(true)
			return
		}
	}
}

// bridgeServer is the loopback listener all bridges share. The bearer token of
// a request, random per claude process, picks the bridge.
type bridgeServer struct {
	url string
	srv *http.Server

	mu      sync.Mutex
	bridges map[string]*bridge
}

func newBridgeServer() (*bridgeServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &bridgeServer{url: "http://" + ln.Addr().String() + "/mcp", bridges: map[string]*bridge{}}
	s.srv = &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = s.srv.Serve(ln) }()
	return s, nil
}

func (s *bridgeServer) add(b *bridge) {
	s.mu.Lock()
	s.bridges[b.token] = b
	s.mu.Unlock()
}

func (s *bridgeServer) remove(b *bridge) {
	s.mu.Lock()
	delete(s.bridges, b.token)
	s.mu.Unlock()
	b.close()
}

func (s *bridgeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	s.mu.Lock()
	b := s.bridges[token]
	s.mu.Unlock()
	if !ok || b == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	b.serve(w, r)
}
