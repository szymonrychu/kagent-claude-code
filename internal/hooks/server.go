// Package hooks is the loopback HTTP server that Claude Code's http hooks call. Claude POSTs the
// hook JSON and reads the JSON answer; observers see every event and a pluggable Decider answers
// PreToolUse (allow, deny or ask), failing closed.
package hooks

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Hook events the server serves.
const (
	SessionStart       = "SessionStart"
	UserPromptSubmit   = "UserPromptSubmit"
	PreToolUse         = "PreToolUse"
	PostToolUse        = "PostToolUse"
	PostToolUseFailure = "PostToolUseFailure"
	Stop               = "Stop"
)

// Events lists every served event.
var Events = []string{SessionStart, UserPromptSubmit, PreToolUse, PostToolUse, PostToolUseFailure, Stop}

// MaxBodyBytes caps a hook request body.
const MaxBodyBytes = 4 << 20

// Behavior is a PreToolUse permission decision.
type Behavior string

// Decisions; the zero Behavior means no opinion.
const (
	Allow Behavior = "allow"
	Deny  Behavior = "deny"
	Ask   Behavior = "ask"
)

// Payload is the part of the hook JSON the harness reads; Raw keeps the whole document.
type Payload struct {
	Event                string          `json:"hook_event_name"`
	SessionID            string          `json:"session_id"`
	TranscriptPath       string          `json:"transcript_path"`
	Cwd                  string          `json:"cwd"`
	Prompt               string          `json:"prompt"`
	ToolName             string          `json:"tool_name"`
	ToolInput            json.RawMessage `json:"tool_input"`
	ToolUseID            string          `json:"tool_use_id"`
	ToolResponse         json.RawMessage `json:"tool_response"`
	LastAssistantMessage string          `json:"last_assistant_message"`
	StopHookActive       bool            `json:"stop_hook_active"`
	Source               string          `json:"source"`
	Raw                  json.RawMessage `json:"-"`
}

// Handler observes one event. For events other than PreToolUse its error is only logged.
type Handler func(ctx context.Context, p Payload) error

// Decision answers a PreToolUse hook. The zero Decision means no opinion.
type Decision struct {
	Behavior Behavior
	Reason   string
	// UpdatedInput replaces the tool input of an allowed call (nil keeps it).
	UpdatedInput map[string]any
}

// Decider decides a PreToolUse call and may block until it can; ctx ends when Claude gives up on
// the request or the server closes. An error is answered with a deny (fail closed).
type Decider func(ctx context.Context, p Payload) (Decision, error)

// Server serves hook requests on 127.0.0.1.
type Server struct {
	token    string
	listener net.Listener
	srv      *http.Server
	ctx      context.Context
	cancel   context.CancelFunc

	mu       sync.RWMutex
	handlers map[string][]Handler
	decider  Decider
	maxBody  int64
}

// GenerateToken returns a random bearer token.
func GenerateToken() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// NewServer starts a server on a free loopback port. Requests need "Authorization: Bearer token".
func NewServer(token string) (*Server, error) {
	if token == "" {
		return nil, errors.New("hooks: empty token")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{token: token, listener: l, ctx: ctx, cancel: cancel, handlers: map[string][]Handler{}, maxBody: MaxBodyBytes}
	s.srv = &http.Server{
		Handler:           http.HandlerFunc(s.serve),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	go func() { _ = s.srv.Serve(l) }()
	return s, nil
}

// Token is the bearer token Claude must present.
func (s *Server) Token() string { return s.token }

// URL is the address of event's hook endpoint.
func (s *Server) URL(event string) string {
	return fmt.Sprintf("http://%s/hooks/%s", s.listener.Addr(), event)
}

// Handle registers an observer for event; observers run in registration order.
func (s *Server) Handle(event string, h Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handlers[event] = append(s.handlers[event], h)
}

// SetDecider sets the PreToolUse decision function (none: no opinion).
func (s *Server) SetDecider(d Decider) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.decider = d
}

// Close stops the server, cancelling blocked requests.
func (s *Server) Close() {
	s.cancel()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.srv.Shutdown(ctx); err != nil {
		_ = s.srv.Close()
	}
}

func (s *Server) authorized(r *http.Request) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	event, ok := strings.CutPrefix(r.URL.Path, "/hooks/")
	if !ok || !knownEvent(event) {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.mu.RLock()
	limit := s.maxBody
	s.mu.RUnlock()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooBig *http.MaxBytesError
		switch {
		case errors.As(err, &tooBig) && event == PreToolUse:
			// An HTTP error is non-blocking for Claude Code, so the call would run: deny it.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(decisionJSON(Decision{Behavior: Deny, Reason: "The tool call is too large for the approval hook."}))
		case errors.As(err, &tooBig):
			http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		default:
			http.Error(w, "bad request", http.StatusBadRequest)
		}
		return
	}
	var p Payload
	if err := json.Unmarshal(body, &p); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	p.Raw = body
	p.Event = event
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	out := s.dispatch(ctx, p)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(out)
}

func knownEvent(event string) bool {
	for _, e := range Events {
		if e == event {
			return true
		}
	}
	return false
}

func (s *Server) dispatch(ctx context.Context, p Payload) []byte {
	s.mu.RLock()
	handlers := append([]Handler(nil), s.handlers[p.Event]...)
	decider := s.decider
	s.mu.RUnlock()
	for _, h := range handlers {
		if err := safely(func() error { return h(ctx, p) }); err != nil {
			slog.Warn("hook handler failed", "event", p.Event, "err", err)
		}
	}
	if p.Event != PreToolUse || decider == nil {
		return []byte("{}")
	}
	var d Decision
	err := safely(func() (err error) { d, err = decider(ctx, p); return })
	if err != nil {
		slog.Warn("pre-tool-use decision failed, denying", "tool", p.ToolName, "err", err)
		d = Decision{Behavior: Deny, Reason: "tool approval failed: " + err.Error()}
	}
	return decisionJSON(d)
}

// safely runs fn, turning a panic into an error.
func safely(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return fn()
}

func decisionJSON(d Decision) []byte {
	if d.Behavior == "" {
		return []byte("{}")
	}
	type output struct {
		HookEventName            string   `json:"hookEventName"`
		PermissionDecision       Behavior `json:"permissionDecision"`
		PermissionDecisionReason string   `json:"permissionDecisionReason,omitempty"`
		UpdatedInput             any      `json:"updatedInput,omitempty"`
	}
	out := output{HookEventName: PreToolUse, PermissionDecision: d.Behavior, PermissionDecisionReason: d.Reason}
	if d.UpdatedInput != nil {
		out.UpdatedInput = d.UpdatedInput
	}
	b, _ := json.Marshal(struct {
		Out output `json:"hookSpecificOutput"`
	}{out})
	return b
}

// SetMaxBody sets the request body limit (default MaxBodyBytes).
func (s *Server) SetMaxBody(n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxBody = n
}
