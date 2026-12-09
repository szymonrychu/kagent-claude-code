// Command kagent-claude-code serves Claude Code as a kagent 1.x bring-your-own A2A agent.
package main

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/kagent-dev/kagent/go/adk/pkg/app"
	"github.com/kagent-dev/kagent/go/adk/pkg/config"
	"github.com/kagent-dev/kagent/go/pkg/logging"

	"github.com/szymonrychu/kagent-claude-code/internal/claude"
)

const name = "kagent-claude-code"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, name+":", err)
		os.Exit(1)
	}
}

func run() error {
	workspace := cmp.Or(os.Getenv("WORKSPACE"), "/data/workspace")
	placeholder, err := claude.Guard(workspace)
	if err != nil {
		return err
	}
	if err := config.MaterializeFromBootstrap(context.Background(), "/config"); err != nil {
		return fmt.Errorf("bootstrap: %w", err)
	}
	compiled, err := config.LoadAgentConfig("/config/config.json")
	if err != nil {
		return fmt.Errorf("load agent config: %w", err)
	}
	rt := config.ProcessConfig(compiled)
	logger, err := logging.New(os.Stderr, cmp.Or(rt.LogLevel, "info"))
	if err != nil {
		return err
	}
	if placeholder {
		logger.Info("CLAUDE_CODE_OAUTH_TOKEN unset, using placeholder for egress gateway injection", "placeholder", claude.PlaceholderToken)
	}
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		return fmt.Errorf("create workspace: %w", err)
	}
	sessions, err := claude.OpenSessions(filepath.Join(cmp.Or(os.Getenv("STATE_DIR"), "/data"), "sessions.json"))
	if err != nil {
		return fmt.Errorf("open sessions: %w", err)
	}
	executor := &claude.Executor{
		Bin:            cmp.Or(os.Getenv("CLAUDE_BIN"), "claude"),
		Workspace:      workspace,
		PermissionMode: cmp.Or(os.Getenv("PERMISSION_MODE"), "bypassPermissions"),
		Sessions:       sessions,
	}
	application, err := app.New(app.AppConfig{
		ControlPlaneURL:  rt.ControlPlaneUrl,
		MaxContentLength: rt.MaxContentLength,
		AgentCard:        a2a.AgentCard{Name: cmp.Or(rt.Name, name), Version: "v1", Capabilities: a2a.AgentCapabilities{Streaming: true}},
		Port:             cmp.Or(os.Getenv("PORT"), fmt.Sprint(cmp.Or(rt.GetPort(), 80))),
		AppName:          cmp.Or(rt.Name, name),
		Logger:           logger,
	}, executor)
	if err != nil {
		return fmt.Errorf("create app: %w", err)
	}
	return application.Run()
}
