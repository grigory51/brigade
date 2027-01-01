import { useId } from "react";
import type { TelegramInlineSettings } from "@/api/gen/brigade/v1/telegram_pb";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { Textarea } from "@/components/ui/textarea";
import { ExternalLink, Toggle } from "../../../ui";
import { InlineModelPicker, type InlineConnection } from "./components/InlineModelPicker/InlineModelPicker";

type InlineDraft = Pick<TelegramInlineSettings, "enabled" | "modelId" | "instruction">;

export function TelegramInlineForm({
  connection,
  value,
  onChange,
  saving,
  username,
  ownerConnected,
}: {
  connection: InlineConnection;
  value: InlineDraft;
  onChange: (value: InlineDraft) => void;
  saving: boolean;
  username?: string;
  ownerConnected: boolean;
}) {
  const id = useId();

  return (
    <section className="flex min-w-0 flex-col gap-4 pt-2" aria-labelledby={`${id}-title`} aria-busy={saving}>
      <h3 id={`${id}-title`} className="text-sm font-semibold">Telegram Inline</h3>
      <p id={`${id}-hint`} className="text-xs leading-relaxed text-muted-foreground">
        Включите /setinline у <ExternalLink href="https://t.me/BotFather">@BotFather</ExternalLink> для этого бота.
        {" "}В любом чате введите <code className="break-all">@{username || "bot"} запрос</code>.
        {" "}Режим доступен только привязанному владельцу. Ответ не отправляется в чат, пока вы не выберете результат.
      </p>
      <Button
        type="button"
        variant="outline"
        role="switch"
        aria-checked={value.enabled}
        aria-describedby={`${id}-hint`}
        disabled={saving}
        onClick={() => onChange({ ...value, enabled: !value.enabled })}
        className="h-auto min-h-11 w-full justify-between whitespace-normal text-left"
      >
        Включить Inline
        <Toggle on={value.enabled} />
      </Button>
      {value.enabled && (
        <>
          {!ownerConnected && (
            <p className="text-xs leading-relaxed text-muted-foreground">
              Сохраните настройки и подключите владельца по ссылке привязки — без него Inline недоступен.
            </p>
          )}
          <InlineModelPicker
            key={JSON.stringify(connection)}
            connection={connection}
            modelId={value.modelId}
            onChange={(modelId) => onChange({ ...value, modelId })}
            disabled={saving}
          />
          <div className="flex min-w-0 flex-col gap-2">
            <Label htmlFor={`${id}-instruction`}>Системная инструкция Inline</Label>
            <Textarea
              id={`${id}-instruction`}
              value={value.instruction}
              onChange={(event) => onChange({ ...value, instruction: event.target.value })}
              disabled={saving}
              rows={4}
            />
          </div>
        </>
      )}
    </section>
  );
}
