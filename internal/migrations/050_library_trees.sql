-- Account-scoped hierarchy metadata. Existing files stay at the root until moved.
CREATE TABLE IF NOT EXISTS board_trees (
    owner_id uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    revision bigint NOT NULL CHECK (revision > 0),
    folders jsonb NOT NULL CHECK (jsonb_typeof(folders) = 'array'),
    placements jsonb NOT NULL CHECK (jsonb_typeof(placements) = 'array')
);

CREATE TABLE IF NOT EXISTS workbook_trees (
    owner_id uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    revision bigint NOT NULL CHECK (revision > 0),
    folders jsonb NOT NULL CHECK (jsonb_typeof(folders) = 'array'),
    placements jsonb NOT NULL CHECK (jsonb_typeof(placements) = 'array')
);

CREATE TABLE IF NOT EXISTS mind_map_trees (
    owner_id uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    revision bigint NOT NULL CHECK (revision > 0),
    folders jsonb NOT NULL CHECK (jsonb_typeof(folders) = 'array'),
    placements jsonb NOT NULL CHECK (jsonb_typeof(placements) = 'array')
);
