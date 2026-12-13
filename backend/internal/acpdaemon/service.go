package acpdaemon

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"sync"
	"time"

	"connectrpc.com/connect"
	acpsdk "github.com/coder/acp-go-sdk"

	v1 "github.com/grigory51/brigade/backend/gen/go/brigade/v1"
	"github.com/grigory51/brigade/backend/internal/acp"
	"github.com/grigory51/brigade/backend/internal/agui"
	"github.com/grigory51/brigade/backend/internal/eventlog"
	"github.com/grigory51/brigade/backend/internal/plugin"
)

// service реализует brigadev1connect.AgentDaemonServiceHandler поверх Daemon.
type service struct {
	d *Daemon
	// promptMu включает запись completion в границу сериализации RPC turn.
	promptMu sync.Mutex
	// lifecycleMu согласует active и cursor, не удерживаясь во время генерации.
	lifecycleMu sync.Mutex
	turnActive  bool
}

func (s *service) Configure(ctx context.Context, req *connect.Request[v1.DaemonConfigureRequest]) (*connect.Response[v1.DaemonConfigureResponse], error) {
	sid, err := s.d.configure(ctx, &v1ConfigureRequest{
		OauthToken:          req.Msg.OauthToken,
		ExtraEnv:            req.Msg.ExtraEnv,
		AdapterCommand:      req.Msg.AdapterCommand,
		Cwd:                 req.Msg.Cwd,
		ResumeSessionId:     req.Msg.ResumeSessionId,
		PluginDirs:          req.Msg.PluginDirs,
		McpServersJson:      req.Msg.McpServersJson,
		SystemPrompt:        req.Msg.SystemPrompt,
		CredentialFile:      req.Msg.CredentialFile,
		ExperienceMcpJson:   req.Msg.ExperienceMcpJson,
		UntrustedTranscript: req.Msg.UntrustedTranscript,
		Reconfigure:         req.Msg.Reconfigure,
	})
	if err != nil {
		if errors.Is(err, acp.ErrSessionUnrecoverable) {
			return nil, connect.NewError(connect.CodeAborted, err)
		}
		if errors.Is(err, acp.ErrSessionBusy) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	c, _ := s.d.getClient()
	title := ""
	if c != nil {
		title = c.SessionTitle()
	}
	return connect.NewResponse(&v1.DaemonConfigureResponse{SessionId: sid, SessionTitle: title, Reconfigured: req.Msg.Reconfigure}), nil
}

func (s *service) PluginMCP(ctx context.Context, req *connect.Request[v1.DaemonPluginMCPRequest]) (*connect.Response[v1.DaemonPayloadResponse], error) {
	s.d.mu.Lock()
	runtime := s.d.plugin
	parent := s.d.client
	s.d.mu.Unlock()
	if runtime == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("session has no experience plugin"))
	}
	var result []byte
	var err error
	if req.Msg.Method == plugin.GoalsMethod {
		result, err = runtime.CoderGoals(ctx, parent, req.Msg.ParamsJson)
	} else {
		result, err = runtime.Dispatch(ctx, req.Msg.Method, req.Msg.ParamsJson)
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.DaemonPayloadResponse{Json: result}), nil
}

// StreamEvents отдаёт события журнала с from_seq и далее live-tail, пока brigade подключён.
// Обрыв brigade (ctx отменён) завершает поток, но turn в демоне продолжается (см. Prompt).
//
// Обычная подписка получает START нового turn из журнала после from_seq.
// При reconnect ReplayState восстанавливает префикс на согласованной позиции журнала.
func (s *service) StreamEvents(ctx context.Context, req *connect.Request[v1.DaemonStreamEventsRequest], stream *connect.ServerStream[v1.DaemonEvent]) error {
	from := req.Msg.FromSeq
	seq := s.d.log.LastSeq()
	if req.Msg.ReplayState {
		if c, err := s.d.getClient(); err == nil {
			events, cursor := c.ReplayState(s.d.log.LastSeq)
			from, seq = cursor, cursor
			for i, evt := range events {
				// Только последний кадр подтверждает доставку всего replay
				// до cursor для ожидающего FinishStreams.
				var delivered int64
				if i == len(events)-1 {
					delivered = cursor
				}
				if err := sendDaemonEvent(stream, delivered, evt); err != nil {
					return err
				}
			}
		}
	}
	for _, pr := range s.d.perms.pendingList() {
		if err := sendDaemonEvent(stream, seq, agui.Event{Type: agui.EventCustom, Name: customPermissionName, Value: pr}); err != nil {
			return err
		}
	}
	return s.d.log.Follow(ctx.Done(), from, func(e eventlog.Entry) error {
		return stream.Send(&v1.DaemonEvent{Seq: e.Seq, AguiJson: e.Data})
	})
}

// sendDaemonEvent сериализует AG-UI событие и шлёт его подписчику (для replay/pending —
// вне журнала, с текущим seq). Ошибка marshal не роняет поток.
func sendDaemonEvent(stream *connect.ServerStream[v1.DaemonEvent], seq int64, evt agui.Event) error {
	data, err := json.Marshal(evt)
	if err != nil {
		return nil
	}
	return stream.Send(&v1.DaemonEvent{Seq: seq, AguiJson: data})
}

// Prompt гонит turn на context.WithoutCancel: обрыв brigade НЕ отменяет turn — он доходит
// до конца в демоне, brigade переподключается и дочитывает журнал.
func (s *service) Prompt(ctx context.Context, req *connect.Request[v1.DaemonPromptRequest]) (*connect.Response[v1.DaemonPromptResponse], error) {
	s.promptMu.Lock()
	defer s.promptMu.Unlock()
	c, err := s.d.getClient()
	if err != nil {
		return nil, err
	}
	s.lifecycleMu.Lock()
	s.turnActive = true
	s.lifecycleMu.Unlock()
	s.d.mu.Lock()
	credential := s.d.credential
	s.d.mu.Unlock()
	if credential != nil {
		if syncErr := credential.sync(ctx, true); syncErr != nil {
			log.Printf("acpdaemon: refresh agent credential before prompt: %v", syncErr)
		}
	}
	var stop string
	if req.Msg.AutoAllowOnce {
		stop, err = c.PromptAutoApprove(context.WithoutCancel(ctx), req.Msg.Text, nil)
	} else {
		stop, err = c.Prompt(context.WithoutCancel(ctx), req.Msg.Text, nil)
	}
	// Приватный lifecycle-сигнал переживает обрыв Prompt RPC. Текст ошибки и
	// содержимое переписки в него не входят; Summarize этот путь не использует.
	s.lifecycleMu.Lock()
	s.d.journal(agui.Event{Type: agui.EventCustom, Name: agui.CustomTurnCompletedName, Value: map[string]string{
		"completedAt": time.Now().UTC().Format(time.RFC3339Nano),
	}})
	s.turnActive = false
	s.lifecycleMu.Unlock()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.DaemonPromptResponse{StopReason: stop, SessionTitle: c.SessionTitle()}), nil
}

func (s *service) Cancel(ctx context.Context, _ *connect.Request[v1.Empty]) (*connect.Response[v1.Empty], error) {
	c, err := s.d.getClient()
	if err != nil {
		return nil, err
	}
	// Сначала сворачиваем висящие permission (иначе turn на WithoutCancel завис бы), затем
	// просим агента отменить turn.
	s.d.perms.cancelAll()
	if err := c.Cancel(ctx); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

func (s *service) FinishStreams(ctx context.Context, _ *connect.Request[v1.Empty]) (*connect.Response[v1.Empty], error) {
	c, err := s.d.getClient()
	if err != nil {
		return nil, err
	}
	c.FinishStreams()
	return connect.NewResponse(&v1.Empty{}), nil
}

func (s *service) Status(ctx context.Context, _ *connect.Request[v1.Empty]) (*connect.Response[v1.DaemonStatusResponse], error) {
	c, err := s.d.getClient()
	if err != nil {
		return nil, err
	}
	// Lifecycle-снимок атомарен относительно начала RPC turn и записи completion.
	// Общий Generating также включает фоновую активность ACP без Prompt RPC.
	s.lifecycleMu.Lock()
	seq := s.d.log.LastSeq()
	turnActive := s.turnActive
	generating, _ := c.Status()
	s.lifecycleMu.Unlock()
	// seq — из durable-журнала (переживает рестарт brigade), а не len(history) в RAM.
	resp := &v1.DaemonStatusResponse{
		Generating: generating, Seq: seq,
		Version: s.d.version, StartedAt: s.d.startedAt.Format(time.RFC3339Nano),
	}
	s.d.mu.Lock()
	lastConfig := s.d.lastConfig
	s.d.mu.Unlock()
	resp.LastConfigId = lastConfig.ID
	resp.LastConfigValue = lastConfig.Value
	resp.LastConfigBefore = lastConfig.Before
	resp.LastConfigAfter = lastConfig.After
	resp.LastConfigError = lastConfig.Error
	resp.LastConfigAt = lastConfig.At
	for _, pending := range s.d.perms.pendingList() {
		if data, err := json.Marshal(pending); err == nil {
			resp.PendingPermissionsJson = append(resp.PendingPermissionsJson, data)
		}
	}
	response := connect.NewResponse(resp)
	response.Header().Set("Brigade-Turn-Events", "idle")
	if turnActive {
		response.Header().Set("Brigade-Turn-Events", "active")
	}
	return response, nil
}

func (s *service) GetMessages(ctx context.Context, _ *connect.Request[v1.Empty]) (*connect.Response[v1.DaemonPayloadResponse], error) {
	c, err := s.d.getClient()
	if err != nil {
		return nil, err
	}
	messages, err := c.Messages(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return payload(messages)
}

func (s *service) GetCommands(ctx context.Context, _ *connect.Request[v1.Empty]) (*connect.Response[v1.DaemonPayloadResponse], error) {
	c, err := s.d.getClient()
	if err != nil {
		return nil, err
	}
	return payload(c.Commands())
}

func (s *service) GetConfigOptions(ctx context.Context, _ *connect.Request[v1.Empty]) (*connect.Response[v1.DaemonPayloadResponse], error) {
	c, err := s.d.getClient()
	if err != nil {
		return nil, err
	}
	return payload(c.ConfigOptions())
}

func (s *service) SetConfigOption(ctx context.Context, req *connect.Request[v1.DaemonSetConfigOptionRequest]) (*connect.Response[v1.DaemonPayloadResponse], error) {
	c, err := s.d.getClient()
	if err != nil {
		return nil, err
	}
	change := configChangeDebug{
		ID: req.Msg.ConfigId, Value: req.Msg.Value,
		Before: configOptionValue(c.ConfigOptions(), req.Msg.ConfigId),
		At:     time.Now().UTC().Format(time.RFC3339Nano),
	}
	s.d.mu.Lock()
	s.d.lastConfig = change
	s.d.mu.Unlock()
	opts, err := c.SetConfigOption(ctx, req.Msg.ConfigId, req.Msg.Value)
	if err != nil {
		change.Error = err.Error()
		s.d.mu.Lock()
		s.d.lastConfig = change
		s.d.mu.Unlock()
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	change.After = configOptionValue(opts, req.Msg.ConfigId)
	s.d.mu.Lock()
	s.d.lastConfig = change
	s.d.mu.Unlock()
	if acp.ConfigValueAutoApproves(req.Msg.ConfigId, req.Msg.Value) {
		s.d.perms.allowAllOnce()
	}
	return payload(opts)
}

func configOptionValue(options []acpsdk.SessionConfigOption, id string) string {
	for _, option := range options {
		if option.Select != nil && string(option.Select.Id) == id {
			return string(option.Select.CurrentValue)
		}
	}
	return ""
}

func (s *service) ResolvePermission(ctx context.Context, req *connect.Request[v1.DaemonResolvePermissionRequest]) (*connect.Response[v1.Empty], error) {
	s.d.perms.deliver(req.Msg.Id, req.Msg.Decision)
	return connect.NewResponse(&v1.Empty{}), nil
}

func (s *service) Summarize(ctx context.Context, req *connect.Request[v1.DaemonSummarizeRequest]) (*connect.Response[v1.DaemonSummarizeResponse], error) {
	c, err := s.d.getClient()
	if err != nil {
		return nil, err
	}
	text, err := c.Summarize(ctx, req.Msg.Prompt)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.DaemonSummarizeResponse{Text: text}), nil
}

// WriteFile кладёт файл в рабочую директорию агента (внутри среды демона), делегируя тому же
// acp.Client.WriteFile — единый источник записи для local и docker.
func (s *service) WriteFile(ctx context.Context, req *connect.Request[v1.DaemonWriteFileRequest]) (*connect.Response[v1.Empty], error) {
	c, err := s.d.getClient()
	if err != nil {
		return nil, err
	}
	if err := c.WriteFile(ctx, req.Msg.Path, req.Msg.Content); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

// SetSSHKey загружает приватный ключ пользователя в ssh-agent демона (память процесса).
// Идемпотентна: повторный вызов заменяет ключ — brigade шлёт его на каждый спавн среды,
// чтобы перевыпуск подхватывался без пересоздания контейнера.
func (s *service) SetSSHKey(_ context.Context, req *connect.Request[v1.DaemonSetSSHKeyRequest]) (*connect.Response[v1.Empty], error) {
	if req.Msg.PrivateKey == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("empty private key"))
	}
	if err := s.d.setSSHKey(req.Msg.PrivateKey); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

// OpenTerminal спавнит команду в pty и стримит вывод. Эфемерный (durable=false): закрытие
// стрима (ctx.Done) убивает pty — для /ws/shell. Durable: сначала scrollback, затем live-tail;
// завершение процесса закрывает поток (сигнал выхода brigade), отцепление pty не гасит.
func (s *service) OpenTerminal(ctx context.Context, req *connect.Request[v1.DaemonOpenTerminalRequest], stream *connect.ServerStream[v1.DaemonTerminalOutput]) error {
	m := req.Msg
	if len(m.Cmd) == 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("empty cmd"))
	}
	// sshEnv добавляет SSH_AUTH_SOCK: git/ssh в терминале подписывают ключом из памяти
	// демона, самого ключа в среде нет.
	env := append(append([]string{}, m.Env...), s.d.sshEnv()...)
	t, err := s.d.terminals.open(openReq{
		id: m.Id, cmd: m.Cmd, cwd: m.Cwd, env: env,
		cols: uint16(m.Cols), rows: uint16(m.Rows), durable: m.Durable,
	})
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	scrollback, ch, detach := t.subscribe()
	defer detach()
	send := func(data []byte) error {
		if err := stream.Send(&v1.DaemonTerminalOutput{Data: data}); err != nil {
			if !t.durable {
				t.kill()
			}
			return err
		}
		return nil
	}
	if len(scrollback) > 0 {
		if err := send(scrollback); err != nil {
			return err
		}
	}
	for {
		select {
		case <-ctx.Done():
			if !t.durable {
				t.kill() // эфемерный: закрытие WS завершает pty (нет орфанов)
			}
			return nil
		case <-t.doneCh:
			// Процесс завершился: дренируем остаток вывода, затем шлём финальный exited-сигнал
			// (brigade отличает завершение процесса от отцепления стрима).
			for {
				select {
				case chunk := <-ch:
					if err := send(chunk); err != nil {
						return err
					}
				default:
					_ = stream.Send(&v1.DaemonTerminalOutput{Exited: true, ExitCode: int32(t.exitCode())})
					return nil
				}
			}
		case chunk := <-ch:
			if err := send(chunk); err != nil {
				return err
			}
		}
	}
}

func (s *service) TerminalInput(ctx context.Context, req *connect.Request[v1.DaemonTerminalInputRequest]) (*connect.Response[v1.Empty], error) {
	t := s.d.terminals.get(req.Msg.Id)
	if t == nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("terminal not found"))
	}
	if err := t.write(req.Msg.Data); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

func (s *service) TerminalResize(ctx context.Context, req *connect.Request[v1.DaemonTerminalResizeRequest]) (*connect.Response[v1.Empty], error) {
	t := s.d.terminals.get(req.Msg.Id)
	if t == nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("terminal not found"))
	}
	if err := t.resize(uint16(req.Msg.Cols), uint16(req.Msg.Rows)); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

// payload сериализует произвольную структуру в DaemonPayloadResponse.
func payload(v any) (*connect.Response[v1.DaemonPayloadResponse], error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.DaemonPayloadResponse{Json: data}), nil
}
