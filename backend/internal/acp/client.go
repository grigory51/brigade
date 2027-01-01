package acp

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/google/uuid"

	"github.com/grigory51/brigade/backend/internal/agui"
	"github.com/grigory51/brigade/backend/internal/browser"
)

// gracefulCloseTimeout — суммарный бюджет на штатное завершение adapter'а после запроса
// session/close и закрытия stdin, прежде чем перейти к SIGTERM, а затем SIGKILL.
const gracefulCloseTimeout = 4 * time.Second

// adapterBinary — имя бинаря adapter'а (npm-пакет @agentclientprotocol/claude-agent-acp).
// Это agent-side ACP поверх Claude Agent SDK: brigade говорит с ним на стандартном ACP.
const adapterBinary = "claude-agent-acp"

// EventSink принимает транслированные AG-UI-события для отправки клиенту. Реализуется
// транспортом (agui): пишет событие в SSE-поток. Возврат ошибки означает, что канал
// к клиенту мёртв; ACP-клиент в этом случае прекращает попытки доставки.
type EventSink func(agui.Event) error

// PermissionResolver запрашивает у клиента решение по разрешению и блокируется до ответа.
// Реализуется транспортом (agui): регистрирует ожидание по req.ID, отдаёт клиенту CUSTOM
// {name:"permission_request"} и ждёт ответа Connect-методом AcpService.ResolvePermission.
// Возвращает OptionID выбранного варианта. Если ctx отменён (клиент отключился), ошибку —
// ACP-вызов тогда трактует исход как cancelled.
type PermissionResolver func(ctx context.Context, req agui.PermissionRequest) (optionID string, err error)

// Options — параметры запуска ACP-клиента для одной сессии.
type Options struct {
	BrigadeSessionID string
	// Cwd — рабочая директория агента (абсолютный путь). В docker-режиме это путь
	// внутри контейнера; спавн самого процесса задаётся вызывающей стороной.
	Cwd string
	// OAuthToken — подписочный токен Claude Code, пробрасывается adapter'у через
	// переменную окружения CLAUDE_CODE_OAUTH_TOKEN (модель доступа — подписка).
	OAuthToken string
	// ResumeSessionID — идентификатор существующей ACP-сессии для восстановления.
	// При непустом значении и поддержке агентом session/load клиент загружает эту
	// сессию (LoadSession) вместо создания новой, благодаря чему агент реплеит прошлый
	// thread нотификациями session/update и история чата восстанавливается. Используется
	// при восстановлении сессий после рестарта бэкенда.
	ResumeSessionID string
	// StrictResume требует непустой ResumeSessionID. Заданный ID всегда загружается
	// без перехода к session/new, в том числе при обычном перезапуске.
	StrictResume bool
	// SpawnProc порождает процесс adapter'а. nil — локальный subprocess
	// claude-agent-acp; docker-режим передаёт сюда фабрику контейнерного процесса
	// (см. spawn.DockerACPSpawner).
	SpawnProc ProcSpawner
	// AdapterCommand — имя/путь бинаря ACP-адаптера для локального спавна (agent-agnostic).
	// Пусто — дефолт claude-agent-acp. Используется демоном для запуска произвольного
	// ACP-агента внутри контейнера.
	AdapterCommand string
	// ExtraEnv — дополнительные переменные окружения агента ("KEY=VALUE").
	// Используется локальным subprocess'ом (spawnLocalProc); контейнерный процесс
	// получает окружение через spawn.Spec.Env.
	ExtraEnv []string
	// McpServers — статические MCP-серверы сессии (session/new mcpServers). brigade
	// кладёт сюда свой MCP-сервер кастомных UI-инструментов (см. BrigadeMCPServer):
	// это единственный канал, которым модель получает эти тулы (сток-адаптер игнорирует
	// _meta). Пусто — модель их не видит. Задаётся только в docker-режиме (путь сервера —
	// внутри образа агента), см. registry.applyACPSpawnMode.
	McpServers []acpsdk.McpServer
	// PluginDirs — локальные плагины сессии (абсолютные пути внутри контейнера/хоста).
	// Пробрасываются агенту через _meta.claudeCode.options.plugins ([{type:"local",path}]) —
	// единственный канал загрузки плагина в Agent SDK (settings.json enabledPlugins SDK не
	// читает, это CLI-концепт). brigade кладёт сюда per-session плагин brigade (skill preview,
	// namespace /brigade:preview). Задаётся в docker-режиме при включённом preview.
	PluginDirs []string
	// SystemPrompt дополняет стандартный system prompt агента и не становится сообщением
	// пользователя. Поддерживается Claude ACP через _meta.systemPrompt; остальные агенты
	// могут проигнорировать поле и получить инструкции своим adapter-specific каналом.
	SystemPrompt string
	// DefaultFullAccess выбирает наиболее привилегированный режим для новой сессии.
	// Docker-среда уже изолирована снаружи, поэтому повторные подтверждения внутри неё
	// не нужны по умолчанию. Опция остаётся видимой и может быть изменена пользователем.
	DefaultFullAccess bool
	// OneShot ограничивает клиент одним текстовым запросом без истории, разрешений
	// и файловых callbacks. Локальный процесс получает только заданное окружение
	// и завершается вместе с контекстом вызова.
	OneShot bool
}

// Client управляет одной ACP-сессией: владеет subprocess'ом adapter'а, реализует
// acp.Client (callbacks агента) и хранит состояние сессии (id, реестр frontend-tools).
//
// Жизненный цикл клиента равен жизни сессии brigade и может пережить несколько
// WebSocket-подключений (reconnect, resume). Поэтому доставка событий клиенту (sink) и
// permission-flow (resolver) задаются не при создании, а привязываются на время каждого
// WS-сеанса через Bind; вне сеанса используются безопасные заглушки (события
// отбрасываются, разрешения трактуются как cancelled).
type Client struct {
	opts Options

	// proc — процесс adapter'а (локальный subprocess либо контейнер), абстрагированный
	// AgentProc: Client общается с ним только через stdio и сигналы.
	proc AgentProc
	conn *acpsdk.ClientSideConnection
	// agentCaps — возможности агента, заявленные при Initialize. Используются для
	// решения, поддерживает ли агент session/close при graceful-остановке.
	agentCaps acpsdk.AgentCapabilities
	// closeOnce гарантирует однократный teardown: повторный Close безопасен и не шлёт
	// сигналы уже завершённому процессу.
	closeOnce sync.Once
	// exited — процесс adapter'а завершился (сам упал или закрыт). Ставит фоновый
	// watchProc; читает Alive. Реестр по Alive решает, жив ли local-адаптер, и при смерти
	// вне рестарта brigade пере-поднимает сессию с resume (см. Registry.EnsureACPClient).
	exited atomic.Bool
	closed atomic.Bool
	// promptMu сериализует turn'ы: ACP-сессия обрабатывает ходы строго последовательно,
	// а brigade допускает параллельные POST /api/ag-ui/run в один тред. Без сериализации
	// потоковые сообщения двух turn'ов пересеклись бы в общем sink (START одного между
	// CONTENT другого). Держится на всё время Prompt.
	promptMu sync.Mutex

	// OnTurnEnd (может быть nil) вызывается один раз по завершении каждого пользовательского
	// Prompt со stopReason и ошибкой turn'а. Реестр вешает сюда отправку push-уведомления
	// (internal/notify). Служебный Summarize (recap при архивации) идёт мимо — через
	// внутренний prompt(), не через публичный Prompt. Устанавливается при создании клиента,
	// до первого Prompt — гонки нет.
	OnTurnEnd      func(stopReason string, err error)
	OnSessionTitle func(title string)

	sessionID acpsdk.SessionId

	mu sync.Mutex
	// deliveryMu охватывает запись в history и доставку в sink. Это позволяет
	// снять replay и позицию журнала демона на одной границе, не вызывая sink под mu.
	deliveryMu sync.Mutex
	// sink/resolver — текущая привязка к WS-сеансу. nil вне сеанса (см. emit/resolve).
	sink     EventSink
	resolver PermissionResolver
	// turnResolver задаёт политику разрешений конкретного автоматического turn'а, не
	// перехватывая sink/resolver открытого web-чата. Доступ только под mu.
	turnResolver PermissionResolver
	// turnSink собирает служебный ответ, сохраняя постоянную привязку транспорта.
	// Устанавливается и снимается под promptMu, доступ к значению — под mu.
	turnSink EventSink
	// history — лента ранее отправленных AG-UI событий сессии. В SSE-поток при Bind
	// НЕ реплеится (это ломало агрегатор клиента) — служит источником для Messages(),
	// по которому AcpService.GetHistory восстанавливает ленту массивом сообщений.
	// Turn агента доходит до конца и копится здесь независимо от подключения клиента
	// (см. emit/SessionUpdate). Permission-запросы в историю не пишутся: их повторный
	// показ после ответа некорректен (см. emit).
	history []agui.Event
	// lastUsage — последнее событие расхода контекста. Хранится отдельно от history,
	// потому что usage_update приходит высокочастотно (на каждый прирост токенов): в
	// ленте важно лишь актуальное значение, а не вся последовательность. Реплеится в
	// Bind после истории. nil, пока агент не сообщил расход.
	lastUsage *agui.Event
	// lastCommands — последний список slash-команд агента (ACP available_commands_update).
	// Хранится отдельно от history по той же причине, что и lastUsage: это снимок,
	// идемпотентно заменяющий предыдущий, важно лишь актуальное значение. Реплеится в
	// Bind. nil, пока агент не прислал список команд.
	lastCommands *agui.Event
	// configOptions — текущие конфигурационные опции сессии (модель, режим прав,
	// усилие): снимок из session/new|load, обновляется ConfigOptionUpdate и
	// ответами session/set_config_option. Отдаётся фронту вместе с историей
	// (history-endpoint); изменение — SetConfigOption. Доступ — под mu.
	configOptions []acpsdk.SessionConfigOption
	// sessionTitle — последнее содержательное имя из ACP session_info_update.
	sessionTitle string
	// promptActive — true, пока выполняется живой Prompt. В этом окне трансляцию
	// user_message_chunk подавляем, чтобы не дублировать оптимистичное сообщение фронта
	// (см. translate.emitUserMessage). Доступ — под mu.
	promptActive bool
	// turnHistoryStart — индекс первого события ассистента текущего turn. Всё до него,
	// включая user prompt, образует базовый снимок для reconnect.
	turnHistoryStart int
	// lastActivityAt — время последнего содержательного события агента (текст/размышление/
	// tool call). Служит для детекта «агент генерирует» вне живого Prompt: фоновый turn
	// (agent wakeup после завершения Workflow/задачи) стримит session/update без активного
	// /run, и его нельзя отследить через promptActive. Идёт в Status() c дебаунс-окном.
	// Доступ — под mu.
	lastActivityAt time.Time
	// bindGen — номер текущей привязки. Увеличивается при каждом Bind; unbind снимает
	// привязку только если её номер ещё актуален, чтобы закрытие старого сеанса не
	// затёрло привязку нового.
	bindGen uint64
	// stream отслеживает открытые потоковые сообщения (текст/размышление) для
	// расстановки START/END вокруг чанков по смене messageId. Доступ — под mu.
	stream streamState
	// toolCalls — состояние tool call'ов по toolCallId: агент шлёт несколько
	// tool_call_update на один вызов, а клиент требует ровно один TOOL_CALL_END и хранит
	// один результат. Здесь копится содержательный результат (diff «липнет» — статусная
	// строка его не затирает) и отслеживается, закрыт ли вызов. Доступ — под mu.
	toolCalls map[string]*toolCallState
}

// убеждаемся, что Client удовлетворяет интерфейсу acp.Client на этапе компиляции.
var _ acpsdk.Client = (*Client)(nil)

// New спавнит процесс adapter'а (локальный subprocess либо контейнер — по
// opts.SpawnProc), устанавливает ACP-соединение, выполняет Initialize и заводит сессию.
// Возвращает готовый к Prompt клиент. При ошибке процесс завершается.
func New(ctx context.Context, opts Options) (*Client, error) {
	if opts.OneShot && (opts.ResumeSessionID != "" || opts.DefaultFullAccess || len(opts.McpServers) != 0 || len(opts.PluginDirs) != 0) {
		return nil, errors.New("acp: incompatible one-shot options")
	}
	if opts.StrictResume && opts.ResumeSessionID == "" {
		return nil, errors.New("acp: strict resume requires a native session ID")
	}
	if opts.Cwd == "" {
		return nil, fmt.Errorf("acp: cwd не задан")
	}

	var proc AgentProc
	var err error
	if opts.SpawnProc != nil {
		proc, err = opts.SpawnProc(ctx)
	} else {
		proc, err = spawnLocalProc(ctx, opts)
	}
	if err != nil {
		return nil, err
	}

	c := &Client{opts: opts, proc: proc}
	// peerInput — куда пишем запросы агенту (его stdin); peerOutput — откуда читаем его
	// ответы и нотификации (его stdout).
	c.conn = acpsdk.NewClientSideConnection(c, proc.Stdin(), proc.Stdout())

	if err := c.handshake(ctx); err != nil {
		// Handshake не удался — корректно сворачиваем процесс: убиваем и реапим, чтобы
		// не оставить зомби и не утечь pipes.
		_ = proc.Kill()
		_ = proc.Wait()
		return nil, err
	}
	// Фоновый reap: как только процесс adapter'а завершится (сам или по Close), помечаем
	// клиента мёртвым и реапим (без зомби). Wait идемпотентен (localProc.waitOnce), поэтому
	// повторный Wait в Close вернёт кешированный результат мгновенно.
	go func() {
		_ = proc.Wait()
		c.exited.Store(true)
	}()
	return c, nil
}

// Alive сообщает, жив ли процесс adapter'а (local-режим). false — процесс завершился, и
// клиент указывает на мёртвый adapter: turn упрётся в закрытый stdio, нужна пере-подъёмка
// с resume. Для docker-режима живость проверяется иначе (по контейнеру демона), этот метод
// там не используется.
func (c *Client) Alive() bool { return !c.exited.Load() }

var ErrSessionBusy = errors.New("acp: session is busy")

// ErrSessionUnrecoverable означает, что после неудачной замены не удалось
// восстановить прежний native writer. Такую сессию нельзя оставлять running.
var ErrSessionUnrecoverable = errors.New("acp: session runtime rollback failed")

// ReserveIdle удерживает turn-барьер до завершения переконфигурации. Status без
// барьера недостаточен: Prompt может начаться между проверкой и заменой клиента.
func (c *Client) ReserveIdle(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.promptMu.TryLock() {
		return nil, ErrSessionBusy
	}
	if busy, _ := c.Status(); busy || c.closed.Load() {
		c.promptMu.Unlock()
		return nil, ErrSessionBusy
	}
	return c.promptMu.Unlock, nil
}

// PreserveHistory сохраняет точный снимок Brigade при strict resume. Вызывающий
// удерживает ReserveIdle предыдущего клиента; повторный replay не меняет ID сообщений.
func (c *Client) PreserveHistory(previous *Client) {
	previous.mu.Lock()
	history := append([]agui.Event(nil), previous.history...)
	title, usage := previous.sessionTitle, previous.lastUsage
	previous.mu.Unlock()
	c.mu.Lock()
	c.history = history
	c.sessionTitle = title
	c.lastUsage = usage
	c.lastActivityAt = time.Time{}
	c.mu.Unlock()
}

// ResumeOptions сохраняет конфигурацию текущего адаптера для strict rollback,
// не перечитывая изменённый каталог плагинов или настройки пользователя.
func (c *Client) ResumeOptions() Options {
	opts := c.opts
	opts.ResumeSessionID, opts.StrictResume = c.SessionID(), true
	return opts
}

// handshake создаёт диалог только при первом запуске. Подмена ID при ошибке
// восстановления лишила бы пользователя доступа к сохранённой переписке.
func (c *Client) handshake(ctx context.Context) error {
	initResp, err := c.conn.Initialize(ctx, acpsdk.InitializeRequest{
		ProtocolVersion: acpsdk.ProtocolVersionNumber,
		ClientCapabilities: acpsdk.ClientCapabilities{
			Fs: acpsdk.FileSystemCapabilities{ReadTextFile: !c.opts.OneShot, WriteTextFile: !c.opts.OneShot},
		},
	})
	if err != nil {
		return fmt.Errorf("acp: initialize: %w", err)
	}
	// Сохраняем возможности агента: по ним при остановке решаем, слать ли session/close.
	c.agentCaps = initResp.AgentCapabilities

	if c.opts.ResumeSessionID != "" {
		if !initResp.AgentCapabilities.LoadSession {
			return fmt.Errorf("acp: agent does not support loading session %s", c.opts.ResumeSessionID)
		}
		loadResp, err := c.conn.LoadSession(ctx, acpsdk.LoadSessionRequest{
			SessionId:  acpsdk.SessionId(c.opts.ResumeSessionID),
			Cwd:        c.opts.Cwd,
			McpServers: mcpServersOrEmpty(c.opts.McpServers),
			Meta:       sessionMeta(c.opts.PluginDirs, c.opts.SystemPrompt),
		})
		if err != nil {
			return fmt.Errorf("acp: load session %s: %w", c.opts.ResumeSessionID, err)
		}
		c.sessionID = acpsdk.SessionId(c.opts.ResumeSessionID)
		// Реплей восстанавливает историю, но не закрывает последний поток и
		// не является фоновой генерацией нового ответа.
		c.FinishStreams()
		c.mu.Lock()
		c.configOptions = loadResp.ConfigOptions
		c.lastActivityAt = time.Time{}
		c.mu.Unlock()
		return nil
	}

	newSess, err := c.conn.NewSession(ctx, acpsdk.NewSessionRequest{
		Cwd:        c.opts.Cwd,
		McpServers: mcpServersOrEmpty(c.opts.McpServers),
		Meta:       sessionMeta(c.opts.PluginDirs, c.opts.SystemPrompt),
	})
	if err != nil {
		return fmt.Errorf("acp: new session: %w", err)
	}
	c.sessionID = newSess.SessionId
	c.configOptions = newSess.ConfigOptions
	return c.setDefaultFullAccess(ctx)
}

func (c *Client) setDefaultFullAccess(ctx context.Context) error {
	if !c.opts.DefaultFullAccess {
		return nil
	}
	for _, option := range c.configOptions {
		if option.Select == nil || string(option.Select.Id) != "mode" {
			continue
		}
		for _, value := range []string{"agent-full-access", "bypassPermissions"} {
			if !SelectHasValue(option.Select.Options, value) {
				continue
			}
			if string(option.Select.CurrentValue) == value {
				return nil
			}
			resp, err := c.conn.SetSessionConfigOption(ctx, acpsdk.SetSessionConfigOptionRequest{
				ValueId: &acpsdk.SetSessionConfigOptionValueId{
					SessionId: c.sessionID,
					ConfigId:  option.Select.Id,
					Value:     acpsdk.SessionConfigValueId(value),
				},
			})
			if err != nil {
				return fmt.Errorf("acp: set default full access: %w", err)
			}
			c.configOptions = resp.ConfigOptions
			return nil
		}
	}
	return nil
}

// SelectHasValue проверяет оба варианта списка значений конфигурации ACP.
func SelectHasValue(options acpsdk.SessionConfigSelectOptions, value string) bool {
	if options.Ungrouped != nil {
		for _, option := range *options.Ungrouped {
			if string(option.Value) == value {
				return true
			}
		}
	}
	if options.Grouped != nil {
		for _, group := range *options.Grouped {
			for _, option := range group.Options {
				if string(option.Value) == value {
					return true
				}
			}
		}
	}
	return false
}

// ConfigOptions возвращает текущие конфигурационные опции сессии (модель, режим
// прав, усилие). Отдаётся фронту history-endpoint'ом вместе с историей и командами.
func (c *Client) ConfigOptions() []acpsdk.SessionConfigOption {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]acpsdk.SessionConfigOption, len(c.configOptions))
	copy(out, c.configOptions)
	return out
}

// SetConfigOption устанавливает значение конфигурационной опции сессии
// (session/set_config_option) и возвращает актуальный полный набор опций из ответа
// агента.
func (c *Client) SetConfigOption(ctx context.Context, configID, value string) ([]acpsdk.SessionConfigOption, error) {
	c.promptMu.Lock()
	defer c.promptMu.Unlock()
	if c.closed.Load() {
		return nil, errors.New("acp: client was replaced or closed")
	}
	resp, err := c.conn.SetSessionConfigOption(ctx, acpsdk.SetSessionConfigOptionRequest{
		ValueId: &acpsdk.SetSessionConfigOptionValueId{
			SessionId: c.sessionID,
			ConfigId:  acpsdk.SessionConfigId(configID),
			Value:     acpsdk.SessionConfigValueId(value),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("acp: set config option %s=%s: %w", configID, value, err)
	}

	c.mu.Lock()
	c.configOptions = resp.ConfigOptions
	c.mu.Unlock()
	return c.ConfigOptions(), nil
}

// SessionID возвращает идентификатор ACP-сессии агента. Сохраняется в store как
// agent_session_id для последующего resume.
func (c *Client) SessionID() string { return string(c.sessionID) }

// SessionTitle возвращает последнее содержательное имя, предложенное ACP-агентом.
func (c *Client) SessionTitle() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionTitle
}

func (c *Client) SetHooks(onTurnEnd func(string, error), onSessionTitle func(string)) {
	c.OnTurnEnd = onTurnEnd
	c.OnSessionTitle = onSessionTitle
	if title := c.SessionTitle(); title != "" && onSessionTitle != nil {
		onSessionTitle(title)
	}
}

// Message — одно сообщение чата для восстановления истории на клиенте (ThreadHistory).
type Message struct {
	ID      string `json:"id"`
	Role    string `json:"role"`
	Content string `json:"content"`
	// Поля карточки инструмента (Role == "tool_call"): без них tool-карточки исчезали
	// из ленты при любом восстановлении истории (reload после фонового turn'а, рестарт
	// бэкенда) — /history отдавал только текст. ArgsText — сырой JSON аргументов,
	// Result — итоговый вывод вызова.
	ToolName                 string `json:"toolName,omitempty"`
	ArgsText                 string `json:"argsText,omitempty"`
	Result                   string `json:"result,omitempty"`
	Author                   string `json:"author,omitempty"`
	Source                   string `json:"source,omitempty"`
	ExternalID               string `json:"externalId,omitempty"`
	IncludedInContext        bool   `json:"includedInContext,omitempty"`
	Delivery                 string `json:"delivery,omitempty"`
	ReplyToID                string `json:"replyToId,omitempty"`
	CreatedAt                int64  `json:"createdAt,omitempty"`
	HasTelegramBusinessPhoto bool   `json:"hasTelegramBusinessPhoto,omitempty"`
}

// MessagesSnapshot переводит серверную проекцию истории в канонический AG-UI snapshot.
func MessagesSnapshot(messages []Message) any {
	type snapshotFunction struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	type snapshotToolCall struct {
		ID       string           `json:"id"`
		Type     string           `json:"type"`
		Function snapshotFunction `json:"function"`
	}
	type snapshotMessage struct {
		ID         string             `json:"id"`
		Role       string             `json:"role"`
		Content    string             `json:"content"`
		ToolCalls  []snapshotToolCall `json:"toolCalls,omitempty"`
		ToolCallID string             `json:"toolCallId,omitempty"`
	}
	out := make([]snapshotMessage, 0, len(messages))
	toolGroup := -1
	for _, message := range messages {
		if message.Role != "tool_call" {
			toolGroup = -1
			out = append(out, snapshotMessage{ID: message.ID, Role: message.Role, Content: message.Content})
			continue
		}
		if toolGroup < 0 {
			out = append(out, snapshotMessage{ID: message.ID, Role: "assistant"})
			toolGroup = len(out) - 1
		}
		arguments := message.ArgsText
		if arguments == "" {
			arguments = "{}"
		}
		out[toolGroup].ToolCalls = append(out[toolGroup].ToolCalls, snapshotToolCall{
			ID: message.ID, Type: "function",
			Function: snapshotFunction{Name: message.ToolName, Arguments: arguments},
		})
		out = append(out, snapshotMessage{
			ID: message.ID + ":tool", Role: "tool", Content: message.Result, ToolCallID: message.ID,
		})
	}
	return out
}

// Commands возвращает последний известный список slash-команд агента (ACP
// available_commands_update). Отдаётся вместе с историей: команды приходят
// CUSTOM-событием в SSE-прогоне, а при открытии треда прогон больше не стартует
// (история грузится отдельным запросом), поэтому набор команд нужно вернуть явно.
func (c *Client) Commands() []agui.AvailableCommand {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastCommands == nil {
		return nil
	}
	cmds, ok := c.lastCommands.Value.(agui.AvailableCommands)
	if !ok {
		return nil
	}
	return cmds.Commands
}

// Messages собирает историю чата как массив сообщений, агрегируя накопленные AG-UI
// события (TEXT_MESSAGE_START/CONTENT/END) по messageId. Нужен для ThreadHistoryAdapter
// фронта: клиент assistant-ui восстанавливает прошлые turn'ы массивом сообщений с
// корректными ролями, а не SSE-replay'ем (который склеивает весь поток в одно
// assistant-сообщение).
//
// Сообщения, размышления и вызовы инструментов сохраняют порядок своих START-событий.
func (c *Client) Messages(_ context.Context) ([]Message, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return messagesFromEvents(c.history), nil
}

func messagesFromEvents(events []agui.Event) []Message {
	var out []Message
	textIdx := make(map[string]int)
	reasoningIdx := make(map[string]int)
	toolIdx := make(map[string]int) // toolCallId → позиция в out (карточки инструментов)
	for _, evt := range events {
		idx := textIdx
		if evt.Type == agui.EventReasoningMessageStart || evt.Type == agui.EventReasoningMessageContent {
			idx = reasoningIdx
		}
		switch evt.Type {
		case agui.EventTextMessageStart, agui.EventReasoningMessageStart:
			if evt.MessageID == "" {
				continue
			}
			if _, ok := idx[evt.MessageID]; !ok {
				idx[evt.MessageID] = len(out)
				role := evt.Role
				if evt.Type == agui.EventReasoningMessageStart {
					role = "reasoning"
				} else if role == "" {
					role = "assistant"
				}
				out = append(out, Message{ID: evt.MessageID, Role: role})
			}
		case agui.EventTextMessageContent, agui.EventReasoningMessageContent:
			if i, ok := idx[evt.MessageID]; ok {
				out[i].Content += evt.Delta
			}
		case agui.EventToolCallStart:
			if evt.ToolCallID == "" {
				continue
			}
			if _, ok := toolIdx[evt.ToolCallID]; !ok {
				toolIdx[evt.ToolCallID] = len(out)
				out = append(out, Message{
					ID:       evt.ToolCallID,
					Role:     "tool_call",
					ToolName: evt.ToolCallName,
				})
			}
		case agui.EventToolCallArgs:
			if i, ok := toolIdx[evt.ToolCallID]; ok {
				out[i].ArgsText += evt.Delta
			}
		case agui.EventToolCallResult:
			if i, ok := toolIdx[evt.ToolCallID]; ok {
				out[i].Result = evt.Content
			}
		}
	}
	return out
}

// ReplayState возвращает replay и позицию, строго после которой нужно читать
// журнал. Между копированием ленты и lastSeq ни один emit не попадёт в журнал.
func (c *Client) ReplayState(lastSeq func() int64) ([]agui.Event, int64) {
	c.deliveryMu.Lock()
	defer c.deliveryMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.replayEventsLocked(), lastSeq()
}

func (c *Client) replayEventsLocked() []agui.Event {
	limit := len(c.history)
	if c.promptActive {
		limit = c.turnHistoryStart
	}
	// Только уже записанные события определяют границу: translateUpdate может
	// изменить stream до того, как emit запишет всю группу START/CONTENT/END.
	// Снимок заканчивается там, где все открытые потоки уже закрыты.
	type streamKey struct {
		end agui.EventType
		id  string
	}
	open := make(map[streamKey]bool)
	start := 0
	for i, evt := range c.history[:limit] {
		switch evt.Type {
		case agui.EventTextMessageStart:
			open[streamKey{agui.EventTextMessageEnd, evt.MessageID}] = true
		case agui.EventReasoningStart:
			open[streamKey{agui.EventReasoningEnd, evt.MessageID}] = true
		case agui.EventToolCallStart:
			open[streamKey{agui.EventToolCallEnd, evt.ToolCallID}] = true
		case agui.EventTextMessageEnd, agui.EventReasoningEnd:
			delete(open, streamKey{evt.Type, evt.MessageID})
		case agui.EventToolCallEnd:
			delete(open, streamKey{evt.Type, evt.ToolCallID})
		}
		if len(open) == 0 {
			start = i + 1
		}
	}
	events := []agui.Event{{Type: agui.EventMessagesSnapshot, Messages: MessagesSnapshot(messagesFromEvents(c.history[:start]))}}
	events = append(events, c.history[start:]...)
	if c.lastCommands != nil {
		events = append(events, *c.lastCommands)
	}
	if c.lastUsage != nil {
		events = append(events, *c.lastUsage)
	}
	return events
}

// backgroundIdleWindow — окно тишины, после которого фоновый turn считается
// завершённым. Turn от wakeup (после завершения Workflow/фоновой задачи) не имеет
// сигнала окончания, в отличие от Prompt со stopReason, поэтому «idle» выводится по
// отсутствию новых содержательных событий в этом окне.
const backgroundIdleWindow = 4 * time.Second

// Status сообщает, генерирует ли агент сейчас, и монотонный seq ленты. generating =
// идёт живой Prompt ИЛИ недавно (в пределах backgroundIdleWindow) приходили
// содержательные события фонового turn'а. seq — число событий в history: растёт при
// каждом новом содержательном событии, что позволяет фронту заметить появление
// фонового turn'а, не разбирая сами события (по изменению seq — перечитать историю).
func (c *Client) Status() (generating bool, seq int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	generating = c.promptActive ||
		(!c.lastActivityAt.IsZero() && time.Since(c.lastActivityAt) < backgroundIdleWindow)
	return generating, len(c.history)
}

// Bind привязывает к клиенту доставку событий (sink) и обработку разрешений (resolver)
// на время одного WS-сеанса. Возвращает unbind, который снимает привязку (события снова
// отбрасываются, разрешения трактуются как cancelled). Повторный Bind поверх активного
// заменяет привязку — последнее подключение «выигрывает».
func (c *Client) Bind(sink EventSink, resolver PermissionResolver) (unbind func()) {
	c.mu.Lock()
	c.bindGen++
	gen := c.bindGen
	c.sink = sink
	c.resolver = resolver
	lastUsage := c.lastUsage
	lastCommands := c.lastCommands
	// Снимок открытых потоковых сообщений и tool call'ов: если turn ещё идёт, их START
	// ушёл в прежний sink. Новому потоку нужно переоткрыть контекст, иначе последующий
	// CONTENT/END прилетит без START и клиент @ag-ui отвергнет событие.
	openText := c.stream.textID
	openThought := c.stream.thoughtID
	type openTool struct{ id, name string }
	var openTools []openTool
	for id, st := range c.toolCalls {
		if st.open {
			openTools = append(openTools, openTool{id: id, name: st.name})
		}
	}
	c.mu.Unlock()

	// Историю чата в SSE-поток НЕ проигрываем: лента восстанавливается отдельным запросом
	// AcpService.GetHistory (ThreadHistoryAdapter.load массивом с корректными ролями).
	// Иначе каждый живой turn повторно проигрывал бы всю накопленную ленту, а агрегатор
	// @ag-ui/react-ag-ui склеил бы её с новым ответом в кашу. В sink уходят только
	// актуальные снимки usage/commands (это состояние, а не история), переоткрытие
	// незакрытых потоков и живые события текущего turn'а.
	if lastCommands != nil {
		if sink(*lastCommands) != nil {
			lastUsage = nil // мёртвый sink — дальше слать нет смысла
		}
	}
	if lastUsage != nil {
		_ = sink(*lastUsage)
	}
	// Переоткрываем незакрытые потоки и tool call'ы в новом sink (их START уже был в
	// прежнем потоке). Лог оставлен намеренно: переоткрытие текстового потока в run с
	// НОВЫМ промптом — кандидат в причины сбоя порядка сообщений на клиенте
	// (агрегатор принимает первый messageId за id ответа текущего turn'а).
	if openText != "" {
		log.Printf("acp: bind reopens open text stream %s", openText)
		_ = sink(agui.Event{Type: agui.EventTextMessageStart, MessageID: openText, Role: "assistant"})
	}
	if openThought != "" {
		_ = sink(agui.Event{Type: agui.EventReasoningStart, MessageID: openThought})
		_ = sink(agui.Event{Type: agui.EventReasoningMessageStart, MessageID: openThought, Role: "reasoning"})
	}
	for _, tc := range openTools {
		_ = sink(agui.Event{Type: agui.EventToolCallStart, ToolCallID: tc.id, ToolCallName: tc.name})
	}

	return func() {
		c.mu.Lock()
		// Снимаем привязку только если она всё ещё наша: иначе unbind старого сеанса
		// затёр бы привязку нового, успевшего перепривязаться.
		if c.bindGen == gen {
			c.sink = nil
			c.resolver = nil
		}
		c.mu.Unlock()
	}
}

// BindReplay атомарно отдаёт снимок завершённой истории, активный turn от начала и
// только затем подключает live-доставку новых событий.
func (c *Client) BindReplay(sink EventSink, resolver PermissionResolver) (unbind func()) {
	c.deliveryMu.Lock()
	defer c.deliveryMu.Unlock()
	c.mu.Lock()
	c.bindGen++
	gen := c.bindGen
	events := c.replayEventsLocked()
	c.sink = sink
	c.resolver = resolver
	c.mu.Unlock()

	// deliveryMu сохраняет порядок replay → live, не блокируя чтение состояния
	// сессии, пока клиент принимает снимок.
	for _, event := range events {
		_ = sink(event)
	}

	return func() {
		c.mu.Lock()
		if c.bindGen == gen {
			c.sink = nil
			c.resolver = nil
		}
		c.mu.Unlock()
	}
}

// emit доставляет событие текущему привязанному sink и сохраняет его в ленте сессии
// для воспроизведения при reconnect (см. Bind). Вне WS-сеанса доставка пропускается,
// но событие всё равно копится в истории: turn агента доходит до конца и сохраняется
// независимо от того, подключён ли сейчас клиент.
//
// Permission-запросы в историю не пишутся (повторный показ после ответа некорректен);
// usage-обновления хранятся отдельным последним значением (см. lastUsage).
func (c *Client) emit(evt agui.Event) {
	c.deliveryMu.Lock()
	defer c.deliveryMu.Unlock()
	c.mu.Lock()
	switch {
	case evt.Type == agui.EventPermissionRequest:
		// Не сохраняется: повторный показ после ответа некорректен.
	case evt.Type == agui.EventCustom && evt.Name == agui.CustomUsageName:
		// Расход контекста хранится отдельно: важно только последнее значение, а не вся
		// высокочастотная последовательность usage-обновлений (см. lastUsage).
		u := evt
		c.lastUsage = &u
	case evt.Type == agui.EventCustom && evt.Name == agui.CustomCommandsName:
		// Список команд — снимок: храним только последний, как и usage (см. lastCommands).
		cm := evt
		c.lastCommands = &cm
	case evt.Type == agui.EventCustom && evt.Name == agui.CustomConfigOptionsName:
		// Снимок уже сохранён в configOptions. Уведомляем подписчика, но не
		// добавляем событие в диалог и не начинаем фоновую генерацию.
	default:
		c.appendHistoryLocked(evt)
		// Отмечаем содержательную активность агента для Status(): по ней детектируется
		// фоновый turn без активного Prompt. Служебные снимки (usage/commands) и
		// permission-запросы сюда не попадают (обработаны выше). Название сохраняется
		// в истории, но не означает генерацию: fallback публикуется уже после turn.
		if evt.Type != agui.EventCustom || evt.Name != agui.CustomSessionTitleName {
			c.lastActivityAt = time.Now()
		}
	}
	sink := c.sink
	if c.turnSink != nil {
		sink = c.turnSink
	}
	c.mu.Unlock()
	if sink == nil {
		return
	}
	_ = sink(evt)
}

// appendHistoryLocked добавляет событие в ленту. Обрезать сырые события нельзя: один
// длинный ответ содержит тысячи CONTENT-чанков, и удаление его START делает всю
// проекцию Messages пустой. В docker-режиме те же события уже полностью хранятся в
// eventlog, поэтому отдельный лимит здесь не сокращал фактическое потребление памяти.
func (c *Client) appendHistoryLocked(evt agui.Event) {
	if c.opts.OneShot {
		return
	}
	c.history = append(c.history, evt)
}

// recordUserMessage кладёт реплику пользователя в ленту истории как самодостаточную
// тройку TEXT_MESSAGE_START/CONTENT/END (role=user), НЕ доставляя её в живой sink: на
// живом turn'е фронт рисует сообщение оптимистично, дубль был бы лишним. Нужна, чтобы
// AcpService.GetHistory (acp.Client.Messages) возвращал реплики пользователя текущего
// процесса. Вызывается под c.mu.
func (c *Client) recordUserMessage(text string) {
	id := uuid.NewString()
	c.appendHistoryLocked(agui.Event{Type: agui.EventTextMessageStart, MessageID: id, Role: "user"})
	c.appendHistoryLocked(agui.Event{Type: agui.EventTextMessageContent, MessageID: id, Delta: text})
	c.appendHistoryLocked(agui.Event{Type: agui.EventTextMessageEnd, MessageID: id})
}

// Prompt отправляет агенту пользовательский ввод и блокируется до конца turn'а.
// Кастомные UI-инструменты (render_ui, show_choice) агент получает не отсюда, а через
// MCP-сервер сессии (см. acp.BrigadeMCPServer); их tool_use приходит обратно как
// tool_call → транслируется в AG-UI TOOL_CALL_* → фронт рендерит компонент.
//
// События turn'а (текст, tool calls, план) доставляются асинхронно через SessionUpdate
// в привязанный sink. Lifecycle прогона (RUN_STARTED/RUN_FINISHED/RUN_ERROR) эмитит не
// клиент, а транспорт: эти события несут threadId/runId конкретного запроса, известные
// только ему (см. internal/transport/agui). Возвращаемый stopReason транспорт кладёт в
// RUN_FINISHED.result.
//
// onTurnStart (может быть nil) вызывается ровно один раз ПОСЛЕ захвата turn-барьера
// (promptMu) и записи реплики пользователя, но ДО отправки запроса агенту. К этому
// моменту предыдущий turn полностью завершён (его отложенный cleanup закрыл потоки),
// поэтому хук — безопасная точка привязать sink нового прогона: события предыдущего
// turn'а физически не могут прийти после освобождения им promptMu, а значит не попадут
// в sink этого прогона (структурная защита от слипания ответов двух turn'ов).
// WriteFile кладёт content в рабочую директорию агента по относительному пути rel (напр.
// uploads/<имя>). Часть фасада сессии: brigade заливает вложения через него, не завязываясь
// на среду (docker и т.п.) — здесь запись идёт в локальную ФС относительно cwd адаптера
// (в docker-режиме этот же метод исполняется внутри контейнера демоном). ctx не используется.
func (c *Client) WriteFile(_ context.Context, rel string, content []byte) error {
	abs := filepath.Join(c.opts.Cwd, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return fmt.Errorf("acp: mkdir upload dir: %w", err)
	}
	if err := os.WriteFile(abs, content, 0o644); err != nil {
		return fmt.Errorf("acp: write file %s: %w", rel, err)
	}
	return nil
}

// Prompt — публичная точка пользовательского turn'а: прогоняет prompt() и по завершении
// дёргает OnTurnEnd (push-уведомление реестра). Служебные turn'ы (Summarize) идут мимо неё,
// напрямую через prompt(), чтобы recap-архивации не слал уведомление.
func (c *Client) Prompt(ctx context.Context, text string, onTurnStart func()) (stopReason string, err error) {
	stopReason, err = c.prompt(ctx, text, onTurnStart, nil, nil)
	if err == nil {
		c.publishFallbackTitle(text)
	}
	if c.OnTurnEnd != nil {
		c.OnTurnEnd(stopReason, err)
	}
	return stopReason, err
}

// publishFallbackTitle именует сессию по первому успешному пользовательскому turn'у,
// если агент не прислал более содержательный session_info_update. Реестр дополнительно
// нормализует и ограничивает длину перед сохранением.
func (c *Client) publishFallbackTitle(text string) {
	title := strings.TrimSpace(text)
	if title == "" {
		return
	}
	c.mu.Lock()
	if c.sessionTitle != "" {
		c.mu.Unlock()
		return
	}
	c.sessionTitle = title
	onTitle := c.OnSessionTitle
	c.mu.Unlock()

	c.emit(agui.Event{
		Type: agui.EventCustom, Name: agui.CustomSessionTitleName,
		Value: map[string]string{"title": title},
	})
	if onTitle != nil {
		go onTitle(title)
	}
}

// PromptAutoApprove запускает turn внешнего персонального интерфейса. Разрешается только
// одноразовый вариант allow_once; постоянные и запрещающие варианты не выбираются.
func (c *Client) PromptAutoApprove(ctx context.Context, text string, onTurnStart func()) (stopReason string, err error) {
	resolver := func(_ context.Context, req agui.PermissionRequest) (string, error) {
		for _, option := range req.Options {
			if option.Kind == string(acpsdk.PermissionOptionKindAllowOnce) {
				return option.OptionID, nil
			}
		}
		return "", fmt.Errorf("acp: permission %s has no allow_once option", req.ID)
	}
	stopReason, err = c.prompt(ctx, text, onTurnStart, resolver, nil)
	if err == nil {
		c.publishFallbackTitle(text)
	}
	if c.OnTurnEnd != nil {
		c.OnTurnEnd(stopReason, err)
	}
	return stopReason, err
}

func (c *Client) prompt(ctx context.Context, text string, onTurnStart func(), resolver PermissionResolver, sink EventSink) (stopReason string, err error) {
	// Сериализуем turn'ы: пока идёт один Prompt, следующий ждёт. Иначе потоковые события
	// двух turn'ов смешались бы в общем sink (см. promptMu).
	c.promptMu.Lock()
	defer c.promptMu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if c.closed.Load() {
		return "", errors.New("acp: client was replaced or closed")
	}

	c.mu.Lock()
	c.promptActive = true
	c.turnResolver = resolver
	c.turnSink = sink
	// Записываем пользовательскую реплику в историю (без доставки в живой sink: фронт
	// уже отрисовал её оптимистично при отправке). Без этого user-сообщения текущего
	// процесса не попадали бы в AcpService.GetHistory — их эмитит лишь session/load при
	// рестарте, и при reload в рамках живого процесса лента теряла бы реплики пользователя.
	c.recordUserMessage(text)
	c.turnHistoryStart = len(c.history)
	c.mu.Unlock()

	// Барьер привязки sink: под удержанным promptMu предыдущий turn гарантированно
	// завершён, поэтому здесь транспорт привязывает поток текущего прогона (см. коммент
	// выше и transport/agui/run.go).
	if onTurnStart != nil {
		onTurnStart()
	}
	// Страховка от паники в conn.Prompt: залипший promptActive подавлял бы трансляцию
	// user-сообщений всех последующих turn'ов. Штатный сброс ниже остаётся (повторный
	// сброс безвреден), defer покрывает только аварийный выход.
	defer func() {
		c.mu.Lock()
		c.promptActive = false
		c.turnResolver = nil
		c.turnSink = nil
		c.mu.Unlock()
	}()

	req := acpsdk.PromptRequest{
		SessionId: c.sessionID,
		Prompt:    []acpsdk.ContentBlock{acpsdk.TextBlock(text)},
	}

	resp, err := c.conn.Prompt(ctx, req)

	// Закрываем потоковые сообщения и tool call'ы, оставшиеся открытыми к концу turn'а
	// (без терминального статуса от агента), чтобы клиент снял индикаторы выполнения.
	c.mu.Lock()
	c.promptActive = false
	closing := c.finishStreams()
	closing = append(closing, c.closeOpenToolCalls()...)
	c.mu.Unlock()
	for _, evt := range closing {
		c.emit(evt)
	}

	// Сбрасываем метку активности после закрывающих emit'ов: события foreground-turn'а
	// (в т.ч. закрывающие END выше) обновляют lastActivityAt, и без сброса generating
	// держался бы ещё backgroundIdleWindow после возврата Prompt — фронт ложно принял бы
	// хвост завершённого прогона за фоновую работу. Активность живого turn'а атрибутируется
	// promptActive, поэтому по его завершении обнуляем окно; фоновый turn (без Prompt)
	// выставит метку заново своим первым событием. Turn'ы не пересекаются (promptMu).
	c.mu.Lock()
	c.lastActivityAt = time.Time{}
	c.mu.Unlock()

	if err != nil {
		return "", fmt.Errorf("acp: prompt: %w", err)
	}
	return string(resp.StopReason), nil
}

// Summarize запускает служебный turn с промптом prompt и возвращает собранный текст ответа
// ассистента, не выпуская потоковые события наружу (использует turnSink-сборщик).
// Используется для recap сессии при архивации: агент суммирует диалог из своего контекста.
// Интерактивные запросы разрешений отклоняются: ожидается только текст. Сборщик действует под
// turn-барьером и не меняет постоянную привязку журнала демона или web-чата.
func (c *Client) Summarize(ctx context.Context, prompt string) (string, error) {
	text, _, err := c.PromptText(ctx, prompt)
	return text, err
}

// PromptText собирает только текст текущего turn без обращения к истории сессии.
func (c *Client) PromptText(ctx context.Context, prompt string) (text, stopReason string, err error) {
	var mu sync.Mutex
	var buf strings.Builder
	sink := func(evt agui.Event) error {
		mu.Lock()
		defer mu.Unlock()
		switch evt.Type {
		case agui.EventTextMessageStart:
			if c.opts.OneShot && buf.Len() > 0 {
				buf.WriteString("\n\n")
			}
		case agui.EventTextMessageContent:
			buf.WriteString(evt.Delta)
		}
		return nil
	}
	denyPermission := func(context.Context, agui.PermissionRequest) (string, error) { return "", nil }
	// Через внутренний prompt(), а не Prompt: recap-архивации не должен слать push-уведомление.
	stopReason, err = c.prompt(ctx, prompt, nil, denyPermission, sink)
	if err != nil {
		return "", "", err
	}
	mu.Lock()
	defer mu.Unlock()
	return strings.TrimSpace(buf.String()), stopReason, nil
}

// Cancel просит агента отменить текущий turn — отправляет протокольное уведомление
// session/cancel (fire-and-forget, без ответа). Идемпотентно и безопасно без активного
// turn'а: агент по ACP-контракту игнорирует отмену неактивной сессии, повторный вызов
// тоже безвреден. Намеренно НЕ трогает promptMu и НЕ отменяет ctx выполняющегося Prompt:
// turn сворачивается кооперативно (агент доводит его до stopReason=cancelled и присылает
// финальный ответ), поэтому весь хвост событий turn'а приходит, пока Prompt ещё держит
// барьер, и не может утечь в следующий прогон. Работает и для фонового wakeup-turn
// (registry.go), который запущен на неотменяемом контексте. Пустой sessionID — no-op.
func (c *Client) Cancel(ctx context.Context) error {
	if c.sessionID == "" {
		return nil
	}
	return c.conn.Cancel(ctx, acpsdk.CancelNotification{SessionId: c.sessionID})
}

// FinishStreams закрывает открытые потоковые сообщения (TEXT_MESSAGE_END /
// REASONING_*_END) и доставляет их через emit (в sink и в history). Нужен перед
// завершением replay-прогона: история, восстановленная через session/load, может
// оканчиваться незакрытым потоковым сообщением (load не идёт через Prompt и не вызывает
// finishStreams), а RUN_FINISHED поверх открытого сообщения клиент отвергает.
// Идемпотентен: при отсутствии открытых потоков finishStreams вернёт пусто и метод
// ничего не сделает.
func (c *Client) FinishStreams() {
	c.mu.Lock()
	closing := c.finishStreams()
	closing = append(closing, c.closeOpenToolCalls()...)
	c.mu.Unlock()
	// emit берёт c.mu внутри — вызываем строго после Unlock, иначе deadlock.
	for _, evt := range closing {
		c.emit(evt)
	}
}

// Close штатно завершает ACP-сессию и процесс adapter'а. Последовательность
// (по нарастанию жёсткости): session/close агенту (если он это поддерживает) → закрытие
// stdin (adapter получает EOF и выходит сам) → ожидание выхода в пределах бюджета →
// Signal (SIGTERM/graceful stop) → Kill. В конце обязателен Wait для reap процесса
// (иначе остаётся зомби) и освобождения ресурсов. Идемпотентна (closeOnce).
func (c *Client) Close() error { return c.close(false) }

// CloseForReload завершает только адаптер: native session и browser принадлежат
// продолжающейся сессии, поэтому session/close при замене отправлять нельзя.
func (c *Client) CloseForReload() error { return c.close(true) }

func (c *Client) close(preserveSession bool) error {
	c.closed.Store(true)
	if c.proc == nil {
		return nil
	}

	c.closeOnce.Do(func() {
		if !preserveSession && !c.opts.OneShot {
			defer browser.Close(c.opts.BrigadeSessionID)
		}
		// 1. Просим агента штатно закрыть сессию, если он умеет session/close. Короткий
		//    таймаут: это вежливая попытка, неуспех не критичен (дальше закрываем stdin).
		if !preserveSession && c.agentCaps.SessionCapabilities.Close != nil && c.sessionID != "" {
			ctx, cancel := context.WithTimeout(context.Background(), gracefulCloseTimeout/2)
			if _, err := c.conn.CloseSession(ctx, acpsdk.CloseSessionRequest{SessionId: c.sessionID}); err != nil && !c.opts.OneShot {
				log.Printf("acp: close session %s: %v", c.sessionID, err)
			}
			cancel()
		}

		// 2. Закрываем stdin: adapter получает EOF на управляющем канале и завершается сам.
		_ = c.proc.Stdin().Close()

		// 3. Реапим процесс в фоне и ждём завершения в пределах бюджета. exited
		//    закрывается, как только Wait вернулся — независимо от причины выхода.
		exited := make(chan struct{})
		go func() {
			_ = c.proc.Wait()
			close(exited)
		}()

		select {
		case <-exited:
			return
		case <-time.After(gracefulCloseTimeout):
		}

		// 4. Не вышел сам — просим завершиться и ждём ещё короткий интервал.
		_ = c.proc.Signal()
		select {
		case <-exited:
			return
		case <-time.After(2 * time.Second):
		}

		// 5. Последняя мера — жёсткое убийство. Wait из горутины выше реапит процесс.
		_ = c.proc.Kill()
		<-exited
	})
	return nil
}
