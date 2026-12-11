BEGIN;
CREATE TABLE IF NOT EXISTS mailbox_preferences (
    owner_id uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    refresh_seconds integer NOT NULL CHECK (refresh_seconds BETWEEN 5 AND 3600)
);
COMMIT;
