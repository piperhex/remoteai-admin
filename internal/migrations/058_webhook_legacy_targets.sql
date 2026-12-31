-- Pre-routing services touched last_used_at before dispatch but did not store request IDs.
-- A prior install of the routing migration may already have changed the binding.
-- A NULL legacy_device_id on a used, untracked hook means the original PC is unknown.
ALTER TABLE device_webhooks ADD COLUMN IF NOT EXISTS legacy_device_id uuid;
ALTER TABLE device_webhooks ADD COLUMN IF NOT EXISTS targets_complete boolean NOT NULL DEFAULT false;
UPDATE device_webhooks SET targets_complete = true WHERE NOT targets_complete AND last_used_at IS NULL;

-- Unacknowledged legacy forwards are indistinguishable from untouched deliveries.
-- Preserve both confirmed receipts and claims made by a forwarding-aware server.
-- New writers explicitly opt in so reapplying this upgrade never pins a new delivery.
ALTER TABLE webhook_messages ADD COLUMN IF NOT EXISTS forward_tracked boolean NOT NULL DEFAULT false;
UPDATE webhook_messages SET forward_device_id = device_id
    WHERE NOT forward_tracked AND thread_id IS NULL AND forward_device_id IS NULL;
