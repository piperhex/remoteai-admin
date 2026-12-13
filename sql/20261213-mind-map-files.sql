-- Older clients continue to read and write their original workbook in mind_maps.
ALTER TABLE mind_maps ADD COLUMN IF NOT EXISTS name text NOT NULL DEFAULT '';
ALTER TABLE mind_maps ADD COLUMN IF NOT EXISTS modified bigint NOT NULL DEFAULT 0;

CREATE TABLE IF NOT EXISTS mind_map_files (
    owner_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    file_id uuid NOT NULL,
    name text NOT NULL DEFAULT '',
    modified bigint NOT NULL DEFAULT 0,
    revision bigint NOT NULL DEFAULT 0,
    document jsonb,
    replicas jsonb NOT NULL DEFAULT '{}',
    PRIMARY KEY (owner_id, file_id)
);
