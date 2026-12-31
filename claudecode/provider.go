package claudecode

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"strings"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

// Config is the part of an LLM profile that applies here.
type Config struct {
	Model  string
	Effort string
	// IdleTimeout ends a request on which claude reports nothing for this long.
	// Zero or less = no limit.
	IdleTimeout time.Duration
}

// Models are offered in the profile form. Any other model name works too, as
// long as the plan includes it.
var Models = []string{"claude-opus-5-6", "claude-sonnet-5-6", "claude-fable-5-2", "claude-haiku-5-5"}

type provider struct {
	rt  *Runtime
	cfg Config
}

// NewProvider returns a provider that answers through the claude CLI.
func (rt *Runtime) NewProvider(cfg Config) (llm.Provider, error) {
	if strings.TrimSpace(cfg.Model) == "" || strings.HasPrefix(cfg.Model, "-") {
		return nil, errors.New("claude code: invalid model name")
	}
	return &provider{rt: rt, cfg: cfg}, nil
}

func fingerprint(cfg Config, req llm.CompletionRequest) (string, error) {
	data, err := json.Marshal([]any{cfg.Model, cfg.Effort, req.System, req.Tools, req.MaxTokens})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// open returns a claude process that is working on req: the one that holds the
// conversation, or a new one.
func (p *provider) open(ctx context.Context, req llm.CompletionRequest) (*session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(req.Messages) == 0 {
		return nil, errors.New("claude code: the request has no messages")
	}
	fp, err := fingerprint(p.cfg, req)
	if err != nil {
		return nil, err
	}
	// Without tools a call is a summary or another single question: nothing
	// will continue it.
	id := transcript.SessionIDFrom(ctx)
	if len(req.Tools) == 0 {
		id = ""
	}
	if id != "" {
		s, c := p.rt.resume(id, fp, func(s *session) (continuation, bool) { return continues(s.seen, s.reply, s.pending, req.Messages) })
		if s != nil {
			s.seen, s.pending = digestMessages(req.Messages), nil
			for _, a := range c.answers {
				s.bridge.answer(a.id, a.text, a.isError)
			}
			if c.text == "" || s.send(c.text) == nil {
				return s, nil
			}
			p.rt.discard(s) // it died while idle: start over from the history
		}
	}
	st := p.rt.Status(ctx, false)
	switch {
	case st.State == SignedOut:
		return nil, ErrNotSignedIn
	case st.Reason == ReasonNoBinary:
		return nil, errors.New("claude code: the claude CLI is not installed on the server")
	}
	email := st.Email
	if st.State == Unknown {
		// claude tells the model the address, so a process whose address is not
		// known could not be kept from repeating it.
		if email = p.rt.accountEmail(); email == "" {
			return nil, errors.New("claude code: the login could not be checked; try again")
		}
	}
	dir, err := p.rt.prepareDir()
	if err != nil {
		return nil, err
	}
	s := &session{id: id, fingerprint: fp, busy: true, email: email, seen: digestMessages(req.Messages), quit: make(chan struct{})}
	if err := p.rt.reserve(ctx, s); err != nil {
		return nil, err
	}
	s.server = p.rt.server
	if err := s.start(p.rt, dir, p.cfg, req); err != nil {
		p.rt.discard(s)
		return nil, err
	}
	if err := s.send(firstMessage(req.Messages)); err != nil {
		p.rt.discard(s)
		return nil, err
	}
	return s, nil
}

func (p *provider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		s, err := p.open(ctx, req)
		if err != nil {
			yield(llm.StreamEvent{}, err)
			return
		}
		t := &turn{s: s, idle: p.cfg.IdleTimeout, yield: yield, text: newRedactor(s.email), thinking: newRedactor(s.email)}
		keep := false
		defer func() { // also when the consumer panics
			if keep {
				p.rt.release(s)
			} else {
				p.rt.discard(s)
			}
		}()
		err = t.run(ctx)
		s.reply = t.reply.String()
		keep = err == nil && t.reusable && s.id != ""
		if err != nil && !t.stopped {
			if errors.Is(err, errNotSignedInNow) {
				p.rt.status.forget()
				err = ErrNotSignedIn
			}
			yield(llm.StreamEvent{}, err)
		}
	}
}

func (p *provider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	acc := llm.NewAccumulator()
	for ev, err := range p.Stream(ctx, req) {
		if err != nil {
			return llm.Message{}, "", acc.Usage, err
		}
		acc.Add(ev)
	}
	return acc.Message(), acc.StopReason, acc.Usage, nil
}

var (
	errConsumerStopped = errors.New("consumer stopped")
	errNotSignedInNow  = errors.New("not signed in")
)

// turn reads one model reply from claude.
type turn struct {
	s     *session
	idle  time.Duration
	yield func(llm.StreamEvent, error) bool

	text, thinking *redactor
	block          string // type of the open content block
	input          strings.Builder
	reply          strings.Builder // the text passed on
	toolIndex      int
	stopReason     string
	started        bool // something of this reply was passed on
	limit          bool // the plan's usage limit was reported as reached
	failure        *apiFailure

	stopped  bool // the consumer wants no more
	reusable bool
}

func (t *turn) emit(ev llm.StreamEvent) error {
	if !t.yield(ev, nil) {
		t.stopped = true
		return errConsumerStopped
	}
	return nil
}

func (t *turn) run(ctx context.Context) error {
	var timeout <-chan time.Time
	var timer *time.Timer
	if t.idle > 0 {
		timer = time.NewTimer(t.idle)
		defer timer.Stop()
		timeout = timer.C
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout:
			return fmt.Errorf("claude code: no response for %s", t.idle)
		case ev, ok := <-t.s.events:
			if !ok {
				if t.failure != nil {
					return t.fail()
				}
				if msg := newRedactor(t.s.email).clean(t.s.stderr.String()); msg != "" {
					return fmt.Errorf("claude code: the claude process stopped: %s", msg)
				}
				return errors.New("claude code: the claude process stopped")
			}
			if timer != nil {
				timer.Reset(t.idle)
			}
			done, err := t.handle(&ev)
			if done || err != nil {
				return err
			}
		}
	}
}

func (t *turn) fail() error {
	f := *t.failure
	f.limit = f.limit || (t.limit && (f.kind == "rate_limit" || f.status == 429))
	f.text = newRedactor(t.s.email).clean(f.text)
	if err := f.err(); !errors.Is(err, ErrNotSignedIn) && f.kind != "authentication_failed" {
		return err
	}
	return errNotSignedInNow
}

func (t *turn) handle(ev *event) (done bool, err error) {
	switch ev.Type {
	case "rate_limit_event":
		if ev.RateLimit.Status == "rejected" && ev.RateLimit.ResetsAt > 0 {
			t.limit = true
		}
	case "assistant": // relevant only as an error report
		t.failure = &apiFailure{kind: ev.Error, status: ev.APIErrorStatus, text: ev.text()}
	case "result":
		if ev.IsError || t.failure != nil {
			if t.failure == nil {
				t.failure = &apiFailure{}
			}
			if t.failure.status == 0 {
				t.failure.status = ev.APIErrorStatus
			}
			if ev.Result != "" {
				t.failure.text = ev.Result
			}
			return true, t.fail()
		}
		if t.stopReason == "" {
			return true, errors.New("claude code: claude ended the turn without a reply")
		}
		t.reusable = true
		return true, nil
	case "stream_event":
		return t.handleStream(ev)
	}
	return false, nil
}

func (t *turn) handleStream(ev *event) (done bool, err error) {
	e := &ev.Event
	switch e.Type {
	case "message_start":
		if t.started || t.stopReason != "" {
			// claude asked the model again by itself. Its second reply cannot be
			// appended to the first.
			return true, errors.New("claude code: status 502: the reply was interrupted")
		}
		u := e.Message.Usage.norm()
		u.OutputTokens = 0 // a placeholder; message_delta has the count
		return false, t.emit(llm.StreamEvent{Type: llm.SEMessageStart, Usage: u})
	case "content_block_start":
		t.block = e.Block.Type
		if t.block == "tool_use" {
			t.started = true
			t.input.Reset()
			t.s.pending = append(t.s.pending, e.Block.ID)
			t.toolIndex++
			return false, t.emit(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: e.Block.ID, ToolName: t.s.bridge.toolName(e.Block.Name), ToolIndex: t.toolIndex - 1})
		}
		if e.Block.Text != "" {
			return false, t.emitText(llm.SETextDelta, t.text.write(e.Block.Text))
		}
	case "content_block_delta":
		switch e.Delta.Type {
		case "text_delta":
			return false, t.emitText(llm.SETextDelta, t.text.write(e.Delta.Text))
		case "thinking_delta":
			return false, t.emitText(llm.SEThinkingDelta, t.thinking.write(e.Delta.Thinking))
		case "input_json_delta":
			t.input.WriteString(e.Delta.PartialJSON)
		}
		// Thinking signatures stay here: they bind a reply to this login and
		// would be refused when the history goes to another profile.
	case "content_block_stop":
		switch t.block {
		case "text":
			return false, t.emitText(llm.SETextDelta, t.text.flush())
		case "thinking":
			return false, t.emitText(llm.SEThinkingDelta, t.thinking.flush())
		case "tool_use":
			if t.input.Len() > 0 {
				return false, t.emit(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: t.text.clean(t.input.String()), ToolIndex: t.toolIndex - 1})
			}
		}
	case "message_delta":
		t.stopReason = e.Delta.StopReason
		return false, t.emit(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: e.Delta.StopReason, Usage: e.Usage.norm()})
	case "message_stop":
		if err := t.emit(llm.StreamEvent{Type: llm.SEMessageStop}); err != nil {
			return true, err
		}
		switch t.stopReason {
		case "tool_use":
			t.reusable = true
			return true, nil
		case "end_turn", "stop_sequence":
			return false, nil // the result follows
		}
		// max_tokens, refusal and the like: claude would go on by itself, but
		// what happens next is up to ARTEX.
		return true, nil
	}
	return false, nil
}

func (t *turn) emitText(typ llm.StreamEventType, s string) error {
	if s == "" {
		return nil
	}
	t.started = true
	if typ == llm.SETextDelta {
		t.reply.WriteString(s)
	}
	return t.emit(llm.StreamEvent{Type: typ, Text: s})
}
