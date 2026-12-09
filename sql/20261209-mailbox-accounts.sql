BEGIN;
CREATE TABLE IF NOT EXISTS mailbox_accounts (
    id uuid PRIMARY KEY,
    owner_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    provider text NOT NULL,
    email text NOT NULL,
    encrypted_secret text NOT NULL,
    UNIQUE (owner_id, provider, email)
);
COMMIT;
