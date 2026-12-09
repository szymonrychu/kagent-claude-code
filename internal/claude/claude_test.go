package claude

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	a2agrpc "github.com/a2aproject/a2a-go/v2/a2agrpc/v1"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// newExecutor wires an executor to the fake claude replaying testdata/<stream>.
func newExecutor(t *testing.T, state, stream string) *Executor {
	t.Helper()
	bin, _ := filepath.Abs("testdata/fake-claude.sh")
	fixture, _ := filepath.Abs(filepath.Join("testdata", stream))
	t.Setenv("FAKE_STREAM", fixture)
	t.Setenv("FAKE_ARGS", filepath.Join(state, "args"))
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	sessions, err := OpenSessions(filepath.Join(state, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	return &Executor{Bin: bin, Workspace: t.TempDir(), PermissionMode: "bypassPermissions", Sessions: sessions}
}

// send runs one message and returns the last status event.
func send(t *testing.T, e *Executor, contextID string) *a2a.TaskStatusUpdateEvent {
	t.Helper()
	return sendText(t, e, contextID, "hi")
}

func sendText(t *testing.T, e *Executor, contextID, text string) *a2a.TaskStatusUpdateEvent {
	t.Helper()
	ec := &a2asrv.ExecutorContext{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(text)), TaskID: a2a.NewTaskID(), ContextID: contextID}
	var last *a2a.TaskStatusUpdateEvent
	for ev, err := range e.Execute(context.Background(), ec) {
		if err != nil {
			t.Fatal(err)
		}
		if s, ok := ev.(*a2a.TaskStatusUpdateEvent); ok {
			last = s
		}
	}
	return last
}

func TestGuard(t *testing.T) {
	for _, tc := range []struct{ name, env, value, settings, local, wantErr, wantToken string }{
		{name: "api key", env: "ANTHROPIC_API_KEY", value: "x", wantErr: "ANTHROPIC_API_KEY"},
		{name: "auth token", env: "ANTHROPIC_AUTH_TOKEN", value: "x", wantErr: "ANTHROPIC_AUTH_TOKEN"},
		{name: "bedrock", env: "CLAUDE_CODE_USE_BEDROCK", value: "1", wantErr: "CLAUDE_CODE_USE_BEDROCK"},
		{name: "api key helper", settings: `{"apiKeyHelper":"echo x"}`, wantErr: "apiKeyHelper"},
		{name: "key in settings env block", local: `{"env":{"ANTHROPIC_API_KEY":"x"}}`, wantErr: "ANTHROPIC_API_KEY"},
		{name: "placeholder", wantToken: PlaceholderToken},
		{name: "own token kept", env: "CLAUDE_CODE_OAUTH_TOKEN", value: "real", wantToken: "real"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", dir)
			for _, k := range append([]string{"CLAUDE_CODE_OAUTH_TOKEN"}, billingEnv...) {
				t.Setenv(k, "")
			}
			if tc.env != "" {
				t.Setenv(tc.env, tc.value)
			}
			if tc.settings != "" {
				if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(tc.settings), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.local != "" {
				if err := os.WriteFile(filepath.Join(dir, "settings.local.json"), []byte(tc.local), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := Guard(t.TempDir())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") != tc.wantToken {
				t.Fatalf("err = %v, token = %q", err, os.Getenv("CLAUDE_CODE_OAUTH_TOKEN"))
			}
		})
	}
}

func TestExecuteMapsStream(t *testing.T) {
	for _, tc := range []struct {
		stream, want, prior, wantSession string
		state                            a2a.TaskState
	}{
		{"success.jsonl", "hello", "", "sess-1", a2a.TaskStateCompleted},
		{"result-error.jsonl", "is_error", "", "sess-1", a2a.TaskStateFailed},
		{"assistant-rate-limit.jsonl", "rate_limit", "", "sess-1", a2a.TaskStateFailed},
		{"rate-limit-rejected.jsonl", "usage limit", "", "sess-1", a2a.TaskStateFailed},
		{"result-error.jsonl", "next message starts a new session", "old", "", a2a.TaskStateFailed},
		{"rate-limit-rejected.jsonl", "usage limit", "old", "sess-1", a2a.TaskStateFailed},
	} {
		t.Run(tc.stream+"/"+tc.prior, func(t *testing.T) {
			e := newExecutor(t, t.TempDir(), tc.stream)
			if tc.prior != "" {
				if err := e.Sessions.Put("ctx", tc.prior); err != nil {
					t.Fatal(err)
				}
			}
			last := send(t, e, "ctx")
			if got := e.Sessions.Get("ctx"); got != tc.wantSession {
				t.Fatalf("session = %q, want %q", got, tc.wantSession)
			}
			if last.Status.State != tc.state || !strings.Contains(last.Status.Message.Parts[0].Text(), tc.want) {
				t.Fatalf("got %v %q, want %v containing %q", last.Status.State, last.Status.Message.Parts[0].Text(), tc.state, tc.want)
			}
		})
	}
}

func TestCancelKillsSubprocess(t *testing.T) {
	state := t.TempDir()
	e := newExecutor(t, state, "success.jsonl")
	t.Setenv("FAKE_SLEEP", "1")
	ec := &a2asrv.ExecutorContext{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi")), TaskID: a2a.NewTaskID(), ContextID: "ctx"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, err := range e.Execute(context.Background(), ec) {
			_ = err
		}
	}()
	var pid int
	for range 200 {
		raw, _ := os.ReadFile(filepath.Join(state, "args.pid"))
		if pid, _ = strconv.Atoi(strings.TrimSpace(string(raw))); pid > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if pid == 0 {
		t.Fatal("fake claude never started")
	}
	for _, err := range e.Cancel(context.Background(), ec) {
		_ = err
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("turn still running after Cancel")
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("subprocess %d alive after Cancel: %v", pid, err)
	}
}

func TestPromptGoesOnStdin(t *testing.T) {
	state := t.TempDir()
	sendText(t, newExecutor(t, state, "success.jsonl"), "ctx", "--resume x")
	args, _ := os.ReadFile(filepath.Join(state, "args"))
	stdin, _ := os.ReadFile(filepath.Join(state, "args.stdin"))
	if strings.Contains(string(args), "--resume x") || string(stdin) != "--resume x" {
		t.Fatalf("args = %q, stdin = %q", args, stdin)
	}
}

func TestGuardRunsEveryTurn(t *testing.T) {
	e := newExecutor(t, t.TempDir(), "success.jsonl")
	t.Setenv("ANTHROPIC_API_KEY", "x")
	last := send(t, e, "ctx")
	if last.Status.State != a2a.TaskStateFailed || !strings.Contains(last.Status.Message.Parts[0].Text(), "ANTHROPIC_API_KEY") {
		t.Fatalf("got %v", last.Status)
	}
}

func TestResumeSurvivesNewExecutor(t *testing.T) {
	state := t.TempDir()
	send(t, newExecutor(t, state, "success.jsonl"), "ctx")
	send(t, newExecutor(t, state, "success.jsonl"), "ctx")
	send(t, newExecutor(t, state, "success.jsonl"), "other")
	raw, err := os.ReadFile(filepath.Join(state, "args"))
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Split(strings.TrimSpace(string(raw)), "\n")
	resumed := []bool{false, true, false}
	for i, call := range calls {
		if strings.HasSuffix(call, "--resume sess-1") != resumed[i] {
			t.Fatalf("call %d = %q, want resume %v", i, call, resumed[i])
		}
	}
}

func TestGRPCRoundTrip(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	a2agrpc.NewHandler(a2asrv.NewHandler(newExecutor(t, t.TempDir(), "success.jsonl"))).RegisterWith(srv)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	ctx := context.Background()
	client, err := a2aclient.NewFromEndpoints(ctx,
		[]*a2a.AgentInterface{a2a.NewAgentInterface(lis.Addr().String(), a2a.TransportProtocolGRPC)},
		a2agrpc.WithGRPCTransport(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	var last a2a.Event
	for ev, err := range client.SendStreamingMessage(ctx, &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi"))}) {
		if err != nil {
			t.Fatal(err)
		}
		last = ev
	}
	s, ok := last.(*a2a.TaskStatusUpdateEvent)
	if !ok || s.Status.State != a2a.TaskStateCompleted || s.Status.Message.Parts[0].Text() != "hello" {
		t.Fatalf("last event = %#v", last)
	}
}
