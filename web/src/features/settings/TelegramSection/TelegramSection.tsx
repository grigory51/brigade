import { useEffect, useId, useMemo, useState } from "react";
import { Bot, Briefcase, Check, Copy, ExternalLinkIcon, Loader2, Trash2 } from "lucide-react";
import { toast } from "sonner";
import {
  agentClient,
  authClient,
  mcpClient,
  telegramClient,
} from "@/api/client";
import type { AgentConnection } from "@/api/gen/brigade/v1/agent_pb";
import type { AgentImagesSettings } from "@/api/gen/brigade/v1/auth_pb";
import type { McpServer } from "@/api/gen/brigade/v1/mcp_pb";
import type { TelegramBot, TelegramInlineSettings } from "@/api/gen/brigade/v1/telegram_pb";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import {
  Badge,
  DangerZone,
  Description,
  ExternalLink,
  FieldLabel,
  Loading,
  SecretNote,
  SectionHeader,
  Toggle,
  errorText,
} from "../ui";
import { TelegramInlineForm } from "./components/TelegramInlineForm/TelegramInlineForm";

const BASE_IMAGE = "__base__";

type Draft = {
  id: string;
  connectionId: string;
  image: string;
  mcpServerIds: string[];
  sessionMode: "threads" | "chat";
  newSessionAction: "archive" | "delete";
  sendDelaySeconds: number;
  inline: Pick<TelegramInlineSettings, "enabled" | "modelId" | "instruction">;
};

const emptyDraft = (): Draft => ({
  id: "",
  connectionId: "",
  image: "",
  mcpServerIds: [],
  sessionMode: "threads",
  newSessionAction: "archive",
  sendDelaySeconds: 5,
  inline: { enabled: false, modelId: "", instruction: "" },
});

export function TelegramSection({
  bots,
  mode,
  selectedId,
  onSelect,
  onChange,
}: {
  bots: TelegramBot[] | null;
  mode: string;
  selectedId: string;
  onSelect: (id: string) => void;
  onChange: (bots: TelegramBot[]) => void;
}) {
  const [draft, setDraft] = useState<Draft>(emptyDraft);
  const [token, setToken] = useState("");
  const [connections, setConnections] = useState<AgentConnection[] | null>(null);
  const [mcp, setMcp] = useState<McpServer[]>([]);
  const [images, setImages] = useState<AgentImagesSettings | null>(null);
  const [bindingURL, setBindingURL] = useState("");
  const [saving, setSaving] = useState(false);
  const [binding, setBinding] = useState(false);
  const [copied, setCopied] = useState(false);
  const sessionModeHintId = useId();
  const newSessionActionHintId = useId();

  useEffect(() => {
    let alive = true;
    void Promise.all([
      agentClient.listConnections({}),
      mcpClient.listServers({}),
      authClient.getAgentImages({}),
    ]).then(([agentResult, mcpResult, imageResult]) => {
      if (!alive) return;
      setConnections(agentResult.connections);
      setMcp(mcpResult.servers);
      setImages(imageResult);
    }).catch(() => alive && setConnections([]));
    return () => { alive = false; };
  }, []);

  const selected = useMemo(
    () => bots?.find((bot) => bot.id === draft.id),
    [bots, draft.id],
  );

  useEffect(() => {
    if (!bots || !connections) return;
    const bot = selectedId === "new"
      ? undefined
      : bots.find((item) => item.id === selectedId) ?? bots[0];
    if (!bot) {
      setDraft({ ...emptyDraft(), connectionId: connections[0]?.id ?? "" });
      setToken("");
      setBindingURL("");
      return;
    }
    if (!selectedId) onSelect(bot.id);
    // У старых ботов authProfile содержал профиль авторизации вместо ID подключения.
    const connection = connections.find((item) => item.id === bot.authProfile)
      ?? connections.find((item) => item.agentType === bot.agentType && item.authProfile === bot.authProfile);
    setDraft({
      id: bot.id,
      connectionId: connection?.id ?? "",
      image: bot.image,
      mcpServerIds: bot.mcpServerIds,
      sessionMode: bot.sessionMode === "chat" ? "chat" : "threads",
      newSessionAction: bot.newSessionAction === "delete" ? "delete" : "archive",
      sendDelaySeconds: bot.sendDelaySeconds ?? 5,
      inline: {
        enabled: bot.inline?.enabled ?? false,
        modelId: bot.inline?.modelId ?? "",
        instruction: bot.inline?.instruction ?? "",
      },
    });
    setToken("");
    setBindingURL("");
  }, [bots, connections, selectedId, onSelect]);

  useEffect(() => {
    if (!bindingURL || selected?.ownerConnected) return;
    const timer = window.setInterval(() => {
      void telegramClient.listBots({})
        .then((result) => onChange(result.bots))
        .catch(() => window.clearInterval(timer));
    }, 2000);
    return () => window.clearInterval(timer);
  }, [bindingURL, selected?.ownerConnected, onChange]);

  if (!bots || connections === null) return <Loading />;

  const connection = connections.find((item) => item.id === draft.connectionId);
  const patch = (next: Partial<Draft>) => setDraft((current) => ({ ...current, ...next }));

  const changeConnection = (next: Pick<Draft, "connectionId"> | Pick<Draft, "image">) => {
    patch({ ...next, inline: { ...draft.inline, modelId: "" } });
  };

  const save = async () => {
    if (!connection) return;
    setSaving(true);
    try {
      const saved = await telegramClient.saveBot({
        bot: {
          id: draft.id,
          agentType: connection.agentType,
          authProfile: connection.id,
          image: draft.image,
          mcpServerIds: draft.mcpServerIds,
          sessionMode: draft.sessionMode,
          newSessionAction: draft.sessionMode === "threads" ? "archive" : draft.newSessionAction,
          sendDelaySeconds: draft.sendDelaySeconds,
          inline: { ...draft.inline, modelId: draft.inline.modelId.trim() },
        },
        token,
      });
      onChange([...bots.filter((bot) => bot.id !== saved.id), saved]);
      onSelect(saved.id);
      setToken("");
      toast.success("Telegram-бот сохранён");
      if (!saved.ownerConnected) {
        const link = await telegramClient.createBindingLink({ id: saved.id });
        setBindingURL(link.url);
      }
    } catch (error) {
      toast.error(errorText(error, "Не удалось сохранить Telegram-бота"));
    } finally {
      setSaving(false);
    }
  };

  const createBinding = async () => {
    if (!draft.id) return;
    setBinding(true);
    try {
      const result = await telegramClient.createBindingLink({ id: draft.id });
      setBindingURL(result.url);
    } catch (error) {
      toast.error(errorText(error, "Не удалось создать ссылку привязки"));
    } finally {
      setBinding(false);
    }
  };

  const remove = async () => {
    if (!draft.id) return;
    try {
      await telegramClient.deleteBot({ id: draft.id });
      const next = bots.filter((bot) => bot.id !== draft.id);
      onChange(next);
      onSelect(next[0]?.id ?? "new");
      toast.success("Telegram-бот удалён");
    } catch (error) {
      toast.error(errorText(error, "Не удалось удалить Telegram-бота"));
    }
  };

  const copyBinding = async () => {
    await navigator.clipboard.writeText(bindingURL);
    setCopied(true);
    window.setTimeout(() => setCopied(false), 1400);
  };

  return (
    <>
      <SectionHeader
        title={selected ? `@${selected.username}` : "Новый Telegram-бот"}
        badge={selected && (
          <Badge on={selected.ownerConnected}>
            {selected.ownerConnected ? "подключён" : "не привязан"}
          </Badge>
        )}
      >
        <Description>
          Общайтесь с агентом в чате с ботом, сохраняйте переписки Telegram Business в Brigade и готовьте ответы через Telegram Inline.
          {" "}Updates получает инстанс через {" "}
          <span className="font-mono">{mode}</span>.
        </Description>
      </SectionHeader>

      <div className="flex items-center gap-2 pt-2"><Bot className="size-4 text-primary" /><h3 className="text-sm font-semibold">Чат с ботом</h3></div>

      <div className="flex flex-col gap-2">
        <FieldLabel>Режим сессий</FieldLabel>
        <Select
          value={draft.sessionMode}
          onValueChange={(value: Draft["sessionMode"]) => patch({ sessionMode: value })}
          disabled={saving}
        >
          <SelectTrigger aria-label="Режим сессий" aria-describedby={sessionModeHintId} className="h-[41px] w-full">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="threads">Треды</SelectItem>
            <SelectItem value="chat">Обычный</SelectItem>
          </SelectContent>
        </Select>
        <p id={sessionModeHintId} className="text-xs leading-relaxed text-muted-foreground">
          {draft.sessionMode === "threads"
            ? "Каждый топик — отдельная сессия. /new архивирует текущую; следующее сообщение создаёт новую."
            : "Одна сессия на чат без разделения по топикам. /new архивирует или удаляет предыдущую и сразу создаёт новую."}
          {" "}Смена режима не удаляет старые сессии.
        </p>
      </div>

      {draft.sessionMode === "chat" && (
        <div className="flex flex-col gap-2">
          <FieldLabel>При /new</FieldLabel>
          <Select
            value={draft.newSessionAction}
            onValueChange={(value: Draft["newSessionAction"]) => patch({ newSessionAction: value })}
            disabled={saving}
          >
            <SelectTrigger aria-label="При /new" aria-describedby={newSessionActionHintId} className="h-[41px] w-full">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="archive">Архивировать</SelectItem>
              <SelectItem value="delete">Удалять</SelectItem>
            </SelectContent>
          </Select>
          <p id={newSessionActionHintId} className="text-xs leading-relaxed text-muted-foreground">
            {draft.newSessionAction === "archive"
              ? "Для архивации нужен репозиторий заметок. При ошибке история не удаляется."
              : "История Brigade удаляется необратимо. Сообщения в Telegram остаются."}
          </p>
        </div>
      )}
      {draft.sessionMode === "threads" && (
        <Description>Для архивации нужен репозиторий заметок. При ошибке история не удаляется.</Description>
      )}

      {images && images.images.length > 0 && (
        <div className="flex flex-col gap-2">
          <FieldLabel>Docker-образ</FieldLabel>
          <Select value={draft.image || BASE_IMAGE} disabled={saving} onValueChange={(image) => changeConnection({ image: image === BASE_IMAGE ? "" : image })}>
            <SelectTrigger aria-label="Docker-образ" className="h-[41px] w-full"><SelectValue /></SelectTrigger>
            <SelectContent>
              <SelectItem value={BASE_IMAGE}>Базовый ({images.defaultImage})</SelectItem>
              {images.images.map((image) => <SelectItem key={image.image} value={image.image}>{image.name || image.image}</SelectItem>)}
            </SelectContent>
          </Select>
        </div>
      )}

      {mcp.length > 0 && (
        <div className="flex flex-col gap-2">
          <FieldLabel>MCP-серверы</FieldLabel>
          <div className="divide-y overflow-hidden rounded-[11px] border bg-[#1c1b1a]">
            {mcp.map((server) => {
              const on = draft.mcpServerIds.includes(server.id);
              return (
                <button
                  key={server.id}
                  type="button"
                  aria-pressed={on}
                  onClick={() => patch({
                    mcpServerIds: on
                      ? draft.mcpServerIds.filter((id) => id !== server.id)
                      : [...draft.mcpServerIds, server.id],
                  })}
                  className="flex w-full items-center gap-3 px-3.5 py-3 text-left transition-colors hover:bg-[#232221]"
                >
                  <span className="min-w-0 flex-1 truncate text-[13px]">{server.name}</span>
                  <Toggle on={on} />
                </button>
              );
            })}
          </div>
        </div>
      )}

      <div className="flex flex-wrap items-center gap-2 pt-2"><Briefcase className="size-4 text-primary" /><h3 className="text-sm font-semibold">Telegram Business</h3>{selected?.businessConnected && <span className={selected.businessCanReply ? "rounded-full bg-success/10 px-2 py-0.5 text-[11px] text-success" : "rounded-full bg-warning/10 px-2 py-0.5 text-[11px] text-warning"}>{selected.businessCanReply ? "подключён" : "только чтение"}</span>}</div>
      <Description>Каждый чат с клиентом появляется в боковом списке. Автоответа нет: агент готовит черновик по кнопке, отправляете вы.</Description>
      <div className="divide-y">
        {[
          { ready: Boolean(selected?.ownerConnected), title: "Бот привязан к вашему аккаунту", hint: selected?.ownerUsername ? `@${selected.ownerUsername}` : "Откройте ссылку привязки после сохранения бота" },
          { ready: Boolean(selected?.businessConnected), title: "Бот добавлен в Telegram Business", hint: "Telegram → Настройки → Telegram для бизнеса → Чат-боты" },
          { ready: Boolean(selected?.businessCanReply), title: "Боту разрешено отвечать", hint: "В настройках чат-бота включите право отвечать. Без него черновик можно скопировать." },
        ].map((step, index) => <div key={step.title} className="flex gap-3 py-3.5"><span className={step.ready ? "flex size-[22px] shrink-0 items-center justify-center rounded-full bg-success/15 text-success" : "flex size-[22px] shrink-0 items-center justify-center rounded-full bg-warning/15 text-xs font-semibold text-warning"}>{step.ready ? <Check className="size-3.5" /> : index + 1}</span><div className="min-w-0"><p className="text-[13px]">{step.title}</p><p className="mt-0.5 text-xs leading-relaxed text-muted-foreground">{step.hint}</p></div></div>)}
      </div>
      <div className="grid gap-3 sm:grid-cols-2">
        <div className="space-y-2">
          <FieldLabel>Агент для чата и черновиков</FieldLabel>
          <Select value={draft.connectionId} disabled={saving || !connections.length} onValueChange={(connectionId) => changeConnection({ connectionId })}>
            <SelectTrigger aria-label="Агент для чата и черновиков" className="h-[41px] w-full">
              <SelectValue placeholder="Выберите подключение" />
            </SelectTrigger>
            <SelectContent>
              {connections.map((connection) => <SelectItem key={connection.id} value={connection.id}>{connection.name}</SelectItem>)}
            </SelectContent>
          </Select>
          {!connection && (draft.id || !connections.length) && (
            <p role="alert" className="text-xs leading-relaxed text-muted-foreground">
              {connections.length ? "Сохранённое подключение недоступно. Выберите другое." : "Нет доступных подключений агента."}
            </p>
          )}
        </div>
        <div className="space-y-2"><FieldLabel>Отмена отправки</FieldLabel><Select value={String(draft.sendDelaySeconds)} onValueChange={(value) => patch({ sendDelaySeconds: Number(value) })}><SelectTrigger aria-label="Отмена отправки" className="h-[41px] w-full"><SelectValue /></SelectTrigger><SelectContent><SelectItem value="0">Без задержки</SelectItem><SelectItem value="5">5 секунд</SelectItem><SelectItem value="10">10 секунд</SelectItem></SelectContent></Select></div>
      </div>

      <TelegramInlineForm
        key={draft.id}
        connection={{ agentType: connection?.agentType ?? "", authProfile: draft.connectionId, image: draft.image }}
        value={draft.inline}
        onChange={(inline) => patch({ inline })}
        saving={saving}
        username={selected?.username}
        ownerConnected={selected?.ownerConnected ?? false}
      />

      <div className="flex flex-col gap-2">
        <FieldLabel>{selected?.tokenSet ? "Новый BotFather token" : "BotFather token"}</FieldLabel>
        <Input type="password" value={token} onChange={(event) => setToken(event.target.value)} placeholder={selected?.tokenSet ? "Пусто — не менять" : "123456:ABC…"} autoComplete="off" className="h-[41px] bg-[#1c1b1a] font-mono text-[12.5px]" />
        <SecretNote>Шифруется на сервере и обратно не отдаётся</SecretNote>
      </div>

      <div className="flex flex-wrap items-center gap-2">
        <Button disabled={saving || !connection || (!draft.id && !token.trim())} onClick={() => void save()}>
          {saving && <Loader2 className="size-4 animate-spin" />}
          Сохранить
        </Button>
        {selected && (
          <Button variant="outline" disabled={binding} onClick={() => void createBinding()}>
            {binding && <Loader2 className="size-4 animate-spin" />}
            {selected.ownerConnected ? "Перепривязать владельца" : "Подключить Telegram"}
          </Button>
        )}
      </div>

      {bindingURL && (
        <div className="flex flex-col gap-2 rounded-[11px] border bg-[#1c1b1a] p-3.5">
          <div className="text-[13px]">Откройте ссылку под своим Telegram-аккаунтом</div>
          <div className="flex flex-wrap gap-2">
            <Button asChild size="sm">
              <a href={bindingURL} target="_blank" rel="noreferrer">
                <ExternalLinkIcon className="size-3.5" /> Открыть Telegram
              </a>
            </Button>
            <Button variant="outline" size="sm" onClick={() => void copyBinding()}>
              {copied ? <Check className="size-3.5" /> : <Copy className="size-3.5" />}
              {copied ? "Скопировано" : "Копировать"}
            </Button>
          </div>
          <p className="text-[11.5px] text-[#6c695f]">Ссылка одноразовая и действует 15 минут.</p>
        </div>
      )}

      {selected && (
        <div className="flex flex-col gap-2 rounded-[11px] border bg-[#1c1b1a] p-3.5 text-[12px]">
          <div className="flex justify-between gap-3">
            <span className="text-muted-foreground">Владелец</span>
            <span className="min-w-0 break-all text-right">{selected.ownerConnected ? `@${selected.ownerUsername || "подключён"}` : "не привязан"}</span>
          </div>
          <div className="flex justify-between gap-3">
            <span className="text-muted-foreground">Топики в личном чате</span>
            <span>{selected.hasTopicsEnabled ? "доступны" : "не включены"}</span>
          </div>
          <div className="flex justify-between gap-3">
            <span className="text-muted-foreground">Guest Mode</span>
            <span>{selected.supportsGuestQueries ? "доступен" : "не включён"}</span>
          </div>
          {!selected.businessConnected && <p className="border-t pt-2 text-muted-foreground">
            Чтобы сохранять переписки, подключите этого бота в настройках Telegram Business. Отправка проверенных черновиков требует права отвечать.
          </p>}
          {(!selected.hasTopicsEnabled || !selected.supportsGuestQueries) && (
            <p className="border-t pt-2 text-[#6c695f]">
              Guest Mode и Threaded Mode включаются в <ExternalLink href="https://t.me/BotFather">@BotFather</ExternalLink>, затем сохраните бота ещё раз для обновления статуса.
            </p>
          )}
        </div>
      )}

      {selected && (
        <DangerZone title="Удалить подключение" hint="Сессии Brigade останутся, бот перестанет получать сообщения">
          <Button variant="ghost" className="text-destructive" onClick={() => void remove()}>
            <Trash2 className="size-4" /> Удалить
          </Button>
        </DangerZone>
      )}
    </>
  );
}
