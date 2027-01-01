package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestTelegramStore(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	bot := TelegramBot{
		ID: "bot-1", UserID: "u1", Token: "secret", TelegramID: 42,
		Username: "brigade_bot", Name: "Brigade", AgentType: "codex",
		AuthProfile: "chatgpt", McpServers: []string{"mcp-1", "mcp-2"}, CreatedAt: time.Now(),
		SendDelaySeconds: 10,
		Inline:           TelegramInlineSettings{Enabled: true, ModelID: "test-model", Instruction: "Ответь кратко."},
	}
	if err := st.SaveTelegramBot(ctx, bot); err != nil {
		t.Fatalf("SaveTelegramBot: %v", err)
	}
	got, err := st.GetTelegramBot(ctx, bot.ID)
	if err != nil || got.Token != bot.Token || len(got.McpServers) != 2 || got.SendDelaySeconds != 10 || got.Inline != bot.Inline {
		t.Fatalf("GetTelegramBot: %+v, %v", got, err)
	}
	if got.SessionMode != TelegramSessionThreads || got.NewSessionAction != TelegramNewSessionArchive {
		t.Fatalf("legacy defaults changed: %+v", got)
	}
	if err := st.SetTelegramBusinessConnection(ctx, bot.ID, "business-1", 42, true, true); err != nil {
		t.Fatal(err)
	}
	got, err = st.GetTelegramBot(ctx, bot.ID)
	if err != nil || got.BusinessConnectionID != "business-1" || !got.BusinessEnabled || !got.BusinessCanReply {
		t.Fatalf("business connection on ordinary bot: %+v, %v", got, err)
	}
	bot.SessionMode, bot.NewSessionAction = TelegramSessionChat, TelegramNewSessionDelete
	if err := st.SaveTelegramBot(ctx, bot); err != nil {
		t.Fatal(err)
	}
	got, err = st.GetTelegramBot(ctx, bot.ID)
	if err != nil || got.SessionMode != TelegramSessionChat || got.NewSessionAction != TelegramNewSessionDelete {
		t.Fatalf("mode not persisted: %+v, %v", got, err)
	}
	bot.SessionMode = "invalid"
	if err := st.SaveTelegramBot(ctx, bot); err == nil {
		t.Fatal("invalid session mode accepted")
	}
	bot.SessionMode, bot.NewSessionAction = TelegramSessionChat, "invalid"
	if err := st.SaveTelegramBot(ctx, bot); err == nil {
		t.Fatal("invalid reset action accepted")
	}

	inserted, err := st.InsertTelegramUpdate(ctx, bot.ID, 7, `{"update_id":7}`)
	if err != nil || !inserted {
		t.Fatalf("InsertTelegramUpdate: inserted=%v err=%v", inserted, err)
	}
	inserted, err = st.InsertTelegramUpdate(ctx, bot.ID, 7, `{"update_id":7}`)
	if err != nil || inserted {
		t.Fatalf("duplicate update: inserted=%v err=%v", inserted, err)
	}
	if err := st.SetTelegramUpdatePayload(ctx, bot.ID, 7, `{"update_id":7,"brigade_guest_inline_message_id":"inline"}`); err != nil {
		t.Fatalf("SetTelegramUpdatePayload: %v", err)
	}
	if err := st.SetTelegramUpdateState(ctx, bot.ID, 7, "ready", "answer", ""); err != nil {
		t.Fatalf("SetTelegramUpdateState: %v", err)
	}
	updates, err := st.ListTelegramUpdates(ctx, bot.ID, "ready")
	if err != nil || len(updates) != 1 || updates[0].Response != "answer" || !strings.Contains(updates[0].Payload, `"brigade_guest_inline_message_id":"inline"`) {
		t.Fatalf("ListTelegramUpdates: %+v, %v", updates, err)
	}
	if err := st.DeleteTelegramUpdate(ctx, bot.ID, 7); err != nil {
		t.Fatalf("DeleteTelegramUpdate: %v", err)
	}
	if err := st.SetTelegramUpdateOffset(ctx, bot.ID, 8); err != nil {
		t.Fatal(err)
	}
	inserted, err = st.InsertTelegramUpdate(ctx, bot.ID, 7, `{"update_id":7}`)
	if err != nil || inserted {
		t.Fatalf("completed update replayed after inbox cleanup: inserted=%v err=%v", inserted, err)
	}

	conversation := TelegramConversation{BotID: bot.ID, Scope: "chat", ChatID: -100, ThreadID: 9, SessionID: "session-1"}
	if err := st.SetTelegramConversation(ctx, conversation); err != nil {
		t.Fatalf("SetTelegramConversation: %v", err)
	}
	gotConversation, err := st.TelegramConversation(ctx, bot.ID, "chat", -100, 9)
	if err != nil || gotConversation.SessionID != conversation.SessionID {
		t.Fatalf("TelegramConversation: %+v, %v", gotConversation, err)
	}
	if err := st.DeleteTelegramBot(ctx, "u1", bot.ID); err != nil {
		t.Fatalf("DeleteTelegramBot: %v", err)
	}
	if _, err := st.TelegramConversation(ctx, bot.ID, "chat", -100, 9); !errors.Is(err, ErrNotFound) {
		t.Fatalf("conversation must cascade with bot: %v", err)
	}
}

func TestTelegramInlineSettings(t *testing.T) {
	ctx := t.Context()
	st := openTestStore(t)
	_, err := st.DB().ExecContext(ctx, `INSERT INTO telegram_bots
		(id, user_id, token, telegram_id, username, name, agent_type, created_at, updated_at)
		VALUES ('bot', 'u1', 'token', 42, 'bot', 'Bot', 'codex', 0, 0)`)
	if err != nil {
		t.Fatal(err)
	}
	bot, err := st.GetTelegramBot(ctx, "bot")
	if err != nil || bot.Inline != (TelegramInlineSettings{}) {
		t.Fatalf("legacy inline defaults: %+v, %v", bot.Inline, err)
	}
	want := TelegramInlineSettings{Enabled: true, ModelID: "model", Instruction: "Кратко.\nПо-русски."}
	bot.Inline = want
	if err := st.SaveTelegramBot(ctx, bot); err != nil {
		t.Fatal(err)
	}
	bot.Inline = TelegramInlineSettings{}
	bot.PreserveInline = true
	bot.SendDelaySeconds = 10
	if err := st.SaveTelegramBot(ctx, bot); err != nil {
		t.Fatal(err)
	}
	bots, err := st.ListTelegramBots(ctx, bot.UserID)
	if err != nil || len(bots) != 1 || bots[0].Inline != want || bots[0].SendDelaySeconds != 10 {
		t.Fatalf("legacy update: %+v, %v", bots, err)
	}
	bot.PreserveInline = false
	if err := st.SaveTelegramBot(ctx, bot); err != nil {
		t.Fatal(err)
	}
	bots, err = st.ListAllTelegramBots(ctx)
	if err != nil || len(bots) != 1 || bots[0].Inline != (TelegramInlineSettings{}) {
		t.Fatalf("explicit inline reset: %+v, %v", bots, err)
	}
}
