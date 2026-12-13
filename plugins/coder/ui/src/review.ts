import { FileCode2, RefreshCw, ChevronDown, GitCompareArrows, CheckCheck, Search } from "lucide";
import { icon } from "./icons";
import "./review.css";

type CallTool = <T>(name: string, args: Record<string, unknown>, signal?: AbortSignal) => Promise<T>;
type FileChange = { path: string; index: string; worktree: string; originalPath?: string };
export type Changes = {
  status: "ready" | "not_repository";
  files: FileChange[];
  diff: string;
  statusTruncated: boolean;
  diffTruncated: boolean;
  warnings: string[];
};
type Scope = "staged" | "unstaged";
const labels: Record<string, string> = {
  A: "Добавлен", M: "Изменён", D: "Удалён", R: "Переименован", C: "Копия",
  U: "Конфликт", T: "Изменён тип", "?": "Новый",
};

export function changeMark(code: string): HTMLElement {
  const mark = document.createElement("span");
  mark.textContent = code;
  mark.className = "review-mark";
  mark.dataset.status = code;
  mark.title = labels[code] || code;
  mark.setAttribute("aria-label", mark.title);
  return mark;
}

export function createReview(container: HTMLElement, refresh: HTMLButtonElement, call: CallTool, openFile: (path: string) => void,
  showPatch: (container: HTMLElement, patch?: string) => void, showHistory?: () => void) {
  container.innerHTML = `
    <div role="status" class="review-message">Подключение к Brigade…</div>
    <div class="review-empty" hidden>
      <h2 class="review-empty__title"></h2>
      <p class="review-empty__description"></p>
      <button class="brigade-plugin-button review-empty__action" type="button">Открыть историю</button>
    </div>
    <div class="review-body" hidden>
      <aside class="review-sidebar" aria-label="Изменённые файлы">
        <label class="review-search"><input class="review-search__input" type="search" placeholder="Найти изменение…" aria-label="Фильтр изменённых файлов" /></label>
        <div class="review-list"></div>
        <p class="review-filter-empty" hidden>Нет совпадений. Попробуйте другой путь.</p>
        <footer class="review-legend">M изменён · A добавлен · D удалён · ? новый</footer>
      </aside>
      <section class="review-detail" hidden>
        <header class="review-head">
          <button class="brigade-plugin-button review-back">Назад</button>
          <div class="review-identity"><strong class="review-name"></strong><span class="review-baseline"></span></div>
          <button class="brigade-plugin-button" data-source>Файл</button>
          <button class="brigade-plugin-button" data-chat>В чат</button>
        </header>
        <div role="status" class="review-message" hidden></div>
        <button class="brigade-plugin-button review-retry" type="button" hidden>Повторить загрузку diff</button>
        <div class="coder-git-diff"></div>
      </section>
      <div class="review-prompt">Выберите файл для сравнения</div>
    </div>`;
  refresh.append(icon(RefreshCw));
  const status = container.querySelector<HTMLElement>('[role="status"]')!;
  const body = container.querySelector<HTMLElement>(".review-body")!;
  const list = container.querySelector<HTMLElement>(".review-list")!;
  const detail = container.querySelector<HTMLElement>(".review-detail")!;
  const diff = detail.querySelector<HTMLElement>(".coder-git-diff")!;
  const notice = detail.querySelector<HTMLElement>('[role="status"]')!;
  const source = detail.querySelector<HTMLButtonElement>("[data-source]")!;
  const chat = detail.querySelector<HTMLButtonElement>("[data-chat]")!;
  const title = detail.querySelector<HTMLElement>("strong")!;
  const back = detail.querySelector<HTMLButtonElement>(".review-back")!;
  const baseline = detail.querySelector<HTMLElement>(".review-baseline")!;
  const retry = detail.querySelector<HTMLButtonElement>(".review-retry")!;
  const empty = container.querySelector<HTMLElement>(".review-empty")!;
  const emptyTitle = empty.querySelector<HTMLElement>(".review-empty__title")!;
  const emptyDescription = empty.querySelector<HTMLElement>(".review-empty__description")!;
  const emptyAction = empty.querySelector<HTMLButtonElement>("button")!;
  const emptyIcon = icon(GitCompareArrows, 32);
  emptyIcon.classList.add("review-empty__icon");
  empty.prepend(emptyIcon);
  emptyAction.addEventListener("click", () => showHistory?.());
  const filter = container.querySelector<HTMLInputElement>(".review-search__input")!;
  container.querySelector(".review-search")!.prepend(icon(Search, 14));
  let signature = "";
  let retrySelection: (() => void) | undefined;
  let appending = false;
  let connected = false;
  let active = false;
  let requestedPath: string | undefined;
  let projectPath = ".";
  let canAppend = false;
  let read: AbortController | undefined;
  let file: AbortController | undefined;
  let selection: { path: string; scope: Scope; patch?: string } | undefined;

  function message(node: HTMLElement, text: string) {
    node.textContent = text;
    node.hidden = !text;
  }

  function closeFile() {
    file?.abort();
    appending = false;
    chat.setAttribute("aria-busy", "false");
    selection = undefined;
    detail.hidden = true;
    body.classList.remove("review-body--selected");
    diff.replaceChildren();
    retry.hidden = true;
    retrySelection = undefined;
    const row = list.querySelector<HTMLButtonElement>('[aria-pressed="true"]');
    row?.setAttribute("aria-pressed", "false");
    return row;
  }

  async function select(row: HTMLButtonElement, entry: FileChange, scope: Scope, background = false) {
    if (!background) closeFile();
    else file?.abort();
    const { path } = entry;
    const controller = new AbortController();
    file = controller;
    const { signal } = controller;
    if (!background) selection = { path, scope };
    title.textContent = title.title = path;
    baseline.textContent = scope === "staged" ? "HEAD → Индекс" : entry.index === "?" ? "Новый файл · ещё не отслеживается" : "Индекс → Рабочая копия";
    row.setAttribute("aria-pressed", "true");
    source.disabled = entry.worktree === "D" || (entry.index === "D" && !entry.worktree.trim());
    source.title = source.disabled ? "Файл удалён" : "Открыть текущую версию в проводнике";
    if (!background) { chat.disabled = true; chat.textContent = "В чат"; }
    chat.title = "Добавить изменения в черновик сообщения";
    detail.hidden = false;
    body.classList.add("review-body--selected");
    if (!background && getComputedStyle(back).display !== "none") back.focus();
    detail.setAttribute("aria-busy", String(!background));
    retry.hidden = true;
    retrySelection = () => void select(row, entry, scope);
    if (!background) message(notice, "Загружаю изменения…");
    try {
      const result = await call<Changes>("coder.changes", { projectPath, scope, path }, signal);
      signal.throwIfAborted();
      showPatch(diff, result.diff);
      const changed = selection?.patch !== result.diff;
      if (selection) selection.patch = result.diff;
      chat.disabled = !canAppend || !result.diff || appending;
      if (!background || changed || result.diffTruncated || result.warnings.length) message(notice, [
        result.diffTruncated ? "Показана только часть изменений." : "",
        ...result.warnings,
        !result.diff && !result.warnings.length ? "Текстовых изменений нет. Обновите список, если файл изменился." : "",
      ].filter(Boolean).join(" "));
    } catch (error) {
      if (!signal.aborted) { message(notice, "Не удалось показать изменения. " + String(error)); retry.hidden = false; }
    } finally {
      if (!signal.aborted) detail.setAttribute("aria-busy", "false");
    }
  }

  function render(result: Changes) {
    empty.hidden = true;
    const nextSignature = JSON.stringify([result.status, result.files, result.statusTruncated, result.warnings]);
    message(status, [result.statusTruncated ? "Список изменений неполный." : "", ...result.warnings].filter(Boolean).join(" "));
    if (!requestedPath && signature === nextSignature && !body.hidden) {
      const selectedRow = list.querySelector<HTMLButtonElement>('[aria-pressed="true"]');
      const entry = result.files.find(entry => entry.path === selection?.path);
      if (selectedRow && entry && selection && !appending) void select(selectedRow, entry, selection.scope, true);
      return;
    }
    signature = nextSignature;
    const previous = requestedPath ? undefined : selection;
    const scroll = list.scrollTop;
    closeFile();
    list.replaceChildren();
    body.hidden = !result.files.length;
    if (result.status === "not_repository") {
      body.hidden = true;
      empty.hidden = false;
      emptyIcon.replaceChildren(...icon(GitCompareArrows, 32).childNodes);
      emptyTitle.textContent = "В этой папке пока нет Git";
      emptyDescription.textContent = "Попросите агента создать репозиторий или клонировать существующий. Здесь появятся изменения файлов и история коммитов.";
      emptyAction.hidden = true;
      message(status, result.warnings.join(" "));
      return;
    }
    if (!result.files.length) {
      empty.hidden = false;
      emptyIcon.replaceChildren(...icon(CheckCheck, 32).childNodes);
      emptyTitle.textContent = "Нет локальных изменений";
      emptyDescription.textContent = "Рабочая копия чистая. Откройте историю, чтобы посмотреть коммиты или сравнить ветки.";
      emptyAction.hidden = !showHistory;
    }
    let first: HTMLButtonElement | undefined;
    let retained: HTMLButtonElement | undefined;
    for (const [label, scope] of [["В индексе", "staged"], ["Вне индекса", "unstaged"], ["Новые файлы", "unstaged"]] as const) {
      const group = result.files.filter(entry => {
        if (entry.index === "?") return label === "Новые файлы";
        return scope === "staged" ? entry.index.trim() : label === "Вне индекса" && entry.worktree.trim();
      });
      if (!group.length) continue;
      const section = document.createElement("details");
      section.className = "review-section";
      section.open = true;
      const heading = document.createElement("summary");
      heading.className = "review-group";
      const total = document.createElement("span");
      total.className = "review-group__count";
      total.textContent = String(group.length);
      heading.append(icon(ChevronDown, 14), label, total);
      section.append(heading);
      list.append(section);
      for (const entry of group) {
        const code = scope === "staged" ? entry.index : entry.worktree;
        const row = document.createElement("button");
        row.className = "review-row";
        row.type = "button";
        row.dataset.path = entry.path;
        const mark = changeMark(code);
        const name = document.createElement("span");
        name.className = "review-name";
        name.textContent = entry.path.split("/").at(-1)!;
        const folder = document.createElement("span");
        folder.className = "review-path";
        folder.textContent = entry.originalPath ? "← " + entry.originalPath : entry.path.slice(0, entry.path.lastIndexOf("/") + 1);
        if (!folder.textContent) folder.textContent = "Корень проекта";
        row.title = (labels[code] || code) + ": " + entry.path;
        row.setAttribute("aria-label", row.title);
        row.setAttribute("aria-pressed", "false");
        const identity = document.createElement("span");
        identity.className = "review-row__identity";
        identity.append(name, folder);
        row.append(icon(FileCode2, 16), identity, mark);
        row.addEventListener("click", () => void select(row, entry, scope));
        section.append(row);
        first ??= row;
        if (requestedPath === entry.path || (previous?.path === entry.path && previous.scope === scope)) retained = row;
      }
    }
    list.scrollTop = scroll;
    applyFilter();
    if (requestedPath && !retained) {
      message(status, "Файл больше не отображается в изменениях.");
      return;
    }
    if (retained) {
      retained.click();
      if (requestedPath) retained.scrollIntoView({ block: "nearest" });
    }
    else if (getComputedStyle(back).display === "none") first?.click();
  }

  async function activate(manual = false) {
    active = true;
    if (!connected || read) return;
    const controller = new AbortController();
    read = controller;
    refresh.disabled = true;
    container.setAttribute("aria-busy", String(!signature));
    refresh.setAttribute("aria-busy", String(manual || !signature));
    if (!signature) message(status, "Проверяю состояние Git…");
    try {
      // Scope limits the patch, not the status list. Avoid generating patches for every untracked file.
      const result = await call<Changes>("coder.changes", { projectPath, scope: "staged" }, controller.signal);
      if (!controller.signal.aborted) render(result);
    } catch (error) {
      if (!controller.signal.aborted) message(status, "Не удалось обновить Git. " + String(error));
    } finally {
      if (read === controller) {
        read = undefined;
        requestedPath = undefined;
        refresh.disabled = false;
        refresh.setAttribute("aria-busy", "false");
        container.setAttribute("aria-busy", "false");
      }
    }
  }

  function applyFilter() {
    const value = filter.value.trim().toLocaleLowerCase();
    let visible = 0;
    for (const section of list.querySelectorAll<HTMLElement>(".review-section")) {
      let matches = 0;
      for (const row of section.querySelectorAll<HTMLElement>(".review-row")) {
        row.hidden = !row.dataset.path?.toLocaleLowerCase().includes(value);
        if (!row.hidden) matches++;
      }
      section.hidden = matches === 0;
      section.querySelector<HTMLElement>(".review-group__count")!.textContent = String(matches);
      if (value) (section as HTMLDetailsElement).open = true;
      visible += matches;
    }
    list.hidden = visible === 0;
    container.querySelector<HTMLElement>(".review-filter-empty")!.hidden = visible > 0;
  }
  filter.addEventListener("input", applyFilter);
  filter.addEventListener("keydown", event => { if (event.key === "Escape") { filter.value = ""; applyFilter(); } });
  list.addEventListener("keydown", event => {
    if (!(event.target instanceof HTMLButtonElement) || event.altKey || event.ctrlKey || event.metaKey) return;
    const rows = [...list.querySelectorAll<HTMLButtonElement>(".review-section[open]:not([hidden]) .review-row:not([hidden])")];
    const index = rows.indexOf(event.target);
    const next = event.key === "Home" ? rows[0] : event.key === "End" ? rows.at(-1)
      : event.key === "ArrowDown" ? rows[Math.min(index + 1, rows.length - 1)]
      : event.key === "ArrowUp" ? rows[Math.max(0, index - 1)] : undefined;
    if (next) { event.preventDefault(); next.focus(); }
  });
  retry.addEventListener("click", () => retrySelection?.());

  refresh.addEventListener("click", () => void activate(true));
  back.addEventListener("click", () => closeFile()?.focus());
  source.addEventListener("click", () => { if (selection) openFile(selection.path); });
  chat.addEventListener("click", async () => {
    if (!canAppend || !selection?.patch || !file || appending) return;
    const { signal } = file;
    const { path, scope, patch } = selection;
    chat.disabled = true;
    appending = true;
    chat.setAttribute("aria-busy", "true");
    chat.textContent = "Добавляю…";
    try {
      const text = `Проект: ${projectPath}\nФайл: ${path} (${scope})\n\n${patch.slice(0, 8000)}${patch.length > 8000 ? "\n[Показан фрагмент]" : ""}`;
      const reply = await call<{ appended: boolean }>("brigade.appendPrompt", { text }, signal);
      signal.throwIfAborted();
      if (!reply.appended) throw new Error("Не удалось добавить изменения в чат");
      message(notice, "Изменения добавлены в черновик (до 8 000 символов).");
    } catch (error) {
      if (!signal.aborted) message(notice, String(error));
    } finally {
      if (!signal.aborted) { appending = false; chat.setAttribute("aria-busy", "false"); chat.disabled = !canAppend; chat.textContent = "В чат"; }
    }
  });

  return {
    connect() { connected = true; if (active) void activate(); },
    activate,
    show(path?: string) { requestedPath = path; filter.value = ""; void activate(); },
    setCanAppend(value: boolean) { canAppend = value; chat.disabled = !value || !selection?.patch || appending; },
    setProject(path: string) {
      if (path === projectPath) return;
      projectPath = path;
      signature = "";
      filter.value = "";
      empty.hidden = true;
      requestedPath = undefined;
      read?.abort();
      read = undefined;
      closeFile();
      body.hidden = true;
      list.replaceChildren();
      message(status, "");
    },
    close() { read?.abort(); closeFile(); },
  };
}
