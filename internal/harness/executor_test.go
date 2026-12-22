package harness

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/kagent-dev/kagent/go/harness/claude/config"
)

func TestNewBuildsTheExecutorAndStrictVersionMismatchDoesNotFail(t *testing.T) {
	dir := t.TempDir()
	cfgJSON := testConfigJSON(t, func(c *config.Config) {
		c.StrictVersion, c.ExpectedClaudeVersion = true, "2.1.285" // the fake reports 9.9.9
	})
	exec, closer, err := newExecutor(context.Background(), Config{
		ConfigJSON: cfgJSON, DataDir: filepath.Join(dir, "data"), Environment: []string{"PATH=/usr/bin"},
	}, filepath.Join(dir, "tmp"))
	if err != nil {
		t.Fatalf("New must not fail on a version mismatch: %v", err)
	}
	if exec == nil || closer == nil {
		t.Fatal("no executor")
	}
	if err := closer.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestNewFailsWhenClaudeIsMissing(t *testing.T) {
	dir := t.TempDir()
	cfgJSON := testConfigJSON(t, func(c *config.Config) { c.ClaudeExecutable = filepath.Join(dir, "no-such-claude") })
	if _, _, err := newExecutor(context.Background(), Config{ConfigJSON: cfgJSON, DataDir: filepath.Join(dir, "data")}, filepath.Join(dir, "tmp")); err == nil {
		t.Fatal("a missing claude must fail")
	}
}
