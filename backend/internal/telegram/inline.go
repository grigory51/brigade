package telegram

import (
	"context"
	"log"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/grigory51/brigade/backend/internal/session"
	"github.com/grigory51/brigade/backend/internal/store"
)

const (
	inlineDebounce   = 350 * time.Millisecond
	inlineWait       = 6 * time.Second
	inlineRunTimeout = 45 * time.Second
	inlineCacheTTL   = 2 * time.Minute
	inlineCacheSize  = 32
)

// Состояние ограничено одной активацией и привязкой бота. Поля защищены Service.mu.
type inlineState struct {
	ctx     context.Context
	cancel  context.CancelFunc
	lastID  int64
	seen    []string
	pending *inlineJob
	cache   []inlineResult
}

type inlineResult struct {
	owner   int64
	prompt  string
	text    string
	expires time.Time
}

type inlineJob struct {
	owner  int64
	prompt string
	cancel context.CancelFunc
	done   chan struct{}
	text   *string // После закрытия done nil означает отмену запроса.
}

func newInlineState(parent context.Context) *inlineState {
	ctx, cancel := context.WithCancel(parent)
	return &inlineState{ctx: ctx, cancel: cancel}
}

func (s *Service) acceptInline(ctx context.Context, bot store.TelegramBot, update telegramUpdate) error {
	query := update.InlineQuery
	if !bot.Inline.Enabled || query.ID == "" || query.From.IsBot || query.From.ID <= 0 ||
		query.Offset != "" || utf8.RuneCountInString(query.Query) > 256 {
		return nil
	}
	s.mu.Lock()
	var state *inlineState
	if active := s.bots[bot.ID]; active != nil {
		state = active.inline
	}
	s.mu.Unlock()
	if state == nil {
		return nil
	}

	// За время long poll или чтения тела webhook владелец и токен могут измениться.
	current, err := s.store.GetTelegramBot(ctx, bot.ID)
	if err != nil {
		return err
	}
	if !current.Inline.Enabled || current.Token != bot.Token || current.OwnerTelegramID != query.From.ID ||
		update.UpdateID < current.UpdateOffset || ctx.Err() != nil {
		return nil
	}
	s.submitInline(state, current, update.UpdateID, *query)
	return nil
}

func (s *Service) submitInline(state *inlineState, bot store.TelegramBot, updateID int64, query telegramInlineQuery) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state.ctx.Err() != nil || updateID <= state.lastID || slices.Contains(state.seen, query.ID) {
		return
	}
	state.lastID = updateID
	if len(state.seen) == inlineCacheSize {
		state.seen = state.seen[1:]
	}
	state.seen = append(state.seen, query.ID)

	prompt := strings.TrimSpace(query.Query)
	job := state.pending
	if job != nil && (job.prompt != prompt || job.owner != query.From.ID) {
		job.cancel()
		state.pending = nil
		job = nil
	}
	if prompt == "" {
		go s.sendInline(state.ctx, bot, query.ID, "")
		return
	}
	if job == nil {
		now := time.Now()
		state.cache = slices.DeleteFunc(state.cache, func(r inlineResult) bool { return !now.Before(r.expires) })
		for _, result := range state.cache {
			if result.owner == query.From.ID && result.prompt == prompt {
				go s.sendInline(state.ctx, bot, query.ID, result.text)
				return
			}
		}
		ctx, cancel := context.WithTimeout(state.ctx, inlineRunTimeout)
		job = &inlineJob{owner: query.From.ID, prompt: prompt, cancel: cancel, done: make(chan struct{})}
		state.pending = job
		go s.runInline(ctx, state, bot, job)
	}
	// Повтор с новым query_id ожидает тот же результат со своим сроком ответа.
	go func() {
		select {
		case <-state.ctx.Done():
			return
		case <-job.done:
			if job.text != nil {
				s.sendInline(state.ctx, bot, query.ID, *job.text)
			}
		case <-time.After(inlineWait):
			s.sendInline(state.ctx, bot, query.ID, "")
		}
	}()
}

func (s *Service) runInline(ctx context.Context, state *inlineState, bot store.TelegramBot, job *inlineJob) {
	defer job.cancel()
	defer close(job.done)
	select {
	case <-ctx.Done():
		return
	case <-time.After(inlineDebounce):
	}

	var text string
	if ctx.Err() == nil {
		instruction := bot.Inline.Instruction
		if instruction == "" {
			instruction = "Ты пишешь сообщение для Telegram Inline. Собеседник увидит только твой ответ, но не исходный запрос. " +
				"Отвечай кратко. Включай в ответ достаточно контекста, чтобы было понятно, о чём речь. " +
				"Пример запроса: Столица Мадагаскара? Пример ответа: Столица Мадагаскара — Антананариву. " +
				"Если просят написать или перевести сообщение, верни только готовый текст. Не используй разметку, инструменты и файлы."
		}
		answer, err := s.registry.RunOneShot(ctx, session.OneShotRequest{
			UserID: bot.UserID, AgentType: bot.AgentType, AuthProfile: bot.AuthProfile, Image: bot.Image,
			ModelID: bot.Inline.ModelID, Instruction: instruction, Prompt: job.prompt,
		})
		if err == nil && ctx.Err() == nil {
			text = strings.TrimSpace(answer)
			if utf8.RuneCountInString(text) > 4096 {
				text = string([]rune(text)[:4095]) + "…"
			}
		} else if ctx.Err() == nil {
			log.Printf("telegram: inline @%s: generation failed", bot.Username)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if state.pending != job {
		return
	}
	state.pending = nil
	if ctx.Err() != nil {
		return
	}
	job.text = &text
	if text == "" {
		return
	}
	if len(state.cache) == inlineCacheSize {
		state.cache = state.cache[1:]
	}
	state.cache = append(state.cache, inlineResult{
		owner: job.owner, prompt: job.prompt, text: text, expires: time.Now().Add(inlineCacheTTL),
	})
}

func (s *Service) sendInline(parent context.Context, bot store.TelegramBot, queryID, text string) {
	if parent.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	if err := s.api.answerInlineQuery(ctx, bot.Token, queryID, text); err != nil && parent.Err() == nil {
		log.Printf("telegram: answer inline @%s: %v", bot.Username, err)
	}
}
