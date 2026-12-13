package goals

import (
	"reflect"
	"testing"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/grigory51/brigade/backend/internal/acp"
)

func TestWorkerOptionsIsolateChildSession(t *testing.T) {
	parent := acp.Options{
		BrigadeSessionID:  "parent",
		Cwd:               "/parent",
		ResumeSessionID:   "parent-acp-session",
		StrictResume:      true,
		ExtraEnv:          []string{"BRIGADE_SESSION_ID=parent", "CODEX_CONFIG={}", "CODEX_API_KEY=key", "CODEX_HOME=/auth", "OTHER=value"},
		McpServers:        []acpsdk.McpServer{{Stdio: &acpsdk.McpServerStdio{Name: "project"}}},
		PluginDirs:        []string{"/plugin"},
		SystemPrompt:      "project instructions",
		DefaultFullAccess: true,
	}

	got := workerOptions(parent, "/goal", "goal-id")
	if got.BrigadeSessionID != "goal-id" || got.Cwd != "/goal" {
		t.Fatalf("child identity = session %q, cwd %q", got.BrigadeSessionID, got.Cwd)
	}
	if got.ResumeSessionID != "" || got.StrictResume {
		t.Fatalf("child resumes parent: %+v", got)
	}
	if got.DefaultFullAccess || got.SystemPrompt != "" || len(got.McpServers) != 0 || len(got.PluginDirs) != 0 {
		t.Fatalf("child inherited project configuration: %+v", got)
	}
	wantEnv := []string{"CODEX_API_KEY=key", "CODEX_HOME=/auth"}
	if !reflect.DeepEqual(got.ExtraEnv, wantEnv) {
		t.Fatalf("child env = %#v, want %#v", got.ExtraEnv, wantEnv)
	}
}

func TestConfigSelectUsesCategoryAndLegacyID(t *testing.T) {
	modelCategory := acpsdk.SessionConfigOptionCategory("model")
	options := []acpsdk.SessionConfigOption{
		{Select: &acpsdk.SessionConfigOptionSelect{Id: "other", Category: &modelCategory, CurrentValue: "model-a"}},
		{Select: &acpsdk.SessionConfigOptionSelect{Id: "mode", CurrentValue: "read-only"}},
	}

	if got := configSelect(options, "model"); got != options[0].Select {
		t.Fatalf("model = %v", got)
	}
	if got := configSelect(options, "mode"); got != options[1].Select {
		t.Fatalf("mode = %v", got)
	}
	if got := configSelect(options, "other"); got != nil {
		t.Fatalf("option ID overrides explicit category: %v", got)
	}
}
