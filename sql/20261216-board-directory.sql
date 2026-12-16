-- Only directory metadata. Canvas data and replica inventories stay on the user's devices.
CREATE TABLE IF NOT EXISTS board_directory (
    owner_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    title varchar(128) NOT NULL,
    version_key varchar(64) NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    modified bigint NOT NULL,
    deleted boolean NOT NULL,
    PRIMARY KEY (owner_id, id),
    CHECK ((deleted AND title = '' AND version_key = '') OR
           (NOT deleted AND title <> '' AND version_key ~ '^[0-9a-f]{64}$'))
);
