-- 平台告警（platform_alerts）的读写。
--
-- 对应端点（相对 /api/v1，全部要求管理端令牌）：
--
--   GET  /admin/alerts                      adminListAlerts
--   POST /admin/alerts/{id}/acknowledge     adminAcknowledgeAlert
--   POST /admin/alerts/{id}/resolve         adminResolveAlert
--
-- # 表：platform_alerts（000044）
--
-- 状态机与两条 CHECK 约束的完整说明见 `internal/platform/alerts/model.go`
-- 文件头——那里是唯一完整来源，本文件只重复必要的一条：
--
--   ck_alert_ack_consistency
--     (status IN ('acknowledged','resolved')) = (acknowledged_at IS NOT NULL)
--
-- 所以 **ResolveAlert 必须写 `acknowledged_at = COALESCE(acknowledged_at, ?)`**：
-- 从 open 直接关闭时该列仍是 NULL，不补齐会让 UPDATE 被 CHECK 拒绝，
-- 表现为「关闭未确认的告警」稳定 500。
--
-- # 列裁剪
--
-- 读语句**只选** `alerts.Record` 声明的列，刻意不选：
--
--   dedupe_key     内部巡检口径拼接（`reconciliation_diffs_open:invoice:123`），
--                  对外暴露等于公开巡检项命名与资源编号规则
--   dedupe_active  生成列，仅供唯一键使用
--   updated_at     契约未声明；只反映最后一次写库时刻，对运营无信息量
--
-- # 列表与计数的 WHERE
--
-- 两条语句的可选条件写法不同（`:many` 用 `sqlc.narg`，计数同理），
-- 但**语义必须逐字等价**：适配器 `cmd/adapter/alerts.go` 的
-- `alertWhere` 用动态片段构造同一条 WHERE（参数化，值全部走 `?`），
-- 由 `cmd/adapter/alerts_test.go` 的 sqlmock 用例钉死「片段与参数顺序」。
-- 这里用 `OR` 常量而不是拆四条语句：告警表是低量级（巡检每小时最多几十条），
-- 全表扫描的代价远低于让两处 WHERE 各自漂移的风险——与
-- `db/queries/platform/database.sql` 的取舍同一口径。
--
-- 排序固定 `created_at DESC, id DESC`：同毫秒创建的两条必须有稳定次序，
-- 否则翻页会重复或漏行（created_at 不是唯一键）。

-- name: ListAlerts :many
SELECT id, kind, severity, status, message, resource_type, resource_id,
       acknowledged_by, acknowledged_at, resolved_by, resolved_at, resolution, created_at
FROM platform_alerts
WHERE (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
  AND (sqlc.narg('severity') IS NULL OR severity = sqlc.narg('severity'))
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountAlerts :one
-- 与 ListAlerts **逐字同 WHERE**（否则最后一页会空、或越界仍有数据）。
SELECT COUNT(*)
FROM platform_alerts
WHERE (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
  AND (sqlc.narg('severity') IS NULL OR severity = sqlc.narg('severity'));

-- name: GetAlert :one
-- 按 ID 取一条（确认 / 关闭失败后回读当前状态，用于区分 404 与 409）。
SELECT id, kind, severity, status, message, resource_type, resource_id,
       acknowledged_by, acknowledged_at, resolved_by, resolved_at, resolution, created_at
FROM platform_alerts
WHERE id = ?;

-- name: AcknowledgeAlert :execrows
-- open → acknowledged。`WHERE status='open'` 是核心：影响 0 行表示
-- 已被别人确认或已关闭，调用方据此返回 409（而不是覆盖对方的时间与操作人）。
--
-- 用 `:execrows` 而不是 `:execresult`：调用方只关心影响行数（0 行 = 状态冲突），
-- 与同目录 `database.sql` / `schedule.sql` 的状态转移语句一致。
UPDATE platform_alerts
SET status = 'acknowledged',
    acknowledged_by = ?,
    acknowledged_at = ?
WHERE id = ? AND status = 'open';

-- name: ResolveAlert :execrows
-- open / acknowledged → resolved。影响 0 行表示已闭环，调用方据此返回 409。
--
-- `acknowledged_at = COALESCE(acknowledged_at, ?)`：见文件头关于
-- ck_alert_ack_consistency 的说明。保留原有的确认时刻（若已确认过），
-- 只对「跳过确认直接关闭」的记录补一个。
-- `acknowledged_by` **不补**：它是「谁点了确认」的记录，补当前管理员会让
-- 审计误以为有人确认过（CHECK 只约束 acknowledged_at，不约束该列）。
UPDATE platform_alerts
SET status = 'resolved',
    resolution = ?,
    resolved_by = ?,
    resolved_at = ?,
    acknowledged_at = COALESCE(acknowledged_at, ?)
WHERE id = ? AND status IN ('open', 'acknowledged');
