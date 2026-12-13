import { CircleCheck, CircleDashed, CircleX, GitBranch, GitCommitHorizontal } from "lucide";
import { icon } from "./icons";
import "./checks-panel.css";

type CallTool = <T>(name: string, args: Record<string, unknown>, signal?: AbortSignal) => Promise<T>;

type Changes = { status: "ready" | "not_repository" };
type CIJob = { id?: string; name?: string; status?: string; conclusion?: string; url?: string; stage?: string; allowFailure?: boolean };
type CIRun = CIJob & { ref?: string; jobs?: CIJob[]; jobsPartial?: boolean };
type Deployment = { id?: string; environment?: string; status?: string; url?: string; environmentUrl?: string; ref?: string; commitSha?: string };
type CI = {
  provider?: string;
  repository?: string;
  commitSha?: string;
  runs?: CIRun[];
  deployments?: Deployment[];
  partial?: boolean;
  warnings?: string[];
  fetchedAt?: string | number;
  refreshAfterSeconds?: number;
};
type HostError = Error & { reason?: string; retryAfterSeconds?: number };
type Capabilities = { getCI: boolean; appendPrompt: boolean };

const prerequisiteMessages: Record<string, string> = {
  "no-remote": "Проверки ещё не подключены: у проекта нет удалённого репозитория origin.",
  "no-head": "В проекте ещё нет коммитов. Проверки появятся после отправки первого коммита на GitHub или GitLab.",
  "not-configured": "Для репозитория не настроен провайдер проверок или доступ к нему.",
};

const errorMessages: Record<string, string> = {
  "unsupported-workspace": "Не удалось безопасно прочитать Git-метаданные проекта. Проверьте адрес origin и расположение .git в папке проекта.",
  "workspace-unavailable": "Не удалось прочитать Git-метаданные проекта. Проверьте доступность папки проекта.",
  "rate-limited": "Достигнут лимит запросов провайдера.",
  credentials: "Провайдер отклонил доступ. Проверьте токен и его права на этот репозиторий.",
  upstream: "Провайдер проверок временно недоступен.",
  "deadline-exceeded": "Провайдер не ответил вовремя.",
};

const statusLabels: Record<string, string> = {
  queued: "В очереди",
  pending: "Ожидает",
  requested: "Запрошено",
  waiting: "Ожидает",
  in_progress: "Выполняется",
  running: "Выполняется",
  active: "Выполняется",
  completed: "Завершено",
  success: "Успешно",
  successful: "Успешно",
  passed: "Успешно",
  failure: "Ошибка",
  failed: "Ошибка",
  cancelled: "Отменено",
  canceled: "Отменено",
  skipped: "Пропущено",
  neutral: "Нейтрально",
  timed_out: "Превышено время ожидания",
  timedout: "Превышено время ожидания",
  action_required: "Требуется действие",
  manual: "Ожидает ручного запуска",
};

function element<K extends keyof HTMLElementTagNameMap>(tag: K, text = "", className = ""): HTMLElementTagNameMap[K] {
  const node = document.createElement(tag);
  node.textContent = text;
  node.className = className;
  return node;
}

function errorText(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

function hostError(error: unknown): HostError | undefined {
  return error instanceof Error ? error as HostError : undefined;
}

function statusLabel(value: string | undefined): string {
  if (!value) return "Статус не указан";
  return statusLabels[value.toLowerCase()] ?? `Неизвестный статус: ${value}`;
}

function isFailure(value: string | undefined): boolean {
  return ["failure", "failed", "timed_out", "timedout", "action_required"].includes(value?.toLowerCase() ?? "");
}

function safeUrl(url: string | undefined): string | undefined {
  if (!url) return undefined;
  try {
    const parsed = new URL(url);
    return ["http:", "https:"].includes(parsed.protocol) && !parsed.username && !parsed.password ? url : undefined;
  } catch {
    return undefined;
  }
}

function formatDate(value: string | number | undefined): string | undefined {
  if (value === undefined) return undefined;
  const date = new Date(typeof value === "string" && /^\d+$/.test(value) ? Number(value) : value);
  return Number.isNaN(date.getTime()) ? undefined : date.toLocaleString("ru-RU");
}

export function createChecksPanel(container: HTMLElement, call: CallTool, openLink: (url: string) => Promise<void>) {
  container.className = "coder-panel coder-checks";
  container.id = "ci";
  container.setAttribute("aria-label", "Проверки");
  container.innerHTML = `
    <div class="coder-checks__toolbar">
      <div class="coder-checks__heading"><h1 class="coder-checks__title">Проверки</h1><p class="coder-checks__scope"></p></div>
      <div class="coder-checks__actions"><button class="brigade-plugin-button" type="button" data-refresh>Обновить</button><button class="brigade-plugin-button" type="button" data-cancel hidden>Отмена</button></div>
    </div>
    <p class="coder-checks__meta">Только отправленные коммиты. Локальные правки не учитываются.</p>
    <p class="coder-checks__status" role="status"></p>
    <p class="coder-checks__error" role="alert" hidden></p>
    <div class="coder-checks__content"></div>`;

  const scope = container.querySelector<HTMLElement>(".coder-checks__scope")!;
  const refresh = container.querySelector<HTMLButtonElement>("[data-refresh]")!;
  const cancel = container.querySelector<HTMLButtonElement>("[data-cancel]")!;
  const status = container.querySelector<HTMLElement>(".coder-checks__status")!;
  const error = container.querySelector<HTMLElement>(".coder-checks__error")!;
  const content = container.querySelector<HTMLElement>(".coder-checks__content")!;
  let projectPath = ".";
  let capabilities: Capabilities = { getCI: false, appendPrompt: false };
  let active = false;
  let closed = false;
  let request: AbortController | undefined;
  let appendRequest: AbortController | undefined;
  let checks: CI | undefined;
  let cooldownUntil = 0;
  let tick: number | undefined;
  let canceled = false;

  function setMessage(node: HTMLElement, text: string): void {
    node.textContent = text;
    node.hidden = !text;
  }

  function cooldownSeconds(): number {
    return Math.max(0, Math.ceil((cooldownUntil - Date.now()) / 1000));
  }

  function updateControls(): void {
    const cooling = cooldownSeconds() > 0;
    refresh.disabled = !active || !capabilities.getCI || Boolean(request) || cooling;
    refresh.textContent = cooling ? `Обновить · ${cooldownSeconds()} с` : "Обновить";
    refresh.title = cooling ? `Следующее обновление через ${cooldownSeconds()} с` : "Обновить проверки";
    cancel.hidden = !request;
    container.setAttribute("aria-busy", String(Boolean(request)));
  }

  function renderEmpty(message: string, action?: string): void {
    const empty = element("section", "", "coder-checks__empty");
    empty.append(element("p", message));
    if (action && capabilities.appendPrompt) {
      const button = element("button", "Разобрать с агентом", "brigade-plugin-button");
      button.type = "button";
      button.addEventListener("click", () => void appendDraft(button, action));
      empty.append(button);
    }
    content.replaceChildren(empty);
  }

  function openButton(url: string | undefined, label: string): HTMLButtonElement | undefined {
    const safe = safeUrl(url);
    if (!safe) return undefined;
    const button = element("button", label, "brigade-plugin-button");
    button.type = "button";
    button.addEventListener("click", async () => {
      button.disabled = true;
      button.setAttribute("aria-busy", "true");
      try {
        await openLink(safe);
      } catch (cause) {
        setMessage(error, errorText(cause));
      } finally {
        button.disabled = false;
        button.removeAttribute("aria-busy");
      }
    });
    return button;
  }

  async function appendDraft(button: HTMLButtonElement, subject: string): Promise<void> {
    if (!capabilities.appendPrompt || appendRequest) return;
    const controller = new AbortController();
    appendRequest = controller;
    button.disabled = true;
    button.textContent = "Добавляю…";
    const sha = checks?.commitSha;
    try {
      const result = await call<{ appended: boolean }>("brigade.appendPrompt", {
        text: `Проект: ${projectPath}${sha ? `\nКоммит: ${sha}` : ""}\n${subject}\nОпредели причину и предложи следующие шаги. Не меняй файлы и не отправляй коммиты.`,
      }, controller.signal);
      if (controller.signal.aborted) return;
      if (!result.appended) throw new Error("Не удалось добавить запрос в чат");
      setMessage(status, "Контекст проверки добавлен в поле ввода без отправки.");
    } catch (cause) {
      if (!controller.signal.aborted) setMessage(error, errorText(cause));
    } finally {
      if (appendRequest !== controller) return;
      appendRequest = undefined;
      button.disabled = false;
      button.textContent = "Разобрать с агентом";
    }
  }

  function outcome(job: CIJob, label: string) {
    const value = job.conclusion || job.status;
    const failure = isFailure(value) && !job.allowFailure;
    const passed = ["success", "successful", "passed"].includes(value?.toLowerCase() || "");
    const result = element("span", label, "coder-checks__outcome");
    result.classList.toggle("coder-checks__negative", failure);
    result.classList.toggle("coder-checks__passed", passed);
    result.prepend(icon(failure ? CircleX : passed ? CircleCheck : CircleDashed));
    return result;
  }

  function addRun(run: CIRun): HTMLElement {
    const card = element("article", "", "coder-checks__card");
    const heading = element("div", "", "coder-checks__card-heading");
    const title = element("h2", run.name || run.id || "Проверка", "coder-checks__card-title");
    const runState = statusLabel(run.conclusion || run.status);
    heading.append(title);
    if (run.ref) {
      const branch = element("span", run.ref, "coder-checks__branch");
      branch.prepend(icon(GitBranch, 14));
      heading.append(branch);
    }
    heading.append(outcome(run, runState));
    card.append(heading);
    for (const job of run.jobs || []) {
      const row = element("div", "", "coder-checks__job");
      const details = element("div", "", "coder-checks__job-details");
      details.append(element("strong", job.name || job.id || "Задание"));
      const jobState = [job.stage, statusLabel(job.conclusion || job.status), job.allowFailure ? "Ошибка допустима" : ""].filter(Boolean).join(" · ");
      details.append(outcome(job, jobState));
      row.append(details);
      const link = openButton(job.url, "Логи");
      if (link) row.append(link);
      if (capabilities.appendPrompt && isFailure(job.conclusion || job.status)) {
        const draft = element("button", "Разобрать с агентом", "brigade-plugin-button");
        draft.type = "button";
        const subject = `${run.name || run.id || "проверка"} / ${job.name || job.id || "job"}: ${jobState}`;
        draft.addEventListener("click", () => void appendDraft(draft, subject));
        row.append(draft);
      }
      card.append(row);
    }
    if (run.jobsPartial) card.append(element("p", "Список заданий неполный.", "coder-checks__warning"));
    if (capabilities.appendPrompt && isFailure(run.conclusion || run.status) &&
        !run.jobs?.some(job => isFailure(job.conclusion || job.status))) {
      const draft = element("button", "Разобрать с агентом", "brigade-plugin-button");
      draft.addEventListener("click", () => void appendDraft(draft, title.textContent + ": " + runState));
      card.append(draft);
    }
    const pipeline = openButton(run.url, "Открыть проверку");
    if (pipeline) card.append(pipeline);
    return card;
  }

  function addDeployment(deployment: Deployment): HTMLElement {
    const row = element("article", "", "coder-checks__deployment");
    const details = element("div", "", "coder-checks__job-details");
    details.append(element("h3", deployment.environment || deployment.id || "Развёртывание", "coder-checks__deployment-title"));
    details.append(element("p", [statusLabel(deployment.status), deployment.ref || deployment.commitSha || "Версия не указана"].join(" · "), "coder-checks__meta"));
    row.append(details);
    for (const link of [openButton(deployment.url, "Логи"), openButton(deployment.environmentUrl, "Открыть окружение")]) if (link) row.append(link);
    return row;
  }

  function renderChecks(): void {
    if (!checks) return;
    const provider = checks.provider === "github" ? "GitHub" : checks.provider === "gitlab" ? "GitLab" : checks.provider;
    scope.replaceChildren([provider, checks.repository].filter(Boolean).join(" / "), icon(GitCommitHorizontal),
      element("code", checks.commitSha ? checks.commitSha.slice(0, 10) : "Нет HEAD"));
    const nodes: HTMLElement[] = [];
    const fetchedAt = formatDate(checks.fetchedAt);
    if (checks.partial) nodes.push(element("p", "Данные неполные. Это не означает успешные проверки.", "coder-checks__warning"));
    for (const warning of checks.warnings || []) nodes.push(element("p", warning, "coder-checks__warning"));
    if ((checks.runs || []).length) nodes.push(...(checks.runs || []).map(addRun));
    else nodes.push(element("p", "Для этого коммита нет данных. Проверьте, отправлен ли он в репозиторий и настроены ли сборки для ветки.", "coder-checks__empty"));
    const deployments = checks.deployments || [];
    if (deployments.length) {
      nodes.push(element("h2", "Развёртывания", "coder-checks__section-title"));
      nodes.push(...deployments.map(addDeployment));
    }
    if (fetchedAt) nodes.push(element("p", `Получено: ${fetchedAt}`, "coder-checks__meta"));
    content.replaceChildren(...nodes);
  }

  function renderUnavailable(): void {
    scope.textContent = "";
    renderEmpty("В этой версии Brigade нет подключения к проверкам GitHub или GitLab.");
  }

  async function load(): Promise<void> {
    if (!active || closed || !capabilities.getCI || request || cooldownSeconds() > 0) return;
    const controller = new AbortController();
    request = controller;
    canceled = false;
    setMessage(error, "");
    setMessage(status, checks ? "Обновляю проверки…" : "Загружаю проверки HEAD…");
    updateControls();
    try {
      const probe = await call<Changes>("coder.changes", { projectPath, scope: "unstaged" }, controller.signal);
      if (controller.signal.aborted || request !== controller) return;
      if (probe.status === "not_repository") {
        checks = undefined;
        scope.textContent = "";
        renderEmpty("В папке проекта нет Git. Попросите агента создать или клонировать репозиторий. После отправки коммита здесь появятся его проверки.", "помоги создать или клонировать Git-проект");
        return;
      }
      const next = await call<CI>("brigade.coding.getCI", { projectPath }, controller.signal);
      if (controller.signal.aborted || request !== controller) return;
      checks = next;
      cooldownUntil = Date.now() + Math.max(15, next.refreshAfterSeconds || 30) * 1000;
      renderChecks();
      startTick();
    } catch (cause) {
      if (controller.signal.aborted || request !== controller) return;
      const details = hostError(cause);
      const reason = details?.reason || "";
      cooldownUntil = Date.now() + Math.max(30, details?.retryAfterSeconds || 0) * 1000;
      startTick();
      if (prerequisiteMessages[reason]) {
        checks = undefined;
        scope.textContent = "";
        renderEmpty(prerequisiteMessages[reason], `помоги устранить причину: ${prerequisiteMessages[reason]}`);
      } else {
        const prefix = checks ? "Показаны данные предыдущего ответа. " : "";
        setMessage(error, `${prefix}${errorMessages[reason] || errorText(cause)}`);
        if (!checks) renderEmpty("Не удалось получить проверки. Повторите запрос, когда станет доступна кнопка обновления.");
      }
    } finally {
      if (request === controller) {
        request = undefined;
        setMessage(status, canceled ? "Запрос отменён." : "");
        updateControls();
      }
    }
  }

  function startTick(): void {
    if (tick !== undefined) return;
    tick = window.setInterval(() => {
      if (cooldownSeconds() === 0) {
        window.clearInterval(tick);
        tick = undefined;
      }
      updateControls();
    }, 1000);
  }

  refresh.addEventListener("click", () => void load());
  cancel.addEventListener("click", () => {
    canceled = true;
    request?.abort();
  });

  return {
    setProject(path: string) {
      if (projectPath === path) return;
      projectPath = path;
      request?.abort();
      request = undefined;
      appendRequest?.abort();
      checks = undefined;
      cooldownUntil = 0;
      scope.textContent = "";
      setMessage(error, "");
      setMessage(status, active ? "Данные нового проекта ещё не загружены." : "");
      content.replaceChildren();
      updateControls();
      if (active && capabilities.getCI) void load();
    },
    setCapabilities(getCI: boolean, appendPrompt: boolean) {
      const becameAvailable = !capabilities.getCI && getCI;
      capabilities = { getCI, appendPrompt };
      if (!getCI) {
        setMessage(status, "");
        request?.abort();
        request = undefined;
      }
      if (!getCI) renderUnavailable();
      else if (checks) renderChecks();
      updateControls();
      if (active && becameAvailable && !checks) void load();
    },
    activate() {
      if (closed) return;
      active = true;
      if (!capabilities.getCI) renderUnavailable();
      else void load();
      updateControls();
      startTick();
    },
    deactivate() {
      active = false;
      canceled = false;
      setMessage(status, "");
      request?.abort();
      request = undefined;
      if (tick !== undefined) {
        window.clearInterval(tick);
        tick = undefined;
      }
      updateControls();
    },
    close() {
      closed = true;
      canceled = false;
      request?.abort();
      request = undefined;
      appendRequest?.abort();
      if (tick !== undefined) window.clearInterval(tick);
      tick = undefined;
    },
  };
}
