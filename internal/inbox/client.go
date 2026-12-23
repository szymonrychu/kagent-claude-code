// Package inbox is the client of any-agents' session inbox: messages sent to the agent's own
// session are long-polled and acknowledged one by one.
//
// Every request carries the placeholder Authorization header (PlaceholderAuthorization): the
// Substrate egress gateway replaces the value of a header the request sends with the agent's
// actorJwt for the configured origin (EgressPolicy), so the real credential never reaches the
// harness.
package inbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// MaxWait is the longest long-poll any-agents accepts.
const MaxWait = 30 * time.Second

// PlaceholderAuthorization is the Authorization value kagent's own MCP path sends. An EgressPolicy
// "authentication replaces a placeholder header at the gateway": the request must send the header
// or nothing is injected and any-agents answers 404/403.
const PlaceholderAuthorization = "Bearer kagent-credential-injected"

// Ack results.
const (
	ResultDelivered = "delivered"
	ResultRefused   = "refused"
)

// Errors a caller backs off on.
var (
	// ErrNotFound: not this session's actor, or an unknown session or message (404).
	ErrNotFound = errors.New("inbox: not found (not this session's agent actor)")
	// ErrForbidden: the caller is not an agent (403).
	ErrForbidden = errors.New("inbox: forbidden (not an agent)")
	// ErrServer: any-agents failed (5xx).
	ErrServer = errors.New("inbox: server error")
)

// Message is one claimed inbox message. Lane is "regular" or "interrupt".
type Message struct {
	ID        string `json:"id"`
	Text      string `json:"text"`
	Lane      string `json:"lane"`
	CreatedAt string `json:"created_at"`
}

// Config describes a Client.
type Config struct {
	// BaseURL is the any-agents server, e.g.
	// http://any-agents-server.any-agents.svc.cluster.local:8085.
	BaseURL string
	// HTTP overrides the http.Client (tests).
	HTTP *http.Client
}

// Client talks to any-agents.
type Client struct {
	base   string
	client *http.Client
}

// New returns a Client. Its timeouts sit slightly above the longest long-poll.
func New(cfg Config) *Client {
	hc := cfg.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: MaxWait + 10*time.Second}
	}
	return &Client{base: strings.TrimRight(cfg.BaseURL, "/"), client: hc}
}

// Poll long-polls the session's inbox for up to wait (capped at MaxWait); the returned messages
// are claimed and must each be acknowledged before the next Poll.
func (c *Client) Poll(ctx context.Context, session string, wait time.Duration) ([]Message, error) {
	wait = min(max(wait, time.Second), MaxWait)
	var out struct {
		Messages []Message `json:"messages"`
	}
	err := c.post(ctx, "/api/v1/sessions/"+url.PathEscape(session)+"/inbox/poll", map[string]string{"wait": wait.String()}, &out)
	return out.Messages, err
}

// Ack reports what happened to a claimed message: ResultDelivered or ResultRefused with a short
// reason. It is idempotent.
func (c *Client) Ack(ctx context.Context, session, msgID, result, reason string) error {
	body := map[string]string{"result": result}
	if reason != "" {
		body["reason"] = reason
	}
	return c.post(ctx, "/api/v1/sessions/"+url.PathEscape(session)+"/inbox/"+url.PathEscape(msgID)+"/ack", body, nil)
}

func (c *Client) post(ctx context.Context, path string, body, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", PlaceholderAuthorization)
	resp, err := c.client.Do(req)
	if err != nil {
		return redactURL(err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return ErrNotFound
	case resp.StatusCode == http.StatusForbidden:
		return ErrForbidden
	case resp.StatusCode >= 500:
		return fmt.Errorf("%w: status %d", ErrServer, resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("inbox: unexpected status %d", resp.StatusCode)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out); err != nil {
		return fmt.Errorf("inbox: bad response: %w", err)
	}
	return nil
}

// redactURL keeps the context errors matchable but drops the URL of a transport error.
func redactURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("inbox: request failed: %w", ue.Err)
	}
	return err
}
