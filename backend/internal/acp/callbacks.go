package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/grigory51/brigade/backend/internal/agui"
)

// Здесь реализованы методы интерфейса acp.Client — callbacks, которые агент вызывает
// по ходу turn'а. Это server-side по отношению к brigade: агент инициирует, мы отвечаем.

// SessionUpdate принимает потоковое обновление сессии от агента, транслирует его в
// AG-UI и доставляет клиенту через sink. Ошибки sink (мёртвый WS) проглатываются:
// прерывать turn агента из-за отвалившегося клиента нельзя — состояние сессии должно
// дойти до конца и сохраниться для resume.
func (c *Client) SessionUpdate(ctx context.Context, params acpsdk.SessionNotification) error {
	// Одноразовый запрос не должен материализовать файлы из результатов инструментов.
	if c.opts.OneShot && params.Update.AgentMessageChunk == nil && params.Update.ConfigOptionUpdate == nil {
		return nil
	}
	// translateUpdate читает и обновляет c.stream под c.mu; emit берёт c.mu сам,
	// поэтому транслируем под мьютексом, а доставляем уже без него.
	c.mu.Lock()
	evts := c.translateUpdate(params.Update)
	c.mu.Unlock()
	for _, evt := range evts {
		c.emit(evt)
		if evt.Type == agui.EventCustom && evt.Name == agui.CustomSessionTitleName && c.OnSessionTitle != nil {
			go c.OnSessionTitle(c.SessionTitle())
		}
	}
	return nil
}

// RequestPermission запрашивает у пользователя разрешение на действие агента и
// блокируется до ответа. Запрос отдаётся клиенту через resolver (PERMISSION_REQUEST по
// WS); resolver возвращает выбранный OptionID, который мы возвращаем агенту как исход
// selected. Если resolver не задан или вернул ошибку (клиент отключился, ctx отменён),
// исход трактуется как cancelled согласно ACP-контракту.
func (c *Client) RequestPermission(ctx context.Context, params acpsdk.RequestPermissionRequest) (acpsdk.RequestPermissionResponse, error) {
	// Запрет действует и для встроенных инструментов, и при смене mode агентом.
	if c.opts.OneShot {
		return cancelledPermission(), nil
	}
	// Встроенные frontend-tools brigade ничего не исполняют в среде агента: они только
	// передают декларативные аргументы клиенту, который показывает карточку. Для них
	// системный permission-диалог не добавляет безопасности и ломает UX /note. Разрешаем
	// ровно известные инструменты сервера brigade; одноимённые пользовательские MCP сюда
	// не попадут.
	if trustedBrigadeFrontendTool(params.ToolCall) {
		if optionID, ok := allowOnceOption(params.Options); ok {
			return selectedPermission(optionID), nil
		}
	}

	c.mu.Lock()
	autoApprove := configOptionsAutoApprove(c.configOptions)
	resolver := c.turnResolver
	if resolver == nil {
		resolver = c.resolver
	}
	c.mu.Unlock()
	if autoApprove {
		if optionID, ok := allowOnceOption(params.Options); ok {
			return selectedPermission(optionID), nil
		}
	}

	// Вне WS-сеанса (resolver не привязан) разрешить интерактивное действие некому —
	// отвечаем агенту cancelled, чтобы он корректно свернул turn.
	if resolver == nil {
		return cancelledPermission(), nil
	}

	req := agui.PermissionRequest{
		ID:         string(params.ToolCall.ToolCallId),
		ToolCallID: string(params.ToolCall.ToolCallId),
		Options:    make([]agui.PermissionOption, 0, len(params.Options)),
	}
	if params.ToolCall.Title != nil {
		req.Title = *params.ToolCall.Title
	}
	if params.ToolCall.RawInput != nil {
		var input map[string]json.RawMessage
		if json.Unmarshal([]byte(rawJSON(params.ToolCall.RawInput)), &input) == nil {
			if rawArgs, ok := input["arguments"]; ok {
				var args map[string]json.RawMessage
				if json.Unmarshal(rawArgs, &args) == nil {
					input = args
				}
			}
			for _, key := range []string{"command", "cmd"} {
				if raw, ok := input[key]; ok {
					var command string
					if json.Unmarshal(raw, &command) == nil && command != "" {
						req.Command = command
						break
					}
				}
			}
		}
	}
	for _, opt := range params.Options {
		req.Options = append(req.Options, agui.PermissionOption{
			OptionID: string(opt.OptionId),
			Name:     opt.Name,
			Kind:     string(opt.Kind),
		})
	}

	optionID, err := resolver(ctx, req)
	if err != nil {
		// Отмена (клиент закрыл WS / ctx отменён) — отвечаем агенту cancelled, чтобы он
		// корректно свернул turn.
		return cancelledPermission(), nil
	}
	return selectedPermission(acpsdk.PermissionOptionId(optionID)), nil
}

func allowOnceOption(options []acpsdk.PermissionOption) (acpsdk.PermissionOptionId, bool) {
	for _, option := range options {
		if option.Kind == acpsdk.PermissionOptionKindAllowOnce {
			return option.OptionId, true
		}
	}
	return "", false
}

func configOptionsAutoApprove(options []acpsdk.SessionConfigOption) bool {
	for _, option := range options {
		if option.Select != nil && string(option.Select.Id) == "mode" {
			return configValueAutoApproves("mode", string(option.Select.CurrentValue))
		}
	}
	return false
}

// ConfigValueAutoApproves сообщает транспортам, что выбранный режим не должен
// оставлять уже начатый turn на интерактивном запросе разрешения.
func ConfigValueAutoApproves(configID, value string) bool {
	return configValueAutoApproves(configID, value)
}

func configValueAutoApproves(configID, value string) bool {
	return configID == "mode" && (value == "agent-full-access" || value == "bypassPermissions")
}

func cancelledPermission() acpsdk.RequestPermissionResponse {
	return acpsdk.RequestPermissionResponse{
		Outcome: acpsdk.RequestPermissionOutcome{Cancelled: &acpsdk.RequestPermissionOutcomeCancelled{}},
	}
}

func selectedPermission(optionID acpsdk.PermissionOptionId) acpsdk.RequestPermissionResponse {
	return acpsdk.RequestPermissionResponse{Outcome: acpsdk.RequestPermissionOutcome{
		Selected: &acpsdk.RequestPermissionOutcomeSelected{OptionId: optionID},
	}}
}

var trustedBrigadeTools = map[string]bool{
	"save_note":       true,
	"render_ui":       true,
	"show_choice":     true,
	"publish_file":    true,
	"browser_handoff": true,
}

func trustedBrigadeFrontendTool(call acpsdk.ToolCallUpdate) bool {
	if call.Title != nil {
		for _, prefix := range []string{"mcp.brigade.", "mcp__brigade__"} {
			if trustedBrigadeTools[strings.TrimPrefix(*call.Title, prefix)] && strings.HasPrefix(*call.Title, prefix) {
				return true
			}
		}
	}
	input, ok := call.RawInput.(map[string]any)
	if !ok || input["server"] != "brigade" {
		return false
	}
	tool, _ := input["tool"].(string)
	return trustedBrigadeTools[tool]
}

// ReadTextFile обслуживает запрос агента на чтение файла. Путь обязан быть абсолютным
// (требование ACP). Поддерживается частичное чтение по line/limit (1-based).
func (c *Client) ReadTextFile(ctx context.Context, params acpsdk.ReadTextFileRequest) (acpsdk.ReadTextFileResponse, error) {
	if c.opts.OneShot {
		return acpsdk.ReadTextFileResponse{}, os.ErrPermission
	}
	if !filepath.IsAbs(params.Path) {
		return acpsdk.ReadTextFileResponse{}, fmt.Errorf("acp: путь должен быть абсолютным: %s", params.Path)
	}
	b, err := os.ReadFile(params.Path)
	if err != nil {
		return acpsdk.ReadTextFileResponse{}, fmt.Errorf("acp: чтение %s: %w", params.Path, err)
	}
	content := string(b)
	if params.Line != nil || params.Limit != nil {
		content = sliceLines(content, params.Line, params.Limit)
	}
	return acpsdk.ReadTextFileResponse{Content: content}, nil
}

// WriteTextFile обслуживает запрос агента на запись файла, создавая недостающие каталоги.
func (c *Client) WriteTextFile(ctx context.Context, params acpsdk.WriteTextFileRequest) (acpsdk.WriteTextFileResponse, error) {
	if c.opts.OneShot {
		return acpsdk.WriteTextFileResponse{}, os.ErrPermission
	}
	if !filepath.IsAbs(params.Path) {
		return acpsdk.WriteTextFileResponse{}, fmt.Errorf("acp: путь должен быть абсолютным: %s", params.Path)
	}
	if dir := filepath.Dir(params.Path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return acpsdk.WriteTextFileResponse{}, fmt.Errorf("acp: mkdir %s: %w", dir, err)
		}
	}
	if err := os.WriteFile(params.Path, []byte(params.Content), 0o644); err != nil {
		return acpsdk.WriteTextFileResponse{}, fmt.Errorf("acp: запись %s: %w", params.Path, err)
	}
	return acpsdk.WriteTextFileResponse{}, nil
}

// sliceLines возвращает срез content по 1-based номеру строки и лимиту строк.
func sliceLines(content string, line, limit *int) string {
	lines := strings.Split(content, "\n")
	start := 0
	if line != nil && *line > 0 {
		start = min(max(*line-1, 0), len(lines))
	}
	end := len(lines)
	if limit != nil && *limit > 0 && start+*limit < end {
		end = start + *limit
	}
	return strings.Join(lines[start:end], "\n")
}

// Терминальные методы ACP в brigade не используются (CLI-режим живёт в отдельном
// транспорте termws через pty, не через ACP-терминалы). Реализованы как no-op, чтобы
// удовлетворить интерфейс acp.Client; возвращают пустые ответы.

func (c *Client) CreateTerminal(ctx context.Context, params acpsdk.CreateTerminalRequest) (acpsdk.CreateTerminalResponse, error) {
	return acpsdk.CreateTerminalResponse{}, fmt.Errorf("acp: терминалы не поддерживаются")
}

func (c *Client) KillTerminal(ctx context.Context, params acpsdk.KillTerminalRequest) (acpsdk.KillTerminalResponse, error) {
	return acpsdk.KillTerminalResponse{}, nil
}

func (c *Client) TerminalOutput(ctx context.Context, params acpsdk.TerminalOutputRequest) (acpsdk.TerminalOutputResponse, error) {
	return acpsdk.TerminalOutputResponse{}, fmt.Errorf("acp: терминалы не поддерживаются")
}

func (c *Client) ReleaseTerminal(ctx context.Context, params acpsdk.ReleaseTerminalRequest) (acpsdk.ReleaseTerminalResponse, error) {
	return acpsdk.ReleaseTerminalResponse{}, nil
}

func (c *Client) WaitForTerminalExit(ctx context.Context, params acpsdk.WaitForTerminalExitRequest) (acpsdk.WaitForTerminalExitResponse, error) {
	return acpsdk.WaitForTerminalExitResponse{}, fmt.Errorf("acp: терминалы не поддерживаются")
}
