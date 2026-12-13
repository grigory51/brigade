package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/grigory51/brigade/backend/internal/acp"
	"github.com/grigory51/brigade/backend/internal/coding/goals"
	"github.com/grigory51/brigade/backend/internal/plugin"
	"github.com/grigory51/brigade/backend/internal/store"
)

func TestCoderGoalAgentsShareSessionNotWorktree(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	r := newTestRegistry(t)
	workspace := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=Coder", "-c", "user.email=coder@example.test", "commit", "-qm", "root", "--allow-empty"}} {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = workspace
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %v: %s", err, out)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	adapter := filepath.Join(t.TempDir(), "adapter")
	script := "#!/bin/sh\nexec '" + strings.ReplaceAll(exe, "'", "'\\''") + "' -test.run='^TestExperienceAdapterHelper$'\n"
	if err := os.WriteFile(adapter, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BRIGADE_TEST_EXPERIENCE_ADAPTER", "1")
	t.Setenv("BRIGADE_TEST_GOAL_ADAPTER", "1")
	owner := "u1"
	sess := store.Session{ID: "goals", UserID: owner, Kind: store.SessionKindACP, Mode: store.SessionModeLocal,
		Status: store.SessionStatusRunning, AgentType: "claude-code", AgentSessionID: "parent", Cwd: workspace, CreatedAt: time.Now(),
		ExperienceID: "coder", ExperienceVersion: "1.0.0", ExperienceOwnerID: &owner}
	if err := r.store.CreateSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	parent, err := acp.New(ctx, acp.Options{BrigadeSessionID: sess.ID, Cwd: workspace, AdapterCommand: adapter, ResumeSessionID: sess.AgentSessionID, StrictResume: true})
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	runtime, err := plugin.NewRuntime(acpsdk.McpServer{Stdio: &acpsdk.McpServerStdio{Command: adapter}}, workspace, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	r.live[sess.ID] = &live{owner: owner, kind: sess.Kind, mode: sess.Mode, client: parent, plugin: runtime}
	ref := &plugin.Reference{ID: sess.ExperienceID, Version: sess.ExperienceVersion}
	for _, bad := range []*plugin.Reference{nil, {ID: "cad", Version: ref.Version}, {ID: ref.ID, Version: "old"}} {
		if _, err := r.PluginMCP(ctx, sess.ID, owner, plugin.GoalsMethod, nil, bad); !errors.Is(err, ErrPluginSelectionChanged) {
			t.Fatalf("selection %v: %v", bad, err)
		}
	}
	if _, err := r.PluginMCP(ctx, sess.ID, "other", plugin.GoalsMethod, nil, ref); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("foreign owner: %v", err)
	}
	type goalView struct{ ID, Status, Worktree, Error string }
	request := func(req goals.Request) goalView {
		t.Helper()
		params, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		data, err := r.PluginMCP(ctx, sess.ID, owner, plugin.GoalsMethod, params, ref)
		if err != nil {
			t.Fatal(err)
		}
		var result struct {
			Selected string
			Goals    []goalView
		}
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		for _, g := range result.Goals {
			if g.ID == result.Selected {
				if g.Error != "" {
					t.Fatal(g.Error)
				}
				return g
			}
		}
		t.Fatalf("no selection: %s", data)
		return goalView{}
	}
	tasks := []string{"first-task", "second-task"}
	children := make([]goalView, len(tasks))
	for i, task := range tasks {
		children[i] = request(goals.Request{Action: "create", Text: task})
	}
	for i, task := range tasks {
		for {
			g := request(goals.Request{Action: "list", ID: children[i].ID})
			if g.Worktree != "" {
				raw, err := os.ReadFile(filepath.Join(workspace, g.Worktree, "received.json"))
				if err == nil && json.Valid(raw) {
					if g.Status != "running" || !strings.Contains(string(raw), task) || strings.Contains(string(raw), tasks[1-i]) {
						t.Fatalf("goal %v received %s", g, raw)
					}
					children[i] = g
					break
				}
			}
			if ctx.Err() != nil {
				t.Fatal(ctx.Err())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if children[0].Worktree == children[1].Worktree {
		t.Fatal("shared checkout")
	}
	if _, err := os.Stat(filepath.Join(workspace, "received.json")); !os.IsNotExist(err) {
		t.Fatal("main checkout modified")
	}
	if _, err := parent.Prompt(ctx, "normal chat", nil); err != nil {
		t.Fatal(err)
	}
	for _, g := range children {
		if err := os.WriteFile(filepath.Join(workspace, g.Worktree, "proceed"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, g := range children {
		for request(goals.Request{Action: "list", ID: g.ID}).Status != "review" {
			if ctx.Err() != nil {
				t.Fatal(ctx.Err())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if len(r.live) != 1 || parent.SessionID() != sess.AgentSessionID {
		t.Fatal("parent session replaced")
	}
}
