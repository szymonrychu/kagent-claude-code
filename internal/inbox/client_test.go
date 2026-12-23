package inbox

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPollShapeAndMessages(t *testing.T) {
	var gotPath, gotAuth, gotMethod string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod, gotAuth = r.URL.Path, r.Method, r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = io.WriteString(w, `{"messages":[{"id":"m1","text":"hi","lane":"interrupt","created_at":"2026-12-23T10:00:00Z"},{"id":"m2","text":"yo","lane":"regular"}]}`)
	}))
	defer srv.Close()
	c := New(Config{BaseURL: srv.URL + "/"})
	msgs, err := c.Poll(context.Background(), "ctx 1", 25*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != "POST" || gotPath != "/api/v1/sessions/ctx 1/inbox/poll" || gotBody["wait"] != "25s" {
		t.Fatalf("request %s %s %v", gotMethod, gotPath, gotBody)
	}
	if gotAuth != "" {
		t.Fatalf("no credential must be sent, got %q", gotAuth)
	}
	if len(msgs) != 2 || msgs[0].ID != "m1" || msgs[0].Text != "hi" || msgs[0].Lane != "interrupt" || msgs[1].ID != "m2" {
		t.Fatalf("messages %+v", msgs)
	}
}

func TestPollCapsWait(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = io.WriteString(w, `{"messages":[]}`)
	}))
	defer srv.Close()
	if _, err := New(Config{BaseURL: srv.URL}).Poll(context.Background(), "s", time.Minute); err != nil {
		t.Fatal(err)
	}
	if body["wait"] != "30s" {
		t.Fatalf("wait = %v", body["wait"])
	}
}

func TestAckShape(t *testing.T) {
	var gotPath string
	var gotBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = io.WriteString(w, `{"id":"m1","state":"queued","reason":"approval_pending"}`)
	}))
	defer srv.Close()
	err := New(Config{BaseURL: srv.URL}).Ack(context.Background(), "s1", "m1", ResultRefused, "approval_pending")
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/v1/sessions/s1/inbox/m1/ack" || gotBody["result"] != "refused" || gotBody["reason"] != "approval_pending" {
		t.Fatalf("request %s %v", gotPath, gotBody)
	}
}

func TestPlaceholderAuthorization(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, `{"messages":[]}`)
	}))
	defer srv.Close()
	c := New(Config{BaseURL: srv.URL, Authorization: PlaceholderAuthorization})
	if _, err := c.Poll(context.Background(), "s", time.Second); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer kagent-credential-injected" {
		t.Fatalf("auth %q", gotAuth)
	}
}

func TestStatusErrors(t *testing.T) {
	for status, want := range map[int]error{404: ErrNotFound, 403: ErrForbidden, 500: ErrServer, 502: ErrServer} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `secret body`)
		}))
		c := New(Config{BaseURL: srv.URL})
		_, err := c.Poll(context.Background(), "s", time.Second)
		if !errors.Is(err, want) {
			t.Errorf("poll %d: %v", status, err)
		}
		if err := c.Ack(context.Background(), "s", "m", ResultDelivered, ""); !errors.Is(err, want) {
			t.Errorf("ack %d: %v", status, err)
		}
		srv.Close()
	}
}

func TestPollContextCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(time.Second):
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := New(Config{BaseURL: srv.URL}).Poll(ctx, "s", time.Second); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
}
