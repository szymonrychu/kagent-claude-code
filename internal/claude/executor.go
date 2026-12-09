package claude

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// Executor runs one `claude -p` subprocess per A2A message and maps its stream-json output to A2A events.
type Executor struct {
	Bin            string
	Workspace      string
	PermissionMode string
	Sessions       *Sessions

	mu      sync.Mutex
	running map[a2a.TaskID]context.CancelFunc
}

// streamLine holds the stream-json fields the executor keys on.
type streamLine struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	Error     string `json:"error"`
	IsError   bool   `json:"is_error"`
	Result    string `json:"result"`
	Message   struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"message"`
	RateLimitInfo struct {
		Status        string `json:"status"`
		RateLimitType string `json:"rateLimitType"`
	} `json:"rate_limit_info"`
}

// Execute implements a2asrv.AgentExecutor.
func (e *Executor) Execute(ctx context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if ec.StoredTask == nil && !yield(a2a.NewSubmittedTask(ec, ec.Message), nil) {
			return
		}
		if !yield(a2a.NewStatusUpdateEvent(ec, a2a.TaskStateWorking, nil), nil) {
			return
		}
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		e.track(ec.TaskID, cancel)
		defer e.track(ec.TaskID, nil)

		if _, err := Guard(e.Workspace); err != nil {
			yield(e.status(ec, a2a.TaskStateFailed, "credential guard: "+err.Error()), nil)
			return
		}
		args := []string{"-p", "--output-format", "stream-json", "--verbose", "--permission-mode", e.PermissionMode}
		resumeID := e.Sessions.Get(ec.ContextID)
		if resumeID != "" {
			args = append(args, "--resume", resumeID)
		}
		cmd := exec.CommandContext(runCtx, e.Bin, args...)
		cmd.Dir = e.Workspace
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		cmd.WaitDelay = 5 * time.Second
		cmd.Stdin = strings.NewReader(promptText(ec.Message)) // not argv: leading dashes, /proc cmdline, size limit
		stderr := &tailBuffer{}
		cmd.Stderr = stderr
		stdout, err := cmd.StdoutPipe()
		if err == nil {
			err = cmd.Start()
		}
		if err != nil {
			yield(e.status(ec, a2a.TaskStateFailed, "start claude: "+err.Error()), nil)
			return
		}

		defer func() { // reap on every exit, including a consumer that stopped reading
			cancel()
			_ = cmd.Wait()
		}()

		var failure, final, sessionID string
		var done, sawSession bool
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for scanner.Scan() {
			var l streamLine
			if json.Unmarshal(scanner.Bytes(), &l) != nil {
				continue
			}
			sawSession = sawSession || l.SessionID != ""
			switch {
			case l.Type == "rate_limit_event" && l.RateLimitInfo.Status == "rejected":
				failure = cmp.Or(failure, "claude usage limit reached (rate_limit_event rejected, "+l.RateLimitInfo.RateLimitType+")")
			case l.Type == "assistant" && l.Error != "":
				failure = cmp.Or(failure, "claude API error: "+l.Error)
			case l.Type == "assistant":
				for _, c := range l.Message.Content {
					if c.Type == "text" && c.Text != "" && !yield(e.status(ec, a2a.TaskStateWorking, c.Text), nil) {
						return
					}
				}
			case l.Type == "result":
				done, final, sessionID = true, l.Result, l.SessionID
				if l.IsError {
					failure = cmp.Or(failure, "claude result is_error: "+l.Result)
				}
			}
		}
		canceled := runCtx.Err() != nil
		if err := scanner.Err(); err != nil {
			failure = cmp.Or(failure, "read claude output: "+err.Error())
			cancel() // the pipe is no longer drained, so Wait would block
		}
		waitErr := cmd.Wait()
		if canceled {
			yield(a2a.NewStatusUpdateEvent(ec, a2a.TaskStateCanceled, nil), nil) // Cancel was not the trigger: close the task anyway
			return
		}
		if !done {
			failure = cmp.Or(failure, fmt.Sprintf("claude exited without a result: %v %s", waitErr, stderr.b))
		}
		switch {
		case resumeID != "" && !done && !sawSession: // resume itself failed; any other failure keeps the session
			if err := e.Sessions.Delete(ec.ContextID); err != nil {
				slog.Error("drop stale session", "error", err)
			}
			failure += " (session could not be resumed; next message starts a new session)"
		case sessionID != "":
			if err := e.Sessions.Put(ec.ContextID, sessionID); err != nil {
				slog.Error("record session", "error", err) // the answer is still good
			}
		}
		if failure != "" {
			yield(e.status(ec, a2a.TaskStateFailed, failure), nil)
			return
		}
		if !yield(a2a.NewArtifactEvent(ec, a2a.NewTextPart(final)), nil) {
			return
		}
		yield(e.status(ec, a2a.TaskStateCompleted, final), nil)
	}
}

// Cancel kills the task's claude process group and marks the task canceled.
func (e *Executor) Cancel(_ context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		e.mu.Lock()
		if cancel := e.running[ec.TaskID]; cancel != nil {
			cancel()
		}
		e.mu.Unlock()
		yield(a2a.NewStatusUpdateEvent(ec, a2a.TaskStateCanceled, nil), nil)
	}
}

func (e *Executor) track(id a2a.TaskID, cancel context.CancelFunc) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running == nil {
		e.running = map[a2a.TaskID]context.CancelFunc{}
	}
	if cancel == nil {
		delete(e.running, id)
		return
	}
	e.running[id] = cancel
}

func (e *Executor) status(ec *a2asrv.ExecutorContext, state a2a.TaskState, text string) *a2a.TaskStatusUpdateEvent {
	return a2a.NewStatusUpdateEvent(ec, state, a2a.NewMessageForTask(a2a.MessageRoleAgent, ec, a2a.NewTextPart(text)))
}

func promptText(m *a2a.Message) string {
	var b strings.Builder
	for _, p := range m.Parts {
		b.WriteString(p.Text())
	}
	return b.String()
}

// tailBuffer keeps only the last 2000 bytes written to it.
type tailBuffer struct{ b []byte }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 2000 {
		t.b = t.b[len(t.b)-2000:]
	}
	return len(p), nil
}
