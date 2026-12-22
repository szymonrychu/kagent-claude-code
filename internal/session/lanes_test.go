package session

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestRegularMessageIsDeliveredAtNextToolBoundaryInsideTheTurn(t *testing.T) {
	h := newHarness(t, scenario("", turnOf("work", false, 0,
		`{"tool": "Bash", "input": {"command": "ls"}, "result": "a b", "sleep": 0.6}`, `{"text": "all done"}`)))
	h.start()
	turnID := h.submit("do some work")
	h.wait("tool call", ofType(EventToolCall))
	d, err := h.sess.Deliver("also count them", LaneRegular)
	if err != nil || d.NewTurn || d.TurnID != turnID || d.MessageID == "" {
		t.Fatalf("delivery = %+v err %v", d, err)
	}
	delivered := h.wait("delivered", ofType(EventMessageDelivered))
	done := h.wait("completed", ofType(EventTurnCompleted))
	if delivered.MessageID != d.MessageID || delivered.TurnID != turnID || done.TurnID != turnID || done.Text != "all done" {
		t.Fatalf("delivered %+v done %+v", delivered, done)
	}
	if h.events.index(EventMessageDelivered) > h.events.index(EventTurnCompleted) {
		t.Fatalf("order = %v", h.events.types())
	}
	if h.events.count(EventMessageDropped) != 0 {
		t.Fatal("a delivered message must not be dropped")
	}
	in := h.inputs()
	want := "\x1b[200~also count them\n\n<!-- kagent message: " + d.MessageID + " -->\x1b[201~"
	if countInputs(in, want) != 1 || countInputs(in, "\x1b[13;5u") != 0 {
		t.Fatalf("inputs = %q", in)
	}
}

func TestInterruptLaneUsesCtrlEnterAndDeliversWithoutWaiting(t *testing.T) {
	h := newHarness(t, scenario("", turnOf("work", false, 0,
		`{"tool": "Bash", "input": {"command": "sleep"}, "result": "slept", "sleep": 2.5}`, `{"text": "all done"}`)))
	h.start()
	h.submit("do some work")
	h.wait("tool call", ofType(EventToolCall))
	_, err := h.sess.Deliver("stop and look at this", LaneInterrupt)
	if err != nil {
		t.Fatal(err)
	}
	h.wait("delivered", ofType(EventMessageDelivered))
	if h.events.count(EventToolResult) != 0 {
		t.Fatalf("the message arrived only at the tool boundary: %v", h.events.types())
	}
	if countInputs(h.inputs(), "\x1b[13;5u") != 1 {
		t.Fatalf("inputs = %q", h.inputs())
	}
	h.wait("completed", ofType(EventTurnCompleted))
}

func TestDialogRefusesDelivery(t *testing.T) {
	h := newHarness(t, scenario("", turnOf("ask", false, 0,
		`{"tool": "Bash", "input": {"command": "x"}, "result": "ok", "permission": true}`, `{"text": "after"}`)))
	h.start()
	h.submit("ask me first")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(strings.ToLower(h.sess.Tail(600)), "doyouwanttoproceed") &&
		!strings.Contains(h.sess.Tail(600), "Do you want to proceed?") {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if _, err := h.sess.Deliver("sneak in", LaneRegular); !errors.Is(err, ErrDialogOpen) {
		t.Fatalf("err = %v", err)
	}
	if _, err := h.sess.Deliver("sneak in", LaneInterrupt); !errors.Is(err, ErrDialogOpen) {
		t.Fatalf("interrupt lane err = %v", err)
	}
	for _, in := range h.inputs() {
		if strings.Contains(in, "sneak in") {
			t.Fatalf("text was typed into a dialog: %q", in)
		}
	}
	// ESC at the permission prompt interrupts the tool use and the turn.
	if err := h.sess.Interrupt(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.wait("interrupted", ofType(EventTurnInterrupted))
	h.waitState(StateReady)
}

func TestUndeliveredMessageIsDroppedWhenTurnEnds(t *testing.T) {
	h := newHarness(t, scenario("", turnOf("quiet", false, 0, `{"sleep": 0.5}`, `{"text": "the end"}`)))
	h.start()
	turnID := h.submit("a quiet one")
	h.wait("turn started", ofType(EventTurnStarted))
	d, err := h.sess.Deliver("will not make it", LaneRegular)
	if err != nil {
		t.Fatal(err)
	}
	dropped := h.wait("dropped", ofType(EventMessageDropped))
	done := h.wait("completed", ofType(EventTurnCompleted))
	if dropped.MessageID != d.MessageID || dropped.Reason != "not_delivered" || dropped.TurnID != turnID || done.Text != "the end" {
		t.Fatalf("dropped %+v done %+v", dropped, done)
	}
	if h.events.count(EventMessageDelivered) != 0 {
		t.Fatal("not delivered")
	}
}

func TestDeliverOnReadySessionStartsATurn(t *testing.T) {
	h := newHarness(t, scenario(""))
	h.start()
	d, err := h.sess.Deliver("start me up", LaneRegular)
	if err != nil || !d.NewTurn || d.TurnID == "" || d.MessageID != "" {
		t.Fatalf("delivery = %+v err %v", d, err)
	}
	done := h.wait("completed", ofType(EventTurnCompleted))
	if done.TurnID != d.TurnID || done.Text != "echo: start me up" {
		t.Fatalf("done = %+v", done)
	}
}

func TestDeliverRejectsSlashCommandsBadLanesAndUnstartedSessions(t *testing.T) {
	h := newHarness(t, scenario(""))
	if _, err := h.sess.Deliver("hello", LaneRegular); !errors.Is(err, ErrNotReady) {
		t.Fatalf("before start: %v", err)
	}
	h.start()
	if _, err := h.sess.Deliver("/clear", LaneRegular); !errors.Is(err, ErrSlashCommand) {
		t.Fatalf("slash: %v", err)
	}
	if _, err := h.sess.Deliver("hello", Lane("idle")); !errors.Is(err, ErrBadLane) {
		t.Fatalf("lane: %v", err)
	}
}
