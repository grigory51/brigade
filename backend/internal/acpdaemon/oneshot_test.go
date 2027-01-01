package acpdaemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	acpsdk "github.com/coder/acp-go-sdk"

	v1 "github.com/grigory51/brigade/backend/gen/go/brigade/v1"
	"github.com/grigory51/brigade/backend/gen/go/brigade/v1/brigadev1connect"
	"github.com/grigory51/brigade/backend/internal/acp"
	"github.com/grigory51/brigade/backend/internal/agentauth"
)

func oneShotAdapter(t testing.TB) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "fake-adapter")
	script := "#!/bin/sh\nexport TEST_ADAPTER_DIR=\"${0%/*}\"\nexec '" + strings.ReplaceAll(exe, "'", "'\\''") + "' -test.run='^TestOneShotAdapterHelper$'\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// Отдельный процесс проверяет фактическое окружение и протокол на stdio.
func TestOneShotAdapterHelper(t *testing.T) {
	observer := os.Getenv("TEST_ADAPTER_DIR")
	if observer == "" {
		return
	}
	check := func(ok bool) {
		if !ok {
			os.Exit(2)
		}
	}
	cwd := os.Getenv("CWD")
	root := filepath.Dir(cwd)
	actual, err := os.Stat(".")
	check(err == nil)
	expected, err := os.Stat(cwd)
	check(err == nil && os.SameFile(actual, expected) && len(root) < 32)
	check(os.Getenv("HOME") != cwd)
	for _, key := range []string{"HOME", "CWD", "CODEX_HOME", "TMPDIR", "CLAUDE_CONFIG_DIR", "CLAUDE_CODE_TMPDIR", "XDG_DATA_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR"} {
		path := os.Getenv(key)
		info, err := os.Stat(path)
		check(filepath.Dir(path) == root && err == nil && info.IsDir() && info.Mode().Perm() == 0o700)
	}
	check(os.Getenv("SSH_AUTH_SOCK") == "" && os.Getenv("BRIGADE_SESSION_TOKEN") == "")
	authPath := filepath.Join(os.Getenv("CODEX_HOME"), "auth.json")
	auth, authErr := os.ReadFile(authPath)
	key := os.Getenv("CODEX_API_KEY")
	codex := authErr == nil || key != ""
	if codex {
		check(os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "" && os.Getenv("OPENAI_API_KEY") == key)
		if key != "" {
			check(key == "fake-key" && os.IsNotExist(authErr))
		} else {
			info, err := os.Stat(authPath)
			check(err == nil && info.Mode().Perm() == 0o600 && string(auth) == `{"token":"initial"}`)
		}
		var config struct {
			Instructions string          `json:"developer_instructions"`
			Features     map[string]bool `json:"features"`
		}
		check(json.Unmarshal([]byte(os.Getenv("CODEX_CONFIG")), &config) == nil)
		bwrap, ok := config.Features["use_linux_sandbox_bwrap"]
		check(config.Instructions == "system" && ok && !bwrap)
	} else {
		check(os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "fake-oauth" && os.Getenv("CODEX_CONFIG") == "")
	}

	scanner := bufio.NewScanner(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	mode, model := "default", "base"
	options := func() []map[string]any {
		return []map[string]any{
			{"id": "mode", "type": "select", "name": "Mode", "currentValue": mode, "options": []any{map[string]string{"value": "agent-full-access", "name": "Full"}}},
			{"id": "engine", "type": "select", "name": "Model", "category": "model", "currentValue": model, "options": []any{map[string]string{"value": "chosen", "name": "Chosen"}}},
		}
	}
	for scanner.Scan() {
		var req struct {
			ID     json.RawMessage
			Method string
			Params struct {
				Cwd, ConfigID, Value string
				McpServers           []any
				ClientCapabilities   struct {
					Fs struct{ ReadTextFile, WriteTextFile bool }
				}
				Prompt []struct{ Text string }
				Meta   struct {
					SystemPrompt struct{ Append string }
				} `json:"_meta"`
			}
		}
		check(json.Unmarshal(scanner.Bytes(), &req) == nil)
		response := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		switch req.Method {
		case "initialize":
			fs := req.Params.ClientCapabilities.Fs
			check(!fs.ReadTextFile && !fs.WriteTextFile)
			response["result"] = map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]bool{"loadSession": true}}
		case "session/new":
			check(req.Params.Cwd == cwd && len(req.Params.McpServers) == 0 && req.Params.Meta.SystemPrompt.Append == "system")
			check(os.WriteFile(filepath.Join(observer, "root"), []byte(root), 0o600) == nil)
			response["result"] = map[string]any{"sessionId": "native", "configOptions": options()}
		case "session/set_config_option":
			switch req.Params.ConfigID {
			case "mode":
				check(codex && req.Params.Value == "read-only")
				mode = req.Params.Value
			case "engine":
				check(!codex || mode == "read-only")
				model = req.Params.Value
				if model == "unsafe" {
					mode = "agent-full-access"
				}
			default:
				os.Exit(2)
			}
			response["result"] = map[string]any{"configOptions": options()}
		case "session/prompt":
			check(model == "chosen" && (!codex || mode == "read-only"))
			text := req.Params.Prompt[0].Text
			switch text {
			case "block":
				if len(auth) > 0 {
					check(os.WriteFile(authPath, []byte(`{"token":"rotated"}`), 0o600) == nil)
				}
				check(os.WriteFile(filepath.Join(observer, "blocked"), nil, 0o600) == nil)
				time.Sleep(time.Minute)
				os.Exit(2)
			case "fail":
				response["error"] = map[string]any{"code": -32603, "message": "fake-oauth"}
			default:
				check(out.Encode(map[string]any{
					"jsonrpc": "2.0", "id": 99, "method": "session/request_permission",
					"params": map[string]any{
						"sessionId": "native", "toolCall": map[string]string{"toolCallId": "call", "title": "mcp__brigade__render_ui"},
						"options": []any{map[string]string{"optionId": "yes", "name": "Allow", "kind": "allow_once"}},
					},
				}) == nil)
				var permission struct {
					Result struct{ Outcome struct{ Outcome string } }
				}
				check(scanner.Scan() && json.Unmarshal(scanner.Bytes(), &permission) == nil && permission.Result.Outcome.Outcome == "cancelled")
				for _, part := range []string{"reply:", text} {
					check(out.Encode(map[string]any{
						"jsonrpc": "2.0", "method": "session/update",
						"params": map[string]any{"sessionId": "native", "update": map[string]any{
							"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": part},
						}},
					}) == nil)
				}
				response["result"] = map[string]any{"stopReason": "end_turn"}
			}
		default:
			os.Exit(2)
		}
		check(out.Encode(response) == nil)
	}
	if len(auth) > 0 && model == "chosen" {
		check(os.WriteFile(authPath, []byte(`{"token":"rotated"}`), 0o600) == nil)
	}
	os.Exit(0)
}

func TestRunOneShotAuthorization(t *testing.T) {
	signer := agentauth.NewSigner("test")
	verifier, err := agentauth.NewVerifier(signer.PublicKeyB64())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, audience string
		verifier       *agentauth.Verifier
		want           connect.Code
	}{
		{"dev", "session", nil, connect.CodeUnauthenticated},
		{"missing token", "", verifier, connect.CodeUnauthenticated},
		{"wrong audience", "other", verifier, connect.CodeUnauthenticated},
		{"authorized", "session", verifier, connect.CodeInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &service{d: &Daemon{sessionID: "session"}}
			auth := tokenInterceptor{sessionID: svc.d.sessionID, verifier: tc.verifier}
			_, handler := brigadev1connect.NewAgentDaemonServiceHandler(svc, connect.WithInterceptors(auth))
			server := httptest.NewServer(handler)
			defer server.Close()
			rpc := brigadev1connect.NewAgentDaemonServiceClient(server.Client(), server.URL)
			req := connect.NewRequest(&v1.DaemonOneShotRequest{})
			if tc.audience != "" {
				token, err := signer.Token(tc.audience)
				if err != nil {
					t.Fatal(err)
				}
				req.Header().Set("Authorization", "Bearer "+token)
			}
			if _, err := rpc.RunOneShot(t.Context(), req); connect.CodeOf(err) != tc.want {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			cancelReq := connect.NewRequest(&v1.DaemonCancelOneShotRequest{RunId: "unknown"})
			cancelReq.Header().Set("Authorization", req.Header().Get("Authorization"))
			want := connect.CodeUnauthenticated
			if tc.name == "authorized" {
				want = connect.CodeNotFound
			}
			if _, err := rpc.CancelOneShot(t.Context(), cancelReq); connect.CodeOf(err) != want {
				t.Fatalf("CancelOneShot: got %v, want %v", err, want)
			}
		})
	}
}

func oneShotRoot(t *testing.T, adapter string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(filepath.Dir(adapter), "root"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func checkOneShotCleanup(t *testing.T, adapter string) {
	t.Helper()
	if _, err := os.Stat(oneShotRoot(t, adapter)); !os.IsNotExist(err) {
		t.Fatalf("temporary directory was not removed: %v", err)
	}
}

func waitOneShotBlocked(t *testing.T, ctx context.Context, adapter string, done <-chan error) {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := os.Stat(filepath.Join(filepath.Dir(adapter), "blocked")); err == nil {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("adapter stopped early: %v", err)
		case <-ctx.Done():
			t.Fatal("adapter did not start")
		case <-tick.C:
		}
	}
}

func TestCancelOneShot(t *testing.T) {
	for _, rotate := range []bool{false, true} {
		t.Run(map[bool]string{false: "unchanged", true: "rotated"}[rotate], func(t *testing.T) {
			d := &Daemon{sessionID: "session"}
			svc := &service{d: d}
			ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), oneShotAudience{}, d.sessionID), 10*time.Second)
			defer cancel()
			req := &v1.DaemonOneShotRequest{
				RunId: "run", AdapterCommand: oneShotAdapter(t), SystemPrompt: "system", ModelId: "chosen", Prompt: "block",
			}
			if rotate {
				req.CodexAuthJson = []byte(`{"token":"initial"}`)
			} else {
				req.OauthToken = "fake-oauth"
			}
			stop := func(id string) error {
				_, err := (&service{d: d}).CancelOneShot(ctx, connect.NewRequest(&v1.DaemonCancelOneShotRequest{RunId: id}))
				return err
			}
			if err := stop(req.RunId); connect.CodeOf(err) != connect.CodeNotFound {
				t.Fatalf("before start: %v", err)
			}
			var resp *connect.Response[v1.DaemonOneShotResponse]
			done := make(chan error, 1)
			go func() {
				var err error
				resp, err = svc.RunOneShot(ctx, connect.NewRequest(req))
				done <- err
			}()
			waitOneShotBlocked(t, ctx, req.AdapterCommand, done)
			if err := stop("other"); connect.CodeOf(err) != connect.CodeNotFound {
				t.Fatalf("unrelated run: %v", err)
			}
			duplicate := &v1.DaemonOneShotRequest{RunId: req.RunId, AdapterCommand: req.AdapterCommand, ModelsOnly: true}
			if _, err := svc.RunOneShot(ctx, connect.NewRequest(duplicate)); connect.CodeOf(err) != connect.CodeAlreadyExists {
				t.Fatalf("duplicate run: %v", err)
			}
			if err := stop(req.RunId); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if rotate {
					if err != nil || resp == nil || resp.Msg.Failure != context.Canceled.Error() || resp.Msg.DiscardRuntime ||
						string(resp.Msg.RotatedCodexAuthJson) != `{"token":"rotated"}` {
						t.Fatalf("expected cancellation with rotated credential, RPC error: %v", err)
					}
				} else if connect.CodeOf(err) != connect.CodeCanceled {
					t.Fatalf("expected cancellation without rotation: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("CancelOneShot did not stop the adapter")
			}
			checkOneShotCleanup(t, req.AdapterCommand)
			if err := stop(req.RunId); connect.CodeOf(err) != connect.CodeNotFound || ctx.Err() != nil {
				t.Fatalf("after completion: %v, RPC context: %v", err, ctx.Err())
			}
		})
	}
}

func TestRunOneShotIsolationAndCancellation(t *testing.T) {
	for _, key := range []string{"SSH_AUTH_SOCK", "BRIGADE_SESSION_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN", "CODEX_API_KEY", "OPENAI_API_KEY", "CODEX_CONFIG"} {
		t.Setenv(key, "daemon")
	}
	d, err := New("session", "", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	original := &acp.Client{}
	d.client = original
	svc := &service{d: d}
	ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), oneShotAudience{}, d.sessionID), 15*time.Second)
	defer cancel()
	blockCtx, abort := context.WithCancel(ctx)
	defer abort()
	blocked := oneShotAdapter(t)
	done := make(chan error, 1)
	go func() {
		_, err := svc.RunOneShot(blockCtx, connect.NewRequest(&v1.DaemonOneShotRequest{
			AdapterCommand: blocked, OauthToken: "fake-oauth", Prompt: "block", ModelId: "chosen", SystemPrompt: "system",
		}))
		done <- err
	}()
	waitOneShotBlocked(t, ctx, blocked, done)

	second := oneShotAdapter(t)
	resp, err := svc.RunOneShot(ctx, connect.NewRequest(&v1.DaemonOneShotRequest{
		AdapterCommand: second, CodexAuthJson: []byte(`{"token":"initial"}`), Prompt: "second", ModelId: "chosen", SystemPrompt: "system",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Msg.Text != "reply:second" || string(resp.Msg.RotatedCodexAuthJson) != `{"token":"rotated"}` {
		t.Fatal("missing reply or credential rotation")
	}
	checkOneShotCleanup(t, second)
	if _, err := os.Stat(oneShotRoot(t, blocked)); err != nil {
		t.Fatalf("second request affected blocked adapter: %v", err)
	}
	abort()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked adapter did not stop on cancellation")
	}
	checkOneShotCleanup(t, blocked)
	if d.client != original || d.log.LastSeq() != 0 || len(d.perms.pendingList()) != 0 {
		t.Fatal("one-shot changed durable state")
	}
}

func TestRunOneShotModelsAndErrors(t *testing.T) {
	svc := &service{d: &Daemon{sessionID: "session"}}
	for _, tc := range []struct {
		name string
		msg  *v1.DaemonOneShotRequest
	}{
		{"models", &v1.DaemonOneShotRequest{ModelsOnly: true, CodexAuthJson: []byte(`{"token":"initial"}`)}},
		{"api-key", &v1.DaemonOneShotRequest{CodexApiKey: "fake-key", Prompt: "ok", ModelId: "chosen"}},
		{"unsafe", &v1.DaemonOneShotRequest{CodexApiKey: "fake-key", Prompt: "no", ModelId: "unsafe"}},
		{"failure", &v1.DaemonOneShotRequest{OauthToken: "fake-oauth", Prompt: "fail", ModelId: "chosen"}},
		{"failure with rotation", &v1.DaemonOneShotRequest{RunId: "fail", CodexAuthJson: []byte(`{"token":"initial"}`), Prompt: "fail", ModelId: "chosen"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), oneShotAudience{}, svc.d.sessionID), 15*time.Second)
			defer cancel()
			tc.msg.AdapterCommand = oneShotAdapter(t)
			tc.msg.SystemPrompt = "system"
			resp, err := svc.RunOneShot(ctx, connect.NewRequest(tc.msg))
			checkOneShotCleanup(t, tc.msg.AdapterCommand)
			if tc.name == "unsafe" {
				if connect.CodeOf(err) != connect.CodeFailedPrecondition {
					t.Fatal("expected rejection after model reset read-only mode")
				}
				return
			}
			if tc.name == "failure" {
				if connect.CodeOf(err) != connect.CodeInternal || strings.Contains(err.Error(), "fake-oauth") {
					t.Fatal("expected sanitized prompt failure")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "failure with rotation" {
				if resp.Msg.Failure != "one-shot prompt failed" || string(resp.Msg.RotatedCodexAuthJson) != `{"token":"rotated"}` || resp.Msg.DiscardRuntime {
					t.Fatal("expected sanitized failure and rotated credential")
				}
				return
			}
			if len(resp.Msg.RotatedCodexAuthJson) != 0 {
				t.Fatal("unexpected credential rotation")
			}
			if tc.msg.ModelsOnly {
				var options []acpsdk.SessionConfigOption
				if json.Unmarshal(resp.Msg.ConfigOptionsJson, &options) != nil || configOptionValue(options, "engine") != "base" || resp.Msg.Text != "" {
					t.Fatal("expected config options without prompt")
				}
			} else if resp.Msg.Text != "reply:ok" {
				t.Fatal("missing API key response")
			}
		})
	}
}
