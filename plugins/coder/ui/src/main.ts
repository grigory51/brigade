import { ArrowUpRight, ChevronRight, CornerDownLeft, FileCode2, Files, FolderPlus, GitBranch, GitFork, Globe, ListChecks, PanelsTopLeft, Play, RefreshCw, SquareTerminal, Target, X } from "lucide";
import { createGoalsPanel, type Goal } from "./goals/Goals";
import { icon } from "./icons";
import { changeMark, type Changes } from "./review";
import workbench from "./project/Workbench.svg?raw";
import { createChecksPanel } from "./checks-panel";
import { createBrigadeApp } from "@brigade/plugin-ui";
import "@brigade/plugin-ui/styles.css";
import { createGitPanel } from "./git-panel";
import { createFilesPanel } from "./files-panel";
import "./style.css";
import "./project/Project.css";
import "./goals/Goals.css";

type Result = { name: string } & (
  | { kind: "web"; url: string }
  | { kind: "terminal"; command: { argv: string[]; cwd: string } }
);
type State = { schemaVersion: number; revision: number; projectPath?: string; results: Result[] };
type Host = { openResult?: boolean; appendPrompt?: boolean; coding?: { getCI?: boolean; goals?: boolean } };
type Panel = "goals" | "results" | "files" | "changes" | "ci";
const app = createBrigadeApp("Brigade Coder", import.meta.env.VITE_PLUGIN_VERSION || "0.0.0-dev");
const root = document.querySelector<HTMLDivElement>("#app")!;
let state: State | undefined;
let host: Host = {};
let panel: Panel = "results";
let connected = false;
let stopped = false;
let job: AbortController | undefined;
const openedResults = new Map<string, number>();
const syncingResults = new Set<string>();

root.innerHTML = `
  <main class="coder">
    <nav class="coder-tabs" aria-label="Разделы Coder">
      <button class="brigade-plugin-button coder-tab" data-tab="results" aria-current="page">Проект</button>
      <button class="brigade-plugin-button coder-tab" data-tab="goals">Цели</button>
      <button class="brigade-plugin-button coder-tab" data-tab="files">Файлы</button>
      <button class="brigade-plugin-button coder-tab" data-tab="changes">Git</button>
      <button class="brigade-plugin-button coder-tab" data-tab="ci">Проверки</button>
    </nav>
    <div id="scope" hidden></div>
    <section id="goals" class="coder-panel" aria-label="Цели" hidden></section>
    <section id="results" class="coder-panel" aria-label="Проект">
      <div class="project">
        <header class="project-head">
          <div class="project-art" aria-hidden="true">${workbench}</div>
          <div class="project-heading">
            <h1 class="project-title" id="project-name">Brigade Coder</h1>
            <button class="brigade-plugin-button icon-action" data-refresh disabled aria-label="Обновить проект" title="Обновить проект"></button>
            <button class="brigade-plugin-button icon-action" data-cancel hidden aria-label="Отменить обновление" title="Отменить обновление"></button>
          </div>
          <p class="project-intro">Опишите задачу в&nbsp;чате. Агент напишет и&nbsp;запустит код в&nbsp;среде сессии.</p>
        </header>
        <p id="project-status" role="status">Подключение к Brigade…</p>
        <p id="project-error" role="alert" hidden></p>
        <section id="launch" aria-label="Запуск" hidden>
          <div id="result-list"></div>
        </section>
        <section id="local" hidden>
          <button class="brigade-plugin-button local-head">Изменения <span class="local-count"></span></button>
          <div id="local-files" class="local-files"></div>
        </section>
        <details class="project-start" open>
          <summary class="start-title">Задачи для агента</summary>
          <div id="tasks"></div>
          <p id="draft-status" class="project-hint" role="status">Выберите задачу, чтобы добавить её в&nbsp;черновик чата.</p>
        </details>
      </div>
    </section>
    <section id="files" class="coder-files" aria-label="Файлы" hidden></section>
    <section id="changes" class="coder-git" aria-label="Git" hidden></section>
    <section id="ci" class="coder-panel" aria-label="Проверки" hidden></section>
  </main>`;

function byId<T extends HTMLElement>(id: string): T {
  return document.getElementById(id) as T;
}

function element<K extends keyof HTMLElementTagNameMap>(tag: K, text: string, className = ""): HTMLElementTagNameMap[K] {
  const node = document.createElement(tag);
  node.textContent = text;
  node.className = className;
  return node;
}

function errorText(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

class HostError extends Error {
  constructor(message: string, readonly reason: string, readonly retryAfterSeconds: number) { super(message); }
}

async function call<T>(name: string, args: Record<string, unknown>, signal?: AbortSignal): Promise<T> {
  const result = await app.callServerTool({ name, arguments: args }, { signal, timeout: 30_000, maxTotalTimeout: 60_000 });
  if (result.isError) {
    const error = result.structuredContent?.error as { message?: string; reason?: string; retryAfterSeconds?: number } | undefined;
    if (error?.message) throw new HostError(error.message, error.reason || "", error.retryAfterSeconds || 0);
    const text = result.content.filter((item) => item.type === "text").map((item) => item.text).join("\n") || "Host отклонил запрос";
    let body: unknown;
    try { body = JSON.parse(text); } catch { /* Non-JSON tool errors remain unchanged. */ }
    if (body && typeof body === "object" && "error" in body && body.error && typeof body.error === "object" && "message" in body.error && typeof body.error.message === "string") {
      throw new Error(body.error.message);
    }
    throw new Error(text);
  }
  if (!result.structuredContent) throw new Error("Ответ не содержит structuredContent");
  return result.structuredContent as T;
}

let scope: Goal | undefined;
function setScope(goal?: Goal): void {
  scope = goal;
  const path = goal?.worktree || state?.projectPath || ".";
  filesPanel.setProject(path);
  gitPanel.setProject(path);
  const bar = byId("scope");
  bar.hidden = !goal || (panel !== "files" && panel !== "changes");
  for (const button of root.querySelectorAll<HTMLButtonElement>("#changes [data-chat], #changes [data-append], #files [data-append]")) {
    button.title = goal ? "В черновик уточнения этой цели" : "В черновик основного чата";
  }
  bar.replaceChildren();
  if (!goal) return;
  const back = element("button", "", "brigade-plugin-button goal-return");
  back.append(icon(Target), element("span", goal.objective));
  back.title = goal.objective;
  back.onclick = () => selectPanel("goals");
  const clear = element("button", "К проекту", "brigade-plugin-button");
  clear.onclick = () => { setScope(); selectPanel(panel); };
  bar.append(back, clear);
}
const goals = createGoalsPanel(byId("goals"), call, selectPanel);
async function workspaceCall<T>(name: string, args: Record<string, unknown>, signal?: AbortSignal): Promise<T> {
  if (scope && name === "brigade.appendPrompt") {
    signal?.throwIfAborted();
    goals.append(scope.id, String(args.text));
    selectPanel("goals");
    goals.focus();
    return { appended: true } as T;
  }
  return call<T>(name, args, signal);
}
const filesPanel = createFilesPanel(byId("files"), workspaceCall);
const gitPanel = createGitPanel(byId("changes"), workspaceCall, (path) => {
  selectPanel("files");
  filesPanel.open(path);
});
const checks = createChecksPanel(byId("ci"), call, async (url) => {
  const response = await app.openLink({ url });
  if (response.isError) throw new Error("Brigade не удалось открыть ссылку");
});
const refreshButton = root.querySelector<HTMLButtonElement>("[data-refresh]")!;
const cancelButton = root.querySelector<HTMLButtonElement>("[data-cancel]")!;
const project = root.querySelector<HTMLElement>(".project")!;
const art = project.querySelector<HTMLElement>(".project-art")!;
const start = project.querySelector<HTMLDetailsElement>(".project-start")!;
const changesButton = project.querySelector<HTMLButtonElement>(".local-head")!;
const files = project.querySelector<HTMLElement>(".local-files")!;
const count = project.querySelector<HTMLElement>(".local-count")!;
let snapshot: AbortController | undefined;
let visibleChanges = "";
changesButton.append(icon(ChevronRight));
changesButton.addEventListener("click", () => selectPanel("changes", {}));
refreshButton.append(icon(RefreshCw));
cancelButton.append(icon(X));
for (const [i, shape] of [PanelsTopLeft, Target, Files, GitBranch, ListChecks].entries()) {
  root.querySelectorAll(".coder-tab")[i].prepend(icon(shape));
}

function showWorkspace(visible: boolean): void {
  if (visible !== project.classList.contains("project--active")) {
    project.classList.toggle("project--active", visible);
  }
  const path = state?.projectPath || ".";
  byId("project-name").textContent = path !== "." ? path : visible ? "Проект сессии" : "Brigade Coder";
}

async function updateSnapshot(background = false): Promise<void> {
  if (!state || !connected || stopped) return;
  snapshot?.abort();
  const controller = new AbortController();
  snapshot = controller;
  const path = state.projectPath || ".";
  const local = byId("local");
  if (!background && local.hidden && project.classList.contains("project--active")) {
    files.replaceChildren(element("p", "Читаю изменения…", "coder-muted"));
    local.hidden = false;
  }
  if (!background) local.setAttribute("aria-busy", "true");
  try {
    const data = await call<Changes>("coder.changes", { projectPath: path, scope: "staged" }, controller.signal);
    controller.signal.throwIfAborted();
    showWorkspace(Boolean(state.results.length || path !== "." || data.status === "ready"));
    local.hidden = data.status === "not_repository" || !project.classList.contains("project--active");
    const preview = data.files.slice(0, 5);
    const key = JSON.stringify([path, data.status, data.files.length, data.statusTruncated, preview]);
    if (key === visibleChanges) return;
    count.textContent = data.files.length ? data.files.length + (data.statusTruncated ? "+" : "") : "";
    const rows = preview.map(entry => {
      const row = element("button", "", "brigade-plugin-button local-file");
      const codes = [...new Set([entry.index, entry.worktree].map(code => code.trim()).filter(Boolean))];
      row.dataset.focus = "file:" + entry.path;
      const name = element("span", entry.path, "local-path");
      row.title = entry.path;
      row.append(icon(FileCode2), name);
      for (const code of codes) row.append(changeMark(code));
      row.addEventListener("click", () => selectPanel("changes", { path: entry.path }));
      return row;
    });
    replaceContent("local-files", rows.length ? rows : [element("p", "Нет локальных изменений", "coder-muted")]);
    visibleChanges = key;
  } catch (error) {
    if (!controller.signal.aborted) {
      visibleChanges = "";
      count.textContent = "";
      local.hidden = false;
      files.replaceChildren(element("p", "Не удалось прочитать Git. " + errorText(error), "coder-muted"));
    }
  } finally {
    if (snapshot === controller) {
      snapshot = undefined;
      local.setAttribute("aria-busy", "false");
    }
  }
}

const tasks = [
  [FolderPlus, "Создать проект с нуля", "Создай в этой сессии новый проект. Проверь, что он запускается, добавь тесты и подготовь предпросмотр или команду запуска. Задача: "],
  [GitFork, "Клонировать репозиторий", "Клонируй репозиторий в отдельную папку этой сессии, выбери его как проект и изучи инструкции по запуску и тестам. Адрес репозитория: "],
  [Play, "Запустить текущий проект", "Изучи текущий проект и инструкции по запуску. Проверь зависимости. Для веб-приложения запусти сервер и подготовь предпросмотр, для консольной программы добавь команду запуска в Coder."],
] as const;
for (const [shape, label, prompt] of tasks) {
  const button = element("button", "", "brigade-plugin-button project-action");
  button.append(icon(shape, 18), element("span", label), icon(CornerDownLeft));
  button.disabled = true;
  button.addEventListener("click", async () => {
    button.disabled = true;
    button.setAttribute("aria-busy", "true");
    message("draft-status", "Добавляю в чат…");
    try {
      const result = await call<{ appended: boolean }>("brigade.appendPrompt", { text: prompt });
      if (!result.appended) throw new Error("Не удалось добавить запрос");
      message("draft-status", "Запрос добавлен в поле ввода. Проверьте и отправьте его в чате.");
    } catch (error) {
      message("draft-status", errorText(error));
    } finally {
      button.disabled = !host.appendPrompt;
      button.removeAttribute("aria-busy");
    }
  });
  byId("tasks").append(button);
}

function selectPanel(next: Panel, change?: { path?: string }): void {
  if (panel === "ci" && next !== "ci") checks.deactivate();
  if (panel === "goals" && (next === "files" || next === "changes")) {
    setScope(goals.selection());
  }
  panel = next;
  if (panel === "results" || panel === "ci") setScope();
  byId("scope").hidden = !scope || (panel !== "files" && panel !== "changes");
  for (const tab of root.querySelectorAll<HTMLButtonElement>("[data-tab]")) {
    const current = tab.dataset.tab === panel;
    byId(tab.dataset.tab!).hidden = !current;
    if (current) {
      tab.setAttribute("aria-current", "page");
      tab.focus({ preventScroll: true });
    } else tab.removeAttribute("aria-current");
  }
  if (panel === "goals") goals.activate();
  if (panel === "changes") gitPanel.activate(change);
  if (panel === "files") filesPanel.activate();
  if (panel === "ci") checks.activate();
  if (panel === "results") void refresh();
}

function message(id: string, text: string): void {
  const node = byId(id);
  node.textContent = text;
  node.hidden = !text;
}

async function refresh(explicit = true): Promise<void> {
  if (!connected || stopped || (job && !explicit)) return;
  job?.abort();
  const controller = new AbortController();
  job = controller;
  if (explicit) {
    refreshButton.hidden = true;
    refreshButton.disabled = true;
    cancelButton.hidden = false;
    byId("results").setAttribute("aria-busy", "true");
    message("project-status", "Обновляю проект…");
  }
  try {
    const next = await call<State>("coder.state", {}, controller.signal);
    controller.signal.throwIfAborted();
    const unchanged = state && next.revision <= state.revision;
    acceptState(next);
    // Agent edits do not necessarily change the project's launch configuration.
    if (unchanged && panel === "results" && !snapshot) void updateSnapshot(!explicit);
    message("project-error", "");
    syncOpenedResults();
  } catch (error) {
    if (!controller.signal.aborted) message("project-error", errorText(error));
  } finally {
    if (job === controller) {
      job = undefined;
      refreshButton.hidden = false;
      refreshButton.disabled = false;
      cancelButton.hidden = true;
      byId("results").setAttribute("aria-busy", "false");
      message("project-status", controller.signal.aborted ? "Обновление отменено" : "");
    }
  }
}

function acceptState(next: State): void {
  if (next.schemaVersion !== 1 || !Number.isSafeInteger(next.revision) || !Array.isArray(next.results)) {
    throw new Error("Неподдерживаемый формат проекта");
  }
  if (state && next.revision <= state.revision) return;
  const switched = !state || state.projectPath !== next.projectPath;
  if (switched || Boolean(state?.results.length) !== Boolean(next.results.length)) start.open = !next.results.length;
  state = next;
  if (switched) {
    visibleChanges = "";
    byId("local").hidden = true;
    files.replaceChildren();
    message("draft-status", "Выберите задачу, чтобы добавить её в черновик чата.");
  }
  const path = next.projectPath || ".";
  if (switched) {
    setScope();
    goals.setProject(path);
  }
  checks.setProject(path);
  if (switched || next.results.length) showWorkspace(Boolean(next.results.length || path !== "."));
  void updateSnapshot();
  renderResults();
  if (panel === "changes") gitPanel.refresh();
}

function syncOpenedResults(): void {
  if (!state || !host.openResult || stopped) return;
  const revision = state.revision;
  for (const [name, syncedRevision] of openedResults) {
    if (syncedRevision === revision || syncingResults.has(name)) continue;
    syncingResults.add(name);
    void call<{ opened: boolean }>("brigade.openResult", { stateTool: "coder.state", name, revision, activate: false })
      .then((response) => { if (response.opened) openedResults.set(name, revision); })
      .catch((error) => message("project-error", `Не удалось обновить открытый результат: ${errorText(error)}`))
      .finally(() => syncingResults.delete(name));
  }
}

function replaceContent(id: string, nodes: Node[]): void {
  const container = byId(id);
  const scroll = byId(panel).scrollTop;
  const focused = document.activeElement instanceof HTMLElement ? document.activeElement.dataset.focus : undefined;
  container.replaceChildren(...nodes);
  if (focused) {
    container.querySelectorAll<HTMLElement>("[data-focus]").forEach((node) => {
      if (node.dataset.focus === focused) node.focus({ preventScroll: true });
    });
  }
  byId(panel).scrollTop = scroll;
}

function renderResults(): void {
  if (!state) return;
  const nodes: HTMLElement[] = [];
  byId("launch").hidden = !state.results.length;
  for (const result of state.results) {
    const row = element("article", "", "launch-row");
    const detail = element("div", "", "launch-info");
    const kind = element("span", result.kind === "web" ? "Веб-приложение" : "Терминал", "launch-kind");
    kind.prepend(icon(result.kind === "web" ? Globe : SquareTerminal));
    detail.append(kind, element("strong", result.name, "launch-name"));
    if (result.kind === "terminal") {
      const command = result.command.argv.map(arg => /^[\w./:@-]+$/.test(arg) ? arg : JSON.stringify(arg)).join(" ");
      detail.append(element("code", command, "launch-command"));
      detail.append(element("span", `Папка: ${result.command.cwd} · После подтверждения`, "coder-muted"));
    }
    const button = element("button", result.kind === "web" ? "Открыть превью" : "В терминал", "brigade-plugin-button");
    button.classList.add("launch-open");
    button.append(icon(result.kind === "web" ? ArrowUpRight : Play));
    button.dataset.focus = "launch:" + result.name;
    button.disabled = !host.openResult || !connected;
    const notice = element("p", host.openResult ? "" : "Для открытия обновите Brigade.", "launch-notice");
    notice.setAttribute("role", "status");
    button.addEventListener("click", async () => {
      button.disabled = true;
      button.setAttribute("aria-busy", "true");
      notice.textContent = "Открываю…";
      try {
        const revision = state!.revision;
        const response = await call<{ opened: boolean }>("brigade.openResult", { stateTool: "coder.state", name: result.name, revision, activate: true });
        if (!response.opened) throw new Error("Не удалось открыть вкладку");
        openedResults.set(result.name, revision);
        syncOpenedResults();
        notice.textContent = "";
      } catch (error) {
        notice.textContent = errorText(error);
      } finally {
        button.disabled = !host.openResult || !connected;
        button.removeAttribute("aria-busy");
      }
    });
    if (!nodes.length) {
      row.classList.add("launch-row--main");
      row.append(art);
    }
    row.append(detail, button, notice);
    nodes.push(row);
  }
  if (!nodes.length) project.querySelector(".project-head")!.prepend(art);
  replaceContent("result-list", nodes);
}

function updateCapabilities(): void {
  const canAppend = connected && !!host.appendPrompt;
  for (const button of root.querySelectorAll<HTMLButtonElement>(".project-action")) button.disabled = !canAppend;
  gitPanel.setCanAppend(canAppend);
  filesPanel.setCanAppend(canAppend);
  goals.setEnabled(connected && !!host.coding?.goals);
  checks.setCapabilities(connected && !!host.coding?.getCI, canAppend);
  renderResults();
}

for (const tab of root.querySelectorAll<HTMLButtonElement>("[data-tab]")) {
  tab.addEventListener("click", () => selectPanel(tab.dataset.tab as Panel));
}
refreshButton.addEventListener("click", () => void refresh());
cancelButton.addEventListener("click", () => job?.abort());

app.ontoolresult = (result) => {
  try {
    const data = result.structuredContent;
    if (!data || result.isError) return;
    if (data.brigadeHost && typeof data.brigadeHost === "object") {
      host = data.brigadeHost as Host;
      updateCapabilities();
    } else if (data.schemaVersion === 1) {
      acceptState(data as State);
      syncOpenedResults();
    }
  } catch (error) { message("project-error", errorText(error)); }
};

const polling = window.setInterval(() => {
  if (!document.hidden) void refresh(false);
}, 3000);

window.addEventListener("pagehide", () => {
  stopped = true;
  window.clearInterval(polling);
  job?.abort();
  snapshot?.abort();
  goals.close();
  checks.close();
  gitPanel.close();
  filesPanel.close();
  void app.close();
});

void app.connect().then(() => {
  connected = true;
  gitPanel.connect();
  filesPanel.connect();
  updateCapabilities();
  return refresh();
}).catch((error) => {
  message("project-status", "");
  message("project-error", `Нет связи с Brigade. Откройте Coder из чата или перезагрузите страницу. ${errorText(error)}`);
});
