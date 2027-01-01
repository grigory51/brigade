package connectsvc

import (
	"context"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"

	v1 "github.com/grigory51/brigade/backend/gen/go/brigade/v1"
	"github.com/grigory51/brigade/backend/internal/store"
	telegramsvc "github.com/grigory51/brigade/backend/internal/telegram"
)

type TelegramService struct {
	telegram *telegramsvc.Service
}

func NewTelegramService(service *telegramsvc.Service) *TelegramService {
	return &TelegramService{telegram: service}
}

func (s *TelegramService) ListBots(ctx context.Context, _ *connect.Request[v1.Empty]) (*connect.Response[v1.ListTelegramBotsResponse], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	bots, err := s.telegram.List(ctx, userID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	out := make([]*v1.TelegramBot, 0, len(bots))
	for _, bot := range bots {
		out = append(out, telegramBotToProto(bot))
	}
	return connect.NewResponse(&v1.ListTelegramBotsResponse{Bots: out, Mode: s.telegram.Mode()}), nil
}

func (s *TelegramService) GetInlineModels(ctx context.Context, req *connect.Request[v1.GetInlineModelsRequest]) (*connect.Response[v1.GetSessionModelsResponse], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	options, err := s.telegram.InlineModels(ctx, userID, req.Msg.AgentType, req.Msg.AuthProfile, req.Msg.Image)
	if err != nil {
		return nil, sessionError(err)
	}
	return modelChoices(configOptionsToProto(options)), nil
}

func (s *TelegramService) SaveBot(ctx context.Context, req *connect.Request[v1.SaveTelegramBotRequest]) (*connect.Response[v1.TelegramBot], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	bot, err := telegramBotFromProto(req.Msg)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	saved, err := s.telegram.Save(ctx, userID, bot)
	if err != nil {
		code := connect.CodeInvalidArgument
		if errors.Is(err, store.ErrNotFound) {
			code = connect.CodeNotFound
		}
		return nil, connect.NewError(code, err)
	}
	return connect.NewResponse(telegramBotToProto(saved)), nil
}

func (s *TelegramService) SendDraft(ctx context.Context, req *connect.Request[v1.SendTelegramDraftRequest]) (*connect.Response[v1.Empty], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.telegram.SendDraft(ctx, userID, req.Msg.SessionId, req.Msg.MessageId, req.Msg.ReplyToMessageId); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

func (s *TelegramService) GetBusinessPhoto(ctx context.Context, req *connect.Request[v1.GetTelegramBusinessPhotoRequest]) (*connect.Response[v1.GetTelegramBusinessPhotoResponse], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	data, contentType, err := s.telegram.BusinessPhoto(ctx, userID, req.Msg.SessionId, req.Msg.MessageId)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewResponse(&v1.GetTelegramBusinessPhotoResponse{Data: data, ContentType: contentType}), nil
}

func (s *TelegramService) DeleteBot(ctx context.Context, req *connect.Request[v1.TelegramBotRequest]) (*connect.Response[v1.Empty], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.telegram.Delete(ctx, userID, req.Msg.Id); err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	return connect.NewResponse(&v1.Empty{}), nil
}

func (s *TelegramService) CreateBindingLink(ctx context.Context, req *connect.Request[v1.TelegramBotRequest]) (*connect.Response[v1.TelegramBindingLink], error) {
	userID, err := requireUser(ctx)
	if err != nil {
		return nil, err
	}
	url, expires, err := s.telegram.BindingLink(ctx, userID, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	return connect.NewResponse(&v1.TelegramBindingLink{Url: url, ExpiresAt: expires.Unix()}), nil
}

func telegramBotFromProto(req *v1.SaveTelegramBotRequest) (store.TelegramBot, error) {
	in := req.Bot
	if in == nil {
		return store.TelegramBot{}, errors.New("telegram bot required")
	}
	bot := store.TelegramBot{
		ID: in.Id, Token: req.Token, AgentType: in.AgentType, AuthProfile: in.AuthProfile,
		Image: in.Image, McpServers: in.McpServerIds,
		SessionMode: store.TelegramSessionMode(in.SessionMode), NewSessionAction: store.TelegramNewSessionAction(in.NewSessionAction),
		SendDelaySeconds: -1,
		PreserveInline:   in.Inline == nil,
	}
	if in.SendDelaySeconds != nil {
		if *in.SendDelaySeconds != 0 && *in.SendDelaySeconds != 5 && *in.SendDelaySeconds != 10 {
			return store.TelegramBot{}, errors.New("telegram: invalid send delay")
		}
		bot.SendDelaySeconds = int32(*in.SendDelaySeconds)
	}
	if inline := in.Inline; inline != nil {
		bot.Inline = store.TelegramInlineSettings{
			Enabled:     inline.Enabled,
			ModelID:     strings.TrimSpace(inline.ModelId),
			Instruction: strings.TrimSpace(inline.Instruction),
		}
		if len(bot.Inline.ModelID) > 128 || strings.ContainsFunc(bot.Inline.ModelID, unicode.IsControl) {
			return store.TelegramBot{}, errors.New("telegram: ID модели Inline должен быть не длиннее 128 байт и без управляющих символов")
		}
		if utf8.RuneCountInString(bot.Inline.Instruction) > 2000 {
			return store.TelegramBot{}, errors.New("telegram: инструкция Inline должна содержать не более 2000 символов")
		}
	}
	return bot, nil
}

func telegramBotToProto(bot store.TelegramBot) *v1.TelegramBot {
	delay := uint32(bot.SendDelaySeconds)
	return &v1.TelegramBot{
		Id: bot.ID, Username: bot.Username, Name: bot.Name, TokenSet: bot.Token != "",
		OwnerConnected: bot.OwnerTelegramID != 0, OwnerUsername: bot.OwnerTelegramUsername,
		AgentType: bot.AgentType, AuthProfile: bot.AuthProfile, Image: bot.Image,
		McpServerIds: bot.McpServers, SupportsGuestQueries: bot.SupportsGuestQueries,
		HasTopicsEnabled: bot.HasTopicsEnabled,
		SessionMode:      string(bot.SessionMode), NewSessionAction: string(bot.NewSessionAction),
		BusinessConnected: bot.BusinessEnabled && bot.OwnerTelegramID != 0 && bot.BusinessOwnerID == bot.OwnerTelegramID,
		BusinessCanReply:  bot.BusinessEnabled && bot.BusinessCanReply && bot.OwnerTelegramID != 0 && bot.BusinessOwnerID == bot.OwnerTelegramID,
		SendDelaySeconds:  &delay,
		Inline: &v1.TelegramInlineSettings{
			Enabled: bot.Inline.Enabled, ModelId: bot.Inline.ModelID, Instruction: bot.Inline.Instruction,
		},
	}
}
