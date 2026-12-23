package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func newServer(t *testing.T) *Server {
	t.Helper()
	s, err := NewServer("tok-123")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func post(t *testing.T, url, token, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}

func TestListensOnLoopbackAndBuildsEventURLs(t *testing.T) {
	s := newServer(t)
	if !strings.HasPrefix(s.URL(Stop), "http://127.0.0.1:") || !strings.HasSuffix(s.URL(Stop), "/hooks/Stop") {
		t.Fatalf("url = %s", s.URL(Stop))
	}
}

func TestAuthRequiresBearerToken(t *testing.T) {
	s := newServer(t)
	for _, tok := range []string{"", "wrong", "tok-1234"} {
		if code, _ := post(t, s.URL(Stop), tok, `{}`); code != http.StatusUnauthorized {
			t.Errorf("token %q: status %d, want 401", tok, code)
		}
	}
	if code, body := post(t, s.URL(Stop), "tok-123", `{}`); code != 200 || body != "{}" {
		t.Fatalf("status %d body %q", code, body)
	}
}

func TestHandlersReceiveDecodedPayload(t *testing.T) {
	s := newServer(t)
	got := make(chan Payload, 1)
	s.Handle(Stop, func(_ context.Context, p Payload) error { got <- p; return nil })
	body := `{"session_id":"s1","hook_event_name":"Stop","last_assistant_message":"done","stop_hook_active":false,"extra":1}`
	if code, _ := post(t, s.URL(Stop), "tok-123", body); code != 200 {
		t.Fatalf("status %d", code)
	}
	p := <-got
	if p.SessionID != "s1" || p.LastAssistantMessage != "done" || p.Event != Stop {
		t.Fatalf("payload = %+v", p)
	}
	if !bytes.Contains(p.Raw, []byte(`"extra":1`)) {
		t.Fatalf("raw = %s", p.Raw)
	}
}

func TestUnknownEventAndBadMethodAndBadJSON(t *testing.T) {
	s := newServer(t)
	base := strings.TrimSuffix(s.URL(Stop), "Stop")
	if code, _ := post(t, base+"Nope", "tok-123", `{}`); code != http.StatusNotFound {
		t.Errorf("unknown event: %d", code)
	}
	if code, _ := post(t, s.URL(Stop), "tok-123", `not json`); code != http.StatusBadRequest {
		t.Errorf("bad json: %d", code)
	}
	req, _ := http.NewRequest(http.MethodGet, s.URL(Stop), nil)
	req.Header.Set("Authorization", "Bearer tok-123")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", resp.StatusCode)
	}
}

func TestBodyLimit(t *testing.T) {
	s := newServer(t)
	big := `{"prompt":"` + strings.Repeat("a", MaxBodyBytes+10) + `"}`
	if code, _ := post(t, s.URL(UserPromptSubmit), "tok-123", big); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d", code)
	}
}

func TestObserverErrorDoesNotFailNonDecisionEvents(t *testing.T) {
	s := newServer(t)
	s.Handle(PostToolUse, func(context.Context, Payload) error { return errors.New("boom") })
	if code, body := post(t, s.URL(PostToolUse), "tok-123", `{}`); code != 200 || body != "{}" {
		t.Fatalf("status %d body %q", code, body)
	}
}

func decisionOf(t *testing.T, body string) map[string]string {
	t.Helper()
	var doc struct {
		Out map[string]string `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Out
}

func TestPreToolUseNoDeciderHasNoOpinion(t *testing.T) {
	s := newServer(t)
	if _, body := post(t, s.URL(PreToolUse), "tok-123", `{"tool_name":"Bash"}`); body != "{}" {
		t.Fatalf("body %q", body)
	}
}

func TestPreToolUseDecisions(t *testing.T) {
	s := newServer(t)
	s.SetDecider(func(_ context.Context, p Payload) (Decision, error) {
		switch p.ToolName {
		case "Bash":
			return Decision{Behavior: Deny, Reason: "no shell"}, nil
		case "Read":
			return Decision{Behavior: Allow}, nil
		case "Edit":
			return Decision{Behavior: Ask}, nil
		}
		return Decision{}, nil
	})
	out := decisionOf(t, func() string { _, b := post(t, s.URL(PreToolUse), "tok-123", `{"tool_name":"Bash"}`); return b }())
	if out["hookEventName"] != "PreToolUse" || out["permissionDecision"] != "deny" || out["permissionDecisionReason"] != "no shell" {
		t.Fatalf("deny = %v", out)
	}
	_, b := post(t, s.URL(PreToolUse), "tok-123", `{"tool_name":"Read"}`)
	if got := decisionOf(t, b)["permissionDecision"]; got != "allow" {
		t.Fatalf("allow = %s", b)
	}
	_, b = post(t, s.URL(PreToolUse), "tok-123", `{"tool_name":"Edit"}`)
	if got := decisionOf(t, b)["permissionDecision"]; got != "ask" {
		t.Fatalf("ask = %s", b)
	}
	if _, b = post(t, s.URL(PreToolUse), "tok-123", `{"tool_name":"Other"}`); b != "{}" {
		t.Fatalf("no opinion = %s", b)
	}
}

func TestPreToolUseFailsClosed(t *testing.T) {
	s := newServer(t)
	s.SetDecider(func(context.Context, Payload) (Decision, error) { return Decision{}, errors.New("approver down") })
	_, b := post(t, s.URL(PreToolUse), "tok-123", `{"tool_name":"Bash"}`)
	out := decisionOf(t, b)
	if out["permissionDecision"] != "deny" || !strings.Contains(out["permissionDecisionReason"], "approver down") {
		t.Fatalf("body %s", b)
	}
	s.SetDecider(func(context.Context, Payload) (Decision, error) { panic("kaboom") })
	_, b = post(t, s.URL(PreToolUse), "tok-123", `{"tool_name":"Bash"}`)
	if decisionOf(t, b)["permissionDecision"] != "deny" {
		t.Fatalf("panic must deny: %s", b)
	}
}

func TestPreToolUseCanBlockUntilDecided(t *testing.T) {
	s := newServer(t)
	release := make(chan struct{})
	var once sync.Once
	entered := make(chan struct{})
	s.SetDecider(func(ctx context.Context, _ Payload) (Decision, error) {
		once.Do(func() { close(entered) })
		select {
		case <-release:
			return Decision{Behavior: Allow}, nil
		case <-ctx.Done():
			return Decision{}, ctx.Err()
		}
	})
	res := make(chan string, 1)
	go func() { _, b := post(t, s.URL(PreToolUse), "tok-123", `{"tool_name":"Bash"}`); res <- b }()
	<-entered
	select {
	case <-res:
		t.Fatal("answered before the decision")
	case <-time.After(150 * time.Millisecond):
	}
	close(release)
	if b := <-res; decisionOf(t, b)["permissionDecision"] != "allow" {
		t.Fatalf("body %s", b)
	}
}

func TestCloseCancelsBlockedDecisions(t *testing.T) {
	s, err := NewServer("t")
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	s.SetDecider(func(ctx context.Context, _ Payload) (Decision, error) {
		close(entered)
		<-ctx.Done()
		return Decision{}, ctx.Err()
	})
	go func() {
		req, _ := http.NewRequest(http.MethodPost, s.URL(PreToolUse), strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer t")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-entered
	done := make(chan struct{})
	go func() { s.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
}

func TestAllowCarriesUpdatedInput(t *testing.T) {
	s := newServer(t)
	s.SetDecider(func(context.Context, Payload) (Decision, error) {
		return Decision{Behavior: Allow, UpdatedInput: map[string]any{"answers": map[string]any{"q": "a, b"}}}, nil
	})
	_, b := post(t, s.URL(PreToolUse), "tok-123", `{"tool_name":"AskUserQuestion"}`)
	var doc struct {
		Out struct {
			Decision string         `json:"permissionDecision"`
			Updated  map[string]any `json:"updatedInput"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(b), &doc); err != nil {
		t.Fatal(err)
	}
	answers, _ := doc.Out.Updated["answers"].(map[string]any)
	if doc.Out.Decision != "allow" || answers["q"] != "a, b" {
		t.Fatalf("body %s", b)
	}
}

func TestOversizedPreToolUseIsDeniedNot413(t *testing.T) {
	s := newServer(t)
	s.SetMaxBody(1024)
	s.SetDecider(func(context.Context, Payload) (Decision, error) { return Decision{Behavior: Allow}, nil })
	big := `{"tool_name":"mcp__x__y","tool_input":{"a":"` + strings.Repeat("a", 2048) + `"}}`
	code, body := post(t, s.URL(PreToolUse), "tok-123", big)
	if code != http.StatusOK || decisionOf(t, body)["permissionDecision"] != "deny" {
		t.Fatalf("status %d body %q", code, body)
	}
	if code, _ := post(t, s.URL(UserPromptSubmit), "tok-123", big); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("other events keep 413, got %d", code)
	}
}
