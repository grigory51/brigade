import { useEffect, useState } from "react";
import { ConnectError } from "@connectrpc/connect";
import { Boxes, Check, Loader2, MessageCircle, Terminal } from "lucide-react";
import { Link } from "react-router-dom";
import { RadioGroup } from "radix-ui";
import { toast } from "sonner";
import {
  agentClient,
  authClient,
  mcpClient,
  pluginClient,
  responseProfileClient,
  sessionClient,
} from "@/api/client";
import { AgentType, type AgentConnection } from "@/api/gen/brigade/v1/agent_pb";
import type { AgentImagesSettings } from "@/api/gen/brigade/v1/auth_pb";
import { McpServer } from "@/api/gen/brigade/v1/mcp_pb";
import { Session, SessionKind } from "@/api/gen/brigade/v1/session_pb";
import type { ResponseProfile } from "@/api/gen/brigade/v1/response_profile_pb";
import type { Plugin } from "@/api/gen/brigade/v1/plugin_pb";
import { cn } from "@/lib/utils";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Separator } from "@/components/ui/separator";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";

// Набор MCP-серверов и образ последнего запуска. Хранятся локально, а не на сервере: это
// удобство ввода, а не настройка пользователя.
const MCP_SELECTION_KEY = "brigade.mcp.lastSelection";
const IMAGE_KEY = "brigade.session.lastImage";

// BASE_IMAGE — значение пункта «Базовый образ» в селекте. Отдельный маркер нужен потому,
// что пустое значение у пункта Radix Select запрещено, а серверу базовый образ передаётся
// именно пустой строкой.
const BASE_IMAGE = "__base__";

function loadMcpSelection(): string[] {
  try {
    const raw = localStorage.getItem(MCP_SELECTION_KEY);
    const parsed: unknown = raw ? JSON.parse(raw) : [];
    return Array.isArray(parsed) ? (parsed as string[]) : [];
  } catch {
    return [];
  }
}

function saveMcpSelection(ids: string[]) {
  try {
    localStorage.setItem(MCP_SELECTION_KEY, JSON.stringify(ids));
  } catch {
    // Приватный режим/переполнение — выбор просто не переживёт перезагрузку.
  }
}

export function CreateSessionDialog({
  open,
  onOpenChange,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onCreated: (session: Session) => void;
}) {
  const [agents, setAgents] = useState<AgentType[] | null>(null);
  const [connections, setConnections] = useState<AgentConnection[] | null>(null);
  const [connectionId, setConnectionId] = useState("");
  const [kind, setKind] = useState<SessionKind>(SessionKind.CLI);
  const [busy, setBusy] = useState(false);
  // MCP-серверы пользователя и выбранный набор. Выбор помнится между запусками: набор
  // инструментов у человека обычно постоянный, отмечать его заново каждый раз незачем.
  const [mcpServers, setMcpServers] = useState<McpServer[]>([]);
  const [mcpSelected, setMcpSelected] = useState<string[]>(loadMcpSelection);
  // Образы контейнера агента: пустой выбор — базовый образ brigade.
  const [images, setImages] = useState<AgentImagesSettings | null>(null);
  const [image, setImage] = useState<string>(
    () => localStorage.getItem(IMAGE_KEY) ?? "",
  );
  const [responseProfiles, setResponseProfiles] = useState<ResponseProfile[]>([]);
  const [responseProfileId, setResponseProfileId] = useState("default");
  const [plugins, setPlugins] = useState<Plugin[]>([]);
  const [pluginsLoading, setPluginsLoading] = useState(true);
  const [pluginsError, setPluginsError] = useState(false);
  const [pluginsAttempt, setPluginsAttempt] = useState(0);
  const [experienceId, setExperienceId] = useState("");

  // Список типов агентов подгружается один раз при первом открытии диалога.
  // Режим взаимодействия (kind) выбирается независимо от агента, поэтому при
  // загрузке достаточно выбрать первого агента; kind остаётся на значении по
  // умолчанию (CLI).
  useEffect(() => {
    if (!open || agents !== null) return;
    let cancelled = false;
    agentClient
      .listAgentTypes({})
      .then((res) => {
        if (cancelled) return;
        setAgents(res.agentTypes);
      })
      .catch(() => {
        if (!cancelled) setAgents([]);
      });
    return () => {
      cancelled = true;
    };
  }, [open, agents]);

  useEffect(() => {
    if (!open) return;
    let cancelled = false;
    agentClient.listConnections({})
      .then((result) => !cancelled && setConnections(result.connections))
      .catch(() => !cancelled && setConnections([]));
    return () => {
      cancelled = true;
    };
  }, [open]);

  useEffect(() => {
    if (!open) return;
    let cancelled = false;
    setPluginsLoading(true);
    setPluginsError(false);
    pluginClient.list({})
      .then((result) => { if (!cancelled) setPlugins(result.plugins); })
      .catch(() => { if (!cancelled) setPluginsError(true); })
      .finally(() => { if (!cancelled) setPluginsLoading(false); });
    return () => { cancelled = true; };
  }, [open, pluginsAttempt]);

  useEffect(() => {
    if (!open) return;
    let cancelled = false;
    setResponseProfileId("default");
    responseProfileClient.list({})
      .then((result) => !cancelled && setResponseProfiles(result.profiles))
      .catch(() => !cancelled && setResponseProfiles([]));
    return () => { cancelled = true; };
  }, [open]);

  // Список MCP-серверов перечитывается при открытии: он мог измениться в настройках.
  // Удалённые серверы вычищаются из запомненного выбора.
  useEffect(() => {
    if (!open) return;
    let cancelled = false;
    mcpClient
      .listServers({})
      .then((res) => {
        if (cancelled) return;
        setMcpServers(res.servers);
        const alive = new Set(res.servers.map((s) => s.id));
        setMcpSelected((prev) => prev.filter((id) => alive.has(id)));
      })
      .catch(() => {
        if (!cancelled) setMcpServers([]);
      });
    return () => {
      cancelled = true;
    };
  }, [open]);

  // Образы перечитываются при открытии (могли измениться в настройках). Удалённый образ
  // не должен остаться выбранным — откатываемся на базовый.
  useEffect(() => {
    if (!open) return;
    let cancelled = false;
    authClient
      .getAgentImages({})
      .then((res) => {
        if (cancelled) return;
        setImages(res);
        setImage((prev) =>
          prev && !res.images.some((i) => i.image === prev) ? "" : prev,
        );
      })
      .catch(() => {
        if (!cancelled) setImages(null);
      });
    return () => {
      cancelled = true;
    };
  }, [open]);

  const selectedConnection = connections?.find((connection) => connection.id === connectionId);
  const selectedAgent = agents?.find((agent) => agent.id === selectedConnection?.agentType);
  const acpDisabled = selectedAgent?.supportedKinds.length ? !selectedAgent.supportedKinds.includes("acp") : false;

  const selectSession = (value: string) => {
    setKind(value === "cli" ? SessionKind.CLI : SessionKind.ACP);
    setExperienceId(value === "cli" ? "" : value.slice("chat:".length));
  };
  const sessionOptions = [
    { value: "chat:", title: "Чат", description: "Диалог с агентом, инструменты и карточки.", icon: MessageCircle, disabled: acpDisabled },
    ...plugins.filter((plugin) => plugin.compatible && plugin.configured).map((plugin) => ({
      value: `chat:${plugin.id}`,
      title: plugin.name,
      description: plugin.description || "Чат с агентом и рабочая панель.",
      icon: Boxes,
      disabled: acpDisabled,
    })),
    { value: "cli", title: "Консоль", description: "Терминал с CLI агента.", icon: Terminal, disabled: false },
  ];

  useEffect(() => {
    if (!connections || connections.some((connection) => connection.id === connectionId)) return;
    setConnectionId(connections[0]?.id ?? "");
  }, [connections, connectionId]);

  async function onSubmit() {
    if (!selectedConnection || (kind === SessionKind.ACP && acpDisabled)) return;
    setBusy(true);
    try {
      saveMcpSelection(mcpSelected);
      localStorage.setItem(IMAGE_KEY, image);
      const res = await sessionClient.create({
        agentType: selectedConnection.agentType,
        kind,
        prompt: "",
        mcpServerIds: mcpSelected,
        image,
        authProfile: selectedConnection.id,
        responseProfileId: kind === SessionKind.ACP ? responseProfileId : "default",
        experienceId,
      });
      const session = res.session;
      if (!session) throw new Error("пустой ответ Create");
      onOpenChange(false);
      onCreated(session);
    } catch (err) {
      toast.error(
        err instanceof ConnectError
          ? err.rawMessage
          : "Не удалось создать сессию",
      );
    } finally {
      setBusy(false);
    }
  }

  const loading = agents === null || connections === null;
  const noAgents = !loading && connections.length === 0;

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-h-[calc(100dvh-2rem)] w-[calc(100vw_-_2rem)] grid-rows-[auto_minmax(0,1fr)_auto] overflow-hidden p-4 sm:max-w-lg sm:p-6">
        <DialogHeader>
          <DialogTitle>Новая сессия</DialogTitle>
          <DialogDescription>
            Выберите агента и параметры запуска.
          </DialogDescription>
        </DialogHeader>

        {loading ? (
          <div className="flex items-center justify-center py-8">
            <Loader2 className="size-5 animate-spin text-muted-foreground" />
          </div>
        ) : noAgents ? (
          <div className="flex flex-col items-center gap-3 py-6 text-center text-sm text-muted-foreground">
            <p>Нет подключённых агентов.</p>
            <Button asChild size="sm" onClick={() => onOpenChange(false)}>
              <Link to="/settings/agents">Настроить агента</Link>
            </Button>
          </div>
        ) : (
          <div className="-mx-1 min-h-0 space-y-4 overflow-y-auto overscroll-contain px-1 py-1">
            <div className="space-y-2">
              <Label id="session-agent-label">Агент</Label>
              <Select value={connectionId} onValueChange={setConnectionId}>
                <SelectTrigger aria-labelledby="session-agent-label" className="w-full">
                  <SelectValue placeholder="Выберите агента" />
                </SelectTrigger>
                <SelectContent>
                  {connections!.map((connection) => (
                    <SelectItem key={connection.id} value={connection.id}>
                      {connection.name}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>

            <div className="space-y-2">
              <Label id="session-format-label">Формат работы</Label>
              <RadioGroup.Root
                aria-labelledby="session-format-label"
                value={kind === SessionKind.CLI ? "cli" : `chat:${experienceId}`}
                onValueChange={selectSession}
                disabled={busy}
                className="flex flex-col"
              >
                {sessionOptions.map((option) => (
                  <div key={option.value}>
                    {option.value === "cli" && (
                      <>
                        {pluginsLoading && (
                          <p role="status" className="flex items-center gap-2 px-3 py-2 text-sm text-muted-foreground">
                            <Loader2 aria-hidden className="size-4 animate-spin" /> Загружаем приложения…
                          </p>
                        )}
                        {pluginsError && (
                          <div role="alert" className="flex flex-wrap items-center justify-between gap-2 px-3 py-2 text-sm">
                            <span>Не удалось загрузить приложения.</span>
                            <Button variant="ghost" size="sm" onClick={() => setPluginsAttempt((attempt) => attempt + 1)}>Повторить</Button>
                          </div>
                        )}
                        <Separator className="my-2" />
                      </>
                    )}
                    <RadioGroup.Item value={option.value} disabled={option.disabled} asChild>
                      <Button
                        variant="ghost"
                        aria-label={option.title}
                        aria-describedby={`session-option-${option.value}`}
                        className={cn(
                          "h-auto min-h-16 w-full justify-start gap-3 whitespace-normal px-3 py-3 text-left",
                          "data-[state=checked]:bg-accent data-[state=checked]:text-accent-foreground",
                        )}
                      >
                        <option.icon aria-hidden className="size-5 text-muted-foreground" />
                        <span className="min-w-0 flex-1 space-y-0.5">
                          <span className="block text-sm font-medium">{option.title}</span>
                          <span id={`session-option-${option.value}`} className="block text-sm font-normal text-muted-foreground">
                            {option.description}
                          </span>
                        </span>
                        <span className="size-4 shrink-0">
                          <RadioGroup.Indicator><Check aria-hidden className="size-4" /></RadioGroup.Indicator>
                        </span>
                      </Button>
                    </RadioGroup.Item>
                  </div>
                ))}
              </RadioGroup.Root>
              {acpDisabled && <p className="text-sm text-muted-foreground">Этот агент поддерживает только консоль.</p>}
            </div>

            {kind === SessionKind.ACP && responseProfiles.length > 0 && (
              <div className="space-y-2">
                <Label>Профиль ответов</Label>
                <Select value={responseProfileId} onValueChange={setResponseProfileId}>
                  <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
                  <SelectContent>
                    {responseProfiles.map((profile) => (
                      <SelectItem key={profile.id} value={profile.id}>{profile.name}</SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
            )}

            {images !== null && images.images.length > 0 && (
              <div className="space-y-2">
                <Label>Образ</Label>
                <Select
                  value={image || BASE_IMAGE}
                  onValueChange={(v) => setImage(v === BASE_IMAGE ? "" : v)}
                >
                  <SelectTrigger className="w-full">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {/* Наружу базовый образ уходит пустой строкой (сервер подставит его
                        сам), но у пункта списка значение должно быть непустым. */}
                    <SelectItem value={BASE_IMAGE}>
                      Базовый ({images.defaultImage})
                    </SelectItem>
                    {images.images.map((img) => (
                      <SelectItem key={img.image} value={img.image}>
                        {img.name || img.image}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
                {kind === SessionKind.CLI && (
                  <p className="text-xs text-muted-foreground">
                    У CLI-сессий контейнер общий на пользователя: образ задаёт первая
                    сессия, смена применится, когда все они закрыты.
                  </p>
                )}
              </div>
            )}

            {mcpServers.length > 0 && (
              <div className="space-y-2">
                <Label>MCP-серверы</Label>
                <div className="flex flex-col gap-1">
                  {mcpServers.map((srv) => {
                    const on = mcpSelected.includes(srv.id);
                    return (
                      <label
                        key={srv.id}
                        className="flex cursor-pointer items-center gap-2 rounded-md px-1.5 py-1 text-sm transition-colors hover:bg-secondary"
                      >
                        <Checkbox
                          checked={on}
                          onCheckedChange={() =>
                            setMcpSelected((prev) =>
                              on
                                ? prev.filter((id) => id !== srv.id)
                                : [...prev, srv.id],
                            )
                          }
                        />
                        <span className="min-w-0 flex-1 truncate">{srv.name}</span>
                      </label>
                    );
                  })}
                </div>
              </div>
            )}
          </div>
        )}

        <DialogFooter className="flex-row justify-end">
          <Button
            variant="outline"
            onClick={() => onOpenChange(false)}
            disabled={busy}
          >
            Отмена
          </Button>
          <Button
            onClick={() => void onSubmit()}
            disabled={busy || loading || noAgents || !selectedConnection || (kind === SessionKind.ACP && acpDisabled)}
          >
            {busy && <Loader2 className="size-4 animate-spin" />}
            Создать
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
