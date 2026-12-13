import "@web-git-graph/web/register";
import type { GitGraphProvider, WebGitGraphElement } from "@web-git-graph/web";
import type { GitGraphCommit, GitGraphComparison, GitGraphFileDiff, GitGraphRevision } from "@web-git-graph/protocol";
import compiledTemplates from "virtual:patch-templates";
import { html as renderDiff, parse } from "diff2html";
import { ArrowDown, ArrowUp, GitBranch, WrapText } from "lucide";
import { icon } from "./icons";
import { createReview } from "./review";
import "./git-panel.css";

type CallTool = <T>(name: string, args: Record<string, unknown>, signal?: AbortSignal) => Promise<T>;
const renderedPatches = new WeakMap<HTMLElement, string>();

function showPatch(container: HTMLElement, patch?: string): void {
  if (!patch) { container.replaceChildren(); return; }
  if (container.querySelector(".patch-document") && renderedPatches.get(container) === patch) return;
  const focusedAction = container.contains(document.activeElement) ? (document.activeElement as HTMLElement).dataset.patchAction : undefined;
  const scroll = { top: container.scrollTop, left: container.scrollLeft };
  const parsed = parse(patch);
  const markup = renderDiff(parsed, {
    drawFileList: false, outputFormat: "line-by-line", matching: "lines",
    compiledTemplates,
  });
  const wrapEnabled = container.classList.contains("patch--wrap");
  container.innerHTML = markup;
  renderedPatches.set(container, patch);
  container.tabIndex = 0;
  container.setAttribute("role", "region");
  container.setAttribute("aria-label", "Изменения файла: слева старые номера строк, справа новые");
  for (const mark of container.querySelectorAll("ins, del")) mark.classList.add("patch-word");
  const toolbar = document.createElement("div");
  toolbar.className = "patch-toolbar";
  const stats = document.createElement("div");
  stats.className = "patch-stats";
  stats.title = "Количество строк в показанном фрагменте diff";
  const label = document.createElement("span");
  label.className = "patch-stats__label";
  label.textContent = "Строки в diff";
  stats.append(label);
  for (const [kind, sign, count, name] of [
    ["added", "+", parsed.reduce((sum, file) => sum + file.addedLines, 0), "Добавлено"],
    ["deleted", "−", parsed.reduce((sum, file) => sum + file.deletedLines, 0), "Удалено"],
  ] as const) {
    const value = document.createElement("span");
    value.className = "patch-stats__value";
    if (count) value.dataset.kind = kind;
    value.textContent = `${sign}${count.toLocaleString("ru-RU")}`;
    value.setAttribute("aria-label", `${name}: ${count}`);
    stats.append(value);
  }
  toolbar.append(stats);
  const hunks = [...container.querySelectorAll<HTMLElement>(".patch-hunk")];
  let hunkIndex = -1;
  for (const [shape, direction, name] of [[ArrowUp, -1, "Предыдущий блок изменений"], [ArrowDown, 1, "Следующий блок изменений"]] as const) {
    const button = document.createElement("button");
    button.className = "brigade-plugin-button patch-action";
    button.type = "button";
    button.dataset.patchAction = String(direction);
    button.title = name;
    button.setAttribute("aria-label", name);
    button.disabled = hunks.length === 0;
    button.append(icon(shape, 14));
    button.addEventListener("click", () => {
      hunkIndex = hunkIndex < 0 ? direction === 1 ? 0 : hunks.length - 1 : (hunkIndex + direction + hunks.length) % hunks.length;
      const target = hunks[hunkIndex];
      container.scrollTop += target.getBoundingClientRect().top - container.getBoundingClientRect().top - toolbar.offsetHeight;
    });
    toolbar.append(button);
  }
  const wrap = document.createElement("button");
  wrap.type = "button";
  wrap.dataset.patchAction = "wrap";
  wrap.className = "brigade-plugin-button patch-action";
  wrap.title = "Перенос длинных строк";
  wrap.setAttribute("aria-label", wrap.title);
  wrap.setAttribute("aria-pressed", String(wrapEnabled));
  wrap.append(icon(WrapText, 16));
  wrap.addEventListener("click", () => wrap.setAttribute("aria-pressed", String(container.classList.toggle("patch--wrap"))));
  toolbar.append(wrap);
  container.prepend(toolbar);
  container.scrollTop = scroll.top;
  container.scrollLeft = scroll.left;
  if (focusedAction) container.querySelector<HTMLElement>(`[data-patch-action="${focusedAction}"]`)?.focus({ preventScroll: true });
}

export function createGitPanel(container: HTMLElement, call: CallTool, openFile: (path: string) => void) {
  container.classList.add("git-panel");
  container.innerHTML = `
    <nav class="git-modes" aria-label="Git">
      <button class="brigade-plugin-button git-mode" aria-pressed="true">Изменения</button>
      <button class="brigade-plugin-button git-mode" aria-pressed="false">История</button>
      <span class="git-project" title=".">Проект</span>
      <button class="brigade-plugin-button icon-action" data-refresh aria-label="Обновить изменения" title="Обновить изменения"></button>
    </nav>
    <section class="review" aria-label="Изменения"></section>
    <section class="coder-git" aria-label="История" hidden></section>`;
  const [changes, history] = container.querySelectorAll("section");
  const [changesButton, historyButton, refresh] = container.querySelectorAll("button");
  const review = createReview(changes, refresh, call, openFile, showPatch, () => { setHistory(true); activate(); });
  const graph = createHistory(history, call);
  const project = container.querySelector<HTMLElement>(".git-project")!;
  project.prepend(icon(GitBranch, 14));
  let active = false;
  function activate(change?: { path?: string }) {
    active = true;
    if (change) setHistory(false);
    refresh.hidden = !history.hidden;
    if (change) review.show(change.path);
    else if (history.hidden) review.activate();
    else graph.activate();
  }
  function setHistory(visible: boolean) {
    changes.hidden = visible;
    history.hidden = !visible;
    changesButton.setAttribute("aria-pressed", String(!visible));
    historyButton.setAttribute("aria-pressed", String(visible));
  }
  for (const button of [changesButton, historyButton]) {
    button.addEventListener("click", () => {
      setHistory(button === historyButton);
      activate();
    });
  }
  return {
    connect() { graph.connect(); review.connect(); },
    activate,
    refresh() {
      if (!active) return;
      if (history.hidden) review.activate();
      else graph.refresh();
    },
    setProject(path: string) {
      const parts = path.split("/").filter(Boolean);
      const worktree = /(?:^|\/)\.brigade\/coder\/worktrees\/([^/]+)\/([^/]+)\/?$/.exec(path);
      const worktreeName = worktree && (worktree[2].length > 16 ? `…${worktree[2].slice(-8)}` : worktree[2]);
      project.replaceChildren(icon(GitBranch, 14), document.createTextNode(worktree ? `Worktree · ${worktreeName}` : path === "." ? "Проект" : parts.at(-1) ?? path));
      project.title = worktree ? `Рабочая копия сессии ${worktree[1]}\n${path}` : path;
      review.setProject(path); graph.setProject(path);
    },
    setCanAppend(value: boolean) { review.setCanAppend(value); graph.setCanAppend(value); },
    close() { review.close(); graph.close(); },
  };
}

function createHistory(container: HTMLElement, call: CallTool) {
  container.innerHTML = `
    <p class="coder-git-status" role="status">Загружаю историю…</p>
    <div class="coder-git-graph"></div>
    <section class="coder-git-file" aria-label="Изменения файла" hidden>
      <header><strong></strong><button class="brigade-plugin-button" data-append disabled>В чат</button><button class="brigade-plugin-button" data-close aria-label="Закрыть diff">×</button></header>
      <p role="status" hidden></p><p role="alert" hidden></p>
      <button class="brigade-plugin-button review-retry" type="button" data-retry hidden>Повторить загрузку diff</button>
      <div class="coder-git-diff"></div>
    </section>`;
  const status = container.querySelector<HTMLElement>(".coder-git-status")!;
  const graphHost = container.querySelector<HTMLElement>(".coder-git-graph")!;
  const filePanel = container.querySelector<HTMLElement>(".coder-git-file")!;
  const filename = filePanel.querySelector("strong")!;
  const diff = container.querySelector<HTMLElement>(".coder-git-diff")!;
  const fileStatus = filePanel.querySelector<HTMLElement>('[role="status"]')!;
  const fileError = filePanel.querySelector<HTMLElement>('[role="alert"]')!;
  const append = filePanel.querySelector<HTMLButtonElement>("[data-append]")!;
  const retry = filePanel.querySelector<HTMLButtonElement>("[data-retry]")!;
  const theme = matchMedia("(prefers-color-scheme: light)");
  const updateTheme = () => { if (graph) graph.theme = theme.matches ? "light" : "dark"; };
  theme.addEventListener("change", updateTheme);
  let graph: WebGitGraphElement | undefined;
  let projectPath = ".";
  let connected = false;
  let active = false;
  let canAppend = false;
  let lifetime = new AbortController();
  let fileRequest: AbortController | undefined;
  let selectedCommit: GitGraphCommit | undefined;
  let comparison: GitGraphComparison | undefined;
  let fileDiff: GitGraphFileDiff | undefined;
  let reloadFile: ((background?: boolean) => void) | undefined;
  let appendRequest: AbortController | undefined;

  const closeFile = () => {
    fileRequest?.abort();
    fileDiff = undefined;
    reloadFile = undefined;
    appendRequest?.abort();
    appendRequest = undefined;
    append.textContent = "В чат";
    filePanel.hidden = true;
    graph?.removeAttribute("preview-open");
    container.classList.remove("has-file");
  };
  filePanel.querySelector("[data-close]")!.addEventListener("click", closeFile);
  retry.addEventListener("click", () => reloadFile?.(false));

  function mount(): void {
    if (!connected || !active || graph) return;
    const current = document.createElement("web-git-graph");
    graph = current;
    current.setAttribute("hosted", "");
    current.setAttribute("details-position", "bottom");
    current.theme = theme.matches ? "light" : "dark";
    current.columns = "date,author,commit";
    current.dateFormat = "relative";
    current.avatars = false;
    graphHost.replaceChildren(current);
    filePanel.slot = "file-preview";
    current.append(filePanel);
    const project = projectPath;
    const projectSignal = lifetime.signal;
    async function request<T>(name: string, args: Record<string, unknown>, signal?: AbortSignal): Promise<T> {
      const combined = signal ? AbortSignal.any([projectSignal, signal]) : projectSignal;
      combined.throwIfAborted();
      const result = await call<T>(name, { ...args, projectPath: project }, combined);
      combined.throwIfAborted();
      return result;
    }
    const provider: GitGraphProvider = {
      async getCapabilities() {
        return { protocolVersion: "1", history: true, details: true, compare: true, diff: true, workingTree: true, stashes: false, maxPageSize: 100, maxDiffBytes: 262144 };
      },
      async getHistory(query = {}) {
        const page = await request<Awaited<ReturnType<GitGraphProvider["getHistory"]>>>("coder.git_history", {
          ref: query.ref, refs: query.refs, cursor: query.cursor,
          limit: Math.min(query.limit ?? 100, 100), includeWorkingTree: true,
        }, query.signal);
        if (!query.cursor) {
          status.hidden = page.commits.length > 0;
          status.textContent = page.commits.length ? "" : "Пока нет коммитов и изменений. Создайте проект или клонируйте репозиторий через агента.";
        }
        return page;
      },
      getCommitDetails: (_repository, revision, signal) => request("coder.git_details", { revision }, signal),
      compare: (_repository, base, head, signal) => request("coder.git_compare", { base, head }, signal),
      getFileDiff: (_repository, base, head, path, context, signal) => request("coder.git_diff", { base, head, path, context }, signal),
    };
    current.addEventListener("gitgraph-commit-select", (event) => {
      selectedCommit = event.detail.commit;
      comparison = undefined;
      closeFile();
    });
    current.addEventListener("gitgraph-compare", (event) => {
      comparison = event.detail;
      closeFile();
    });
    current.addEventListener("gitgraph-details-close", () => {
      selectedCommit = undefined;
      comparison = undefined;
      closeFile();
    });
    current.addEventListener("gitgraph-error", () => { status.hidden = true; });
    current.addEventListener("gitgraph-refresh", () => {
      if (comparison) closeFile();
      else reloadFile?.();
      comparison = undefined;
    });
    current.addEventListener("gitgraph-file-open", (event) => {
      // The component's default viewer is a raw patch and has no root-commit diff.
      // Its public event lets the host supply a bounded, highlighted file viewer.
      event.preventDefault();
      const commit = selectedCommit;
      const head: GitGraphRevision | undefined = event.detail.head ?? comparison?.head ?? (commit && (commit.kind === "working-tree" ? { kind: "working-tree" } : { kind: "commit", oid: commit.oid }));
      if (!head) return;
      const base = head.kind === "working-tree" && !comparison ? undefined : event.detail.base ?? comparison?.base ?? (commit?.parents[0] ? { kind: "commit" as const, oid: commit.parents[0] } : undefined);
      const path = event.detail.change.path;
      closeFile();
      const load = (background = false) => {
        fileRequest?.abort();
        const job = new AbortController();
        fileRequest = job;
        fileDiff = undefined;
        filePanel.hidden = false;
        current.setAttribute("preview-open", "");
        container.classList.add("has-file");
        filename.textContent = path;
        filename.title = path;
        append.disabled = true;
        if (!background) diff.replaceChildren();
        fileStatus.textContent = background ? "Обновление diff…" : "Загрузка diff…";
        fileStatus.hidden = background;
        fileError.hidden = true;
        retry.hidden = true;
        filePanel.setAttribute("aria-busy", "true");
        void request<GitGraphFileDiff>("coder.git_diff", { base, head, path, context: 3 }, job.signal).then((result) => {
          if (fileRequest !== job || job.signal.aborted) return;
          fileDiff = result;
          showPatch(diff, result.patch);
          fileStatus.textContent = result.truncated ? "Показана только часть diff: достигнут лимит размера." : result.unavailableReason ?? (result.binary ? "Бинарный файл — текстовый diff недоступен." : result.patch ? "" : "Нет текстовых изменений.");
          fileStatus.hidden = !fileStatus.textContent;
          append.disabled = !canAppend || !result.patch || Boolean(appendRequest);
        }).catch((error: unknown) => {
          if (job.signal.aborted || projectSignal.aborted) return;
          fileStatus.hidden = true;
          fileError.textContent = error instanceof Error ? error.message : String(error);
          fileError.hidden = false;
          retry.hidden = false;
        }).finally(() => {
          if (fileRequest === job) filePanel.setAttribute("aria-busy", "false");
        });
      };
      reloadFile = (background = true) => load(background);
      load();
    });
    current.provider = provider;
  }

  append.addEventListener("click", async () => {
    if (!fileDiff?.patch || !canAppend) return;
    const patch = fileDiff;
    const request = new AbortController();
    appendRequest = request;
    const signal = AbortSignal.any([lifetime.signal, request.signal]);
    append.disabled = true;
    append.textContent = "Добавляю…";
    try {
      const result = await call<{ appended: boolean }>("brigade.appendPrompt", { text: `Проект: ${projectPath}\nФайл: ${patch.path}\n\n${patch.patch!.slice(0, 8000)}` }, signal);
      if (!result.appended) throw new Error("Host не подтвердил добавление в запрос");
      if (fileDiff === patch) { fileStatus.hidden = false; fileStatus.textContent = "Diff добавлен в поле ввода без отправки (до 8 000 символов)."; }
    } catch (error) {
      if (fileDiff === patch && !signal.aborted) { fileError.hidden = false; fileError.textContent = error instanceof Error ? error.message : String(error); }
    } finally {
      if (appendRequest !== request) return;
      appendRequest = undefined;
      append.textContent = "В чат";
      append.disabled = !canAppend || !fileDiff?.patch;
    }
  });

  return {
    connect() { connected = true; mount(); },
    activate() { active = true; if (graph) graph.refresh(); else mount(); },
    refresh() { graph?.refresh(); },
    setCanAppend(value: boolean) { canAppend = value; append.disabled = !value || !fileDiff?.patch || Boolean(appendRequest); },
    setProject(value: string) {
      if (projectPath === value) return;
      projectPath = value;
      lifetime.abort();
      lifetime = new AbortController();
      closeFile();
      selectedCommit = undefined;
      comparison = undefined;
      graphHost.replaceChildren();
      graph = undefined;
      status.textContent = "Загрузка истории…";
      status.hidden = false;
      mount();
    },
    close() { theme.removeEventListener("change", updateTheme); lifetime.abort(); closeFile(); graphHost.replaceChildren(); },
  };
}
