package adapter

// 平台告警（platform_alerts）的持久化适配器。
//
// # 对应关系
//
//	AlertsRepo → alerts.Repository
//	             （List / Count / Get / Acknowledge / Resolve）
//
// # SQL 来源
//
// 语句登记在 `db/queries/platform/alerts.sql`（供协调者统一跑 sqlc generate）。
// 本文件与同批其它适配器（`schedule.go` / `database.go` / `finance_admin_extra.go`）
// 一致：用**逐字等价**的手写参数化 SQL，这样在 `db/gen` 重新生成之前代码也能
// 编译与测试；生成物落地后可逐条替换为 `dbgen.Queries` 调用而不改变行为。
//
// 为什么不能直接调生成物：本批边界**禁止改 `db/gen/**`**，而 `sqlc generate`
// 会重写 `db/gen/querier.go`（全仓方法聚合）与 `db/gen/models.go`——
// 那是协调者的收口动作。当前 `db/gen/models.go` 已有 `PlatformAlert` 类型
// （迁移 000044 落地时生成过），但**没有任何 Alert 查询方法**。
//
// # 列清单
//
// `alertColumns` 是 `alerts.Record` 的唯一列来源，读语句全部复用它。
// 刻意不选 `dedupe_key` / `dedupe_active` / `updated_at`——
// 见 `db/queries/platform/alerts.sql` 文件头「列裁剪」。
// 两条读路径（List / Get）共用同一个常量：列清单一旦分叉，
// 同一个 Record 就会在不同路径上被填进不同的值（scan 目标错位），
// 而这类错误不会报错——只会让列表里的 status 与详情里的 status 不一致。
//
// # 两条状态转移的关键实现点
//
//  1. **RowsAffected 而不是 error** 判断转移是否生效：
//     `UPDATE ... WHERE status='open'` 在状态不符时是「成功执行、影响 0 行」。
//     只判 error 会让两个管理员并发确认都认为自己成功了。
//  2. **Resolve 必须补 `acknowledged_at`**：表上的
//     `ck_alert_ack_consistency` 要求 `status IN ('acknowledged','resolved')`
//     ⟺ `acknowledged_at IS NOT NULL`。从 open 直接关闭时该列为 NULL，
//     不补就触发 CHECK 失败（MySQL 3819），表现为「关闭告警」500。
//     用 `COALESCE(acknowledged_at, ?)` 保留原确认时刻、只补空缺。
//
// # 时间口径
//
// 表列是 `DATETIME(3)`，驱动按 DSN 的 `loc=UTC` 解析。本文件所有时间参数
// 写入前显式 `.UTC()`：传本地时区进去会被驱动当成 UTC 字面值，
// 表现为「写入时刻偏移 8 小时」。
//
// # 空 slice 与 nil
//
// `List` 不返回 nil slice（`make(..., 0, limit)`），`Count` 不会因空结果报错。
// 空条件（Filter 零值）不发任何 `WHERE` 子句，与原 SQL 的 `narg IS NULL` 分支等价。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/alerts"
)

// errAlertsRepoNotReady 是零值适配器（绕过构造函数）调用任何方法时的错误。
//
// 把「装配错误」报成普通 error 而不是让 nil 指针 panic：panic 在 HTTP
// handler 里会被兜底成 500，把装配问题伪装成「服务端 bug」。
var errAlertsRepoNotReady = errors.New(
	"adapter: 告警仓储未初始化（请用 NewAlertsRepo 构造）")

// alertColumns 是 `alerts.Record` 的列清单（顺序与 scan 目标一一对应）。
const alertColumns = `id, kind, severity, status, message, resource_type, resource_id,
       acknowledged_by, acknowledged_at, resolved_by, resolved_at, resolution, created_at`

// AlertsRepo 实现 `alerts.Repository`。
//
// 只持有 `*sql.DB`（不持有 `*dbgen.Queries`）：本文件全部语句都是手写的，
// 在生成物落地前持有 Queries 只会是一块死字段。生成物落地后本文件逐条
// 替换为 `dbgen.Queries` 调用时再引入。
type AlertsRepo struct {
	db *sql.DB
}

// NewAlertsRepo 构造仓储；nil DB 直接拒绝（fail-closed）。
func NewAlertsRepo(db *sql.DB) (*AlertsRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（AlertsRepo）")
	}
	return &AlertsRepo{db: db}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ alerts.Repository = (*AlertsRepo)(nil)

// ready 报告适配器是否已构造。
func (r *AlertsRepo) ready() error {
	if r == nil || r.db == nil {
		return errAlertsRepoNotReady
	}
	return nil
}

// conn 返回「当前应当使用的连接」：事务内用事务的，否则用连接池。
//
// 本域目前没有事务编排（单条状态转移本身是原子的），但保留这条路径：
// 若将来「关闭告警 + 写审计」需要在同一事务里，走这里就不会落到另一条连接。
func (r *AlertsRepo) conn(ctx context.Context) billingQuerier {
	return billingConn(ctx, r.db)
}

// alertWhere 把筛选条件编译成 WHERE 片段与参数。
//
// **片段是常量，值全部走占位符**——这是唯一的注入防线。
// 返回的片段带 `WHERE` 关键字（没有条件时返回空串），
// 与 `db/queries/platform/alerts.sql` 的 `narg IS NULL` 分支语义等价。
func alertWhere(f alerts.Filter) (clause string, args []any) {
	conds := make([]string, 0, 2)
	args = make([]any, 0, 2)
	if f.Status != "" {
		conds = append(conds, "status = ?")
		args = append(args, string(f.Status))
	}
	if f.Severity != "" {
		conds = append(conds, "severity = ?")
		args = append(args, string(f.Severity))
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// List 返回一页告警，按 created_at DESC, id DESC 排序。
func (r *AlertsRepo) List(ctx context.Context, f alerts.Filter, limit, offset int) ([]alerts.Record, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		// LIMIT 0 会静默返回空页，看起来像「没有告警」。
		return nil, errors.New("adapter: List 的 limit 必须为正")
	}
	if offset < 0 {
		offset = 0
	}
	where, args := alertWhere(f)
	query := "SELECT " + alertColumns + "\nFROM platform_alerts" + where +
		"\nORDER BY created_at DESC, id DESC\nLIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := r.conn(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询告警列表失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]alerts.Record, 0, limit)
	for rows.Next() {
		rec, serr := scanAlert(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, *rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历告警列表失败: %w", rerr)
	}
	return out, nil
}

// Count 统计条数，WHERE 与 List 逐字一致。
func (r *AlertsRepo) Count(ctx context.Context, f alerts.Filter) (int, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	where, args := alertWhere(f)
	query := "SELECT COUNT(*) FROM platform_alerts" + where
	var n int64
	if err := r.conn(ctx).QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("adapter: 统计告警条数失败: %w", err)
	}
	return int(n), nil
}

// Get 按 ID 取一条；不存在返回 `alerts.ErrAlertNotFound`。
//
// **只有 `sql.ErrNoRows` 才翻译成 not found**：其余错误原样上抛，
// 由 HTTP 层归一成 500——把 DB 故障报成 404 会让运营以为告警被删了。
func (r *AlertsRepo) Get(ctx context.Context, id uint64) (*alerts.Record, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	query := "SELECT " + alertColumns + "\nFROM platform_alerts\nWHERE id = ?"
	row := r.conn(ctx).QueryRowContext(ctx, query, id)
	rec, err := scanAlert(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, alerts.ErrAlertNotFound
		}
		return nil, fmt.Errorf("adapter: 查询告警 %d 失败: %w", id, err)
	}
	return rec, nil
}

// Acknowledge 把处于 open 的告警推进到 acknowledged。
//
// 返回 false 表示影响 0 行（状态不符），调用方按 409 处理。
func (r *AlertsRepo) Acknowledge(ctx context.Context, id, adminID uint64, at time.Time) (bool, error) {
	if err := r.ready(); err != nil {
		return false, err
	}
	if adminID == 0 {
		return false, errors.New("adapter: 确认告警必须记录操作人")
	}
	const query = `UPDATE platform_alerts
SET status = 'acknowledged',
    acknowledged_by = ?,
    acknowledged_at = ?
WHERE id = ? AND status = 'open'`
	res, err := r.conn(ctx).ExecContext(ctx, query, adminID, at.UTC(), id)
	if err != nil {
		return false, fmt.Errorf("adapter: 确认告警 %d 失败: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("adapter: 读取确认告警 %d 的影响行数失败: %w", id, err)
	}
	return n == 1, nil
}

// Resolve 把未闭环（open / acknowledged）的告警推进到 resolved。
//
// 返回 false 表示影响 0 行（已闭环或状态被改动），调用方按 409 处理。
//
// `acknowledged_at = COALESCE(acknowledged_at, ?)`：见文件头第 2 条。
// 参数顺序（resolution, resolved_by, resolved_at, 补确认时刻, id）与
// `db/queries/platform/alerts.sql` 的 ResolveAlert 逐字一致。
func (r *AlertsRepo) Resolve(ctx context.Context, id, adminID uint64, resolution string, at time.Time) (bool, error) {
	if err := r.ready(); err != nil {
		return false, err
	}
	if adminID == 0 {
		return false, errors.New("adapter: 关闭告警必须记录操作人")
	}
	if strings.TrimSpace(resolution) == "" {
		return false, errors.New("adapter: 关闭告警必须写明解决说明")
	}
	const query = `UPDATE platform_alerts
SET status = 'resolved',
    resolution = ?,
    resolved_by = ?,
    resolved_at = ?,
    acknowledged_at = COALESCE(acknowledged_at, ?)
WHERE id = ? AND status IN ('open', 'acknowledged')`
	ts := at.UTC()
	res, err := r.conn(ctx).ExecContext(ctx, query, resolution, adminID, ts, ts, id)
	if err != nil {
		return false, fmt.Errorf("adapter: 关闭告警 %d 失败: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("adapter: 读取关闭告警 %d 的影响行数失败: %w", id, err)
	}
	return n == 1, nil
}

// ─────────────────────────────────────────────────────────────
// 行扫描
// ─────────────────────────────────────────────────────────────

// alertScanner 是 `*sql.Rows` 与 `*sql.Row` 的公共扫描面。
//
// 抽成接口的理由：List 与 Get 用同一个 `alerts.Record` 结构，
// 扫描逻辑必须只有一份（见文件头「列清单」）。
type alertScanner interface {
	Scan(dest ...any) error
}

// scanAlert 把一行扫描成 `alerts.Record`。
//
// 可空列先扫进 `sql.NullXxx` 再转指针：直接用 `*string` / `*time.Time`
// 也能扫，但驱动对 NULL → 指针的语义随版本与字段类型变化，
// 而 `sql.NullXxx` 的行为是稳定的。
//
// 复用同包的 `nullStringPtr` / `nullTimePtr` / `nullUint64`（定义在
// `content.go`）：这三个三行函数已经有十几处用到，再写一份只会让
// 「NULL 怎么处理」在包里出现两种口径。
//
// 时间统一 `.UTC()`：`nullTimePtr` 不转时区（它只做 NULL 判定），
// 而库列按 UTC 存储（DSN `loc=UTC`）。
func scanAlert(s alertScanner) (*alerts.Record, error) {
	var (
		rec alerts.Record
		// 13 列，顺序与 alertColumns 一一对应。
		resourceType, resourceID, resolution sql.NullString
		ackBy, resolvedBy                    sql.NullInt64
		ackAt, resolvedAt                    sql.NullTime
	)
	err := s.Scan(
		&rec.ID, &rec.Kind, &rec.Severity, &rec.Status, &rec.Message,
		&resourceType, &resourceID,
		&ackBy, &ackAt, &resolvedBy, &resolvedAt, &resolution,
		&rec.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	rec.ResourceType = nullStringPtr(resourceType)
	rec.ResourceID = nullStringPtr(resourceID)
	rec.Resolution = nullStringPtr(resolution)
	rec.AcknowledgedBy, err = nullUint64(ackBy)
	if err != nil {
		return nil, fmt.Errorf("adapter: 告警 %d 的 acknowledged_by 非法: %w", rec.ID, err)
	}
	rec.ResolvedBy, err = nullUint64(resolvedBy)
	if err != nil {
		return nil, fmt.Errorf("adapter: 告警 %d 的 resolved_by 非法: %w", rec.ID, err)
	}
	rec.AcknowledgedAt = utcPtr(ackAt)
	rec.ResolvedAt = utcPtr(resolvedAt)
	rec.CreatedAt = rec.CreatedAt.UTC()
	return &rec, nil
}

// utcPtr 把可空时间转成 UTC 化的可空时间指针。
//
// 不直接用 `nullTimePtr`：那个函数（`content.go`）只判 NULL、不转时区，
// 而本域的响应必须带 UTC——库里是 UTC、前端按时区渲染，
// 中间漏一次转换就是 8 小时偏差。
func utcPtr(v sql.NullTime) *time.Time {
	if !v.Valid {
		return nil
	}
	t := v.Time.UTC()
	return &t
}
