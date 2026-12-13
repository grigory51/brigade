import { Braces, ChevronDown, File, Folder, FileCode2, FileText, FileJson2, FileImage, FileCog, Search, FolderOpen, GitBranch, ChevronRight, PanelLeftClose, PanelLeftOpen } from "lucide";
import { icon } from "./icons";
import { FileTree, type FileTreeChildPageResult, type FileTreeLoadConnection } from "@pierre/trees";
import * as monaco from "monaco-editor/editor/editor.api.js";
import "monaco-editor/basic-languages/monaco.contribution.js";
import EditorWorker from "monaco-editor/editor/editor.worker.js?worker&inline";
import "./files-panel.css";
import treeStyles from "./file-tree.css?inline";

type CallTool = <T>(name: string, args: Record<string, unknown>, signal?: AbortSignal) => Promise<T>;
type WorkspaceEntry = { name: string; path: string; directory: boolean; symlink: boolean };
type WorkspaceList = { entries: WorkspaceEntry[]; nextPageToken: string };
type WorkspaceRead = { text: string; binary: boolean; truncated: boolean };
type OpenFile = {
  path: string;
  pinned: boolean;
  model?: monaco.editor.ITextModel;
  viewState?: monaco.editor.ICodeEditorViewState | null;
  result?: WorkspaceRead;
  request?: AbortController;
  error?: string;
};

// Studio uses two fixed columns so file names line up with folder names.
function treeIcons() {
  const symbols: string[] = [];
  function glyph(name: string, shape: Parameters<typeof icon>[0], chevron?: Parameters<typeof icon>[0]) {
    const image = icon(shape, 15);
    image.setAttribute("x", "16");
    symbols.push(`<symbol id="${name}" viewBox="0 0 32 16">${chevron ? icon(chevron, 14).outerHTML : ""}${image.outerHTML}</symbol>`);
    return { name, width: 32, height: 16, viewBox: "0 0 32 16" };
  }
  const code = glyph("code", FileCode2);
  return {
    set: "none" as const,
    folder: { open: glyph("open", FolderOpen, ChevronDown), closed: glyph("closed", Folder, ChevronRight) },
    remap: { "file-tree-icon-file": glyph("file", File) },
    byFileExtension: { js: code, jsx: code, ts: code, tsx: code, py: code, json: glyph("json", Braces) },
    spriteSheet: `<svg width="0" height="0" aria-hidden="true" style="position:absolute">${symbols.join("")}</svg>`,
  };
}

(self as typeof self & { MonacoEnvironment?: { getWorker: () => Worker } }).MonacoEnvironment = {
  getWorker: () => new EditorWorker(),
};

function languageForPath(path: string): string | undefined {
  const name = path.split("/").at(-1)?.toLowerCase() ?? "";
  if (name === "dockerfile") return "dockerfile";
  return {
    c: "c", cc: "cpp", cpp: "cpp", cs: "csharp", css: "css", go: "go", h: "cpp",
    htm: "html", html: "html", java: "java", js: "javascript", json: "json",
    jsx: "javascript", kt: "kotlin", kts: "kotlin", md: "markdown", py: "python",
    rs: "rust", sh: "shell", sql: "sql", svg: "xml", toml: "ini", ts: "typescript",
    tsx: "typescript", xml: "xml", yaml: "yaml", yml: "yaml",
  }[name.split(".").at(-1) ?? ""];
}

function errorText(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

function fileIcon(path: string): SVGElement {
  const extension = path.split(".").at(-1)?.toLowerCase();
  const shape = extension && ["md", "txt", "log"].includes(extension) ? FileText
    : extension && ["json", "jsonc"].includes(extension) ? FileJson2
    : extension && ["png", "jpg", "jpeg", "webp", "gif", "svg", "ico"].includes(extension) ? FileImage
    : extension && ["yaml", "yml", "toml", "ini", "env"].includes(extension) ? FileCog : FileCode2;
  return icon(shape, 16);
}

export function createFilesPanel(container: HTMLElement, call: CallTool) {
  container.classList.add("coder-files");
  container.dataset.view = "tree";
  container.innerHTML = `
    <div class="coder-files__body">
      <section class="coder-files__explorer" aria-label="Проводник проекта">
        <header class="coder-files__toolbar">
          <strong class="coder-files__project" data-project title=".">Проект</strong>
          <button class="coder-files__button coder-files__icon" type="button" data-search aria-label="Поиск по загруженным путям" title="Поиск по загруженным путям (Ctrl/⌘+P)"><svg class="coder-files__glyph" viewBox="0 0 24 24" aria-hidden="true"><circle cx="10.5" cy="10.5" r="6.5"/><path d="m16 16 5 5"/></svg></button>
          <button class="coder-files__button coder-files__icon" type="button" data-collapse aria-label="Свернуть папки" title="Свернуть папки"><svg class="coder-files__glyph" viewBox="0 0 24 24" aria-hidden="true"><rect x="7" y="7" width="13" height="13" rx="1"/><path d="M16 4H4v12m7-3h5"/></svg></button>
          <button class="coder-files__button coder-files__icon" type="button" data-refresh aria-label="Обновить файлы" title="Обновить дерево и текущий файл" disabled><svg class="coder-files__glyph" viewBox="0 0 24 24" aria-hidden="true"><path d="M20 11a8 8 0 1 0-2 6M20 4v7h-7"/></svg></button>
        </header>
        <div class="coder-files__scope" hidden><span data-scope></span></div>
        <div class="coder-files__tree" aria-label="Файлы проекта"></div>
        <div class="coder-files__tree-feedback" aria-live="polite"></div>
        <footer class="coder-files__explorer-footer">Двойной клик — оставить вкладку</footer>
      </section>
      <section class="coder-files__viewer" aria-label="Просмотр файла">
        <div class="coder-files__tabs" role="tablist" aria-label="Открытые файлы"></div>
        <header class="coder-files__toolbar coder-files__file-toolbar">
          <button class="coder-files__button coder-files__back" type="button" data-back>← Файлы</button>
          <button class="coder-files__button coder-files__icon coder-files__toggle" type="button" data-toggle-tree aria-label="Скрыть проводник" aria-expanded="true" title="Скрыть проводник"></button>
          <nav class="coder-files__path" data-path aria-label="Путь к файлу">Файл не выбран</nav>
          <button class="coder-files__button" type="button" data-pin hidden title="Оставить вкладку открытой (двойной клик по файлу)">Закрепить</button>
        </header>
        <div class="coder-files__content">
          <div class="coder-files__start">
            <span class="coder-files__start-context">Просмотр кода</span>
            <h2 class="coder-files__start-title">Файлы проекта</h2>
            <p class="coder-files__start-description">Откройте файл в дереве, изучите код и добавьте нужные строки в черновик для агента.</p>
            <button type="button" class="brigade-plugin-button coder-files__find">Найти файл <kbd class="coder-files__shortcut">Ctrl P</kbd></button>
            <span class="coder-files__start-hint">Поиск по загруженным папкам</span>
            <div class="coder-files__start-guide"><span>Клик — предпросмотр</span><span>Двойной клик — оставить вкладку</span></div>
          </div>
          <div class="coder-files__placeholder" role="status"></div>
          <div class="coder-files__editor" hidden></div>
        </div>
        <footer class="coder-files__footer">
          <span class="coder-files__file-status" role="status">Только чтение</span>
          <button class="coder-files__button" type="button" data-file-retry hidden>Повторить</button>
          <button class="coder-files__button" type="button" data-append disabled>В черновик</button>
        </footer>
        <p class="coder-files__notice" role="status" data-notice hidden></p>
      </section>
    </div>`;

  const query = <T extends HTMLElement>(selector: string): T => container.querySelector<T>(selector)!;
  const treeHost = query<HTMLElement>(".coder-files__tree");
  const treeFeedback = query<HTMLElement>(".coder-files__tree-feedback");
  const refresh = query<HTMLButtonElement>("[data-refresh]");
  const search = query<HTMLButtonElement>("[data-search]");
  const empty = query<HTMLElement>(".coder-files__start");
  const find = query<HTMLButtonElement>(".coder-files__find");
  empty.prepend(icon(FolderOpen, 32));
  find.prepend(icon(Search));
  find.querySelector("kbd")!.textContent = /Mac/.test(navigator.platform) ? "⌘ P" : "Ctrl P";
  find.addEventListener("click", openSearch);
  const collapse = query<HTMLButtonElement>("[data-collapse]");
  const tabsHost = query<HTMLElement>(".coder-files__tabs");
  const viewer = query<HTMLElement>(".coder-files__viewer");
  const filename = query<HTMLElement>("[data-path]");
  const editorHost = query<HTMLElement>(".coder-files__editor");
  const placeholder = query<HTMLElement>(".coder-files__placeholder");
  const fileStatus = query<HTMLElement>(".coder-files__file-status");
  const fileRetry = query<HTMLButtonElement>("[data-file-retry]");
  const pin = query<HTMLButtonElement>("[data-pin]");
  const append = query<HTMLButtonElement>("[data-append]");
  const notice = query<HTMLElement>("[data-notice]");
  const toggleTree = query<HTMLButtonElement>("[data-toggle-tree]");
  toggleTree.append(icon(PanelLeftClose));
  const theme = matchMedia("(prefers-color-scheme: dark)");
  const lifetime = new AbortController();
  let projectLifetime = new AbortController();
  let treeRequests = new AbortController();
  let refreshRequest: AbortController | undefined;
  let appendRequest: AbortController | undefined;
  let projectPath = ".";
  let connected = false;
  let active = false;
  let closed = false;
  let canAppend = false;
  let tree: FileTree | undefined;
  let connection: FileTreeLoadConnection | undefined;
  let unsubscribe: (() => void) | undefined;
  let editor: monaco.editor.IStandaloneCodeEditor | undefined;
  let files: OpenFile[] = [];
  let current: OpenFile | undefined;
  let queuedPath: string | undefined;
  let refreshError: string | undefined;
  let revealTarget: string | undefined;
  let feedbackSignature = "";
  const directoryErrors = new Map<string, string>();
  const symlinks = new Set<string>();

  function workspacePath(relative: string): string {
    return [projectPath === "." ? "" : projectPath.replace(/\/$/, ""), relative].filter(Boolean).join("/") || ".";
  }

  function pageFor(directory: string, result: WorkspaceList): FileTreeChildPageResult {
    const paths: string[] = [];
    const unloadedDirectories: string[] = [];
    for (const entry of result.entries) {
      if (!directory && [".git", ".brigade"].includes(entry.name)) continue;
      const path = `${directory}${entry.name}${entry.directory ? "/" : ""}`;
      paths.push(path);
      if (entry.directory) unloadedDirectories.push(path);
      if (entry.symlink) symlinks.add(path);
      else symlinks.delete(path);
    }
    return { paths, unloadedDirectories, ...(result.nextPageToken ? { nextCursor: result.nextPageToken } : {}) };
  }

  function renderTreeFeedback(): void {
    if (closed) return;
    refresh.disabled = !connected || Boolean(refreshRequest);
    refresh.setAttribute("aria-busy", String(Boolean(refreshRequest)));
    search.disabled = !tree;
    find.disabled = !tree;
    collapse.disabled = !tree;
    treeHost.setAttribute("aria-busy", String(Boolean(refreshRequest)));
    let status = "";
    if (!connected) status = "Подключение к workspace…";
    else if (!tree || refreshRequest) status = tree?.getVisibleCount() ? "Обновление файлов…" : "Загрузка файлов…";
    else if (tree.getSearchValue() && !tree.getSearchMatchingPaths().length) status = "Нет совпадений среди загруженных путей.";
    else if (!refreshError && !tree.getVisibleCount()) status = "Папка пуста.";
    const errors = [...directoryErrors];
    if (refreshError) errors.unshift(["", refreshError]);
    const signature = JSON.stringify([status, errors]);
    if (feedbackSignature === signature) return;
    feedbackSignature = signature;
    const focusedRetry = treeFeedback.contains(document.activeElement)
      ? (document.activeElement as HTMLElement).dataset.retry : undefined;
    treeFeedback.replaceChildren();
    if (status) {
      const text = document.createElement("p");
      text.className = "coder-files__message";
      text.textContent = status;
      treeFeedback.append(text);
    }
    for (const [path, message] of errors) {
      const row = document.createElement("div");
      row.className = "coder-files__error";
      const text = document.createElement("span");
      text.textContent = `${path || "Проект"}: ${message}`;
      const retry = document.createElement("button");
      retry.className = "coder-files__button";
      retry.type = "button";
      retry.textContent = "Повторить";
      retry.dataset.retry = path;
      retry.addEventListener("click", () => {
        if (!path) void reload();
        else {
          directoryErrors.delete(path);
          connection?.retry(path);
          renderTreeFeedback();
        }
      });
      row.append(text, retry);
      treeFeedback.append(row);
    }
    if (focusedRetry !== undefined) treeFeedback.querySelector<HTMLElement>(`[data-retry="${CSS.escape(focusedRetry)}"]`)?.focus();
  }

  function attachLoader(): void {
    if (!tree) return;
    const generation = treeRequests;
    connection = tree.loadOnExpand(async (directory, request) => {
      const signal = AbortSignal.any([lifetime.signal, projectLifetime.signal, generation.signal, request.signal]);
      try {
        const result = await call<WorkspaceList>("brigade.workspace.list", {
          path: workspacePath(directory.replace(/\/$/, "")),
          ...(request.cursor ? { pageToken: request.cursor } : {}),
        }, signal);
        signal.throwIfAborted();
        directoryErrors.delete(directory);
        if (result.nextPageToken && result.nextPageToken === request.cursor) throw new Error("Сервер вернул повторную страницу каталога.");
        return pageFor(directory, result);
      } catch (error) {
        if (!signal.aborted) directoryErrors.set(directory, errorText(error));
        throw error;
      }
    });
  }

  function ensureTree(): void {
    if (tree || !connected || !active || closed) return;
    tree = new FileTree({
      paths: [],
      flattenEmptyDirectories: false, initialExpansion: "closed", search: true,
      itemHeight: matchMedia("(pointer: coarse)").matches ? 44 : 22,
      fileTreeSearchMode: "hide-non-matches", searchBlurBehavior: "keep",
      icons: treeIcons(), unsafeCSS: treeStyles,
      labels: {
        searchPlaceholder: "Поиск файлов…", searchAriaLabel: "Поиск по загруженным путям проекта",
        folderLoading: "Загрузка…", folderLoadError: "Ошибка загрузки", contextMenuTrigger: "Действия с файлом",
      },
      getRowAttributes: (row) => ({ "data-coder-path": row.path }),
      renderRowDecoration: ({ item }) => symlinks.has(item.path) ? { text: "ссылка", title: "Символическая ссылка" } : null,
    });
    tree.render({ containerWrapper: treeHost });
    unsubscribe = tree.subscribe(() => {
      renderTreeFeedback();
      if (revealTarget && tree?.getItem(revealTarget)) {
        const path = revealTarget;
        revealTarget = undefined;
        selectTreeFile(path);
      }
    });
    void reload();
  }

  function updateAppend(): void {
    const selection = !editorHost.hidden ? editor?.getSelection() : undefined;
    const selected = selection && !selection.isEmpty();
    append.textContent = appendRequest ? "Добавление…" : selected ? "Строки в черновик" : "В черновик";
    append.disabled = !canAppend || !connected || !current?.result || Boolean(current.request || current.error || appendRequest);
    append.title = !canAppend ? "Host не разрешил добавление в черновик" : selected ? "Добавить ссылку на выделенные строки, не отправляя запрос" : "Добавить ссылку на файл, не отправляя запрос";
    append.setAttribute("aria-busy", String(Boolean(appendRequest)));
  }

  function ensureEditor(): monaco.editor.IStandaloneCodeEditor {
    if (!editor) {
      updateEditorTheme();
      editor = monaco.editor.create(editorHost, {
        automaticLayout: true, contextmenu: false, minimap: { enabled: false }, readOnly: true,
        domReadOnly: true, scrollBeyondLastLine: false, theme: "brigade-coder",
        ariaLabel: "Содержимое файла, только чтение", fontSize: 13, lineHeight: 22,
        fontFamily: "ui-monospace, SFMono-Regular, Menlo, Consolas, monospace",
        padding: { top: 16, bottom: 16 }, lineNumbersMinChars: 4,
        renderLineHighlight: "none", overviewRulerLanes: 0, hideCursorInOverviewRuler: true,
        scrollbar: { verticalScrollbarSize: 10, horizontalScrollbarSize: 10, useShadows: false },
      });
      editor.onDidChangeCursorSelection(() => { updateAppend(); updateFileStatus(); });
    }
    return editor;
  }

  function saveView(): void {
    if (current?.model && editor?.getModel() === current.model) current.viewState = editor.saveViewState();
  }

  function selectTreeFile(path: string): void {
    if (!tree) return;
    for (const selected of tree.getSelectedPaths()) if (selected !== path) tree.getItem(selected)?.deselect();
    const item = tree.getItem(path);
    if (item && !item.isSelected()) item.select();
    tree.scrollToPath(path, { focus: false });
  }

  function revealFile(path: string): void {
    if (!tree) return;
    revealTarget = undefined;
    if (tree.getSearchValue() && !tree.getSearchMatchingPaths().includes(path)) tree.closeSearch();
    const ancestors: string[] = [];
    const parts = path.split("/");
    for (let index = 1; index < parts.length; index++) ancestors.push(`${parts.slice(0, index).join("/")}/`);
    tree.setExpandedPaths([...new Set([...tree.getExpandedPaths(), ...ancestors])]);
    if (tree.getItem(path)) selectTreeFile(path);
    else revealTarget = path;
  }

  function renderTabs(): void {
    const focused = document.activeElement as HTMLElement | null;
    const focusedPath = tabsHost.contains(focused) ? focused?.dataset.path : undefined;
    const wasClose = focused?.classList.contains("coder-files__tab-close");
    tabsHost.replaceChildren();
    tabsHost.hidden = files.length === 0;
    for (const file of files) {
      const group = document.createElement("div");
      group.className = "coder-files__tab-group";
      group.setAttribute("role", "presentation");
      group.classList.toggle("is-active", file === current);
      group.classList.toggle("is-preview", !file.pinned);
      const button = document.createElement("button");
      button.type = "button";
      button.className = "coder-files__tab";
      button.dataset.path = file.path;
      button.setAttribute("role", "tab");
      button.id = `${container.id || "coder-files"}-tab-${encodeURIComponent(file.path)}`;
      button.setAttribute("aria-controls", `${container.id || "coder-files"}-viewer`);
      button.setAttribute("aria-selected", String(file === current));
      button.setAttribute("aria-label", `${file.path}${file.pinned ? "" : ", предпросмотр"}`);
      button.tabIndex = file === current ? 0 : -1;
      button.title = `${file.path}${file.pinned ? "" : " (предпросмотр, двойной клик закрепляет)"}`;
      button.append(fileIcon(file.path), document.createTextNode(file.path.split("/").at(-1) ?? file.path));
      if (files.some(other => other !== file && other.path.split("/").at(-1) === file.path.split("/").at(-1))) {
        const directory = document.createElement("span");
        directory.className = "coder-files__tab-directory";
        directory.textContent = file.path.includes("/") ? file.path.slice(0, file.path.lastIndexOf("/")) : ".";
        button.append(directory);
      }
      button.addEventListener("click", () => showFile(file));
      button.addEventListener("dblclick", () => { file.pinned = true; renderTabs(); renderFile(); });
      button.addEventListener("keydown", (event) => {
        const index = files.indexOf(file);
        const next = event.key === "Home" ? files[0] : event.key === "End" ? files.at(-1)
          : event.key === "ArrowRight" ? files[(index + 1) % files.length]
          : event.key === "ArrowLeft" ? files[(index + files.length - 1) % files.length] : undefined;
        if (next) { event.preventDefault(); showFile(next); focusTab(next.path); }
        else if (event.key === "Delete") { event.preventDefault(); closeFile(file); }
      });
      const close = document.createElement("button");
      close.type = "button";
      close.className = "coder-files__tab-close";
      close.dataset.path = file.path;
      close.textContent = "×";
      close.setAttribute("aria-label", `Закрыть ${file.path}`);
      close.title = `Закрыть ${file.path}`;
      close.tabIndex = file === current ? 0 : -1;
      close.addEventListener("click", () => closeFile(file));
      group.append(button, close);
      tabsHost.append(group);
    }
    if (focusedPath) tabsHost.querySelector<HTMLElement>(`.${wasClose ? "coder-files__tab-close" : "coder-files__tab"}[data-path="${CSS.escape(focusedPath)}"]`)?.focus();
    tabsHost.querySelector<HTMLElement>(".is-active")?.scrollIntoView({ block: "nearest", inline: "nearest" });
    viewer.id = `${container.id || "coder-files"}-viewer`;
    if (current) {
      viewer.setAttribute("role", "tabpanel");
      viewer.setAttribute("aria-labelledby", `${container.id || "coder-files"}-tab-${encodeURIComponent(current.path)}`);
    } else {
      viewer.removeAttribute("role");
      viewer.removeAttribute("aria-labelledby");
    }
  }

  function focusTab(path: string): void {
    tabsHost.querySelector<HTMLElement>(`.coder-files__tab[data-path="${CSS.escape(path)}"]`)?.focus();
  }

  function renderFile(): void {
    const file = current;
    filename.replaceChildren();
    if (file) {
      const parts = file.path.split("/");
      parts.forEach((part, index) => {
        if (index) filename.append(icon(ChevronRight, 12));
        if (index === parts.length - 1) {
          const leaf = document.createElement("span");
          leaf.className = "coder-files__path-leaf";
          leaf.textContent = part;
          filename.append(fileIcon(file.path), leaf);
        } else {
          const crumb = document.createElement("button");
          crumb.type = "button";
          crumb.className = "coder-files__button coder-files__crumb";
          crumb.textContent = part;
          crumb.title = `Показать папку ${parts.slice(0, index + 1).join("/")}`;
          crumb.addEventListener("click", () => {
            setExplorerVisible(true);
            container.dataset.view = "tree";
            const directory = `${parts.slice(0, index + 1).join("/")}/`;
            tree?.setExpandedPaths([...new Set([...(tree?.getExpandedPaths() ?? []), directory])]);
            tree?.scrollToPath(directory, { focus: true });
          });
          filename.append(crumb);
        }
      });
    }
    filename.title = file?.path ?? "";
    pin.hidden = !file || file.pinned;
    fileRetry.hidden = !file?.error;
    viewer.setAttribute("aria-busy", String(Boolean(file?.request)));
    const showText = Boolean(file?.model && !file.result?.binary);
    editorHost.hidden = !showText;
    empty.hidden = Boolean(file);
    placeholder.hidden = showText || !file;
    query<HTMLElement>(".coder-files__footer").hidden = !file;
    query<HTMLElement>(".coder-files__file-toolbar").hidden = !file;
    if (showText && file?.model) {
      const instance = ensureEditor();
      if (instance.getModel() !== file.model) {
        instance.setModel(file.model);
        if (file.viewState) instance.restoreViewState(file.viewState);
      }
      instance.layout();
    } else {
      editor?.setModel(null);
      placeholder.textContent = file?.error ?? (file?.request ? "Загрузка файла…" : file?.result?.binary
        ? "Бинарный файл нельзя показать как текст. Ссылку на него можно добавить в черновик."
        : "");
    }
    updateFileStatus();
    updateAppend();
  }

  function updateFileStatus(): void {
    const file = current;
    const position = editor?.getPosition();
    fileStatus.textContent = file?.request ? "Загрузка…" : file?.error ? `Ошибка: ${file.error}`
      : file?.result?.binary ? "Бинарный файл" : file?.result?.truncated ? "Только чтение · показана часть файла (лимит 1 МиБ)"
      : `Только чтение${file?.model ? ` · ${file.model.getLanguageId()} · строк: ${file.model.getLineCount().toLocaleString("ru-RU")}${position ? ` · ${position.lineNumber}:${position.column}` : ""}` : ""}`;
  }

  function updateEditorTheme(): void {
    const styles = getComputedStyle(container);
    // Monaco's token theme requires full hex colors, including after CSS minification.
    const token = (name: string): string => styles.getPropertyValue(name).trim()
      .replace(/^#([\da-f])([\da-f])([\da-f])$/i, "#$1$1$2$2$3$3");
    monaco.editor.defineTheme("brigade-coder", {
      base: theme.matches ? "vs-dark" : "vs", inherit: true, rules: [],
      colors: {
        "editor.background": token("--brigade-bg"),
        "editor.foreground": token("--brigade-text"),
        "editorLineNumber.foreground": token("--brigade-muted"),
        "editorLineNumber.activeForeground": token("--brigade-text"),
        "editorGutter.background": token("--brigade-bg"),
        "editor.selectionBackground": token("--brigade-surface-raised"),
        "editorCursor.foreground": token("--brigade-accent"),
      },
    });
    monaco.editor.setTheme("brigade-coder");
  }

  async function readFile(file: OpenFile): Promise<void> {
    file.request?.abort();
    const request = new AbortController();
    const signal = AbortSignal.any([lifetime.signal, projectLifetime.signal, request.signal]);
    file.request = request;
    file.error = undefined;
    if (file === current) renderFile();
    try {
      const result = await call<WorkspaceRead>("brigade.workspace.read", { path: workspacePath(file.path) }, signal);
      signal.throwIfAborted();
      if (file.request !== request) return;
      if (file === current) saveView();
      const previous = file.model;
      file.model = result.binary ? undefined : monaco.editor.createModel(result.text, languageForPath(file.path));
      file.result = result;
      if (editor && editor.getModel() === previous) editor.setModel(null);
      previous?.dispose();
    } catch (error) {
      if (!signal.aborted && file.request === request) file.error = errorText(error);
    } finally {
      if (file.request === request) {
        file.request = undefined;
        if (!closed && file === current) renderFile();
      }
    }
  }

  function showFile(file: OpenFile): void {
    saveView();
    current = file;
    notice.hidden = true;
    container.dataset.view = "file";
    renderTabs();
    if (!file.result && !file.request && !file.error) void readFile(file);
    else renderFile();
    revealFile(file.path);
  }

  function open(path: string, pinned = true): void {
    if (closed) return;
    // This public path is project-relative; workspace prefixing happens only at the API boundary.
    if (!path || path.startsWith("/") || path.endsWith("/") || path.includes("\\") || path.includes("\0") || path.split("/").includes("..")) {
      notice.hidden = false;
      notice.textContent = "Не удалось открыть файл: нужен относительный путь внутри проекта.";
      container.dataset.view = "file";
      return;
    }
    path = path.split("/").filter((part) => part && part !== ".").join("/");
    if (!path) return;
    if (!connected) { queuedPath = path; return; }
    ensureTree();
    let file = files.find((item) => item.path === path);
    if (!file) {
      if (!pinned) {
        const preview = files.find((item) => !item.pinned);
        if (preview) {
          if (editor?.getModel() === preview.model) editor?.setModel(null);
          preview.request?.abort();
          preview.model?.dispose();
          files = files.filter((item) => item !== preview);
        }
      }
      file = { path, pinned };
      files.push(file);
    } else if (pinned) file.pinned = true;
    showFile(file);
    if (container.clientWidth <= 640) focusTab(file.path);
  }

  function closeFile(file: OpenFile): void {
    const index = files.indexOf(file);
    const wasCurrent = file === current;
    file.request?.abort();
    if (editor?.getModel() === file.model) editor?.setModel(null);
    file.model?.dispose();
    files.splice(index, 1);
    if (wasCurrent) {
      current = undefined;
      const next = files[Math.min(index, files.length - 1)];
      if (next) showFile(next);
      else { renderTabs(); renderFile(); backToTree(); }
    } else renderTabs();
    if (current) focusTab(current.path);
  }

  async function reload(): Promise<void> {
    if (!connected || !active || closed || refreshRequest) return;
    const request = new AbortController();
    const signal = AbortSignal.any([lifetime.signal, projectLifetime.signal, request.signal]);
    refreshRequest = request;
    refreshError = undefined;
    renderTreeFeedback();
    if (current) void readFile(current);
    try {
      // replace/reset requires a complete listing, never one page of a larger directory.
      const paths: string[] = [];
      const unloadedDirectories: string[] = [];
      const cursors = new Set<string>();
      let cursor: string | undefined;
      do {
        const result = await call<WorkspaceList>("brigade.workspace.list", { path: projectPath, ...(cursor ? { pageToken: cursor } : {}) }, signal);
        signal.throwIfAborted();
        const page = pageFor("", result);
        paths.push(...page.paths);
        unloadedDirectories.push(...page.unloadedDirectories ?? []);
        cursor = page.nextCursor;
        if (cursor && cursors.has(cursor)) throw new Error("Сервер вернул повторную страницу каталога.");
        if (cursor) cursors.add(cursor);
      } while (cursor);
      if (!tree) return;
      const expanded = tree.getExpandedPaths();
      const focused = tree.getFocusedPath();
      const selected = tree.getSelectedPaths();
      const reveal = revealTarget ?? selected.find(path => !path.endsWith("/"));
      treeRequests.abort();
      connection?.dispose();
      treeRequests = new AbortController();
      directoryErrors.clear();
      tree.resetPaths(paths, { unloadedDirectories, initialExpandedPaths: expanded });
      attachLoader();
      tree.setExpandedPaths(expanded);
      if (reveal) revealFile(reveal);
      for (const path of selected) tree.getItem(path)?.select();
      if (focused && tree.getItem(focused)) tree.scrollToPath(focused, { focus: false });
    } catch (error) {
      if (!signal.aborted) refreshError = errorText(error);
    } finally {
      if (refreshRequest === request) { refreshRequest = undefined; renderTreeFeedback(); }
    }
  }

  async function appendReference(): Promise<void> {
    if (append.disabled || !current) return;
    const path = current.path;
    const selection = !editorHost.hidden ? editor?.getSelection() : undefined;
    let suffix = "";
    if (selection && !selection.isEmpty()) {
      const end = selection.endLineNumber > selection.startLineNumber && selection.endColumn === 1 ? selection.endLineNumber - 1 : selection.endLineNumber;
      suffix = `#L${selection.startLineNumber}${end > selection.startLineNumber ? `-L${end}` : ""}`;
    }
    const request = new AbortController();
    const signal = AbortSignal.any([lifetime.signal, projectLifetime.signal, request.signal]);
    appendRequest = request;
    notice.hidden = false;
    notice.textContent = `Добавление ссылки: ${path}${suffix}…`;
    updateAppend();
    try {
      const result = await call<{ appended: boolean }>("brigade.appendPrompt", { text: `Проект: ${projectPath}\nФайл: ${path}${suffix}` }, signal);
      signal.throwIfAborted();
      if (!result.appended) throw new Error("Host не подтвердил добавление в черновик.");
      notice.hidden = false;
      notice.textContent = `Добавлено в черновик: ${path}${suffix}. Запрос не отправлен.`;
    } catch (error) {
      if (!signal.aborted) {
        notice.hidden = false;
        notice.textContent = `Не удалось добавить ${path}: ${errorText(error)}. Нажмите «В черновик» для повтора.`;
      }
    } finally {
      if (appendRequest === request) { appendRequest = undefined; if (!closed) updateAppend(); }
    }
  }

  function backToTree(): void {
    setExplorerVisible(true);
    container.dataset.view = "tree";
    const item = current && tree?.getItem(current.path);
    if (item) tree?.scrollToPath(item.getPath(), { focus: true });
    else search.focus();
  }

  function openSearch(): void {
    setExplorerVisible(true);
    container.dataset.view = "tree";
    tree?.openSearch();
  }

  function setExplorerVisible(visible: boolean): void {
    container.classList.toggle("coder-files--tree-hidden", !visible);
    toggleTree.setAttribute("aria-expanded", String(visible));
    toggleTree.title = visible ? "Скрыть проводник" : "Показать проводник";
    toggleTree.setAttribute("aria-label", toggleTree.title);
    toggleTree.replaceChildren(icon(visible ? PanelLeftClose : PanelLeftOpen));
    editor?.layout();
  }

  function treeEventPath(event: Event): string | undefined {
    return event.composedPath().find((node): node is HTMLElement => node instanceof HTMLElement && Boolean(node.dataset.coderPath))?.dataset.coderPath;
  }

  treeHost.addEventListener("click", (event) => {
    const path = treeEventPath(event);
    if (path && !path.endsWith("/") && !event.ctrlKey && !event.metaKey && !event.shiftKey) open(path, false);
  }, { signal: lifetime.signal });
  treeHost.addEventListener("dblclick", (event) => {
    const path = treeEventPath(event);
    if (path && !path.endsWith("/")) open(path, true);
  }, { signal: lifetime.signal });
  treeHost.addEventListener("keydown", (event) => {
    if (event.key !== "Enter" || event.isComposing) return;
    const path = tree?.getFocusedPath();
    if (path && !path.endsWith("/")) {
      event.preventDefault();
      event.stopPropagation();
      tree?.closeSearch();
      open(path, true);
      focusTab(path);
    }
  }, { capture: true, signal: lifetime.signal });
  document.addEventListener("keydown", (event) => {
    if (container.hidden || event.isComposing || event.altKey) return;
    if ((event.ctrlKey || event.metaKey) && !event.shiftKey && event.key.toLowerCase() === "p") {
      event.preventDefault(); event.stopPropagation(); openSearch();
    } else if (event.composedPath().includes(container) && (event.ctrlKey || event.metaKey) && event.shiftKey && event.key === "Enter") {
      event.preventDefault(); event.stopPropagation(); void appendReference();
    }
  }, { capture: true, signal: lifetime.signal });
  refresh.addEventListener("click", () => void reload(), { signal: lifetime.signal });
  search.addEventListener("click", openSearch, { signal: lifetime.signal });
  collapse.addEventListener("click", () => { tree?.closeSearch(); tree?.setExpandedPaths([]); }, { signal: lifetime.signal });
  query<HTMLButtonElement>("[data-back]").addEventListener("click", backToTree, { signal: lifetime.signal });
  pin.addEventListener("click", () => { if (current) { current.pinned = true; renderTabs(); renderFile(); focusTab(current.path); } }, { signal: lifetime.signal });
  fileRetry.addEventListener("click", () => { if (current) void readFile(current); }, { signal: lifetime.signal });
  append.addEventListener("click", () => void appendReference(), { signal: lifetime.signal });
  toggleTree.addEventListener("click", () => {
    setExplorerVisible(container.classList.contains("coder-files--tree-hidden"));
  }, { signal: lifetime.signal });
  const updateTheme = (): void => { if (editor) updateEditorTheme(); };
  theme.addEventListener("change", updateTheme, { signal: lifetime.signal });
  renderTreeFeedback();
  renderFile();

  return {
    connect() {
      if (closed) return;
      connected = true;
      ensureTree();
      renderTreeFeedback();
      if (queuedPath) { const path = queuedPath; queuedPath = undefined; open(path); }
    },
    activate() { if (!closed) { active = true; ensureTree(); editor?.layout(); } },
    setCanAppend(value: boolean) { canAppend = value; updateAppend(); },
    open(path: string) {
      // Git can show changes made after the last read of a pinned tab.
      const cached = files.find(item => item.path === path);
      open(path);
      if (cached && current === cached && !cached.request) void readFile(cached);
    },
    setProject(path: string) {
      if (closed || projectPath === path) return;
      projectLifetime.abort();
      projectLifetime = new AbortController();
      treeRequests.abort();
      treeRequests = new AbortController();
      refreshRequest = undefined;
      appendRequest = undefined;
      connection?.dispose();
      unsubscribe?.();
      tree?.cleanUp();
      tree = undefined;
      treeHost.replaceChildren();
      directoryErrors.clear();
      symlinks.clear();
      refreshError = undefined;
      revealTarget = undefined;
      editor?.setModel(null);
      for (const file of files) { file.request?.abort(); file.model?.dispose(); }
      files = [];
      current = undefined;
      queuedPath = undefined;
      projectPath = path;
      const worktree = /(?:^|\/)\.brigade\/coder\/worktrees\/([^/]+)\/([^/]+)\/?$/.exec(path);
      const worktreeName = worktree && (worktree[2].length > 16 ? `…${worktree[2].slice(-8)}` : worktree[2]);
      query<HTMLElement>("[data-project]").textContent = worktree ? `Worktree · ${worktreeName}` : path === "." ? "Проект" : path.split("/").filter(Boolean).at(-1) ?? path;
      query<HTMLElement>("[data-project]").title = path;
      const scope = query<HTMLElement>(".coder-files__scope");
      scope.hidden = !worktree;
      query<HTMLElement>("[data-scope]").replaceChildren(icon(GitBranch, 14), document.createTextNode(worktree ? `Сессия · ${worktree[1].length > 16 ? `${worktree[1].slice(0, 8)}…` : worktree[1]}` : ""));
      scope.title = path;
      setExplorerVisible(true);
      container.dataset.view = "tree";
      notice.hidden = true;
      renderTabs();
      renderFile();
      ensureTree();
      renderTreeFeedback();
    },
    close() {
      if (closed) return;
      closed = true;
      lifetime.abort();
      projectLifetime.abort();
      treeRequests.abort();
      connection?.dispose();
      unsubscribe?.();
      tree?.cleanUp();
      editor?.dispose();
      for (const file of files) { file.request?.abort(); file.model?.dispose(); }
      files = [];
      current = undefined;
      treeHost.replaceChildren();
    },
  };
}
