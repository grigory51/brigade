import { useEffect, useId, useRef, useState } from "react";
import { ChevronDown, Loader2 } from "lucide-react";
import { telegramClient } from "@/api/client";
import type { GetSessionModelsResponse } from "@/api/gen/brigade/v1/session_pb";
import type { GetInlineModelsRequest } from "@/api/gen/brigade/v1/telegram_pb";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";

export type InlineConnection = Pick<GetInlineModelsRequest, "agentType" | "authProfile" | "image">;

export function InlineModelPicker({
  connection,
  modelId,
  onChange,
  disabled,
}: {
  connection: InlineConnection;
  modelId: string;
  onChange: (modelId: string) => void;
  disabled: boolean;
}) {
  const id = useId();
  const request = useRef<AbortController | null>(null);
  const [catalog, setCatalog] = useState<"idle" | "loading" | "error" | GetSessionModelsResponse>("idle");
  const [manual, setManual] = useState(false);

  useEffect(() => () => request.current?.abort(), []);

  async function loadModels() {
    if (request.current) return;
    const controller = new AbortController();
    request.current = controller;
    setCatalog("loading");
    try {
      const result = await telegramClient.getInlineModels(connection, { signal: controller.signal });
      if (!controller.signal.aborted) setCatalog(result);
    } catch {
      if (!controller.signal.aborted) setCatalog("error");
    } finally {
      request.current = null;
    }
  }

  const models = typeof catalog === "object" ? catalog.models : [];
  const defaultId = typeof catalog === "object" ? catalog.defaultModelId : "";
  const name = (value: string) => models.find((model) => model.value === value)?.name || value;
  const defaultLabel = defaultId ? `По умолчанию · ${name(defaultId)}` : "По умолчанию";
  const label = modelId ? name(modelId) : defaultLabel;
  const unavailable = catalog === "error" || (typeof catalog === "object" && !models.length);

  return (
    <div className="flex min-w-0 flex-col gap-2">
      <Label id={`${id}-label`} htmlFor={id}>Модель Inline</Label>
      {manual ? (
        <div className="flex gap-2">
          <Input
            id={id}
            value={modelId}
            onChange={(event) => onChange(event.target.value)}
            disabled={disabled}
            placeholder="По умолчанию"
            aria-describedby={`${id}-hint`}
            autoComplete="off"
            spellCheck={false}
            autoFocus
            className="h-[41px]"
          />
          <Button type="button" variant="outline" className="h-[41px]" disabled={disabled} onClick={() => setManual(false)}>
            К списку
          </Button>
        </div>
      ) : (
        <DropdownMenu onOpenChange={(open) => {
          if (open && catalog === "idle") void loadModels();
        }}>
          <DropdownMenuTrigger asChild>
            <Button
              type="button"
              variant="outline"
              id={id}
              autoFocus={unavailable}
              aria-describedby={`${id}-hint`}
              aria-busy={catalog === "loading"}
              disabled={disabled || !connection.agentType}
              className="h-[41px] w-full justify-between font-normal"
            >
              <span className="truncate" title={label}>{label}</span>
              {catalog === "loading" ? <Loader2 className="size-4 animate-spin" /> : <ChevronDown className="size-4" />}
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent aria-labelledby={`${id}-label`} align="start" className="w-(--radix-dropdown-menu-trigger-width)">
            <DropdownMenuRadioGroup value={modelId} onValueChange={onChange}>
              <DropdownMenuRadioItem value="" className="break-all">{defaultLabel}</DropdownMenuRadioItem>
              {models.map((model) => (
                <DropdownMenuRadioItem key={model.value} value={model.value} className="break-all">
                  {model.name || model.value}
                </DropdownMenuRadioItem>
              ))}
            </DropdownMenuRadioGroup>
            {catalog === "loading" && (
              <div role="status" className="px-2 py-2 text-sm text-muted-foreground">Загружаем модели агента…</div>
            )}
            {unavailable && (
              <>
                <div role="status" className="px-2 py-2 text-sm text-muted-foreground">
                  {catalog === "error" ? "Не удалось загрузить модели." : "Агент не сообщил список моделей."}
                </div>
                <DropdownMenuItem onSelect={(event) => {
                  event.preventDefault();
                  void loadModels();
                }}>
                  Повторить
                </DropdownMenuItem>
                <DropdownMenuItem onSelect={() => setManual(true)}>Ввести ID вручную</DropdownMenuItem>
              </>
            )}
          </DropdownMenuContent>
        </DropdownMenu>
      )}
      <p id={`${id}-hint`} className="text-xs leading-relaxed text-muted-foreground">
        {manual
          ? "Укажите ID модели или оставьте поле пустым для модели по умолчанию."
          : !connection.agentType
            ? "Сначала выберите подключение агента."
            : "При первом открытии списка Brigade запросит модели у агента."}
      </p>
    </div>
  );
}
