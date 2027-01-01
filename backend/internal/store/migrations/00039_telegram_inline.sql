-- +goose Up
ALTER TABLE telegram_bots ADD COLUMN inline_enabled INTEGER NOT NULL DEFAULT 0
  CHECK (inline_enabled IN (0, 1));
ALTER TABLE telegram_bots ADD COLUMN inline_model_id TEXT NOT NULL DEFAULT '';
ALTER TABLE telegram_bots ADD COLUMN inline_instruction TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE telegram_bots DROP COLUMN inline_instruction;
ALTER TABLE telegram_bots DROP COLUMN inline_model_id;
ALTER TABLE telegram_bots DROP COLUMN inline_enabled;
