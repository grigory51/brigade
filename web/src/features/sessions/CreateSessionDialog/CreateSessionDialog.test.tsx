// @vitest-environment happy-dom
import { act, cleanup, fireEvent, render, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { Session, SessionKind } from "@/api/gen/brigade/v1/session_pb";
import { CreateSessionDialog } from "./CreateSessionDialog";

const api = vi.hoisted(() => ({
  listAgentTypes: vi.fn(), listConnections: vi.fn(), listPlugins: vi.fn(),
  listProfiles: vi.fn(), listServers: vi.fn(), getAgentImages: vi.fn(), create: vi.fn(),
}));
vi.mock("@/api/client", () => ({
  agentClient: { listAgentTypes: api.listAgentTypes, listConnections: api.listConnections },
  pluginClient: { list: api.listPlugins },
  responseProfileClient: { list: api.listProfiles },
  mcpClient: { listServers: api.listServers },
  authClient: { getAgentImages: api.getAgentImages },
  sessionClient: { create: api.create },
}));

const plugins = [
  { id: "coder", name: "Coder", description: "Файлы, Git и результаты работы.", compatible: true, configured: true },
  { id: "cad", name: "CAD", description: "Параметрические модели.", compatible: true, configured: true },
  { id: "wrong", name: "Wrong target", compatible: false, configured: true },
  { id: "unconfigured", name: "Needs config", compatible: true, configured: false },
];

beforeEach(() => {
  localStorage.clear();
  api.listAgentTypes.mockResolvedValue({ agentTypes: [{ id: "codex", supportedKinds: ["cli", "acp"] }] });
  api.listConnections.mockResolvedValue({ connections: [{ id: "codex-main", agentType: "codex", name: "Codex" }] });
  api.listPlugins.mockResolvedValue({ plugins });
  api.listProfiles.mockResolvedValue({ profiles: [{ id: "default", name: "Обычно" }] });
  api.listServers.mockResolvedValue({ servers: [] });
  api.getAgentImages.mockResolvedValue({ images: [] });
  api.create.mockResolvedValue({ session: new Session({ id: "new-session" }) });
});
afterEach(() => { cleanup(); vi.resetAllMocks(); });

function openDialog() {
  return render(<CreateSessionDialog open onOpenChange={vi.fn()} onCreated={vi.fn()} />);
}

test("shows chat, all available panels and console together in one radio group", async () => {
  const view = openDialog();
  await view.findByRole("radio", { name: "Coder" });
  expect(view.getAllByRole("radiogroup")).toHaveLength(1);
  expect(view.getAllByRole("radio").map((item) => item.getAttribute("aria-label"))).toEqual(["Чат", "Coder", "CAD", "Консоль"]);
  expect(view.getByRole("radio", { name: "Консоль" }).getAttribute("aria-checked")).toBe("true");
  expect(view.queryByText("Панель рядом с чатом")).toBeNull();
  expect(view.queryByText("Wrong target")).toBeNull();
  expect(view.queryByText("Needs config")).toBeNull();
});

test.each(["coder", "cad"])("selects %s directly and sends ACP with its experience", async (id) => {
  const view = openDialog();
  fireEvent.click(await view.findByRole("radio", { name: id === "coder" ? "Coder" : "CAD" }));
  expect(await view.findByText("Профиль ответов")).toBeTruthy();
  fireEvent.click(view.getByRole("button", { name: "Создать" }));
  await waitFor(() => expect(api.create).toHaveBeenCalledWith(expect.objectContaining({
    kind: SessionKind.ACP, experienceId: id, authProfile: "codex-main",
  })));
});

test.each(["Чат", "Консоль"])("clears the previous panel when selecting %s", async (name) => {
  const view = openDialog();
  fireEvent.click(await view.findByRole("radio", { name: "Coder" }));
  fireEvent.click(view.getByRole("radio", { name }));
  fireEvent.click(view.getByRole("button", { name: "Создать" }));
  await waitFor(() => expect(api.create).toHaveBeenCalledWith(expect.objectContaining({
    kind: name === "Чат" ? SessionKind.ACP : SessionKind.CLI, experienceId: "",
  })));
});

test("keeps all options visible but disables chat and panels for CLI-only agents", async () => {
  api.listAgentTypes.mockResolvedValue({ agentTypes: [{ id: "codex", supportedKinds: ["cli"] }] });
  const view = openDialog();
  const coder = await view.findByRole("radio", { name: "Coder" });
  expect(coder.hasAttribute("disabled")).toBe(true);
  expect(view.getByRole("radio", { name: "Чат" }).hasAttribute("disabled")).toBe(true);
  expect(view.getByRole("radio", { name: "Консоль" }).hasAttribute("disabled")).toBe(false);
  expect(view.getByText("Этот агент поддерживает только консоль.")).toBeTruthy();
});

test("shows plugin loading and a retryable error instead of silently hiding apps", async () => {
  let reject!: (reason: Error) => void;
  api.listPlugins.mockReturnValueOnce(new Promise((_, fail) => { reject = fail; }));
  const view = openDialog();
  expect(await view.findByRole("status")).toBeTruthy();
  expect(view.getByRole("radio", { name: "Чат" })).toBeTruthy();
  await act(async () => { reject(new Error("network unavailable")); });
  expect(view.queryByRole("status")).toBeNull();
  expect(view.getByRole("alert").textContent).toContain("Не удалось загрузить приложения.");
  fireEvent.click(view.getByRole("button", { name: "Повторить" }));
  expect(await view.findByRole("radio", { name: "Coder" })).toBeTruthy();
  expect(view.queryByRole("alert")).toBeNull();
});

test("works without any installed panel", async () => {
  api.listPlugins.mockResolvedValue({ plugins: [] });
  const view = openDialog();
  await view.findByRole("radio", { name: "Чат" });
  expect(view.getAllByRole("radio")).toHaveLength(2);
  expect(view.queryByRole("status")).toBeNull();
});
