-- One row per file. The row is written before the object, so every object in
-- the storage has a row; rows stuck in pending/uploading show writes that did
-- not finish (the reconciler resolves them).
CREATE TABLE files (
    -- COLLATE "C": byte order, the same order the Go code uses for IDs.
    id            text COLLATE "C" PRIMARY KEY CHECK (id ~ '^[0-9a-f]{32}$'),
    object_key    text NOT NULL UNIQUE,
    original_name text NOT NULL DEFAULT '',
    content_type  text NOT NULL,
    size          bigint NOT NULL DEFAULT 0 CHECK (size >= 0), -- 0 = unknown yet
    status        text NOT NULL
                  CHECK (status IN ('pending', 'uploading', 'ready', 'failed', 'deleted')),
    upload_id     text, -- multipart upload ID; NULL for simple uploads
    created_at    timestamptz NOT NULL,
    updated_at    timestamptz NOT NULL,
    deleted_at    timestamptz,
    CONSTRAINT files_deleted_at_matches_status
        CHECK ((status = 'deleted') = (deleted_at IS NOT NULL))
);

-- Listing: one status, newest first, keyset pagination on (created_at, id).
CREATE INDEX files_status_created_at_id_idx ON files (status, created_at DESC, id DESC);
