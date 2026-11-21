-- content 域：媒体库存储驱动用量聚合
--
-- # 对应端点
--
--   GET /api/v1/admin/media/storage_drivers → CountMediaFilesByDisk
--                                            （领域名 MediaUsageByDisk）
--
-- # 与本文件对应的 Go 实现
--
-- `cmd/adapter/media_ops.go`（`MediaOpsRepo`）。与同批其它适配器一致：
-- 本批硬约束不允许执行 `sqlc generate`，适配器以**手写参数化 SQL** 实现
-- （列清单集中为常量，扫描与 SQL 共用同一顺序）。本文件先登记语句供
-- 协调者统一生成；生成后适配器可逐条迁到生成函数，迁时列集与参数
-- 顺序不得变化。
--
-- # 不变量
--
--   · 媒体表没有软删（content_media_files 无 deleted_at）：全部行都算用量；
--   · size_bytes 是 UNSIGNED BIGINT（字节数，非金额），SUM 可能超过
--     INT64 的语义边界——即便如此也不做饱和处理：一旦真的超过，
--     说明单库存储已到 8 EiB，那不是这条查询该掩盖的问题；
--   · 结果**不得分页**：调用方是「每个驱动一行」的完整清单，
--     漏行会让某个驱动的 file_count 永远显示 0；
--   · 聚合结果里可能出现 catalog 外的 disk（插件自定义 slug）：
--     调用方按闭集过滤，SQL 不 WHERE——若在这里 WHERE，新增驱动
--     就要改 SQL，而清单真源是 Go 常量（见 internal/content/media_storage.go）。

-- name: CountMediaFilesByDisk :many
-- 按存储驱动聚合文件数与总字节数。
--
-- 用 COUNT(*) + COALESCE(SUM(...), 0) 而不是两条查询：
-- 两次查询之间有窗口，文件数与非零字节数可能来自不同快照。
-- GROUP BY 让每个 disk 只出一行；空 disk 在库里有 NOT NULL DEFAULT 'local'
-- 兜底，理论上不会出现，调用方仍会对它做防御性校验。
SELECT disk, COUNT(*) AS file_count, COALESCE(SUM(size_bytes), 0) AS total_bytes
FROM content_media_files
GROUP BY disk
ORDER BY disk ASC;
