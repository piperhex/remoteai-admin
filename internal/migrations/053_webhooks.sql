CREATE TABLE IF NOT EXISTS device_webhooks (
    id uuid PRIMARY KEY,
    owner_id uuid NOT NULL,
    device_id uuid NOT NULL,
    name varchar(80) NOT NULL,
    secret_hash bytea NOT NULL CHECK (octet_length(secret_hash) = 32),
    enabled boolean NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT now(),
    last_used_at timestamptz,
    FOREIGN KEY (owner_id, device_id) REFERENCES remote_devices("ownerId", "deviceId") ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS device_webhooks_owner ON device_webhooks (owner_id, device_id, created_at DESC);

-- A revoked integration must not remove an unprocessed review from its owner's inbox.
CREATE TABLE IF NOT EXISTS webhook_messages (
    id uuid PRIMARY KEY,
    owner_id uuid NOT NULL,
    device_id uuid NOT NULL,
    hook_id uuid NOT NULL,
    source varchar(80) NOT NULL,
    request_id varchar(64) NOT NULL,
    title varchar(120) NOT NULL,
    message text NOT NULL CHECK (octet_length(message) <= 64000),
    created_at timestamptz NOT NULL DEFAULT now(),
    handled boolean NOT NULL DEFAULT false,
    thread_id varchar(128),
    UNIQUE (hook_id, request_id),
    FOREIGN KEY (owner_id, device_id) REFERENCES remote_devices("ownerId", "deviceId") ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS webhook_messages_inbox ON webhook_messages (owner_id, device_id, created_at DESC, id DESC);
