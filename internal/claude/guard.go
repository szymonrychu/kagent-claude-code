// Package claude runs Claude Code turns for A2A messages on a subscription OAuth token.
package claude

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// PlaceholderToken is sent by the CLI; the kagent egress gateway swaps in the real Bearer token.
const PlaceholderToken = "kagent-credential-injected"

// Guard refuses any credential that would win over CLAUDE_CODE_OAUTH_TOKEN and bill the API.
// It sets the placeholder token when none is present and reports whether it did.
func Guard() (placeholder bool, err error) {
	for _, key := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"} {
		if os.Getenv(key) != "" {
			return false, fmt.Errorf("%s is set: it would override the subscription token, unset it", key)
		}
	}
	home, _ := os.UserHomeDir()
	settings := filepath.Join(cmp.Or(os.Getenv("CLAUDE_CONFIG_DIR"), filepath.Join(home, ".claude")), "settings.json")
	raw, err := os.ReadFile(settings)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("read %s: %w", settings, err)
	}
	var s struct {
		APIKeyHelper string `json:"apiKeyHelper"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &s); err != nil {
			return false, fmt.Errorf("parse %s: %w", settings, err)
		}
	}
	if s.APIKeyHelper != "" {
		return false, fmt.Errorf("apiKeyHelper is set in %s: it would override the subscription token, remove it", settings)
	}
	if os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") != "" {
		return false, nil
	}
	return true, os.Setenv("CLAUDE_CODE_OAUTH_TOKEN", PlaceholderToken)
}
