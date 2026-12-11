BEGIN;
ALTER TABLE mailbox_accounts
    ADD COLUMN IF NOT EXISTS read_before timestamptz,
    ADD COLUMN IF NOT EXISTS read_cursor text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS read_source text NOT NULL DEFAULT '';
COMMIT;
