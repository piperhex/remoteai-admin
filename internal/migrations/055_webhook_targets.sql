DO $$
BEGIN
    -- A mandatory binding proves the original computer. Never infer it
    -- from a later binding when this migration is replayed.
    IF EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'device_webhooks'::regclass
        AND attname = 'device_id' AND attnotnull) THEN
        ALTER TABLE device_webhooks ADD COLUMN IF NOT EXISTS legacy_device_id uuid;
        UPDATE device_webhooks SET legacy_device_id = device_id WHERE last_used_at IS NOT NULL;
    END IF;
    -- Fixed keys retain their ON DELETE CASCADE. Unbound keys belong to the account.
    ALTER TABLE device_webhooks ALTER COLUMN device_id DROP NOT NULL;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'device_webhooks'::regclass
        AND conname = 'device_webhooks_owner_fkey') THEN
        ALTER TABLE device_webhooks ADD CONSTRAINT device_webhooks_owner_fkey
            FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE CASCADE;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'device_webhooks'::regclass
        AND conname = 'device_webhooks_project_target') THEN
        ALTER TABLE device_webhooks ADD CONSTRAINT device_webhooks_project_target
            CHECK (device_id IS NOT NULL OR default_cwd = '');
    END IF;
END $$;

-- PCs already deduplicate mutations locally. A retry must never reach a second PC,
-- even after the owner changes the binding. Do not store prompts or receipts here.
CREATE TABLE IF NOT EXISTS webhook_request_targets (
    hook_id uuid NOT NULL REFERENCES device_webhooks(id) ON DELETE CASCADE,
    request_id varchar(64) NOT NULL,
    device_id uuid NOT NULL,
    PRIMARY KEY (hook_id, request_id)
);
