package connectsvc

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	v1 "github.com/grigory51/brigade/backend/gen/go/brigade/v1"
	"github.com/grigory51/brigade/backend/internal/acp"
	"github.com/grigory51/brigade/backend/internal/agentimage"
	"github.com/grigory51/brigade/backend/internal/auth"
	"github.com/grigory51/brigade/backend/internal/preview"
	"github.com/grigory51/brigade/backend/internal/session"
	"github.com/grigory51/brigade/backend/internal/store"
)

// SessionService реализует brigade.v1.SessionService поверх реестра живых сессий и
// хранилища одноразовых WS-тикетов.
type SessionService struct {
	registry *session.Registry
	tickets  *auth.TicketStore
	previews *preview.Service
	images   *agentimage.Service
	version  string
}

// NewSessionService собирает реализацию SessionService. images проверяет, что выбранный
// образ принадлежит пользователю.
func NewSessionService(registry *session.Registry, tickets *auth.TicketStore, previews *preview.Service, images *agentimage.Service, version string) *SessionService {
	return &SessionService{registry: registry, tickets: tickets, previews: previews, images: images, version: version}
}

// Create создаёт сессию для аутентифицированного пользователя и спавнит агента.
func (s *SessionService) Create(ctx context.Context, req *connect.Request[v1.CreateSessionRequest]) (*connect.Response[v1.CreateSessionResponse], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}

	switch req.Msg.ExecutionPolicy {
	case v1.SessionExecutionPolicy_SESSION_EXECUTION_POLICY_UNSPECIFIED, v1.SessionExecutionPolicy_SESSION_EXECUTION_POLICY_PERSISTENT:
	case v1.SessionExecutionPolicy_SESSION_EXECUTION_POLICY_ON_DEMAND:
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("переписку создаёт интеграция Telegram Business при получении сообщения"))
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("unknown session execution policy"))
	}

	// Образ берётся только из списка пользователя: иначе Create поднял бы контейнер на
	// произвольном образе в обход квоты и проверки совместимости.
	image, err := s.images.Resolve(ctx, userID, req.Msg.Image)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	sess, err := s.registry.Create(ctx, userID,
		kindFromProto(req.Msg.Kind),
		req.Msg.AgentType, req.Msg.AuthProfile, req.Msg.Cwd, req.Msg.Prompt, req.Msg.McpServerIds, image, "", req.Msg.ResponseProfileId, "", req.Msg.ExperienceId)
	if err != nil {
		if errors.Is(err, session.ErrClaudeTokenRequired) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		if errors.Is(err, session.ErrContainerLimitReached) {
			return nil, connect.NewError(connect.CodeResourceExhausted, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	return connect.NewResponse(&v1.CreateSessionResponse{Session: s.sessionToProto(sess)}), nil
}

// List возвращает сессии текущего пользователя.
func (s *SessionService) List(ctx context.Context, _ *connect.Request[v1.ListSessionsRequest]) (*connect.Response[v1.ListSessionsResponse], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}

	sessions, err := s.registry.List(ctx, userID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	out := make([]*v1.Session, 0, len(sessions))
	for _, sess := range sessions {
		out = append(out, s.sessionToProto(sess))
	}
	return connect.NewResponse(&v1.ListSessionsResponse{Sessions: out}), nil
}

func agentOutdated(brigadeVersion, agentVersion string) bool {
	return agentVersion != "" && brigadeVersion != "dev" && agentVersion != brigadeVersion
}

// Get возвращает одну сессию текущего пользователя.
func (s *SessionService) Get(ctx context.Context, req *connect.Request[v1.GetSessionRequest]) (*connect.Response[v1.GetSessionResponse], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}

	sess, err := s.registry.Get(ctx, req.Msg.SessionId, userID)
	if err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.GetSessionResponse{Session: s.sessionToProto(sess)}), nil
}

// Update меняет отображаемое имя сессии пользователя.
func (s *SessionService) Update(ctx context.Context, req *connect.Request[v1.UpdateSessionRequest]) (*connect.Response[v1.UpdateSessionResponse], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}

	sess, err := s.registry.Rename(ctx, req.Msg.SessionId, userID, req.Msg.Name)
	if err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.UpdateSessionResponse{Session: s.sessionToProto(sess)}), nil
}

func (s *SessionService) SetExperience(ctx context.Context, req *connect.Request[v1.SetExperienceRequest]) (*connect.Response[v1.UpdateSessionResponse], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	if req.Msg.SessionId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("session_id is required"))
	}
	sess, err := s.registry.SetExperience(ctx, req.Msg.SessionId, userID, req.Msg.ExperienceId)
	if err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.UpdateSessionResponse{Session: s.sessionToProto(sess)}), nil
}

func (s *SessionService) MarkRead(ctx context.Context, req *connect.Request[v1.MarkSessionReadRequest]) (*connect.Response[v1.Empty], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.registry.MarkRead(ctx, req.Msg.SessionId, userID); err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

func (s *SessionService) AddMessage(ctx context.Context, req *connect.Request[v1.AddSessionMessageRequest]) (*connect.Response[v1.AddSessionMessageResponse], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	message, err := s.registry.AddShadowMessage(ctx, req.Msg.SessionId, userID, req.Msg.Content)
	if err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.AddSessionMessageResponse{MessageId: message.ID}), nil
}

func (s *SessionService) EditMessage(ctx context.Context, req *connect.Request[v1.EditSessionMessageRequest]) (*connect.Response[v1.Empty], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.registry.EditShadowMessage(ctx, req.Msg.SessionId, userID, req.Msg.MessageId, req.Msg.Content); err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

func (s *SessionService) DeleteMessage(ctx context.Context, req *connect.Request[v1.DeleteSessionMessageRequest]) (*connect.Response[v1.Empty], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.registry.DeleteShadowMessage(ctx, req.Msg.SessionId, userID, req.Msg.MessageId); err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

func (s *SessionService) GetModels(ctx context.Context, req *connect.Request[v1.GetSessionModelsRequest]) (*connect.Response[v1.GetSessionModelsResponse], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	options, err := s.registry.ShadowModels(ctx, req.Msg.SessionId, userID)
	if err != nil {
		return nil, sessionError(err)
	}
	return modelChoices(configOptionsToProto(options)), nil
}

func modelChoices(options []*v1.AcpConfigOption) *connect.Response[v1.GetSessionModelsResponse] {
	response := &v1.GetSessionModelsResponse{}
	for _, option := range options {
		if option.Category == "model" {
			response.Models = option.Options
			response.DefaultModelId = option.CurrentValue
			break
		}
	}
	return connect.NewResponse(response)
}

func (s *SessionService) SetModel(ctx context.Context, req *connect.Request[v1.SetSessionModelRequest]) (*connect.Response[v1.Empty], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.registry.SetShadowModel(ctx, req.Msg.SessionId, userID, req.Msg.ModelId); err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

func (s *SessionService) SetMessageIncluded(ctx context.Context, req *connect.Request[v1.SetSessionMessageIncludedRequest]) (*connect.Response[v1.Empty], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.registry.SetShadowMessageIncluded(ctx, req.Msg.SessionId, userID, req.Msg.MessageId, req.Msg.Included); err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

func (s *SessionService) GenerateDraft(ctx context.Context, req *connect.Request[v1.GenerateSessionDraftRequest]) (*connect.Response[v1.GenerateSessionDraftResponse], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	run, err := s.registry.StartShadowRun(ctx, req.Msg.SessionId, userID, req.Msg.SelectedMessageIds, req.Msg.ReplyToMessageId, req.Msg.Instruction)
	if err != nil {
		if errors.Is(err, store.ErrSessionRunActive) {
			return nil, connect.NewError(connect.CodeAlreadyExists, err)
		}
		if errors.Is(err, session.ErrContainerLimitReached) {
			return nil, connect.NewError(connect.CodeResourceExhausted, err)
		}
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.GenerateSessionDraftResponse{RunId: run.ID}), nil
}

func (s *SessionService) SetConversationNote(ctx context.Context, req *connect.Request[v1.SetConversationNoteRequest]) (*connect.Response[v1.Empty], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.registry.SetConversationNote(ctx, req.Msg.SessionId, userID, req.Msg.Content); err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

func (s *SessionService) CreateDraft(ctx context.Context, req *connect.Request[v1.CreateSessionDraftRequest]) (*connect.Response[v1.CreateSessionDraftResponse], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	message, err := s.registry.CreateShadowDraft(ctx, req.Msg.SessionId, userID, req.Msg.Content, req.Msg.ReplyToMessageId)
	if err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.CreateSessionDraftResponse{MessageId: message.ID}), nil
}

func (s *SessionService) CancelDraft(ctx context.Context, req *connect.Request[v1.CancelSessionDraftRequest]) (*connect.Response[v1.Empty], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.registry.CancelShadowRun(ctx, req.Msg.SessionId, userID); err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

func (s *SessionService) GetDraftRun(ctx context.Context, req *connect.Request[v1.GetSessionDraftRunRequest]) (*connect.Response[v1.GetSessionDraftRunResponse], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	run, err := s.registry.LatestShadowRun(ctx, req.Msg.SessionId, userID)
	if err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.GetSessionDraftRunResponse{
		RunId: run.ID, Status: run.Status, Error: run.Error,
		DraftMessageId: run.DraftMessageID, InputRevision: run.InputRevision,
	}), nil
}

func (s *SessionService) EditDraft(ctx context.Context, req *connect.Request[v1.EditSessionDraftRequest]) (*connect.Response[v1.Empty], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.registry.EditShadowDraft(ctx, req.Msg.SessionId, userID, req.Msg.MessageId, req.Msg.Content); err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

// Stop останавливает сессию пользователя (агент завершается, статус → stopped).
func (s *SessionService) Stop(ctx context.Context, req *connect.Request[v1.StopSessionRequest]) (*connect.Response[v1.Empty], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}

	if err := s.registry.Stop(ctx, req.Msg.SessionId, userID); err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

// ReloadAgent перезапускает ACP-агента сессии на актуальном окружении, сохраняя диалог через
// session/load. В docker-режиме контейнер пересоздаётся с обновлённым runtime-образом.
func (s *SessionService) ReloadAgent(ctx context.Context, req *connect.Request[v1.ReloadAgentRequest]) (*connect.Response[v1.Empty], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.registry.ReloadAgent(ctx, req.Msg.SessionId, userID); err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

// SetSessionMcpServers меняет набор MCP-серверов ACP-сессии и применяет его
// переинициализацией агента.
func (s *SessionService) SetSessionMcpServers(ctx context.Context, req *connect.Request[v1.SetSessionMcpServersRequest]) (*connect.Response[v1.Empty], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.registry.SetSessionMcpServers(ctx, req.Msg.SessionId, userID, req.Msg.McpServerIds); err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

func (s *SessionService) SetSessionResponseProfile(ctx context.Context, req *connect.Request[v1.SetSessionResponseProfileRequest]) (*connect.Response[v1.UpdateSessionResponse], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	sess, err := s.registry.SetSessionResponseProfile(ctx, req.Msg.SessionId, userID, req.Msg.ResponseProfileId)
	if err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.UpdateSessionResponse{Session: s.sessionToProto(sess)}), nil
}

// Delete останавливает сессию (если жива) и удаляет её запись.
func (s *SessionService) Delete(ctx context.Context, req *connect.Request[v1.DeleteSessionRequest]) (*connect.Response[v1.Empty], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}

	if err := s.registry.Delete(ctx, req.Msg.SessionId, userID); err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

// maxUploadBytes — предел размера заливаемого файла: содержимое приходит в теле запроса
// целиком, поэтому ограничиваем, чтобы не исчерпать память.
const maxUploadBytes = 25 << 20 // 25 MiB

// UploadFile кладёт файл в рабочую директорию агента сессии; агент читает его по пути.
func (s *SessionService) UploadFile(ctx context.Context, req *connect.Request[v1.UploadFileRequest]) (*connect.Response[v1.UploadFileResponse], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	if len(req.Msg.Content) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("empty file"))
	}
	if len(req.Msg.Content) > maxUploadBytes {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("file exceeds %d MiB", maxUploadBytes>>20))
	}
	uploadPath, err := s.registry.UploadFile(ctx, req.Msg.SessionId, userID, req.Msg.Filename, req.Msg.Content)
	if err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.UploadFileResponse{Path: uploadPath}), nil
}

// Archive переносит сессию в архив: агент генерирует recap, brigade кладёт recap и снимок
// ленты в личную память пользователя (git), останавливает контейнер и удаляет сессию из БД.
// Чтение архива — ArchiveService.
func (s *SessionService) Archive(ctx context.Context, req *connect.Request[v1.ArchiveSessionRequest]) (*connect.Response[v1.ArchiveSessionResponse], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	sess, err := s.registry.Archive(ctx, req.Msg.SessionId, userID)
	if err != nil {
		return nil, sessionError(err)
	}
	return connect.NewResponse(&v1.ArchiveSessionResponse{Session: archivedToProto(sess)}), nil
}

// IssueStreamTicket выпускает одноразовый тикет для апгрейда WS к указанной сессии.
// Тикет привязан к пользователю и session_id; сессия проверяется на принадлежность.
func (s *SessionService) IssueStreamTicket(ctx context.Context, req *connect.Request[v1.IssueStreamTicketRequest]) (*connect.Response[v1.IssueStreamTicketResponse], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}

	// Тикет имеет смысл только для существующей сессии пользователя.
	if _, err := s.registry.Get(ctx, req.Msg.SessionId, userID); err != nil {
		return nil, sessionError(err)
	}

	if req.Msg.Scope != "" && req.Msg.Scope != "tunnel" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("unknown stream scope"))
	}
	token, err := s.tickets.IssueScoped(userID, req.Msg.SessionId, req.Msg.Scope)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.IssueStreamTicketResponse{Ticket: token}), nil
}

// ListPreviews возвращает preview-эндпоинты сессии, зарегистрированные агентом.
// Сессия проверяется на принадлежность пользователю (чужая — NotFound).
func (s *SessionService) ListPreviews(ctx context.Context, req *connect.Request[v1.ListPreviewsRequest]) (*connect.Response[v1.ListPreviewsResponse], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.registry.Get(ctx, req.Msg.SessionId, userID); err != nil {
		return nil, sessionError(err)
	}

	regs := s.previews.List(req.Msg.SessionId)
	out := make([]*v1.Preview, 0, len(regs))
	for _, reg := range regs {
		out = append(out, &v1.Preview{Port: int32(reg.Port), Name: reg.Name, Url: reg.URL})
	}
	return connect.NewResponse(&v1.ListPreviewsResponse{Previews: out}), nil
}

// requireUser извлекает аутентифицированного пользователя; иначе — Unauthenticated.
func requireUser(ctx context.Context) (string, error) {
	u, ok := auth.UserFromContext(ctx)
	if !ok {
		return "", connect.NewError(connect.CodeUnauthenticated, errors.New("auth required"))
	}
	return u.ID, nil
}

// sessionError транслирует доменные ошибки реестра/store в connect-коды.
func sessionError(err error) error {
	if errors.Is(err, session.ErrContainerLimitReached) {
		return connect.NewError(connect.CodeResourceExhausted, err)
	}
	if errors.Is(err, session.ErrExperienceUnavailable) {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	if errors.Is(err, store.ErrNotFound) {
		return connect.NewError(connect.CodeNotFound, err)
	}
	if errors.Is(err, session.ErrTeardownInProgress) ||
		errors.Is(err, session.ErrMissingResumeID) ||
		errors.Is(err, session.ErrAgentFailed) ||
		errors.Is(err, session.ErrExperienceNotIdleACP) ||
		errors.Is(err, acp.ErrSessionBusy) ||
		errors.Is(err, session.ErrReloadWhileGenerating) ||
		errors.Is(err, store.ErrSessionHistoryChanged) {
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	var rpcErr *connect.Error
	if errors.As(err, &rpcErr) {
		return connect.NewError(rpcErr.Code(), err)
	}
	if errors.Is(err, context.Canceled) {
		return connect.NewError(connect.CodeCanceled, err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return connect.NewError(connect.CodeDeadlineExceeded, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}
