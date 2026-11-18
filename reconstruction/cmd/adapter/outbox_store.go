package adapter

// 事务性发件箱的 MySQL 适配器（审计 BE-OUTBOX-1）。
//
// # 为什么在 cmd/adapter
//
// `internal/platform/outbox` 只定义契约与投递器，不含任何 SQL——
// 与 finance/billing 的仓储同样放在装配层。
//
// # 三条实现要点
//
//  1. **Append 必须在业务事务内**：契约要求「不在事务中应返回错误（fail-closed）」。
//     本实现用 `scopeFrom(ctx)` 判定事务；不在事务里直接拒绝——
//     否则 outbox 退化成「另一个可能失败的写入」，模式失效。
//  2. **ClaimPending 用 `FOR UPDATE SKIP LOCKED`**：多实例部署时同一事件
//     只能被一个实例取到；「先查后改」两步会让两个实例同时取到同一条。
//  3. **租约（claimed_at）**：processing 不是终态，实例崩溃会留下永久
//     processing 行。claim 时把 `next_attempt_at` 推到租约过期时刻，
//     过期后可被重新 claim——比单独一张租约表简单，且与退避复用同一列。

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/contract"
	"caiwu/reconstruction/internal/platform/outbox"
)

// outboxClaimLease 是被取走后允许别的实例重新取走的等待时长。
//
// 取 5 分钟：大于正常 Handler 的 P99，小于「事件事实上停止投递」的告警窗口。
// 长任务应把自身拆成多个短事件，而不是靠拉长这个租约。
const outboxClaimLease = 5 * 60 * 1000 // 毫秒，供 SQL 的 DATE_ADD 使用

// OutboxStore 实现 `outbox.Store`。
type OutboxStore struct {
	db *sql.DB
}

// NewOutboxStore 构造；nil DB 直接拒绝（fail-closed）。
func NewOutboxStore(db *sql.DB) (*OutboxStore, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &OutboxStore{db: db}, nil
}

// 编译期断言。
var _ outbox.Store = (*OutboxStore)(nil)

// errOutboxStoreNotReady 是零值适配器被调用时的错误。
var errOutboxStoreNotReady = errors.New(
	"adapter: outbox 仓储未初始化（请用 NewOutboxStore 构造）")

// insertOutboxSQL 写入一条待投递事件。
//
// `uk_event` 上撞键说明同一事件重复入队（重试路径）——按幂等处理，
// 不报错：`INSERT IGNORE` 让调用方无需区分「首次」与「重试」。
//
// **不能改成 ON DUPLICATE KEY UPDATE**：那会覆盖已有事件的状态
// （delivered 被改回 pending），导致已投递事件被重复投递。
//
// **next_attempt_at 必须显式写 `UTC_TIMESTAMP(3)`，不能用列默认值**：
// 默认值是 `CURRENT_TIMESTAMP(3)`，它跟随会话 time_zone。生产 DSN 强制
// time_zone=UTC 时两者相等，但任何以 SYSTEM 时区连接的会话（运维脚本、
// 测试库）会让默认值比 claim 里的 `UTC_TIMESTAMP(3)` 超前一个时区偏移，
// 于是 `next_attempt_at <= UTC_TIMESTAMP(3)` 恒为假——**事件永远不会被取走**，
// 且没有任何报错。这是实测过的静默失效（本机 SYSTEM=UTC+8 时复现）。
// 全链路统一用 UTC_TIMESTAMP，是 outbox 时间语义的唯一真源。
const insertOutboxSQL = `
INSERT IGNORE INTO platform_outbox
  (event_id, event_type, aggregate_type, aggregate_id, payload, trace_id, occurred_at,
   status, next_attempt_at)
VALUES (?, ?, ?, ?, ?, ?, ?, 'pending', UTC_TIMESTAMP(3))`

// Append 在**调用方的业务事务内**写入一条事件。
//
// **必须处于事务内**（契约硬约束）：不在事务里写 outbox，等于让事件与
// 业务变更各自提交——业务回滚后事件仍在，或业务提交后事件丢失，两种都会发生。
// 因此这里显式检查 `scopeFrom(ctx)`，缺失直接报错，不静默降级成自动提交。
//
//nolint:gocritic // ev 按值传递与 outbox.Store 的接口签名一致，不能改指针
func (s *OutboxStore) Append(ctx context.Context, ev contract.Event) error {
	if s == nil || s.db == nil {
		return errOutboxStoreNotReady
	}
	if ev.ID == "" {
		return errors.New("adapter: outbox 事件缺 ID（消费方按它去重）")
	}
	if ev.Type == "" {
		return errors.New("adapter: outbox 事件缺类型")
	}
	if ev.AggregateType == "" || ev.AggregateID == "" {
		// 缺聚合定位会让「按聚合重放」失效，且无法判断事件顺序
		return errors.New("adapter: outbox 事件缺聚合定位（aggregate_type/aggregate_id）")
	}
	if scopeFrom(ctx) == nil {
		return errors.New(
			"adapter: outbox.Append 必须在业务事务内调用（否则事件与业务变更无法原子提交）")
	}
	var payload any
	if len(ev.Payload) > 0 {
		payload = ev.Payload
	}
	var traceID any
	if ev.TraceID != "" {
		traceID = ev.TraceID
	}
	occurredAt := ev.OccurredAt
	if occurredAt.IsZero() {
		// 业务发生时刻缺失时用当前时间，但**不静默**：调用方应显式提供
		// 业务时刻，否则「按发生顺序重放」会退化成「按写入顺序」。
		occurredAt = time.Now().UTC()
	}
	if _, err := billingConn(ctx, s.db).ExecContext(ctx, insertOutboxSQL,
		ev.ID, ev.Type, ev.AggregateType, ev.AggregateID, payload, traceID, occurredAt); err != nil {
		return fmt.Errorf("adapter: 写入 outbox 事件失败（%s）: %w", ev.ID, err)
	}
	return nil
}

// claimOutboxSQL 原子取出一批待投递事件并标记 processing。
//
// **三件事必须在一个语句里**：选行、加锁（SKIP LOCKED）、改状态。
// 「先 SELECT 再 UPDATE」会让两个实例取到同一批事件。
//
// 可被取走的条件（任一）：
//   - status='pending'（从未投递）
//   - status='failed' 且 next_attempt_at <= 现在（退避到期）
//   - status='processing' 且 claimed_at + 租约 <= 现在（实例崩溃遗留）
//
// 不取 delivered / dead：前者已成功，后者需人工介入。
//
// **claim_token 是本批次的唯一标识**：`UPDATE ... LIMIT n` 不返回行 ID，
// 回读只能靠 token。每次 claim 生成新 token 写进被取走的行，随后
// `WHERE claim_token = ?` 精确回读——并发实例的批次互不可见。
//
// MySQL 不允许 UPDATE 的子查询直接引用被更新的表，因此用
// `UPDATE ... JOIN (SELECT ... FOR UPDATE SKIP LOCKED)` 形式。
const claimOutboxSQL = `
UPDATE platform_outbox o
JOIN (
  SELECT id FROM platform_outbox
  WHERE (status = 'pending' AND next_attempt_at <= UTC_TIMESTAMP(3))
     OR (status = 'failed'    AND next_attempt_at <= UTC_TIMESTAMP(3))
     OR (status = 'processing' AND claimed_at <= DATE_SUB(UTC_TIMESTAMP(3), INTERVAL ? SECOND))
  ORDER BY next_attempt_at ASC, id ASC
  LIMIT ?
  FOR UPDATE SKIP LOCKED
) AS c ON c.id = o.id
SET o.status = 'processing',
    o.claimed_at = UTC_TIMESTAMP(3),
    o.claim_token = ?,
    o.next_attempt_at = DATE_ADD(UTC_TIMESTAMP(3), INTERVAL ? SECOND),
    o.updated_at = UTC_TIMESTAMP(3)`

// ClaimPending 原子取出一批待投递事件。
//
// 返回的记录 Attempts 是**取走前**的尝试次数：投递器据此决定下一次退避与
// 是否转 dead。
func (s *OutboxStore) ClaimPending(ctx context.Context, limit int32) ([]outbox.Record, error) {
	if s == nil || s.db == nil {
		return nil, errOutboxStoreNotReady
	}
	if limit <= 0 {
		limit = 100
	}
	leaseSeconds := int(outboxClaimLease / 1000)
	conn := billingConn(ctx, s.db)

	// **自开事务**：claim 的「选行 + 改状态 + 回读」必须原子。
	// 若调用方已开事务（ctx 上有 txScope），沿用那个事务的连接；
	// 否则从连接池开一个新事务。
	//
	// **外层事务绝不在这里提交/回滚**：那是调用方的边界，提前 commit 会把
	// 它的整笔业务一起提交，提前 rollback 会丢弃它尚未完成的写入。
	// 只有 owned=true（本方法自己 Begin 的）才由本方法负责结束。
	tx, owned, err := s.claimTx(ctx, conn)
	if err != nil {
		return nil, err
	}
	if owned {
		// 提交成功后 Rollback 返回 ErrTxDone，属正常清理，显式忽略。
		defer func() {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				_ = rerr // 回滚失败说明连接可能已损坏，但此处无返回值可上报
			}
		}()
	}

	// token 只需在同一 lease 窗口内唯一：时间戳 + 随机后缀足够。
	// 不用 UUID 库（避免新增依赖），且 token 不参与 any 唯一约束。
	token, terr := newClaimToken()
	if terr != nil {
		return nil, terr
	}

	if _, xerr := tx.ExecContext(ctx, claimOutboxSQL,
		leaseSeconds, limit, token, leaseSeconds); xerr != nil {
		return nil, fmt.Errorf("adapter: 取待投递事件失败: %w", xerr)
	}

	rows, err := tx.QueryContext(ctx, claimOutboxReadBackSQL, token)
	if err != nil {
		return nil, fmt.Errorf("adapter: 回读本次取件结果失败: %w", err)
	}
	// **必须显式关闭而非 defer**：MySQL 不允许在未关闭的结果集上 COMMIT
	// （会报 "commands out of sync"），因此下面的提交前会主动 Close；
	// defer 只在提前 return 的错误路径兜底（double-close 是安全的）。
	defer func() { _ = rows.Close() }()

	var out []outbox.Record
	for rows.Next() {
		var rec outbox.Record
		var payload []byte
		var traceID sql.NullString
		var lastErr sql.NullString
		if serr := rows.Scan(
			&rec.Event.ID, &rec.Event.Type, &rec.Event.AggregateType, &rec.Event.AggregateID,
			&payload, &traceID, &rec.Event.OccurredAt,
			&rec.Attempts, &lastErr, &rec.NextAttemptAt, &rec.CreatedAt,
		); serr != nil {
			return nil, fmt.Errorf("adapter: 解析 outbox 行失败: %w", serr)
		}
		rec.Event.Payload = payload
		rec.Event.TraceID = traceID.String
		rec.LastError = lastErr.String
		rec.Status = outbox.StatusProcessing
		out = append(out, rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历 outbox 结果集失败: %w", rerr)
	}
	// **必须先关结果集再提交**：MySQL 不允许在未读完的结果集上 COMMIT
	// （会报 "commands out of sync"）。defer 在这里不够——它在 return 之后才执行。
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("adapter: 关闭 outbox 结果集失败: %w", cerr)
	}
	if owned {
		if cerr := tx.Commit(); cerr != nil {
			return nil, fmt.Errorf("adapter: 提交 outbox 取件事务失败: %w", cerr)
		}
	}
	return out, nil
}

// claimTx 返回 claim 使用的事务。
//
// 调用方已开事务时**不能嵌套**（MySQL 不支持）：直接用外层事务。
// database/sql 不暴露「ctx 上这个 *sql.Tx 是哪个」，但 txScope 里有它，
// 因此先查 scope。没有 scope 才开新事务。
// 第二个返回值 owned 表示「这个事务是本方法开的」（true 时由本方法提交，
// 且失败时由本方法回滚）；false 表示沿用调用方事务，**不得结束它**。
func (s *OutboxStore) claimTx(ctx context.Context, conn billingQuerier) (*sql.Tx, bool, error) {
	if scope := scopeFrom(ctx); scope != nil && scope.tx != nil {
		return scope.tx, false, nil
	}
	db, ok := conn.(*sql.DB)
	if !ok {
		return nil, false, errors.New("adapter: outbox claim 需要数据库连接（当前连接类型不支持开事务）")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("adapter: 开启 outbox 取件事务失败: %w", err)
	}
	return tx, true, nil
}

// claimOutboxReadBackSQL 按 claim_token 精确回读本批次。
//
// token 只在一次 claim 内唯一，且回读与 claim 在同一事务里，
// 因此读到的恰好是本次取走的行。
//
// **attempts 在 claim 时不自增**：自增放到 MarkFailed/MarkDead，
// 这样「投递成功」的事件 attempts 保持 0（成功不需要尝试计数），
// 而失败事件的 attempts 恰好等于失败次数。
const claimOutboxReadBackSQL = `
SELECT event_id, event_type, aggregate_type, aggregate_id, payload, trace_id, occurred_at,
       attempts, last_error, next_attempt_at, created_at
FROM platform_outbox
WHERE claim_token = ? AND status = 'processing'
ORDER BY id ASC`

// newClaimToken 生成一个 claim 批次标识。
func newClaimToken() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("adapter: 生成 claim token 失败（熵源不可用）: %w", err)
	}
	return "ct" + time.Now().UTC().Format("20060102150405.000") + hex.EncodeToString(b[:]), nil
}

// markDeliveredSQL 标记投递成功。
const markDeliveredSQL = `
UPDATE platform_outbox
SET status = 'delivered', last_error = NULL, updated_at = UTC_TIMESTAMP(3)
WHERE event_id = ?`

// MarkDelivered 标记投递成功。
func (s *OutboxStore) MarkDelivered(ctx context.Context, eventID string) error {
	if s == nil || s.db == nil {
		return errOutboxStoreNotReady
	}
	if eventID == "" {
		return errors.New("adapter: MarkDelivered 缺 eventID")
	}
	if _, err := billingConn(ctx, s.db).ExecContext(ctx, markDeliveredSQL, eventID); err != nil {
		return fmt.Errorf("adapter: 标记 outbox 事件 %s 已投递失败: %w", eventID, err)
	}
	return nil
}

// markFailedSQL 记录一次失败并累加尝试次数。
//
// `attempts = attempts + 1` 与投递器传入的 nextAttemptAt 分开：
// 前者是计数的唯一真源（投递器不再回写计数），后者控制退避。
// 只对未终态行生效：已 delivered 的行被迟到的失败回调改回 failed 是灾难。
const markFailedSQL = `
UPDATE platform_outbox
SET status = 'failed', attempts = attempts + 1, last_error = ?,
    next_attempt_at = ?, updated_at = UTC_TIMESTAMP(3)
WHERE event_id = ? AND status NOT IN ('delivered', 'dead')`

// MarkFailed 记录一次失败。
func (s *OutboxStore) MarkFailed(ctx context.Context, eventID string, cause error, nextAttemptAt time.Time) error {
	if s == nil || s.db == nil {
		return errOutboxStoreNotReady
	}
	if eventID == "" {
		return errors.New("adapter: MarkFailed 缺 eventID")
	}
	msg := ""
	if cause != nil {
		msg = cause.Error()
		if len(msg) > 1000 {
			msg = msg[:1000]
		}
	}
	if _, err := billingConn(ctx, s.db).ExecContext(ctx, markFailedSQL,
		msg, nextAttemptAt, eventID); err != nil {
		return fmt.Errorf("adapter: 标记 outbox 事件 %s 失败失败: %w", eventID, err)
	}
	return nil
}

// markDeadSQL 标记为需人工介入。
const markDeadSQL = `
UPDATE platform_outbox
SET status = 'dead', attempts = attempts + 1, last_error = ?, updated_at = UTC_TIMESTAMP(3)
WHERE event_id = ? AND status <> 'delivered'`

// MarkDead 标记为需人工介入。
func (s *OutboxStore) MarkDead(ctx context.Context, eventID string, cause error) error {
	if s == nil || s.db == nil {
		return errOutboxStoreNotReady
	}
	if eventID == "" {
		return errors.New("adapter: MarkDead 缺 eventID")
	}
	msg := ""
	if cause != nil {
		msg = cause.Error()
		if len(msg) > 1000 {
			msg = msg[:1000]
		}
	}
	if _, err := billingConn(ctx, s.db).ExecContext(ctx, markDeadSQL, msg, eventID); err != nil {
		return fmt.Errorf("adapter: 标记 outbox 事件 %s dead 失败: %w", eventID, err)
	}
	return nil
}
