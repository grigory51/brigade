package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"reflect"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/grigory51/brigade/backend/internal/agui"
	"github.com/grigory51/brigade/backend/internal/eventlog"
)

type summaryTestAgent struct {
	acpsdk.Agent
	respond func() (acpsdk.PromptResponse, error)
}

func (a *summaryTestAgent) Prompt(context.Context, acpsdk.PromptRequest) (acpsdk.PromptResponse, error) {
	return a.respond()
}

func TestSummarizePreservesTransportBinding(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "failure"}[fail], func(t *testing.T) {
			clientPipe, agentPipe := net.Pipe()
			defer clientPipe.Close()
			defer agentPipe.Close()
			c := &Client{sessionID: "session"}
			var events []agui.Event
			sink := func(event agui.Event) error { events = append(events, event); return nil }
			c.Bind(sink, nil)
			mock := &summaryTestAgent{respond: func() (acpsdk.PromptResponse, error) {
				// Переподключение транспорта во время recap не должно перехватить ответ.
				c.Bind(sink, nil)
				c.emit(agui.Event{Type: agui.EventTextMessageContent, MessageID: "summary", Delta: "Краткое описание"})
				if fail {
					return acpsdk.PromptResponse{}, errors.New("agent failed")
				}
				return acpsdk.PromptResponse{StopReason: acpsdk.StopReasonEndTurn}, nil
			}}
			acpsdk.NewAgentSideConnection(mock, agentPipe, agentPipe)
			c.conn = acpsdk.NewClientSideConnection(c, clientPipe, clientPipe)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			text, err := c.Summarize(ctx, "Summarize")
			if (err != nil) != fail || (!fail && text != "Краткое описание") {
				t.Fatalf("summary=%q err=%v", text, err)
			}
			if len(events) != 0 {
				t.Fatalf("summary leaked to transport: %+v", events)
			}
			c.emit(agui.Event{Type: agui.EventTextMessageContent, MessageID: "next", Delta: "Следующий ответ"})
			if len(events) != 1 || events[0].MessageID != "next" {
				t.Fatalf("transport binding lost: %+v", events)
			}
		})
	}
}

func TestSessionMetaAppendsSystemPrompt(t *testing.T) {
	meta := sessionMeta([]string{"/plugin"}, "guest instructions")
	prompt, ok := meta["systemPrompt"].(map[string]any)
	if !ok || prompt["append"] != "guest instructions" {
		t.Fatalf("systemPrompt: %#v", meta["systemPrompt"])
	}
	claude := meta["claudeCode"].(map[string]any)
	options := claude["options"].(map[string]any)
	plugins := options["plugins"].([]map[string]any)
	if len(plugins) != 1 || plugins[0]["path"] != "/plugin" {
		t.Fatalf("plugins: %#v", plugins)
	}
}

func TestSelectHasFullAccessValues(t *testing.T) {
	values := acpsdk.SessionConfigSelectOptionsUngrouped{
		{Name: "Agent", Value: "agent"},
		{Name: "Agent full access", Value: "agent-full-access"},
	}
	options := acpsdk.SessionConfigSelectOptions{Ungrouped: &values}
	if !SelectHasValue(options, "agent-full-access") || SelectHasValue(options, "bypassPermissions") {
		t.Fatalf("unexpected full-access options: %+v", options)
	}
}

func TestSessionInfoUpdatePublishesMeaningfulTitle(t *testing.T) {
	title := "  Починить авторизацию  "
	c := &Client{}
	events := c.translateUpdate(acpsdk.SessionUpdate{SessionInfoUpdate: &acpsdk.SessionSessionInfoUpdate{Title: &title}})
	if len(events) != 1 || c.sessionTitle != "Починить авторизацию" {
		t.Fatalf("events=%+v title=%q", events, c.sessionTitle)
	}
	untitled := "Untitled"
	if got := c.translateUpdate(acpsdk.SessionUpdate{SessionInfoUpdate: &acpsdk.SessionSessionInfoUpdate{Title: &untitled}}); len(got) != 0 {
		t.Fatalf("Untitled опубликован: %+v", got)
	}
}

func TestFallbackTitleDoesNotReplaceAgentTitle(t *testing.T) {
	c := &Client{}
	c.publishFallbackTitle("  Первый вопрос  ")
	if got := c.SessionTitle(); got != "Первый вопрос" {
		t.Fatalf("fallback title = %q", got)
	}
	c.publishFallbackTitle("Второй вопрос")
	if got := c.SessionTitle(); got != "Первый вопрос" {
		t.Fatalf("fallback title replaced = %q", got)
	}

	agentTitle := "Название от агента"
	c = &Client{}
	c.translateUpdate(acpsdk.SessionUpdate{SessionInfoUpdate: &acpsdk.SessionSessionInfoUpdate{Title: &agentTitle}})
	c.publishFallbackTitle("Первый вопрос")
	if got := c.SessionTitle(); got != agentTitle {
		t.Fatalf("agent title replaced = %q", got)
	}
}

func TestBindReplaySendsBaseSnapshotThenActiveTurn(t *testing.T) {
	c := &Client{
		promptActive:     true,
		turnHistoryStart: 3,
		history: []agui.Event{
			{Type: agui.EventTextMessageStart, MessageID: "user", Role: "user"},
			{Type: agui.EventTextMessageContent, MessageID: "user", Delta: "Вопрос"},
			{Type: agui.EventTextMessageEnd, MessageID: "user"},
			{Type: agui.EventTextMessageStart, MessageID: "answer", Role: "assistant"},
			{Type: agui.EventTextMessageContent, MessageID: "answer", Delta: "Начало ответа"},
		},
	}
	var events []agui.Event
	unbind := c.BindReplay(func(event agui.Event) error {
		events = append(events, event)
		return nil
	}, nil)
	defer unbind()

	if len(events) != 3 || events[0].Type != agui.EventMessagesSnapshot || events[1].Type != agui.EventTextMessageStart || events[2].Delta != "Начало ответа" {
		t.Fatalf("events = %+v", events)
	}
	snapshot, err := json.Marshal(events[0].Messages)
	if err != nil || !bytes.Contains(snapshot, []byte(`"content":"Вопрос"`)) || bytes.Contains(snapshot, []byte("Начало ответа")) {
		t.Fatalf("snapshot = %s, err=%v", snapshot, err)
	}
}

func TestBindReplaySlowSinkAllowsReadsBeforeLiveDelivery(t *testing.T) {
	c := &Client{}
	ctx := t.Context()
	if err := c.SessionUpdate(ctx, acpsdk.SessionNotification{Update: agentMessageChunk("answer", "before")}); err != nil {
		t.Fatal(err)
	}
	blocked, release := context.WithCancel(ctx)
	defer release()
	inSnapshot := make(chan struct{})
	frames := make(chan agui.Event, 8)
	bound := make(chan func(), 1)
	go func() {
		bound <- c.BindReplay(func(evt agui.Event) error {
			if evt.Type == agui.EventMessagesSnapshot {
				close(inSnapshot)
				<-blocked.Done()
			}
			frames <- evt
			return nil
		}, nil)
	}()
	<-inSnapshot
	live := make(chan error, 1)
	go func() {
		live <- c.SessionUpdate(ctx, acpsdk.SessionNotification{Update: agentMessageChunk("answer", "after")})
	}()

	read := make(chan []Message, 1)
	go func() {
		c.Status()
		messages, _ := c.Messages(ctx)
		read <- messages
	}()
	select {
	case got := <-read:
		if !reflect.DeepEqual(got, []Message{{ID: "answer", Role: "assistant", Content: "before"}}) {
			t.Fatalf("history while replay is blocked: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Status or Messages blocked on replay delivery")
	}
	release()
	unbind := <-bound
	defer unbind()
	if err := <-live; err != nil {
		t.Fatal(err)
	}
	c.FinishStreams()
	close(frames)
	var events []agui.Event
	for evt := range frames {
		events = append(events, evt)
	}
	assertShapes(t, events, []eventShape{
		{Type: agui.EventMessagesSnapshot},
		{Type: agui.EventTextMessageStart, MessageID: "answer", Role: "assistant"},
		{Type: agui.EventTextMessageContent, MessageID: "answer", Delta: "before"},
		{Type: agui.EventTextMessageContent, MessageID: "answer", Delta: "after"},
		{Type: agui.EventTextMessageEnd, MessageID: "answer"},
	})
}

func TestWakeupReplayPreservesOpenTail(t *testing.T) {
	for _, transport := range []string{"local", "daemon"} {
		t.Run(transport, func(t *testing.T) {
			c := &Client{}
			update := func(u acpsdk.SessionUpdate) {
				t.Helper()
				if err := c.SessionUpdate(t.Context(), acpsdk.SessionNotification{Update: u}); err != nil {
					t.Fatal(err)
				}
			}
			journal, err := eventlog.Open("")
			if err != nil {
				t.Fatal(err)
			}
			defer journal.Close()
			if transport == "daemon" {
				defer c.Bind(func(evt agui.Event) error {
					data, err := json.Marshal(evt)
					if err != nil {
						t.Fatal(err)
					}
					_, err = journal.Append(data)
					if err != nil {
						t.Fatal(err)
					}
					return nil
				}, nil)()
			}
			// Все события приходят обычным путём ACP, без вызова Prompt.
			update(agentThoughtChunk("why", "раз"))
			update(agentThoughtChunk("why", "мышление"))
			update(agentMessageChunk("answer", "до "))
			var events []agui.Event
			var cursor int64
			if transport == "daemon" {
				events, cursor = c.ReplayState(journal.LastSeq)
			} else {
				defer c.BindReplay(func(evt agui.Event) error {
					events = append(events, evt)
					return nil
				}, nil)()
			}
			update(agentMessageChunk("answer", "после"))
			c.FinishStreams()
			if transport == "daemon" {
				for _, entry := range journal.ReadFrom(cursor) {
					var evt agui.Event
					if err := json.Unmarshal(entry.Data, &evt); err != nil {
						t.Fatal(err)
					}
					events = append(events, evt)
				}
			}
			assertShapes(t, events, []eventShape{
				{Type: agui.EventMessagesSnapshot},
				{Type: agui.EventTextMessageStart, Role: "assistant", MessageID: "answer"},
				{Type: agui.EventTextMessageContent, MessageID: "answer", Delta: "до "},
				{Type: agui.EventTextMessageContent, MessageID: "answer", Delta: "после"},
				{Type: agui.EventTextMessageEnd, MessageID: "answer"},
			})
			want := []Message{{ID: "why", Role: "reasoning", Content: "размышление"}}
			if !reflect.DeepEqual(events[0].Messages, MessagesSnapshot(want)) {
				t.Fatalf("base snapshot = %+v, want reasoning only", events[0].Messages)
			}
			want = append(want, Message{ID: "answer", Role: "assistant", Content: "до после"})
			if got, err := c.Messages(t.Context()); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("history = %+v, err = %v, want %+v", got, err, want)
			}
		})
	}
}

func TestWakeupReplayWithOverlappingToolAndReasoning(t *testing.T) {
	c := &Client{}
	for _, u := range []acpsdk.SessionUpdate{
		acpsdk.StartToolCall("tool", "Edit"),
		agentThoughtChunk("why", "думаю"),
		acpsdk.UpdateToolCall("tool", acpsdk.WithUpdateStatus(acpsdk.ToolCallStatusCompleted)),
	} {
		if err := c.SessionUpdate(t.Context(), acpsdk.SessionNotification{Update: u}); err != nil {
			t.Fatal(err)
		}
	}
	var events []agui.Event
	defer c.BindReplay(func(evt agui.Event) error {
		events = append(events, evt)
		return nil
	}, nil)()
	c.FinishStreams()
	assertShapes(t, events, []eventShape{
		{Type: agui.EventMessagesSnapshot},
		{Type: agui.EventToolCallStart, ToolCallID: "tool"},
		{Type: agui.EventReasoningStart, MessageID: "why"},
		{Type: agui.EventReasoningMessageStart, MessageID: "why", Role: "reasoning"},
		{Type: agui.EventReasoningMessageContent, MessageID: "why", Delta: "думаю"},
		{Type: agui.EventToolCallEnd, ToolCallID: "tool"},
		{Type: agui.EventToolCallResult, ToolCallID: "tool", MessageID: "tool", Role: "tool"},
		{Type: agui.EventReasoningMessageEnd, MessageID: "why"},
		{Type: agui.EventReasoningEnd, MessageID: "why"},
	})
	if !reflect.DeepEqual(events[0].Messages, MessagesSnapshot(nil)) {
		t.Fatalf("base snapshot overlaps tail: %+v", events[0].Messages)
	}
}

func TestDaemonReplayWaitsForJournalDelivery(t *testing.T) {
	c := &Client{}
	inSink, commit := make(chan struct{}), make(chan struct{})
	var seq int64
	defer c.Bind(func(agui.Event) error {
		close(inSink)
		<-commit
		seq++
		return nil
	}, nil)()
	go c.emit(agui.Event{Type: agui.EventTextMessageStart, MessageID: "open", Role: "assistant"})
	<-inSink
	cursor := make(chan int64, 1)
	started := make(chan struct{})
	go func() {
		close(started)
		_, at := c.ReplayState(func() int64 { return seq })
		cursor <- at
	}()
	<-started
	select {
	case at := <-cursor:
		close(commit)
		t.Fatalf("observed cursor %d before journal delivery", at)
	case <-time.After(25 * time.Millisecond):
	}
	close(commit)
	if at := <-cursor; at != 1 {
		t.Fatalf("cursor = %d, want 1", at)
	}
}

func TestMessagesSnapshotUsesCanonicalToolMessages(t *testing.T) {
	snapshot, err := json.Marshal(MessagesSnapshot([]Message{
		{ID: "call-1", Role: "tool_call", ToolName: "read_file", ArgsText: `{"path":"a.txt"}`, Result: "text"},
		{ID: "call-2", Role: "tool_call", ToolName: "list_files", Result: "[]"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(snapshot, []byte(`"content":[`)) ||
		!bytes.Contains(snapshot, []byte(`"toolCalls":[`)) ||
		!bytes.Contains(snapshot, []byte(`"role":"tool"`)) ||
		!bytes.Contains(snapshot, []byte(`"toolCallId":"call-2"`)) {
		t.Fatalf("snapshot = %s", snapshot)
	}
}

// usageEvent конструирует CUSTOM usage-событие для проверки emit/Bind.
func usageEvent(used, size int) agui.Event {
	return agui.Event{Type: agui.EventCustom, Name: agui.CustomUsageName, Value: &agui.Usage{Used: used, Size: size}}
}

// commandsEvent конструирует CUSTOM available_commands-событие.
func commandsEvent(names ...string) agui.Event {
	cmds := make([]agui.AvailableCommand, len(names))
	for i, n := range names {
		cmds[i] = agui.AvailableCommand{Name: n}
	}
	return agui.Event{Type: agui.EventCustom, Name: agui.CustomCommandsName, Value: agui.AvailableCommands{Commands: cmds}}
}

// TestEmitClassifies проверяет, что emit раскладывает события по назначению: usage и
// commands обновляют last*-снимки и не копятся в history, а обычные события идут в history.
func TestEmitClassifies(t *testing.T) {
	c := &Client{}

	c.emit(usageEvent(10, 100))
	c.emit(commandsEvent("plan"))
	c.emit(agui.Event{Type: agui.EventTextMessageStart, MessageID: "m1", Role: "assistant"})

	if len(c.history) != 1 {
		t.Fatalf("в history %d событий, want 1 (usage/commands не должны копиться)", len(c.history))
	}
	if c.history[0].Type != agui.EventTextMessageStart {
		t.Errorf("history[0].Type = %s, want %s", c.history[0].Type, agui.EventTextMessageStart)
	}
	if c.lastUsage == nil || c.lastUsage.Value.(*agui.Usage).Used != 10 {
		t.Errorf("lastUsage не обновлён: %+v", c.lastUsage)
	}
	if c.lastCommands == nil {
		t.Fatal("lastCommands = nil, want заполненный")
	}
	if cmds := c.lastCommands.Value.(agui.AvailableCommands).Commands; len(cmds) != 1 || cmds[0].Name != "plan" {
		t.Errorf("lastCommands = %+v, want [plan]", cmds)
	}
}

// TestEmitLastWins проверяет, что повторные usage/commands заменяют снимок последним
// значением, а не накапливаются.
func TestEmitLastWins(t *testing.T) {
	c := &Client{}
	c.emit(usageEvent(10, 100))
	c.emit(usageEvent(20, 100))
	c.emit(commandsEvent("a"))
	c.emit(commandsEvent("b", "c"))

	if u := c.lastUsage.Value.(*agui.Usage); u.Used != 20 {
		t.Errorf("lastUsage.Used = %d, want 20 (последнее значение)", u.Used)
	}
	if cmds := c.lastCommands.Value.(agui.AvailableCommands).Commands; len(cmds) != 2 {
		t.Errorf("lastCommands = %+v, want 2 команды", cmds)
	}
}

// TestLongMessageSurvivesHistory проверяет регрессию, при которой лимит сырых событий
// удалял TEXT_MESSAGE_START длинного ответа и GetHistory возвращал пустую переписку.
func TestLongMessageSurvivesHistory(t *testing.T) {
	c := &Client{}
	c.emit(agui.Event{Type: agui.EventTextMessageStart, MessageID: "m", Role: "assistant"})
	for i := 0; i < 2500; i++ {
		c.emit(agui.Event{Type: agui.EventTextMessageContent, MessageID: "m", Delta: "a"})
	}
	c.emit(agui.Event{Type: agui.EventTextMessageEnd, MessageID: "m"})
	messages, _ := c.Messages(context.Background())
	if len(messages) != 1 || len(messages[0].Content) != 2500 {
		t.Fatalf("Messages() = %+v, want one complete long message", messages)
	}
}

// TestEmitNilSink проверяет, что emit без привязанного sink не паникует и всё равно копит
// событие в history.
func TestEmitNilSink(t *testing.T) {
	c := &Client{}
	c.emit(agui.Event{Type: agui.EventTextMessageStart, MessageID: "m1"})
	if len(c.history) != 1 {
		t.Errorf("len(history) = %d, want 1", len(c.history))
	}
}

// TestEmitDeliversToSink проверяет, что привязанный sink получает событие.
func TestEmitDeliversToSink(t *testing.T) {
	c := &Client{}
	var got []agui.Event
	c.sink = func(e agui.Event) error { got = append(got, e); return nil }

	evt := agui.Event{Type: agui.EventTextMessageContent, MessageID: "m1", Delta: "x"}
	c.emit(evt)

	if len(got) != 1 || got[0].Delta != "x" {
		t.Errorf("sink получил %+v, want [{delta:x}]", got)
	}
}

// TestStatus проверяет детект «агент генерирует» и монотонный seq: свежая
// содержательная активность (или живой Prompt) → generating=true, устаревшая → false;
// seq растёт по числу событий ленты.
func TestStatus(t *testing.T) {
	c := &Client{}
	if gen, seq := c.Status(); gen || seq != 0 {
		t.Fatalf("пустой клиент: generating=%v seq=%d, want false 0", gen, seq)
	}

	// Содержательное событие фонового turn'а: активность свежая → generating.
	c.emit(agui.Event{Type: agui.EventTextMessageContent, MessageID: "m1", Delta: "x"})
	if gen, seq := c.Status(); !gen || seq != 1 {
		t.Fatalf("после активности: generating=%v seq=%d, want true 1", gen, seq)
	}

	// Активность за пределами окна → idle, но seq сохраняется.
	c.lastActivityAt = time.Now().Add(-backgroundIdleWindow - time.Second)
	if gen, seq := c.Status(); gen || seq != 1 {
		t.Fatalf("после окна: generating=%v seq=%d, want false 1", gen, seq)
	}

	// Живой Prompt держит generating независимо от давности активности.
	c.promptActive = true
	if gen, _ := c.Status(); !gen {
		t.Fatal("promptActive: generating=false, want true")
	}
}

func TestConfigUpdateDoesNotStartBackgroundTurn(t *testing.T) {
	c := &Client{}
	var received []agui.Event
	c.Bind(func(evt agui.Event) error {
		received = append(received, evt)
		return nil
	}, nil)
	for _, id := range []string{"reasoning_effort", "model", "mode"} {
		var update acpsdk.SessionUpdate
		raw := `{"sessionUpdate":"config_option_update","configOptions":[{
			"type":"select","id":"` + id + `","name":"Option","currentValue":"new",
			"options":[{"value":"new","name":"New"}]
		}]}`
		if err := json.Unmarshal([]byte(raw), &update); err != nil {
			t.Fatal(err)
		}
		if err := c.SessionUpdate(t.Context(), acpsdk.SessionNotification{Update: update}); err != nil {
			t.Fatal(err)
		}
		if len(received) != 1 || received[0].Name != agui.CustomConfigOptionsName {
			t.Fatalf("%s: unexpected events: %+v", id, received)
		}
		received = nil
		if opts := c.ConfigOptions(); len(opts) != 1 || opts[0].Select == nil || string(opts[0].Select.Id) != id {
			t.Fatalf("%s: config snapshot was not updated", id)
		}
		if busy, seq := c.Status(); busy || seq != 0 {
			t.Fatalf("%s: config update changed status: generating=%v seq=%d", id, busy, seq)
		}
	}
	if msgs, err := c.Messages(t.Context()); err != nil || len(msgs) != 0 {
		t.Fatalf("messages=%v err=%v", msgs, err)
	}
	c.emit(agui.Event{Type: agui.EventTextMessageContent, MessageID: "answer", Delta: "text"})
	before := c.lastActivityAt
	c.emit(agui.Event{Type: agui.EventCustom, Name: agui.CustomConfigOptionsName})
	if !c.lastActivityAt.Equal(before) {
		t.Fatal("config update changed the background turn timer")
	}
}

// TestRecordUserMessageAndMessages проверяет, что recordUserMessage кладёт тройку
// user-сообщения в history, а Messages агрегирует её в одно Message с role=user.
func TestRecordUserMessageAndMessages(t *testing.T) {
	c := &Client{}
	c.recordUserMessage("привет")

	if len(c.history) != 3 {
		t.Fatalf("в history %d событий, want 3 (START/CONTENT/END)", len(c.history))
	}
	msgs, _ := c.Messages(context.Background())
	if len(msgs) != 1 {
		t.Fatalf("Messages вернул %d сообщений, want 1", len(msgs))
	}
	if msgs[0].Role != "user" || msgs[0].Content != "привет" {
		t.Errorf("Message = %+v, want {role:user content:привет}", msgs[0])
	}
}

// TestMessagesOrdering проверяет, что чередование user/assistant сохраняет порядок и
// роли, а ассистентские чанки склеиваются по messageId.
func TestMessagesOrdering(t *testing.T) {
	c := &Client{}
	c.recordUserMessage("q1")
	// Ассистентский ответ двумя чанками с общим id.
	c.emit(agui.Event{Type: agui.EventTextMessageStart, MessageID: "a1", Role: "assistant"})
	c.emit(agui.Event{Type: agui.EventTextMessageContent, MessageID: "a1", Delta: "ans"})
	c.emit(agui.Event{Type: agui.EventTextMessageContent, MessageID: "a1", Delta: "wer"})
	c.emit(agui.Event{Type: agui.EventTextMessageEnd, MessageID: "a1"})
	c.recordUserMessage("q2")

	msgs, _ := c.Messages(context.Background())
	want := []Message{
		{ID: msgs[0].ID, Role: "user", Content: "q1"},
		{ID: "a1", Role: "assistant", Content: "answer"},
		{ID: msgs[2].ID, Role: "user", Content: "q2"},
	}
	if len(msgs) != len(want) {
		t.Fatalf("Messages вернул %d сообщений %+v, want %d", len(msgs), msgs, len(want))
	}
	for i := range want {
		if msgs[i].Role != want[i].Role || msgs[i].Content != want[i].Content {
			t.Errorf("msg[%d] = %+v, want role=%s content=%s", i, msgs[i], want[i].Role, want[i].Content)
		}
	}
}

// TestCommands проверяет, что Commands возвращает nil до первого available_commands и
// список после emit.
func TestCommands(t *testing.T) {
	c := &Client{}
	if got := c.Commands(); got != nil {
		t.Errorf("Commands до emit = %+v, want nil", got)
	}

	c.emit(commandsEvent("plan", "clear"))
	got := c.Commands()
	if len(got) != 2 || got[0].Name != "plan" || got[1].Name != "clear" {
		t.Errorf("Commands = %+v, want [plan clear]", got)
	}
}

// TestBindDoesNotReplayHistory проверяет, что Bind НЕ проигрывает history в sink, но
// доставляет снимки commands и usage (в порядке commands→usage).
func TestBindDoesNotReplayHistory(t *testing.T) {
	c := &Client{}
	// Накопим историю и снимки до Bind.
	c.emit(agui.Event{Type: agui.EventTextMessageStart, MessageID: "m1", Role: "assistant"})
	c.emit(agui.Event{Type: agui.EventTextMessageContent, MessageID: "m1", Delta: "hi"})
	c.emit(usageEvent(5, 50))
	c.emit(commandsEvent("plan"))

	var got []agui.Event
	sink := func(e agui.Event) error { got = append(got, e); return nil }
	unbind := c.Bind(sink, nil)
	defer unbind()

	// history не должна попасть в sink; должны прийти только commands и usage.
	if len(got) != 2 {
		t.Fatalf("sink получил %d событий %+v, want 2 (commands+usage)", len(got), shapes(got))
	}
	if got[0].Name != agui.CustomCommandsName {
		t.Errorf("got[0].Name = %q, want %q (commands первыми)", got[0].Name, agui.CustomCommandsName)
	}
	if got[1].Name != agui.CustomUsageName {
		t.Errorf("got[1].Name = %q, want %q (usage вторым)", got[1].Name, agui.CustomUsageName)
	}
}

// TestBindReopensOpenStreams проверяет, что при открытом текстовом потоке Bind шлёт
// переоткрывающий TEXT_MESSAGE_START (role assistant), чтобы последующие CONTENT/END не
// прилетели в новый sink без START.
func TestBindReopensOpenStreams(t *testing.T) {
	c := &Client{}
	// Открываем текстовый поток напрямую (эмуляция незакрытого turn'а).
	c.stream.textID = "m1"

	var got []agui.Event
	sink := func(e agui.Event) error { got = append(got, e); return nil }
	unbind := c.Bind(sink, nil)
	defer unbind()

	if len(got) != 1 {
		t.Fatalf("sink получил %d событий %+v, want 1 (переоткрытие потока)", len(got), shapes(got))
	}
	if got[0].Type != agui.EventTextMessageStart || got[0].MessageID != "m1" || got[0].Role != "assistant" {
		t.Errorf("got[0] = %+v, want START(m1, assistant)", shape(got[0]))
	}
}

// TestBindReopensOpenThought проверяет переоткрытие незакрытого блока размышлений:
// REASONING_START + REASONING_MESSAGE_START.
func TestBindReopensOpenThought(t *testing.T) {
	c := &Client{}
	c.stream.thoughtID = "t1"

	var got []agui.Event
	sink := func(e agui.Event) error { got = append(got, e); return nil }
	unbind := c.Bind(sink, nil)
	defer unbind()

	assertShapes(t, got, []eventShape{
		{Type: agui.EventReasoningStart, MessageID: "t1"},
		{Type: agui.EventReasoningMessageStart, MessageID: "t1", Role: "reasoning"},
	})
}

// TestBindUnbindGeneration проверяет, что unbind снимает только свою привязку: после
// второго Bind unbind первого поколения не должен затирать актуальную привязку, и emit
// приходит во второй sink.
func TestBindUnbindGeneration(t *testing.T) {
	c := &Client{}

	var got1, got2 []agui.Event
	sink1 := func(e agui.Event) error { got1 = append(got1, e); return nil }
	sink2 := func(e agui.Event) error { got2 = append(got2, e); return nil }

	unbind1 := c.Bind(sink1, nil)
	c.Bind(sink2, nil) // второе поколение перехватывает привязку
	unbind1()          // unbind старого поколения не должен снять новую привязку

	c.emit(agui.Event{Type: agui.EventTextMessageContent, MessageID: "m", Delta: "x"})

	if len(got1) != 0 {
		t.Errorf("первый sink получил %+v, want пусто (перепривязан)", got1)
	}
	// Второй sink должен получить событие (привязка жива после unbind первого).
	if len(got2) != 1 || got2[0].Delta != "x" {
		t.Errorf("второй sink получил %+v, want [{delta:x}]", got2)
	}
}

// TestMessagesToolCalls проверяет агрегацию tool-событий в карточки инструментов:
// START даёт сообщение role=tool_call, ARGS копит аргументы, RESULT — итог; порядок
// относительно текстовых сообщений сохраняется.
func TestMessagesToolCalls(t *testing.T) {
	c := &Client{}
	c.recordUserMessage("сделай X")
	c.emit(agui.Event{Type: agui.EventToolCallStart, ToolCallID: "t1", ToolCallName: "Bash"})
	c.emit(agui.Event{Type: agui.EventToolCallArgs, ToolCallID: "t1", Delta: `{"cmd":`})
	c.emit(agui.Event{Type: agui.EventToolCallArgs, ToolCallID: "t1", Delta: `"ls"}`})
	c.emit(agui.Event{Type: agui.EventToolCallEnd, ToolCallID: "t1"})
	c.emit(agui.Event{Type: agui.EventToolCallResult, ToolCallID: "t1", MessageID: "t1", Role: "tool", Content: "file.txt"})
	c.emit(agui.Event{Type: agui.EventTextMessageStart, MessageID: "a1", Role: "assistant"})
	c.emit(agui.Event{Type: agui.EventTextMessageContent, MessageID: "a1", Delta: "готово"})
	c.emit(agui.Event{Type: agui.EventTextMessageEnd, MessageID: "a1"})

	msgs, _ := c.Messages(context.Background())
	if len(msgs) != 3 {
		t.Fatalf("Messages вернул %d сообщений %+v, want 3", len(msgs), msgs)
	}
	tc := msgs[1]
	if tc.Role != "tool_call" || tc.ID != "t1" || tc.ToolName != "Bash" {
		t.Errorf("tool msg = %+v, want role=tool_call id=t1 tool=Bash", tc)
	}
	if tc.ArgsText != `{"cmd":"ls"}` {
		t.Errorf("ArgsText = %q, want склеенный JSON", tc.ArgsText)
	}
	if tc.Result != "file.txt" {
		t.Errorf("Result = %q, want file.txt", tc.Result)
	}
	if msgs[2].Content != "готово" || msgs[2].Role != "assistant" {
		t.Errorf("text msg = %+v", msgs[2])
	}
}
