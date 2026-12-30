-- name: ListNamespaceEnvironments :many
-- 走 idx_entry_ns_env 索引扫描,返回 (namespace, environment) 维度的 key 数量。
SELECT namespace, environment, COUNT(*)::int AS key_count
FROM config.entry
WHERE deleted_at IS NULL
GROUP BY namespace, environment
ORDER BY namespace, environment;

-- name: ListEntries :many
SELECT id, namespace, environment, key, format, version, is_secret, description, updated_by, created_at, updated_at
FROM config.entry
WHERE namespace = @namespace
  AND environment = @environment
  AND deleted_at IS NULL
  AND key LIKE @key_prefix || '%'
ORDER BY key;

-- name: GetEntry :one
SELECT *
FROM config.entry
WHERE namespace = @namespace
  AND environment = @environment
  AND key = @key
  AND deleted_at IS NULL;

-- name: GetEntryForUpdate :one
SELECT *
FROM config.entry
WHERE namespace = @namespace
  AND environment = @environment
  AND key = @key
  AND deleted_at IS NULL
FOR UPDATE;

-- name: InsertEntry :one
INSERT INTO config.entry (namespace, environment, key, format, value, version, is_secret, description, updated_by)
VALUES (@namespace, @environment, @key, @format, @value, 1, @is_secret, @description, @updated_by)
RETURNING *;

-- name: UpdateEntry :one
UPDATE config.entry
SET value       = @value,
    format      = @format,
    version     = @version,
    is_secret   = @is_secret,
    description = @description,
    updated_by  = @updated_by,
    updated_at  = now()
WHERE id = @id AND deleted_at IS NULL
RETURNING *;

-- name: SoftDeleteEntry :one
WITH stamp AS (SELECT clock_timestamp() AS at)
UPDATE config.entry
SET deleted_at = stamp.at,
    expires_at = stamp.at + INTERVAL '168 hours',
    deletion_id = @deletion_id,
    deleted_by = @deleted_by
FROM stamp
WHERE id = @id AND deleted_at IS NULL
RETURNING entry.*;

-- name: ListDeletedEntries :many
SELECT id, namespace, environment, key, format, version, is_secret,
       description, deleted_by, deleted_at, expires_at, deletion_id,
       (SELECT COUNT(*)::int FROM config.revision WHERE entry_id = entry.id) AS history_count,
       EXISTS (SELECT 1 FROM config.entry active WHERE active.namespace = entry.namespace AND active.environment = entry.environment
           AND active.key = entry.key AND active.deleted_at IS NULL) AS conflicts
FROM config.entry
WHERE deleted_at IS NOT NULL AND expires_at > clock_timestamp()
ORDER BY expires_at, id;

-- name: GetDeletedEntryForUpdate :one
SELECT * FROM config.entry
WHERE deletion_id = @deletion_id AND namespace = @namespace AND environment = @environment AND key = @key
  AND deleted_at IS NOT NULL AND expires_at > clock_timestamp()
FOR UPDATE;

-- name: RestoreDeletedEntry :one
UPDATE config.entry
SET deleted_at = NULL, expires_at = NULL, deletion_id = NULL, deleted_by = ''
WHERE id = @id AND deletion_id = @deletion_id
  AND deleted_at IS NOT NULL AND expires_at > clock_timestamp()
RETURNING *;

-- name: PurgeDeletedEntry :execrows
DELETE FROM config.entry
WHERE deletion_id = @deletion_id AND namespace = @namespace AND environment = @environment AND key = @key
  AND deleted_at IS NOT NULL AND expires_at > clock_timestamp();

-- name: PurgeExpiredEntries :execrows
DELETE FROM config.entry
WHERE id IN (
    SELECT id FROM config.entry WHERE deleted_at IS NOT NULL AND expires_at <= clock_timestamp()
    ORDER BY expires_at, id LIMIT 100 FOR UPDATE SKIP LOCKED
)
AND deleted_at IS NOT NULL AND expires_at <= clock_timestamp();

-- name: InsertRevision :one
INSERT INTO config.revision (entry_id, version, format, value, comment, author)
VALUES (@entry_id, @version, @format, @value, @comment, @author)
RETURNING *;

-- name: ListRevisions :many
SELECT *
FROM config.revision
WHERE entry_id = @entry_id
ORDER BY version DESC;

-- name: GetRevisionByVersion :one
SELECT *
FROM config.revision
WHERE entry_id = @entry_id
  AND version = @version;
