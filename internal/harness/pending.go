// The record format and the request built from it are derived from kagent-dev/kagent v1.0.2
// go/harness/claude/internal/driver/deferred.go, Apache-2.0.

package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/kagent-dev/kagent/go/harness/runtime"
)

const (
	pendingFileName = "pty-pending.json"
	askUserQuestion = "AskUserQuestion"
)

type pendingTool struct {
	ID    string         `json:"id"`
	Name  string         `json:"name"`
	Input map[string]any `json:"input"`
}

// pendingRecord is the durable state of a parked approval or question, kept under the state dir so
// a restored Actor (no PTY, no hook server) can still ask the owner and replay the answer.
type pendingRecord struct {
	Version   int                 `json:"version"`
	TaskID    string              `json:"taskId"`
	ContextID string              `json:"contextId"`
	Origin    runtime.TraceOrigin `json:"origin,omitzero"`
	SessionID string              `json:"sessionId"`
	RequestID string              `json:"requestId"`
	// Resuming is set once an answer was handed to Claude: a restart after that point cannot know
	// whether the call ran, so the record is abandoned instead of replayed.
	Resuming bool        `json:"resuming,omitempty"`
	Tool     pendingTool `json:"tool"`
}

type nativeQuestion struct {
	Question string `json:"question"`
	Header   string `json:"header"`
	Options  []struct {
		Label       string `json:"label"`
		Description string `json:"description"`
	} `json:"options"`
	Multiple bool `json:"multiSelect"`
}

func (r *pendingRecord) request() (runtime.InputRequest, error) {
	if r.Tool.Name != askUserQuestion {
		return &runtime.ApprovalRequest{
			ID: r.RequestID, CallID: r.Tool.ID, Name: r.Tool.Name, Args: r.Tool.Input,
			Hint: "Claude requires approval before calling " + r.Tool.Name + ".",
		}, nil
	}
	data, err := json.Marshal(r.Tool.Input)
	if err != nil {
		return nil, err
	}
	var input struct {
		Questions []nativeQuestion `json:"questions"`
	}
	if err := json.Unmarshal(data, &input); err != nil {
		return nil, err
	}
	if len(input.Questions) == 0 {
		return nil, errors.New("claude question has no questions")
	}
	request := &runtime.AskUserRequest{ID: r.RequestID}
	seen := make(map[string]struct{}, len(input.Questions))
	for i, q := range input.Questions {
		if q.Question == "" {
			return nil, errors.New("claude question is empty")
		}
		if _, ok := seen[q.Question]; ok {
			return nil, errors.New("claude question text is duplicated")
		}
		seen[q.Question] = struct{}{}
		question := runtime.AskUserQuestion{ID: fmt.Sprintf("%s/%d", r.Tool.ID, i), Question: q.Question, Multiple: q.Multiple}
		for _, option := range q.Options {
			question.Choices = append(question.Choices, option.Label)
		}
		request.Questions = append(request.Questions, question)
	}
	return request, nil
}

func (r *pendingRecord) validate() error {
	if r.Version != 1 || r.TaskID == "" || r.ContextID == "" || r.SessionID == "" || r.RequestID == "" ||
		r.Tool.ID == "" || r.Tool.Name == "" {
		return fmt.Errorf("invalid pending record identity")
	}
	_, err := r.request()
	return err
}

// checkResponse verifies that response answers this record's request.
func (r *pendingRecord) checkResponse(response runtime.InputResponse) error {
	request, err := r.request()
	if err != nil {
		return err
	}
	switch want := request.(type) {
	case *runtime.ApprovalRequest:
		d, ok := response.(*runtime.ApprovalDecision)
		if !ok || d.ID != want.ID {
			return fmt.Errorf("response does not answer approval request %s", want.ID)
		}
	case *runtime.AskUserRequest:
		a, ok := response.(*runtime.AskUserResponse)
		if !ok || a.ID != want.ID || len(a.Answers) != len(want.Questions) {
			return fmt.Errorf("response does not answer question request %s", want.ID)
		}
		for i, answer := range a.Answers {
			if len(answer) == 0 || !want.Questions[i].Multiple && len(answer) != 1 {
				return fmt.Errorf("invalid answer selection for question %d", i)
			}
		}
	}
	return nil
}

const (
	denyCanceled     = "The task was canceled."
	denyOnePending   = "Only one approval at a time; retry this call after the pending one."
	denyStillPending = "Approval is still pending; the owner's answer will be replayed."
	denyNoTask       = "Approval is not available outside an active task."
	denyNoReasonGiv  = "The owner denied this call."
)

// hookDecision turns the owner's response into the answer of the waiting PreToolUse hook. An
// AskUserQuestion is allowed with its input plus the answers (question to joined choices).
func (r *pendingRecord) hookDecision(response runtime.InputResponse) (behavior string, updated map[string]any, reason string) {
	switch v := response.(type) {
	case *runtime.ApprovalDecision:
		if v.Approved {
			return "allow", nil, ""
		}
		return "deny", nil, cmpReason(v.RejectionReason)
	case *runtime.AskUserResponse:
		request, _ := r.request()
		questions, _ := request.(*runtime.AskUserRequest)
		if questions == nil {
			return "deny", nil, denyNoReasonGiv
		}
		answers := make(map[string]string, len(questions.Questions))
		for i, q := range questions.Questions {
			answers[q.Question] = strings.Join(v.Answers[i], ", ")
		}
		updated = maps.Clone(r.Tool.Input)
		updated["answers"] = answers
		return "allow", updated, ""
	}
	return "deny", nil, denyNoReasonGiv
}

func cmpReason(reason string) string {
	if strings.TrimSpace(reason) == "" {
		return denyNoReasonGiv
	}
	return reason
}

// replayPrompt is what a restored Actor types into the resumed conversation, since the original
// hook request died with the process. approved needs the matching call allowed once.
func (r *pendingRecord) replayPrompt(response runtime.InputResponse) (prompt string, allowOnce bool) {
	switch v := response.(type) {
	case *runtime.ApprovalDecision:
		if v.Approved {
			input, _ := json.Marshal(r.Tool.Input)
			return fmt.Sprintf("The owner approved your pending call to %s with input %s. Call it again now with the same input.", r.Tool.Name, input), true
		}
		return fmt.Sprintf("The owner denied your call to %s: %s. Do not retry it.", r.Tool.Name, strings.TrimSuffix(cmpReason(v.RejectionReason), ".")), false
	case *runtime.AskUserResponse:
		request, _ := r.request()
		questions, _ := request.(*runtime.AskUserRequest)
		var lines []string
		if questions != nil {
			for i, q := range questions.Questions {
				lines = append(lines, q.Question+": "+strings.Join(v.Answers[i], ", "))
			}
		}
		return "The owner answered your questions: " + strings.Join(lines, "; ") + ". Continue.", false
	}
	return "", false
}

func equalInput(a, b map[string]any) bool {
	left, err := json.Marshal(a)
	if err != nil {
		return false
	}
	right, err := json.Marshal(b)
	return err == nil && bytes.Equal(left, right)
}

func loadPending(dir string, limit int) (*pendingRecord, error) {
	path := filepath.Join(dir, pendingFileName)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect pending record: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > int64(limit) {
		return nil, fmt.Errorf("invalid pending record file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read pending record: %w", err)
	}
	var r pendingRecord
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&r); err != nil {
		return nil, fmt.Errorf("decode pending record: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("pending record contains trailing data")
	}
	if err := r.validate(); err != nil {
		return nil, err
	}
	return &r, nil
}

func savePending(dir string, limit int, r *pendingRecord) error {
	if err := r.validate(); err != nil {
		return err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("encode pending record: %w", err)
	}
	if len(data) > limit {
		return fmt.Errorf("pending record exceeds size limit")
	}
	return replacePrivateFile(filepath.Join(dir, pendingFileName), data)
}

func clearPending(dir string) error {
	if err := os.Remove(filepath.Join(dir, pendingFileName)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("clear pending record: %w", err)
	}
	return nil
}
