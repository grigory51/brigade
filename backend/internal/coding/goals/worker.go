package goals

import (
	"context"
	"fmt"
	"strings"
	"sync"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/grigory51/brigade/backend/internal/acp"
)

// worker owns one child ACP session for a goal worktree.
type worker struct {
	parent *acp.Client
	cwd    string
	id     string

	mu      sync.Mutex
	client  *acp.Client
	stopped bool
}

func newWorker(parent *acp.Client, cwd, id string) *worker {
	return &worker{parent: parent, cwd: cwd, id: id}
}

// Run sends one turn to the child session. The child is created on the first turn and
// retained for subsequent turns until an error, cancellation, or Close.
func (w *worker) Run(ctx context.Context, prompt string, sink acp.EventSink, resolve acp.PermissionResolver) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return fmt.Errorf("goal worker: closed")
	}

	if w.client == nil {
		client, err := acp.New(ctx, workerOptions(w.parent.ResumeOptions(), w.cwd, w.id))
		if err != nil {
			return fmt.Errorf("goal worker: start child ACP client: %w", err)
		}
		if err := copyConfig(ctx, w.parent, client); err != nil {
			_ = client.Close()
			w.stopped = true
			return err
		}
		w.client = client
	}

	client := w.client
	stopClose := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = client.Cancel(context.Background())
			_ = client.Close()
		case <-stopClose:
		}
	}()

	unbind := client.Bind(sink, resolve)
	stopReason, err := client.Prompt(ctx, prompt, nil)
	unbind()
	close(stopClose)
	if ctx.Err() != nil {
		_ = client.Close()
		w.client = nil
		w.stopped = true
		return ctx.Err()
	}
	if err != nil {
		_ = client.Close()
		w.client = nil
		w.stopped = true
		return err
	}
	if stopReason != string(acpsdk.StopReasonEndTurn) {
		_ = client.Close()
		w.client = nil
		w.stopped = true
		return fmt.Errorf("goal worker: unexpected stop reason %q", stopReason)
	}
	return nil
}

// Close releases the child ACP client. It is safe to call more than once.
func (w *worker) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.client == nil {
		w.stopped = true
		return
	}
	_ = w.client.Close()
	w.client = nil
	w.stopped = true
}

func workerOptions(parent acp.Options, cwd, id string) acp.Options {
	parent.BrigadeSessionID = id
	parent.Cwd = cwd
	parent.ResumeSessionID = ""
	parent.StrictResume = false
	parent.ExtraEnv = authEnv(parent.ExtraEnv)
	parent.McpServers = nil
	parent.PluginDirs = nil
	parent.SystemPrompt = ""
	parent.DefaultFullAccess = false
	return parent
}

func authEnv(env []string) []string {
	var auth []string
	for _, item := range env {
		name, _, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		switch name {
		case "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY", "CODEX_API_KEY", "OPENAI_API_KEY", "CODEX_HOME":
			auth = append(auth, item)
		}
	}
	return auth
}

func copyConfig(ctx context.Context, parent, child *acp.Client) error {
	options := parent.ConfigOptions()
	for _, category := range []acpsdk.SessionConfigOptionCategory{"model", "mode"} {
		source := configSelect(options, category)
		if source == nil {
			continue
		}
		target := configSelect(child.ConfigOptions(), category)
		if target != nil && target.CurrentValue == source.CurrentValue {
			continue
		}
		value := string(source.CurrentValue)
		if target == nil || !acp.SelectHasValue(target.Options, value) {
			return fmt.Errorf("goal worker: child does not support parent %s %q", category, value)
		}
		if _, err := child.SetConfigOption(ctx, string(target.Id), value); err != nil {
			return fmt.Errorf("goal worker: set child %s: %w", category, err)
		}
	}
	return nil
}

func configSelect(options []acpsdk.SessionConfigOption, category acpsdk.SessionConfigOptionCategory) *acpsdk.SessionConfigOptionSelect {
	for _, option := range options {
		sel := option.Select
		if sel == nil {
			continue
		}
		if (sel.Category != nil && *sel.Category == category) || (sel.Category == nil && string(sel.Id) == string(category)) {
			return sel
		}
	}
	return nil
}
