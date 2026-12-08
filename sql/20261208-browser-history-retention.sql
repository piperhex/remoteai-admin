BEGIN;
ALTER TABLE browser_data ADD COLUMN IF NOT EXISTS history_expires_at bigint DEFAULT 0;
CREATE INDEX IF NOT EXISTS browser_data_history_expiry ON browser_data (history_expires_at)
    WHERE history_expires_at IS NOT NULL;
COMMIT;
