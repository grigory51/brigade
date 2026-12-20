// Package acpremote — тонкий клиент brigade к durable ACP-демону (internal/acpdaemon),
// реализующий тот же интерфейс, что и локальный acp.Client (transport/agui.Bindable).
//
// brigade больше не владеет ACP-адаптером напрямую: адаптер живёт в демоне (pid1 контейнера
// сессии), а brigade — реплеебл-клиент. Bind открывает server-streaming StreamEvents и льёт
// события в sink; Prompt/Cancel/Status/… — unary RPC. При рестарте brigade объект
// пересоздаётся и переподписывается — turn в демоне не прерывается.
//
// Транспорт — Connect по docker-сети; авторизация — подпись brigade (asymmetric: приватный
// ключ у brigade, публичный — в env демона), токен подписывается на каждый вызов.
package acpremote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"sync"
	"time"

	"connectrpc.com/connect"
	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/google/uuid"

	v1 "github.com/grigory51/brigade/backend/gen/go/brigade/v1"
	"github.com/grigory51/brigade/backend/internal/acp"
	"github.com/grigory51/brigade/backend/internal/agui"
	"github.com/grigory51/brigade/backend/internal/daemonrpc"
)

// Client — brigade-сторона ACP-сессии поверх демона. Реализует transport/agui.Bindable.
type Client struct {
	// Conn — транспорт к демону с подписью вызовов (asymmetric-auth: brigade подписывает
	// приватным ключом, демон проверяет публичным из env).
	daemonrpc.Conn

	mu        sync.Mutex
	sessionID string
	stream    *eventStream
	// recoveryCancel принадлежит отдельному observer, а не UI Bind. Непустое
	// значение также запрещает повторный callback на том же restored-клиенте.
	recoveryCancel context.CancelFunc
	closed         bool
	// pendingPermissions — последний снимок ожиданий durable-демона из Status.
	// GetStatus фронта читает его без второго RPC.
	pendingPermissions [][]byte
	// promptMu сериализует turn'ы, как acp.Client.promptMu: brigade допускает параллельные
	// /run в один тред, а привязка sink нового прогона (onTurnStart) должна происходить
	// строго между turn'ами.
	promptMu sync.Mutex

	// OnTurnEnd (может быть nil) вызывается по завершении каждого Prompt со stopReason и
	// ошибкой; реестр вешает сюда push-уведомление (internal/notify). Summarize идёт отдельным
	// RPC мимо Prompt, поэтому recap-архивации уведомление не шлёт. Ставится до первого Prompt.
	OnTurnEnd      func(stopReason string, err error)
	OnSessionTitle func(title string)
	sessionTitle   string
}

// Каждый Bind получает собственный курсор: одинаковый seq разных подписок
// не означает, что новый sink уже получил свой snapshot.
type eventStream struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	sink   acp.EventSink
	replay bool

	// Поля доставки защищены Client.mu. Канал создаётся только при наличии ожидающего.
	deliveredSeq int64
	snapshot     bool
	updated      chan struct{}
}

// New создаёт клиент к демону по baseURL (http://<host>:<port>). signToken подписывает токен
// на каждый вызов (asymmetric-auth); передаётся реестром (замыкает preview.DaemonToken по id).
func New(baseURL, sessionID string, signToken func() (string, error)) *Client {
	return &Client{
		Conn:      daemonrpc.Dial(baseURL, "acpremote", signToken),
		sessionID: sessionID,
	}
}

// ConfigureOptions — параметры Configure (спавн адаптера в демоне).
type ConfigureOptions struct {
	OAuthToken          string
	ExtraEnv            []string
	AdapterCommand      string
	Cwd                 string
	ResumeSessionID     string
	PluginDirs          []string
	McpServers          []acpsdk.McpServer
	SystemPrompt        string
	CredentialFile      string
	ExperienceMCP       *acpsdk.McpServer
	UntrustedTranscript bool
	Reconfigure         bool
}

// ReserveIdle защищает весь переход runtime/store от новых turn через этот клиент.
// Демон дополнительно резервирует собственный ACP-клиент при Configure.
func (c *Client) ReserveIdle(ctx context.Context) (func(), error) {
	if !c.promptMu.TryLock() {
		return nil, acp.ErrSessionBusy
	}
	status, err := c.RPC.Status(ctx, daemonrpc.Req(c.Sign(), &v1.Empty{}))
	if err != nil {
		c.promptMu.Unlock()
		return nil, err
	}
	if status.Msg.Generating {
		c.promptMu.Unlock()
		return nil, acp.ErrSessionBusy
	}
	return c.promptMu.Unlock, nil
}

// Configure просит демон (пере)поднять адаптер (секреты — здесь, не в env контейнера).
// Возвращает ACP session id (brigade персистит как resume-поле).
func (c *Client) Configure(ctx context.Context, opts ConfigureOptions) (string, error) {
	var mcpJSON []byte
	if len(opts.McpServers) > 0 {
		mcpJSON, _ = json.Marshal(opts.McpServers)
	}
	var experienceJSON []byte
	if opts.ExperienceMCP != nil {
		experienceJSON, _ = json.Marshal(opts.ExperienceMCP)
	}
	resp, err := c.RPC.Configure(ctx, daemonrpc.Req(c.Sign(), &v1.DaemonConfigureRequest{
		OauthToken:          opts.OAuthToken,
		ExtraEnv:            opts.ExtraEnv,
		AdapterCommand:      opts.AdapterCommand,
		Cwd:                 opts.Cwd,
		ResumeSessionId:     opts.ResumeSessionID,
		PluginDirs:          opts.PluginDirs,
		McpServersJson:      mcpJSON,
		SystemPrompt:        opts.SystemPrompt,
		CredentialFile:      opts.CredentialFile,
		ExperienceMcpJson:   experienceJSON,
		UntrustedTranscript: opts.UntrustedTranscript,
		Reconfigure:         opts.Reconfigure,
	}))
	if err != nil {
		if opts.Reconfigure && connect.CodeOf(err) == connect.CodeAborted {
			return "", errors.Join(acp.ErrSessionUnrecoverable, err)
		}
		return "", err
	}
	if opts.ResumeSessionID != "" && resp.Msg.SessionId != opts.ResumeSessionID {
		return "", connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("acpremote: daemon returned session %q instead of %q", resp.Msg.SessionId, opts.ResumeSessionID))
	}
	if opts.Reconfigure && !resp.Msg.Reconfigured {
		return "", connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("acpremote: daemon must support strict reconfigure; reload the agent first"))
	}
	c.mu.Lock()
	c.sessionID = resp.Msg.SessionId
	c.sessionTitle = resp.Msg.SessionTitle
	c.mu.Unlock()
	if resp.Msg.SessionTitle != "" && c.OnSessionTitle != nil {
		c.OnSessionTitle(resp.Msg.SessionTitle)
	}
	return resp.Msg.SessionId, nil
}

// SetSSHKey загружает приватный ключ пользователя в ssh-agent демона. Ключ уходит по
// защищённому каналу RPC и остаётся в памяти демона: на диск среды агента он не пишется.
func (c *Client) SetSSHKey(ctx context.Context, privatePEM string) error {
	_, err := c.RPC.SetSSHKey(ctx, daemonrpc.Req(c.Sign(), &v1.DaemonSetSSHKeyRequest{PrivateKey: privatePEM}))
	return err
}

// SessionID возвращает ACP session id (для persist как agent_session_id).
func (c *Client) SessionID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionID
}

var ErrNotConfigured = errors.New("acpremote: daemon not configured")

func (c *Client) DaemonVersion(ctx context.Context) (string, error) {
	status, err := c.RPC.Status(ctx, daemonrpc.Req(c.Sign(), &v1.Empty{}))
	if err != nil {
		// Старые демоны сообщают отсутствие конфигурации только кодом и текстом.
		// Иные FailedPrecondition не разрешают автоматическое восстановление.
		var rpcErr *connect.Error
		if errors.As(err, &rpcErr) && rpcErr.Code() == connect.CodeFailedPrecondition && rpcErr.Message() == "daemon not configured" {
			return "", errors.Join(ErrNotConfigured, err)
		}
		return "", err
	}
	return status.Msg.Version, nil
}

func (c *Client) SetHooks(onTurnEnd func(string, error), onSessionTitle func(string)) {
	c.mu.Lock()
	c.OnTurnEnd = onTurnEnd
	c.OnSessionTitle = onSessionTitle
	title := c.sessionTitle
	c.mu.Unlock()
	if title != "" && onSessionTitle != nil {
		onSessionTitle(title)
	}
}

// Bind подписывается на поток событий демона и льёт их в sink. from_seq = текущий seq
// демона → живой поток (историю фронт берёт через GetHistory/Messages, как и с acp.Client).
// resolver сейчас не используется: permission-запрос прилетает CUSTOM-событием в потоке
// (демон его журналит), а ответ идёт AcpService.ResolvePermission → демон (Phase 3).
func (c *Client) Bind(sink acp.EventSink, _ acp.PermissionResolver) (unbind func()) {
	_, unbind = c.bind(sink, false)
	return unbind
}

func (c *Client) BindReplay(sink acp.EventSink, _ acp.PermissionResolver) (unbind func()) {
	_, unbind = c.bind(sink, true)
	return unbind
}

// BindReplayWithFinish возвращает барьер конкретной подписки. При ошибке finish
// вызывающий код не должен отправлять RUN_FINISHED.
func (c *Client) BindReplayWithFinish(sink acp.EventSink, _ acp.PermissionResolver) (unbind func(), finish func(context.Context) error) {
	stream, unbind := c.bind(sink, true)
	return unbind, func(ctx context.Context) error { return c.finishStreams(ctx, stream) }
}

func (c *Client) bind(sink acp.EventSink, replay bool) (*eventStream, func()) {
	ctx, cancel := context.WithCancelCause(context.Background())
	sub := &eventStream{ctx: ctx, cancel: cancel, sink: sink, replay: replay}
	c.mu.Lock()
	if c.stream != nil {
		c.stream.cancel(context.Canceled)
	}
	c.stream = sub
	c.mu.Unlock()

	from := int64(0)
	if st, err := c.RPC.Status(ctx, daemonrpc.Req(c.Sign(), &v1.Empty{})); err == nil {
		from = st.Msg.Seq
	}
	if !replay {
		// Обычный Bind запрашивает только журнал строго после from.
		c.mu.Lock()
		sub.deliveredSeq = from
		c.mu.Unlock()
	}
	go c.streamLoop(sub, from)

	return sub, func() {
		c.mu.Lock()
		if c.stream == sub {
			cancel(context.Canceled)
			c.stream = nil
		}
		c.mu.Unlock()
	}
}

func (c *Client) streamLoop(sub *eventStream, from int64) {
	stream, err := c.RPC.StreamEvents(sub.ctx, daemonrpc.Req(c.Sign(), &v1.DaemonStreamEventsRequest{FromSeq: from, ReplayState: sub.replay}))
	if err != nil {
		sub.cancel(err)
		return
	}
	defer stream.Close()
	defer func() { sub.cancel(err) }()
	for stream.Receive() {
		msg := stream.Msg()
		var evt agui.Event
		if err = json.Unmarshal(msg.AguiJson, &evt); err != nil {
			err = fmt.Errorf("acpremote: decode event seq=%d: %w", msg.Seq, err)
			return
		}
		if err = sub.ctx.Err(); err != nil {
			return
		}
		c.updateSessionTitle(evt)
		if evt.Type != agui.EventCustom || evt.Name != agui.CustomTurnCompletedName {
			for _, event := range normalizeDaemonEvent(evt) {
				if err = sub.sink(event); err != nil {
					return
				}
			}
		}
		c.mu.Lock()
		sub.deliveredSeq = msg.Seq
		if evt.Type == agui.EventMessagesSnapshot {
			sub.snapshot = true
		}
		if sub.updated != nil {
			close(sub.updated)
			sub.updated = nil
		}
		c.mu.Unlock()
	}
	if err = stream.Err(); err == nil {
		err = io.EOF
	}
}

// ObserveRecoveredTurn ждёт завершения turn, оставшегося в durable-демоне после
// рестарта Brigade. Подписка независима от Bind, не вызывает OnTurnEnd и живёт
// до одного callback, ошибки, отмены ctx или Close. Вызывается в фоне реестром.
// Нулевое время callback означает, что демон уже idle: точное время неизвестно.
func (c *Client) ObserveRecoveredTurn(ctx context.Context, onReady func(context.Context, time.Time)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.mu.Lock()
	if c.closed || c.recoveryCancel != nil {
		c.mu.Unlock()
		return errors.New("acpremote: recovery observer already started or client closed")
	}
	c.recoveryCancel = cancel
	c.mu.Unlock()

	statusCtx, statusCancel := context.WithTimeout(ctx, 5*time.Second)
	status, err := c.RPC.Status(statusCtx, daemonrpc.Req(c.Sign(), &v1.Empty{}))
	statusCancel()
	if err != nil {
		return fmt.Errorf("acpremote: recovery status: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	lifecycle := status.Header().Get("Brigade-Turn-Events")
	if lifecycle == "idle" || (lifecycle == "" && !status.Msg.Generating) {
		onReady(ctx, time.Time{})
		return nil
	}
	if lifecycle != "active" {
		return errors.New("acpremote: daemon does not support recovered turn completion events; update its runtime")
	}
	cursor := status.Msg.Seq
	stream, err := c.RPC.StreamEvents(ctx, daemonrpc.Req(c.Sign(), &v1.DaemonStreamEventsRequest{FromSeq: cursor}))
	if err != nil {
		return fmt.Errorf("acpremote: observe recovered turn: %w", err)
	}
	defer stream.Close()
	for stream.Receive() {
		frame := stream.Msg()
		if frame.Seq <= cursor {
			continue
		}
		cursor = frame.Seq
		var event struct {
			Type  agui.EventType  `json:"type"`
			Name  string          `json:"name"`
			Value json.RawMessage `json:"value"`
		}
		if err := json.Unmarshal(frame.AguiJson, &event); err != nil {
			return fmt.Errorf("acpremote: decode recovery event: %w", err)
		}
		if event.Type != agui.EventCustom || event.Name != agui.CustomTurnCompletedName {
			continue
		}
		var completion struct {
			CompletedAt string `json:"completedAt"`
		}
		if err := json.Unmarshal(event.Value, &completion); err != nil {
			return fmt.Errorf("acpremote: decode turn completion: %w", err)
		}
		at, err := time.Parse(time.RFC3339Nano, completion.CompletedAt)
		if err != nil {
			return fmt.Errorf("acpremote: decode turn completion time: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		onReady(ctx, at)
		return nil
	}
	if err := stream.Err(); err != nil {
		return fmt.Errorf("acpremote: recovery stream: %w", err)
	}
	return io.ErrUnexpectedEOF
}

func (c *Client) updateSessionTitle(event agui.Event) {
	if event.Type != agui.EventCustom || event.Name != agui.CustomSessionTitleName {
		return
	}
	value, ok := event.Value.(map[string]any)
	if !ok {
		return
	}
	title, _ := value["title"].(string)
	if title == "" {
		return
	}
	c.mu.Lock()
	changed := c.sessionTitle != title
	c.sessionTitle = title
	onTitle := c.OnSessionTitle
	c.mu.Unlock()
	if changed && onTitle != nil {
		onTitle(title)
	}
}

// normalizeDaemonEvent поддерживает durable-демоны до v0.53.0: если ACP-адаптер
// присылал текст без messageId, такой демон журналировал один CONTENT без START/END.
// Канонический AG-UI требует всю тройку и иначе отдаёт пользователю ошибку валидации.
func normalizeDaemonEvent(event agui.Event) []agui.Event {
	if event.Type == agui.EventMessagesSnapshot {
		event.Messages = normalizeDaemonSnapshot(event.Messages)
		return []agui.Event{event}
	}
	if event.MessageID != "" {
		return []agui.Event{event}
	}
	id := uuid.NewString()
	switch event.Type {
	case agui.EventTextMessageContent:
		event.MessageID = id
		return []agui.Event{
			{Type: agui.EventTextMessageStart, MessageID: id, Role: "assistant"},
			event,
			{Type: agui.EventTextMessageEnd, MessageID: id},
		}
	case agui.EventReasoningMessageContent:
		event.MessageID = id
		return []agui.Event{
			{Type: agui.EventReasoningStart, MessageID: id},
			{Type: agui.EventReasoningMessageStart, MessageID: id, Role: "reasoning"},
			event,
			{Type: agui.EventReasoningMessageEnd, MessageID: id},
			{Type: agui.EventReasoningEnd, MessageID: id},
		}
	default:
		return []agui.Event{event}
	}
}

// normalizeDaemonSnapshot переводит legacy tool-call parts старого демона в канонические
// AG-UI toolCalls/tool messages. Это позволяет переподключать сессии без обновления их
// контейнера вместе с Brigade.
func normalizeDaemonSnapshot(snapshot any) any {
	type legacyToolPart struct {
		Type       string          `json:"type"`
		ToolCallID string          `json:"toolCallId"`
		ToolName   string          `json:"toolName"`
		Args       json.RawMessage `json:"args"`
		ArgsText   string          `json:"argsText"`
		Result     json.RawMessage `json:"result"`
	}
	type legacyMessage struct {
		ID      string          `json:"id"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}

	data, err := json.Marshal(snapshot)
	if err != nil {
		return snapshot
	}
	var messages []legacyMessage
	if json.Unmarshal(data, &messages) != nil {
		return snapshot
	}
	legacy := false
	var converted []acp.Message
	for _, message := range messages {
		if len(message.Content) == 0 || message.Content[0] != '[' {
			var content string
			if json.Unmarshal(message.Content, &content) != nil {
				return snapshot
			}
			converted = append(converted, acp.Message{ID: message.ID, Role: message.Role, Content: content})
			continue
		}
		var parts []legacyToolPart
		if json.Unmarshal(message.Content, &parts) != nil {
			return snapshot
		}
		for _, part := range parts {
			if part.Type != "tool-call" || part.ToolCallID == "" {
				return snapshot
			}
			args := part.ArgsText
			if args == "" && len(part.Args) > 0 {
				args = string(part.Args)
			}
			var result string
			if len(part.Result) > 0 && json.Unmarshal(part.Result, &result) != nil {
				result = string(part.Result)
			}
			converted = append(converted, acp.Message{
				ID: part.ToolCallID, Role: "tool_call", ToolName: part.ToolName,
				ArgsText: args, Result: result,
			})
		}
		legacy = true
	}
	if !legacy {
		return snapshot
	}
	return acp.MessagesSnapshot(converted)
}

// Prompt гонит turn через демон. onTurnStart (привязка sink нового прогона) вызывается под
// turn-барьером до RPC, как в acp.Client.Prompt.
func (c *Client) Prompt(ctx context.Context, text string, onTurnStart func()) (string, error) {
	return c.prompt(ctx, text, onTurnStart, false)
}

// PromptAutoApprove запускает turn с одноразовыми разрешениями внутри durable-демона.
func (c *Client) PromptAutoApprove(ctx context.Context, text string, onTurnStart func()) (string, error) {
	return c.prompt(ctx, text, onTurnStart, true)
}

func (c *Client) prompt(ctx context.Context, text string, onTurnStart func(), autoAllowOnce bool) (string, error) {
	c.promptMu.Lock()
	defer c.promptMu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if onTurnStart != nil {
		onTurnStart()
	}
	resp, err := c.RPC.Prompt(ctx, daemonrpc.Req(c.Sign(), &v1.DaemonPromptRequest{Text: text, AutoAllowOnce: autoAllowOnce}))
	stopReason := ""
	if resp != nil {
		stopReason = resp.Msg.StopReason
		if resp.Msg.SessionTitle != "" {
			c.mu.Lock()
			changed := c.sessionTitle != resp.Msg.SessionTitle
			c.sessionTitle = resp.Msg.SessionTitle
			onTitle := c.OnSessionTitle
			c.mu.Unlock()
			if changed && onTitle != nil {
				onTitle(resp.Msg.SessionTitle)
			}
		}
	}
	if c.OnTurnEnd != nil {
		c.OnTurnEnd(stopReason, err)
	}
	if err != nil {
		return "", err
	}
	return stopReason, nil
}

// Cancel → session/cancel в демоне.
func (c *Client) Cancel(ctx context.Context) error {
	_, err := c.RPC.Cancel(ctx, daemonrpc.Req(c.Sign(), &v1.Empty{}))
	return err
}

// FinishStreams закрывает открытые потоки в демоне (журналит TEXT_MESSAGE_END и т.п.) И, если
// поток привязан, дожидается доставки этих закрытий на sink/SSE. Без ожидания — гонка: демон
// журналит END, а он едет на SSE асинхронно через StreamEvents, тогда как RUN_FINISHED run.go
// шлёт напрямую и обгоняет; клиент @ag-ui отвергает RUN_FINISHED «поверх открытого текста».
func (c *Client) FinishStreams() {
	c.mu.Lock()
	sub := c.stream
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.finishStreams(ctx, sub); err != nil {
		log.Printf("acpremote: finish streams: %v", err)
	}
}

func (c *Client) finishStreams(ctx context.Context, sub *eventStream) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if sub != nil {
		if err := context.Cause(sub.ctx); err != nil {
			return err
		}
		stop := context.AfterFunc(sub.ctx, cancel)
		defer stop()
	}
	if _, err := c.RPC.FinishStreams(ctx, daemonrpc.Req(c.Sign(), &v1.Empty{})); err != nil {
		return err
	}
	if sub == nil {
		return nil
	}
	status, err := c.RPC.Status(ctx, daemonrpc.Req(c.Sign(), &v1.Empty{}))
	if err != nil {
		return err
	}
	for {
		c.mu.Lock()
		if err := context.Cause(sub.ctx); err != nil {
			c.mu.Unlock()
			return err
		}
		if sub.deliveredSeq >= status.Msg.Seq && (!sub.replay || sub.snapshot) {
			c.mu.Unlock()
			return ctx.Err()
		}
		if sub.updated == nil {
			sub.updated = make(chan struct{})
		}
		updated := sub.updated
		c.mu.Unlock()
		select {
		case <-updated:
		case <-ctx.Done():
			if err := context.Cause(sub.ctx); err != nil {
				return err
			}
			return ctx.Err()
		}
	}
}

// Messages → проекция истории из демона.
func (c *Client) Messages(ctx context.Context) ([]acp.Message, error) {
	resp, err := c.RPC.GetMessages(ctx, daemonrpc.Req(c.Sign(), &v1.Empty{}))
	if err != nil {
		return nil, fmt.Errorf("acpremote: read history: %w", err)
	}
	var out []acp.Message
	if err := json.Unmarshal(resp.Msg.Json, &out); err != nil {
		return nil, fmt.Errorf("acpremote: decode history: %w", err)
	}
	return out, nil
}

// Commands → последний список slash-команд из демона.
func (c *Client) Commands() []agui.AvailableCommand {
	resp, err := c.RPC.GetCommands(context.Background(), daemonrpc.Req(c.Sign(), &v1.Empty{}))
	if err != nil {
		return nil
	}
	var out []agui.AvailableCommand
	_ = json.Unmarshal(resp.Msg.Json, &out)
	return out
}

// ConfigOptions → текущие опции сессии из демона.
func (c *Client) ConfigOptions() []acpsdk.SessionConfigOption {
	resp, err := c.RPC.GetConfigOptions(context.Background(), daemonrpc.Req(c.Sign(), &v1.Empty{}))
	if err != nil {
		return nil
	}
	var out []acpsdk.SessionConfigOption
	_ = json.Unmarshal(resp.Msg.Json, &out)
	return out
}

// SetConfigOption → изменение опции сессии в демоне.
func (c *Client) SetConfigOption(ctx context.Context, configID, value string) ([]acpsdk.SessionConfigOption, error) {
	c.promptMu.Lock()
	defer c.promptMu.Unlock()
	resp, err := c.RPC.SetConfigOption(ctx, daemonrpc.Req(c.Sign(), &v1.DaemonSetConfigOptionRequest{ConfigId: configID, Value: value}))
	if err != nil {
		return nil, err
	}
	var out []acpsdk.SessionConfigOption
	_ = json.Unmarshal(resp.Msg.Json, &out)
	return out, nil
}

// Status → генерация + durable seq журнала демона.
func (c *Client) Status() (generating bool, seq int) {
	resp, err := c.RPC.Status(context.Background(), daemonrpc.Req(c.Sign(), &v1.Empty{}))
	if err != nil {
		return false, 0
	}
	c.mu.Lock()
	c.pendingPermissions = resp.Msg.PendingPermissionsJson
	c.mu.Unlock()
	return resp.Msg.Generating, int(resp.Msg.Seq)
}

// PendingPermissionsJSON возвращает снимок ожиданий из последнего Status RPC.
func (c *Client) PendingPermissionsJSON() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([][]byte(nil), c.pendingPermissions...)
}

// ResolvePermission доставляет решение пользователя ожидающему turn'у в демоне (диалог
// пришёл фронту CUSTOM-событием в StreamEvents; ответ идёт сюда через AcpService).
func (c *Client) ResolvePermission(ctx context.Context, id, decision string) error {
	_, err := c.RPC.ResolvePermission(ctx, daemonrpc.Req(c.Sign(), &v1.DaemonResolvePermissionRequest{Id: id, Decision: decision}))
	return err
}

// Summarize → служебный recap-turn в демоне (архивация).
func (c *Client) Summarize(ctx context.Context, prompt string) (string, error) {
	c.promptMu.Lock()
	defer c.promptMu.Unlock()
	resp, err := c.RPC.Summarize(ctx, daemonrpc.Req(c.Sign(), &v1.DaemonSummarizeRequest{Prompt: prompt}))
	if err != nil {
		return "", err
	}
	return resp.Msg.Text, nil
}

// WriteFile просит демон записать файл в рабочую директорию агента (path — относительно
// cwd). Заливка вложений идёт через фасад, а не через docker-API brigade.
func (c *Client) WriteFile(ctx context.Context, path string, content []byte) error {
	_, err := c.RPC.WriteFile(ctx, daemonrpc.Req(c.Sign(), &v1.DaemonWriteFileRequest{Path: path, Content: content}))
	return err
}

func (c *Client) PluginMCP(ctx context.Context, method string, params []byte) ([]byte, error) {
	resp, err := c.RPC.PluginMCP(ctx, daemonrpc.Req(c.Sign(), &v1.DaemonPluginMCPRequest{Method: method, ParamsJson: params}))
	if err != nil {
		return nil, err
	}
	return resp.Msg.Json, nil
}

// OpenShell поднимает вспомогательный шелл (bash в pty) внутри контейнера через демон и
// возвращает ShellSession (реализует termws.Shell). Эфемерный: закрытие сессии (Terminate)
// гасит pty в демоне. Через фасад, а не docker-exec — работает независимо от способа спавна.
func (c *Client) OpenShell(cwd string) (*ShellSession, error) {
	id := uuid.NewString()
	ctx, cancel := context.WithCancel(context.Background())
	stream, err := c.RPC.OpenTerminal(ctx, daemonrpc.Req(c.Sign(), &v1.DaemonOpenTerminalRequest{
		Id:      id,
		Cmd:     []string{"/bin/bash"},
		Cwd:     cwd,
		Durable: false,
	}))
	if err != nil {
		cancel()
		return nil, err
	}
	pr, pw := io.Pipe()
	sh := &ShellSession{client: c, id: id, cancel: cancel, pr: pr, pw: pw}
	go sh.pump(stream)
	return sh, nil
}

// ShellSession — brigade-сторона вспомогательного шелла поверх Terminal RPC демона.
// Реализует termws.Shell: Read из потока вывода (через io.Pipe), Write/Resize — unary RPC,
// Terminate — отмена потока (демон гасит эфемерный pty). History пуст (жизнь = подключение).
type ShellSession struct {
	client *Client
	id     string
	cancel context.CancelFunc
	pr     *io.PipeReader
	pw     *io.PipeWriter
}

// pump перекладывает поток вывода терминала в pipe (его читает Read); конец потока → EOF.
func (sh *ShellSession) pump(stream *connect.ServerStreamForClient[v1.DaemonTerminalOutput]) {
	for stream.Receive() {
		if _, err := sh.pw.Write(stream.Msg().Data); err != nil {
			break
		}
	}
	_ = sh.pw.CloseWithError(io.EOF)
}

func (sh *ShellSession) Read(p []byte) (int, error) { return sh.pr.Read(p) }

func (sh *ShellSession) Write(p []byte) (int, error) {
	_, err := sh.client.RPC.TerminalInput(context.Background(), daemonrpc.Req(sh.client.Sign(),
		&v1.DaemonTerminalInputRequest{Id: sh.id, Data: p}))
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

func (sh *ShellSession) Resize(cols, rows uint16) error {
	_, err := sh.client.RPC.TerminalResize(context.Background(), daemonrpc.Req(sh.client.Sign(),
		&v1.DaemonTerminalResizeRequest{Id: sh.id, Cols: uint32(cols), Rows: uint32(rows)}))
	return err
}

// History пуст: жизнь вспомогательного шелла равна жизни WS-подключения (нечего восстанавливать).
func (sh *ShellSession) History() []byte { return nil }

// Terminate отменяет поток (демон гасит эфемерный pty) и закрывает pipe.
func (sh *ShellSession) Terminate(context.Context) error {
	sh.cancel()
	_ = sh.pw.CloseWithError(io.EOF)
	return nil
}

// Close отцепляет клиента (останавливает StreamEvents-цикл). Демон (и адаптер) при этом
// НЕ гасится — контейнер переживает рестарт brigade; остановка контейнера — отдельно,
// при явном teardown (registry.terminate → docker remove).
func (c *Client) Close() error {
	c.mu.Lock()
	c.closed = true
	if c.recoveryCancel != nil {
		c.recoveryCancel()
	}
	if c.stream != nil {
		c.stream.cancel(context.Canceled)
		c.stream = nil
	}
	c.mu.Unlock()
	return nil
}
