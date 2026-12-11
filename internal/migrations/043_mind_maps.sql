CREATE TABLE IF NOT EXISTS mind_maps (
    owner_id uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    revision bigint NOT NULL DEFAULT 0,
    document jsonb,
    replicas jsonb NOT NULL DEFAULT '{}'
);
