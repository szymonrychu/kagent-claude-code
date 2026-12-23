// Package settings renders what Claude Code reads at boot: the --settings JSON (http hooks at the
// hook server, bypass permissions, no feedback survey) and the seeded <CLAUDE_CONFIG_DIR>/.claude.json
// (onboarding done, workdir trusted) so a session boots without dialogs.
package settings

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/szymonrychu/kagent-claude-code/internal/hooks"
)

const (
	// PreToolUseTimeoutSeconds lets PreToolUse block for a human approval.
	PreToolUseTimeoutSeconds = 86400
	// HookTimeoutSeconds is the timeout of every other hook.
	HookTimeoutSeconds = 30
	// ManagedDir holds managed-settings.json inside the image; Claude may not edit it.
	ManagedDir = "/etc/claude-code"
)

// pinnedEnv is switched off in every settings file: no Code Mode, no agent view.
func pinnedEnv() map[string]string {
	return map[string]string{
		"CLAUDE_CODE_EXPERIMENTAL_CODE_MODE": "0",
		"CLAUDE_CODE_DISABLE_AGENT_VIEW":     "1",
	}
}

// HookTarget is where the hooks point; *hooks.Server implements it.
type HookTarget interface {
	URL(event string) string
	Token() string
}

// Render returns the --settings JSON with the default PreToolUse timeout.
func Render(t HookTarget) ([]byte, error) { return RenderTimeout(t, PreToolUseTimeoutSeconds) }

// RenderTimeout returns the --settings JSON with preToolUseSeconds as the PreToolUse hook timeout.
func RenderTimeout(t HookTarget, preToolUseSeconds int) ([]byte, error) {
	env := pinnedEnv()
	env["CLAUDE_CODE_DISABLE_FEEDBACK_SURVEY"] = "1"
	events := map[string]any{}
	for _, event := range hooks.Events {
		timeout := HookTimeoutSeconds
		if event == hooks.PreToolUse {
			timeout = preToolUseSeconds
		}
		events[event] = []any{map[string]any{
			"matcher": "",
			"hooks": []any{map[string]any{
				"type":    "http",
				"url":     t.URL(event),
				"headers": map[string]string{"Authorization": "Bearer " + t.Token()},
				"timeout": timeout,
			}},
		}}
	}
	doc := map[string]any{
		"hooks":                             events,
		"permissions":                       map[string]any{"defaultMode": "bypassPermissions"},
		"skipDangerousModePermissionPrompt": true,
		"feedbackSurveyRate":                0,
		"disableAgentView":                  true,
		"env":                               env,
	}
	return json.MarshalIndent(doc, "", "  ")
}

// RenderManaged returns the managed-settings JSON the image installs at ManagedDir/managed-settings.json:
// the deny rules for denied tools (for example RemoteTrigger, WebFetch, WebSearch), the agent view
// and Code Mode switched off, and a deny on editing or writing the managed settings dir.
func RenderManaged(deny []string) ([]byte, error) {
	rules := append([]string(nil), deny...)
	rules = append(rules, "Edit(/"+ManagedDir+"/**)", "Write(/"+ManagedDir+"/**)") // "//" is an absolute path
	doc := map[string]any{
		"permissions":      map[string]any{"deny": rules},
		"disableAgentView": true,
		"env":              pinnedEnv(),
	}
	return json.MarshalIndent(doc, "", "  ")
}

// Write renders the settings into path (mode 0600: it holds the hook token).
func Write(path string, t HookTarget) error { return WriteTimeout(path, t, PreToolUseTimeoutSeconds) }

// WriteTimeout is Write with a PreToolUse hook timeout.
func WriteTimeout(path string, t HookTarget, preToolUseSeconds int) error {
	raw, err := RenderTimeout(t, preToolUseSeconds)
	if err != nil {
		return err
	}
	return atomicWrite(path, raw)
}

// SeedClaudeJSON merges the boot-dialog answers into <configDir>/.claude.json, keeping every key
// it does not own. A non-empty apiKey has its last 20 characters approved, so Claude does not ask
// whether to use it.
func SeedClaudeJSON(configDir, workdir, apiKey string) error {
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(configDir, ".claude.json")
	doc := map[string]any{}
	if raw, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
			return fmt.Errorf("settings: %s is not a JSON object", path)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	doc["hasCompletedOnboarding"] = true
	doc["autoUpdates"] = false
	doc["bypassPermissionsModeAccepted"] = true
	projects, ok := doc["projects"].(map[string]any)
	if !ok {
		projects = map[string]any{}
	}
	abs, err := filepath.Abs(workdir)
	if err != nil {
		return err
	}
	keys := []string{abs}
	if real, err := filepath.EvalSymlinks(abs); err == nil && real != abs {
		keys = append(keys, real)
	}
	for _, key := range keys {
		entry, ok := projects[key].(map[string]any)
		if !ok {
			entry = map[string]any{}
		}
		entry["hasTrustDialogAccepted"] = true
		projects[key] = entry
	}
	doc["projects"] = projects
	if apiKey != "" {
		responses, ok := doc["customApiKeyResponses"].(map[string]any)
		if !ok {
			responses = map[string]any{}
		}
		approved, _ := responses["approved"].([]any)
		if _, ok := responses["rejected"].([]any); !ok {
			responses["rejected"] = []any{}
		}
		suffix := apiKey[max(0, len(apiKey)-20):]
		if !slices.Contains(approved, any(suffix)) {
			approved = append(approved, suffix)
		}
		responses["approved"] = approved
		doc["customApiKeyResponses"] = responses
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(path, raw)
}

func atomicWrite(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
