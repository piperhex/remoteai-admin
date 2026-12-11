BEGIN;
CREATE TABLE IF NOT EXISTS mailbox_recipients (
    owner_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    address_key text NOT NULL,
    email text NOT NULL,
    name text NOT NULL,
    last_sent_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (owner_id, address_key)
);
CREATE INDEX IF NOT EXISTS mailbox_recipients_recent
    ON mailbox_recipients (owner_id, last_sent_at DESC, address_key);
COMMIT;
