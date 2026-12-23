package harness

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kagent-dev/kagent/go/harness/claude/config"
)

type adapterRig struct {
	input adapterInput
	r     *Runner
}

func testConfigJSON(t *testing.T, mutate func(*config.Config)) []byte {
	t.Helper()
	cfg := config.Production("claude-test-model", "You are the test agent.\nBe brief.")
	cfg.ClaudeExecutable = fakeClaude
	cfg.Agents = map[string]config.Agent{"reviewer": {Description: "reviews", Prompt: "review things"}}
	cfg.MCPServers = map[string]config.MCPServer{
		"kagent": {Type: "http", URL: "http://kagent-tools:8084/mcp"},
		"danger": {Type: "http", URL: "http://danger:8080/mcp", Headers: map[string]string{"X-Key": "v"}, RequireApproval: true},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newAdapterRig(t *testing.T, env []string, mutate func(*config.Config)) *adapterRig {
	t.Helper()
	dir := t.TempDir()
	in := adapterInput{
		ConfigJSON: testConfigJSON(t, mutate), Workspace: filepath.Join(dir, "data", "workspace"),
		DurableDir: filepath.Join(dir, "data"), EphemeralDir: filepath.Join(dir, "tmp"), Environment: env,
	}
	r, err := newAdapter(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return &adapterRig{input: in, r: r}
}

func argAfter(t *testing.T, args []string, flag string) string {
	t.Helper()
	i := slices.Index(args, flag)
	if i < 0 || i+1 >= len(args) {
		t.Fatalf("%s missing in %v", flag, args)
	}
	return args[i+1]
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return m
}

func TestAdapterMaterializesClaudeFiles(t *testing.T) {
	g := newAdapterRig(t, []string{"PATH=/usr/bin", "HOME=/data", "IS_SANDBOX=1", "ANTHROPIC_API_KEY=sk-ant-keykeykeykeykeykeykeykey"}, nil)
	args := g.r.cfg.ExtraArgs
	eph := g.input.EphemeralDir

	prompt := argAfter(t, args, "--append-system-prompt-file")
	if prompt != filepath.Join(eph, "system-prompt.txt") {
		t.Fatalf("prompt path %s", prompt)
	}
	if b, _ := os.ReadFile(prompt); string(b) != "You are the test agent.\nBe brief." {
		t.Fatalf("prompt %q", b)
	}
	if got := argAfter(t, args, "--setting-sources"); got != "" {
		t.Fatalf("--setting-sources %q", got)
	}
	if !slices.Contains(args, "--strict-mcp-config") {
		t.Fatalf("args %v", args)
	}
	var agents map[string]config.Agent
	if err := json.Unmarshal([]byte(argAfter(t, args, "--agents")), &agents); err != nil || agents["reviewer"].Prompt != "review things" {
		t.Fatalf("agents %v %v", agents, err)
	}
	if slices.Contains(args, "-p") {
		t.Fatalf("never print mode: %v", args)
	}

	mcp := readJSON(t, argAfter(t, args, "--mcp-config"))
	servers, _ := mcp["mcpServers"].(map[string]any)
	if len(servers) != 2 || servers["kagent"] == nil || servers["danger"] == nil || servers["kagent_hitl"] != nil {
		t.Fatalf("mcp servers %v", servers)
	}
	if got := g.r.cfg.ProtectedMCP; !slices.Equal(got, []string{"danger"}) {
		t.Fatalf("protected %v", got)
	}

	settings := readJSON(t, g.r.cfg.SettingsPath)
	hooksDoc, _ := settings["hooks"].(map[string]any)
	for _, event := range []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure", "Stop"} {
		if hooksDoc[event] == nil {
			t.Fatalf("hook %s missing", event)
		}
	}
	pre, _ := json.Marshal(hooksDoc["PreToolUse"])
	if !strings.Contains(string(pre), `"timeout":86400`) || !strings.Contains(string(pre), g.r.hooks.URL("PreToolUse")) {
		t.Fatalf("PreToolUse hook %s", pre)
	}
	if info, _ := os.Stat(g.r.cfg.SettingsPath); info.Mode().Perm() != 0o600 {
		t.Fatalf("settings mode %v", info.Mode())
	}

	if g.r.cfg.Model != "claude-test-model" || g.r.cfg.Claude != fakeClaude {
		t.Fatalf("runner %+v", g.r.cfg)
	}
	if g.r.cfg.Workdir != g.input.Workspace || g.r.cfg.ConfigDir != filepath.Join(g.input.DurableDir, "claude") ||
		g.r.cfg.StateDir != filepath.Join(g.input.DurableDir, "adapter") {
		t.Fatalf("paths %+v", g.r.cfg)
	}
	env := g.r.cfg.Env
	for _, want := range []string{"CLAUDE_CONFIG_DIR=" + g.r.cfg.ConfigDir, "DISABLE_UPDATES=1", "DISABLE_AUTOUPDATER=1", "IS_SANDBOX=1", "PATH=/usr/bin", "HOME=/data"} {
		if !slices.Contains(env, want) {
			t.Errorf("env lacks %s", want)
		}
	}

	claudeJSON := readJSON(t, filepath.Join(g.r.cfg.ConfigDir, ".claude.json"))
	if claudeJSON["hasCompletedOnboarding"] != true {
		t.Fatalf(".claude.json %v", claudeJSON)
	}
	responses, _ := claudeJSON["customApiKeyResponses"].(map[string]any)
	if approved, _ := responses["approved"].([]any); len(approved) != 1 {
		t.Fatalf("api key approval %v", responses)
	}
}

func TestAdapterWithoutOptionalConfigAddsNoFlags(t *testing.T) {
	g := newAdapterRig(t, []string{"PATH=/usr/bin"}, func(c *config.Config) {
		c.AppendSystemPrompt, c.Agents, c.MCPServers = "", nil, nil
	})
	for _, flag := range []string{"--append-system-prompt-file", "--agents", "--mcp-config", "--plugin-dir"} {
		if slices.Contains(g.r.cfg.ExtraArgs, flag) {
			t.Errorf("unexpected %s in %v", flag, g.r.cfg.ExtraArgs)
		}
	}
	claudeJSON := readJSON(t, filepath.Join(g.r.cfg.ConfigDir, ".claude.json"))
	if _, ok := claudeJSON["customApiKeyResponses"]; ok {
		t.Fatal("no API key in env, none approved")
	}
}

func TestAdapterTelemetryHasNoGate(t *testing.T) {
	env := nativeTelemetryEnvironment([]string{"OTEL_TRACES_EXPORTER=otlp", "PATH=/x"}, config.Production("m", "").RuntimeTelemetry)
	if !slices.Contains(env, "CLAUDE_CODE_ENABLE_TELEMETRY=1") {
		t.Fatalf("telemetry env %v", env)
	}
	off := nativeTelemetryEnvironment([]string{"OTEL_SDK_DISABLED=true"}, config.Production("m", "").RuntimeTelemetry)
	if !slices.Contains(off, "CLAUDE_CODE_ENABLE_TELEMETRY=0") {
		t.Fatalf("telemetry env %v", off)
	}
}

func TestAdapterGoogleCredentialsGoToAnEphemeralFile(t *testing.T) {
	g := newAdapterRig(t, []string{config.GoogleCredentialsJSONEnvName + `={"type":"service_account"}`}, nil)
	var path string
	for _, e := range g.r.cfg.Env {
		if v, ok := strings.CutPrefix(e, config.GoogleApplicationCredentialsEnvName+"="); ok {
			path = v
		}
		if strings.HasPrefix(e, config.GoogleCredentialsJSONEnvName+"=") {
			t.Fatal("the JSON itself must not stay in the environment")
		}
	}
	if path != filepath.Join(g.input.EphemeralDir, "google-credentials.json") {
		t.Fatalf("path %q", path)
	}
	if b, _ := os.ReadFile(path); string(b) != `{"type":"service_account"}` {
		t.Fatalf("credentials %q", b)
	}
}

func TestAdapterRejectsRelativePaths(t *testing.T) {
	_, err := newAdapter(context.Background(), adapterInput{ConfigJSON: testConfigJSON(t, nil), Workspace: "w", DurableDir: "d", EphemeralDir: "e"})
	if err == nil {
		t.Fatal("relative paths must fail")
	}
}
