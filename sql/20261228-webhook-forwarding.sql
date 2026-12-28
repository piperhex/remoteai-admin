-- Keep the original delivery device for inbox quotas and webhook request deduplication.
-- A confirmed handoff or a missing acknowledgement can never be retried on a second PC.
ALTER TABLE webhook_messages ADD COLUMN IF NOT EXISTS forward_device_id uuid;
ALTER TABLE webhook_messages ADD COLUMN IF NOT EXISTS forward_started_at timestamptz;
