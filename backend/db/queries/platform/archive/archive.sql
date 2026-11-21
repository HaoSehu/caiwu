-- 归档批次（platform_archive_batches）只读查询。
--
-- 表选择的理由与「契约字段 ↔ 真实列」的映射见
-- `cmd/adapter/archive.go` 的 mapArchiveRow 与
-- `internal/platform/archive/model.go` 文件头（那里是唯一完整说明）。
--
-- 对外标识一律用 batch_no（有唯一键），不用自增 id（连号可枚举）。

-- name: ListArchiveBatches :many
-- ORDER BY created_at DESC, id DESC：同毫秒创建的两批必须有稳定次序，
-- 否则翻页会重复或漏行（created_at 不是唯一键）。
SELECT id, batch_no, source_table, source_rows, sha256, object_path, status, created_at
FROM platform_archive_batches
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: ListArchiveBatchesByTable :many
-- WHERE 必须与 CountArchiveBatchesByTable 逐字一致，否则会出现
-- 「最后一页为空」或 total 与 list 不符。
SELECT id, batch_no, source_table, source_rows, sha256, object_path, status, created_at
FROM platform_archive_batches
WHERE source_table = ?
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountArchiveBatches :one
SELECT COUNT(*) FROM platform_archive_batches;

-- name: CountArchiveBatchesByTable :one
SELECT COUNT(*) FROM platform_archive_batches WHERE source_table = ?;

-- name: GetArchiveBatchByNo :one
-- 详情 / 抽样 / 恢复校验的唯一定位方式。
SELECT id, batch_no, source_table, source_rows, sha256, object_path, status, created_at
FROM platform_archive_batches
WHERE batch_no = ?;
