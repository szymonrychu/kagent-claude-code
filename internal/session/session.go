// Package session drives one interactive Claude Code in a PTY (never `claude -p`): boot, boot
// dialogs, readiness, turns, message lanes, interrupt, fatal-screen detection and crash relaunch.
//
// A Session is a state machine booting -> ready <-> busy, plus stopping, stopped and dead. The
// screen (PTY output) is used only to get through boot and to spot fatal errors and open dialogs;
// turn results come from the Stop hook and the transcript.
package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/szymonrychu/kagent-claude-code/internal/hooks"
	"github.com/szymonrychu/kagent-claude-code/internal/pty"
	"github.com/szymonrychu/kagent-claude-code/internal/transcript"
)

// State is the lifecycle state of a session.
type State string

// States.
const (
	StateBooting  State = "booting"
	StateReady    State = "ready"
	StateBusy     State = "busy"
	StateStopping State = "stopping"
	StateStopped  State = "stopped"
	StateDead     State = "dead"
)

// Lane is how a message typed into a running turn reaches the model.
type Lane string

const (
	// LaneRegular queues the message: Claude takes it at the next tool boundary (Enter).
	LaneRegular Lane = "regular"
	// LaneInterrupt hands it over now (Ctrl+Enter).
	LaneInterrupt Lane = "interrupt"
)

// Errors returned by Submit, Deliver and Interrupt.
var (
	ErrNotReady     = errors.New("session: not ready")
	ErrBusy         = errors.New("session: a turn is running")
	ErrNoTurn       = errors.New("session: no turn is running")
	ErrSlashCommand = errors.New("session: text would run as a slash command")
	ErrDialogOpen   = errors.New("session: a dialog is open")
	ErrDead         = errors.New("session: claude is not running")
	ErrBadLane      = errors.New("session: unknown lane")
)

// BootError says why claude never reached its prompt; Tail is the (redacted) end of the screen.
type BootError struct {
	Code string // boot_timeout, boot_exited, spawn_failed or stopped
	Tail string
}

func (e *BootError) Error() string { return "session: boot failed: " + e.Code + ": " + e.Tail }

type outcome string

const (
	outCompleted   outcome = "completed"
	outFailed      outcome = "failed"
	outInterrupted outcome = "interrupted"
)

type turn struct {
	id       string
	text     string
	typed    string // squashed prompt and message texts, to tell fatal patterns apart from echoes
	lastText string
	timer    *time.Timer
	ended    bool
}

type message struct {
	id        string
	text      string
	turn      *turn
	delivered bool
	dropped   bool
}

type pendingInterrupt struct {
	turn     *turn
	seen     chan struct{} // closed when the transcript shows the interrupt line
	finished chan struct{}
	seenOnce sync.Once
	how      outcome // how the turn ends
	reason   string
}

// Session is one Claude Code process and its conversation. Create with New, then Start.
type Session struct {
	cfg  Config
	ring *pty.Ring
	disp *dispatcher
	tail *transcript.Tailer

	scanMu  sync.Mutex // guards the scanners
	fatal   *pty.Scanner
	dialogs *pty.Scanner

	mu               sync.Mutex
	state            State
	proc             *pty.Process
	gen              int
	cur              *turn
	restarts         int
	sessionStartSeen bool
	claudeSID        string
	lastMarker       string
	dialogOpen       bool
	queued           map[string]*message
	pending          *pendingInterrupt
	stopping         bool
	seenUsage        map[string]bool

	done     chan struct{}
	doneOnce sync.Once
	tailOnce sync.Once
	tailStop chan struct{}
}

// New returns a Session for cfg; nothing runs until Start.
func New(cfg Config) (*Session, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	s := &Session{
		cfg:       cfg,
		ring:      pty.NewRing(pty.DefaultRingSize),
		disp:      newDispatcher(cfg.Listener),
		fatal:     pty.NewScanner(cfg.FatalPatterns),
		dialogs:   pty.NewScanner(cfg.DialogPatterns),
		state:     StateBooting,
		queued:    map[string]*message{},
		seenUsage: map[string]bool{},
		done:      make(chan struct{}),
		tailStop:  make(chan struct{}),
	}
	if cfg.Hooks != nil {
		cfg.Hooks.Handle(hooks.SessionStart, s.onSessionStart)
		cfg.Hooks.Handle(hooks.UserPromptSubmit, s.onUserPromptSubmit)
		cfg.Hooks.Handle(hooks.PostToolUse, s.onToolDone)
		cfg.Hooks.Handle(hooks.PostToolUseFailure, s.onToolDone)
		cfg.Hooks.Handle(hooks.Stop, s.onStop)
	}
	return s, nil
}

// State returns the current state.
func (s *Session) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// Done is closed once the session is stopped or dead.
func (s *Session) Done() <-chan struct{} { return s.done }

// Tail returns the redacted end of the screen, for diagnostics.
func (s *Session) Tail(n int) string { return s.cfg.Redactor.Redact(s.ring.Tail(n)) }

// ClaudeSessionID is the session id Claude reported (the configured one before that).
func (s *Session) ClaudeSessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.knownSID()
}

func (s *Session) knownSID() string {
	if s.claudeSID != "" {
		return s.claudeSID
	}
	return s.cfg.SessionID
}

func (s *Session) emit(e Event) { s.disp.emit(e) }

func newID(prefix string) string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return prefix + "-" + hex.EncodeToString(b)
}

func (s *Session) transcriptPath() string {
	return transcript.Locate(s.cfg.ConfigDir, s.cfg.SessionID, s.cfg.ProjectDirName)
}

func (s *Session) argv(resume bool) []string {
	argv := []string{s.cfg.Claude}
	if s.cfg.Model != "" {
		argv = append(argv, "--model", s.cfg.Model)
	}
	if resume {
		argv = append(argv, "--resume", s.cfg.SessionID)
	} else {
		argv = append(argv, "--session-id", s.cfg.SessionID)
	}
	return append(argv, s.cfg.ExtraArgs...)
}

func (s *Session) env() []string {
	return append(append([]string(nil), s.cfg.Env...),
		"TERM=xterm-256color",
		"CLAUDE_CONFIG_DIR="+s.cfg.ConfigDir,
		"CLAUDE_CODE_PROJECT_DIR_NAME="+s.cfg.ProjectDirName,
	)
}

// Start launches claude and returns once it is ready at its prompt, or with a *BootError after
// the second failed launch.
func (s *Session) Start(ctx context.Context) error {
	tail := transcript.NewTailer(transcript.TailerOptions{
		Path:     s.transcriptPath,
		OnEvents: s.onTranscript,
		Poll:     s.cfg.Timings.TranscriptPoll,
		Redactor: s.cfg.Redactor,
		FromEnd:  s.transcriptPath() != "", // a resumed session's history is not ours
	})
	s.mu.Lock()
	s.tail = tail
	s.mu.Unlock()
	go tail.Run(s.tailStop)
	return s.boot(ctx)
}

// boot launches claude (a relaunch once when it never gets ready) and waits for ready.
func (s *Session) boot(ctx context.Context) error {
	var code, tail string
	for attempt := 0; attempt < 2; attempt++ {
		s.mu.Lock()
		stopping := s.stopping
		s.mu.Unlock()
		if stopping || ctx.Err() != nil {
			return &BootError{Code: "stopped"}
		}
		if attempt > 0 {
			slog.Warn("claude did not boot, relaunching once", "reason", code)
		}
		base := s.ring.Written() // the ring keeps its count across launches
		proc, err := s.spawn(s.transcriptPath() != "")
		if err != nil {
			s.die("spawn_failed")
			return &BootError{Code: "spawn_failed", Tail: s.cfg.Redactor.Redact(err.Error())}
		}
		code = s.bootWait(ctx, proc, base)
		if code == "ready" {
			s.mu.Lock()
			if s.stopping {
				s.mu.Unlock()
				return &BootError{Code: "stopped"}
			}
			s.state = StateReady
			if s.cur != nil {
				s.state = StateBusy
			}
			s.emit(Event{Type: EventSessionStarted, ClaudeSessionID: s.knownSID()})
			s.mu.Unlock()
			return nil
		}
		if code == "stopped" {
			return &BootError{Code: "stopped"}
		}
		tail = s.Tail(800)
		proc.Close(time.Second)
	}
	s.die(code)
	return &BootError{Code: code, Tail: tail}
}

func (s *Session) die(reason string) {
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return
	}
	s.state = StateDead
	s.emit(Event{Type: EventSessionDead, Reason: reason})
	s.mu.Unlock()
	s.finish()
	s.release()
}

// release stops the tailer and, once the queued events are delivered, the dispatcher. Safe to
// call more than once (die, Stop).
func (s *Session) release() {
	s.tailOnce.Do(func() { close(s.tailStop) })
	s.disp.close()
}

func (s *Session) finish() { s.doneOnce.Do(func() { close(s.done) }) }

func (s *Session) spawn(resume bool) (*pty.Process, error) {
	s.ring.Reset()
	s.scanMu.Lock()
	s.fatal.Reset()
	s.dialogs.Reset()
	s.scanMu.Unlock()
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return nil, errors.New("session is stopping")
	}
	s.gen++
	gen := s.gen
	s.sessionStartSeen = false
	s.dialogOpen = false
	s.mu.Unlock()
	t := s.cfg.Timings
	proc, err := pty.Start(pty.Options{
		Argv: s.argv(resume), Env: s.env(), Dir: s.cfg.Workdir, Ring: s.ring,
		OnOutput:    func(b []byte) { s.onOutput(gen, b) },
		OnExit:      func(code int) { s.onExit(gen, code) },
		SubmitDelay: t.SubmitDelay, ClearGap: t.ClearGap, EscSpacing: t.EscSpacing,
	})
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.stopping { // Stop ran between the check above and the launch
		s.mu.Unlock()
		proc.Close(time.Second)
		return nil, errors.New("session is stopping")
	}
	s.proc = proc
	s.mu.Unlock()
	slog.Info("launched claude", "pid", proc.Pid(), "resume", resume)
	return proc, nil
}

// bootWait waits for output past base (the ring count before the launch) and returns ready, boot_timeout, boot_exited or stopped.
func (s *Session) bootWait(ctx context.Context, proc *pty.Process, base int64) string {
	t := s.cfg.Timings
	start := time.Now()
	deadline := start.Add(t.BootTimeout)
	lastWritten, lastChange := s.ring.Written(), start
	answered := map[string]bool{}
	for {
		s.mu.Lock()
		stopping, seen := s.stopping, s.sessionStartSeen
		s.mu.Unlock()
		switch {
		case stopping || ctx.Err() != nil:
			return "stopped"
		case !proc.Alive():
			return "boot_exited"
		case time.Now().After(deadline):
			return "boot_timeout"
		}
		answeredOne := false
		for _, d := range s.cfg.Dialogs {
			if !answered[d] && s.ring.Contains(d) {
				answered[d] = true
				slog.Info("answering boot dialog", "dialog", d)
				if !sleepOr(proc, t.DialogDelay) || proc.Write([]byte(pty.KeyDown)) != nil ||
					!sleepOr(proc, t.KeyGap) || proc.Write([]byte(pty.KeyEnter)) != nil {
					break
				}
				lastWritten, lastChange = s.ring.Written(), time.Now()
				answeredOne = true
				break
			}
		}
		if answeredOne {
			continue
		}
		now := time.Now()
		if w := s.ring.Written(); w != lastWritten {
			lastWritten, lastChange = w, now
		}
		marker := false
		for _, m := range s.cfg.ReadyMarkers {
			if s.ring.Contains(m) {
				marker = true
				break
			}
		}
		// Silence before the first byte is a slow start, not a ready prompt.
		quiet := lastWritten > base && now.Sub(lastChange) >= t.IdleReady
		if (marker || quiet || seen) && now.Sub(start) >= t.MinBoot {
			return "ready"
		}
		select {
		case <-time.After(t.Poll):
		case <-ctx.Done():
		case <-proc.Done():
		}
	}
}

func sleepOr(proc *pty.Process, d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-proc.Done():
		return false
	}
}

// --- screen ---

func (s *Session) onOutput(gen int, data []byte) {
	text := string(data)
	s.scanMu.Lock()
	s.mu.Lock()
	current := gen == s.gen
	s.mu.Unlock()
	if !current {
		s.scanMu.Unlock()
		return
	}
	fatal := s.fatal.Feed(text)
	dialog := s.dialogs.Feed(text)
	s.scanMu.Unlock()
	if len(dialog) > 0 {
		s.mu.Lock()
		for _, pattern := range dialog {
			// A prompt or message that quotes the pattern is echoed on screen; that is not a dialog.
			if s.cur == nil || !strings.Contains(s.cur.typed, pty.Squash(pattern)) {
				s.dialogOpen = true
			}
		}
		s.mu.Unlock()
	}
	for _, pattern := range fatal {
		s.onFatal(pattern)
	}
}

func (s *Session) onFatal(pattern string) {
	s.mu.Lock()
	t := s.cur
	// A prompt that quotes the pattern is echoed on screen; that is not the error.
	if t == nil || strings.Contains(t.typed, pty.Squash(pattern)) {
		s.mu.Unlock()
		return
	}
	slog.Warn("fatal pattern on screen", "pattern", pattern)
	s.endTurnLocked(t, outFailed, "", pattern)
	s.mu.Unlock()
}

func (s *Session) onExit(gen int, code int) {
	s.mu.Lock()
	if gen != s.gen || s.stopping || (s.state != StateReady && s.state != StateBusy) {
		s.mu.Unlock()
		return // a booting claude is seen by bootWait
	}
	slog.Warn("claude exited unexpectedly", "code", code, "tail", s.Tail(300))
	if t := s.cur; t != nil {
		s.endTurnLocked(t, outFailed, "", "claude_exited")
	}
	s.dropMessagesLocked("claude_exited")
	proc := s.proc
	if s.restarts >= s.cfg.MaxRestarts {
		s.state = StateDead
		s.emit(Event{Type: EventSessionDead, Reason: "claude_exited"})
		s.mu.Unlock()
		s.finish()
		s.release()
		go proc.Close(time.Second) // leftover members of the process group
		return
	}
	s.restarts++
	s.state = StateBooting
	s.mu.Unlock()
	go func() {
		proc.Close(time.Second) // leftover members of the old process group
		if err := s.boot(context.Background()); err != nil {
			slog.Error("relaunch failed", "err", err)
		}
	}()
}

// --- hooks ---

func (s *Session) onSessionStart(_ context.Context, p hooks.Payload) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessionStartSeen = true
	if p.SessionID != "" {
		s.claudeSID = p.SessionID
	}
	return nil
}

func (s *Session) onUserPromptSubmit(_ context.Context, p hooks.Payload) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m, _ := transcript.Markers(p.Prompt); m != "" {
		s.lastMarker = m
	}
	s.dialogOpen = false
	return nil
}

func (s *Session) onToolDone(context.Context, hooks.Payload) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dialogOpen = false
	return nil
}

func (s *Session) onStop(_ context.Context, p hooks.Payload) error {
	s.mu.Lock()
	tail := s.tail
	s.mu.Unlock()
	if tail != nil {
		tail.Flush() // deliver the turn's transcript records before it ends
	}
	s.mu.Lock()
	t := s.cur
	switch {
	case t == nil:
		s.mu.Unlock()
		return nil
	case p.SessionID != "" && p.SessionID != s.knownSID():
		s.mu.Unlock()
		slog.Info("ignoring Stop of another session", "session", p.SessionID)
		return nil
	case s.lastMarker != "" && s.lastMarker != t.id:
		s.mu.Unlock()
		slog.Info("ignoring stale Stop", "marker", s.lastMarker, "turn", t.id)
		return nil
	}
	final := p.LastAssistantMessage
	if final == "" {
		final = t.lastText
	}
	s.endTurnLocked(t, outCompleted, s.cfg.Redactor.Redact(final), "")
	s.mu.Unlock()
	return nil
}

// --- transcript ---

func (s *Session) onTranscript(events []transcript.Event) {
	for _, ev := range events {
		if ev.Sidechain {
			continue
		}
		s.mu.Lock()
		t := s.cur
		switch ev.Kind {
		case transcript.UserPrompt:
			if ev.TurnMarker != "" {
				s.lastMarker = ev.TurnMarker
			}
			s.messageReadLocked(ev.MessageMarker)
		case transcript.AssistantText:
			if t != nil {
				t.lastText = ev.Text
				s.emit(Event{Type: EventAssistantText, TurnID: t.id, Text: ev.Text, Model: ev.Model})
			}
		case transcript.ToolUse:
			if t != nil {
				s.emit(Event{Type: EventToolCall, TurnID: t.id, ToolID: ev.ToolID, ToolName: ev.ToolName, Input: ev.Input})
			}
		case transcript.ToolResult:
			s.dialogOpen = false
			if t != nil {
				s.emit(Event{Type: EventToolResult, TurnID: t.id, ToolID: ev.ToolID, IsError: ev.IsError, Text: ev.Text})
			}
		case transcript.UsageEvent:
			if t != nil && !s.seenUsage[ev.MessageID] {
				s.seenUsage[ev.MessageID] = true
				s.emit(Event{Type: EventUsage, TurnID: t.id, MessageID: ev.MessageID, Model: ev.Model, Usage: ev.Usage})
			}
		case transcript.Interrupted:
			s.dialogOpen = false
			s.onInterruptLineLocked()
		}
		s.mu.Unlock()
	}
}

// messageReadLocked: the transcript shows the marker of a message typed into a turn. Read while a
// turn runs, the model took it within that turn. Read on a ready session, Claude ran it as a turn
// of its own after the turn it was typed into ended: it becomes the running turn, so the next Stop
// completes it.
func (s *Session) messageReadLocked(id string) {
	m := s.queued[id]
	if id == "" || m == nil || m.delivered || m.dropped {
		return
	}
	switch {
	case s.cur != nil:
		m.delivered = true
		delete(s.queued, id)
		s.emit(Event{Type: EventMessageDelivered, MessageID: m.id, TurnID: s.cur.id})
	case s.state == StateReady:
		m.delivered = true
		delete(s.queued, id)
		t := s.startTurnLocked(m.text)
		s.lastMarker = t.id // the Stop of this turn names it by this marker
		s.emit(Event{Type: EventMessageDelivered, MessageID: m.id, TurnID: t.id, NewTurn: true})
		s.emit(Event{Type: EventTurnStarted, TurnID: t.id, Text: m.text})
	}
}

// onInterruptLineLocked: the transcript shows an interrupt. A pending Interrupt() ends the turn
// itself; otherwise the turn ends here.
func (s *Session) onInterruptLineLocked() {
	t := s.cur
	if t == nil {
		return
	}
	if p := s.pending; p != nil && p.turn == t {
		// End the turn now: what claude runs next (a queued message) must not be read into it.
		s.endTurnLocked(t, p.how, "", p.reason)
		p.seenOnce.Do(func() { close(p.seen) })
		return
	}
	s.endTurnLocked(t, outInterrupted, "", "")
}

// --- turns ---

// endTurnLocked finishes t and emits the dropped messages, then the turn's own event. Claude sends
// what is still queued when a turn ends, so the messages typed into t stay (their marker may still
// be read as a turn of its own); those of earlier turns never reached the model and are dropped.
func (s *Session) endTurnLocked(t *turn, how outcome, final, reason string) {
	if t.ended {
		return
	}
	t.ended = true
	if t.timer != nil {
		t.timer.Stop()
	}
	if s.cur == t {
		s.cur = nil
	}
	if s.state == StateBusy {
		s.state = StateReady
	}
	s.dialogOpen = false
	s.seenUsage = map[string]bool{}
	dropReason := "not_delivered"
	if reason == "claude_exited" {
		dropReason = reason
	}
	for id, m := range s.queued {
		if m.turn != t && !m.delivered && !m.dropped {
			m.dropped = true
			delete(s.queued, id)
			s.emit(Event{Type: EventMessageDropped, MessageID: m.id, TurnID: m.turn.id, Reason: dropReason})
		}
	}
	switch how {
	case outCompleted:
		s.emit(Event{Type: EventTurnCompleted, TurnID: t.id, Text: final})
	case outInterrupted:
		s.emit(Event{Type: EventTurnInterrupted, TurnID: t.id})
	default:
		s.emit(Event{Type: EventTurnFailed, TurnID: t.id, Reason: reason})
	}
}

// dropMessagesLocked gives up on every message not read yet and emits their events.
func (s *Session) dropMessagesLocked(reason string) {
	for id, m := range s.queued {
		if !m.delivered && !m.dropped {
			m.dropped = true
			s.emit(Event{Type: EventMessageDropped, MessageID: m.id, TurnID: m.turn.id, Reason: reason})
		}
		delete(s.queued, id)
	}
}

// beginTurn takes the slot for text. The caller then types it.
func (s *Session) beginTurn(text string) (*turn, error) {
	if _, _, ok := SlashCommand(text); ok {
		return nil, ErrSlashCommand
	}
	s.mu.Lock()
	switch {
	case s.state == StateBusy || s.cur != nil:
		s.mu.Unlock()
		return nil, ErrBusy
	case s.state != StateReady:
		s.mu.Unlock()
		return nil, ErrNotReady
	}
	t := s.startTurnLocked(text)
	s.emit(Event{Type: EventTurnStarted, TurnID: t.id, Text: text})
	s.mu.Unlock()
	return t, nil
}

// startTurnLocked makes a new turn for text the running one.
func (s *Session) startTurnLocked(text string) *turn {
	t := &turn{id: newID("turn"), text: text, typed: pty.Squash(text)}
	s.cur = t
	s.state = StateBusy
	if max := s.cfg.Timings.TurnMax; max > 0 {
		t.timer = time.AfterFunc(max, func() {
			slog.Warn("turn exceeded its maximum duration", "turn", t.id)
			_ = s.interrupt(context.Background(), t, outFailed, "turn_max_duration")
		})
	}
	return t
}

func (s *Session) isCurrent(t *turn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur == t && s.state == StateBusy
}

// Submit starts a turn with prompt and returns its id once the prompt is typed. It fails with
// ErrNotReady unless the session is ready, ErrBusy while a turn runs and ErrSlashCommand for text
// Claude would parse as a slash command.
func (s *Session) Submit(prompt string) (string, error) {
	t, err := s.beginTurn(prompt)
	if err != nil {
		return "", err
	}
	text := prompt + "\n\n<!-- kagent turn: " + t.id + " -->"
	s.mu.Lock()
	proc := s.proc
	s.mu.Unlock()
	if _, err := proc.SendPrompt(text, pty.KeyEnter, func() bool { return s.isCurrent(t) }); err != nil {
		s.mu.Lock()
		s.endTurnLocked(t, outFailed, "", "claude_exited")
		s.mu.Unlock()
		return "", ErrDead
	}
	return t.id, nil
}

// Delivery says what Deliver did.
type Delivery struct {
	TurnID    string
	MessageID string // empty when the text started a new turn
	NewTurn   bool
}

// Deliver types text into the running turn. On the regular lane Claude queues it to the next tool
// boundary, on the interrupt lane it hands it over now. Delivery is confirmed later by
// EventMessageDelivered, or EventMessageDropped when the turn ends first. On a ready session with
// no turn the text starts a new one. A real dialog (permission prompt, question, usage limit)
// refuses delivery with ErrDialogOpen.
func (s *Session) Deliver(text string, lane Lane) (Delivery, error) {
	return s.deliver("", text, lane)
}

// DeliverInto types text into the running turn turnID and never starts a turn: it fails with
// ErrNoTurn when that turn is not the running one (it ended, or a later one runs).
func (s *Session) DeliverInto(turnID, text string, lane Lane) (Delivery, error) {
	if turnID == "" {
		return Delivery{}, ErrNoTurn
	}
	return s.deliver(turnID, text, lane)
}

// deliver is Deliver; a non-empty turnID restricts it to that running turn.
func (s *Session) deliver(turnID, text string, lane Lane) (Delivery, error) {
	if lane != LaneRegular && lane != LaneInterrupt {
		return Delivery{}, ErrBadLane
	}
	if _, _, ok := SlashCommand(text); ok {
		return Delivery{}, ErrSlashCommand
	}
	s.mu.Lock()
	if turnID != "" && (s.cur == nil || s.cur.id != turnID) {
		s.mu.Unlock()
		return Delivery{}, ErrNoTurn
	}
	if s.state == StateReady && s.cur == nil {
		s.mu.Unlock()
		id, err := s.Submit(text)
		return Delivery{TurnID: id, NewTurn: true}, err
	}
	t := s.cur
	switch {
	case t == nil || s.state != StateBusy:
		s.mu.Unlock()
		return Delivery{}, ErrNotReady
	case s.dialogOpen:
		s.mu.Unlock()
		return Delivery{}, ErrDialogOpen
	}
	m := &message{id: newID("msg"), text: text, turn: t}
	s.queued[m.id] = m
	t.typed += pty.Squash(text)
	proc := s.proc
	s.mu.Unlock()

	key := pty.KeyEnter
	if lane == LaneInterrupt {
		key = pty.KeyCtrlEnter
	}
	guard := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.cur == t && s.state == StateBusy && !s.dialogOpen
	}
	ok, err := proc.SendPrompt(text+"\n\n<!-- kagent message: "+m.id+" -->", key, guard)
	if err != nil || !ok {
		s.mu.Lock()
		delete(s.queued, m.id)
		still, dialog := s.cur == t, s.dialogOpen
		s.mu.Unlock()
		switch {
		case err != nil:
			return Delivery{}, ErrDead
		case still && dialog:
			return Delivery{}, ErrDialogOpen
		default:
			return Delivery{}, ErrBusy
		}
	}
	return Delivery{TurnID: t.id, MessageID: m.id}, nil
}

// Interrupt interrupts the running turn: one ESC, then up to InterruptSettle for the transcript
// interrupt line, then a second ESC. The turn ends as interrupted either way (Claude runs no Stop
// hook for an interrupted turn). It returns ErrNoTurn when no turn runs.
func (s *Session) Interrupt(ctx context.Context) error {
	s.mu.Lock()
	t := s.cur
	s.mu.Unlock()
	if t == nil {
		return ErrNoTurn
	}
	return s.interrupt(ctx, t, outInterrupted, "")
}

func (s *Session) interrupt(ctx context.Context, t *turn, how outcome, reason string) error {
	s.mu.Lock()
	if s.cur != t || s.state != StateBusy {
		s.mu.Unlock()
		return ErrNoTurn
	}
	if p := s.pending; p != nil && p.turn == t {
		s.mu.Unlock()
		select {
		case <-p.finished:
		case <-ctx.Done():
		}
		return nil
	}
	p := &pendingInterrupt{turn: t, seen: make(chan struct{}), finished: make(chan struct{}), how: how, reason: reason}
	s.pending = p
	proc := s.proc
	s.mu.Unlock()

	guard := func() bool { return s.isCurrent(t) }
	if _, err := proc.Escape(guard); err == nil {
		select {
		case <-p.seen:
		case <-time.After(s.cfg.Timings.InterruptSettle):
			slog.Warn("no interrupt line, sending a second ESC", "turn", t.id)
			_, _ = proc.Escape(guard)
		case <-ctx.Done():
		}
	}
	s.mu.Lock()
	s.endTurnLocked(t, how, "", reason)
	if s.pending == p {
		s.pending = nil
	}
	s.mu.Unlock()
	close(p.finished)
	return nil
}

// Stop ends the running turn (failed, session_stopped), closes claude and stops the session.
func (s *Session) Stop() {
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		<-s.done
		return
	}
	s.stopping = true
	s.state = StateStopping
	if t := s.cur; t != nil {
		s.endTurnLocked(t, outFailed, "", "session_stopped")
	}
	s.dropMessagesLocked("session_stopped")
	proc := s.proc
	s.mu.Unlock()
	s.tailOnce.Do(func() { close(s.tailStop) })
	if proc != nil {
		proc.Close(s.cfg.Timings.KillGrace)
	}
	s.mu.Lock()
	s.state = StateStopped
	s.mu.Unlock()
	s.finish()
	s.disp.close()
}
