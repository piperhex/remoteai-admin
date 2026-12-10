BEGIN;
CREATE TABLE IF NOT EXISTS mailbox_push_subscriptions (
    id text PRIMARY KEY,
    owner_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    binding text NOT NULL,
    destination text NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS mailbox_push_owner ON mailbox_push_subscriptions(owner_id, expires_at);
CREATE TABLE IF NOT EXISTS mailbox_push_cursors (
    subscription_id text NOT NULL REFERENCES mailbox_push_subscriptions(id) ON DELETE CASCADE,
    mailbox_id uuid NOT NULL REFERENCES mailbox_accounts(id) ON DELETE CASCADE,
    cursor text NOT NULL DEFAULT '',
    due timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY(subscription_id, mailbox_id)
);
CREATE INDEX IF NOT EXISTS mailbox_push_due ON mailbox_push_cursors(due);
COMMIT;
