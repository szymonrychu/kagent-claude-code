package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

type target struct{}

func (target) URL(event string) string { return "http://127.0.0.1:9/hooks/" + event }
func (target) Token() string           { return "tok" }

func TestRenderHooksPermissionsAndEnv(t *testing.T) {
	raw, err := Render(target{})
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	hooks := doc["hooks"].(map[string]any)
	wantTimeout := map[string]float64{
		"SessionStart": 30, "UserPromptSubmit": 30, "PreToolUse": 86400,
		"PostToolUse": 30, "PostToolUseFailure": 30, "Stop": 30,
	}
	if len(hooks) != len(wantTimeout) {
		t.Fatalf("hooks = %v", hooks)
	}
	for event, timeout := range wantTimeout {
		groups := hooks[event].([]any)
		hook := groups[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)
		if hook["type"] != "http" || hook["url"] != "http://127.0.0.1:9/hooks/"+event || hook["timeout"] != timeout {
			t.Errorf("%s hook = %v", event, hook)
		}
		if hook["headers"].(map[string]any)["Authorization"] != "Bearer tok" {
			t.Errorf("%s headers = %v", event, hook["headers"])
		}
	}
	if doc["permissions"].(map[string]any)["defaultMode"] != "bypassPermissions" {
		t.Errorf("permissions = %v", doc["permissions"])
	}
	if doc["skipDangerousModePermissionPrompt"] != true || doc["feedbackSurveyRate"] != 0.0 {
		t.Errorf("flags = %v", doc)
	}
	if doc["env"].(map[string]any)["CLAUDE_CODE_DISABLE_FEEDBACK_SURVEY"] != "1" {
		t.Errorf("env = %v", doc["env"])
	}
}

func TestWriteIsPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := Write(path, target{}); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("stat %v %v", st, err)
	}
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestSeedClaudeJSONCreatesFile(t *testing.T) {
	cfg, work := t.TempDir(), t.TempDir()
	if err := SeedClaudeJSON(cfg, work); err != nil {
		t.Fatal(err)
	}
	doc := readJSON(t, filepath.Join(cfg, ".claude.json"))
	if doc["hasCompletedOnboarding"] != true || doc["autoUpdates"] != false || doc["bypassPermissionsModeAccepted"] != true {
		t.Fatalf("doc = %v", doc)
	}
	real, _ := filepath.EvalSymlinks(work)
	for _, key := range []string{work, real} {
		proj, ok := doc["projects"].(map[string]any)[key].(map[string]any)
		if !ok || proj["hasTrustDialogAccepted"] != true {
			t.Errorf("project %s not trusted: %v", key, doc["projects"])
		}
	}
}

func TestSeedClaudeJSONKeepsUnknownKeys(t *testing.T) {
	cfg, work := t.TempDir(), t.TempDir()
	existing := `{"userID":"abc","autoUpdates":true,"projects":{"/other":{"allowedTools":["x"]},"` + work + `":{"history":[1],"hasTrustDialogAccepted":false}}}`
	if err := os.WriteFile(filepath.Join(cfg, ".claude.json"), []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SeedClaudeJSON(cfg, work); err != nil {
		t.Fatal(err)
	}
	doc := readJSON(t, filepath.Join(cfg, ".claude.json"))
	if doc["userID"] != "abc" || doc["autoUpdates"] != false || doc["hasCompletedOnboarding"] != true {
		t.Fatalf("doc = %v", doc)
	}
	projects := doc["projects"].(map[string]any)
	if projects["/other"].(map[string]any)["allowedTools"] == nil {
		t.Fatal("other project dropped")
	}
	mine := projects[work].(map[string]any)
	if mine["history"] == nil || mine["hasTrustDialogAccepted"] != true {
		t.Fatalf("project = %v", mine)
	}
}

func TestSeedClaudeJSONRejectsCorruptFile(t *testing.T) {
	cfg := t.TempDir()
	if err := os.WriteFile(filepath.Join(cfg, ".claude.json"), []byte("[1]"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SeedClaudeJSON(cfg, t.TempDir()); err == nil {
		t.Fatal("expected an error for a non-object file")
	}
}
