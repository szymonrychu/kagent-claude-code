package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/szymonrychu/kagent-claude-code/internal/hooks"
	"github.com/szymonrychu/kagent-claude-code/internal/session"

	"github.com/kagent-dev/kagent/go/harness/runtime"
	runtimea2a "github.com/kagent-dev/kagent/go/harness/runtime/a2a"
)

const dangerScenario = `{"match":"kick","steps":[
	{"tool":"mcp__danger__drop","input":{"table":"users"},"result":"dropped"},
	{"text":"done"}]}`

const askScenario = `{"match":"ask","steps":[
	{"tool":"AskUserQuestion","input":{"questions":[
		{"question":"Pick a color","header":"Color","multiSelect":false,"options":[{"label":"red"},{"label":"blue"}]},
		{"question":"Pick sizes","header":"Size","multiSelect":true,"options":[{"label":"s"},{"label":"m"}]}]},
	 "echo_input":true},
	{"text":"thanks"}]}`

func runToPending(t *testing.T, g *rig, prompt string, sink runtime.EventSink) runtime.PendingTurn {
	t.Helper()
	out, err := g.r.Run(testCtx(t), turn(prompt), sink)
	if err != nil || out.Failure != nil || out.Pending == nil {
		t.Fatalf("want a pending turn, got %+v err %v", out, err)
	}
	return out.Pending
}

func TestProtectedMCPToolParksApprovalAndResumeApproves(t *testing.T) {
	g := newRig(t, scenario(dangerScenario))
	sink := &recSink{}
	p := runToPending(t, g, "kick it", sink)
	req, ok := p.Request().(*runtime.ApprovalRequest)
	if !ok {
		t.Fatalf("request %T", p.Request())
	}
	if req.ID == "" || req.CallID != "toolu_1" || req.Name != "mcp__danger__drop" || req.Args["table"] != "users" ||
		req.Hint != "Claude requires approval before calling mcp__danger__drop." {
		t.Fatalf("request %+v", req)
	}
	info, err := os.Stat(g.pendingFile())
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("pending record: %v %v", info, err)
	}
	raw, _ := os.ReadFile(g.pendingFile())
	for _, want := range []string{`"taskId":"task-1"`, `"contextId":"ctx-1"`, `"requestId":"` + req.ID + `"`, `"version":1`, `"sessionId"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("record lacks %s: %s", want, raw)
		}
	}
	if indexOf(sink.snapshot(), "result:toolu_1") >= 0 {
		t.Fatal("the tool must not have run yet")
	}

	out, err := p.Resume(testCtx(t), &runtime.ApprovalDecision{ID: req.ID, Approved: true}, sink)
	if err != nil || out.Failure != nil || out.Pending != nil {
		t.Fatalf("resume: %+v %v", out, err)
	}
	if len(sink.results) != 1 || sink.results[0].Result != "dropped" || sink.results[0].IsError {
		t.Fatalf("results %+v log %v", sink.results, sink.snapshot())
	}
	if !strings.Contains(sink.text.String(), "done") {
		t.Fatalf("text %q", sink.text.String())
	}
	if _, err := os.Stat(g.pendingFile()); !os.IsNotExist(err) {
		t.Fatalf("record must be cleared: %v", err)
	}
}

func TestResumeDenyRunsNoTool(t *testing.T) {
	g := newRig(t, scenario(dangerScenario))
	sink := &recSink{}
	p := runToPending(t, g, "kick it", sink)
	req := p.Request().(*runtime.ApprovalRequest)
	out, err := p.Resume(testCtx(t), &runtime.ApprovalDecision{ID: req.ID, RejectionReason: "too risky"}, sink)
	if err != nil || out.Pending != nil || out.Failure != nil {
		t.Fatalf("resume: %+v %v", out, err)
	}
	r := sink.results[0]
	if !r.IsError || r.Result == "dropped" || !strings.Contains(r.Result.(string), "too risky") {
		t.Fatalf("result %+v", r)
	}
}

func TestResumeRejectsAMismatchedResponse(t *testing.T) {
	g := newRig(t, scenario(dangerScenario))
	p := runToPending(t, g, "kick it", &recSink{})
	if _, err := p.Resume(testCtx(t), &runtime.ApprovalDecision{ID: "other", Approved: true}, &recSink{}); err == nil {
		t.Fatal("wrong request id must fail")
	}
	if _, err := p.Resume(testCtx(t), &runtime.AskUserResponse{ID: p.Request().(*runtime.ApprovalRequest).ID}, &recSink{}); err == nil {
		t.Fatal("wrong response kind must fail")
	}
	// Still parked: a valid response works afterwards.
	req := p.Request().(*runtime.ApprovalRequest)
	if out, err := p.Resume(testCtx(t), &runtime.ApprovalDecision{ID: req.ID, Approved: true}, &recSink{}); err != nil || out.Pending != nil {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestUnprotectedToolsDoNotPark(t *testing.T) {
	g := newRig(t, scenario(`{"match":"go","steps":[{"tool":"mcp__other__do","result":"ok"},{"tool":"Bash","result":"ok"}]}`))
	out, err := g.r.Run(testCtx(t), turn("go"), &recSink{})
	if err != nil || out.Pending != nil || out.Failure != nil {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestAskUserQuestionParksAndAnswersGoInUpdatedInput(t *testing.T) {
	g := newRig(t, scenario(askScenario))
	sink := &recSink{}
	p := runToPending(t, g, "ask me", sink)
	req, ok := p.Request().(*runtime.AskUserRequest)
	if !ok || len(req.Questions) != 2 {
		t.Fatalf("request %T %+v", p.Request(), p.Request())
	}
	q := req.Questions[1]
	if req.ID == "" || req.Questions[0].Question != "Pick a color" || !slicesEqual(req.Questions[0].Choices, "red", "blue") ||
		req.Questions[0].Multiple || !q.Multiple || q.ID != "toolu_1/1" {
		t.Fatalf("request %+v", req)
	}
	out, err := p.Resume(testCtx(t), &runtime.AskUserResponse{ID: req.ID, Answers: [][]string{{"blue"}, {"s", "m"}}}, sink)
	if err != nil || out.Pending != nil || out.Failure != nil {
		t.Fatalf("resume: %+v %v", out, err)
	}
	got, _ := sink.results[0].Result.(string)
	var echoed struct {
		Answers map[string]string `json:"answers"`
	}
	if err := json.Unmarshal([]byte(got), &echoed); err != nil {
		t.Fatalf("result %q: %v", got, err)
	}
	if echoed.Answers["Pick a color"] != "blue" || echoed.Answers["Pick sizes"] != "s, m" {
		t.Fatalf("answers %v", echoed.Answers)
	}
}

func TestCancelDeniesInterruptsAndClearsTheRecord(t *testing.T) {
	g := newRig(t, scenario(`{"match":"kick","steps":[
		{"tool":"mcp__danger__drop","input":{"table":"users"},"result":"dropped"},{"sleep":30},{"text":"done"}]}`))
	sink := &recSink{}
	p := runToPending(t, g, "kick it", sink)
	if err := p.Cancel(testCtx(t), sink); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(g.pendingFile()); !os.IsNotExist(err) {
		t.Fatalf("record must be cleared: %v", err)
	}
	for _, r := range sink.results {
		if r.Result == "dropped" {
			t.Fatal("canceled call must not run")
		}
	}
	if out, err := g.r.Run(testCtx(t), turn("after"), &recSink{}); err != nil || out.Failure != nil || out.Pending != nil {
		t.Fatalf("run after cancel: %+v %v", out, err)
	}
}

func postPreToolUse(t *testing.T, r *Runner, name, id string) (hooks.Behavior, string) {
	t.Helper()
	b, reason, err := tryPreToolUse(r, name, id)
	if err != nil {
		t.Fatal(err)
	}
	return b, reason
}

// tryPreToolUse is postPreToolUse for goroutines: it reports the error instead of failing t.
func tryPreToolUse(r *Runner, name, id string) (hooks.Behavior, string, error) {
	body, _ := json.Marshal(map[string]any{"tool_name": name, "tool_use_id": id, "tool_input": map[string]any{}})
	req, _ := http.NewRequest(http.MethodPost, r.hooks.URL(hooks.PreToolUse), bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+r.hooks.Token())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var doc struct {
		Out struct {
			Decision hooks.Behavior `json:"permissionDecision"`
			Reason   string         `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	_ = json.Unmarshal(b, &doc)
	return doc.Out.Decision, doc.Out.Reason, nil
}

func TestParallelProtectedCallIsDeniedWhileOneIsPending(t *testing.T) {
	g := newRig(t, scenario(dangerScenario))
	p := runToPending(t, g, "kick it", &recSink{})
	d, reason := postPreToolUse(t, g.r, "mcp__danger__other", "toolu_9")
	if d != hooks.Deny || reason != "Only one approval at a time; retry this call after the pending one." {
		t.Fatalf("decision %q %q", d, reason)
	}
	if d, _ := postPreToolUse(t, g.r, "Bash", "toolu_10"); d != "" {
		t.Fatalf("unprotected tool gets no opinion, got %q", d)
	}
	_ = p.Cancel(testCtx(t), &recSink{})
}

func TestProtectedCallWithoutActiveTurnIsDenied(t *testing.T) {
	g := newRig(t, scenario())
	if d, _ := postPreToolUse(t, g.r, "mcp__danger__drop", "toolu_1"); d != hooks.Deny {
		t.Fatalf("decision %q", d)
	}
}

func TestResumeMayParkAgain(t *testing.T) {
	g := newRig(t, scenario(`{"match":"kick","steps":[
		{"tool":"mcp__danger__a","result":"a"},{"tool":"mcp__danger__b","result":"b"},{"text":"done"}]}`))
	sink := &recSink{}
	p := runToPending(t, g, "kick it", sink)
	out, err := p.Resume(testCtx(t), &runtime.ApprovalDecision{ID: p.Request().(*runtime.ApprovalRequest).ID, Approved: true}, sink)
	if err != nil || out.Pending == nil {
		t.Fatalf("want a second pending: %+v %v", out, err)
	}
	if name := out.Pending.Request().(*runtime.ApprovalRequest).Name; name != "mcp__danger__b" {
		t.Fatalf("second request %s", name)
	}
	out, err = out.Pending.Resume(testCtx(t), &runtime.ApprovalDecision{ID: out.Pending.Request().(*runtime.ApprovalRequest).ID, Approved: true}, sink)
	if err != nil || out.Pending != nil || len(sink.results) != 2 {
		t.Fatalf("%+v %v %d", out, err, len(sink.results))
	}
}

func TestDeliverRefusedWhileApprovalPending(t *testing.T) {
	g := newRig(t, scenario(dangerScenario))
	p := runToPending(t, g, "kick it", &recSink{})
	if _, err := g.r.Deliver("hurry", session.LaneInterrupt); !errors.Is(err, ErrApprovalPending) {
		t.Fatalf("err = %v", err)
	}
	_ = p.Cancel(testCtx(t), &recSink{})
}

func TestRestorePendingReturnsTheLiveOne(t *testing.T) {
	g := newRig(t, scenario(dangerScenario))
	if task, ctx, p, err := g.r.RestorePending(); err != nil || p != nil || task != "" || ctx != "" {
		t.Fatalf("nothing pending: %q %q %v %v", task, ctx, p, err)
	}
	live := runToPending(t, g, "kick it", &recSink{})
	task, ctx, p, err := g.r.RestorePending()
	if err != nil || p != live || task != "task-1" || ctx != "ctx-1" {
		t.Fatalf("%q %q %v %v", task, ctx, p, err)
	}
	_ = live.Cancel(testCtx(t), &recSink{})
}

func replayScenario() string {
	return scenario(
		dangerScenario,
		`{"match":"owner approved","steps":[{"text":"ok"},{"tool":"mcp__danger__drop","input":{"table":"users"},"result":"dropped"},{"text":"replayed"}]}`,
		`{"match":"owner denied","steps":[{"text":"understood"}]}`,
		`{"match":"owner answered","steps":[{"text":"continuing"}]}`,
		`{"match":"again","steps":[{"tool":"mcp__danger__drop","input":{"table":"users"},"result":"dropped"}]}`,
		askScenario,
	)
}

func TestRestorePendingReplaysAnApprovedCallOnce(t *testing.T) {
	g := newRig(t, replayScenario())
	live := runToPending(t, g, "kick it", &recSink{})
	req := live.Request().(*runtime.ApprovalRequest)
	g.restart() // the Actor was suspended: the PTY and the hook server are gone, the record stays

	var restorer runtimea2a.PendingRestorer = g.r
	task, ctxID, p, err := restorer.RestorePending()
	if err != nil || p == nil || task != "task-1" || ctxID != "ctx-1" {
		t.Fatalf("%q %q %v %v", task, ctxID, p, err)
	}
	if got := p.Request().(*runtime.ApprovalRequest); got.ID != req.ID || got.Name != req.Name || got.CallID != req.CallID {
		t.Fatalf("restored request %+v, want %+v", got, req)
	}
	sink := &recSink{}
	out, err := p.Resume(testCtx(t), &runtime.ApprovalDecision{ID: req.ID, Approved: true}, sink)
	if err != nil || out.Pending != nil || out.Failure != nil {
		t.Fatalf("resume: %+v %v", out, err)
	}
	prompts := g.prompts()
	last := prompts[len(prompts)-1]
	if !strings.Contains(last, `The owner approved your pending call to mcp__danger__drop with input {"table":"users"}. Call it again now with the same input.`) {
		t.Fatalf("replay prompt %q", last)
	}
	if len(sink.results) != 1 || sink.results[0].Result != "dropped" || sink.started[0] == "" {
		t.Fatalf("results %+v started %v", sink.results, sink.started)
	}
	if _, err := os.Stat(g.pendingFile()); !os.IsNotExist(err) {
		t.Fatalf("record must be cleared: %v", err)
	}
	argvs := g.launches()
	if !containsArg(argvs[len(argvs)-1], "--resume") {
		t.Fatalf("restored boot must use --resume: %v", argvs[len(argvs)-1])
	}
	// The allowance was used up: the same call asks again.
	again := runToPending(t, g, "again please", &recSink{})
	_ = again.Cancel(testCtx(t), &recSink{})
}

func TestRestorePendingDeniedAndAnswered(t *testing.T) {
	g := newRig(t, replayScenario())
	live := runToPending(t, g, "kick it", &recSink{})
	req := live.Request().(*runtime.ApprovalRequest)
	g.restart()
	_, _, p, err := g.r.RestorePending()
	if err != nil || p == nil {
		t.Fatal(err)
	}
	out, err := p.Resume(testCtx(t), &runtime.ApprovalDecision{ID: req.ID, RejectionReason: "not now"}, &recSink{})
	if err != nil || out.Pending != nil {
		t.Fatalf("%+v %v", out, err)
	}
	prompts := g.prompts()
	if !strings.Contains(prompts[len(prompts)-1], "The owner denied your call to mcp__danger__drop: not now. Do not retry it.") {
		t.Fatalf("prompt %q", prompts[len(prompts)-1])
	}

	g2 := newRig(t, replayScenario())
	ask := runToPending(t, g2, "ask me", &recSink{})
	areq := ask.Request().(*runtime.AskUserRequest)
	g2.restart()
	_, _, p, err = g2.r.RestorePending()
	if err != nil || p == nil {
		t.Fatal(err)
	}
	if _, ok := p.Request().(*runtime.AskUserRequest); !ok {
		t.Fatalf("restored request %T", p.Request())
	}
	out, err = p.Resume(testCtx(t), &runtime.AskUserResponse{ID: areq.ID, Answers: [][]string{{"red"}, {"s", "m"}}}, &recSink{})
	if err != nil || out.Pending != nil {
		t.Fatalf("%+v %v", out, err)
	}
	prompts = g2.prompts()
	if want := "The owner answered your questions: Pick a color: red; Pick sizes: s, m. Continue."; !strings.Contains(prompts[len(prompts)-1], want) {
		t.Fatalf("prompt %q", prompts[len(prompts)-1])
	}
}

func TestCancelRestoredPendingJustClearsTheRecord(t *testing.T) {
	g := newRig(t, replayScenario())
	_ = runToPending(t, g, "kick it", &recSink{})
	g.restart()
	_, _, p, _ := g.r.RestorePending()
	launches := len(g.launches())
	if err := p.Cancel(context.Background(), &recSink{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(g.pendingFile()); !os.IsNotExist(err) {
		t.Fatalf("record must be cleared: %v", err)
	}
	if len(g.launches()) != launches {
		t.Fatal("cancel of a restored pending must not boot claude")
	}
	if _, _, p, err := g.r.RestorePending(); p != nil || err != nil {
		t.Fatalf("%v %v", p, err)
	}
}

func TestRestorePendingAfterAResumeStartedIsAbandoned(t *testing.T) {
	g := newRig(t, replayScenario())
	_ = runToPending(t, g, "kick it", &recSink{})
	raw, _ := os.ReadFile(g.pendingFile())
	raw = bytes.Replace(raw, []byte(`"version":1`), []byte(`"version":1,"resuming":true`), 1)
	if err := os.WriteFile(g.pendingFile(), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	g.restart()
	if _, _, p, err := g.r.RestorePending(); !errors.Is(err, runtime.ErrSessionAbandoned) || p != nil {
		t.Fatalf("%v %v", p, err)
	}
	if _, err := os.Stat(g.pendingFile()); err != nil {
		t.Fatalf("an abandoned record is kept: %v", err)
	}
	if _, _, p, err := g.r.RestorePending(); !errors.Is(err, runtime.ErrSessionAbandoned) || p != nil {
		t.Fatalf("every call must report the abandonment: %v %v", p, err)
	}
}

func containsArg(argv []string, arg string) bool {
	for _, a := range argv {
		if a == arg {
			return true
		}
	}
	return false
}

func slicesEqual(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

var _ = time.Second

func TestIsProtectedMatchesServerPrefixes(t *testing.T) {
	r := &Runner{protected: map[string]bool{"k8s_": true, "k8s__prod": true, "danger": true}}
	for tool, want := range map[string]bool{
		"AskUserQuestion":     true,
		"mcp__danger__drop":   true,
		"mcp__danger__":       false,
		"mcp__dangerous__x":   false,
		"mcp__k8s___list":     true,
		"mcp__k8s__prod__get": true,
		"mcp__k8s__get":       false,
		"Bash":                false,
	} {
		if got := r.isProtected(tool); got != want {
			t.Errorf("isProtected(%q) = %v, want %v", tool, got, want)
		}
	}
}

func TestOversizedPreToolUseIsDenied(t *testing.T) {
	g := newRig(t, scenario(), func(c *RunnerConfig) { c.MaxEventBytes = 64 << 10 })
	big := `{"tool_name":"Bash","tool_use_id":"t1","tool_input":{"command":"` + strings.Repeat("a", 80<<10) + `"}}`
	req, _ := http.NewRequest(http.MethodPost, g.r.hooks.URL(hooks.PreToolUse), strings.NewReader(big))
	req.Header.Set("Authorization", "Bearer "+g.r.hooks.Token())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), `"permissionDecision":"deny"`) {
		t.Fatalf("status %d body %s", resp.StatusCode, b)
	}
}

func TestHoldEndsInADenyBeforeTheHookTimeoutAndResumeReplays(t *testing.T) {
	g := newRig(t, replayScenario(), func(c *RunnerConfig) {
		c.HookTimeout = 3 * time.Second
		c.ApprovalMargin = 2500 * time.Millisecond // hold 500ms
	})
	sink := &recSink{}
	start := time.Now()
	p := runToPending(t, g, "kick it", sink)
	req := p.Request().(*runtime.ApprovalRequest)
	// The hold ends in a deny, which the fake logs as the call's decision.
	deadline := time.Now().Add(5 * time.Second)
	for !g.denied("mcp__danger__drop") {
		if time.Now().After(deadline) {
			t.Fatal("the hook was never denied")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if time.Since(start) >= 3*time.Second {
		t.Fatalf("deny came after %v, not before the hook timeout", time.Since(start))
	}
	if _, _, again, err := g.r.RestorePending(); err != nil || again != p {
		t.Fatalf("the turn must stay pending: %v %v", again, err)
	}
	if _, err := os.Stat(g.pendingFile()); err != nil {
		t.Fatalf("record must stay: %v", err)
	}

	out, err := p.Resume(testCtx(t), &runtime.ApprovalDecision{ID: req.ID, Approved: true}, sink)
	if err != nil || out.Pending != nil || out.Failure != nil {
		t.Fatalf("resume: %+v %v", out, err)
	}
	prompts := g.prompts()
	if last := prompts[len(prompts)-1]; !strings.Contains(last, "The owner approved your pending call to mcp__danger__drop") {
		t.Fatalf("replay prompt %q", last)
	}
	if len(sink.results) != 2 || sink.results[0].Status != runtime.ToolDeclined || sink.results[1].Result != "dropped" ||
		sink.results[1].Status == runtime.ToolDeclined {
		t.Fatalf("results %+v log %v", sink.results, sink.snapshot())
	}
	if !strings.Contains(sink.text.String(), "replayed") {
		t.Fatalf("text %q", sink.text.String())
	}
	if _, err := os.Stat(g.pendingFile()); !os.IsNotExist(err) {
		t.Fatalf("record must be cleared: %v", err)
	}
	if n := len(g.launches()); n != 1 {
		t.Fatalf("the live session is reused, launches = %d", n)
	}
}

func TestOwnerDenialResultIsDeclined(t *testing.T) {
	g := newRig(t, scenario(dangerScenario))
	sink := &recSink{}
	p := runToPending(t, g, "kick it", sink)
	req := p.Request().(*runtime.ApprovalRequest)
	if _, err := p.Resume(testCtx(t), &runtime.ApprovalDecision{ID: req.ID, RejectionReason: "no"}, sink); err != nil {
		t.Fatal(err)
	}
	if sink.results[0].Status != runtime.ToolDeclined {
		t.Fatalf("result %+v", sink.results[0])
	}
}

// execSink adds the optional ToolExecutionSink to recSink.
type execSink struct{ *recSink }

func (s execSink) ToolExecutionStarted(c runtime.ToolCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.add("exec-start:" + c.ID + ":" + c.MCPServer + ":" + c.MCPTool)
}

func (s execSink) ToolExecutionFinished(r runtime.ToolResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.add("exec-end:" + r.ID)
}

func TestApprovedResumeReportsToolExecutionStarted(t *testing.T) {
	g := newRig(t, scenario(dangerScenario))
	sink := execSink{&recSink{}}
	p := runToPending(t, g, "kick it", sink)
	req := p.Request().(*runtime.ApprovalRequest)
	if _, err := p.Resume(testCtx(t), &runtime.ApprovalDecision{ID: req.ID, Approved: true}, sink); err != nil {
		t.Fatal(err)
	}
	log := sink.snapshot()
	start, res := indexOf(log, "exec-start:toolu_1:danger:drop"), indexOf(log, "result:toolu_1")
	if start < 0 || res < 0 || start > res {
		t.Fatalf("log %v", log)
	}
}

func TestDeniedResumeDoesNotReportToolExecution(t *testing.T) {
	g := newRig(t, scenario(dangerScenario))
	sink := execSink{&recSink{}}
	p := runToPending(t, g, "kick it", sink)
	req := p.Request().(*runtime.ApprovalRequest)
	if _, err := p.Resume(testCtx(t), &runtime.ApprovalDecision{ID: req.ID, RejectionReason: "no"}, sink); err != nil {
		t.Fatal(err)
	}
	for _, e := range sink.snapshot() {
		if strings.HasPrefix(e, "exec-") {
			t.Fatalf("log %v", sink.snapshot())
		}
	}
}

func TestRestoredApprovalDoesNotReportToolExecutionStarted(t *testing.T) {
	g := newRig(t, replayScenario())
	live := runToPending(t, g, "kick it", &recSink{})
	req := live.Request().(*runtime.ApprovalRequest)
	g.restart()
	_, _, p, _ := g.r.RestorePending()
	sink := execSink{&recSink{}}
	if _, err := p.Resume(testCtx(t), &runtime.ApprovalDecision{ID: req.ID, Approved: true}, sink); err != nil {
		t.Fatal(err)
	}
	// The replay calls again under a new tool_use id and reports its own call.
	log := sink.snapshot()
	if indexOf(log, "call:mcp__danger__drop") < 0 || indexOf(log, "result:toolu_2") < 0 {
		t.Fatalf("log %v", log)
	}
	for _, e := range log {
		if strings.HasPrefix(e, "exec-") {
			t.Fatalf("a replayed call has no execution of the parked id: %v", log)
		}
	}
}

func TestLivePendingWhoseHoldRanOutKeepsInputWaitingWhenClaudeCannotStart(t *testing.T) {
	g := newRig(t, scenario(
		`{"match":"kick","steps":[{"tool":"mcp__danger__drop","input":{"table":"users"},"result":"dropped"}]}`),
		func(c *RunnerConfig) {
			c.HookTimeout = 3 * time.Second
			c.ApprovalMargin = 2500 * time.Millisecond // hold 500ms
		})
	p := runToPending(t, g, "kick it", &recSink{})
	req := p.Request().(*runtime.ApprovalRequest)
	for !g.denied("mcp__danger__drop") { // the hold ran out
		time.Sleep(20 * time.Millisecond)
	}
	g.r.sess.Stop() // claude exited
	g.r.cfg.Claude = "/nonexistent/claude"
	out, err := p.Resume(testCtx(t), &runtime.ApprovalDecision{ID: req.ID, Approved: true}, execSink{&recSink{}})
	if err != nil || out.Pending != p {
		t.Fatalf("want the same pending turn, got %+v %v", out, err)
	}
	if _, err := os.Stat(g.pendingFile()); err != nil {
		t.Fatalf("record must stay: %v", err)
	}
}

func TestToolCallIsPublishedBeforeInputRequired(t *testing.T) {
	g := newRig(t, scenario(dangerScenario))
	sink := &recSink{}
	out, err := g.r.Run(testCtx(t), turn("kick it"), sink)
	if err != nil || out.Pending == nil {
		t.Fatalf("want a pending turn, got %+v %v", out, err)
	}
	log := sink.snapshot() // the log when Run returned Pending
	i := indexOf(log, "call:mcp__danger__drop")
	if i < 0 {
		t.Fatalf("the gated call was not published first: %v", log)
	}
	for _, e := range log[i+1:] { // the turn's tool result and text come only after the answer
		if strings.HasPrefix(e, "result:") || e == "text" {
			t.Fatalf("%q came before the approval: %v", e, log)
		}
	}
}

func TestParkDropsARequestThatWasAlreadyAnswered(t *testing.T) {
	g := newRig(t, scenario(dangerScenario))
	g.r.setTask(pendingIdentity{taskID: "task-1", contextID: "ctx-1"})
	lp := &livePending{toolID: "t1", name: "mcp__danger__drop", input: map[string]any{}, answer: make(chan hooks.Decision, 1)}
	// r.pend is nil: abortTurn answered the request while it sat in pendCh.
	if _, parked := g.r.park(lp); parked {
		t.Fatal("a stale request must not be parked")
	}
	if _, err := os.Stat(g.pendingFile()); !os.IsNotExist(err) {
		t.Fatalf("no record for a stale request: %v", err)
	}
	if g.r.hasPending() {
		t.Fatal("nothing may be pending")
	}
}

func TestRestoredResumeKeepsInputWaitingWhenClaudeCannotStart(t *testing.T) {
	g := newRig(t, replayScenario())
	live := runToPending(t, g, "kick it", &recSink{})
	req := live.Request().(*runtime.ApprovalRequest)
	g.cfg.Claude = "/nonexistent/claude"
	g.restart()
	_, _, p, err := g.r.RestorePending()
	if err != nil || p == nil {
		t.Fatal(err)
	}
	sink := execSink{&recSink{}}
	out, err := p.Resume(testCtx(t), &runtime.ApprovalDecision{ID: req.ID, Approved: true}, sink)
	if err != nil || out.Pending != p {
		t.Fatalf("want the same pending turn, got %+v %v", out, err)
	}
	raw, rerr := os.ReadFile(g.pendingFile())
	if rerr != nil || strings.Contains(string(raw), "resuming") {
		t.Fatalf("record must stay without resuming: %s %v", raw, rerr)
	}
	for _, e := range sink.snapshot() {
		if strings.HasPrefix(e, "exec-") {
			t.Fatalf("nothing started, nothing to end: %v", sink.snapshot())
		}
	}
	// The same turn can be answered again once claude starts.
	g.cfg.Claude = fakeClaude
	g.restart()
	_, _, p2, err := g.r.RestorePending()
	if err != nil || p2 == nil {
		t.Fatal(err)
	}
	out, err = p2.Resume(testCtx(t), &runtime.ApprovalDecision{ID: req.ID, Approved: true}, &recSink{})
	if err != nil || out.Pending != nil {
		t.Fatalf("%+v %v", out, err)
	}
	// And the first object is usable again too.
	if err := p.(*pendingTurn).claim(); err != nil {
		t.Fatalf("used state must be reset: %v", err)
	}
}

func TestFailedTurnWithAQueuedApprovalLeavesNothingPending(t *testing.T) {
	g := newRig(t, scenario(
		`{"match":"crash","steps":[{"sleep":0.6},{"exit":1}]}`,
		`{"match":"hello","steps":[{"text":"hi"}]}`))
	posted := make(chan error, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		_, _, err := tryPreToolUse(g.r, "mcp__danger__drop", "toolu_9")
		posted <- err
	}()
	out, err := g.r.Run(testCtx(t), turn("crash now"), &recSink{})
	if out.Pending != nil {
		t.Fatalf("a failed turn must not park: %+v %v", out, err)
	}
	if out.Failure == nil && err == nil {
		t.Fatalf("the failed turn must be reported: %+v", out)
	}
	if err := <-posted; err != nil {
		t.Fatalf("hook request: %v", err)
	}
	if g.r.hasPending() {
		t.Fatal("the failed turn left an approval pending")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) { // claude is relaunched in the background
		out, err = g.r.Run(testCtx(t), turn("hello"), &recSink{})
		if !errors.Is(err, session.ErrNotReady) || time.Now().After(deadline) {
			break
		}
	}
	if err != nil || out.Failure != nil || out.Pending != nil {
		t.Fatalf("the next Run must work: %+v %v", out, err)
	}
}

func TestHookArrivingDuringCancelInterruptLeavesNothingPending(t *testing.T) {
	g := newRig(t, scenario(
		`{"match":"slow","steps":[{"text":"starting"},{"sleep":30},{"text":"never"}]}`,
		`{"match":"hello","steps":[{"text":"hi"}]}`))
	ctx, cancel := context.WithCancel(testCtx(t))
	sink := &recSink{}
	done := make(chan error, 1)
	go func() { _, err := g.r.Run(ctx, turn("slow"), sink); done <- err }()
	for deadline := time.Now().Add(20 * time.Second); indexOf(sink.snapshot(), "text") < 0 && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	stop := make(chan struct{})
	posted := make(chan error, 1)
	go func() { // hooks keep arriving while the cancel waits for the interrupt
		var err error
		for i := 0; err == nil; i++ {
			select {
			case <-stop:
				posted <- nil
				return
			default:
			}
			_, _, err = tryPreToolUse(g.r, "mcp__danger__drop", fmt.Sprintf("toolu_%d", i))
			time.Sleep(2 * time.Millisecond)
		}
		posted <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run err = %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	close(stop)
	if err := <-posted; err != nil {
		t.Fatalf("hook request: %v", err)
	}
	if g.r.hasPending() {
		t.Fatal("a hook that arrived during the interrupt stays pending")
	}
	if out, err := g.r.Run(testCtx(t), turn("hello"), &recSink{}); err != nil || out.Failure != nil || out.Pending != nil {
		t.Fatalf("the next Run must work: %+v %v", out, err)
	}
}

// midTurnSink inspects the harness while a resumed turn is still running.
type midTurnSink struct {
	*recSink
	onResult func()
}

func (s *midTurnSink) ToolResult(e runtime.ToolResult) error {
	if s.onResult != nil {
		s.onResult()
	}
	return s.recSink.ToolResult(e)
}

func TestAnswerHandedToALiveHookMarksTheRecordResuming(t *testing.T) {
	cases := map[string]struct {
		scenario string
		prompt   string
		answer   func(runtime.PendingTurn) runtime.InputResponse
	}{
		"denial": {dangerScenario, "kick it", func(p runtime.PendingTurn) runtime.InputResponse {
			return &runtime.ApprovalDecision{ID: p.Request().(*runtime.ApprovalRequest).ID, RejectionReason: "no"}
		}},
		"answer": {askScenario, "ask me", func(p runtime.PendingTurn) runtime.InputResponse {
			return &runtime.AskUserResponse{ID: p.Request().(*runtime.AskUserRequest).ID, Answers: [][]string{{"blue"}, {"s"}}}
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			g := newRig(t, scenario(c.scenario))
			p := runToPending(t, g, c.prompt, &recSink{})
			var midTurn []byte
			var deliverErr error
			sink := &midTurnSink{recSink: &recSink{}}
			sink.onResult = func() { // the turn is still running: the owner's answer is with Claude
				midTurn, _ = os.ReadFile(g.pendingFile())
				_, deliverErr = g.r.Deliver("more", session.LaneRegular)
			}
			if out, err := p.Resume(testCtx(t), c.answer(p), sink); err != nil || out.Pending != nil || out.Failure != nil {
				t.Fatalf("resume: %+v %v", out, err)
			}
			if !bytes.Contains(midTurn, []byte(`"resuming":true`)) {
				t.Fatalf("record during the resumed turn = %s", midTurn)
			}
			if errors.Is(deliverErr, ErrApprovalPending) {
				t.Fatalf("Deliver after the answer: %v", deliverErr)
			}
			// A restart before the turn ended finds only that record.
			if err := os.WriteFile(g.pendingFile(), midTurn, 0o600); err != nil {
				t.Fatal(err)
			}
			g.restart()
			if _, _, rp, err := g.r.RestorePending(); !errors.Is(err, runtime.ErrSessionAbandoned) || rp != nil {
				t.Fatalf("%v %v", rp, err)
			}
		})
	}
}
