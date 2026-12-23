package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/szymonrychu/kagent-claude-code/internal/inbox"
)

// fakeAnyAgents is a scripted any-agents inbox.
type fakeAnyAgents struct {
	mu      sync.Mutex
	queue   []map[string]string
	polls   []time.Time
	acks    []map[string]string
	auth    []string
	failing bool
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
}

func (f *fakeAnyAgents) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	if strings.HasSuffix(r.URL.Path, "/inbox/poll") {
		f.polls = append(f.polls, time.Now())
		if f.failing {
			f.mu.Unlock()
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		out := f.queue
		f.queue = nil
		f.mu.Unlock()
		if len(out) == 0 {
			select { // a short long-poll
			case <-time.After(50 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"messages": out})
		return
	}
	var ack map[string]string
	_ = json.Unmarshal(body, &ack)
	parts := strings.Split(r.URL.Path, "/")
	ack["id"] = parts[len(parts)-2]
	f.acks = append(f.acks, ack)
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
	for _, a := range f.auth {
		if a != "" {
			t.Fatalf("a credential was sent: %q", a)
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
