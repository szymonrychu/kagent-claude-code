package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/szymonrychu/kagent-claude-code/internal/inbox"
	"github.com/szymonrychu/kagent-claude-code/internal/session"

	"github.com/kagent-dev/kagent/go/harness/runtime"
)

// fakeAnyAgents is a scripted any-agents inbox.
type fakeAnyAgents struct {
	mu      sync.Mutex
	queue   []map[string]string
	polls   []time.Time
	acks    []map[string]string
	auth    []string
	events  []string // "poll", "push:id", "ack:id:fail", "ack:id:ok" in arrival order
	failing bool
	ackFail int           // the next acks answer 500
	slowID  string        // the ack of this message id answers after ackWait
	ackWait time.Duration // see slowID
	hold    time.Duration // how long an empty poll waits (default 50ms)
	srv     *httptest.Server
}

func newFakeAnyAgents(t *testing.T) *fakeAnyAgents {
	f := &fakeAnyAgents{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAnyAgents) push(id, text, lane string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queue = append(f.queue, map[string]string{"id": id, "text": text, "lane": lane})
	f.events = append(f.events, "push:"+id)
}

func (f *fakeAnyAgents) eventList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

func (f *fakeAnyAgents) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	if strings.HasSuffix(r.URL.Path, "/inbox/poll") {
		f.polls = append(f.polls, time.Now())
		f.events = append(f.events, "poll")
		hold := f.hold
		if hold == 0 {
			hold = 50 * time.Millisecond
		}
		if f.failing {
			f.mu.Unlock()
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		f.mu.Unlock()
		for end := time.Now().Add(hold); time.Now().Before(end); { // a short long-poll
			f.mu.Lock()
			n := len(f.queue)
			f.mu.Unlock()
			if n > 0 {
				break
			}
			select {
			case <-time.After(5 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		f.mu.Lock()
		out := f.queue
		f.queue = nil
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"messages": out})
		return
	}
	var ack map[string]string
	_ = json.Unmarshal(body, &ack)
	parts := strings.Split(r.URL.Path, "/")
	ack["id"] = parts[len(parts)-2]
	wait := time.Duration(0)
	if ack["id"] == f.slowID {
		wait = f.ackWait
	}
	if f.ackFail > 0 {
		f.ackFail--
		f.events = append(f.events, "ack:"+ack["id"]+":fail")
		f.mu.Unlock()
		http.Error(w, "boom", http.StatusInternalServerError)
		return
	}
	f.mu.Unlock()
	time.Sleep(wait)
	f.mu.Lock()
	f.acks = append(f.acks, ack)
	f.events = append(f.events, "ack:"+ack["id"]+":ok")
	f.mu.Unlock()
	_, _ = io.WriteString(w, `{"id":"x","state":"ok"}`)
}

func (f *fakeAnyAgents) ackList() []map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]string(nil), f.acks...)
}

func (f *fakeAnyAgents) pollCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.polls)
}

func fastInbox(r *Runner) {
	r.inboxTm = inboxTimings{wait: time.Second, minPoll: 10 * time.Millisecond, backoffMin: 40 * time.Millisecond, backoffMax: 160 * time.Millisecond, ackRetry: 10 * time.Millisecond}
}

func inboxRig(t *testing.T, f *fakeAnyAgents, scenarioJSON string) *rig {
	g := newRig(t, scenarioJSON, func(c *RunnerConfig) { c.InboxURL = f.srv.URL })
	fastInbox(g.r)
	return g
}

const longTool = `{"match":"work","steps":[{"text":"start"},{"tool":"Bash","input":{"command":"sleep"},"result":"slept","sleep":2.5},{"text":"done"}]}`

// runLong runs a turn, pushes the message once the tool step runs and waits for the turn to end.
func runLong(t *testing.T, g *rig, f *fakeAnyAgents, lane string) {
	t.Helper()
	sink := &recSink{}
	done := make(chan error, 1)
	go func() { _, err := g.r.Run(testCtx(t), turn("work please"), sink); done <- err }()
	deadline := time.Now().Add(20 * time.Second)
	for indexOf(sink.snapshot(), "call:Bash") < 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	f.push("m1", "please also check the tests", lane)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func (g *rig) typed(sub string) bool {
	for _, m := range g.logLines() {
		if m["event"] == "input" && strings.Contains(fmt.Sprint(m["data"]), sub) {
			return true
		}
	}
	return false
}

func TestInboxMessageIsDeliveredDuringTheTurn(t *testing.T) {
	f := newFakeAnyAgents(t)
	g := inboxRig(t, f, scenario(longTool))
	runLong(t, g, f, "regular")
	acks := f.ackList()
	if len(acks) != 1 || acks[0]["id"] != "m1" || acks[0]["result"] != "delivered" {
		t.Fatalf("acks %v", acks)
	}
	if !g.typed("please also check the tests") {
		t.Fatal("the message was not typed into claude")
	}
	if g.typed("\x1b[13;5u") {
		t.Fatal("regular lane must not use Ctrl+Enter")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.auth) == 0 {
		t.Fatal("no request reached any-agents")
	}
	for _, a := range f.auth {
		if a != inbox.PlaceholderAuthorization {
			t.Fatalf("Authorization %q, want the placeholder", a)
		}
	}
}

func TestInboxInterruptLaneUsesCtrlEnter(t *testing.T) {
	f := newFakeAnyAgents(t)
	g := inboxRig(t, f, scenario(longTool))
	runLong(t, g, f, "interrupt")
	if acks := f.ackList(); len(acks) != 1 || acks[0]["result"] != "delivered" {
		t.Fatalf("acks %v", acks)
	}
	if !g.typed("\x1b[13;5u") {
		t.Fatal("interrupt lane must send Ctrl+Enter")
	}
}

func TestInboxRefusesWhileApprovalPending(t *testing.T) {
	f := newFakeAnyAgents(t)
	g := inboxRig(t, f, scenario())
	g.r.mu.Lock()
	g.r.pend = &livePending{}
	g.r.mu.Unlock()
	g.r.handleInbox(context.Background(), "ctx-1", inbox.Message{ID: "m7", Text: "x", Lane: "regular"})
	acks := f.ackList()
	if len(acks) != 1 || acks[0]["result"] != "refused" || acks[0]["reason"] != "approval_pending" || acks[0]["id"] != "m7" {
		t.Fatalf("acks %v", acks)
	}
	g.r.mu.Lock()
	g.r.pend = nil
	g.r.mu.Unlock()
}

func TestInboxLateClaimedMessageIsRefusedTurnEnded(t *testing.T) {
	f := newFakeAnyAgents(t)
	g := inboxRig(t, f, scenario())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	g.r.handleInbox(ctx, "ctx-1", inbox.Message{ID: "m9", Text: "late", Lane: "regular"})
	g.r.settleInbox(context.Background()) // the ack of an ended turn is flushed in the background
	acks := f.ackList()
	if len(acks) != 1 || acks[0]["result"] != "refused" || acks[0]["reason"] != "turn_ended" {
		t.Fatalf("acks %v", acks)
	}
}

func TestInboxNoSessionIsRefused(t *testing.T) {
	f := newFakeAnyAgents(t)
	g := inboxRig(t, f, scenario())
	g.r.handleInbox(context.Background(), "ctx-1", inbox.Message{ID: "m3", Text: "x", Lane: "regular"})
	acks := f.ackList()
	if len(acks) != 1 || acks[0]["reason"] != "no_session" {
		t.Fatalf("acks %v", acks)
	}
}

func TestInboxPollingStopsWhenTheTurnEnds(t *testing.T) {
	f := newFakeAnyAgents(t)
	g := inboxRig(t, f, scenario())
	if _, err := g.r.Run(testCtx(t), turn("one"), &recSink{}); err != nil {
		t.Fatal(err)
	}
	n := f.pollCount()
	time.Sleep(400 * time.Millisecond)
	if after := f.pollCount(); after != n {
		t.Fatalf("polled %d times after the turn ended", after-n)
	}
	// The next turn polls again, for its own context.
	if _, err := g.r.Run(testCtx(t), turn("two"), &recSink{}); err != nil {
		t.Fatal(err)
	}
}

func TestInboxOffWhenURLUnset(t *testing.T) {
	f := newFakeAnyAgents(t)
	g := newRig(t, scenario())
	if g.r.inbox != nil {
		t.Fatal("inbox client without a URL")
	}
	if _, err := g.r.Run(testCtx(t), turn("one"), &recSink{}); err != nil {
		t.Fatal(err)
	}
	if f.pollCount() != 0 {
		t.Fatal("polled although the feature is off")
	}
}

func TestInboxBacksOffOnServerErrors(t *testing.T) {
	f := newFakeAnyAgents(t)
	f.failing = true
	g := inboxRig(t, f, scenario(`{"match":"slow","steps":[{"text":"x"},{"sleep":1.6},{"text":"y"}]}`))
	if _, err := g.r.Run(testCtx(t), turn("slow"), &recSink{}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	polls := append([]time.Time(nil), f.polls...)
	f.mu.Unlock()
	if len(polls) < 3 {
		t.Fatalf("only %d polls", len(polls))
	}
	if len(polls) > 25 {
		t.Fatalf("%d polls: not backing off", len(polls))
	}
	first, second := polls[1].Sub(polls[0]), polls[2].Sub(polls[1])
	if first < 30*time.Millisecond || second < first+20*time.Millisecond {
		t.Fatalf("gaps %v then %v do not grow", first, second)
	}
}

// tapEvents records the session events the Runner sees.
type tapEvents struct {
	mu sync.Mutex
	ev []session.Event
}

func (g *rig) tap() *tapEvents {
	tp := &tapEvents{}
	g.r.tap = func(e session.Event) {
		tp.mu.Lock()
		tp.ev = append(tp.ev, e)
		tp.mu.Unlock()
	}
	return tp
}

func (tp *tapEvents) of(typ session.EventType) []session.Event {
	tp.mu.Lock()
	defer tp.mu.Unlock()
	var out []session.Event
	for _, e := range tp.ev {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

func TestInboxMessageIsReadWithinTheRunningTurn(t *testing.T) {
	f := newFakeAnyAgents(t)
	g := inboxRig(t, f, scenario(longTool))
	tp := g.tap()
	runLong(t, g, f, "regular")
	started, done, delivered := tp.of(session.EventTurnStarted), tp.of(session.EventTurnCompleted), tp.of(session.EventMessageDelivered)
	if len(started) != 1 || len(done) != 1 {
		t.Fatalf("turns started %d completed %d: want one result", len(started), len(done))
	}
	if len(delivered) != 1 || delivered[0].NewTurn || delivered[0].TurnID != started[0].TurnID {
		t.Fatalf("message_delivered %+v for turn %s", delivered, started[0].TurnID)
	}
}

const lateMessage = `{"match":"late","steps":[{"text":"start"},{"tool":"Bash","input":{"command":"ls"},"result":"ok"},{"sleep":1.5},{"text":"final"}]}`

func TestInboxMessageAfterTheLastToolStepRunsInTheSameA2ATurn(t *testing.T) {
	f := newFakeAnyAgents(t)
	g := inboxRig(t, f, scenario(lateMessage))
	tp := g.tap()
	sink := &recSink{}
	type result struct {
		out runtime.Outcome
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := g.r.Run(testCtx(t), turn("late please"), sink)
		done <- result{out, err}
	}()
	deadline := time.Now().Add(20 * time.Second)
	for indexOf(sink.snapshot(), "result:toolu_2") < 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	f.push("m1", "one more thing", "regular")
	res := <-done
	if res.err != nil || res.out.Failure != nil || res.out.Pending != nil {
		t.Fatalf("outcome %+v err %v", res.out, res.err)
	}
	text := sink.text.String()
	if !strings.Contains(text, "final") || !strings.HasSuffix(text, "echo: one more thing") {
		t.Fatalf("the follow-on turn was not streamed last: %q", text)
	}
	delivered := tp.of(session.EventMessageDelivered)
	if len(delivered) != 1 || !delivered[0].NewTurn {
		t.Fatalf("message_delivered %+v", delivered)
	}
	if n := len(tp.of(session.EventTurnCompleted)); n != 2 {
		t.Fatalf("completed %d turns, want the first and the follow-on", n)
	}
	if acks := f.ackList(); len(acks) != 1 || acks[0]["result"] != "delivered" {
		t.Fatalf("acks %v", acks)
	}
	// Claude is idle: the next Run starts clean.
	if out, err := g.r.Run(testCtx(t), turn("again"), &recSink{}); err != nil || out.Failure != nil {
		t.Fatalf("next run: %+v %v", out, err)
	}
}

func TestInboxNoPollWhileAnAckIsOutstanding(t *testing.T) {
	f := newFakeAnyAgents(t)
	f.ackFail = 3 // every try of the first ack fails
	g := inboxRig(t, f, scenario(longTool))
	runLong(t, g, f, "regular")
	ev := f.eventList()
	first := indexOf(ev, "ack:m1:fail")
	ok := indexOf(ev, "ack:m1:ok")
	if first < 0 || ok < first {
		t.Fatalf("events %v", ev)
	}
	if slices.Contains(ev[first:ok], "poll") {
		t.Fatalf("polled while the ack was outstanding: %v", ev)
	}
	if acks := f.ackList(); len(acks) != 1 || acks[0]["result"] != "delivered" {
		t.Fatalf("acks %v", acks)
	}
}

func TestInboxOutstandingAckIsRetriedByTheNextTurn(t *testing.T) {
	f := newFakeAnyAgents(t)
	g := inboxRig(t, f, scenario())
	g.r.queueAck("ctx-1", "m4", inbox.ResultRefused, "turn_ended") // queued, as after failed tries
	if _, err := g.r.Run(testCtx(t), turn("one"), &recSink{}); err != nil {
		t.Fatal(err)
	}
	ev := f.eventList()
	if a := indexOf(ev, "ack:m4:ok"); a < 0 || indexOf(ev, "poll") < a {
		t.Fatalf("the next poller polled before the ack: %v", ev)
	}
}

func TestInboxPollInFlightAtStopIsRefusedAndTheNextPollerWaits(t *testing.T) {
	f := newFakeAnyAgents(t)
	f.hold = 2 * time.Second
	f.slowID, f.ackWait = "m5", 400*time.Millisecond
	g := inboxRig(t, f, scenario())
	if _, err := g.r.Run(testCtx(t), turn("one"), &recSink{}); err != nil {
		t.Fatal(err)
	}
	f.push("m5", "claimed after the turn", "regular") // the abandoned poll claims it
	second := make(chan error, 1)
	go func() { _, err := g.r.Run(testCtx(t), turn("two"), &recSink{}); second <- err }()
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for len(f.ackList()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	acks := f.ackList()
	if len(acks) != 1 || acks[0]["id"] != "m5" || acks[0]["result"] != "refused" || acks[0]["reason"] != "turn_ended" {
		t.Fatalf("acks %v", acks)
	}
	if g.typed("claimed after the turn") {
		t.Fatal("a message claimed after the turn was typed")
	}
	ev := f.eventList()
	if slices.Contains(ev[indexOf(ev, "push:m5"):indexOf(ev, "ack:m5:ok")], "poll") {
		t.Fatalf("a poll was sent before the ack: %v", ev)
	}
}

func TestInboxNeverStartsATurnAndMapsReasons(t *testing.T) {
	f := newFakeAnyAgents(t)
	g := inboxRig(t, f, scenario())
	if _, err := g.r.Run(testCtx(t), turn("one"), &recSink{}); err != nil {
		t.Fatal(err)
	}
	g.r.handleInbox(context.Background(), "ctx-1", inbox.Message{ID: "m1", Text: "too late", Lane: "regular"})
	g.r.mu.Lock()
	g.r.turnID = ""
	g.r.mu.Unlock()
	g.r.handleInbox(context.Background(), "ctx-1", inbox.Message{ID: "m2", Text: "too early", Lane: "regular"})
	acks := f.ackList()
	if len(acks) != 2 || acks[0]["reason"] != "turn_ended" || acks[1]["reason"] != "not_ready" {
		t.Fatalf("acks %v", acks)
	}
	if g.typed("too late") || g.typed("too early") {
		t.Fatal("the poller started a turn")
	}
}

func TestInboxAckDoesNotHoldTurnEndPastTheContext(t *testing.T) {
	f := newFakeAnyAgents(t)
	f.slowID, f.ackWait = "m1", 1500*time.Millisecond
	g := inboxRig(t, f, scenario())
	if _, err := g.r.Run(testCtx(t), turn("one"), &recSink{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	began := time.Now()
	g.r.handleInbox(ctx, "ctx-1", inbox.Message{ID: "m1", Text: "late", Lane: "regular"})
	if took := time.Since(began); took > 700*time.Millisecond {
		t.Fatalf("handleInbox held the turn end for %v", took)
	}
	// The ack is still sent, and the next poller settles it before polling.
	if !g.r.settleInbox(context.Background()) {
		t.Fatal("settle failed")
	}
	if acks := f.ackList(); len(acks) != 1 || acks[0]["id"] != "m1" || acks[0]["reason"] != "turn_ended" {
		t.Fatalf("acks %v", acks)
	}
}

// sessionAfterRun is a Runner with a live idle session.
func sessionAfterRun(t *testing.T) (*rig, *session.Session) {
	t.Helper()
	g := inboxRig(t, newFakeAnyAgents(t), scenario())
	if _, err := g.r.Run(testCtx(t), turn("one"), &recSink{}); err != nil {
		t.Fatal(err)
	}
	g.r.mu.Lock()
	defer g.r.mu.Unlock()
	return g, g.r.sess
}

func (r *Runner) injectEvent(e session.Event) {
	r.mu.Lock()
	r.evq = append(r.evq, e)
	r.mu.Unlock()
	select {
	case r.evWake <- struct{}{}:
	default:
	}
}

func TestFollowOnIgnoresMessagesThePollerDidNotType(t *testing.T) {
	g, sess := sessionAfterRun(t)
	g.r.injectEvent(session.Event{Type: session.EventMessageDelivered, MessageID: "pub", TurnID: "t9", NewTurn: true})
	if id, ok := g.r.followOn(testCtx(t), sess); ok {
		t.Fatalf("followed a message typed through Runner.Deliver: %s", id)
	}
}

func TestFollowOnWaitsForTypingInFlight(t *testing.T) {
	g, sess := sessionAfterRun(t)
	g.r.mu.Lock()
	g.r.typing = 1 // deliverInto returned from the session but has not recorded the message yet
	g.r.mu.Unlock()
	type res struct {
		id string
		ok bool
	}
	done := make(chan res, 1)
	go func() { id, ok := g.r.followOn(testCtx(t), sess); done <- res{id, ok} }()
	select {
	case r := <-done:
		t.Fatalf("followOn concluded while a message was being typed: %+v", r)
	case <-time.After(150 * time.Millisecond):
	}
	g.r.mu.Lock()
	g.r.typing--
	g.r.noteTypedLocked("late")
	g.r.mu.Unlock()
	g.r.injectEvent(session.Event{Type: session.EventMessageDelivered, MessageID: "late", TurnID: "t2", NewTurn: true})
	select {
	case r := <-done:
		if !r.ok || r.id != "t2" {
			t.Fatalf("followOn %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("followOn did not return")
	}
}

func TestTypedMessagesSurviveAnApprovalPark(t *testing.T) {
	g := newRig(t, scenario(dangerScenario))
	sink := &recSink{}
	p := runToPending(t, g, "kick it", sink)
	g.r.mu.Lock()
	g.r.typed["mTyped"] = false // noted before the park (true would hold the resumed turn open for followOnWait)
	g.r.mu.Unlock()
	if _, err := p.Resume(testCtx(t), &runtime.ApprovalDecision{ID: p.Request().(*runtime.ApprovalRequest).ID, Approved: false}, sink); err != nil {
		t.Fatal(err)
	}
	g.r.mu.Lock()
	_, kept := g.r.typed["mTyped"]
	g.r.mu.Unlock()
	if !kept {
		t.Fatal("resume discarded a message typed before the park")
	}
}

func TestInboxSettleDoesNotWaitOnABackgroundFlushPastTheContext(t *testing.T) {
	f := newFakeAnyAgents(t)
	f.slowID, f.ackWait = "m9", 1500*time.Millisecond
	g := inboxRig(t, f, scenario())
	g.r.queueAck("ctx-1", "m9", inbox.ResultDelivered, "")
	go g.r.flushAcks(context.Background(), 1) // holds the flush for the slow ack
	time.Sleep(100 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	began := time.Now()
	if g.r.settleInbox(ctx) {
		t.Fatal("settle reported success with an ack outstanding")
	}
	if took := time.Since(began); took > 700*time.Millisecond {
		t.Fatalf("settleInbox held the turn end for %v", took)
	}
	// Without a deadline it still waits for the ack: nothing is polled before it is accepted.
	if !g.r.settleInbox(context.Background()) {
		t.Fatal("settle failed")
	}
	if acks := f.ackList(); len(acks) != 1 || acks[0]["id"] != "m9" {
		t.Fatalf("acks %v", acks)
	}
}

func TestFollowOnKeepsANewTurnEventThatArrivesBeforeTheTypingIsRecorded(t *testing.T) {
	g, sess := sessionAfterRun(t)
	g.r.mu.Lock()
	g.r.typing = 1
	g.r.mu.Unlock()
	g.r.injectEvent(session.Event{Type: session.EventMessageDelivered, MessageID: "early", TurnID: "t3", NewTurn: true})
	type res struct {
		id string
		ok bool
	}
	done := make(chan res, 1)
	go func() { id, ok := g.r.followOn(testCtx(t), sess); done <- res{id, ok} }()
	select {
	case r := <-done:
		t.Fatalf("followOn concluded with the typing in flight: %+v", r)
	case <-time.After(150 * time.Millisecond):
	}
	g.r.mu.Lock()
	g.r.typing--
	g.r.noteTypedLocked("early")
	g.r.mu.Unlock()
	select {
	case g.r.evWake <- struct{}{}:
	default:
	}
	select {
	case r := <-done:
		if !r.ok || r.id != "t3" {
			t.Fatalf("followOn %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("followOn did not return")
	}
}

func TestInboxAbandonedPollRefusesApprovalPendingWhenTheTurnParked(t *testing.T) {
	f := newFakeAnyAgents(t)
	g := inboxRig(t, f, scenario())
	g.r.mu.Lock()
	g.r.parked = &pendingTurn{} // drive returned Pending: the turn is parked for an approval
	g.r.mu.Unlock()
	ch := make(chan pollResult, 1)
	g.r.abandonPoll("ctx-1", ch)
	g.r.mu.Lock()
	g.r.parked = nil // the owner approves before the abandoned poll returns
	g.r.mu.Unlock()
	ch <- pollResult{msgs: []inbox.Message{{ID: "m5", Text: "claimed while parked", Lane: "regular"}}}
	g.r.settleInbox(context.Background())
	acks := f.ackList()
	if len(acks) != 1 || acks[0]["id"] != "m5" || acks[0]["result"] != "refused" || acks[0]["reason"] != "approval_pending" {
		t.Fatalf("acks %v", acks)
	}
}

func TestInboxAbandonedPollKeepsTurnEndedWhenALaterTurnParks(t *testing.T) {
	f := newFakeAnyAgents(t)
	g := inboxRig(t, f, scenario())
	ch := make(chan pollResult, 1)
	g.r.abandonPoll("ctx-1", ch) // the turn ended normally at stop
	g.r.mu.Lock()
	g.r.parked = &pendingTurn{} // a later turn parks before the poll returns
	g.r.mu.Unlock()
	ch <- pollResult{msgs: []inbox.Message{{ID: "m6", Text: "x", Lane: "regular"}}}
	g.r.settleInbox(context.Background())
	g.r.mu.Lock()
	g.r.parked = nil
	g.r.mu.Unlock()
	acks := f.ackList()
	if len(acks) != 1 || acks[0]["id"] != "m6" || acks[0]["reason"] != "turn_ended" {
		t.Fatalf("acks %v", acks)
	}
}

func TestInboxFlushAcksStopsWithTheCallerContext(t *testing.T) {
	f := newFakeAnyAgents(t)
	f.slowID, f.ackWait = "m1", 1500*time.Millisecond
	g := inboxRig(t, f, scenario())
	g.r.queueAck("ctx-1", "m1", inbox.ResultDelivered, "")
	g.r.queueAck("ctx-1", "m2", inbox.ResultDelivered, "")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	began := time.Now()
	if g.r.flushAcks(ctx, inboxAckTries) {
		t.Fatal("flush reported success with acks owed")
	}
	if took := time.Since(began); took > 700*time.Millisecond {
		t.Fatalf("flushAcks outlived its context: %v", took)
	}
	g.r.inboxS.mu.Lock()
	owed := len(g.r.inboxS.acks)
	g.r.inboxS.mu.Unlock()
	if owed != 2 {
		t.Fatalf("%d acks owed, want both still queued", owed)
	}
	if !g.r.settleInbox(context.Background()) {
		t.Fatal("settle failed")
	}
	// The cancelled request may have reached the server; the retry and the next ack follow it.
	acks := f.ackList()
	if n := len(acks); n < 2 || acks[n-2]["id"] != "m1" || acks[n-1]["id"] != "m2" {
		t.Fatalf("acks %v", acks)
	}
}

func TestConsumeFollowOnLimitDoesNotRetargetTheTurn(t *testing.T) {
	g, sess := sessionAfterRun(t)
	g.r.setTurn("t0")
	for i := 0; i <= maxFollowOn; i++ {
		cur, next, id := fmt.Sprintf("t%d", i), fmt.Sprintf("t%d", i+1), fmt.Sprintf("m%d", i+1)
		g.r.mu.Lock()
		g.r.noteTypedLocked(id)
		g.r.mu.Unlock()
		g.r.injectEvent(session.Event{Type: session.EventTurnCompleted, TurnID: cur})
		g.r.injectEvent(session.Event{Type: session.EventMessageDelivered, MessageID: id, TurnID: next, NewTurn: true})
	}
	if _, err := g.r.consume(testCtx(t), &recSink{}, sess, "t0"); err != nil {
		t.Fatal(err)
	}
	if got, want := g.r.currentTurn(), fmt.Sprintf("t%d", maxFollowOn); got != want {
		t.Fatalf("poller targets %q after the limit, want %q", got, want)
	}
}
