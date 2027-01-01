package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/grigory51/brigade/backend/internal/session"
	"github.com/grigory51/brigade/backend/internal/store"
)

type inlineTestRegistry struct {
	sessionRegistry
	run func(context.Context, session.OneShotRequest) (string, error)
}

func (r inlineTestRegistry) RunOneShot(ctx context.Context, req session.OneShotRequest) (string, error) {
	return r.run(ctx, req)
}

type inlineAnswer struct {
	id   string
	text string
}

func captureInline(t *testing.T, s *Service) <-chan inlineAnswer {
	t.Helper()
	answers := make(chan inlineAnswer, 64)
	s.api.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		response := `{"ok":true,"result":true}`
		switch r.URL.Path {
		case "/bottoken/getMe":
			response = `{"ok":true,"result":{"id":1,"is_bot":true,"username":"brigade"}}`
		case "/bottoken/setWebhook", "/bottoken/deleteWebhook":
		case "/bottoken/answerInlineQuery":
			var body struct {
				ID       string           `json:"inline_query_id"`
				Personal bool             `json:"is_personal"`
				Cache    *int             `json:"cache_time"`
				Results  []map[string]any `json:"results"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				return nil, err
			}
			if !body.Personal || body.Cache == nil || *body.Cache != 0 || body.Results == nil || len(body.Results) > 1 {
				t.Errorf("unsafe inline response: %+v", body)
			}
			answer := inlineAnswer{id: body.ID}
			if len(body.Results) == 1 {
				article := body.Results[0]
				content, _ := article["input_message_content"].(map[string]any)
				preview, _ := content["link_preview_options"].(map[string]any)
				answer.text, _ = content["message_text"].(string)
				if article["type"] != "article" || article["url"] != nil || article["reply_markup"] != nil ||
					article["description"] != answer.text || answer.text == "" || len(content) != 2 || preview["is_disabled"] != true {
					t.Errorf("unsafe article: %v", article)
				}
			}
			answers <- answer
		default:
			t.Errorf("unexpected Telegram request: %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
	})
	return answers
}

func TestInlineSubscriptions(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		api := newBotAPI()
		api.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var body struct {
				Updates []string `json:"allowed_updates"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				return nil, err
			}
			if slices.Contains(body.Updates, "inline_query") != enabled || !slices.Contains(body.Updates, "business_message") ||
				!slices.Contains(body.Updates, "guest_message") || !slices.Contains(body.Updates, "message") {
				t.Errorf("%s: %v", r.URL.Path, body.Updates)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":[]}`))}, nil
		})
		if _, err := api.getUpdates(t.Context(), "token", 0, enabled); err != nil {
			t.Fatal(err)
		}
		if err := api.setWebhook(t.Context(), "token", "https://example.org", "secret", enabled); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInlineModelsRejectRemovedConnection(t *testing.T) {
	s, _, bot := telegramModeFixture(t, store.TelegramSessionChat, store.TelegramNewSessionArchive)
	if _, err := s.InlineModels(t.Context(), bot.UserID, "claude-code", "removed", ""); err == nil {
		t.Fatal("missing connection silently replaced by legacy Claude token")
	}
}

func TestInlineWebhookOwnerAndSave(t *testing.T) {
	s, _, bot := telegramModeFixture(t, store.TelegramSessionChat, store.TelegramNewSessionArchive)
	s.mode = "webhook"
	s.busy[bot.ID] = true
	answers := captureInline(t, s)
	calls := make(chan session.OneShotRequest, 8)
	s.registry = inlineTestRegistry{run: func(_ context.Context, req session.OneShotRequest) (string, error) {
		calls <- req
		return "<b>Ответ</b> [текст](https://example.org)", nil
	}}
	bot.AuthProfile = "api-key"
	bot.Inline = store.TelegramInlineSettings{Enabled: true, ModelID: " model ", Instruction: " style "}
	saved, err := s.Save(t.Context(), bot.UserID, bot)
	if err != nil || !saved.Inline.Enabled || saved.Inline.ModelID != "model" || saved.Inline.Instruction != "style" {
		t.Fatalf("save inline: %+v, %v", saved.Inline, err)
	}
	bot.Inline = store.TelegramInlineSettings{}
	bot.PreserveInline = true
	if _, err := s.Save(t.Context(), bot.UserID, bot); err != nil {
		t.Fatal(err)
	}
	delete(s.again, bot.ID)
	send := func(id, owner int) {
		t.Helper()
		payload := fmt.Sprintf(`{"update_id":%d,"inline_query":{"id":"q%d","query":" текст ","from":{"id":%d}}}`, id, id, owner)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/telegram/"+bot.ID, strings.NewReader(payload))
		r.Header.Set("X-Telegram-Bot-Api-Secret-Token", s.webhookSecret(bot.ID, bot.Token))
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("webhook: %d %s", w.Code, w.Body)
		}
	}
	send(1, 0)
	send(2, 77)
	send(3, 42)
	send(3, 42)
	send(4, 77)
	select {
	case answer := <-answers:
		if answer.id != "q3" || answer.text != "<b>Ответ</b> [текст](https://example.org)" {
			t.Fatalf("wrong answer: %+v", answer)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("inline blocked by busy worker or webhook cancellation")
	}

	if len(calls) != 1 {
		t.Fatalf("one-shot calls: %d", len(calls))
	}
	if req := <-calls; req.UserID != bot.UserID || req.AgentType != bot.AgentType || req.AuthProfile != bot.AuthProfile ||
		req.ModelID != "model" || req.Instruction != "style" || req.Prompt != "текст" {
		t.Fatalf("wrong request: %+v", req)
	}
	send(5, 77)
	if s.again[bot.ID] {
		t.Fatal("inline kicked the durable worker")
	}
	state := s.bots[bot.ID].inline
	bot.PreserveInline = false
	if _, err := s.Save(t.Context(), bot.UserID, bot); err != nil {
		t.Fatal(err)
	}
	if state.ctx.Err() == nil || s.bots[bot.ID].inline != nil {
		t.Fatal("disabled inline retained the previous activation")
	}
	send(6, 42)
	current, err := s.store.GetTelegramBot(t.Context(), bot.ID)
	if err != nil || current.UpdateOffset != 7 || current.Inline.Enabled || len(calls) != 0 || len(answers) != 0 {
		t.Fatalf("offset=%d enabled=%v calls=%d answers=%d err=%v", current.UpdateOffset, current.Inline.Enabled, len(calls), len(answers), err)
	}
	if queued, err := s.store.ListTelegramUpdates(t.Context(), bot.ID, "queued"); err != nil || len(queued) != 0 {
		t.Fatalf("inline in durable inbox: %v, %v", queued, err)
	}
}

func TestInlineConcurrentActivation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(nil, nil, nil, "webhook", "", nil)
		t.Cleanup(s.Close)
		bot := store.TelegramBot{ID: "bot", Token: "old"}
		s.busy[bot.ID] = true
		s.api.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/botold/setWebhook" {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":true}`))}, nil
		})
		done := make(chan error, 1)
		go func(old store.TelegramBot) { done <- s.activate(old) }(bot)
		synctest.Wait()
		bot.Token, bot.Inline.Enabled = "new", true
		if err := s.activate(bot); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(done) != 1 || !errors.Is(<-done, context.Canceled) {
			t.Fatal("previous activation not canceled")
		}
		if active := s.bots[bot.ID]; active == nil || active.inline == nil || active.inline.ctx.Err() != nil {
			t.Fatal("previous activation invalidated current inline state")
		}
	})
}

func TestInlinePollRechecksOwner(t *testing.T) {
	s, _, bot := telegramModeFixture(t, store.TelegramSessionChat, store.TelegramNewSessionArchive)
	bot.Inline.Enabled = true
	if err := s.store.SaveTelegramBot(t.Context(), bot); err != nil {
		t.Fatal(err)
	}
	active := newInlineState(s.ctx)
	s.bots[bot.ID] = &botRuntime{ctx: active.ctx, cancel: active.cancel, inline: active}
	s.busy[bot.ID] = true
	s.registry = inlineTestRegistry{run: func(_ context.Context, req session.OneShotRequest) (string, error) {
		if req.Prompt != "new" {
			t.Errorf("unauthorized prompt: %s", req.Prompt)
		}
		return req.Prompt, nil
	}}
	answers := captureInline(t, s)
	api := s.api.http.Transport
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	polls := 0
	s.api.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/getUpdates") {
			return api.RoundTrip(r)
		}
		polls++
		if polls > 1 {
			cancel()
			return nil, context.Canceled
		}
		if err := s.store.BindTelegramOwner(ctx, bot.ID, 77, "new"); err != nil {
			t.Fatal(err)
		}
		response := `{"ok":true,"result":[
			{"update_id":1,"inline_query":{"id":"a","from":{"id":77},"query":"new"}},
			{"update_id":2,"inline_query":{"id":"b","from":{"id":42},"query":"old"}}
		]}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
	})
	s.poll(ctx, bot.ID)
	select {
	case answer := <-answers:
		if answer != (inlineAnswer{id: "a", text: "new"}) {
			t.Fatalf("wrong owner: %+v", answer)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("new owner received no response")
	}
	current, err := s.store.GetTelegramBot(t.Context(), bot.ID)
	if err != nil || current.UpdateOffset != 3 || s.again[bot.ID] {
		t.Fatalf("poll offset=%d kicked=%v err=%v", current.UpdateOffset, s.again[bot.ID], err)
	}
}

func inlineFixture(t *testing.T, run func(context.Context, session.OneShotRequest) (string, error)) (*Service, func(int64, string), <-chan inlineAnswer) {
	t.Helper()
	s := New(nil, nil, nil, "poll", "", nil)
	t.Cleanup(s.Close)
	s.registry = inlineTestRegistry{run: run}
	bot := store.TelegramBot{ID: "bot", Token: "token", OwnerTelegramID: 42, Inline: store.TelegramInlineSettings{Enabled: true}}
	active := newInlineState(s.ctx)
	s.bots[bot.ID] = &botRuntime{ctx: active.ctx, cancel: active.cancel, inline: active}
	submit := func(id int64, prompt string) {
		s.submitInline(active, bot, id, telegramInlineQuery{
			ID: fmt.Sprint(id), Query: prompt, From: telegramUser{ID: bot.OwnerTelegramID},
		})
	}
	return s, submit, captureInline(t, s)
}

func TestInlineDefaultInstruction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := make(chan session.OneShotRequest, 1)
		_, submit, _ := inlineFixture(t, func(_ context.Context, req session.OneShotRequest) (string, error) {
			requests <- req
			return "ok", nil
		})
		submit(1, "Столица Мадагаскара?")
		time.Sleep(inlineDebounce)
		synctest.Wait()
		if len(requests) != 1 {
			t.Fatal("expected one inline request")
		}
		req := <-requests
		if req.Prompt != "Столица Мадагаскара?" || !strings.Contains(req.Instruction, "Telegram Inline") ||
			!strings.Contains(req.Instruction, "Столица Мадагаскара — Антананариву.") {
			t.Fatal("expected a standalone answer example in the default instruction")
		}
	})
}

func TestInlineDebounceAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan string, 4)
		canceled := make(chan string, 4)
		s, submit, answers := inlineFixture(t, func(ctx context.Context, req session.OneShotRequest) (string, error) {
			started <- req.Prompt
			<-ctx.Done()
			canceled <- req.Prompt
			return "obsolete", nil
		})
		submit(1, "a")
		submit(2, "ab")
		submit(2, "duplicate")
		synctest.Wait()
		if len(started) != 0 {
			t.Fatal("started before debounce")
		}
		time.Sleep(inlineDebounce)
		synctest.Wait()
		if len(started) != 1 || <-started != "ab" {
			t.Fatal("wrong debounced request")
		}
		submit(3, "abc")
		time.Sleep(inlineDebounce)
		synctest.Wait()
		if len(canceled) != 1 || <-canceled != "ab" || len(started) != 1 || <-started != "abc" {
			t.Fatal("new prompt did not replace the previous run")
		}
		s.deactivate("bot")
		synctest.Wait()
		if len(canceled) != 1 || <-canceled != "abc" || len(answers) != 0 {
			t.Fatal("deactivation did not cancel inline")
		}
	})
}

func TestInlineSlowRetryAndCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := make(chan string, 4)
		finish := make(chan struct{})
		_, submit, answers := inlineFixture(t, func(ctx context.Context, req session.OneShotRequest) (string, error) {
			calls <- req.Prompt
			select {
			case <-finish:
				return strings.Repeat("я", 4100), nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		})
		submit(1, "same")
		time.Sleep(inlineWait)
		synctest.Wait()
		if len(answers) != 1 || <-answers != (inlineAnswer{id: "1"}) {
			t.Fatal("slow query should yield no selectable article")
		}
		submit(2, "same ")
		close(finish)
		synctest.Wait()
		if len(answers) != 1 || len(calls) != 1 {
			t.Fatal("retry did not reuse pending result")
		}
		result := <-answers
		if result.id != "2" || utf8.RuneCountInString(result.text) != 4096 || !strings.HasSuffix(result.text, "…") {
			t.Fatalf("invalid result for retry: %s (%d bytes)", result.id, len(result.text))
		}
		submit(3, "same")
		synctest.Wait()
		if len(answers) != 1 || (<-answers).text != result.text || len(calls) != 1 {
			t.Fatal("missing cached answer")
		}
		time.Sleep(inlineCacheTTL)
		submit(4, "same")
		time.Sleep(inlineDebounce)
		synctest.Wait()
		if len(calls) != 2 || len(answers) != 1 {
			t.Fatal("stale answer after TTL")
		}
	})
}

func TestInlineRunTimeoutAndFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		_, submit, answers := inlineFixture(t, func(ctx context.Context, req session.OneShotRequest) (string, error) {
			calls++
			switch calls {
			case 1:
				<-ctx.Done()
				if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
					t.Errorf("unexpected cancellation: %v", ctx.Err())
				}
				return "late", nil
			case 2:
				return "sensitive output", errors.New("private error")
			default:
				return "ok", nil
			}
		})
		submit(1, "retry")
		time.Sleep(inlineRunTimeout)
		synctest.Wait()
		submit(2, "retry")
		time.Sleep(inlineDebounce)
		synctest.Wait()
		submit(3, "retry")
		time.Sleep(inlineDebounce)
		synctest.Wait()
		if calls != 3 || len(answers) != 3 || <-answers != (inlineAnswer{id: "1"}) ||
			<-answers != (inlineAnswer{id: "2"}) || <-answers != (inlineAnswer{id: "3", text: "ok"}) {
			t.Fatalf("timeout or failed request was reused: calls=%d", calls)
		}
	})
}

func TestInlineCacheBoundAndQueryID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		s, submit, answers := inlineFixture(t, func(_ context.Context, req session.OneShotRequest) (string, error) {
			calls++
			return req.Prompt, nil
		})
		for i := int64(1); i <= inlineCacheSize+1; i++ {
			submit(i, fmt.Sprint(i))
			time.Sleep(inlineDebounce)
			synctest.Wait()
		}
		state := s.bots["bot"].inline
		s.submitInline(state, store.TelegramBot{}, inlineCacheSize+2, telegramInlineQuery{
			ID: "2", Query: "duplicate", From: telegramUser{ID: 42},
		})
		time.Sleep(inlineDebounce)
		synctest.Wait()
		if len(state.cache) != inlineCacheSize || len(answers) != inlineCacheSize+1 {
			t.Fatalf("cache=%d answers=%d", len(state.cache), len(answers))
		}
		submit(inlineCacheSize+3, "1")
		time.Sleep(inlineDebounce)
		synctest.Wait()
		if calls != inlineCacheSize+2 {
			t.Fatalf("oldest entry not evicted: calls=%d", calls)
		}
	})
}
