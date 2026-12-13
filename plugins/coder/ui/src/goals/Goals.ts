import { ArrowLeft, ArrowUp, Check, CheckCheck, CircleAlert, CircleDashed, CirclePause, Files, GitBranch, LoaderCircle, MessageCircleQuestion, Plus, Square, Target } from "lucide";
import { icon } from "../icons";

const phases = {
  preparing: ["Готовим ветку", LoaderCircle],
  running: ["В работе", LoaderCircle],
  stopping: ["Остановка", LoaderCircle],
  stopped: ["Остановлено", CirclePause],
  failed: ["Ошибка", CircleAlert],
  review: ["На проверке", CircleDashed],
  done: ["Готово", CheckCheck],
} as const;

export type Goal = {
  id: string;
  objective: string;
  status: keyof typeof phases;
  worktree?: string;
  activity?: string;
  step: number;
  error?: string;
  pending?: string;
  messages?: { role: string; text: string }[];
  awaiting?: boolean;
  permission?: { id: string; title: string; command?: string; options: { optionId: string; name: string }[] };
};
type Reply = { goals: Goal[]; selected?: string };
type Call = <T>(name: string, args: Record<string, unknown>, signal?: AbortSignal) => Promise<T>;

function node<K extends keyof HTMLElementTagNameMap>(tag: K, text = "", style = "") {
  const el = document.createElement(tag);
  el.textContent = text;
  el.className = style;
  return el;
}

function busy(goal: Goal) {
  return ["preparing", "running", "stopping"].includes(goal.status);
}

function phase(goal: Goal) {
  const [label, shape] = goal.awaiting ? ["Нужен ответ", MessageCircleQuestion] as const : phases[goal.status];
  const el = node("span", "", "goal-status");
  el.dataset.state = goal.awaiting ? "waiting" : goal.status;
  el.append(icon(shape, 15), label);
  return el;
}

export function createGoalsPanel(root: HTMLElement, call: Call, open: (tab: "files" | "changes") => void) {
  root.innerHTML = `
    <div class="goals">
      <header class="goals-bar">
        <button class="brigade-plugin-button" data-back>Цели</button>
        <h2>Цели</h2>
        <div data-phase></div>
        <button class="brigade-plugin-button" data-action></button>
      </header>
      <div class="goal-links" hidden>
        <code><span>brigade/</span><bdi></bdi></code>
        <button class="brigade-plugin-button" data-new>Новая цель</button>
        <button class="brigade-plugin-button" data-files>Файлы</button>
        <button class="brigade-plugin-button" data-git>Git</button>
      </div>
      <div class="goal-feed" tabindex="0">
        <div data-thread></div>
        <div data-decision></div>
      </div>
      <div role="status"></div>
      <div role="alert"></div>
      <form class="goal-editor">
        <textarea rows="3" maxlength="8000"></textarea>
        <footer><span></span><button class="brigade-plugin-button" type="submit"></button></footer>
      </form>
    </div>`;
  const find = <T extends HTMLElement = HTMLElement>(s: string) => root.querySelector<T>(s)!;
  const back = find<HTMLButtonElement>("[data-back]");
  const newGoal = find<HTMLButtonElement>("[data-new]");
  newGoal.prepend(icon(Plus));
  const title = find("h2");
  const action = find<HTMLButtonElement>("[data-action]");
  const links = find(".goal-links");
  const feed = find(".goal-feed");
  const thread = find("[data-thread]");
  const decision = find("[data-decision]");
  const form = find<HTMLFormElement>("form");
  const input = find<HTMLTextAreaElement>("textarea");
  const send = find<HTMLButtonElement>("[type=submit]");
  const status = find("[role=status]");
  const alert = find("[role=alert]");
  let project = "";
  let enabled = false;
  let current: Goal | undefined;
  let request: AbortController | undefined;
  let mutating = false;
  let rendered = "";
  let decisionID = "";
  const drafts = new Map<string, string>();
  const key = () => project + "\0" + (current?.id ?? "");
  back.prepend(icon(ArrowLeft));
  find("[data-git]").prepend(icon(GitBranch));
  find("[data-files]").prepend(icon(Files));
  find("[data-git]").onclick = () => current && open("changes");
  find("[data-files]").onclick = () => current && open("files");

  function controls() {
    const active = current && busy(current);
    const pending = active && !!current?.pending;
    back.hidden = !current;
    action.hidden = !current;
    action.disabled = mutating || current?.status === "stopping";
    back.disabled = newGoal.disabled = mutating;
    form.hidden = !enabled || !project;
    input.readOnly = mutating;
    send.disabled = !input.value.trim() || mutating || !!pending || current?.status === "stopping";
    for (const button of root.querySelectorAll<HTMLButtonElement>("[data-thread] button, [data-decision] button")) button.disabled = mutating;
  }

  function draw(reply: Reply) {
    const next = reply.goals.find(item => item.id === reply.selected);
    const changed = current?.id !== next?.id;
    const hash = JSON.stringify(next ?? reply.goals);
    current = next;
    if (changed) input.value = drafts.get(key()) ?? "";
    if (rendered === hash) return;
    rendered = hash;
    const active = current && busy(current);
    title.hidden = !!current;
    const running = reply.goals.filter(busy).length;
    const indicator = find("[data-phase]");
    if (current) indicator.replaceChildren(phase(current));
    else indicator.textContent = running ? `В работе: ${running}` : "";
    action.replaceChildren(active ? icon(Square, 14) : icon(Check), active ? "Стоп" : "Завершить");
    action.title = active ? "Остановить агента этой цели" : "Отметить выполненной без слияния ветки";
    if (current?.status === "done") {
      action.textContent = "В архив";
      action.title = "Убрать из списка, сохранив ветку, файлы и историю на диске";
    }
    links.hidden = !current;
    find("code").hidden = find("[data-files]").hidden = find("[data-git]").hidden = !current?.worktree;
    find("code bdi").textContent = current?.worktree ? "…" + current.id.slice(-8) : "";
    find("code").title = current?.worktree ? "brigade/" + current.id : "";
    input.placeholder = current ? "Уточнение для этого агента…" : "Что поручить новому агенту?";
    input.setAttribute("aria-label", input.placeholder);
    find("footer span").textContent = !current ? "Новая ветка от HEAD" : active ? "После текущего шага" : "В той же рабочей копии";
    send.replaceChildren(current ? icon(ArrowUp) : icon(Plus), current ? "Уточнить" : running ? "Запустить параллельно" : "Запустить");
    const atEnd = feed.scrollHeight - feed.clientHeight - feed.scrollTop < 50;
    const items: HTMLElement[] = [];
    if (!current) {
      const completed = node("details");
      completed.open = !!thread.querySelector("details[open]");
      completed.append(node("summary", "Завершённые"));
      for (const goal of reply.goals) {
        const row = node("button", "", "brigade-plugin-button goal-row");
        row.dataset.id = goal.id;
        row.title = goal.objective;
        const info = node("span", "", "goal-identity");
        info.append(node("span", goal.objective));
        if (goal.worktree) {
          const meta = node("span", "", "goal-meta");
          meta.append(icon(GitBranch, 13), "brigade/…" + goal.id.slice(-8));
          if (goal.activity) meta.append(node("span", goal.activity));
          info.append(meta);
        }
        row.append(info, phase(goal));
        row.onclick = () => void run("list", goal.id);
        if (goal.status === "done") completed.append(row);
        else items.push(row);
      }
      if (completed.childElementCount > 1) items.push(completed);
      if (!items.length) {
        const empty = node("div", "", "goal-empty");
        empty.append(icon(Target, 30), node("strong", "Одна цель — один агент"), node("p", "Запускайте задачи параллельно. У каждого агента своя копия проекта. Изменения не сливаются автоматически."));
        items.push(empty);
      }
    } else {
      items.push(node("h3", current.objective));
      current.messages?.forEach((m, i) => {
        if (!m.text || (!i && m.role === "user" && m.text === current?.objective)) return;
        items.push(node("p", m.text, m.role === "user" ? "goal-user" : "goal-answer"));
      });
      if (current.activity) items.push(node("p", current.activity, "goal-tool"));
      if (current.error) items.push(node("p", current.error, "goal-error"));
      if (current.pending) items.push(node("p", (active ? "После текущего шага: " : "Не отправлено: ") + current.pending, "goal-tool"));
    }
    const focused = document.activeElement instanceof HTMLElement ? document.activeElement.dataset.id : "";
    thread.replaceChildren(...items);
    if (focused) thread.querySelector<HTMLButtonElement>('[data-id="' + CSS.escape(focused) + '"]')?.focus({ preventScroll: true });
    const ask = current?.permission;
    if ((ask?.id ?? "") !== decisionID) {
      decisionID = ask?.id ?? "";
      decision.replaceChildren();
      if (ask) {
        decision.append(node("strong", ask.title));
        if (ask.command) decision.append(node("pre", ask.command));
        for (const option of ask.options) {
          const button = node("button", option.name, "brigade-plugin-button");
          button.onclick = () => void run("decide", current?.id, { permissionId: ask.id, optionId: option.optionId });
          decision.append(button);
        }
      }
    }
    if (changed || (current && atEnd)) feed.scrollTop = current ? feed.scrollHeight : 0;
  }

  async function run(action: string, id = current?.id ?? "", args: Record<string, string> = {}, quiet = false) {
    if (!enabled || !project || mutating || (quiet && request)) return;
    request?.abort();
    const job = new AbortController();
    request = job;
    mutating = action !== "list" || id !== (current?.id ?? "");
    if (!quiet) {
      status.textContent = action === "list" ? "Загружаю цели…" : action === "create" ? "Запускаю агента…" : "Отправляю…";
      alert.textContent = "";
      controls();
    }
    try {
      const reply = await call<Reply>("brigade.coding.goals", { projectPath: project, action, id, ...args }, job.signal);
      job.signal.throwIfAborted();
      if (args.text) {
        drafts.delete(key());
        input.value = "";
      }
      // Создание не должно менять адресата следующего запроса на запущенного агента.
      draw(action === "create" ? { goals: reply.goals } : reply);
      if (action === "create" || (action === "list" && !id && !quiet)) {
        feed.scrollTop = 0;
        if (!root.hidden) input.focus({ preventScroll: true });
      }
      if (!quiet || alert.dataset.background) {
        alert.textContent = "";
        delete alert.dataset.background;
      }
    } catch (error) {
      if (!job.signal.aborted) {
        alert.textContent = error instanceof Error ? error.message : String(error);
        if (quiet) alert.dataset.background = "true";
        else delete alert.dataset.background;
      }
    } finally {
      if (request === job) {
        request = undefined;
        mutating = false;
        status.textContent = "";
        controls();
      }
    }
  }

  action.onclick = () => current && void run(busy(current) ? "stop" : current.status === "done" ? "archive" : "finish");
  back.onclick = newGoal.onclick = () => void run("list", "");
  input.oninput = () => {
    drafts.set(key(), input.value);
    controls();
  };
  input.onkeydown = event => {
    if (!event.isComposing && event.key === "Enter" && (event.ctrlKey || event.metaKey)) {
      event.preventDefault();
      if (!send.disabled) form.requestSubmit();
    }
  };
  form.onsubmit = event => {
    event.preventDefault();
    if (!send.disabled) void run(current ? "prompt" : "create", current?.id, { text: input.value.trim() });
  };

  function activate() {
    controls();
    if (!enabled || !project) {
      status.textContent = !enabled ? "Для работы с целями обновите Brigade." : "Подключаю проект…";
      return;
    }
    void run("list", current?.id, {}, !!rendered);
  }
  const timer = window.setInterval(() => {
    if (!root.hidden && !document.hidden) void run("list", current?.id, {}, true);
  }, 2000);
  return {
    activate,
    selection() { return current?.worktree ? current : undefined; },
    setEnabled(value: boolean) {
      enabled = value;
      if (!root.hidden) activate();
    },
    setProject(path: string) {
      request?.abort();
      request = undefined;
      mutating = false;
      current = undefined;
      project = path;
      input.value = drafts.get(key()) ?? "";
      rendered = "";
      decisionID = "";
      thread.replaceChildren();
      decision.replaceChildren();
      links.hidden = true;
      find("[data-phase]").replaceChildren();
      title.hidden = false;
      alert.textContent = "";
      if (!root.hidden) activate();
    },
    append(id: string, text: string) {
      if (mutating || current?.id !== id) throw new Error("Сначала откройте нужную цель");
      const next = [input.value, text].filter(Boolean).join("\n\n");
      if (next.length > input.maxLength) throw new Error("В уточнении больше 8 000 символов. Сократите выделение.");
      input.value = next;
      drafts.set(key(), next);
      controls();
    },
    focus() { input.focus(); },
    close() {
      window.clearInterval(timer);
      request?.abort();
    },
  };
}
