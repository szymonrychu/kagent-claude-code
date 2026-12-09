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

// billingEnv lists the variables that route claude to API billing instead of the subscription token.
var billingEnv = []string{
	"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_USE_BEDROCK",
	"CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY", "AWS_BEARER_TOKEN_BEDROCK",
}

// Guard refuses any credential that would win over CLAUDE_CODE_OAUTH_TOKEN and bill the API,
// in the environment and in every claude settings file. It sets the placeholder token when
// none is present and reports whether it did. Run it at startup and before every turn.
func Guard(workspace string) (placeholder bool, err error) {
	for _, key := range billingEnv {
		if os.Getenv(key) != "" {
			return false, fmt.Errorf("%s is set: it would override the subscription token, unset it", key)
		}
	}
	home, _ := os.UserHomeDir()
	config := cmp.Or(os.Getenv("CLAUDE_CONFIG_DIR"), filepath.Join(home, ".claude"))
	for _, path := range []string{
		filepath.Join(config, "settings.json"), filepath.Join(config, "settings.local.json"),
		"/etc/claude-code/managed-settings.json",
		filepath.Join(workspace, ".claude", "settings.json"), filepath.Join(workspace, ".claude", "settings.local.json"),
	} {
		if err := guardSettings(path); err != nil {
			return false, err
		}
	}
	if os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") != "" {
		return false, nil
	}
	return true, os.Setenv("CLAUDE_CODE_OAUTH_TOKEN", PlaceholderToken)
}

func guardSettings(path string) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	var s struct {
		APIKeyHelper string         `json:"apiKeyHelper"`
		Env          map[string]any `json:"env"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	if s.APIKeyHelper != "" {
		return fmt.Errorf("apiKeyHelper is set in %s: it would override the subscription token, remove it", path)
	}
	for _, key := range billingEnv {
		if _, ok := s.Env[key]; ok {
			return fmt.Errorf("%s is set in the env block of %s: it would override the subscription token, remove it", key, path)
		}
	}
	return nil
}
