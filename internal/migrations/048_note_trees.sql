-- Only folder names and relationships. Note bodies and UI state stay on the user's devices.
CREATE TABLE IF NOT EXISTS note_trees (
    owner_id uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    revision bigint NOT NULL CHECK (revision > 0),
    folders jsonb NOT NULL CHECK (jsonb_typeof(folders) = 'array'),
    placements jsonb NOT NULL CHECK (jsonb_typeof(placements) = 'array')
);
