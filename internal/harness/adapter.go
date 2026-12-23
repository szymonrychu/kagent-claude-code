// Derived from kagent-dev/kagent v1.0.2 go/harness/claude/internal/adapter/adapter.go, Apache-2.0.

package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/kagent-dev/kagent/go/core/pkg/agentplugins"
	"github.com/kagent-dev/kagent/go/core/pkg/env"
	"github.com/kagent-dev/kagent/go/harness/claude/config"
	otel "github.com/kagent-dev/kagent/go/pkg/telemetry"
	"github.com/kagent-dev/kagent/go/pkg/tracing"
)

// adapterInput contains compiler output and Actor-owned locations used to construct the Runner.
type adapterInput struct {
	ConfigJSON   []byte
	Workspace    string
	DurableDir   string
	EphemeralDir string
	Environment  []string
}

// newAdapter validates and materializes Claude-owned state (skills, system prompt, agents, MCP
// config, hook settings), then constructs the Runner.
func newAdapter(ctx context.Context, input adapterInput) (*Runner, error) {
	cfg, err := config.Parse(input.ConfigJSON)
	if err != nil {
		return nil, err
	}
	agentsJSON, err := cfg.AgentsJSON()
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(input.Workspace) || !filepath.IsAbs(input.DurableDir) || !filepath.IsAbs(input.EphemeralDir) {
		return nil, fmt.Errorf("workspace, durable, and ephemeral directories must be absolute paths")
	}
	claudeDir := filepath.Join(input.DurableDir, "claude")
	var skillRoot string
	if cfg.SkillResources != nil {
		skillRoot = filepath.Join(input.DurableDir, "generated", "claude")
	}
	for _, directory := range []struct{ name, path string }{
		{name: "workspace", path: input.Workspace},
		{name: "Claude state", path: claudeDir},
	} {
		if err := ensurePrivateDir(directory.path); err != nil {
			return nil, fmt.Errorf("prepare %s directory: %w", directory.name, err)
		}
	}
	var pluginDirs []string
	if cfg.SkillResources != nil {
		skillsDir := config.SkillsRoot(input.DurableDir)
		if err := ensurePrivateDir(skillsDir); err != nil {
			return nil, fmt.Errorf("prepare generated Claude skills directory: %w", err)
		}
		materialized, err := agentplugins.Materialize(ctx, *cfg.SkillResources, agentplugins.Paths{
			Packages: filepath.Join(claudeDir, "packages"),
			Skills:   skillsDir,
		})
		if err != nil {
			return nil, fmt.Errorf("materialize Claude skills: %w", err)
		}
		// --setting-sources disables project skill discovery, including --add-dir.
		// Load compiler-selected skills explicitly without enabling workspace settings.
		if err := replacePrivateFile(filepath.Join(skillRoot, ".claude-plugin", "plugin.json"), []byte(`{"name":"kagent-skills","skills":"./.claude/skills/"}`)); err != nil {
			return nil, fmt.Errorf("materialize Claude skill plugin: %w", err)
		}
		pluginDirs = append([]string{skillRoot}, materialized.ClaudeFormatPluginRoots()...)
	}
	environment := setEnvironment(input.Environment, config.ClaudeConfigDirEnvName, claudeDir)
	// The native runtime inherits the compiled identity through the standard resource variable.
	environment = nativeTelemetryEnvironment(tracing.ResourceEnvironment(otel.Environment(environment, cfg.RuntimeTelemetry.ExporterConfig()), cfg.RuntimeTelemetry.ChildResource()), cfg.RuntimeTelemetry)
	// Keep the runtime from updating itself, both the old and the current variable.
	environment = setEnvironment(environment, config.DisableUpdatesEnvName, "1")
	environment = setEnvironment(environment, "DISABLE_AUTOUPDATER", "1")
	environment, err = materializeGoogleCredentials(environment, input.EphemeralDir)
	if err != nil {
		return nil, err
	}
	if err := ensurePrivateDir(input.EphemeralDir); err != nil {
		return nil, fmt.Errorf("prepare ephemeral Claude settings directory: %w", err)
	}
	// Keep large compiled instructions out of argv: Linux limits each argument to roughly 128 KiB.
	var args []string
	args = append(args, "--setting-sources", "", "--strict-mcp-config")
	if cfg.AppendSystemPrompt != "" {
		path := filepath.Join(input.EphemeralDir, "system-prompt.txt")
		if err := replacePrivateFile(path, []byte(cfg.AppendSystemPrompt)); err != nil {
			return nil, fmt.Errorf("materialize Claude system prompt: %w", err)
		}
		args = append(args, "--append-system-prompt-file", path)
	}
	if agentsJSON != "" {
		args = append(args, "--agents", agentsJSON)
	}
	// No approval MCP server: approvals go through the PreToolUse hook of the Runner.
	mcpJSON, err := cfg.MCPConfigJSON()
	if err != nil {
		return nil, err
	}
	if mcpJSON != nil {
		path := filepath.Join(input.EphemeralDir, "mcp.json")
		if err := replacePrivateFile(path, mcpJSON); err != nil {
			return nil, fmt.Errorf("materialize Claude MCP configuration: %w", err)
		}
		args = append(args, "--mcp-config", path)
	}
	for _, dir := range pluginDirs {
		args = append(args, "--plugin-dir", dir)
	}
	var protected []string
	for name, server := range cfg.MCPServers {
		if server.RequireApproval {
			protected = append(protected, name)
		}
	}
	return NewRunner(RunnerConfig{
		Claude: cfg.ClaudeExecutable, Model: cfg.Model,
		Workdir: input.Workspace, ConfigDir: claudeDir, StateDir: filepath.Join(input.DurableDir, "adapter"),
		SettingsPath: filepath.Join(input.EphemeralDir, "settings.json"),
		ExtraArgs:    args, Env: environment, APIKey: lookupEnvironment(environment, config.AnthropicAPIKeyEnvName),
		ProtectedMCP: protected, InboxURL: lookupEnvironment(environment, "ANY_AGENTS_INBOX_URL"), MaxEventBytes: cfg.MaxEventBytes, InterruptGrace: cfg.InterruptGrace(),
	})
}

func materializeGoogleCredentials(environment []string, directory string) ([]string, error) {
	// The compiler injects the Secret value as JSON, while Google ADC expects a file path. Keep
	// the credential in ephemeral Actor storage rather than under /data, which is durable.
	prefix := config.GoogleCredentialsJSONEnvName + "="
	var credentials string
	filtered := make([]string, 0, len(environment))
	for _, item := range environment {
		if strings.HasPrefix(item, prefix) {
			if credentials != "" {
				return nil, fmt.Errorf("%s is configured more than once", config.GoogleCredentialsJSONEnvName)
			}
			credentials = strings.TrimPrefix(item, prefix)
			continue
		}
		filtered = append(filtered, item)
	}
	if credentials == "" {
		return filtered, nil
	}
	if !json.Valid([]byte(credentials)) {
		return nil, fmt.Errorf("%s must contain valid JSON", config.GoogleCredentialsJSONEnvName)
	}
	if err := ensurePrivateDir(directory); err != nil {
		return nil, fmt.Errorf("prepare ephemeral credentials directory: %w", err)
	}
	path := filepath.Join(directory, "google-credentials.json")
	if err := replacePrivateFile(path, []byte(credentials)); err != nil {
		return nil, fmt.Errorf("materialize Google credentials: %w", err)
	}
	return setEnvironment(filtered, config.GoogleApplicationCredentialsEnvName, path), nil
}

// nativeTelemetryEnvironment turns on Claude Code telemetry for the signals the controller
// exports, and its content flags when capture is on. Unlike kagent's adapter nothing waits for
// telemetry to be ready (decision 316).
func nativeTelemetryEnvironment(environment []string, telemetry tracing.RuntimeTelemetry) []string {
	telemetry = telemetry.WithEnvironment(environment)
	traces, logs := otel.SignalEnabled(environment, "TRACES"), otel.SignalEnabled(environment, "LOGS")
	environment = setEnvironment(environment, "CLAUDE_CODE_ENABLE_TELEMETRY", "0")
	environment = setEnvironment(environment, "CLAUDE_CODE_ENHANCED_TELEMETRY_BETA", "0")
	if telemetry.CaptureRawAPIBodies && logs {
		environment = defaultEnvironment(environment, env.OTELLogRawAPIBodies.Name(), "1")
	}
	if !traces && !logs && !otel.SignalEnabled(environment, "METRICS") {
		return environment
	}
	environment = setEnvironment(environment, "CLAUDE_CODE_ENABLE_TELEMETRY", "1")
	environment = setEnvironment(environment, "CLAUDE_CODE_ENHANCED_TELEMETRY_BETA", "1")
	var flags []string
	if telemetry.CaptureContent {
		flags = append(flags, env.OTELLogUserPrompts.Name(), env.OTELLogToolDetails.Name())
		if traces {
			flags = append(flags, env.OTELLogToolContent.Name())
		}
		if logs {
			flags = append(flags, env.OTELLogAssistantResponses.Name())
		}
	}
	for _, flag := range flags {
		environment = defaultEnvironment(environment, flag, "1")
	}
	return environment
}

func setEnvironment(environment []string, name, value string) []string {
	prefix := name + "="
	result := make([]string, 0, len(environment)+1)
	for _, item := range environment {
		if !strings.HasPrefix(item, prefix) {
			result = append(result, item)
		}
	}
	return append(result, prefix+value)
}

func defaultEnvironment(environment []string, name, value string) []string {
	for _, entry := range environment {
		if strings.HasPrefix(entry, name+"=") {
			return environment
		}
	}
	return append(environment, name+"="+value)
}

func lookupEnvironment(environment []string, name string) string {
	for _, item := range environment {
		if v, ok := strings.CutPrefix(item, name+"="); ok {
			return v
		}
	}
	return ""
}
