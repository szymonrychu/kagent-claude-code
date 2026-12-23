package harness

import (
	"context"
	"errors"
	"log/slog"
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
)

// inboxTimings are the poller's pacing; tests shorten them.
type inboxTimings struct {
	wait, minPoll, backoffMin, backoffMax, ackRetry time.Duration
}

func defaultInboxTimings() inboxTimings {
	return inboxTimings{wait: inboxWait, minPoll: inboxMinPoll, backoffMin: inboxBackoffMin, backoffMax: inboxBackoffMax, ackRetry: time.Second}
}

// startInbox runs the poller for the turn of contextID until the returned stop is called. It is a
// no-op when the feature is off. stop returns after the poller acked what it had claimed.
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

func (r *Runner) pollInbox(ctx context.Context, session string) {
	tm := r.inboxTm
	backoff := time.Duration(0)
	for ctx.Err() == nil {
		began := time.Now()
		msgs, err := r.inbox.Poll(ctx, session, tm.wait)
		if err != nil && len(msgs) == 0 {
			if ctx.Err() != nil {
				return
			}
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

// handleInbox types one claimed message into the turn and acks it. ctx is the poller's: once it
// ends the turn is over and the message is refused.
func (r *Runner) handleInbox(ctx context.Context, sessionID string, m inbox.Message) {
	result, reason := inbox.ResultDelivered, ""
	if ctx.Err() != nil {
		result, reason = inbox.ResultRefused, "turn_ended"
	} else {
		lane := session.LaneRegular
		if m.Lane == "interrupt" {
			lane = session.LaneInterrupt
		}
		if _, err := r.Deliver(m.Text, lane); err != nil {
			result, reason = inbox.ResultRefused, refusalReason(err)
		}
	}
	r.ackInbox(sessionID, m.ID, result, reason)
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
	}
	return "deliver_failed"
}

// ackInbox acks with a context of its own (the poller's may be canceled) and retries briefly. The
// message text is never logged.
func (r *Runner) ackInbox(sessionID, msgID, result, reason string) {
	var err error
	for try := 0; try < inboxAckTries; try++ {
		if try > 0 {
			time.Sleep(r.inboxTm.ackRetry)
		}
		ctx, cancel := context.WithTimeout(context.Background(), inboxAckTimeout)
		err = r.inbox.Ack(ctx, sessionID, msgID, result, reason)
		cancel()
		if err == nil || errors.Is(err, inbox.ErrNotFound) || errors.Is(err, inbox.ErrForbidden) {
			break
		}
	}
	if err != nil {
		slog.Warn("inbox ack failed", "session", sessionID, "message", msgID, "result", result, "error", err)
		return
	}
	slog.Info("inbox message handled", "session", sessionID, "message", msgID, "result", result, "reason", reason)
}
