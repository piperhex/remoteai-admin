-- Fixed keys keep their original computer and its ON DELETE CASCADE. An unbound key
-- belongs to the account, even when no computers are currently registered.
ALTER TABLE device_webhooks ALTER COLUMN device_id DROP NOT NULL;
DO $$
BEGIN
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
