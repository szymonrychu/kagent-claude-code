package harness

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/szymonrychu/kagent-claude-code/internal/session"

	"github.com/google/uuid"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

func TestRunCompletesTurnAndMapsEventsInOrder(t *testing.T) {
	g := newRig(t, scenario(`{"match":"work","steps":[
		{"text":"looking"},
		{"tool":"mcp__files__read","input":{"path":"a.txt"},"result":"contents"},
		{"tool":"Bash","input":{"command":"false"},"result":"boom","fail":true},
		{"text":"all done"}]}`))
	sink := &recSink{}
	out, err := g.r.Run(testCtx(t), turn("work please"), sink)
	if err != nil || out.Failure != nil || out.Pending != nil {
		t.Fatalf("outcome %+v err %v", out, err)
	}
	log := sink.snapshot()
	if log[0] != "started" || len(sink.started) != 1 {
		t.Fatalf("session started first: %v", log)
	}
	if _, err := uuid.Parse(sink.started[0]); err != nil {
		t.Fatalf("continuation id %q is not a uuid", sink.started[0])
	}
	if !(indexOf(log, "text") < indexOf(log, "call:mcp__files__read") &&
		indexOf(log, "call:mcp__files__read") < indexOf(log, "result:toolu_2") &&
		indexOf(log, "result:toolu_2") < indexOf(log, "call:Bash")) {
		t.Fatalf("order: %v", log)
	}
	if got := sink.text.String(); !strings.Contains(got, "looking") || !strings.Contains(got, "all done") {
		t.Fatalf("text %q", got)
	}
	call := sink.calls[0]
	if call.MCPServer != "files" || call.MCPTool != "read" || call.Arguments["path"] != "a.txt" || call.ID != "toolu_2" {
		t.Fatalf("mcp call %+v", call)
	}
	if sink.calls[1].MCPServer != "" {
		t.Fatalf("Bash is not an mcp tool: %+v", sink.calls[1])
	}
	if r := sink.results[0]; r.Name != "mcp__files__read" || r.IsError || r.Result != "contents" {
		t.Fatalf("result %+v", r)
	}
	if !sink.results[1].IsError {
		t.Fatalf("failed tool must be an error result: %+v", sink.results[1])
	}
	if len(sink.models) != 4 {
		t.Fatalf("model calls = %d", len(sink.models))
	}
	m := sink.models[0]
	if m.Provider != "anthropic" || m.RequestModel != "test-model" || m.ResponseModel != "fake-model" ||
		m.ResponseID == "" || m.InputTokens != 10 || m.OutputTokens != 5 || m.End.Before(m.Start) || m.End.IsZero() {
		t.Fatalf("model call %+v", m)
	}
}

func TestSecondRunReusesLiveSession(t *testing.T) {
	g := newRig(t, scenario())
	sink := &recSink{}
	for _, p := range []string{"one", "two"} {
		if out, err := g.r.Run(testCtx(t), turn(p), sink); err != nil || out.Failure != nil {
			t.Fatalf("%s: %+v %v", p, out, err)
		}
	}
	if n := len(g.launches()); n != 1 {
		t.Fatalf("claude launched %d times", n)
	}
	if len(sink.started) != 1 {
		t.Fatalf("session started %d times", len(sink.started))
	}
	if !strings.Contains(sink.text.String(), "echo: two") {
		t.Fatalf("text %q", sink.text.String())
	}
}

func TestRunAfterRestartResumes(t *testing.T) {
	g := newRig(t, scenario())
	first := &recSink{}
	if _, err := g.r.Run(testCtx(t), turn("one"), first); err != nil {
		t.Fatal(err)
	}
	id := first.started[0]
	g.restart()
	second := &recSink{}
	tn := turn("two")
	tn.ContinuationID = id
	if out, err := g.r.Run(testCtx(t), tn, second); err != nil || out.Failure != nil {
		t.Fatalf("%+v %v", out, err)
	}
	argvs := g.launches()
	if len(argvs) != 2 {
		t.Fatalf("launches %v", argvs)
	}
	if !slices.Contains(argvs[0], "--session-id") || !slices.Contains(argvs[1], "--resume") || !slices.Contains(argvs[1], id) {
		t.Fatalf("argv %v then %v", argvs[0], argvs[1])
	}
	if !slices.Equal(second.started, []string{id}) {
		t.Fatalf("restarted session reports %v, want %s", second.started, id)
	}
}

func TestRunCanceledInterruptsAndReturnsContextCanceled(t *testing.T) {
	g := newRig(t, scenario(`{"match":"slow","steps":[{"text":"starting"},{"sleep":30},{"text":"never"}]}`))
	ctx, cancel := context.WithCancel(testCtx(t))
	sink := &recSink{}
	done := make(chan error, 1)
	go func() { _, err := g.r.Run(ctx, turn("slow"), sink); done <- err }()
	deadline := time.Now().Add(20 * time.Second)
	for indexOf(sink.snapshot(), "text") < 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	// The session survives the interrupt and runs the next turn.
	if out, err := g.r.Run(testCtx(t), turn("again"), &recSink{}); err != nil || out.Failure != nil {
		t.Fatalf("after cancel: %+v %v", out, err)
	}
}

func TestRunFailureIsSafeAndBounded(t *testing.T) {
	g := newRig(t, scenario(`{"match":"fatal","steps":[{"print":"\r\nAPI Error: 401 invalid credentials sk-ant-secret0123456789abcdef\r\n"},{"sleep":30}]}`),
		func(c *RunnerConfig) { c.Env = append(c.Env, "SECRET_TOKEN=sk-ant-secret0123456789abcdef") })
	out, err := g.r.Run(testCtx(t), turn("fatal"), &recSink{})
	if err != nil || out.Failure == nil || out.Pending != nil {
		t.Fatalf("outcome %+v err %v", out, err)
	}
	if m := out.Failure.Message; m == "" || len(m) > 512 || strings.Contains(m, "secret0123456789abcdef") {
		t.Fatalf("failure message %q", m)
	}
}

func TestSinkErrorAbortsTheTurn(t *testing.T) {
	g := newRig(t, scenario(`{"match":"slow","steps":[{"text":"hi"},{"sleep":30}]}`))
	sink := &recSink{failOn: "text"}
	_, err := g.r.Run(testCtx(t), turn("slow"), sink)
	if !errors.Is(err, errSink) {
		t.Fatalf("err = %v", err)
	}
	if out, err := g.r.Run(testCtx(t), turn("next"), &recSink{}); err != nil || out.Failure != nil {
		t.Fatalf("after abort: %+v %v", out, err)
	}
}

func TestSplitMCPName(t *testing.T) {
	for in, want := range map[string][2]string{
		"mcp__srv__tool": {"srv", "tool"}, "mcp__a-b__do__it": {"a-b", "do__it"},
		"Bash": {"", ""}, "mcp__x": {"", ""}, "mcp____t": {"", ""},
	} {
		if s, tl := splitMCPName(in); s != want[0] || tl != want[1] {
			t.Errorf("%s -> %q %q", in, s, tl)
		}
	}
}

func TestDeliverIsTheMidTurnSeam(t *testing.T) {
	g := newRig(t, scenario())
	if _, err := g.r.Deliver("hi", session.LaneRegular); err == nil {
		t.Fatal("Deliver without a live session must fail")
	}
	if _, err := g.r.Run(testCtx(t), turn("one"), &recSink{}); err != nil {
		t.Fatal(err)
	}
	d, err := g.r.Deliver("more", session.LaneRegular)
	if err != nil || !d.NewTurn {
		t.Fatalf("delivery %+v err %v", d, err)
	}
}

var _ runtime.EventSink = (*recSink)(nil)
