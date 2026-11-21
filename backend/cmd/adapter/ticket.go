package adapter

// ticket 域仓储适配器：工单聚合与回复。
//
// # 域契约
//
// `ticket.Repository`（internal/ticket/service.go:32）有 8 个方法：
// InsertTicket / GetTicket / InsertReply / GetReply / AdvanceStatus / Assign /
// RecallReply / Reopen。接口**没有 InTx**，因此本文件不提供事务开启；但所有读写仍经过
// `queries` / `executor` 选择执行面——若调用方已在同一 ctx 上挂了事务作用域
// （例如另一个域用 InTx 包住「写工单 + 写审计」），这里的语句会走同一事务，
// 不会在别人事务中途另开连接提交。
//
// 另实现 `ticket.Reader`（internal/ticket/http.go:90）的四个只读方法：
// GetTicket / ListTicketsByUser / ListTicketsForAdmin / ListReplies。
// 它们全部走 sqlc 生成物，`cmd/api/routes.go` 的 ticketReader 只是转发，
// 不再有「装配缺口」错误桩——否则路由表标 wired=true 却返回 500。
//
// # 为什么有手写 SQL
//
// 下面三处用 sqlc 生成物表达不了（或语义不符），因此手写：
//
//  1. **InsertReply**：生成物是**无条件** INSERT。契约要求适配器在写入语句
//     内部原子地拒绝已关闭工单（service.go:27-31）——先读状态再插入，两步之间
//     的关闭会让工单在关闭后又长出一条回复，且时间戳晚于关闭时间，审计无法
//     判断谁错。这里用 `INSERT … SELECT … FROM tickets WHERE id=? AND status<>3`，
//     受影响行数为 0 即返回 ticket.ErrTicketClosed。
//  2. **Assign**：生成物里没有任何写 assignee_id 的语句。用单条 CAS UPDATE
//     补齐：`WHERE id=? AND status=期望旧值`。
//  3. **RecallReply**：生成物 `RecallReply` 的 SQL 是
//     `recalled_at = CURRENT_TIMESTAMP(3)`，不接受域时钟（接口签名带 `at`）。
//     手写语句**保留 operator 条件**（`user_id = ?`，只能撤回自己的回复）
//     并把 `recalled_at` 绑定到域时钟。
//
// 其余一律走 sqlc 生成函数（函数名/参数名照抄，未做任何猜测）。
// 单条回复读取与重开（GetReply / Reopen）也已切到生成物 `GetReplyByID` /
// `ReopenTicket`——本地 SQL 副本与真源会各自演进，漂移时编译与单测全绿，
// 只有真库行为不同。项目允许 sqlc + 手写 SQL，禁止的是 ORM 和「同一语句两份真源」。
//
// # 并发
//
// AdvanceStatus / Assign / RecallReply 都是**条件更新**，以受影响行数回报
// CAS 结果：0 = 前置状态已变（或不是本人/已召回），由 service 翻译成业务错误。
// 适配器不盲重试、不覆盖别人的状态迁移。
//
// # 金额 / 时间 / 可空列
//
//   - 本域没有金额列，无可搬运。
//   - 时间列由 sqlc 按 DATETIME(3) 生成 `time.Time` / `sql.NullTime`，原样搬运，
//     **不做任何时区换算**。tickets.created_at / updated_at 旧库可空：读路径按
//     域模型注释（model.go:284-286）把 NULL 映射成零值时间，不伪造成某个时刻。
//   - nullable BIGINT UNSIGNED 由 sqlc 生成 `sql.NullInt64`；转成域模型时按
//     `*uint64`（ServiceID / AssigneeID / QuoteReplyID），NULL 保持 nil。
//   - attachments 是 JSON 列：读路径接受新规范的 `url`/`size_bytes`，同时接受
//     旧库真实存在的 `path`/`size`（迁移表 ticket_replies 为 MIGRATE，历史行必须
//     可读）；写路径统一落 `name`/`url`/`size_bytes`。该列只存元数据，不存二进制。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/ticket"
)

// errTicketAdapterNotReady 是零值适配器（绕过构造函数）调用任何方法时的错误。
//
// 把「装配错误」报成普通 error 而不是让 nil 指针 panic：panic 在 HTTP
// handler 里会被兜底成 500，把装配问题伪装成「服务端 bug」。
var errTicketAdapterNotReady = errors.New(
	"adapter: ticket 仓储适配器未初始化（请用 NewTicketRepo 构造）")

// errTicketScopeQueriesNil 表示事务作用域存在但没有 Queries。
var errTicketScopeQueriesNil = errors.New("adapter: ticket 事务作用域里的 Queries 为 nil")

// errTicketScopeTxNil 表示事务作用域存在但没有事务句柄。
//
// 此时**禁止**回落 `*sql.DB`：写操作会脱离事务，而调用方以为它在事务里。
var errTicketScopeTxNil = errors.New("adapter: ticket 事务作用域里的 tx 为 nil")

// ticketStore 是连接与 sqlc Queries 的载体。
type ticketStore struct {
	db *sql.DB
	q  *dbgen.Queries
}

// ticketExecer 是手写 SQL 需要的最小执行面：`*sql.DB` 与 `*sql.Tx` 都满足。
type ticketExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// TicketRepo 把 `dbgen.Queries` 适配成 `ticket.Repository`。
//
// **只做形状转换与执行面选择**：状态能否迁移、谁能操作、关闭原因是否合法
// 全部由 ticket 域判定；本文件不做业务裁决。
type TicketRepo struct {
	store ticketStore
}

// NewTicketRepo 构造工单仓储适配器；nil DB 直接拒绝（fail-closed）。
//
// 需要 `*sql.DB`（而不只是 Queries）是为了在手写 SQL 与 sqlc 查询之间共用
// 同一连接，并在 ctx 上已存在事务作用域时复用该事务。
func NewTicketRepo(db *sql.DB) (*TicketRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &TicketRepo{store: ticketStore{db: db, q: dbgen.New(db)}}, nil
}

// 编译期断言：本适配器满足 ticket 的仓储契约（漏方法/签名漂移在编译期暴露）。
var _ ticket.Repository = (*TicketRepo)(nil)

// ready 报告适配器是否已经过构造函数装配。
func (r *TicketRepo) ready() bool {
	return r != nil && r.store.db != nil && r.store.q != nil
}

// queries 返回「当前应当使用的 Queries」：有事务作用域就用事务内的。
//
// 所有走 sqlc 生成物的方法都必须经过它，否则事务绑定失效。
func (r *TicketRepo) queries(ctx context.Context) (*dbgen.Queries, error) {
	if s := scopeFrom(ctx); s != nil {
		if s.q == nil {
			return nil, errTicketScopeQueriesNil
		}
		return s.q, nil
	}
	if !r.ready() {
		return nil, errTicketAdapterNotReady
	}
	return r.store.q, nil
}

// executor 返回手写 SQL 的执行器：事务作用域优先，否则用 DB。
func (r *TicketRepo) executor(ctx context.Context) (ticketExecer, error) {
	if s := scopeFrom(ctx); s != nil {
		if s.tx == nil {
			return nil, errTicketScopeTxNil
		}
		return s.tx, nil
	}
	if !r.ready() {
		return nil, errTicketAdapterNotReady
	}
	return r.store.db, nil
}

// ─────────────────────────────────────────────────────────────
// 手写 SQL（列清单照抄 db/gen/ticket.sql.go，禁止本地增删列）
// ─────────────────────────────────────────────────────────────

// ticketInsertReplySQL 是**带关闭守卫**的插入。
//
// `SELECT … FROM tickets WHERE id=? AND status <> 3` 让「工单不存在」与
// 「工单已关闭」都落成 0 行；调用方（ticket.Service.Reply）在调用前已用
// GetTicket 确认过存在性，因此 0 行一律按 ErrTicketClosed 解释。
// 关闭来源（close_reason=3）比较用字面量 3 与迁移 CHECK 一致。
const ticketInsertReplySQL = `
INSERT INTO ticket_replies (ticket_id, user_id, content, is_staff, attachments, quote_reply_id)
SELECT ?, ?, ?, ?, ?, ?
FROM tickets
WHERE id = ? AND status <> 3`

// ticketAssignSQL 是 CAS 指派：状态必须仍是调用方读到的旧值。
//
// 显式写 updated_at：改派给同一人时 assignee_id 不变，MySQL 默认返回
// **变更行数**（不是匹配行数），靠时间列变化保证「真的写入」被计数。
// 即便如此仍有同一毫秒内重复指派的可能性，因此 0 行时再确认一次后置状态
// （见 ticketAssignAlreadyAppliedSQL），避免把「无变化」误报成并发冲突。
const ticketAssignSQL = `
UPDATE tickets
SET assignee_id = ?, status = ?, updated_at = CURRENT_TIMESTAMP(3)
WHERE id = ? AND status = ?`

// ticketAssignAlreadyAppliedSQL 确认「期望的后置状态是否已经成立」。
//
// 只在 UPDATE 返回 0 行时执行：若 id/status/assignee 都已是目标值，说明
// 这次指派是幂等重放，不是 CAS 失败。
const ticketAssignAlreadyAppliedSQL = `
SELECT COUNT(*)
FROM tickets
WHERE id = ? AND status = ? AND assignee_id = ?`

// ticketRecallReplySQL 软撤回**本人**回复。
//
// `user_id = ?` 是越权防线（只能撤回自己的），`recalled_at IS NULL` 保证重复
// 撤回是 0 行而不是刷新时间戳。时间绑定域时钟而非 CURRENT_TIMESTAMP：
// 接口签名带 at，单测用固定时钟时行为必须可复现。
const ticketRecallReplySQL = `
UPDATE ticket_replies
SET recalled_at = ?
WHERE id = ? AND user_id = ? AND recalled_at IS NULL`

// 重开（closed → open）**没有**本地 SQL 常量：它已由 sqlc 生成
// （`db/queries/ticket/ticket.sql` 的 `ReopenTicket` → `dbgen.Queries.ReopenTicket`），
// 直接调用生成函数。SQL 的唯一真源必须留在 `db/queries`——本地副本会与它
// 各自演进，而两者漂移时编译与单测全绿，只有真库行为不同。
//
// 语义要点（供读调用点的人参考，不构成第二真源）：
//   - **必须同时清空 close_reason**：域模型 `Ticket.Validate` 拒绝「未关闭却带
//     关闭原因」，留着它会让按 close_reason 的统计把一张 open 工单算成已关闭。
//     `status = 3` 在 WHERE 里是 CAS 期望旧值，0 行即前置状态已变。
//   - 目标状态固定为 0（open），不由调用方传：关闭前的中间状态没有保存，
//     猜一个会让「谁在处理」凭空出现。

// ─────────────────────────────────────────────────────────────
// Repository 实现
// ─────────────────────────────────────────────────────────────

// InsertTicket 写入工单并返回新 ID。
//
// status / close_reason 不写入（列默认 0 / NULL），created_at / updated_at 也
// 走列默认值：DB 时钟是审计时间的真源，sqlc 查询有意不接收它们（见
// db/gen/ticket.sql.go:200-203）。域模型里的时刻只用于内存校验，不回写。
func (r *TicketRepo) InsertTicket(ctx context.Context, t *ticket.Ticket) (uint64, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return 0, err
	}
	if t == nil {
		return 0, errors.New("adapter: 工单不能为 nil")
	}
	serviceID, err := ticketU64PtrToNull(t.ServiceID)
	if err != nil {
		return 0, fmt.Errorf("adapter: 工单 service_id 无法落库: %w", err)
	}
	assigneeID, err := ticketU64PtrToNull(t.AssigneeID)
	if err != nil {
		return 0, fmt.Errorf("adapter: 工单 assignee_id 无法落库: %w", err)
	}
	res, err := q.InsertTicket(ctx, dbgen.InsertTicketParams{
		UserID:     t.UserID,
		Department: t.Department,
		Subject:    t.Subject,
		Priority:   ticketPriorityToDB(uint8(t.Priority)),
		ServiceID:  serviceID,
		AssigneeID: assigneeID,
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 插入工单失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取工单自增 ID 失败: %w", err)
	}
	if id <= 0 {
		return 0, fmt.Errorf("adapter: 插入工单后得到非法自增 ID %d", id)
	}
	return uint64(id), nil
}

// GetTicket 按主键读工单（不加锁，仅用于展示）。
//
// 若要基于读到的 status 做 CAS，调用方必须自己在事务内改用
// GetTicketForUpdate——本接口没有暴露行锁读（域契约只有 GetTicket），
// 若将来需要「行锁 + 校验 + 迁移」的原子序列，须先扩展域接口。
func (r *TicketRepo) GetTicket(ctx context.Context, id uint64) (*ticket.Ticket, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.GetTicketByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ticket.ErrTicketNotFound
		}
		return nil, fmt.Errorf("adapter: 读取工单 %d 失败: %w", id, err)
	}
	return ticketFromRow(&row)
}

// ListTicketsByUser 分页列出某会员的工单，并返回同一过滤条件下的总数。
//
// userID 只认入参：`ListQuery.UserID` 的文档写的是「仅管理端使用」，客户端
// 若误传也不改变查询范围——身份由访问令牌决定（见 internal/ticket/http.go
// 客户端列表对 user_id 查询参数的显式拒绝）。
//
// 列表与总数必须同过滤条件（ticket.sql 的注释明确要求），否则会出现
// 「列表有 3 页、总数只有 1 页」的分页错位。这里把参数只构造一次。
func (r *TicketRepo) ListTicketsByUser(
	ctx context.Context, userID uint64, q ticket.ListQuery,
) ([]ticket.Ticket, int64, error) {
	if userID == 0 {
		// 0 在域里没有「合法会员」语义，查它会静默返回空列表。
		return nil, 0, errors.New("adapter: 会员端工单列表的 user_id 不能为 0")
	}
	status, err := ticketStatusFilter(q.Status)
	if err != nil {
		return nil, 0, err
	}
	limit, offset, err := ticketPageArgs(q)
	if err != nil {
		return nil, 0, err
	}

	qs, err := r.queries(ctx)
	if err != nil {
		return nil, 0, err
	}
	total, err := qs.CountTicketsByUser(ctx, dbgen.CountTicketsByUserParams{
		UserID: userID,
		Status: status,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计会员 %d 的工单数失败: %w", userID, err)
	}
	if total == 0 {
		// 空切片而不是 nil：JSON 的 `[]` 与 `null` 对前端是两种形状。
		return []ticket.Ticket{}, 0, nil
	}
	rows, err := qs.ListTicketsByUser(ctx, dbgen.ListTicketsByUserParams{
		UserID: userID,
		Status: status,
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询会员 %d 的工单失败: %w", userID, err)
	}
	out, err := ticketRowsToDomain(rows)
	if err != nil {
		return nil, 0, err
	}
	// 计数与查询不在同一事务里：并发写入会让 total 与 items 短暂不一致。
	// 这是分页接口的常规取舍（列表本身也会随翻页变化），因此不做额外快照。
	return out, total, nil
}

// ListTicketsForAdmin 分页列出管理端可见的工单，并返回同一过滤条件下的总数。
//
// user_id / status 均为可选（nil = 不过滤）：管理端默认看到含已关闭的全站工单。
// 过滤条件只构造一次并同时用于计数与列表，避免两处漂移。
func (r *TicketRepo) ListTicketsForAdmin(
	ctx context.Context, q ticket.ListQuery,
) ([]ticket.Ticket, int64, error) {
	status, err := ticketStatusFilter(q.Status)
	if err != nil {
		return nil, 0, err
	}
	userID, err := ticketU64PtrToNull(q.UserID)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 管理端工单列表的 user_id 无法安全传给驱动: %w", err)
	}
	limit, offset, err := ticketPageArgs(q)
	if err != nil {
		return nil, 0, err
	}

	qs, err := r.queries(ctx)
	if err != nil {
		return nil, 0, err
	}
	// CountTicketsForAdmin 与 ListTicketsForAdmin 的 WHERE 逐字一致（见 ticket.sql）。
	total, err := qs.CountTicketsForAdmin(ctx, dbgen.CountTicketsForAdminParams{
		UserID: userID,
		Status: status,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计管理端工单数失败: %w", err)
	}
	if total == 0 {
		return []ticket.Ticket{}, 0, nil
	}
	rows, err := qs.ListTicketsForAdmin(ctx, dbgen.ListTicketsForAdminParams{
		UserID: userID,
		Status: status,
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询管理端工单失败: %w", err)
	}
	out, err := ticketRowsToDomain(rows)
	if err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// ListReplies 读取工单的完整会话流（created_at 升序，id 作次级键）。
//
// 已召回的回复照样返回：DTO 层负责把正文隐藏成 null，但总数与历史位置保持
// 稳定，审计也能看到召回痕迹（ticket.sql 的注释明确说明）。
// 不校验工单是否存在：不存在的工单没有回复，返回空切片即可；可见性由
// handler 的 loadVisible 先行判定（它已经读过工单）。
func (r *TicketRepo) ListReplies(ctx context.Context, ticketID uint64) ([]ticket.Reply, error) {
	if ticketID == 0 {
		return nil, errors.New("adapter: 读取回复时工单 ID 不能为 0")
	}
	qs, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := qs.ListRepliesByTicket(ctx, ticketID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取工单 %d 的回复失败: %w", ticketID, err)
	}
	out := make([]ticket.Reply, 0, len(rows))
	for i := range rows {
		reply, convErr := ticketReplyFromRow(&rows[i])
		if convErr != nil {
			return nil, convErr
		}
		out = append(out, *reply)
	}
	return out, nil
}

// ticketRowsToDomain 批量做行 → 域模型转换。
//
// 任何一行转换失败都整体失败：跳过脏行会让「工单列表少了一条」这种问题
// 无声无息地存在，而列表页也没有逐行报错的通道。
func ticketRowsToDomain(rows []dbgen.Ticket) ([]ticket.Ticket, error) {
	out := make([]ticket.Ticket, 0, len(rows))
	for i := range rows {
		t, err := ticketFromRow(&rows[i])
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, nil
}

// ticketStatusFilter 把可选的状态过滤翻译成 SQL 参数（NULL = 不过滤）。
//
// 越界编码直接报错而不是夹紧：夹紧会让「按 closed 筛选」悄悄变成
// 「按 resolved 筛选」，运营看到的列表就与筛选条件不符。
func ticketStatusFilter(s *ticket.Status) (sql.NullInt16, error) {
	if s == nil {
		return sql.NullInt16{}, nil
	}
	if !s.Valid() {
		return sql.NullInt16{}, fmt.Errorf("adapter: 状态过滤值 %d 非法", uint8(*s))
	}
	return sql.NullInt16{Int16: int16(*s), Valid: true}, nil
}

// ticketPageArgs 校验分页参数。
//
// ListQuery 由 HTTP 层夹过上界，但适配器不能假设调用方守规矩：
// 负数 LIMIT/OFFSET 会被 MySQL 当成语法或巨大的无符号值，分页语义直接崩掉。
func ticketPageArgs(q ticket.ListQuery) (limit, offset int32, err error) {
	if q.Limit <= 0 {
		return 0, 0, fmt.Errorf("adapter: 工单列表 limit 必须为正数（当前 %d）", q.Limit)
	}
	if q.Offset < 0 {
		return 0, 0, fmt.Errorf("adapter: 工单列表 offset 不能为负（当前 %d）", q.Offset)
	}
	return q.Limit, q.Offset, nil
}

// InsertReply 追加回复；工单已关闭时原子地返回 ticket.ErrTicketClosed。
//
// 该哨兵来自「条件 INSERT 影响 0 行」，不是「先查后写」：见文件头与
// ticketInsertReplySQL 的说明。
func (r *TicketRepo) InsertReply(ctx context.Context, rep *ticket.Reply) (uint64, error) {
	ex, err := r.executor(ctx)
	if err != nil {
		return 0, err
	}
	if rep == nil {
		return 0, errors.New("adapter: 回复不能为 nil")
	}
	attachments, err := ticketAttachmentsToJSON(rep.Attachments)
	if err != nil {
		return 0, fmt.Errorf("adapter: 回复附件无法落库: %w", err)
	}
	quoteID, err := ticketU64PtrToNull(rep.QuoteReplyID)
	if err != nil {
		return 0, fmt.Errorf("adapter: 回复 quote_reply_id 无法落库: %w", err)
	}
	res, err := ex.ExecContext(ctx, ticketInsertReplySQL,
		rep.TicketID,
		rep.AuthorID,
		rep.Content,
		boolToUint8(rep.IsStaff),
		ticketJSONArg(attachments),
		quoteID,
		rep.TicketID,
	)
	if err != nil {
		return 0, fmt.Errorf("adapter: 插入回复失败: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取回复插入受影响行数失败: %w", err)
	}
	if affected == 0 {
		// 条件 INSERT 未命中：工单已关闭（存在性由调用方预先确认）。
		return 0, ticket.ErrTicketClosed
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取回复自增 ID 失败: %w", err)
	}
	if id <= 0 {
		return 0, fmt.Errorf("adapter: 插入回复后得到非法自增 ID %d", id)
	}
	return uint64(id), nil
}

// GetReply 按主键读回复；无行返回 ticket.ErrReplyNotFound。
func (r *TicketRepo) GetReply(ctx context.Context, id uint64) (*ticket.Reply, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.GetReplyByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ticket.ErrReplyNotFound
		}
		return nil, fmt.Errorf("adapter: 读取回复 %d 失败: %w", id, err)
	}
	return ticketReplyFromRow(&row)
}

// AdvanceStatus 以 CAS 方式迁移状态，返回受影响行数。
//
//   - 目标状态是 closed 时走 CloseTicket：同一语句写 status=3 与 close_reason，
//     并带 `status <> 3` 守卫；close_reason 必填（域服务按操作人身份映射，
//     见 ticket.closeReasonForRole）。
//   - 其余目标状态走 AdvanceTicketStatus：`WHERE id=? AND status=期望旧值`。
//
// 0 行表示工单不存在或状态已被并发修改；域服务据此报「刷新后重试」。
func (r *TicketRepo) AdvanceStatus(
	ctx context.Context, id uint64, from, to ticket.Status, reason *ticket.CloseReason,
) (int64, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return 0, err
	}
	if to == ticket.StatusClosed {
		if reason == nil {
			// 关闭来源是审计字段，缺了就无法区分 admin/client/auto。
			return 0, errors.New("adapter: 关闭工单必须提供 close_reason")
		}
		res, cerr := q.CloseTicket(ctx, dbgen.CloseTicketParams{
			CloseReason: sql.NullString{String: string(*reason), Valid: true},
			ID:          id,
			Status:      ticketStatusToDB(uint8(from)),
		})
		if cerr != nil {
			return 0, fmt.Errorf("adapter: 关闭工单 %d 失败: %w", id, cerr)
		}
		return ticketAffectedRows(res, id)
	}
	if reason != nil {
		// 非关闭迁移不允许携带关闭来源：静默丢弃会让审计字段凭空出现。
		return 0, errors.New("adapter: 非关闭的状态迁移不接受 close_reason")
	}
	res, err := q.AdvanceTicketStatus(ctx, dbgen.AdvanceTicketStatusParams{
		Status:   ticketStatusToDB(uint8(to)),
		ID:       id,
		Status_2: ticketStatusToDB(uint8(from)),
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 迁移工单 %d 状态失败: %w", id, err)
	}
	return ticketAffectedRows(res, id)
}

// Assign 指派客服并（必要时）推进状态；CAS 以 from 为期望旧值。
//
// 返回受影响行数。UPDATE 返回 0 时再确认一次后置状态：MySQL 默认按
// **变更行数**而非匹配行数返回，改派给同一人且状态不变时行内容可能无变化，
// 那不是并发冲突（见 ticketAssignAlreadyAppliedSQL）。
func (r *TicketRepo) Assign(
	ctx context.Context, id, assigneeID uint64, from, to ticket.Status,
) (int64, error) {
	ex, err := r.executor(ctx)
	if err != nil {
		return 0, err
	}
	assignee, err := ticketU64PtrToNull(&assigneeID)
	if err != nil {
		return 0, fmt.Errorf("adapter: 指派目标 assignee_id 无法落库: %w", err)
	}
	res, err := ex.ExecContext(ctx, ticketAssignSQL, assignee, ticketStatusToDB(uint8(to)), id, ticketStatusToDB(uint8(from)))
	if err != nil {
		return 0, fmt.Errorf("adapter: 指派工单 %d 失败: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取指派工单 %d 的受影响行数失败: %w", id, err)
	}
	if affected > 0 {
		return affected, nil
	}
	applied, err := ticketAssignAlreadyApplied(ctx, ex, id, assignee, ticketStatusToDB(uint8(to)))
	if err != nil {
		return 0, err
	}
	if applied {
		// 后置状态已成立：幂等重放，不算 CAS 失败。
		return 1, nil
	}
	return 0, nil
}

// RecallReply 召回本人回复；`user_id = ?` 保证只能撤回自己的。
//
// 返回 0 行可能是「不是本人」「已召回」或「不存在」，由 service 区分；
// 适配器不擅自解释成 happy path。
func (r *TicketRepo) RecallReply(ctx context.Context, replyID, authorID uint64, at time.Time) (int64, error) {
	ex, err := r.executor(ctx)
	if err != nil {
		return 0, err
	}
	res, err := ex.ExecContext(ctx, ticketRecallReplySQL, at, replyID, authorID)
	if err != nil {
		return 0, fmt.Errorf("adapter: 召回回复 %d 失败: %w", replyID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取召回回复 %d 的受影响行数失败: %w", replyID, err)
	}
	return affected, nil
}

// ticketAffectedRows 读取 sql.Result 的受影响行数并包好错误上下文。
func ticketAffectedRows(res sql.Result, id uint64) (int64, error) {
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取工单 %d 状态更新的受影响行数失败: %w", id, err)
	}
	return affected, nil
}

// Reopen 以 CAS 方式把已关闭工单重开（closed → open 的唯一写路径）。
//
// 只执行一条语句：状态与 close_reason 必须**原子地**一起改。拆成两条
// （先改状态、再清原因）会在中间态留下「open 却带 close_reason」的行，
// 而那一瞬间恰好被列表查询读到，就会得到一张自相矛盾的工单。
//
// 返回受影响行数；0 行由域服务翻译成「状态已被并发修改」。
// Reopen 以 CAS 方式把已关闭工单重开（closed → open 的唯一写路径）。
//
// 走 sqlc 生成物 `dbgen.Queries.ReopenTicket`：**一条**语句原子地同时改 status
// 与 close_reason。拆成两条（先改状态、再清原因）会在中间态留下「open 却带
// close_reason」的行，而那一瞬间恰好被列表查询读到，就会得到一张自相矛盾的工单。
//
// 返回受影响行数；0 行由域服务翻译成「状态已被并发修改」（409）。
func (r *TicketRepo) Reopen(ctx context.Context, id uint64) (int64, error) {
	if id == 0 {
		return 0, errors.New("adapter: 重开工单时 ID 不能为 0")
	}
	q, err := r.queries(ctx)
	if err != nil {
		return 0, err
	}
	res, err := q.ReopenTicket(ctx, id)
	if err != nil {
		return 0, fmt.Errorf("adapter: 重开工单 %d 失败: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取重开工单 %d 的受影响行数失败: %w", id, err)
	}
	return affected, nil
}

// ticketAssignAlreadyApplied 报告「id/status/assignee 是否已同时等于目标值」。
func ticketAssignAlreadyApplied(
	ctx context.Context, ex ticketExecer, id uint64, assignee sql.NullInt64, status int8,
) (bool, error) {
	var count int64
	if err := ex.QueryRowContext(ctx, ticketAssignAlreadyAppliedSQL, id, status, assignee).Scan(&count); err != nil {
		return false, fmt.Errorf("adapter: 确认工单 %d 指派后置状态失败: %w", id, err)
	}
	return count > 0, nil
}

// ─────────────────────────────────────────────────────────────
// 行 → 域模型
// ─────────────────────────────────────────────────────────────

// ticketFromRow 把 sqlc 工单行转成域模型。
//
// **只做字段搬运**：越界的状态/优先级编码报错而不是夹紧成合法值——猜一个
// 默认值会让脏数据静默流入状态机。created_at / updated_at 为 NULL（旧库可空）
// 时按域模型约定给零值时间，不伪造时刻。
func ticketFromRow(row *dbgen.Ticket) (*ticket.Ticket, error) {
	if row == nil {
		return nil, errors.New("adapter: 工单行为 nil")
	}
	status, err := ticketStatusFromDB(row.Status)
	if err != nil {
		return nil, fmt.Errorf("adapter: 工单 %d: %w", row.ID, err)
	}
	priority, err := ticketPriorityFromDB(row.Priority)
	if err != nil {
		return nil, fmt.Errorf("adapter: 工单 %d: %w", row.ID, err)
	}
	serviceID, err := nullUint64(row.ServiceID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 工单 %d: %w", row.ID, err)
	}
	assigneeID, err := nullUint64(row.AssigneeID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 工单 %d: %w", row.ID, err)
	}
	return &ticket.Ticket{
		ID:          row.ID,
		UserID:      row.UserID,
		Department:  row.Department,
		Subject:     row.Subject,
		Priority:    priority,
		Status:      status,
		ServiceID:   serviceID,
		AssigneeID:  assigneeID,
		CreatedAt:   ticketTimeOrZero(row.CreatedAt),
		UpdatedAt:   ticketTimeOrZero(row.UpdatedAt),
		CloseReason: ticketCloseReasonPtr(row.CloseReason),
	}, nil
}

// ticketReplyFromRow 把 sqlc 回复行转成域模型。
//
// is_staff 只允许 0/1（迁移 CHECK）；其它值说明脏数据，报错而不是猜。
// 附件 JSON 解析失败同样报错：静默当成「无附件」会让用户上传的凭证在工单里
// 凭空消失，且没有任何信号。
func ticketReplyFromRow(row *dbgen.TicketReply) (*ticket.Reply, error) {
	if row == nil {
		return nil, errors.New("adapter: 回复行为 nil")
	}
	isStaff, err := ticketIsStaffFromDB(row.IsStaff)
	if err != nil {
		return nil, fmt.Errorf("adapter: 回复 %d: %w", row.ID, err)
	}
	attachments, err := ticketAttachmentsFromJSON(jsonOrEmpty(row.Attachments))
	if err != nil {
		return nil, fmt.Errorf("adapter: 回复 %d 的附件无法解析: %w", row.ID, err)
	}
	quoteID, err := nullUint64(row.QuoteReplyID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 回复 %d: %w", row.ID, err)
	}
	return &ticket.Reply{
		ID:           row.ID,
		TicketID:     row.TicketID,
		AuthorID:     row.UserID,
		IsStaff:      isStaff,
		Content:      row.Content,
		Attachments:  attachments,
		QuoteReplyID: quoteID,
		RecalledAt:   nullTimePtr(row.RecalledAt),
		CreatedAt:    row.CreatedAt,
	}, nil
}

// ticketStatusFromDB 校验并搬运状态编码（0..3，与列 CHECK 一致）。
func ticketStatusFromDB(v int8) (ticket.Status, error) {
	if v < 0 || v > int8(ticket.StatusClosed) {
		return 0, fmt.Errorf("状态编码 %d 非法（合法范围 0..%d）", v, uint8(ticket.StatusClosed))
	}
	// v 已由上方范围检查限定在 0..3，转 uint8 安全（gosec 看不到该前提，但转换确实安全）
	return ticket.Status(uint8(v)), nil
}

// ticketPriorityFromDB 校验并搬运优先级编码（1..4，与列 CHECK 一致）。
func ticketPriorityFromDB(v int8) (ticket.Priority, error) {
	if v < int8(ticket.PriorityLow) || v > int8(ticket.PriorityUrgent) {
		return 0, fmt.Errorf("优先级编码 %d 非法（合法范围 %d..%d）",
			v, uint8(ticket.PriorityLow), uint8(ticket.PriorityUrgent))
	}
	// v 已由上方范围检查限定在 1..4，转 uint8 安全
	return ticket.Priority(uint8(v)), nil
}

// ticketIsStaffFromDB 校验并搬运员工标记（0/1）。
func ticketIsStaffFromDB(v int8) (bool, error) {
	switch v {
	case 0:
		return false, nil
	case 1:
		return true, nil
	default:
		return false, fmt.Errorf("is_staff 编码 %d 非法（只允许 0/1）", v)
	}
}

// ticketTimeOrZero 把可空时间转成值：NULL 按域模型约定给零值（旧库可空）。
func ticketTimeOrZero(v sql.NullTime) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return v.Time
}

// ticketCloseReasonPtr 把可空关闭来源转成指针；NULL 保持 nil。
//
// 不在这里校验取值：close_reason 是 VARCHAR，历史脏值应由域模型
// Validate 暴露，适配器把它搬运出来即可（静默置 nil 会掩盖数据问题）。
func ticketCloseReasonPtr(v sql.NullString) *ticket.CloseReason {
	if !v.Valid {
		return nil
	}
	reason := ticket.CloseReason(v.String)
	return &reason
}

// ticketU64PtrToNull 把可空 ID 指针转成 sql.NullInt64。
//
// 列是 BIGINT UNSIGNED 而驱动参数是 int64：超过 int64 上限的 ID 传下去会被
// 截断成**另一个** ID（可能是别人的行）。这属于入参/装配错误，必须报错。
func ticketU64PtrToNull(v *uint64) (sql.NullInt64, error) {
	if v == nil {
		return sql.NullInt64{}, nil
	}
	if *v > math.MaxInt64 {
		return sql.NullInt64{}, fmt.Errorf("ID %d 超出 int64 上限，无法安全传给驱动", *v)
	}
	return sql.NullInt64{Int64: int64(*v), Valid: true}, nil
}

// ─────────────────────────────────────────────────────────────
// 附件 JSON 搬运
// ─────────────────────────────────────────────────────────────

// ticketAttachmentJSON 是 attachments 列的线上形状。
//
// 写路径用 `url` / `size_bytes`（与域模型字段一一对应）；读路径同时接受旧库
// 实际存储的 `path` / `size`（见 normalizeAttachments / buildStoredAttachmentMeta
// 的 `name, path, size, mime_type, type`）。`mime_type` / `type` / `deleted`
// 在域模型里没有对应字段，读取时忽略——回复一经写入不可改写，除召回外不会
// 回写附件列，因此忽略不会造成持久化信息丢失。
type ticketAttachmentJSON struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	Path      string `json:"path"`
	SizeBytes *int64 `json:"size_bytes"`
	Size      *int64 `json:"size"`
}

// ticketAttachmentsFromJSON 解析 attachments 列；NULL/空字节 → nil。
//
// 空数组 `[]` 解成**空切片**而非 nil：调用方通常直接 range，两者等价；
// 保持「列里有数组就是有值」能避免把旧库的 `[]` 误判成 NULL。
func ticketAttachmentsFromJSON(raw json.RawMessage) ([]ticket.Attachment, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var items []ticketAttachmentJSON
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("attachments 列不是合法的附件数组: %w", err)
	}
	if items == nil {
		// 字面量 `null`：与 SQL NULL 同义，按无附件处理。
		return nil, nil
	}
	out := make([]ticket.Attachment, 0, len(items))
	for i, item := range items {
		url := item.URL
		if url == "" {
			url = item.Path
		}
		var size int64
		switch {
		case item.SizeBytes != nil:
			size = *item.SizeBytes
		case item.Size != nil:
			size = *item.Size
		}
		if size < 0 {
			return nil, fmt.Errorf("第 %d 个附件体积为负（%d 字节），数据异常", i+1, size)
		}
		out = append(out, ticket.Attachment{
			Name:      item.Name,
			URL:       url,
			SizeBytes: size,
		})
	}
	return out, nil
}

// ticketAttachmentsToJSON 序列化附件列表；nil 写 SQL NULL，非 nil（含空切片）
// 写 JSON 数组。域模型没有「已删除附件」概念，这里按原样落库。
func ticketAttachmentsToJSON(items []ticket.Attachment) (json.RawMessage, error) {
	if items == nil {
		return nil, nil
	}
	payload := make([]ticketAttachmentJSON, 0, len(items))
	for _, item := range items {
		size := item.SizeBytes
		payload = append(payload, ticketAttachmentJSON{
			Name:      item.Name,
			URL:       item.URL,
			SizeBytes: &size,
		})
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("序列化附件失败: %w", err)
	}
	return json.RawMessage(raw), nil
}

// ticketJSONArg 把 JSON 列参数转成驱动参数：nil 保持 SQL NULL。
//
// 直接传 `json.RawMessage(nil)` 会被 database/sql 当作 []byte(nil) 处理，
// 语义上等价于 NULL；这里显式返回无类型 nil，避免依赖驱动的隐式转换。
func ticketJSONArg(raw json.RawMessage) any {
	if raw == nil {
		return nil
	}
	return raw
}

// ticketStatusToDB 把域状态转成 DB 的 int8（越界钳制，理由同 ticketPriorityToDB）。
func ticketStatusToDB(s uint8) int8 {
	const maxInt8 = uint8(127)
	if s > maxInt8 {
		return int8(maxInt8)
	}
	return int8(s)
}

// ticketPriorityToDB 把域优先级转成 DB 的 int8。
//
// **越界钳制而非回绕**：uint8→int8 对 >127 的值会变成负数，
// 那会让「最高优先级」在库里变成「非法值」。钳制到 int8 上界更安全。
func ticketPriorityToDB(p uint8) int8 {
	const maxInt8 = uint8(127)
	if p > maxInt8 {
		return int8(maxInt8)
	}
	return int8(p)
}
