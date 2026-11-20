package adapter

// notification 域仓储适配器：投递任务（租约状态机）与通知模板。
//
// # 为什么本文件有手写 SQL
//
// `db/queries/notification/notification.sql` 的生成物覆盖了大部分语句，但有三处
// 与域契约冲突，无法直接使用（本批硬约束不允许改 `db/queries` 与 `db/gen`）：
//
//  1. ClaimDeliveries 只做候选扫描（`ORDER BY id`、不加锁），领取还要配对
//     MarkDeliveryClaimed；而域契约要求「按 next_attempt_at 取一条 → 置
//     processing → 写一条 processing 尝试日志」在**同一事务内**原子完成，
//     否则两个 worker 会领到同一条任务并各发一次。
//  2. MarkDeliverySucceeded / MarkDeliveryFailed 的 WHERE 含
//     `lease_until >= CURRENT_TIMESTAMP(3)` —— 过期租约回收（RecoverExpired）
//     要保存的正是「租约已过期」的行，这条 WHERE 会把它们全部拒掉；
//     它们还会 `attempts = attempts + 1`，与域模型「领取时 attempts++」的口径
//     叠加会算两次。
//  3. 没有按主键读投递的查询（域契约 Load 需要），也没有 `FOR UPDATE SKIP LOCKED`
//     形态的领取语句。
//
// 项目允许 sqlc + 手写 SQL（禁止的是 ORM，见 docs/ENGINEERING.md §2）。列清单
// 集中在 notificationDeliveryColumns，扫描函数与 SQL 共用同一顺序，避免漂移。
//
// # attempts 的两层口径（关键）
//
// 域模型里 attempts 是「实际领取次数」：`Delivery.Claim` 在内存里 ++，
// 尝试日志的 attempt_no 直接取该值（见 internal/notification/delivery.go）。
// 因此适配器必须：
//   - 领取时：DB 与返回的域对象**同时 +1**，并写入 attempt_no=新值 的
//     processing 尝试日志；
//   - 保存结果时：按域对象的值**原样写入**（`attempts = ?`），不再自增。
//
// 任何一边少算，下一次尝试的 attempt_no 就会撞 uk_delivery_attempt；
// 多算则会让重试上限提前耗尽。
//
// # 事务
//
// DeliveryRepository 接口没有 `InTx`，但 ClaimDue 自身必须开事务。若 ctx 上
// 已挂着事务作用域（txScope），直接复用，不再嵌套开启——嵌套事务会看到另一条
// 连接，`FOR UPDATE` 的行锁与本次写入彼此不可见。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/notification"
)

// errNotificationAdapterNotReady 表示适配器未初始化（绕过构造函数）。
//
// 用哨兵而不是让 nil 指针 panic：panic 在 HTTP handler 里会变成 500，
// 把装配错误伪装成「服务端 bug」。
var errNotificationAdapterNotReady = errors.New(
	"adapter: notification 仓储适配器未初始化（请用 NewNotificationDeliveryRepo / NewNotificationTemplateRepo 构造）")

// sqlExecer 是 `*sql.DB` 与 `*sql.Tx` 的公共子集。
//
// 手写 SQL 必须能在「外部连接」与「事务连接」上执行同一份语句：
// sqlc 生成的 `*dbgen.Queries` 不暴露底层句柄，两者需要各取一份。
type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// ─────────────────────────────────────────────────────────────
// 投递任务
// ─────────────────────────────────────────────────────────────

// NotificationDeliveryRepo 把 `dbgen.Queries` 适配成
// `notification.DeliveryRepository`。
//
// **只做形状转换与事务边界**：状态机是否允许迁移、重试预算是否耗尽、
// 租约是否有效由 notification 域判定；本文件不做业务裁决，也不解读密文。
type NotificationDeliveryRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewNotificationDeliveryRepo 构造投递仓储适配器；nil DB 直接拒绝（fail-closed）。
//
// 需要 `*sql.DB`（而不只是 Queries）是因为 ClaimDue 必须自己开事务，
// CreateIfAbsent 也要求「插入失败后在同一连接上回读既有行」。
func NewNotificationDeliveryRepo(db *sql.DB) (*NotificationDeliveryRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &NotificationDeliveryRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：适配器必须真的满足 notification 的投递仓储契约。
var _ notification.DeliveryRepository = (*NotificationDeliveryRepo)(nil)

// CreateIfAbsent 幂等入队。
//
// 命中 `uk_request_key` 或 `uk_recipient_channel` 时返回**既有行**并置
// created=false；绝不把既有行重置为 pending（复活终态会造成重复发送）。
// 回读用 `FOR UPDATE`：调用方通常在业务事务内调用，REPEATABLE READ 的普通
// 一致性读可能看不到刚由别的连接提交的冲突行。
func (r *NotificationDeliveryRepo) CreateIfAbsent(
	ctx context.Context, d *notification.Delivery,
) (bool, *notification.Delivery, error) {
	if d == nil {
		return false, nil, errors.New("adapter: 投递任务不能为 nil")
	}
	exec, q, err := r.execer(ctx)
	if err != nil {
		return false, nil, err
	}
	res, err := q.InsertDelivery(ctx, dbgen.InsertDeliveryParams{
		RecipientID:      d.RecipientID,
		RequestKey:       d.RequestKey,
		Channel:          string(d.Channel),
		ChannelName:      d.ChannelName,
		PayloadEncrypted: d.PayloadEncrypted,
	})
	if err != nil {
		if !isDuplicateKey(err) {
			return false, nil, fmt.Errorf("adapter: 插入投递任务失败: %w", err)
		}
		existing, rerr := readExistingDelivery(ctx, exec, d)
		if rerr != nil {
			return false, nil, rerr
		}
		return false, existing, nil
	}
	id, err := res.LastInsertId()
	if err != nil {
		return false, nil, fmt.Errorf("adapter: 读取投递任务自增 ID 失败: %w", err)
	}
	if id <= 0 {
		return false, nil, fmt.Errorf("adapter: 插入投递任务后得到非法自增 ID %d", id)
	}
	// 回读落库行：status/attempts/next_attempt_at/queue_after 由列默认值与
	// DB 时钟决定，域对象不能沿用进程内的猜测值。
	row, err := queryDeliveryByID(ctx, exec, uint64(id))
	if err != nil {
		return false, nil, fmt.Errorf("adapter: 入队后读回投递 %d 失败: %w", id, err)
	}
	*d = *toNotificationDelivery(row)
	return true, nil, nil
}

// Load 按主键读取；不存在返回 ErrDeliveryNotFound。
func (r *NotificationDeliveryRepo) Load(ctx context.Context, id uint64) (*notification.Delivery, error) {
	exec, _, err := r.execer(ctx)
	if err != nil {
		return nil, err
	}
	row, err := queryDeliveryByID(ctx, exec, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notification.ErrDeliveryNotFound
		}
		return nil, fmt.Errorf("adapter: 读取投递 %d 失败: %w", id, err)
	}
	return toNotificationDelivery(row), nil
}

// ClaimDue 原子领取一条到期投递。
//
// 单事务内完成三步：
//  1. `SELECT … WHERE status='pending' AND next_attempt_at<=? AND queue_after<=?
//     ORDER BY next_attempt_at, id LIMIT 1 FOR UPDATE SKIP LOCKED` 选行并加锁；
//  2. `UPDATE … SET status='processing', lease_key=?, lease_until=?,
//     attempts=attempts+1 WHERE id=? AND status='pending'` 写租约（0 行即被抢走）；
//  3. 写入 attempt_no = 领取后 attempts 的 processing 尝试日志。
//
// 无到期任务返回 ErrNoDueDelivery（调度器据此空闲等待，不是故障）。
func (r *NotificationDeliveryRepo) ClaimDue(
	ctx context.Context, leaseKey string, now time.Time, ttl time.Duration,
) (*notification.Delivery, error) {
	if strings.TrimSpace(leaseKey) == "" {
		return nil, errors.New("adapter: 租约令牌不能为空")
	}
	if ttl <= 0 {
		return nil, fmt.Errorf("adapter: 租约时长必须为正，实际 %s", ttl)
	}
	if now.IsZero() {
		return nil, errors.New("adapter: 领取时间不能为零值")
	}

	// 已有事务作用域：复用该事务（不嵌套）。
	if s := scopeFrom(ctx); s != nil {
		if s.tx == nil || s.q == nil {
			return nil, errors.New("adapter: 事务作用域里的连接或 Queries 为 nil")
		}
		return claimOneDueDelivery(ctx, s.tx, s.q, leaseKey, now, ttl)
	}

	if r == nil || r.db == nil || r.q == nil {
		return nil, errNotificationAdapterNotReady
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("adapter: 开启领取事务失败: %w", err)
	}
	d, opErr := claimOneDueDelivery(ctx, tx, dbgen.New(tx), leaseKey, now, ttl)
	if opErr != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return nil, errors.Join(opErr, fmt.Errorf("adapter: 回滚领取事务失败: %w", rbErr))
		}
		return nil, opErr
	}
	if cerr := tx.Commit(); cerr != nil {
		return nil, fmt.Errorf("adapter: 提交领取事务失败: %w", cerr)
	}
	// database/sql 推荐做法：Commit 成功后仍调用 Rollback（返回 ErrTxDone，无害），
	// 兜住「Commit 内部出错却没返回」的罕见情况。
	if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
		return nil, fmt.Errorf("adapter: 提交后清理领取事务失败: %w", rbErr)
	}
	return d, nil
}

// Save 以 leaseKey 为栅栏保存任务（条件更新，0 行即 ErrLeaseLost）。
//
// 不使用生成的 MarkDeliverySucceeded / MarkDeliveryFailed：它们的
// `lease_until >= now` 会拒绝「过期租约回收」要保存的行，且重复自增 attempts。
// 本实现按域对象原样写入 attempts（见文件头「attempts 的两层口径」）。
//
// 注意：这里**不**校验租约未过期——回收路径要保存的正是过期租约的行；
// 栅栏只由 lease_key 承担，这正是域契约要求的语义。
func (r *NotificationDeliveryRepo) Save(
	ctx context.Context, d *notification.Delivery, leaseKey string,
) error {
	if d == nil {
		return errors.New("adapter: 投递任务不能为 nil")
	}
	if d.ID == 0 {
		return errors.New("adapter: 投递任务 ID 不能为 0")
	}
	if d.UpdatedAt.IsZero() {
		return errors.New("adapter: 投递任务的 UpdatedAt 不能为零值（落库时间必须来自域时钟）")
	}
	exec, _, err := r.execer(ctx)
	if err != nil {
		return err
	}
	res, err := exec.ExecContext(ctx, saveDeliverySQL,
		string(d.Status),
		d.ErrorCode,
		d.Attempts,
		d.NextAttemptAt,
		d.QueueAfter,
		d.LeaseKey,
		nullTimeArg(d.LeaseUntil),
		d.UpdatedAt,
		d.ID,
		leaseKey,
	)
	if err != nil {
		return fmt.Errorf("adapter: 保存投递 %d 失败: %w", d.ID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("adapter: 读取投递 %d 更新的影响行数失败: %w", d.ID, err)
	}
	if affected == 0 {
		return notification.ErrLeaseLost
	}
	return nil
}

// CloseAttempt 关闭指定 (delivery_id, attempt_no) 的进行中尝试。
//
// 走生成的 FinishDeliveryAttempt：`WHERE status='processing'` 保证重复收口
// 不会覆盖已有终态（0 行视为幂等命中，返回 nil）；finished_at 取 DB 时钟，
// 与 created_at 的时钟来源一致。
func (r *NotificationDeliveryRepo) CloseAttempt(ctx context.Context, l *notification.AttemptLog) error {
	if l == nil {
		return errors.New("adapter: 尝试日志不能为 nil")
	}
	if l.DeliveryID == 0 || l.AttemptNo == 0 {
		return errors.New("adapter: 尝试日志的 delivery_id / attempt_no 不能为 0")
	}
	_, q, err := r.execer(ctx)
	if err != nil {
		return err
	}
	if _, err := q.FinishDeliveryAttempt(ctx, dbgen.FinishDeliveryAttemptParams{
		Status:     string(l.Status),
		ErrorCode:  l.ErrorCode,
		DurationMs: l.DurationMS,
		DeliveryID: l.DeliveryID,
		AttemptNo:  l.AttemptNo,
	}); err != nil {
		return fmt.Errorf("adapter: 关闭投递 %d 的第 %d 次尝试失败: %w", l.DeliveryID, l.AttemptNo, err)
	}
	return nil
}

// ListExpiredLeases 扫描 processing 且租约已到期的任务。
//
// `now` 由域注入（可推进时钟），不用 DB 的 CURRENT_TIMESTAMP：回收的单测
// 需要在不 sleep 的情况下越过租约截止时间。limit 封顶单轮回收量。
func (r *NotificationDeliveryRepo) ListExpiredLeases(
	ctx context.Context, now time.Time, limit uint32,
) ([]*notification.Delivery, error) {
	if now.IsZero() {
		return nil, errors.New("adapter: 扫描时间不能为零值")
	}
	if limit == 0 {
		return []*notification.Delivery{}, nil
	}
	exec, _, err := r.execer(ctx)
	if err != nil {
		return nil, err
	}
	// MySQL 的 LIMIT 参数是 32 位有符号；超出上限只可能来自调用方误传，
	// 截断到 MaxInt32 不会改变「单轮回收上限」的语义。
	bounded := int64(limit)
	if bounded > math.MaxInt32 {
		bounded = math.MaxInt32
	}
	rows, err := exec.QueryContext(ctx, selectExpiredLeasesSQL, now, bounded)
	if err != nil {
		return nil, fmt.Errorf("adapter: 扫描过期租约失败: %w", err)
	}
	defer rows.Close()

	out := make([]*notification.Delivery, 0)
	for rows.Next() {
		row, scanErr := scanNotificationDeliveryRow(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("adapter: 扫描过期租约行失败: %w", scanErr)
		}
		out = append(out, toNotificationDelivery(row))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历过期租约结果集失败: %w", err)
	}
	return out, nil
}

// execer 返回「当前应当使用的连接与 Queries」：有事务作用域就用事务的。
func (r *NotificationDeliveryRepo) execer(ctx context.Context) (sqlExecer, *dbgen.Queries, error) {
	if s := scopeFrom(ctx); s != nil {
		if s.tx == nil || s.q == nil {
			return nil, nil, errors.New("adapter: 事务作用域里的连接或 Queries 为 nil")
		}
		return s.tx, s.q, nil
	}
	if r == nil || r.db == nil || r.q == nil {
		return nil, nil, errNotificationAdapterNotReady
	}
	return r.db, r.q, nil
}

// claimOneDueDelivery 在给定事务上完成「选行 + 写租约 + 写尝试日志」。
func claimOneDueDelivery(
	ctx context.Context, exec sqlExecer, q *dbgen.Queries,
	leaseKey string, now time.Time, ttl time.Duration,
) (*notification.Delivery, error) {
	row, err := queryDueDelivery(ctx, exec, now)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notification.ErrNoDueDelivery
		}
		return nil, fmt.Errorf("adapter: 选取到期投递失败: %w", err)
	}
	if row.Attempts == ^uint32(0) {
		// 理论不可达（域有重试上限）；溢出回绕会绕过上限。
		return nil, fmt.Errorf("adapter: 投递 %d 的 attempts 已溢出", row.ID)
	}
	leaseUntil := now.Add(ttl)
	res, err := exec.ExecContext(ctx, claimDeliverySQL, leaseKey, leaseUntil, now, row.ID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 写入投递 %d 的租约失败: %w", row.ID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取投递 %d 领取的影响行数失败: %w", row.ID, err)
	}
	if affected == 0 {
		// FOR UPDATE 下不应发生；保守返回「无到期任务」，让调度器下一轮重试。
		return nil, notification.ErrNoDueDelivery
	}
	newAttempt := row.Attempts + 1
	if _, err := q.InsertDeliveryAttempt(ctx, dbgen.InsertDeliveryAttemptParams{
		DeliveryID: row.ID,
		AttemptNo:  newAttempt,
	}); err != nil {
		// 唯一键冲突只可能来自 attempt_no 算错（实现缺陷），必须暴露而非吞掉。
		return nil, fmt.Errorf("adapter: 写入投递 %d 的第 %d 次尝试日志失败: %w", row.ID, newAttempt, err)
	}
	row.Status = string(notification.DeliveryProcessing)
	row.Attempts = newAttempt
	row.LeaseKey = leaseKey
	row.LeaseUntil = sql.NullTime{Time: leaseUntil, Valid: true}
	row.ErrorCode = ""
	row.UpdatedAt = now
	return toNotificationDelivery(row), nil
}

// readExistingDelivery 在唯一键冲突后回读既有投递。
//
// 先按 request_key、再按 (recipient_id, channel)：两个唯一键都可能命中，
// 而「同一发送请求重试不变」的 request_key 是更强的身份标识。
func readExistingDelivery(
	ctx context.Context, exec sqlExecer, d *notification.Delivery,
) (*notification.Delivery, error) {
	row, err := queryDeliveryBySQL(ctx, exec, selectDeliveryByRequestKeySQL, d.RequestKey)
	if err == nil {
		return toNotificationDelivery(row), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("adapter: 按 request_key 回读既有投递失败: %w", err)
	}
	row, err = queryDeliveryBySQL(ctx, exec, selectDeliveryByRecipientChannelSQL,
		d.RecipientID, string(d.Channel))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 唯一键冲突却读不到行，说明存在数据异常或并发删除；
			// 不能伪造一行返回，否则调用方会拿错误的 ID 继续流程。
			return nil, fmt.Errorf(
				"adapter: 投递唯一键冲突但按 request_key / (recipient_id, channel) 均读不到既有行: %w",
				notification.ErrDeliveryExists)
		}
		return nil, fmt.Errorf("adapter: 按接收对象与渠道回读既有投递失败: %w", err)
	}
	return toNotificationDelivery(row), nil
}

// queryDeliveryByID 按主键读一行（不加锁）。
func queryDeliveryByID(ctx context.Context, exec sqlExecer, id uint64) (*notificationDeliveryRow, error) {
	return queryDeliveryBySQL(ctx, exec, selectDeliveryByIDSQL, id)
}

// queryDueDelivery 选取并锁定一条到期投递。
func queryDueDelivery(ctx context.Context, exec sqlExecer, now time.Time) (*notificationDeliveryRow, error) {
	return queryDeliveryBySQL(ctx, exec, selectDueDeliverySQL, now, now)
}

// queryDeliveryBySQL 执行一条返回完整投递行的查询。
func queryDeliveryBySQL(
	ctx context.Context, exec sqlExecer, query string, args ...any,
) (*notificationDeliveryRow, error) {
	return scanNotificationDeliveryRow(exec.QueryRowContext(ctx, query, args...))
}

// ─────────────────────────────────────────────────────────────
// 通知模板
// ─────────────────────────────────────────────────────────────

// NotificationTemplateRepo 把 `dbgen.Queries` 适配成
// `notification.TemplateRepository`。
//
// 只读取模板：解析（按渠道选模板、判定启用）与渲染由域服务负责。
// `GetByCode` **不过滤 is_enabled**——停用模板也要能读到，否则「模板存在但
// 停用」会被误报成「不存在」，运营排查方向就错了。
type NotificationTemplateRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewNotificationTemplateRepo 构造模板仓储适配器；nil DB 直接拒绝。
func NewNotificationTemplateRepo(db *sql.DB) (*NotificationTemplateRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &NotificationTemplateRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：适配器必须真的满足 notification 的模板仓储契约。
var _ notification.TemplateRepository = (*NotificationTemplateRepo)(nil)

// GetByCode 按渠道 + 编码读取模板（含停用）。
//
// 无行返回 ErrTemplateNotFound 哨兵；按 `(channel, code)` 精确查找，
// 不跨渠道兜底（短信模板拿去发邮件会得到一份没有主题的正文）。
func (r *NotificationTemplateRepo) GetByCode(
	ctx context.Context, channel notification.Channel, code string,
) (*notification.Template, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.GetTemplateByKey(ctx, dbgen.GetTemplateByKeyParams{
		Channel: string(channel),
		Code:    code,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notification.ErrTemplateNotFound
		}
		return nil, fmt.Errorf("adapter: 读取模板 %s/%s 失败: %w", channel, code, err)
	}
	return newNotificationTemplate(
		row.ID, row.Channel, row.Code, row.Name, row.Description, row.Audience,
		nullStringPtr(row.SceneCode), nullStringPtr(row.Subject), row.Content,
		jsonOrEmpty(row.VariablesJson), jsonOrEmpty(row.ProviderVariablesJson),
		nullStringPtr(row.ProviderTemplateID),
		row.IsEnabled != 0, row.IsCustom != 0, row.SortOrder,
	)
}

// ListEnabledForScene 返回某受众某场景某渠道下启用的模板，
// 按 sort_order 升序、同序以 code 升序（候选顺序必须确定）。
//
// 生成的 ListTemplatesByScene 不内联 channel / is_enabled 过滤（管理端审核
// 场景绑定时需要看到停用模板），因此在这里过滤——发送路径只允许启用模板，
// 且**不跨渠道**挑选。
func (r *NotificationTemplateRepo) ListEnabledForScene(
	ctx context.Context, audience notification.Audience, sceneCode string, channel notification.Channel,
) ([]*notification.Template, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListTemplatesByScene(ctx, dbgen.ListTemplatesBySceneParams{
		Audience:  string(audience),
		SceneCode: sceneCode,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取场景 %s 的模板失败: %w", sceneCode, err)
	}
	return toNotificationSceneTemplates(rows, channel)
}

// queries 返回「当前应当使用的 Queries」：有事务作用域就用事务的。
func (r *NotificationTemplateRepo) queries(ctx context.Context) (*dbgen.Queries, error) {
	if s := scopeFrom(ctx); s != nil {
		if s.q == nil {
			return nil, errors.New("adapter: 事务作用域里的 Queries 为 nil")
		}
		return s.q, nil
	}
	if r == nil || r.q == nil {
		return nil, errNotificationAdapterNotReady
	}
	return r.q, nil
}

// toNotificationSceneTemplates 过滤并排序场景模板候选。
//
// 过滤 channel 与 is_enabled 是适配器的契约义务；排序在 Go 侧再做一次稳定排序，
// 不依赖数据库的排序（同 sort_order 时 DB 顺序不可依赖）。
func toNotificationSceneTemplates(
	rows []dbgen.ListTemplatesBySceneRow, channel notification.Channel,
) ([]*notification.Template, error) {
	out := make([]*notification.Template, 0, len(rows))
	for i := range rows {
		if notification.Channel(rows[i].Channel) != channel {
			continue
		}
		if rows[i].IsEnabled == 0 {
			continue
		}
		t, err := newNotificationTemplate(
			rows[i].ID, rows[i].Channel, rows[i].Code, rows[i].Name, "", rows[i].Audience,
			nullStringPtr(rows[i].SceneCode), nullStringPtr(rows[i].Subject), rows[i].Content,
			jsonOrEmpty(rows[i].VariablesJson), jsonOrEmpty(rows[i].ProviderVariablesJson),
			nullStringPtr(rows[i].ProviderTemplateID),
			true, rows[i].IsCustom != 0, rows[i].SortOrder,
		)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SortOrder != out[j].SortOrder {
			return out[i].SortOrder < out[j].SortOrder
		}
		return out[i].Code < out[j].Code
	})
	return out, nil
}

// newNotificationTemplate 组装域模板模型。
//
// `description` 在 ListTemplatesByScene 的行里没有该列，调用方传空串；
// 域校验允许描述为空。variables_json / provider_variables_json 的解析交给域
// （变量名合法性属于领域规则），这里只负责解码与类型搬运。
func newNotificationTemplate(
	id uint64, channel, code, name, description, audience string,
	sceneCode, subject *string, content string,
	variablesRaw, providerVariablesRaw []byte,
	providerTemplateID *string, enabled, custom bool, sortOrder uint32,
) (*notification.Template, error) {
	variables, err := notification.ParseTemplateVariables(variablesRaw)
	if err != nil {
		return nil, fmt.Errorf("adapter: 模板 %s/%s 的变量声明非法: %w", channel, code, err)
	}
	providerVariables, err := decodeProviderVariables(providerVariablesRaw)
	if err != nil {
		return nil, fmt.Errorf("adapter: 模板 %s/%s 的供应商变量映射非法: %w", channel, code, err)
	}
	return &notification.Template{
		ID:                 id,
		Channel:            notification.Channel(channel),
		Code:               code,
		Name:               name,
		Description:        description,
		Audience:           notification.Audience(audience),
		SceneCode:          sceneCode,
		Subject:            subject,
		Content:            content,
		Variables:          variables,
		ProviderVariables:  providerVariables,
		ProviderTemplateID: providerTemplateID,
		Enabled:            enabled,
		Custom:             custom,
		SortOrder:          sortOrder,
	}, nil
}

// decodeProviderVariables 把 provider_variables_json 解成「模板变量 → 供应商变量」。
//
// 空字节与 JSON `null` 都表示「没有映射」，返回 nil；其它非对象类型属于
// 数据异常，报错而不是静默忽略（否则短信会带着未映射的变量发出去）。
func decodeProviderVariables(raw []byte) (map[string]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("provider_variables_json 必须是字符串映射: %w", err)
	}
	if len(m) == 0 {
		return nil, nil
	}
	return m, nil
}

// ─────────────────────────────────────────────────────────────
// 行 → 域模型
// ─────────────────────────────────────────────────────────────

// notificationDeliveryRow 是投递任务行的扫描目标。
//
// 列顺序必须与 notificationDeliveryColumns 逐列一致；扫描与 SQL 共用同一常量。
type notificationDeliveryRow struct {
	ID               uint64
	RecipientID      uint64
	RequestKey       string
	Channel          string
	ChannelName      string
	PayloadEncrypted string
	Status           string
	Attempts         uint32
	NextAttemptAt    time.Time
	QueueAfter       time.Time
	LeaseKey         string
	LeaseUntil       sql.NullTime
	ErrorCode        string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// scanNotificationDeliveryRow 按 notificationDeliveryColumns 的列序扫描一行。
func scanNotificationDeliveryRow(scanner interface{ Scan(dest ...any) error }) (*notificationDeliveryRow, error) {
	var row notificationDeliveryRow
	if err := scanner.Scan(
		&row.ID,
		&row.RecipientID,
		&row.RequestKey,
		&row.Channel,
		&row.ChannelName,
		&row.PayloadEncrypted,
		&row.Status,
		&row.Attempts,
		&row.NextAttemptAt,
		&row.QueueAfter,
		&row.LeaseKey,
		&row.LeaseUntil,
		&row.ErrorCode,
		&row.CreatedAt,
		&row.UpdatedAt,
	); err != nil {
		return nil, err
	}
	return &row, nil
}

// toNotificationDelivery 把扫描行转成域模型；只搬运，不做业务判断。
//
// `lease_until` 是 NULL 语义（空闲）而不是零值时刻：NULL → nil 指针，
// 否则域校验会把空闲投递误判成「持有无效租约」。
func toNotificationDelivery(row *notificationDeliveryRow) *notification.Delivery {
	if row == nil {
		return nil
	}
	return &notification.Delivery{
		ID:               row.ID,
		RecipientID:      row.RecipientID,
		RequestKey:       row.RequestKey,
		Channel:          notification.Channel(row.Channel),
		ChannelName:      row.ChannelName,
		PayloadEncrypted: row.PayloadEncrypted,
		Status:           notification.DeliveryStatus(row.Status),
		Attempts:         row.Attempts,
		NextAttemptAt:    row.NextAttemptAt,
		QueueAfter:       row.QueueAfter,
		LeaseKey:         row.LeaseKey,
		LeaseUntil:       nullTimePtr(row.LeaseUntil),
		ErrorCode:        row.ErrorCode,
		CreatedAt:        row.CreatedAt,
		UpdatedAt:        row.UpdatedAt,
	}
}

// ─────────────────────────────────────────────────────────────
// SQL（手写补齐）
// ─────────────────────────────────────────────────────────────

// notificationDeliveryColumns 是投递行的列清单；
// scanNotificationDeliveryRow 必须与之逐列同序。
const notificationDeliveryColumns = `id, recipient_id, request_key, channel, channel_name,
       payload_encrypted, status, attempts, next_attempt_at, queue_after,
       lease_key, lease_until, error_code, created_at, updated_at`

const selectDeliveryByIDSQL = `
SELECT ` + notificationDeliveryColumns + `
FROM notification_message_deliveries
WHERE id = ?`

// 回读查询用 FOR UPDATE：调用方通常在业务事务内，REPEATABLE READ 的一致性读
// 可能看不到刚由其它连接提交的冲突行。
const selectDeliveryByRequestKeySQL = `
SELECT ` + notificationDeliveryColumns + `
FROM notification_message_deliveries
WHERE request_key = ?
FOR UPDATE`

const selectDeliveryByRecipientChannelSQL = `
SELECT ` + notificationDeliveryColumns + `
FROM notification_message_deliveries
WHERE recipient_id = ? AND channel = ?
FOR UPDATE`

// selectDueDeliverySQL 是一次原子领取的第一步：按到期时间取最早一条并加锁。
// SKIP LOCKED 让多 worker 并发时直接跳过已被别人锁住的行，而不是排队等锁。
const selectDueDeliverySQL = `
SELECT ` + notificationDeliveryColumns + `
FROM notification_message_deliveries
WHERE status = 'pending'
  AND next_attempt_at <= ?
  AND queue_after <= ?
ORDER BY next_attempt_at, id
LIMIT 1
FOR UPDATE SKIP LOCKED`

// claimDeliverySQL 是领取裁决：只有仍是 pending 的行能被置为 processing。
// attempts 在这里 +1（DB 与域对象同步），并清空上一次的错误码。
const claimDeliverySQL = `
UPDATE notification_message_deliveries
SET status      = 'processing',
    lease_key   = ?,
    lease_until = ?,
    attempts    = attempts + 1,
    error_code  = '',
    updated_at  = ?
WHERE id = ?
  AND status = 'pending'`

// saveDeliverySQL 以 lease_key 为栅栏写入域对象的状态。
//
// 刻意**不**含 `lease_until >= now`：过期租约回收要保存的正是过期行；
// 也**不**做 attempts+1：领取阶段已经自增，这里按域对象原样写入。
const saveDeliverySQL = `
UPDATE notification_message_deliveries
SET status          = ?,
    error_code      = ?,
    attempts        = ?,
    next_attempt_at = ?,
    queue_after     = ?,
    lease_key       = ?,
    lease_until     = ?,
    updated_at      = ?
WHERE id = ?
  AND lease_key = ?`

// selectExpiredLeasesSQL 扫描租约已到期的 processing 行。
// lease_until IS NULL 的行不是「过期租约」而是数据异常，交给域层按形状校验拒绝。
const selectExpiredLeasesSQL = `
SELECT ` + notificationDeliveryColumns + `
FROM notification_message_deliveries
WHERE status = 'processing'
  AND lease_until IS NOT NULL
  AND lease_until <= ?
ORDER BY id
LIMIT ?`
