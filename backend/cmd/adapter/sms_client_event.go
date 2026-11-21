package adapter

// sms 域会员端事件查询的只读仓储适配器。
//
// # 对应关系
//
//	SmsClientEventRepo → sms.ClientEventRepository
//
// 两条端点：
//
//	GET /api/v1/client/sms/settings/anti_abuse/events
//	    → ListGuardEvents + CountGuardEvents
//	GET /api/v1/client/sms/settings/smart_check/events
//	    → ListAnomalyEvents + CountAnomalyEvents
//
// # SQL 来源
//
// 语句登记在 `db/queries/sms/sms_write.sql` §9（供协调者统一生成）。
// 本文件用逐字等价的手写参数化 SQL（同一批的其它适配器也是这个做法）。
//
// # 列裁剪（硬约束）
//
// `sms_guard_events` 有 10 列，本文件只取 8 列，**不取**：
//
//   - `recipient_hash`：号码 HMAC，属可用于关联的伪标识；
//   - `batch_id`：内部批次主键，会员端不需要。
//
// `sms_anomaly_events` 有 11 列，本文件只取 8 列，**不取**：
//
//   - `window_start` / `window_end` / `baseline_value`：判定细节；
//   - `detail_json`：含窗口内批次样本，可能间接暴露号码；
//   - `user_id` 之外的租户标识不取（列本身按 user_id 收敛）。
//
// # 时间范围的哨兵
//
// 缺省（nil）时传 `time.Time{}`（0001-01-01）与 `time.Unix(1<<62, 0)`：
// `col >= 零值` 与 `col <= 极大值` 在 MySQL 里恒真（DATETIME 的取值范围
// 远小于这两端）。这样一条 SQL 同时服务「不限时间」与「限定区间」，
// 避免拆成两条 WHERE 不一致的语句（列表与计数必须同 WHERE）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/sms"
)

// errSmsClientEventRepoNotReady 是零值适配器被调用时的错误。
var errSmsClientEventRepoNotReady = errors.New(
	"adapter: sms 会员端事件仓储未初始化（请用 NewSmsClientEventRepo 构造）")

// 时间范围的哨兵值。
var (
	// smsTimeFloor 是「不设下界」的替身（MySQL DATETIME 最小是 1000 年）。
	smsTimeFloor = time.Date(1000, 1, 1, 0, 0, 0, 0, time.UTC)
	// smsTimeCeil 是「不设上界」的替身（MySQL DATETIME 最大是 9999 年）。
	smsTimeCeil = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
)

// SmsClientEventRepo 实现 `sms.ClientEventRepository`。
type SmsClientEventRepo struct {
	db *sql.DB
}

// NewSmsClientEventRepo 构造仓储；nil DB 直接拒绝（fail-closed）。
func NewSmsClientEventRepo(db *sql.DB) (*SmsClientEventRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（SmsClientEventRepo）")
	}
	return &SmsClientEventRepo{db: db}, nil
}

// 编译期断言。
var _ sms.ClientEventRepository = (*SmsClientEventRepo)(nil)

// ready 报告适配器是否已构造。
func (r *SmsClientEventRepo) ready() error {
	if r == nil || r.db == nil {
		return errSmsClientEventRepoNotReady
	}
	return nil
}

// boundTimes 把可空时间范围换成哨兵值。
func boundTimes(from, to *time.Time) (time.Time, time.Time) {
	lo := smsTimeFloor
	if from != nil && !from.IsZero() {
		lo = *from
	}
	hi := smsTimeCeil
	if to != nil && !to.IsZero() {
		hi = *to
	}
	return lo, hi
}

// ListGuardEvents 按租户列出防刷命中（hit_at 倒序）。
func (r *SmsClientEventRepo) ListGuardEvents(
	ctx context.Context, q sms.ClientEventQuery,
) ([]sms.GuardEvent, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if q.UserID == 0 {
		return nil, errors.New("adapter: 事件查询的 userID 不能为 0")
	}
	lo, hi := boundTimes(q.From, q.To)
	const query = `SELECT id, user_id, scope, rule_code, recipient_masked,
       limit_value, current_value, hit_at
FROM sms_guard_events
WHERE user_id = ?
  AND hit_at >= ?
  AND hit_at <= ?
ORDER BY hit_at DESC, id DESC
LIMIT ? OFFSET ?`
	rows, err := r.db.QueryContext(ctx, query, q.UserID, lo, hi, q.Limit, q.Offset)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询防刷事件失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sms.GuardEvent, 0, q.Limit)
	for rows.Next() {
		var e sms.GuardEvent
		if err := rows.Scan(&e.ID, &e.UserID, &e.Scope, &e.RuleCode, &e.RecipientMasked,
			&e.LimitValue, &e.CurrentValue, &e.HitAt); err != nil {
			return nil, fmt.Errorf("adapter: 扫描防刷事件失败: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历防刷事件失败: %w", err)
	}
	return out, nil
}

// CountGuardEvents 与 ListGuardEvents 逐字同 WHERE。
func (r *SmsClientEventRepo) CountGuardEvents(
	ctx context.Context, q sms.ClientEventQuery,
) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	if q.UserID == 0 {
		return 0, errors.New("adapter: 事件统计的 userID 不能为 0")
	}
	lo, hi := boundTimes(q.From, q.To)
	const query = `SELECT COUNT(*)
FROM sms_guard_events
WHERE user_id = ?
  AND hit_at >= ?
  AND hit_at <= ?`
	var count int64
	if err := r.db.QueryRowContext(ctx, query, q.UserID, lo, hi).Scan(&count); err != nil {
		return 0, fmt.Errorf("adapter: 统计防刷事件失败: %w", err)
	}
	return count, nil
}

// ListAnomalyEvents 按租户列出智能检查触发（created_at 倒序）。
func (r *SmsClientEventRepo) ListAnomalyEvents(
	ctx context.Context, q sms.ClientEventQuery,
) ([]sms.AnomalyEvent, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if q.UserID == 0 {
		return nil, errors.New("adapter: 事件查询的 userID 不能为 0")
	}
	const query = `SELECT id, user_id, rule_code, metric_value, threshold,
       status, email_sent_at, created_at
FROM sms_anomaly_events
WHERE user_id = ?
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?`
	rows, err := r.db.QueryContext(ctx, query, q.UserID, q.Limit, q.Offset)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询智能检查事件失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sms.AnomalyEvent, 0, q.Limit)
	for rows.Next() {
		var e sms.AnomalyEvent
		var emailSentAt sql.NullTime
		if err := rows.Scan(&e.ID, &e.UserID, &e.RuleCode, &e.MetricValue, &e.Threshold,
			&e.Status, &emailSentAt, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("adapter: 扫描智能检查事件失败: %w", err)
		}
		e.EmailSentAt = smsNullTimeToPtr(emailSentAt)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历智能检查事件失败: %w", err)
	}
	return out, nil
}

// CountAnomalyEvents 与 ListAnomalyEvents 逐字同 WHERE。
func (r *SmsClientEventRepo) CountAnomalyEvents(
	ctx context.Context, q sms.ClientEventQuery,
) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	if q.UserID == 0 {
		return 0, errors.New("adapter: 事件统计的 userID 不能为 0")
	}
	const query = `SELECT COUNT(*) FROM sms_anomaly_events WHERE user_id = ?`
	var count int64
	if err := r.db.QueryRowContext(ctx, query, q.UserID).Scan(&count); err != nil {
		return 0, fmt.Errorf("adapter: 统计智能检查事件失败: %w", err)
	}
	return count, nil
}
