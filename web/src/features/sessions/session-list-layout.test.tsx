// @vitest-environment happy-dom
import { act, cleanup, fireEvent, render, waitFor } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { Session, SessionExecutionPolicy, SessionKind, SessionMode } from "@/api/gen/brigade/v1/session_pb";
import { SessionLayout, useSessionShell } from "./SessionLayout";

const { list, get, update, markRead, reloadAgent, archive, error, success } = vi.hoisted(() => ({
  list: vi.fn(), get: vi.fn(), update: vi.fn(), markRead: vi.fn(),
  reloadAgent: vi.fn(), archive: vi.fn(), error: vi.fn(), success: vi.fn(),
}));
vi.mock("@/api/client", () => ({ sessionClient: { list, get, update, markRead, reloadAgent, archive } }));
vi.mock("sonner", () => ({ toast: { error, success } }));
vi.mock("@/features/auth/AuthContext", () => ({
  useAuth: () => ({ desktop: true, user: { id: "user" } }),
}));
vi.mock("@/features/terminal/ShellPanel", () => ({ ShellPanel: () => null }));
vi.mock("@/features/desktop/EnvironmentSwitcher", () => ({ EnvironmentSwitcher: () => null }));
vi.mock("./CreateSessionDialog/CreateSessionDialog", () => ({ CreateSessionDialog: ({ open }: { open: boolean }) => open ? <div role="dialog" aria-label="Новая сессия" /> : null }));

let shell: ReturnType<typeof useSessionShell>;
function ShellProbe() {
  shell = useSessionShell();
  return null;
}

function renderLayout() {
  return render(
    <MemoryRouter initialEntries={["/s/first"]} future={{ v7_startTransition: true, v7_relativeSplatPath: true }}>
      <Routes>
        <Route path="/s/:sessionId" element={<SessionLayout />}>
          <Route index element={<ShellProbe />} />
        </Route>
      </Routes>
    </MemoryRouter>,
  );
}

beforeEach(() => {
  localStorage.clear();
  list.mockResolvedValue({ sessions: [
    new Session({ id: "first", name: "Original", kind: SessionKind.ACP }),
    new Session({ id: "second", name: "Other", kind: SessionKind.ACP }),
  ] });
  markRead.mockResolvedValue({});
});
afterEach(() => { cleanup(); vi.resetAllMocks(); vi.unstubAllEnvs(); });

test("shows the actual source and target versions in the compact update hint", async () => {
  vi.stubEnv("VITE_APP_VERSION", "v0.67.2");
  list.mockResolvedValue({ sessions: [new Session({
    id: "first", kind: SessionKind.ACP, agentOutdated: true, agentVersion: "v0.65.5",
  })] });
  const view = renderLayout();
  const button = await view.findByRole("button", { name: "Обновить v0.65.5 → v0.67.2" });
  fireEvent.focus(button);
  const tooltip = await view.findByRole("tooltip");
  expect(tooltip.textContent).toBe("Обновить v0.65.5v0.67.2");
  expect(view.queryByText(/Среда агента запущена/)).toBeNull();
});

test("keeps the restart hint when the agent is up to date", async () => {
  const view = renderLayout();
  await waitFor(() => expect(shell.activeSession?.name).toBe("Original"));
  expect(view.getAllByRole("button", { name: "Перезапустить агента на актуальном окружении" })).toHaveLength(2);
});

test("uses Alt+N without intercepting the browser Cmd+N shortcut", async () => {
  const view = renderLayout();
  await waitFor(() => expect(shell.activeSession?.name).toBe("Original"));
  fireEvent.keyDown(window, { code: "KeyN", key: "n", metaKey: true });
  expect(view.queryByRole("dialog", { name: "Новая сессия" })).toBeNull();
  fireEvent.keyDown(window, { code: "KeyN", key: "т", altKey: true });
  expect(view.getByRole("dialog", { name: "Новая сессия" })).toBeTruthy();
  expect(view.getByRole("button", { name: /Новая сессия/ }).getAttribute("aria-keyshortcuts")).toBe("Alt+N");
});

test("rejects same-tick overlapping renames, rolls back failure, and permits a later retry", async () => {
  let reject!: (reason: Error) => void;
  update.mockReturnValueOnce(new Promise((_, fail) => { reject = fail; }));
  const view = renderLayout();
  await waitFor(() => expect(shell.activeSession?.name).toBe("Original"));

  let first!: Promise<boolean>;
  await act(async () => {
    const rename = shell.renameSession;
    first = rename("first", "Older edit");
    expect(await rename("first", "Newer edit")).toBe(false);
  });
  expect(update).toHaveBeenCalledTimes(1);
  expect(shell.renamingIds.has("first")).toBe(true);
  expect(shell.activeSession?.name).toBe("Older edit");
  for (const name of ["Переименовать сессию", "Удалить сессию", "Архивировать сессию"]) {
    expect((view.getAllByRole("button", { name })[0] as HTMLButtonElement).disabled).toBe(true);
  }
  fireEvent.doubleClick(view.getByRole("button", { name: /Older edit/ }));
  expect(view.queryByRole("textbox", { name: "Название сессии" })).toBeNull();

  await act(async () => {
    reject(new Error("rename failed"));
    expect(await first).toBe(false);
  });
  expect(shell.activeSession?.name).toBe("Original");
  expect(shell.renamingIds.size).toBe(0);
  expect(error).toHaveBeenCalledTimes(1);

  update.mockResolvedValueOnce({});
  await act(async () => { expect(await shell.renameSession("first", "Newer edit")).toBe(true); });
  expect(shell.activeSession?.name).toBe("Newer edit");
  expect(shell.renamingIds.size).toBe(0);
  expect(update).toHaveBeenCalledTimes(2);
});

test("keeps locks independent across sessions and clears each after success", async () => {
  let resolveFirst!: (value: object) => void;
  let resolveSecond!: (value: object) => void;
  update
    .mockReturnValueOnce(new Promise((done) => { resolveFirst = done; }))
    .mockReturnValueOnce(new Promise((done) => { resolveSecond = done; }));
  renderLayout();
  await waitFor(() => expect(shell.activeSession?.name).toBe("Original"));

  let first!: Promise<boolean>;
  let second!: Promise<boolean>;
  await act(async () => {
    first = shell.renameSession("first", "First edit");
    second = shell.renameSession("second", "Second edit");
  });
  expect([...shell.renamingIds]).toEqual(["first", "second"]);
  expect(update).toHaveBeenCalledTimes(2);
  await act(async () => { resolveFirst({}); expect(await first).toBe(true); });
  expect([...shell.renamingIds]).toEqual(["second"]);
  await act(async () => { resolveSecond({}); expect(await second).toBe(true); });
  expect(shell.renamingIds.size).toBe(0);
});

test("makes an already open sidebar editor read-only during a rename from the shell", async () => {
  let resolve!: (value: object) => void;
  update.mockReturnValueOnce(new Promise((done) => { resolve = done; }));
  const view = renderLayout();
  await waitFor(() => expect(shell.activeSession?.name).toBe("Original"));
  fireEvent.click(view.getAllByRole("button", { name: "Переименовать сессию" })[0]);
  const input = view.getByRole("textbox", { name: "Название сессии" }) as HTMLInputElement;
  fireEvent.change(input, { target: { value: "Sidebar draft" } });

  let request!: Promise<boolean>;
  await act(async () => { request = shell.renameSession("first", "Header edit"); });
  expect(input.readOnly).toBe(true);
  fireEvent.keyDown(input, { key: "Enter" });
  fireEvent.blur(input);
  expect(update).toHaveBeenCalledTimes(1);
  await act(async () => { resolve({}); expect(await request).toBe(true); });
  expect(input.readOnly).toBe(false);
  expect(input.value).toBe("Sidebar draft");
  expect(shell.activeSession?.name).toBe("Header edit");
});

test("checks the current version, updates an outdated container, then archives with distinct progress", async () => {
  let finishCheck!: (value: object) => void;
  let finishUpdate!: (value: object) => void;
  let finishArchive!: (value: object) => void;
  get.mockReturnValueOnce(new Promise((resolve) => { finishCheck = resolve; }));
  reloadAgent.mockReturnValueOnce(new Promise((resolve) => { finishUpdate = resolve; }));
  archive.mockReturnValueOnce(new Promise((resolve) => { finishArchive = resolve; }));
  const view = renderLayout();
  await waitFor(() => expect(shell.activeSession?.name).toBe("Original"));
  const button = view.getAllByRole("button", { name: "Архивировать сессию" })[0];
  fireEvent.click(button);
  expect(view.getByRole("status").textContent).toContain("Проверяем среду агента");
  expect(reloadAgent).not.toHaveBeenCalled();
  expect(archive).not.toHaveBeenCalled();
  fireEvent.click(button);
  expect(get).toHaveBeenCalledExactlyOnceWith({ sessionId: "first" });

  await act(async () => { finishCheck({ session: new Session({
    id: "first", kind: SessionKind.ACP, mode: SessionMode.DOCKER, agentOutdated: true,
  }) }); });
  expect(reloadAgent).toHaveBeenCalledExactlyOnceWith({ sessionId: "first" });
  expect(archive).not.toHaveBeenCalled();
  expect(view.getByRole("status").textContent).toContain("Обновляем контейнер перед архивацией");
  for (const name of ["Архивировать сессию", "Удалить сессию", "Перезапустить агента на актуальном окружении"]) {
    expect((view.getAllByRole("button", { name })[0] as HTMLButtonElement).disabled).toBe(true);
  }

  await act(async () => { finishUpdate({}); });
  expect(archive).toHaveBeenCalledExactlyOnceWith({ sessionId: "first" });
  expect(view.getByRole("status").textContent).toContain("Агент готовит пересказ");
  expect((button as HTMLButtonElement).disabled).toBe(true);
  await act(async () => { finishArchive({}); });
  expect(view.queryByRole("status")).toBeNull();
  expect(shell.activeSession).toBeUndefined();
  expect(success).toHaveBeenCalledWith("Сессия в архиве");
});

test.each([
  { mode: SessionMode.DOCKER, agentOutdated: false, executionPolicy: SessionExecutionPolicy.PERSISTENT },
  { mode: SessionMode.LOCAL, agentOutdated: true, executionPolicy: SessionExecutionPolicy.PERSISTENT },
  { mode: SessionMode.DOCKER, agentOutdated: true, executionPolicy: SessionExecutionPolicy.ON_DEMAND },
])("skips container refresh when it is unnecessary: %j", async (settings) => {
  get.mockResolvedValue({ session: new Session({ id: "first", kind: SessionKind.ACP, ...settings }) });
  archive.mockResolvedValue({});
  const view = renderLayout();
  await waitFor(() => expect(shell.activeSession?.name).toBe("Original"));
  fireEvent.click(view.getAllByRole("button", { name: "Архивировать сессию" })[0]);
  await waitFor(() => expect(success).toHaveBeenCalledWith("Сессия в архиве"));
  expect(reloadAgent).not.toHaveBeenCalled();
  expect(archive).toHaveBeenCalledExactlyOnceWith({ sessionId: "first" });
});

test("a failed update preserves the session, stops archiving and allows a retry", async () => {
  get.mockResolvedValue({ session: new Session({
    id: "first", kind: SessionKind.ACP, mode: SessionMode.DOCKER, agentOutdated: true,
  }) });
  reloadAgent.mockRejectedValueOnce(new Error("pull failed"));
  const view = renderLayout();
  await waitFor(() => expect(shell.activeSession?.name).toBe("Original"));
  fireEvent.click(view.getAllByRole("button", { name: "Архивировать сессию" })[0]);
  await waitFor(() => expect(error).toHaveBeenCalledWith("Не удалось обновить контейнер. Архивация не началась."));
  expect(archive).not.toHaveBeenCalled();
  expect(view.queryByRole("status")).toBeNull();
  expect(shell.activeSession?.id).toBe("first");
  const button = view.getAllByRole("button", { name: "Архивировать сессию" })[0] as HTMLButtonElement;
  expect(button.disabled).toBe(false);
  reloadAgent.mockResolvedValue({});
  archive.mockResolvedValue({});
  fireEvent.click(button);
  await waitFor(() => expect(success).toHaveBeenCalledWith("Сессия в архиве"));
  expect(reloadAgent).toHaveBeenCalledTimes(2);
  expect(archive).toHaveBeenCalledTimes(1);
});

test("a failed version check does not update or archive the session", async () => {
  get.mockRejectedValueOnce(new Error("offline"));
  const view = renderLayout();
  await waitFor(() => expect(shell.activeSession?.name).toBe("Original"));
  fireEvent.click(view.getAllByRole("button", { name: "Архивировать сессию" })[0]);
  await waitFor(() => expect(error).toHaveBeenCalledOnce());
  expect(reloadAgent).not.toHaveBeenCalled();
  expect(archive).not.toHaveBeenCalled();
  expect(view.queryByRole("status")).toBeNull();
  expect(shell.activeSession?.id).toBe("first");
});

test("a failed archive after refreshing preserves the session and clears progress", async () => {
  get.mockResolvedValue({ session: new Session({
    id: "first", kind: SessionKind.ACP, mode: SessionMode.DOCKER, agentOutdated: true,
  }) });
  reloadAgent.mockResolvedValue({});
  archive.mockRejectedValueOnce(new Error("archive unavailable"));
  const view = renderLayout();
  await waitFor(() => expect(shell.activeSession?.name).toBe("Original"));
  fireEvent.click(view.getAllByRole("button", { name: "Архивировать сессию" })[0]);
  await waitFor(() => expect(error).toHaveBeenCalledWith("Не удалось архивировать сессию"));
  expect(reloadAgent).toHaveBeenCalledOnce();
  expect(archive).toHaveBeenCalledOnce();
  expect(view.queryByRole("status")).toBeNull();
  expect(shell.activeSession?.id).toBe("first");
  expect(success).not.toHaveBeenCalled();
});
