ALTER TABLE device_webhooks ADD COLUMN IF NOT EXISTS default_cwd varchar(4096) NOT NULL DEFAULT '';

-- Removing a computer revokes its keys, but the shared inbox belongs to the account.
-- Retain the original device ID for conversation links. Never reassign an old thread to a different PC.
ALTER TABLE webhook_messages DROP CONSTRAINT IF EXISTS webhook_messages_owner_id_device_id_fkey;
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'webhook_messages'::regclass
        AND conname = 'webhook_messages_owner_fkey') THEN
        ALTER TABLE webhook_messages ADD CONSTRAINT webhook_messages_owner_fkey
            FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE;
    END IF;
END $$;

CREATE INDEX IF NOT EXISTS webhook_messages_account ON webhook_messages (owner_id, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS webhook_messages_pending ON webhook_messages (owner_id) WHERE NOT handled;
