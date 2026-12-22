// Derived from kagent-dev/kagent v1.0.2 go/harness/claude/executor/executor.go, Apache-2.0.

// Package harness is the drop-in replacement of kagent's built-in Claude harness runtime: the
// same bootstrap configuration and A2A executor, but driving interactive Claude Code in a PTY.
package harness

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/google/uuid"

	"github.com/kagent-dev/kagent/go/harness/claude/config"
	runtimea2a "github.com/kagent-dev/kagent/go/harness/runtime/a2a"
	"github.com/kagent-dev/kagent/go/harness/runtime/continuation"
)

// Config is the input to New.
type Config struct {
	// ConfigJSON is the compiler-owned bootstrap configuration document.
	ConfigJSON []byte
	// DataDir is the absolute durable directory; it is created if missing.
	DataDir string
	// Environment is the process environment passed to the Claude CLI.
	Environment []string
}

// ephemeralDir holds files that must not survive in /data: the settings file with the hook
// token, the MCP config with credentials, Google credentials.
const ephemeralDir = "/tmp/kagent-claude"

// New validates the configuration and the Claude installation, then returns the executor and the
// resource to close on shutdown.
func New(ctx context.Context, cfg Config) (a2asrv.AgentExecutor, io.Closer, error) {
	return newExecutor(ctx, cfg, ephemeralDir)
}

func newExecutor(ctx context.Context, cfg Config, ephemeral string) (a2asrv.AgentExecutor, io.Closer, error) {
	runner, err := newAdapter(ctx, adapterInput{
		ConfigJSON: cfg.ConfigJSON, Workspace: cfg.DataDir + "/workspace", DurableDir: cfg.DataDir,
		EphemeralDir: ephemeral, Environment: cfg.Environment,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("configure Claude Harness: %w", err)
	}
	validateCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := validate(validateCtx, runner.cfg); err != nil {
		_ = runner.Close()
		return nil, nil, err
	}
	store, err := continuation.New(cfg.DataDir+"/adapter", "claude", validateSessionID)
	if err != nil {
		_ = runner.Close()
		return nil, nil, err
	}
	parsed, err := config.Parse(cfg.ConfigJSON)
	if err != nil {
		_ = runner.Close()
		return nil, nil, err
	}
	executor, err := runtimea2a.New(runner, store, parsed.RuntimeTelemetry)
	if err != nil {
		_ = runner.Close()
		return nil, nil, err
	}
	return executor, runner, nil
}

// validate runs `claude --version` and logs it. A version other than the one the compiler pinned
// never fails the start, also with strict_version set: the image ships the latest Claude Code.
func validate(ctx context.Context, cfg RunnerConfig) error {
	path, err := exec.LookPath(cfg.Claude)
	if err != nil {
		return fmt.Errorf("find Claude executable %q: %w", cfg.Claude, err)
	}
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Dir = cfg.Workdir
	cmd.Env = append([]string(nil), cfg.Env...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("read Claude version: %w", err)
	}
	slog.Info("Claude Code version", "version", strings.TrimSpace(string(output)))
	return nil
}

func validateSessionID(id string) error {
	if _, err := uuid.Parse(id); err != nil {
		return fmt.Errorf("invalid Claude session ID: %w", err)
	}
	return nil
}
