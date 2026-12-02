-- Reconciler support.
--   claimed_until: lease taken by a reconciler run, so instances working at
--                  the same time never process the same row twice.
--   purged_at:     when the storage of a failed or deleted file was cleaned
--                  (object removed, multipart upload aborted).
-- Existing failed/deleted rows start unpurged: the reconciler cleans their
-- storage once (deleting a missing object is a no-op) and marks them.
ALTER TABLE files
    ADD COLUMN claimed_until timestamptz,
    ADD COLUMN purged_at     timestamptz,
    ADD CONSTRAINT files_purged_only_when_final
        CHECK (purged_at IS NULL OR status IN ('failed', 'deleted'));

-- Rows the reconciler looks at, oldest first. Partial: ready and purged rows
-- (the vast majority) are not in it, so it stays small.
CREATE INDEX files_reconcile_idx ON files (updated_at, id)
    WHERE status IN ('pending', 'uploading')
       OR (status IN ('failed', 'deleted') AND purged_at IS NULL);
