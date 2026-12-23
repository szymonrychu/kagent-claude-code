package harness

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/szymonrychu/kagent-claude-code/internal/hooks"
	"github.com/szymonrychu/kagent-claude-code/internal/inbox"
	"github.com/szymonrychu/kagent-claude-code/internal/redact"
	"github.com/szymonrychu/kagent-claude-code/internal/session"
	"github.com/szymonrychu/kagent-claude-code/internal/settings"

	"github.com/kagent-dev/kagent/go/harness/runtime"
)

// Errors of the Runner.
var (
	// ErrApprovalPending refuses Deliver while an approval or question waits for the owner.
	ErrApprovalPending = errors.New("harness: an approval is pending; nothing is delivered until it is answered")
	// ErrNoSession means no Claude session is live.
	ErrNoSession = errors.New("harness: no live Claude session")
)

const (
	maxFailureChars = 512
	// pendingTurnMax lets a turn wait a day for an approval (the PreToolUse hook timeout).
	pendingTurnMax = 26 * time.Hour
	interruptWait  = 30 * time.Second
	drainWait      = 5 * time.Second
	deadGrace      = 2 * time.Second

	defaultHookTimeout    = 24 * time.Hour
	defaultApprovalMargin = 5 * time.Minute
	minEventBytes         = 64 << 10
	defaultToolCallWait   = time.Second
)

// RunnerConfig describes the Runner; the adapter fills it from the kagent config.
type RunnerConfig struct {
	// Claude is the claude binary.
	Claude string
	Model  string
	// Workdir is the workspace, ConfigDir Claude's state dir (CLAUDE_CONFIG_DIR), StateDir the
	// durable adapter dir that holds the pending record.
	Workdir, ConfigDir, StateDir string
	// SettingsPath is where the --settings file (hook URLs and token) is written, 0600.
	SettingsPath string
	// ExtraArgs follow the session flags (--settings itself is added by the Runner).
	ExtraArgs []string
	// Env is the whole child environment.
	Env []string
	// APIKey, when set, is pre-approved in .claude.json so Claude does not ask about it.
	APIKey string
	// ProtectedMCP names the MCP servers whose tools need the owner's approval.
	ProtectedMCP []string
	Timings      session.Timings
	// HookTimeout is the PreToolUse hook timeout written to the settings (default 24h). The
	// hold on an approval ends ApprovalMargin before it, because Claude Code runs the tool when an
	// http hook times out.
	HookTimeout    time.Duration
	ApprovalMargin time.Duration
	// MaxEventBytes bounds a hook request body and the pending record (kagent max_event_bytes).
	MaxEventBytes int
	// InterruptGrace is how long an interrupted claude gets before it is killed (kagent
	// interrupt_grace_millis).
	InterruptGrace time.Duration
	// ToolCallWait bounds how long a gated call waits for its ToolCall event to be published
	// before the turn parks (default 1s).
	ToolCallWait time.Duration
	// InboxURL is the any-agents server (ANY_AGENTS_INBOX_URL); empty switches mid-turn messages off.
	InboxURL string
}

// Runner drives one interactive Claude Code session for the Actor's turns. It implements
// runtime/a2a.Runner and PendingRestorer.
type Runner struct {
	cfg       RunnerConfig
	hooks     *hooks.Server
	redactor  *redact.Redactor
	protected map[string]bool

	runMu sync.Mutex // one consumer (Run, Resume, Cancel) at a time

	mu        sync.Mutex
	sess      *session.Session
	sessID    string
	gen       int
	evq       []session.Event
	evWake    chan struct{}
	closed    bool
	active    bool
	aborting  int          // abortTurn calls in flight: hooks arriving now are refused
	pend      *livePending // a hook request waits for the owner
	parked    *pendingTurn // the live PendingTurn handed to the executor
	restored  *pendingTurn // the PendingTurn rebuilt from disk
	pendCh    chan *livePending
	replay    *replayAllow
	task      pendingIdentity
	turnID    string
	lastAt    time.Time
	textSeen  bool
	toolNames map[string]string
	declined  map[string]bool // tool ids the decider denied: their results are declined
	closeOnce sync.Once
	inbox     *inbox.Client // nil: mid-turn messages are off
	inboxTm   inboxTimings
	inboxS    inboxState
	typing    int                 // deliverInto calls in flight: their message is not in typed yet
	tap       func(session.Event) // tests: sees every session event

	// typed holds the messages the poller typed that the transcript has not shown yet (true), or
	// shown before the poller noted them (false).
	typed map[string]bool
}

type pendingIdentity struct {
	taskID, contextID string
	origin            runtime.TraceOrigin
}

// livePending is a PreToolUse hook request held open until the owner answers.
type livePending struct {
	toolID, name string
	input        map[string]any
	answer       chan hooks.Decision
	replay       bool // the hook request ended unanswered: the answer is replayed as a prompt
}

// replayAllow lets exactly one call through without asking, after a restored approval.
type replayAllow struct {
	name  string
	input map[string]any
}

// NewRunner prepares the hook server, the --settings file and .claude.json. Claude is started by
// the first Run.
func NewRunner(cfg RunnerConfig) (*Runner, error) {
	if cfg.Claude == "" {
		cfg.Claude = "claude"
	}
	if cfg.Workdir == "" || cfg.ConfigDir == "" || cfg.StateDir == "" || cfg.SettingsPath == "" {
		return nil, errors.New("harness: Workdir, ConfigDir, StateDir and SettingsPath are required")
	}
	if cfg.Timings.TurnMax == 0 {
		cfg.Timings.TurnMax = pendingTurnMax
	}
	if cfg.HookTimeout <= 0 {
		cfg.HookTimeout = defaultHookTimeout
	}
	if cfg.ApprovalMargin <= 0 {
		cfg.ApprovalMargin = defaultApprovalMargin
	}
	if cfg.ToolCallWait <= 0 {
		cfg.ToolCallWait = defaultToolCallWait
	}
	if cfg.MaxEventBytes <= 0 {
		cfg.MaxEventBytes = hooks.MaxBodyBytes
	}
	cfg.MaxEventBytes = max(cfg.MaxEventBytes, minEventBytes)
	if cfg.Timings.KillGrace == 0 && cfg.InterruptGrace > 0 {
		cfg.Timings.KillGrace = max(cfg.InterruptGrace, time.Second)
	}
	for _, dir := range []string{cfg.Workdir, cfg.ConfigDir, cfg.StateDir, filepath.Dir(cfg.SettingsPath)} {
		if err := ensurePrivateDir(dir); err != nil {
			return nil, err
		}
	}
	if err := settings.SeedClaudeJSON(cfg.ConfigDir, cfg.Workdir, cfg.APIKey); err != nil {
		return nil, fmt.Errorf("seed Claude config: %w", err)
	}
	srv, err := hooks.NewServer(hooks.GenerateToken())
	if err != nil {
		return nil, fmt.Errorf("start hook server: %w", err)
	}
	if err := settings.WriteTimeout(cfg.SettingsPath, srv, int((cfg.HookTimeout+time.Second-1)/time.Second)); err != nil {
		srv.Close()
		return nil, fmt.Errorf("write Claude settings: %w", err)
	}
	r := &Runner{
		cfg: cfg, hooks: srv, redactor: redact.FromEnv(cfg.Env), protected: map[string]bool{},
		evWake: make(chan struct{}, 1), pendCh: make(chan *livePending, 1), toolNames: map[string]string{}, declined: map[string]bool{}, typed: map[string]bool{},
	}
	if cfg.InboxURL != "" {
		r.inbox = inbox.New(inbox.Config{BaseURL: cfg.InboxURL})
		r.inboxTm = defaultInboxTimings()
		r.inboxS.flush = make(chan struct{}, 1)
	}
	for _, name := range cfg.ProtectedMCP {
		r.protected[name] = true
	}
	srv.SetMaxBody(int64(cfg.MaxEventBytes))
	srv.SetDecider(r.decide)
	return r, nil
}

// Close stops the session and the hook server. The pending record stays on disk.
func (r *Runner) Close() error {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		sess := r.sess
		r.sess = nil
		r.mu.Unlock()
		r.answerLive(hooks.Decision{Behavior: hooks.Deny, Reason: denyCanceled})
		if sess != nil {
			sess.Stop()
		}
		r.hooks.Close()
	})
	return nil
}

// --- session events ---

type listener struct {
	r   *Runner
	gen int
}

func (l listener) OnEvent(e session.Event) {
	if l.r.tap != nil {
		l.r.tap(e)
	}
	l.r.mu.Lock()
	if l.gen == l.r.gen && !l.r.closed {
		l.r.evq = append(l.r.evq, e)
	}
	l.r.mu.Unlock()
	select {
	case l.r.evWake <- struct{}{}:
	default:
	}
}

func (r *Runner) pop() (session.Event, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.evq) == 0 {
		return session.Event{}, false
	}
	e := r.evq[0]
	r.evq = r.evq[1:]
	return e, true
}

// ensureSession returns the live session or boots one on sessionID (resumed when its transcript
// exists). booted is true when a new claude was started.
func (r *Runner) ensureSession(ctx context.Context, sessionID string) (sess *session.Session, id string, booted bool, err error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, "", false, errors.New("harness: runner is closed")
	}
	if r.sess != nil {
		select {
		case <-r.sess.Done():
			r.sess = nil
		default:
			s, sid := r.sess, r.sessID
			r.mu.Unlock()
			return s, sid, false, nil
		}
	}
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	r.gen++
	gen := r.gen
	r.evq = nil
	r.mu.Unlock()

	s, err := session.New(session.Config{
		Claude: r.cfg.Claude, Model: r.cfg.Model, SessionID: sessionID,
		ExtraArgs: append([]string{"--settings", r.cfg.SettingsPath}, r.cfg.ExtraArgs...),
		Env:       r.cfg.Env, Workdir: r.cfg.Workdir, ConfigDir: r.cfg.ConfigDir,
		Hooks: r.hooks, Listener: listener{r: r, gen: gen}, Redactor: r.redactor, Timings: r.cfg.Timings,
	})
	if err != nil {
		return nil, "", false, err
	}
	if err := s.Start(ctx); err != nil {
		s.Stop()
		return nil, "", false, fmt.Errorf("start Claude: %w", err)
	}
	r.mu.Lock()
	r.sess, r.sessID = s, sessionID
	r.mu.Unlock()
	return s, sessionID, true, nil
}

// --- Run ---

// Run implements runtime/a2a.Runner: it types the prompt into the live session (booting or
// resuming claude first) and maps the turn's events to sink until the turn ends or parks.
func (r *Runner) Run(ctx context.Context, t runtime.Turn, sink runtime.EventSink) (runtime.Outcome, error) {
	r.runMu.Lock()
	defer r.runMu.Unlock()
	if strings.TrimSpace(t.Prompt) == "" {
		return runtime.Outcome{}, errors.New("claude prompt is required")
	}
	if r.hasPending() {
		return runtime.Outcome{}, ErrApprovalPending
	}
	r.setTask(pendingIdentity{taskID: t.TaskID, contextID: t.ContextID, origin: t.Origin})
	return r.drive(ctx, sink, t.ContinuationID, t.Prompt, nil)
}

// drive boots the session when needed, types prompt and consumes the turn. replay, when set, lets
// one matching call through (a restored approval).
func (r *Runner) drive(ctx context.Context, sink runtime.EventSink, sessionID, prompt string, replay *replayAllow) (out runtime.Outcome, _ error) {
	r.setActive(true)
	stopInbox := func() {}
	defer func() { stopInbox(); r.endActive(out.Pending != nil) }()
	sess, id, booted, err := r.ensureSession(ctx, sessionID)
	if err != nil {
		return runtime.Outcome{}, &startError{err: err}
	}
	if booted {
		if err := sink.SessionStarted(runtime.SessionStarted{ContinuationID: id}); err != nil {
			return runtime.Outcome{}, errors.Join(err, r.abortTurn(sess, sink, ""))
		}
	}
	r.mu.Lock()
	r.replay = replay
	r.textSeen = false
	r.lastAt = time.Now()
	r.turnID = ""
	r.typed = map[string]bool{}
	r.mu.Unlock()
	turnID, err := sess.Submit(prompt)
	if err != nil {
		return runtime.Outcome{}, fmt.Errorf("submit prompt: %w", err)
	}
	r.setTurn(turnID)
	stopInbox = r.startInbox(r.contextID()) // only a running turn takes messages
	return r.consume(ctx, sink, sess, turnID)
}

func (r *Runner) setTurn(id string) {
	r.mu.Lock()
	r.turnID = id
	r.mu.Unlock()
}

func (r *Runner) currentTurn() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.turnID
}

// noteTypedLocked remembers a message the poller typed until the transcript shows it was read.
// r.mu is held.
func (r *Runner) noteTypedLocked(id string) {
	if id == "" {
		return
	}
	if pending, seen := r.typed[id]; seen && !pending { // the event came first
		delete(r.typed, id)
		return
	}
	r.typed[id] = true
}

// noteRead settles a message after its message_delivered or message_dropped event. It reports
// whether the poller had typed it and it was still pending.
func (r *Runner) noteRead(id string) bool {
	if id == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.typed[id] {
		delete(r.typed, id)
		return true
	}
	r.typed[id] = false
	return false
}

// claimRead settles a NewTurn message_delivered event. typed is true when the poller had typed the
// message and it was still pending. hold is true when it is not recorded yet but a deliverInto is
// still in flight (r.typing), so the caller keeps the event and asks again. Otherwise the message
// is noted as read before it was typed, like noteRead.
func (r *Runner) claimRead(id string) (typed, hold bool) {
	if id == "" {
		return false, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.typed[id] {
		delete(r.typed, id)
		return true, false
	}
	if r.typing > 0 {
		return false, true
	}
	r.typed[id] = false
	return false, false
}

// typedPending counts the messages the poller typed that are unread, plus those being typed.
func (r *Runner) typedPending() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := r.typing
	for _, pending := range r.typed {
		if pending {
			n++
		}
	}
	return n
}

// endActive ends the active window. Unless the turn parks, a hook that slipped in since consume
// stopped reading is denied, so no approval stays pending without a reader.
func (r *Runner) endActive(parked bool) {
	r.setActive(false)
	if !parked {
		r.dropPending()
	}
}

func (r *Runner) setActive(v bool) {
	r.mu.Lock()
	r.active = v
	r.mu.Unlock()
}

func (r *Runner) setTask(id pendingIdentity) {
	r.mu.Lock()
	r.task = id
	r.mu.Unlock()
}

func (r *Runner) contextID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.task.contextID
}

func (r *Runner) hasPending() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pend != nil || r.parked != nil
}

// consume maps events of turnID to sink until the turn ends, parks for an approval, the context
// is canceled or the sink fails.
func (r *Runner) consume(ctx context.Context, sink runtime.EventSink, sess *session.Session, turnID string) (runtime.Outcome, error) {
	for follow := 0; ; follow++ {
		out, err := r.consumeTurn(ctx, sink, sess, turnID)
		if err != nil || out.Pending != nil || out.Failure != nil || ctx.Err() != nil {
			return out, err
		}
		if follow >= maxFollowOn && r.typedPending() > 0 {
			// Checked before followOn: it points the poller at the turn it returns.
			slog.Warn("too many follow-on turns; the rest is left to Claude", "limit", maxFollowOn)
			return out, nil
		}
		next, ok := r.followOn(ctx, sess)
		if !ok {
			return out, nil
		}
		turnID = next
		r.mu.Lock()
		r.textSeen = false
		r.mu.Unlock()
	}
}

// followOn waits while messages the poller typed into the finished turn are unread. Claude runs
// them as a turn of its own (message_delivered with NewTurn): that turn is part of the same A2A
// turn, and its id is returned. False when nothing is pending, they were dropped, or nothing
// started within followOnWait.
func (r *Runner) followOn(ctx context.Context, sess *session.Session) (string, bool) {
	timer := time.NewTimer(followOnWait)
	defer timer.Stop()
	dead := sess.Done()
	// NewTurn events of messages whose typing is still being recorded: id -> turn.
	held := map[string]string{}
	for {
		for {
			ev, ok := r.pop()
			if !ok {
				break
			}
			switch ev.Type {
			case session.EventMessageDelivered:
				if !ev.NewTurn {
					r.noteRead(ev.MessageID)
					break
				}
				typed, hold := r.claimRead(ev.MessageID)
				if typed { // only a message the poller typed is followed
					r.setTurn(ev.TurnID)
					return ev.TurnID, true
				}
				if hold {
					held[ev.MessageID] = ev.TurnID
				}
			case session.EventMessageDropped:
				r.noteRead(ev.MessageID)
			}
		}
		// deliverInto has recorded it by now, or it was not the poller's.
		for id, turn := range held {
			typed, hold := r.claimRead(id)
			if typed {
				r.setTurn(turn)
				return turn, true
			}
			if !hold {
				delete(held, id)
			}
		}
		if r.typedPending() == 0 {
			return "", false
		}
		select {
		case <-r.evWake:
		case <-timer.C:
			slog.Warn("a typed message did not start a follow-on turn")
			return "", false
		case <-dead:
			return "", false
		case <-ctx.Done():
			return "", false
		}
	}
}

// consumeTurn is consume for one Claude turn.
func (r *Runner) consumeTurn(ctx context.Context, sink runtime.EventSink, sess *session.Session, turnID string) (runtime.Outcome, error) {
	dead := sess.Done()
	var deadTimer <-chan time.Time
	for {
		for {
			ev, ok := r.pop()
			if !ok {
				break
			}
			out, done, err := r.handle(sink, ev, turnID)
			if err != nil {
				return runtime.Outcome{}, errors.Join(err, r.abortTurn(sess, sink, turnID))
			}
			if done {
				r.dropPending()
				return out, nil
			}
		}
		select {
		case <-r.evWake:
		case lp := <-r.pendCh:
			if out, done, err := r.publishGatedCall(ctx, sink, sess, turnID, lp); done || err != nil {
				if done {
					r.dropPending()
				}
				return out, err
			}
			if out, parked := r.park(lp); parked {
				return out, nil
			}
		case <-ctx.Done():
			return runtime.Outcome{}, r.cancelTurn(sess, sink, turnID, ctx.Err())
		case <-dead:
			dead = nil
			deadTimer = time.After(deadGrace)
		case <-deadTimer:
			r.dropPending()
			return runtime.Outcome{}, errors.New("claude exited before the turn ended")
		}
	}
}

// handle maps one session event; done reports that the turn is over.
func (r *Runner) handle(sink runtime.EventSink, ev session.Event, turnID string) (runtime.Outcome, bool, error) {
	if ev.Type == session.EventMessageDelivered || ev.Type == session.EventMessageDropped {
		r.noteRead(ev.MessageID)
	}
	if ev.TurnID != "" && ev.TurnID != turnID {
		return runtime.Outcome{}, false, nil
	}
	switch ev.Type {
	case session.EventAssistantText:
		r.mu.Lock()
		r.textSeen = true
		r.mu.Unlock()
		return runtime.Outcome{}, false, sink.TextDelta(runtime.TextDelta{Text: ev.Text})
	case session.EventToolCall:
		r.mu.Lock()
		r.toolNames[ev.ToolID] = ev.ToolName
		r.mu.Unlock()
		call := runtime.ToolCall{ID: ev.ToolID, Name: ev.ToolName, Arguments: toArgs(ev.Input)}
		call.MCPServer, call.MCPTool = splitMCPName(ev.ToolName)
		return runtime.Outcome{}, false, sink.ToolCall(call)
	case session.EventToolResult:
		r.mu.Lock()
		name, declined := r.toolNames[ev.ToolID], r.declined[ev.ToolID]
		delete(r.declined, ev.ToolID)
		r.mu.Unlock()
		res := runtime.ToolResult{ID: ev.ToolID, Name: name, Result: ev.Text, IsError: ev.IsError}
		if declined {
			res.Status = runtime.ToolDeclined
		}
		return runtime.Outcome{}, false, sink.ToolResult(res)
	case session.EventUsage:
		sink.ModelCall(r.modelCall(ev))
	case session.EventTurnCompleted:
		r.mu.Lock()
		seen := r.textSeen
		r.mu.Unlock()
		if !seen && ev.Text != "" {
			if err := sink.TextDelta(runtime.TextDelta{Text: ev.Text}); err != nil {
				return runtime.Outcome{}, false, err
			}
		}
		return runtime.Outcome{}, true, nil
	case session.EventTurnFailed:
		return runtime.Outcome{Failure: r.failure(ev.Reason)}, true, nil
	case session.EventTurnInterrupted:
		return runtime.Outcome{Failure: r.failure("the turn was interrupted")}, true, nil
	case session.EventSessionDead:
		return runtime.Outcome{}, false, fmt.Errorf("claude session died: %s", ev.Reason)
	}
	return runtime.Outcome{}, false, nil
}

func (r *Runner) modelCall(ev session.Event) runtime.ModelCall {
	r.mu.Lock()
	start := r.lastAt
	now := time.Now()
	r.lastAt = now
	r.mu.Unlock()
	u := ev.Usage
	return runtime.ModelCall{
		Provider: "anthropic", RequestModel: r.cfg.Model, ResponseModel: ev.Model, ResponseID: ev.MessageID,
		InputTokens:     int64(u.InputTokens + u.CacheReadTokens + u.CacheCreationTokens),
		CacheReadTokens: int64(u.CacheReadTokens), CacheWriteTokens: int64(u.CacheCreationTokens),
		OutputTokens: int64(u.OutputTokens), Start: start, End: now,
	}
}

func (r *Runner) failure(reason string) *runtime.Failure {
	msg := "Claude Code could not finish the turn"
	if reason != "" {
		msg += ": " + reason
	}
	msg = r.redactor.Redact(msg)
	if utf8.RuneCountInString(msg) > maxFailureChars {
		msg = string([]rune(msg)[:maxFailureChars])
	}
	return &runtime.Failure{Message: msg}
}

func toArgs(input any) map[string]any {
	switch v := input.(type) {
	case map[string]any:
		return v
	case nil:
		return map[string]any{}
	default:
		return map[string]any{"input": v}
	}
}

// splitMCPName splits mcp__server__tool; both parts are empty for any other name.
func splitMCPName(name string) (server, tool string) {
	rest, ok := strings.CutPrefix(name, "mcp__")
	if !ok {
		return "", ""
	}
	server, tool, ok = strings.Cut(rest, "__")
	if !ok || server == "" || tool == "" {
		return "", ""
	}
	return server, tool
}

// --- cancellation ---

// cancelTurn interrupts the turn after the context ended and returns cause (or a
// CancellationError when claude could not be brought to a stop).
func (r *Runner) cancelTurn(sess *session.Session, sink runtime.ModelCallSink, turnID string, cause error) error {
	if err := r.abortTurn(sess, sink, turnID); err != nil {
		return &runtime.CancellationError{Err: err}
	}
	return cause
}

// abortTurn denies a waiting hook, interrupts the turn, waits for it to end and reports the
// model usage seen meanwhile.
func (r *Runner) abortTurn(sess *session.Session, sink runtime.ModelCallSink, turnID string) error {
	r.mu.Lock()
	r.aborting++
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.aborting--
		r.mu.Unlock()
		r.dropPending() // a hook that arrived during the interrupt wait has no reader
	}()
	r.dropPending()
	ctx, cancel := context.WithTimeout(context.Background(), max(interruptWait, r.cfg.InterruptGrace))
	defer cancel()
	err := sess.Interrupt(ctx)
	if errors.Is(err, session.ErrNoTurn) {
		err = nil
	}
	if turnID != "" {
		r.drainModelCalls(sink, turnID)
	}
	return err
}

// drainModelCalls reports queued usage events of turnID until the turn's end event or a timeout.
func (r *Runner) drainModelCalls(sink runtime.ModelCallSink, turnID string) {
	events, _ := sink.(runtime.EventSink) // the whole stream, when the caller takes it: a denied call's result may land during the interrupt
	deadline := time.After(drainWait)
	for {
		for {
			ev, ok := r.pop()
			if !ok {
				break
			}
			if ev.TurnID != "" && ev.TurnID != turnID {
				continue
			}
			switch ev.Type {
			case session.EventUsage:
				sink.ModelCall(r.modelCall(ev))
			case session.EventToolResult:
				if events != nil {
					_, _, _ = r.handle(events, ev, turnID)
				}
			case session.EventTurnCompleted, session.EventTurnFailed, session.EventTurnInterrupted:
				return
			}
		}
		select {
		case <-r.evWake:
		case <-deadline:
			return
		}
	}
}

// --- Deliver ---

// Deliver types text into the live session on lane. It refuses while an approval waits for the
// owner (Claude cannot read it then). It is not what the inbox poller uses (see deliverInto).
func (r *Runner) Deliver(text string, lane session.Lane) (session.Delivery, error) {
	sess, err := r.liveSession()
	if err != nil {
		return session.Delivery{}, err
	}
	return sess.Deliver(text, lane)
}

// deliverInto types text into the running turn turnID only: it never starts a turn. An empty
// turnID means the turn has not started yet (ErrNotReady). While the typing is in flight it is
// counted in r.typing, which keeps followOn from concluding; the message is recorded in the same
// critical section that drops the count, so a Stop handled between the typing and the record
// cannot lose its follow-on turn. A failed delivery records nothing.
func (r *Runner) deliverInto(turnID, text string, lane session.Lane) (session.Delivery, error) {
	sess, err := r.liveSession()
	if err != nil {
		return session.Delivery{}, err
	}
	if turnID == "" {
		return session.Delivery{}, session.ErrNotReady
	}
	r.mu.Lock()
	r.typing++
	r.mu.Unlock()
	d, err := sess.DeliverInto(turnID, text, lane)
	r.mu.Lock()
	r.typing--
	if err == nil {
		r.noteTypedLocked(d.MessageID)
	}
	r.mu.Unlock()
	select { // a followOn waiting on the count re-checks
	case r.evWake <- struct{}{}:
	default:
	}
	return d, err
}

// liveSession is the session messages may be typed into, or why none may.
func (r *Runner) liveSession() (*session.Session, error) {
	r.mu.Lock()
	pending, sess := r.pend != nil || r.parked != nil, r.sess
	r.mu.Unlock()
	if !pending {
		if rec, _ := loadPending(r.cfg.StateDir, r.cfg.MaxEventBytes); rec != nil && !rec.Resuming { // a resuming record was answered: its turn is running
			pending = true
		}
	}
	switch {
	case pending:
		return nil, ErrApprovalPending
	case sess == nil:
		return nil, ErrNoSession
	}
	return sess, nil
}

// --- helpers shared with the pending turn ---

// dropPending denies the live hook request and discards one still queued, so a turn that ends
// never leaves an approval pending.
func (r *Runner) dropPending() {
	r.answerLive(hooks.Decision{Behavior: hooks.Deny, Reason: denyCanceled})
	select { // a request still queued was answered above
	case <-r.pendCh:
	default:
	}
}

func (r *Runner) answerLive(d hooks.Decision) {
	r.mu.Lock()
	lp := r.pend
	r.pend = nil
	r.mu.Unlock()
	if lp != nil {
		r.noteDecision(lp.toolID, d)
		lp.answer <- d
	}
}

// noteDecision remembers that the decider denied the call toolID, so its result is reported as
// declined (the call never ran).
func (r *Runner) noteDecision(toolID string, d hooks.Decision) {
	if d.Behavior != hooks.Deny || toolID == "" {
		return
	}
	r.mu.Lock()
	r.declined[toolID] = true
	r.mu.Unlock()
}

// holdTime is how long a protected call is held open: safely below the hook timeout, because
// Claude Code runs the tool when an http hook times out.
func (r *Runner) holdTime() time.Duration {
	hold := r.cfg.HookTimeout - r.cfg.ApprovalMargin
	if hold <= 0 {
		hold = r.cfg.HookTimeout / 2
	}
	return hold
}

// settleStale reports what a denied turn left queued and stops it when it still runs, before a
// replay prompt is typed.
func (r *Runner) settleStale(sess *session.Session, sink runtime.EventSink, turnID string) error {
	for {
		ev, ok := r.pop()
		if !ok {
			break
		}
		if ev.Type == session.EventSessionDead {
			continue
		}
		_, done, err := r.handle(sink, ev, turnID)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
	if sess == nil {
		return nil
	}
	select {
	case <-sess.Done():
		return nil
	default:
	}
	return r.abortTurn(sess, sink, turnID)
}

func logRestore(rec *pendingRecord) {
	slog.Info("restoring pending input", "task", rec.TaskID, "tool", rec.Tool.Name)
}

// startError proves that no claude process ran for the attempt.
type startError struct{ err error }

func (e *startError) Error() string { return e.err.Error() }
func (e *startError) Unwrap() error { return e.err }

// publishGatedCall publishes the queued events of the turn, waiting up to ToolCallWait for the
// ToolCall of lp, so the call's artifact precedes the input request. done reports that the turn
// ended meanwhile.
func (r *Runner) publishGatedCall(ctx context.Context, sink runtime.EventSink, sess *session.Session, turnID string, lp *livePending) (runtime.Outcome, bool, error) {
	timer := time.NewTimer(r.cfg.ToolCallWait)
	defer timer.Stop()
	dead := sess.Done()
	for {
		for {
			ev, ok := r.pop()
			if !ok {
				break
			}
			out, done, err := r.handle(sink, ev, turnID)
			if err != nil {
				return runtime.Outcome{}, false, errors.Join(err, r.abortTurn(sess, sink, turnID))
			}
			if done {
				return out, true, nil
			}
		}
		r.mu.Lock()
		_, seen := r.toolNames[lp.toolID]
		r.mu.Unlock()
		if seen || lp.toolID == "" {
			return runtime.Outcome{}, false, nil
		}
		select {
		case <-r.evWake:
		case <-timer.C:
			return runtime.Outcome{}, false, nil
		case <-dead:
			return runtime.Outcome{}, false, nil
		case <-ctx.Done():
			return runtime.Outcome{}, false, r.cancelTurn(sess, sink, turnID, ctx.Err())
		}
	}
}
