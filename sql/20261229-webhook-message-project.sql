-- Empty means the sender did not specify a directory. Keep existing messages on the
-- matching Webhook's current default instead of freezing it during the upgrade.
ALTER TABLE webhook_messages ADD COLUMN IF NOT EXISTS cwd varchar(4096) NOT NULL DEFAULT '';
