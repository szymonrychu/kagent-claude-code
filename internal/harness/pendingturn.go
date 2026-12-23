package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/szymonrychu/kagent-claude-code/internal/hooks"

	"github.com/kagent-dev/kagent/go/harness/runtime"
)

// isProtected reports whether a call to tool needs the owner: AskUserQuestion and every tool of
// an MCP server with require_approval.
func (r *Runner) isProtected(tool string) bool {
	if tool == askUserQuestion {
		return true
	}
	for server := range r.protected {
		prefix := "mcp__" + server + "__"
		if strings.HasPrefix(tool, prefix) && len(tool) > len(prefix) {
			return true
		}
	}
	return false
}

// decide answers PreToolUse hooks. A protected call parks the turn: the request is handed to
// consume, which returns it to the executor as a PendingTurn, and this hook request stays open
// until Resume or Cancel answers it.
func (r *Runner) decide(ctx context.Context, p hooks.Payload) (hooks.Decision, error) {
	var input map[string]any
	if len(p.ToolInput) > 0 {
		_ = json.Unmarshal(p.ToolInput, &input)
	}
	if input == nil {
		input = map[string]any{}
	}
	deny := func(reason string) (hooks.Decision, error) {
		d := hooks.Decision{Behavior: hooks.Deny, Reason: reason}
		r.noteDecision(p.ToolUseID, d)
		return d, nil
	}
	r.mu.Lock()
	if rp := r.replay; rp != nil && rp.name == p.ToolName && equalInput(rp.input, input) {
		r.replay = nil
		r.mu.Unlock()
		return hooks.Decision{Behavior: hooks.Allow}, nil
	}
	if !r.isProtected(p.ToolName) {
		r.mu.Unlock()
		return hooks.Decision{}, nil
	}
	switch {
	case r.aborting > 0:
		r.mu.Unlock()
		return deny(denyCanceled)
	case r.pend != nil:
		r.mu.Unlock()
		return deny(denyOnePending)
	case !r.active || r.closed:
		r.mu.Unlock()
		return deny(denyNoTask)
	}
	lp := &livePending{toolID: p.ToolUseID, name: p.ToolName, input: input, answer: make(chan hooks.Decision, 1)}
	r.pend = lp
	r.mu.Unlock()
	r.pendCh <- lp // capacity 1 and only one live request at a time
	timer := time.NewTimer(r.holdTime())
	defer timer.Stop()
	select {
	case d := <-lp.answer:
		return d, nil
	case <-timer.C:
		// Claude Code runs the tool when the hook times out, so answer a deny first. The pending
		// record stays: the owner's answer is replayed as a prompt (decision 337).
		if r.markReplay(lp) {
			return deny(denyStillPending)
		}
		return <-lp.answer, nil // an answer is on its way
	case <-ctx.Done():
		r.markReplay(lp)
		return hooks.Decision{}, ctx.Err()
	}
}

// markReplay flags lp as needing the replay path unless an answer already took it; false then.
func (r *Runner) markReplay(lp *livePending) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pend != lp {
		return false
	}
	lp.replay = true
	return true
}

// park turns a live request into the PendingTurn returned from Run or Resume. When the request
// cannot be asked (a malformed question, a failed write) the hook is denied and the turn goes on.
func (r *Runner) park(lp *livePending) (runtime.Outcome, bool) {
	r.mu.Lock()
	if r.pend != lp { // answered while it sat in pendCh (abortTurn)
		r.mu.Unlock()
		return runtime.Outcome{}, false
	}
	rec := pendingRecord{
		Version: 1, TaskID: r.task.taskID, ContextID: r.task.contextID, Origin: r.task.origin,
		SessionID: r.sessID, RequestID: uuid.NewString(), Tool: pendingTool{ID: lp.toolID, Name: lp.name, Input: lp.input},
	}
	turnID := r.turnID
	r.mu.Unlock()
	req, err := rec.request()
	if err == nil {
		err = savePending(r.cfg.StateDir, r.cfg.MaxEventBytes, &rec)
	}
	if err != nil {
		r.mu.Lock()
		if r.pend == lp {
			r.pend = nil
		}
		r.mu.Unlock()
		lp.answer <- hooks.Decision{Behavior: hooks.Deny, Reason: "The owner cannot be asked about this call: " + r.redactor.Redact(err.Error())}
		return runtime.Outcome{}, false
	}
	pt := &pendingTurn{r: r, rec: rec, req: req, live: lp, turnID: turnID}
	r.mu.Lock()
	r.parked = pt
	r.mu.Unlock()
	return runtime.Outcome{Pending: pt}, true
}

// pendingTurn is a parked approval or question. live is the open hook request; it is nil for a
// turn restored from disk, whose PTY and hook are gone.
type pendingTurn struct {
	r      *Runner
	rec    pendingRecord
	req    runtime.InputRequest
	live   *livePending
	turnID string

	mu   sync.Mutex
	used bool
}

// Request implements runtime.PendingTurn.
func (p *pendingTurn) Request() runtime.InputRequest { return p.req }

// TraceOrigin lets the executor link the resumed invocation to the one that parked.
func (p *pendingTurn) TraceOrigin() runtime.TraceOrigin { return p.rec.Origin }

func (p *pendingTurn) claim() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.used {
		return errors.New("pending turn is already resolved")
	}
	p.used = true
	return nil
}

// Resume implements runtime.PendingTurn.
func (p *pendingTurn) Resume(ctx context.Context, response runtime.InputResponse, sink runtime.EventSink) (runtime.Outcome, error) {
	if err := p.rec.checkResponse(response); err != nil {
		return runtime.Outcome{}, err
	}
	r := p.r
	r.runMu.Lock()
	defer r.runMu.Unlock()
	if err := p.claim(); err != nil {
		return runtime.Outcome{}, err
	}
	r.setTask(pendingIdentity{taskID: p.rec.TaskID, contextID: p.rec.ContextID, origin: p.rec.Origin})
	approved := false
	if d, ok := response.(*runtime.ApprovalDecision); ok {
		approved = d.Approved
	}
	behavior, updated, reason := p.rec.hookDecision(response)
	{ // the answer goes to Claude now (approved, denied or typed): a restart from here on cannot know what it did
		rec := p.rec
		rec.Resuming = true
		if err := savePending(r.cfg.StateDir, r.cfg.MaxEventBytes, &rec); err != nil {
			return runtime.Outcome{}, err
		}
	}
	var out runtime.Outcome
	var err error
	handled := false
	if p.live != nil {
		out, handled, err = p.resumeLive(ctx, sink, approved, hooks.Decision{Behavior: hooks.Behavior(behavior), Reason: reason, UpdatedInput: updated})
	}
	if !handled {
		// The hook request is gone (restored record, hold ended, request dropped): type the answer.
		if p.live != nil {
			r.mu.Lock()
			sess := r.sess
			r.parked = nil
			if r.pend == p.live {
				r.pend = nil
			}
			r.mu.Unlock()
			if err = r.settleStale(sess, sink, p.turnID); err != nil {
				return runtime.Outcome{}, err
			}
		}
		prompt, allowOnce := p.rec.replayPrompt(response)
		var replay *replayAllow
		if allowOnce {
			replay = &replayAllow{name: p.rec.Tool.Name, input: p.rec.Tool.Input}
		}
		out, err = r.drive(ctx, sink, p.rec.SessionID, prompt, replay)
	}
	var startErr *startError
	if !handled && errors.As(err, &startErr) {
		// The answer reached no live hook and no claude ran: keep the input waiting, like kagent's processStartError handling.
		rec := p.rec
		rec.Resuming = false
		if serr := savePending(r.cfg.StateDir, r.cfg.MaxEventBytes, &rec); serr != nil {
			return runtime.Outcome{}, errors.Join(err, serr)
		}
		p.mu.Lock()
		p.used = false
		p.mu.Unlock()
		slog.Error("failed to start claude replay; input remains waiting", "error", err)
		return runtime.Outcome{Pending: p}, nil
	}
	if out.Pending == nil {
		if cerr := clearPending(r.cfg.StateDir); cerr != nil && err == nil {
			err = cerr
		}
	}
	return out, err
}

// resumeLive answers the open hook request; handled is false when the request already ended and
// the answer must be replayed instead. An approved call is announced as started
// under the lock that takes the request from the hold timer, so a replay
// flagged in between can never leave a started span without its end.
func (p *pendingTurn) resumeLive(ctx context.Context, sink runtime.EventSink, approved bool, d hooks.Decision) (out runtime.Outcome, handled bool, err error) {
	r := p.r
	r.mu.Lock()
	if p.live.replay {
		r.mu.Unlock()
		return runtime.Outcome{}, false, nil
	}
	sess := r.sess
	if sess == nil {
		r.mu.Unlock()
		return runtime.Outcome{}, true, ErrNoSession
	}
	r.parked = nil
	if r.pend == p.live {
		r.pend = nil
	}
	if telemetry, ok := sink.(runtime.ToolExecutionSink); ok && approved {
		server, tool := splitMCPName(p.rec.Tool.Name)
		telemetry.ToolExecutionStarted(runtime.ToolCall{ID: p.rec.Tool.ID, Name: p.rec.Tool.Name, Arguments: p.rec.Tool.Input, MCPServer: server, MCPTool: tool})
	}
	r.mu.Unlock()
	r.setActive(true)
	stopInbox := func() {}
	defer func() { stopInbox(); r.endActive(out.Pending != nil) }()
	r.noteDecision(p.live.toolID, d)
	r.mu.Lock()
	// typed is kept: the resumed turn reads what the poller typed before the park.
	r.turnID = p.turnID
	r.mu.Unlock()
	p.live.answer <- d
	stopInbox = r.startInbox(r.contextID()) // the answered turn runs again: it takes messages
	out, err = r.consume(ctx, sink, sess, p.turnID)
	return out, true, err
}

// Cancel implements runtime.PendingTurn: the waiting call is denied, the turn interrupted and the
// record cleared. A restored turn has no process, so only the record goes.
func (p *pendingTurn) Cancel(_ context.Context, sink runtime.ModelCallSink) error {
	r := p.r
	r.runMu.Lock()
	defer r.runMu.Unlock()
	if err := p.claim(); err != nil {
		return nil // already resolved by Resume
	}
	var err error
	if p.live != nil {
		r.mu.Lock()
		sess := r.sess
		r.parked = nil
		r.mu.Unlock()
		if sess != nil {
			err = r.abortTurn(sess, sink, p.turnID)
		} else {
			r.answerLive(hooks.Decision{Behavior: hooks.Deny, Reason: denyCanceled})
		}
	}
	if cerr := clearPending(r.cfg.StateDir); cerr != nil {
		err = errors.Join(err, cerr)
	}
	if err != nil {
		return &runtime.CancellationError{Err: err}
	}
	return nil
}

// RestorePending implements runtime/a2a.PendingRestorer: the live pending turn when one is
// parked, else a restored one built from the record a previous process left behind.
func (r *Runner) RestorePending() (taskID, contextID string, pending runtime.PendingTurn, err error) {
	r.mu.Lock()
	if p := r.parked; p != nil {
		r.mu.Unlock()
		return p.rec.TaskID, p.rec.ContextID, p, nil
	}
	if p := r.restored; p != nil {
		if rec, _ := loadPending(r.cfg.StateDir, r.cfg.MaxEventBytes); rec != nil && rec.RequestID == p.rec.RequestID {
			r.mu.Unlock()
			return p.rec.TaskID, p.rec.ContextID, p, nil
		}
		r.restored = nil
	}
	r.mu.Unlock()
	rec, err := loadPending(r.cfg.StateDir, r.cfg.MaxEventBytes)
	if err != nil || rec == nil {
		return "", "", nil, err
	}
	if rec.Resuming {
		// Kept on disk like kagent's abandoned phase: every call reports the abandonment until the
		// Actor is replaced by a new session (new state dir).
		return "", "", nil, runtime.ErrSessionAbandoned
	}
	req, err := rec.request()
	if err != nil {
		return "", "", nil, fmt.Errorf("restore pending request: %w", err)
	}
	logRestore(rec)
	p := &pendingTurn{r: r, rec: *rec, req: req}
	r.mu.Lock()
	r.restored = p
	r.mu.Unlock()
	return rec.TaskID, rec.ContextID, p, nil
}
