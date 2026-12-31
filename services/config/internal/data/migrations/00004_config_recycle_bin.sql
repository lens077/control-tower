-- +goose Up
ALTER TABLE config.entry
    ADD COLUMN deleted_at TIMESTAMPTZ,
    ADD COLUMN expires_at TIMESTAMPTZ,
    ADD COLUMN deletion_id TEXT,
    ADD COLUMN deleted_by TEXT NOT NULL DEFAULT '',
    ADD CONSTRAINT entry_recycle_state CHECK (
        (deleted_at IS NULL AND expires_at IS NULL AND deletion_id IS NULL AND deleted_by = '')
        OR (deleted_at IS NOT NULL AND expires_at IS NOT NULL AND expires_at > deleted_at AND deletion_id IS NOT NULL AND deleted_by <> '')
    );

-- 仅有效 key 唯一；已删除的同名 key 可以重新创建。revision 的 FK 不变，恢复保留原 entry ID。
CREATE UNIQUE INDEX entry_active_key_unique ON config.entry (namespace, environment, key) WHERE deleted_at IS NULL;
ALTER TABLE config.entry DROP CONSTRAINT entry_namespace_environment_key_key;
CREATE UNIQUE INDEX entry_deletion_id_unique ON config.entry (deletion_id) WHERE deletion_id IS NOT NULL;
CREATE INDEX entry_recycle_expiry ON config.entry (expires_at) WHERE deleted_at IS NOT NULL;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM config.entry WHERE deleted_at IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot downgrade recycle bin while deleted entries exist; resolve them explicitly first';
    END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE config.entry ADD CONSTRAINT entry_namespace_environment_key_key UNIQUE (namespace, environment, key);
DROP INDEX config.entry_active_key_unique;
DROP INDEX config.entry_deletion_id_unique;
DROP INDEX config.entry_recycle_expiry;
ALTER TABLE config.entry DROP CONSTRAINT entry_recycle_state,
    DROP COLUMN deleted_at, DROP COLUMN expires_at, DROP COLUMN deletion_id, DROP COLUMN deleted_by;
