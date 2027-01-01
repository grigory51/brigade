// @vitest-environment happy-dom

import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { toast } from "sonner";
import { telegramClient } from "@/api/client";
import { GetSessionModelsResponse } from "@/api/gen/brigade/v1/session_pb";
import { TelegramBot } from "@/api/gen/brigade/v1/telegram_pb";
import { TelegramSection } from "./TelegramSection";

vi.mock("@/api/client", () => ({
  agentClient: {
    listConnections: () => Promise.resolve({
      connections: [
        { id: "connection-1", name: "Claude", agentType: "claude", authProfile: "default" },
        { id: "connection-2", name: "Codex", agentType: "codex", authProfile: "default" },
      ],
    }),
  },
  mcpClient: { listServers: () => Promise.resolve({ servers: [] }) },
  authClient: { getAgentImages: () => Promise.resolve({ images: [{ image: "custom:v1" }] }) },
  telegramClient: { saveBot: vi.fn(), createBindingLink: vi.fn(), getInlineModels: vi.fn() },
}));

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

beforeEach(() => {
  vi.resetAllMocks();
  vi.mocked(telegramClient.getInlineModels).mockResolvedValue(new GetSessionModelsResponse());
  vi.mocked(telegramClient.saveBot).mockResolvedValue(new TelegramBot({ id: "saved", ownerConnected: true }));
});

afterEach(cleanup);

async function mountSection(bots: TelegramBot[] = [], selectedId = "new") {
  const props = { bots, selectedId, mode: "poll", onSelect: vi.fn(), onChange: vi.fn() };
  const view = render(<TelegramSection {...props} />);
  await act(async () => {});
  return { ...view, props };
}

async function choose(label: string, option: string) {
  fireEvent.keyDown(screen.getByRole("combobox", { name: label }), { key: "ArrowDown" });
  fireEvent.click(await screen.findByRole("option", { name: option }));
}

function modelButton() {
  return screen.getByRole<HTMLButtonElement>("button", { name: "Модель Inline" });
}

function openModels() {
  fireEvent.keyDown(modelButton(), { key: "Enter" });
}

async function enterManualMode() {
  openModels();
  fireEvent.click(await screen.findByRole("menuitem", { name: "Ввести ID вручную" }));
  return screen.getByRole<HTMLInputElement>("textbox", { name: "Модель Inline" });
}

test("new bots default to threads and save archive", async () => {
  const view = await mountSection();
  expect(view.getByRole("combobox", { name: "Режим сессий" }).textContent).toContain("Треды");
  expect(view.queryByRole("combobox", { name: "При /new" })).toBeNull();
  expect(view.getByText(/следующее сообщение создаёт новую/)).toBeTruthy();
  expect(view.getByText(/Для архивации нужен репозиторий заметок/)).toBeTruthy();
  fireEvent.change(view.getByPlaceholderText("123456:ABC…"), { target: { value: "test-token" } });
  await act(async () => { fireEvent.click(view.getByRole("button", { name: "Сохранить" })); });
  expect(telegramClient.saveBot).toHaveBeenCalledExactlyOnceWith({
    bot: {
      id: "", agentType: "claude", authProfile: "connection-1", image: "", mcpServerIds: [],
      sessionMode: "threads", newSessionAction: "archive", sendDelaySeconds: 5,
      inline: { enabled: false, modelId: "", instruction: "" },
    },
    token: "test-token",
  });
});

test("chat reveals the action and contextual safety hints with accessible descriptions", async () => {
  const view = await mountSection();
  await choose("Режим сессий", "Обычный");
  const mode = view.getByRole("combobox", { name: "Режим сессий" });
  const action = view.getByRole("combobox", { name: "При /new" });
  expect(action.textContent).toContain("Архивировать");
  expect(document.getElementById(mode.getAttribute("aria-describedby")!)?.textContent)
    .toContain("Одна сессия на чат без разделения по топикам");
  expect(document.getElementById(action.getAttribute("aria-describedby")!)?.textContent)
    .toContain("При ошибке история не удаляется");
  expect(view.getByText(/Смена режима не удаляет старые сессии/)).toBeTruthy();
  await choose("При /new", "Удалять");
  expect(document.getElementById(action.getAttribute("aria-describedby")!)?.textContent)
    .toContain("История Brigade удаляется необратимо. Сообщения в Telegram остаются.");
  expect(view.queryByText(/Для архивации нужен репозиторий заметок/)).toBeNull();
  await choose("Режим сессий", "Треды");
  expect(view.queryByRole("combobox", { name: "При /new" })).toBeNull();
  expect(view.queryByText(/История Brigade удаляется необратимо/)).toBeNull();
});

test.each([
  ["Архивировать", "archive"],
  ["Удалять", "delete"],
])("new chat bots save %s", async (label, newSessionAction) => {
  const view = await mountSection();
  await choose("Режим сессий", "Обычный");
  await choose("При /new", label);
  fireEvent.change(view.getByPlaceholderText("123456:ABC…"), { target: { value: "test-token" } });
  await act(async () => { fireEvent.click(view.getByRole("button", { name: "Сохранить" })); });
  expect(telegramClient.saveBot).toHaveBeenCalledExactlyOnceWith({
    bot: {
      id: "", agentType: "claude", authProfile: "connection-1", image: "", mcpServerIds: [],
      sessionMode: "chat", newSessionAction, sendDelaySeconds: 5,
      inline: { enabled: false, modelId: "", instruction: "" },
    },
    token: "test-token",
  });
});

test("editing loads both fields and saves changes without replacing other settings", async () => {
  const bot = new TelegramBot({
    id: "existing", username: "helper", tokenSet: true, ownerConnected: true,
    agentType: "claude", authProfile: "connection-1", image: "custom:v1", mcpServerIds: ["mcp-1"],
    sessionMode: "chat", newSessionAction: "delete", sendDelaySeconds: 10,
  });
  const view = await mountSection([bot], bot.id);
  expect(view.getByRole("combobox", { name: "Режим сессий" }).textContent).toContain("Обычный");
  expect(view.getByRole("combobox", { name: "При /new" }).textContent).toContain("Удалять");
  await choose("При /new", "Архивировать");
  await act(async () => { fireEvent.click(view.getByRole("button", { name: "Сохранить" })); });
  expect(telegramClient.saveBot).toHaveBeenCalledExactlyOnceWith({
    bot: {
      id: "existing", agentType: "claude", authProfile: "connection-1", image: "custom:v1", mcpServerIds: ["mcp-1"],
      sessionMode: "chat", newSessionAction: "archive", sendDelaySeconds: 10,
      inline: { enabled: false, modelId: "", instruction: "" },
    },
    token: "",
  });
});

test("one bot shows ordinary chat settings and Business connection together", async () => {
  const bot = new TelegramBot({
    id: "both", username: "helper", tokenSet: true, ownerConnected: true,
    agentType: "claude", authProfile: "connection-1", businessConnected: true, businessCanReply: true,
  });
  const view = await mountSection([bot], bot.id);
  expect(view.queryByRole("combobox", { name: "Назначение" })).toBeNull();
  expect(view.getByRole("combobox", { name: "Режим сессий" })).toBeTruthy();
  expect(view.getByText("Telegram Business")).toBeTruthy();
  expect(view.getAllByText("подключён")).toHaveLength(2);
  expect(view.getByRole("combobox", { name: "Отмена отправки" })).toBeTruthy();
});

test("selecting legacy and new bots resets fields to threads/archive", async () => {
  const bots = [
    new TelegramBot({ id: "chat", sessionMode: "chat", newSessionAction: "delete" }),
    new TelegramBot({ id: "legacy", agentType: "claude", authProfile: "default" }),
  ];
  const view = await mountSection(bots, "chat");
  view.rerender(<TelegramSection {...view.props} selectedId="legacy" />);
  expect(view.getByRole("combobox", { name: "Режим сессий" }).textContent).toContain("Треды");
  expect(view.queryByRole("combobox", { name: "При /new" })).toBeNull();
  await act(async () => { fireEvent.click(view.getByRole("button", { name: "Сохранить" })); });
  expect(telegramClient.saveBot).toHaveBeenCalledWith(expect.objectContaining({
    bot: expect.objectContaining({ id: "legacy", sessionMode: "threads", newSessionAction: "archive" }),
  }));
  await choose("Режим сессий", "Обычный");
  expect(view.getByRole("combobox", { name: "При /new" }).textContent).toContain("Архивировать");
  view.rerender(<TelegramSection {...view.props} selectedId="chat" />);
  expect(view.getByRole("combobox", { name: "При /new" }).textContent).toContain("Удалять");
  view.rerender(<TelegramSection {...view.props} selectedId="new" />);
  expect(view.getByRole("combobox", { name: "Режим сессий" }).textContent).toContain("Треды");
  await choose("Режим сессий", "Обычный");
  expect(view.getByRole("combobox", { name: "При /new" }).textContent).toContain("Архивировать");
});

test("switching an existing delete bot to threads saves archive", async () => {
  const view = await mountSection([new TelegramBot({ id: "bot", authProfile: "connection-1", sessionMode: "chat", newSessionAction: "delete" })], "bot");
  await choose("Режим сессий", "Треды");
  await act(async () => { fireEvent.click(view.getByRole("button", { name: "Сохранить" })); });
  expect(telegramClient.saveBot).toHaveBeenCalledWith(expect.objectContaining({
    bot: expect.objectContaining({ id: "bot", sessionMode: "threads", newSessionAction: "archive" }),
  }));
});

test("saving disables both selects and failure preserves the draft for retry", async () => {
  let rejectSave!: (error: Error) => void;
  vi.mocked(telegramClient.saveBot).mockImplementationOnce(() => new Promise((_, reject) => { rejectSave = reject; }));
  const view = await mountSection([new TelegramBot({ id: "bot", authProfile: "connection-1", sessionMode: "chat" })], "bot");
  expect(view.getByRole("combobox", { name: "При /new" }).textContent).toContain("Архивировать");
  await choose("При /new", "Удалять");
  fireEvent.click(view.getByRole("button", { name: "Сохранить" }));
  const mode = view.getByRole("combobox", { name: "Режим сессий" }) as HTMLButtonElement;
  const action = view.getByRole("combobox", { name: "При /new" }) as HTMLButtonElement;
  expect(mode.disabled).toBe(true);
  expect(action.disabled).toBe(true);
  await act(async () => { rejectSave(new Error("offline")); });
  expect(mode.disabled).toBe(false);
  expect(action.disabled).toBe(false);
  expect(mode.textContent).toContain("Обычный");
  expect(action.textContent).toContain("Удалять");
  expect(toast.error).toHaveBeenCalledWith("Не удалось сохранить Telegram-бота");
  expect(view.props.onChange).not.toHaveBeenCalled();
  expect(view.props.onSelect).not.toHaveBeenCalled();
});

const catalog = new GetSessionModelsResponse({
  models: [{ value: "sonnet", name: "Sonnet" }, { value: "opus", name: "Opus" }],
  defaultModelId: "sonnet",
});

test("a deleted bot connection requires explicit selection and clears the old Inline model", async () => {
  const bot = new TelegramBot({
    id: "existing", agentType: "claude", authProfile: "deleted-connection",
    inline: { enabled: true, modelId: "old-model", instruction: "Keep me" },
  });
  const view = await mountSection([bot], bot.id);
  const agent = "Агент для чата и черновиков";
  expect(view.getByRole("combobox", { name: agent }).textContent).toBe("Выберите подключение");
  expect(view.getByRole("alert").textContent).toContain("Сохранённое подключение недоступно");
  const save = screen.getByRole<HTMLButtonElement>("button", { name: "Сохранить" });
  expect(save.disabled).toBe(true);
  expect(modelButton().disabled).toBe(true);
  fireEvent.click(save);
  expect(telegramClient.saveBot).not.toHaveBeenCalled();

  await choose(agent, "Claude");
  expect(view.queryByRole("alert")).toBeNull();
  expect(modelButton().textContent).toBe("По умолчанию");
  expect(modelButton().disabled).toBe(false);
  expect(telegramClient.getInlineModels).not.toHaveBeenCalled();
  await act(async () => { fireEvent.click(save); });
  expect(telegramClient.saveBot).toHaveBeenCalledWith(expect.objectContaining({
    bot: expect.objectContaining({
      agentType: "claude", authProfile: "connection-1",
      inline: { enabled: true, modelId: "", instruction: "Keep me" },
    }),
  }));
});

test("legacy profiles resolve by agent type and profile without resetting the saved model", async () => {
  const bot = new TelegramBot({
    id: "legacy", agentType: "codex", authProfile: "default",
    inline: { enabled: true, modelId: "saved-model" },
  });
  const view = await mountSection([bot], bot.id);
  expect(view.getByRole("combobox", { name: "Агент для чата и черновиков" }).textContent).toBe("Codex");
  expect(modelButton().textContent).toBe("saved-model");
  const input = await enterManualMode();
  expect(input.value).toBe("saved-model");
  expect(telegramClient.getInlineModels).toHaveBeenCalledWith(
    { agentType: "codex", authProfile: "connection-2", image: "" },
    { signal: expect.any(AbortSignal) },
  );
  fireEvent.click(view.getByRole("button", { name: "К списку" }));
  expect(document.activeElement).toBe(modelButton());
  openModels();
  expect(screen.getByRole("menu", { name: "Модель Inline" })).toBeTruthy();
  expect(telegramClient.getInlineModels).toHaveBeenCalledTimes(1);
});

test("Inline loads the current connection on demand, saves the ID and resets to the agent default", async () => {
  const bot = new TelegramBot({
    id: "inline", agentType: "claude", authProfile: "connection-1", image: "custom:v1",
    inline: { enabled: true, modelId: "legacy" },
  });
  vi.mocked(telegramClient.getInlineModels).mockResolvedValue(catalog);
  const view = await mountSection([bot], bot.id);
  expect(modelButton().textContent).toBe("legacy");
  expect(telegramClient.getInlineModels).not.toHaveBeenCalled();
  openModels();
  fireEvent.click(await screen.findByRole("menuitemradio", { name: "Opus" }));
  expect(telegramClient.getInlineModels).toHaveBeenCalledExactlyOnceWith(
    { agentType: "claude", authProfile: "connection-1", image: "custom:v1" },
    { signal: expect.any(AbortSignal) },
  );
  expect(modelButton().textContent).toBe("Opus");
  await act(async () => { fireEvent.click(view.getByRole("button", { name: "Сохранить" })); });
  expect(vi.mocked(telegramClient.saveBot).mock.lastCall?.[0].bot?.inline?.modelId).toBe("opus");

  openModels();
  expect(screen.getByRole("menuitemradio", { name: "Opus" }).getAttribute("aria-checked")).toBe("true");
  fireEvent.click(screen.getByRole("menuitemradio", { name: "По умолчанию · Sonnet" }));
  expect(modelButton().textContent).toBe("По умолчанию · Sonnet");
  expect(telegramClient.getInlineModels).toHaveBeenCalledTimes(1);
  await act(async () => { fireEvent.click(view.getByRole("button", { name: "Сохранить" })); });
  expect(vi.mocked(telegramClient.saveBot).mock.lastCall?.[0].bot?.inline?.modelId).toBe("");
});

test("Inline offers manual entry on failure and retries in the open menu", async () => {
  vi.mocked(telegramClient.getInlineModels).mockRejectedValueOnce(new Error("offline")).mockResolvedValue(catalog);
  await mountSection();
  fireEvent.click(screen.getByRole("switch", { name: "Включить Inline" }));
  openModels();
  expect(await screen.findByText("Не удалось загрузить модели.")).toBeTruthy();
  expect(screen.getByRole("menuitem", { name: "Ввести ID вручную" })).toBeTruthy();
  fireEvent.click(screen.getByRole("menuitem", { name: "Повторить" }));
  fireEvent.click(await screen.findByRole("menuitemradio", { name: "Sonnet" }));
  expect(modelButton().textContent).toBe("Sonnet");
  expect(telegramClient.getInlineModels).toHaveBeenCalledTimes(2);
});

test("changing connection or image resets only the model and aborts stale catalog requests", async () => {
  let resolveFirst!: (result: GetSessionModelsResponse) => void;
  vi.mocked(telegramClient.getInlineModels)
    .mockImplementationOnce(() => new Promise((resolve) => { resolveFirst = resolve; }))
    .mockResolvedValue(catalog);
  const bot = new TelegramBot({
    id: "inline", agentType: "claude", authProfile: "connection-1",
    inline: { enabled: true, modelId: "old", instruction: "Keep me" },
  });
  await mountSection([bot], bot.id);
  openModels();
  expect(screen.getByRole("status").textContent).toContain("Загружаем");
  const signal = vi.mocked(telegramClient.getInlineModels).mock.calls[0][1]?.signal;
  fireEvent.keyDown(document, { key: "Escape" });
  expect(modelButton().getAttribute("aria-busy")).toBe("true");
  await choose("Агент для чата и черновиков", "Codex");
  expect(signal?.aborted).toBe(true);
  expect(modelButton().textContent).toBe("По умолчанию");
  expect(modelButton().getAttribute("aria-busy")).toBe("false");
  expect(telegramClient.getInlineModels).toHaveBeenCalledTimes(1);

  openModels();
  fireEvent.click(await screen.findByRole("menuitemradio", { name: "Opus" }));
  await act(async () => { resolveFirst(new GetSessionModelsResponse()); });
  expect(modelButton().textContent).toBe("Opus");
  await choose("Docker-образ", "custom:v1");
  expect(modelButton().textContent).toBe("По умолчанию");
  expect(screen.getByDisplayValue("Keep me")).toBeTruthy();
  expect(telegramClient.getInlineModels).toHaveBeenCalledTimes(2);
  openModels();
  fireEvent.click(await screen.findByRole("menuitemradio", { name: "Sonnet" }));
  expect(telegramClient.getInlineModels).toHaveBeenLastCalledWith(
    { agentType: "codex", authProfile: "connection-2", image: "custom:v1" },
    { signal: expect.any(AbortSignal) },
  );
});

test("Inline is opt-in and explains setup, ownership and explicit sending", async () => {
  const view = await mountSection();
  const toggle = view.getByRole("switch", { name: "Включить Inline" });
  expect(toggle.getAttribute("aria-checked")).toBe("false");
  expect(view.queryByRole("button", { name: "Модель Inline" })).toBeNull();
  expect(view.queryByRole("textbox", { name: "Модель Inline" })).toBeNull();
  const hint = document.getElementById(toggle.getAttribute("aria-describedby")!);
  expect(hint?.textContent).toContain("/setinline");
  expect(hint?.textContent).toContain("@bot запрос");
  expect(hint?.textContent).toContain("только привязанному владельцу");
  expect(hint?.textContent).toContain("пока вы не выберете результат");
  fireEvent.click(toggle);
  expect(view.getByText(/без него Inline недоступен/)).toBeTruthy();
  expect(modelButton().textContent).toBe("По умолчанию");
  expect(view.queryByRole("textbox", { name: "Модель Inline" })).toBeNull();
  expect(telegramClient.getInlineModels).not.toHaveBeenCalled();
  const model = await enterManualMode();
  expect(model.value).toBe("");
  expect(document.getElementById(model.getAttribute("aria-describedby")!)?.textContent)
    .toContain("оставьте поле пустым для модели по умолчанию");
  expect(telegramClient.saveBot).not.toHaveBeenCalled();
});

test.each(["", "  provider/model-v1  "])("Inline saves model ID %j and instruction through the bot settings", async (modelId) => {
  const view = await mountSection();
  fireEvent.click(view.getByRole("switch", { name: "Включить Inline" }));
  fireEvent.change(await enterManualMode(), { target: { value: modelId } });
  fireEvent.change(view.getByRole("textbox", { name: "Системная инструкция Inline" }), {
    target: { value: "Отвечай кратко.\nСохраняй ссылки." },
  });
  fireEvent.change(view.getByPlaceholderText("123456:ABC…"), { target: { value: "test-token" } });
  await act(async () => { fireEvent.click(view.getByRole("button", { name: "Сохранить" })); });
  expect(telegramClient.saveBot).toHaveBeenCalledWith(expect.objectContaining({
    bot: expect.objectContaining({
      inline: { enabled: true, modelId: modelId.trim(), instruction: "Отвечай кратко.\nСохраняй ссылки." },
    }),
  }));
});

test("disabling Inline preserves model and instruction and saves enabled=false", async () => {
  const bot = new TelegramBot({
    id: "inline", username: "helper", ownerConnected: true, authProfile: "connection-1",
    inline: { enabled: true, modelId: "custom-model", instruction: "Be concise." },
  });
  const view = await mountSection([bot], bot.id);
  expect(view.getByText(/@helper запрос/)).toBeTruthy();
  expect(view.queryByText(/без него Inline недоступен/)).toBeNull();
  expect(modelButton().textContent).toBe("custom-model");
  const toggle = view.getByRole("switch", { name: "Включить Inline" });
  fireEvent.click(toggle);
  expect(view.queryByRole("button", { name: "Модель Inline" })).toBeNull();
  expect(view.queryByRole("textbox", { name: "Модель Inline" })).toBeNull();
  fireEvent.click(toggle);
  expect(modelButton().textContent).toBe("custom-model");
  expect(telegramClient.getInlineModels).not.toHaveBeenCalled();
  expect((view.getByRole("textbox", { name: "Системная инструкция Inline" }) as HTMLTextAreaElement).value)
    .toBe("Be concise.");
  fireEvent.click(toggle);
  await act(async () => { fireEvent.click(view.getByRole("button", { name: "Сохранить" })); });
  expect(telegramClient.saveBot).toHaveBeenCalledWith(expect.objectContaining({
    bot: expect.objectContaining({ inline: { enabled: false, modelId: "custom-model", instruction: "Be concise." } }),
  }));
});

test("switching bots resets Inline fields, including legacy and new bots", async () => {
  const bots = [
    new TelegramBot({ id: "inline", inline: { enabled: true, modelId: "custom-model", instruction: "Saved instruction" } }),
    new TelegramBot({ id: "legacy" }),
  ];
  const view = await mountSection(bots, "inline");
  for (const selectedId of ["legacy", "new"]) {
    view.rerender(<TelegramSection {...view.props} selectedId={selectedId} />);
    expect(view.getByRole("switch", { name: "Включить Inline" }).getAttribute("aria-checked")).toBe("false");
    fireEvent.click(view.getByRole("switch", { name: "Включить Inline" }));
    expect(modelButton().textContent).toBe("По умолчанию");
    expect((view.getByRole("textbox", { name: "Системная инструкция Inline" }) as HTMLTextAreaElement).value).toBe("");
  }
  view.rerender(<TelegramSection {...view.props} selectedId="inline" />);
  expect(modelButton().textContent).toBe("custom-model");
});

test("Inline controls stay disabled while saving and retain edits after failure for retry", async () => {
  let rejectSave!: (error: Error) => void;
  vi.mocked(telegramClient.saveBot).mockImplementationOnce(() => new Promise((_, reject) => { rejectSave = reject; }));
  const view = await mountSection([new TelegramBot({ id: "bot", authProfile: "connection-1", inline: { enabled: true } })], "bot");
  const toggle = view.getByRole("switch", { name: "Включить Inline" }) as HTMLButtonElement;
  const model = await enterManualMode();
  const instruction = view.getByRole("textbox", { name: "Системная инструкция Inline" }) as HTMLTextAreaElement;
  fireEvent.change(model, { target: { value: "custom-model" } });
  fireEvent.change(instruction, { target: { value: "Edited instruction" } });
  fireEvent.click(view.getByRole("button", { name: "Сохранить" }));
  expect(toggle.disabled).toBe(true);
  expect(model.disabled).toBe(true);
  expect(instruction.disabled).toBe(true);
  expect(view.getByRole("region", { name: "Telegram Inline" }).getAttribute("aria-busy")).toBe("true");
  await act(async () => { rejectSave(new Error("offline")); });
  expect(toggle.disabled).toBe(false);
  expect(model.disabled).toBe(false);
  expect(instruction.disabled).toBe(false);
  expect(model.value).toBe("custom-model");
  expect(instruction.value).toBe("Edited instruction");
  expect(view.getByRole("region", { name: "Telegram Inline" }).getAttribute("aria-busy")).toBe("false");
  expect(toast.error).toHaveBeenCalledWith("Не удалось сохранить Telegram-бота");
  await act(async () => { fireEvent.click(view.getByRole("button", { name: "Сохранить" })); });
  expect(telegramClient.saveBot).toHaveBeenLastCalledWith(expect.objectContaining({
    bot: expect.objectContaining({ inline: { enabled: true, modelId: "custom-model", instruction: "Edited instruction" } }),
  }));
});
