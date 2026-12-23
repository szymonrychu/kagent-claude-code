package harness

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/szymonrychu/kagent-claude-code/internal/inbox"
	"github.com/szymonrychu/kagent-claude-code/internal/session"
)

const (
	inboxWait       = 25 * time.Second
	inboxMinPoll    = time.Second // an empty answer faster than this is paced, never spun on
	inboxBackoffMin = time.Second
	inboxBackoffMax = 30 * time.Second
	inboxAckTimeout = 5 * time.Second
	inboxAckTries   = 3
	inboxPollSlack  = 10 * time.Second // a poll that outlives its wait by this is abandoned
	followOnWait    = 10 * time.Second // how long a typed message may take to start as a follow-on turn
	maxFollowOn     = 8                // follow-on turns one A2A turn may run
)

// inboxTimings are the poller's pacing; tests shorten them.
type inboxTimings struct {
	wait, minPoll, backoffMin, backoffMax, ackRetry time.Duration
}

func defaultInboxTimings() inboxTimings {
	return inboxTimings{wait: inboxWait, minPoll: inboxMinPoll, backoffMin: inboxBackoffMin, backoffMax: inboxBackoffMax, ackRetry: time.Second}
}

// inboxAck is an ack that any-agents has not accepted yet.
type inboxAck struct{ session, id, result, reason string }

// inboxState is what the pollers of successive turns share: acks still owed and the poll the last
// poller left in flight. A new poller settles both before its first poll.
type inboxState struct {
	mu     sync.Mutex
	acks   []inboxAck
	flush  chan struct{} // capacity 1: one flush at a time, taken with a context
	bgDone chan struct{} // closed when the abandoned poll and its refusals are done; nil when none
}

// startInbox runs the poller for the running turn of contextID until the returned stop is called.
// It is a no-op when the feature is off. stop returns once the poller finished what it was
// handling; a poll still in flight is left to finish in the background (see abandonPoll).
func (r *Runner) startInbox(contextID string) (stop func()) {
	if r.inbox == nil || contextID == "" {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.pollInbox(ctx, contextID)
	}()
	return func() {
		cancel()
		<-done
	}
}

// pollResult is the answer of one poll.
type pollResult struct {
	msgs []inbox.Message
	err  error
}

func (r *Runner) pollInbox(ctx context.Context, session string) {
	tm := r.inboxTm
	backoff := time.Duration(0)
	for ctx.Err() == nil {
		if !r.settleInbox(ctx) {
			return
		}
		began := time.Now()
		res, ok := r.pollOnce(ctx, session, tm.wait)
		if !ok {
			return
		}
		msgs, err := res.msgs, res.err
		if err != nil && len(msgs) == 0 {
			backoff = nextBackoff(backoff, tm, err)
			slog.Warn("inbox poll failed", "session", session, "error", err, "retry_in", backoff)
			sleepCtx(ctx, backoff)
			continue
		}
		backoff = 0
		// Every claimed message is acked before the next poll, even after the turn ended.
		for _, m := range msgs {
			r.handleInbox(ctx, session, m)
		}
		if len(msgs) == 0 {
			if rest := tm.minPoll - time.Since(began); rest > 0 {
				sleepCtx(ctx, rest)
			}
		}
	}
}

// pollOnce long-polls on a context of its own, so the server never claims a message for a request
// that was canceled half way. When ctx ends first the poll is handed to abandonPoll and ok is false.
func (r *Runner) pollOnce(ctx context.Context, session string, wait time.Duration) (res pollResult, ok bool) {
	pctx, cancel := context.WithTimeout(context.Background(), wait+inboxPollSlack)
	ch := make(chan pollResult, 1)
	go func() {
		defer cancel()
		msgs, err := r.inbox.Poll(pctx, session, wait)
		ch <- pollResult{msgs, err}
	}()
	select {
	case res = <-ch:
		return res, true
	case <-ctx.Done():
		r.abandonPoll(session, ch)
		return pollResult{}, false
	}
}

// abandonPoll lets a poll that is in flight at stop finish in the background: whatever it
// claimed is acked refused: approval_pending when the turn parked for an approval at stop
// (any-agents then answers the sender instead of queueing, decision 314), turn_ended otherwise.
// The next poller waits for it (settleInbox).
func (r *Runner) abandonPoll(session string, ch <-chan pollResult) {
	// The state at stop: an approval resolved before the poll returns must not change it.
	reason := r.endedReason()
	done := make(chan struct{})
	r.inboxS.mu.Lock()
	r.inboxS.bgDone = done
	r.inboxS.mu.Unlock()
	go func() {
		defer close(done)
		res := <-ch
		for _, m := range res.msgs {
			r.queueAck(session, m.ID, inbox.ResultRefused, reason)
		}
		r.flushAcks(context.Background(), inboxAckTries)
	}()
}

// settleInbox waits until no abandoned poll is in flight and no ack is owed, retrying owed acks
// with backoff. False when ctx ended first.
func (r *Runner) settleInbox(ctx context.Context) bool {
	s := &r.inboxS
	s.mu.Lock()
	bg := s.bgDone
	s.mu.Unlock()
	if bg != nil {
		select {
		case <-bg:
		case <-ctx.Done():
			return false
		}
		s.mu.Lock()
		if s.bgDone == bg {
			s.bgDone = nil
		}
		s.mu.Unlock()
	}
	backoff := time.Duration(0)
	for !r.flushAcks(ctx, 1) {
		backoff = nextBackoff(backoff, r.inboxTm, nil)
		slog.Warn("inbox ack still outstanding", "retry_in", backoff)
		sleepCtx(ctx, backoff)
		if ctx.Err() != nil {
			return false
		}
	}
	return ctx.Err() == nil
}

func nextBackoff(prev time.Duration, tm inboxTimings, err error) time.Duration {
	if errors.Is(err, inbox.ErrNotFound) || errors.Is(err, inbox.ErrForbidden) {
		return tm.backoffMax // not this actor's inbox: retrying fast will not help
	}
	if prev <= 0 {
		return tm.backoffMin
	}
	return min(prev*2, tm.backoffMax)
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// handleInbox types one claimed message into the running turn and acks it. ctx is the poller's:
// once it ends the turn is over and the message is refused. The message never starts a turn.
func (r *Runner) handleInbox(ctx context.Context, sessionID string, m inbox.Message) {
	result, reason := inbox.ResultDelivered, ""
	if ctx.Err() != nil {
		result, reason = inbox.ResultRefused, r.endedReason()
	} else {
		lane := session.LaneRegular
		if m.Lane == "interrupt" {
			lane = session.LaneInterrupt
		}
		_, err := r.deliverInto(r.currentTurn(), m.Text, lane)
		if err != nil {
			result, reason = inbox.ResultRefused, refusalReason(err)
			if reason == "deliver_failed" {
				slog.Warn("inbox message not delivered", "session", sessionID, "message", m.ID, "error_class", fmt.Sprintf("%T", err))
			}
		}
	}
	r.ackInbox(ctx, sessionID, m.ID, result, reason)
}

// endedReason is why a message claimed after the poller stopped is refused: the turn parked for an
// approval, or it ended.
func (r *Runner) endedReason() string {
	if r.hasPending() {
		return "approval_pending"
	}
	return "turn_ended"
}

func refusalReason(err error) string {
	switch {
	case errors.Is(err, ErrApprovalPending):
		return "approval_pending"
	case errors.Is(err, ErrNoSession):
		return "no_session"
	case errors.Is(err, session.ErrDialogOpen):
		return "dialog_open"
	case errors.Is(err, session.ErrDead):
		return "session_dead"
	case errors.Is(err, session.ErrSlashCommand):
		return "slash_command"
	case errors.Is(err, session.ErrNotReady):
		return "not_ready"
	case errors.Is(err, session.ErrBusy), errors.Is(err, session.ErrNoTurn):
		return "turn_ended"
	}
	return "deliver_failed"
}

// queueAck records an ack as owed.
func (r *Runner) queueAck(sessionID, msgID, result, reason string) {
	s := &r.inboxS
	s.mu.Lock()
	s.acks = append(s.acks, inboxAck{sessionID, msgID, result, reason})
	s.mu.Unlock()
}

// ackInbox queues the ack and flushes it with retries, but never holds the caller past ctx (the
// poller's): turn end must not wait on a slow any-agents. Once ctx ends the flush carries on in the
// background and the ack stays owed; no poll is sent before it is accepted (settleInbox waits for
// the flush). The message text is never logged.
func (r *Runner) ackInbox(ctx context.Context, sessionID, msgID, result, reason string) {
	r.queueAck(sessionID, msgID, result, reason)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.flushAcks(context.Background(), inboxAckTries)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// flushAcks sends the owed acks in order, trying each up to tries times; true when none is owed.
// Waiting for another flush to finish ends with ctx, as does an ack in flight: false then, the acks
// not sent stay owed.
func (r *Runner) flushAcks(ctx context.Context, tries int) bool {
	s := &r.inboxS
	select {
	case s.flush <- struct{}{}:
	case <-ctx.Done():
		return false
	}
	defer func() { <-s.flush }()
	for {
		if ctx.Err() != nil {
			return false
		}
		s.mu.Lock()
		if len(s.acks) == 0 {
			s.mu.Unlock()
			return true
		}
		a := s.acks[0]
		s.mu.Unlock()
		var err error
		for try := 0; try < tries; try++ {
			if try > 0 {
				sleepCtx(ctx, r.inboxTm.ackRetry)
			}
			if ctx.Err() != nil {
				return false
			}
			actx, cancel := context.WithTimeout(ctx, inboxAckTimeout)
			err = r.inbox.Ack(actx, a.session, a.id, a.result, a.reason)
			cancel()
			if err == nil || errors.Is(err, inbox.ErrNotFound) || errors.Is(err, inbox.ErrForbidden) {
				break
			}
		}
		if err != nil && !errors.Is(err, inbox.ErrNotFound) && !errors.Is(err, inbox.ErrForbidden) {
			slog.Warn("inbox ack failed", "session", a.session, "message", a.id, "result", a.result, "error", err)
			return false
		}
		s.mu.Lock()
		s.acks = s.acks[1:]
		s.mu.Unlock()
		if err != nil {
			slog.Warn("inbox ack dropped", "session", a.session, "message", a.id, "error", err)
			continue
		}
		slog.Info("inbox message handled", "session", a.session, "message", a.id, "result", a.result, "reason", a.reason)
	}
}
