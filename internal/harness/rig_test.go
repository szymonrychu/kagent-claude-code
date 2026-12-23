package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/szymonrychu/kagent-claude-code/internal/session"
	"github.com/szymonrychu/kagent-claude-code/internal/testing/fakebin"

	"github.com/kagent-dev/kagent/go/harness/runtime"
)

var fakeClaude string

func TestMain(m *testing.M) {
	path, cleanup, err := fakebin.Build()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fakeClaude = path
	code := m.Run()
	cleanup()
	os.Exit(code)
}

func fastTimings() session.Timings {
	return session.Timings{
		Poll: 20 * time.Millisecond, DialogDelay: 20 * time.Millisecond, KeyGap: 40 * time.Millisecond,
		MinBoot: 250 * time.Millisecond, IdleReady: 400 * time.Millisecond, BootTimeout: 5 * time.Second,
		SubmitDelay: 250 * time.Millisecond, ClearGap: 20 * time.Millisecond, EscSpacing: 100 * time.Millisecond,
		InterruptSettle: 500 * time.Millisecond, TurnMax: time.Minute, TranscriptPoll: 20 * time.Millisecond,
		KillGrace: 500 * time.Millisecond,
	}
}

// scenario builds the fake claude's scenario JSON from turn objects.
func scenario(turns ...string) string {
	return `{"boot": {"min_seconds": 0.1}, "turns": [` + strings.Join(turns, ",") + `]}`
}

// rig is a Runner over the fake claude in a temp dir; restart builds a second Runner over the
// same directories, like a restored Actor.
type rig struct {
	t       *testing.T
	cfg     RunnerConfig
	r       *Runner
	logPath string
}

func newRig(t *testing.T, scenarioJSON string, mutate ...func(*RunnerConfig)) *rig {
	t.Helper()
	dir := t.TempDir()
	g := &rig{t: t, logPath: filepath.Join(dir, "fake.log")}
	g.cfg = RunnerConfig{
		Claude: fakeClaude, Model: "test-model",
		Workdir: filepath.Join(dir, "workspace"), ConfigDir: filepath.Join(dir, "claude"),
		StateDir: filepath.Join(dir, "adapter"), SettingsPath: filepath.Join(dir, "eph", "settings.json"),
		Env:          append(os.Environ(), "FAKE_CLAUDE_SCENARIO="+scenarioJSON, "FAKE_CLAUDE_LOG="+g.logPath),
		ProtectedMCP: []string{"danger"},
		Timings:      fastTimings(),
	}
	for _, m := range mutate {
		m(&g.cfg)
	}
	g.start()
	return g
}

func (g *rig) start() {
	g.t.Helper()
	r, err := NewRunner(g.cfg)
	if err != nil {
		g.t.Fatal(err)
	}
	g.r = r
	g.t.Cleanup(func() { _ = r.Close() })
}

func (g *rig) restart() {
	g.t.Helper()
	_ = g.r.Close()
	g.start()
}

func (g *rig) pendingFile() string { return filepath.Join(g.cfg.StateDir, "pty-pending.json") }

// logLines returns the fake claude's log entries.
func (g *rig) logLines() []map[string]any {
	b, _ := os.ReadFile(g.logPath)
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

func (g *rig) launches() (argvs [][]string) {
	for _, m := range g.logLines() {
		if m["event"] == "start" {
			var argv []string
			for _, a := range m["argv"].([]any) {
				argv = append(argv, fmt.Sprint(a))
			}
			argvs = append(argvs, argv)
		}
	}
	return argvs
}

func (g *rig) prompts() (out []string) {
	for _, m := range g.logLines() {
		if m["event"] == "turn" {
			out = append(out, fmt.Sprint(m["prompt"]))
		}
	}
	return out
}

func turn(prompt string) runtime.Turn {
	return runtime.Turn{TaskID: "task-1", ContextID: "ctx-1", Prompt: prompt}
}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// recSink records the events of a run in order.
type recSink struct {
	mu      sync.Mutex
	log     []string
	started []string
	calls   []runtime.ToolCall
	results []runtime.ToolResult
	models  []runtime.ModelCall
	text    strings.Builder
	failOn  string // "text": TextDelta returns errSink
}

var errSink = fmt.Errorf("consumer stopped")

func (s *recSink) add(entry string) { s.log = append(s.log, entry) }

func (s *recSink) SessionStarted(e runtime.SessionStarted) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = append(s.started, e.ContinuationID)
	s.add("started")
	return nil
}

func (s *recSink) TextDelta(e runtime.TextDelta) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.text.WriteString(e.Text)
	s.add("text")
	if s.failOn == "text" {
		return errSink
	}
	return nil
}

func (s *recSink) ToolCall(e runtime.ToolCall) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, e)
	s.add("call:" + e.Name)
	return nil
}

func (s *recSink) ToolResult(e runtime.ToolResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.results = append(s.results, e)
	s.add("result:" + e.ID)
	return nil
}

func (s *recSink) ModelCall(e runtime.ModelCall) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.models = append(s.models, e)
	s.add("model")
}

func (s *recSink) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.log...)
}

func indexOf(list []string, entry string) int {
	for i, e := range list {
		if e == entry {
			return i
		}
	}
	return -1
}

// denied reports whether the fake claude saw a deny for tool.
func (g *rig) denied(tool string) bool {
	for _, m := range g.logLines() {
		if m["event"] == "pretool" && m["tool"] == tool && m["decision"] == "deny" {
			return true
		}
	}
	return false
}
