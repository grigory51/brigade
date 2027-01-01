package acpdaemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"connectrpc.com/connect"
	acpsdk "github.com/coder/acp-go-sdk"

	v1 "github.com/grigory51/brigade/backend/gen/go/brigade/v1"
	"github.com/grigory51/brigade/backend/internal/acp"
	"github.com/grigory51/brigade/backend/internal/agent"
	"github.com/grigory51/brigade/backend/internal/store"
)

// В dev-режиме без verifier запуск процесса с переданными секретами запрещён.
type oneShotAudience struct{}

func (d *Daemon) authorizeOneShot(ctx context.Context) error {
	if d.sessionID == "" || ctx.Value(oneShotAudience{}) != d.sessionID {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("authenticated daemon required"))
	}
	return nil
}

func (s *service) CancelOneShot(ctx context.Context, req *connect.Request[v1.DaemonCancelOneShotRequest]) (*connect.Response[v1.Empty], error) {
	if err := s.d.authorizeOneShot(ctx); err != nil {
		return nil, err
	}
	s.d.oneShotMu.Lock()
	defer s.d.oneShotMu.Unlock()
	cancel := s.d.oneShotCancels[req.Msg.RunId]
	if cancel == nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("one-shot run not active"))
	}
	cancel()
	return connect.NewResponse(&v1.Empty{}), nil
}

func (s *service) RunOneShot(ctx context.Context, req *connect.Request[v1.DaemonOneShotRequest]) (resp *connect.Response[v1.DaemonOneShotResponse], err error) {
	if err := s.d.authorizeOneShot(ctx); err != nil {
		return nil, err
	}
	m := req.Msg
	if m.AdapterCommand == "" || (!m.ModelsOnly && strings.TrimSpace(m.Prompt) == "") {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("adapter and prompt required"))
	}
	codex := filepath.Base(m.AdapterCommand) == agent.Codex.CommandFor(store.SessionKindACP) || m.CodexApiKey != "" || len(m.CodexAuthJson) != 0
	if (codex && m.OauthToken != "") || (m.CodexApiKey != "" && len(m.CodexAuthJson) != 0) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("conflicting agent credentials"))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Короткий путь нужен для Unix-сокетов Codex, в том числе при длинном TMPDIR демона.
	dir, err := os.MkdirTemp("/tmp", "b-")
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	defer func() {
		if cleanupErr := os.RemoveAll(dir); cleanupErr != nil {
			failure := &v1.DaemonOneShotResponse{DiscardRuntime: true, Failure: "one-shot cleanup failed"}
			if resp != nil {
				failure.RotatedCodexAuthJson = resp.Msg.RotatedCodexAuthJson
			}
			resp, err = connect.NewResponse(failure), nil
		}
	}()

	cwd := filepath.Join(dir, "w")
	codexHome := filepath.Join(dir, "c")
	tmp := filepath.Join(dir, "t")
	env := []string{"PATH=" + os.Getenv("PATH"), "PWD=" + cwd, "CLAUDE_CODE_TMPDIR=" + tmp}
	for name, path := range map[string]string{
		"CWD": cwd, "HOME": filepath.Join(dir, "h"), "CODEX_HOME": codexHome,
		"TMPDIR": tmp, "CLAUDE_CONFIG_DIR": filepath.Join(dir, "claude"),
		"XDG_CONFIG_HOME": filepath.Join(dir, "config"), "XDG_DATA_HOME": filepath.Join(dir, "data"),
		"XDG_CACHE_HOME": filepath.Join(dir, "cache"), "XDG_STATE_HOME": filepath.Join(dir, "state"),
		"XDG_RUNTIME_DIR": filepath.Join(dir, "run"),
	} {
		if err := os.Mkdir(path, 0o700); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		env = append(env, name+"="+path)
	}
	var authRoot *os.Root
	if codex {
		config := map[string]any{"features": map[string]bool{"use_linux_sandbox_bwrap": false}}
		if m.SystemPrompt != "" {
			config["developer_instructions"] = m.SystemPrompt
		}
		data, err := json.Marshal(config)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		env = append(env, "CODEX_CONFIG="+string(data))
		if m.CodexApiKey != "" {
			env = append(env, "CODEX_API_KEY="+m.CodexApiKey, "OPENAI_API_KEY="+m.CodexApiKey)
		} else if len(m.CodexAuthJson) != 0 {
			// Удерживаем исходный каталог: адаптер может заменить файл при ротации.
			authRoot, err = os.OpenRoot(codexHome)
			if err != nil {
				return nil, connect.NewError(connect.CodeInternal, err)
			}
			defer authRoot.Close()
			if err := authRoot.WriteFile("auth.json", m.CodexAuthJson, 0o600); err != nil {
				return nil, connect.NewError(connect.CodeInternal, errors.New("cannot prepare Codex credential"))
			}
		}
	}

	opts := acp.Options{
		OneShot: true, AdapterCommand: m.AdapterCommand, Cwd: cwd,
		SystemPrompt: m.SystemPrompt, OAuthToken: m.OauthToken, ExtraEnv: env,
	}
	result, runErr := s.d.runOneShot(ctx, opts, m, codex)
	if authRoot != nil {
		info, err := authRoot.Lstat("auth.json")
		if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
			return nil, connect.NewError(connect.CodeInternal, errors.New("invalid Codex credential file"))
		}
		data, err := authRoot.ReadFile("auth.json")
		if err != nil || !json.Valid(data) {
			return nil, connect.NewError(connect.CodeInternal, errors.New("cannot read Codex credential"))
		}
		if !bytes.Equal(data, m.CodexAuthJson) {
			if runErr != nil {
				// runOneShot возвращает только фиксированные сообщения без вывода адаптера.
				result = &v1.DaemonOneShotResponse{Failure: runErr.Message()}
			}
			result.RotatedCodexAuthJson = data
			return connect.NewResponse(result), nil
		}
	}
	if runErr != nil {
		return nil, runErr
	}
	return connect.NewResponse(result), nil
}

// Завершаем процесс до чтения auth.json: адаптер может обновить его при выходе.
func (d *Daemon) runOneShot(ctx context.Context, opts acp.Options, req *v1.DaemonOneShotRequest, codex bool) (result *v1.DaemonOneShotResponse, failure *connect.Error) {
	if req.RunId != "" {
		d.oneShotMu.Lock()
		if d.oneShotCancels[req.RunId] != nil {
			d.oneShotMu.Unlock()
			return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("one-shot run already active"))
		}
		if d.oneShotCancels == nil {
			d.oneShotCancels = make(map[string]context.CancelFunc)
		}
		// Отдельный контекст оставляет RPC доступным для возврата ротированного auth.json.
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		d.oneShotCancels[req.RunId] = cancel
		d.oneShotMu.Unlock()
		defer cancel()
	}
	defer func() {
		if req.RunId != "" {
			d.oneShotMu.Lock()
			delete(d.oneShotCancels, req.RunId)
			d.oneShotMu.Unlock()
		}
		switch ctx.Err() {
		case context.Canceled:
			result, failure = nil, connect.NewError(connect.CodeCanceled, context.Canceled)
		case context.DeadlineExceeded:
			result, failure = nil, connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
		}
	}()
	client, err := acp.New(ctx, opts)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("cannot start one-shot adapter"))
	}
	defer client.Close()
	if req.ModelsOnly {
		options, err := json.Marshal(client.ConfigOptions())
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("cannot encode config options"))
		}
		return &v1.DaemonOneShotResponse{ConfigOptionsJson: options}, nil
	}
	if codex {
		if _, err := client.SetConfigOption(ctx, "mode", "read-only"); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("cannot enable read-only mode"))
		}
	}
	if req.ModelId != "" {
		var modelID string
		for _, option := range client.ConfigOptions() {
			if opt := option.Select; opt != nil && opt.Category != nil && *opt.Category == "model" {
				modelID = string(opt.Id)
				break
			}
		}
		if modelID == "" || modelID == "mode" {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("model selection unsupported"))
		}
		if _, err := client.SetConfigOption(ctx, modelID, req.ModelId); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("cannot select model"))
		}
	}
	mode := configOptionValue(client.ConfigOptions(), "mode")
	if acp.ConfigValueAutoApproves("mode", mode) || (codex && mode != "read-only") {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("unsafe agent mode"))
	}
	text, stop, err := client.PromptText(ctx, req.Prompt)
	if err != nil || stop != string(acpsdk.StopReasonEndTurn) {
		return nil, connect.NewError(connect.CodeInternal, errors.New("one-shot prompt failed"))
	}
	if text == "" {
		return nil, connect.NewError(connect.CodeInternal, errors.New("empty one-shot response"))
	}
	return &v1.DaemonOneShotResponse{Text: text}, nil
}
