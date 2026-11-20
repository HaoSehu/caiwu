package adapter

// 工单「剩余端点」的持久化适配器。
//
// # 覆盖的能力（消费方接口定义在 internal/ticket/client_extra.go）
//
//	ReplyPager           ListRepliesPage        分页读取某工单的会话流
//	ReplyFetcher         GetReply               单条回复定点读取（由嵌入的 TicketRepo 提供）
//	TicketPeopleReader   GetMemberBrief/GetStaffBrief  会员/客服摘要（identity 只读投影）
//	TicketSummaryReader  TicketSummary          管理端统计摘要
//
// `AttachmentUploader` **没有实现**：本项目没有对象存储/文件落盘抽象
// （`internal/content/media.go` 注释里的 MediaStore 只存在于文档，生产无实现）。
// 因此上传端点在装配层保持 nil，由 handler 返回明确的「尚未实现」错误，
// 而不是在这里写一个把文件丢进临时目录、重启即失效的假实现。
//
// # 为什么嵌入 *TicketRepo
//
// 回复的分页读取与单条读取是同一张表、同一套列清单与行转换（`ticketReplyFromRow`）。
// 另写一份扫描代码会让「attachments JSON 的旧库兼容」这类细节出现第二个版本，
// 一旦漂移，详情页与回复列表对同一条回复的解读就会不同。嵌入后：
//   - 复用 `queries` / `executor`（事务作用域优先）与全部行转换；
//   - `GetReply` 直接满足 `ticket.ReplyFetcher`，不需要转发方法。
//
// # 为什么是手写 SQL
//
// 与 identity.go / identity_admin_ops.go 的既有先例一致：本批次不改
// `db/queries` 与 `db/gen`（sqlc 全量重生成会与并行批次抢 db/gen/querier.go，
// 见 BATCH-PLAN.md 的共享文件约束）。列清单与 `ticketGetReplySQL` 逐字对齐；
// 任何加列必须同步扫描目标，否则会静默串列。
//
// # 跨域读取的边界
//
// 会员摘要读 `identity_users`（account / display_name / phone_masked /
// customer_type），客服摘要读 `identity_admin_users`（username / nickname）：
// 这是**装配层的只读投影**，域内（internal/ticket）不 JOIN 任何其它域的表。
// 只取展示所需列：不读 email / phone 明文 / password_hash / 证件号密文。
//
// 统计摘要只读本域 `tickets` 表，不跨域。
//
// # 时间与可空列
//
// 照抄既有口径：DATETIME(3) 原样搬运、不做时区换算；nullable 列转指针，
// NULL 保持 nil（会员摘要的 phone_masked 为 NULL 时 handler 省略该字段）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/ticket"
)

// errTicketExtraRepoNotReady 是零值适配器（绕过构造函数）调用任何方法时的错误。
var errTicketExtraRepoNotReady = errors.New(
	"adapter: ticket 剩余端点适配器未初始化（请用 NewTicketExtraRepo 构造）")

// ticketListRepliesPageSQL 分页读取工单会话流。
//
// 列清单与 ListRepliesByTicket / ticketGetReplySQL **逐字一致**；
// 排序 `created_at ASC, id ASC` 与全量读取同口径（否则翻页会漏行或重行）。
// 已召回的回复照样返回：正文隐藏是 DTO 层的事，SQL 过滤会让总数变化、
// 历史位置错乱，审计也看不到召回痕迹。
const ticketListRepliesPageSQL = `
SELECT id, ticket_id, user_id, content, is_staff, attachments, quote_reply_id,
       recalled_at, created_at
FROM ticket_replies
WHERE ticket_id = ?
ORDER BY created_at ASC, id ASC
LIMIT ? OFFSET ?`

// ticketCountRepliesSQL 与分页查询使用**逐字相同**的过滤条件（只按 ticket_id），
// 否则会出现「列表有 3 页、总数只有 1 页」的分页错位。
const ticketCountRepliesSQL = `SELECT COUNT(*) FROM ticket_replies WHERE ticket_id = ?`

// ticketMemberBriefSQL 读会员摘要。
//
// 软删行按不存在处理（与 GetUserByID 同口径）：已删除会员的工单详情不应
// 再次展示其账号；handler 收到 nil 后省略 user 对象。
const ticketMemberBriefSQL = `
SELECT id, account, display_name, phone_masked, customer_type
FROM identity_users
WHERE id = ? AND deleted_at IS NULL`

// ticketStaffBriefSQL 读客服摘要。
//
// 不过滤 status：被禁用的管理员如果仍是某张工单的 assignee，详情页必须能
// 显示出「这张单指派给谁」——隐藏或改写成空会让运营无法判断该不该改派。
const ticketStaffBriefSQL = `
SELECT id, username, nickname
FROM identity_admin_users
WHERE id = ?`

// ticketSummarySQL 一次取回管理端统计的五个计数。
//
// 用 `COUNT(CASE WHEN … THEN 1 END)` 而不是 `SUM(cond)`：COUNT 返回 BIGINT，
// 扫描目标是 int64；SUM 在 MySQL 里是 DECIMAL，必须绕道 CAST AS CHAR 再解析
// （见 finance 服务流水的先例），多一层解析就多一个出错面。
//
// unassigned 的口径：**未关闭且未指派**。已关闭的未指派工单不属于待认领队列，
// 混进来会让「待认领」永远降不下去。
const ticketSummarySQL = `
SELECT
  COUNT(CASE WHEN status = 0 THEN 1 END),
  COUNT(CASE WHEN status = 1 THEN 1 END),
  COUNT(CASE WHEN status = 2 THEN 1 END),
  COUNT(CASE WHEN status = 3 THEN 1 END),
  COUNT(CASE WHEN status <> 3 AND assignee_id IS NULL THEN 1 END)
FROM tickets`

// TicketExtraRepo 实现 ticket 剩余端点的读取能力。
//
// **只读**：本适配器不提供任何写方法，写用例仍走 `TicketRepo` 与域服务。
type TicketExtraRepo struct {
	*TicketRepo
}

// NewTicketExtraRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewTicketExtraRepo(db *sql.DB) (*TicketExtraRepo, error) {
	base, err := NewTicketRepo(db)
	if err != nil {
		return nil, err
	}
	return &TicketExtraRepo{TicketRepo: base}, nil
}

// 编译期断言：三个消费方契约都必须真的满足。
var (
	_ ticket.ReplyPager          = (*TicketExtraRepo)(nil)
	_ ticket.ReplyFetcher        = (*TicketExtraRepo)(nil)
	_ ticket.TicketPeopleReader  = (*TicketExtraRepo)(nil)
	_ ticket.TicketSummaryReader = (*TicketExtraRepo)(nil)
)

// ListRepliesPage 分页读取某工单的回复，并返回同一过滤条件下的总数。
//
// 先计数再查询（total 为 0 时直接返回空页）：与 TicketRepo 的列表方法同口径，
// 空结果返回 `[]` 而不是 nil（JSON 形状对前端有区别）。
func (r *TicketExtraRepo) ListRepliesPage(
	ctx context.Context, ticketID uint64, limit, offset int32,
) ([]ticket.Reply, int64, error) {
	if r == nil || r.TicketRepo == nil || !r.ready() {
		return nil, 0, errTicketExtraRepoNotReady
	}
	if ticketID == 0 {
		return nil, 0, errors.New("adapter: 读取回复分页时工单 ID 不能为 0")
	}
	if limit <= 0 {
		return nil, 0, fmt.Errorf("adapter: 回复分页 limit 必须为正数（当前 %d）", limit)
	}
	if offset < 0 {
		return nil, 0, fmt.Errorf("adapter: 回复分页 offset 不能为负（当前 %d）", offset)
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return nil, 0, err
	}

	var total int64
	if scanErr := ex.QueryRowContext(ctx, ticketCountRepliesSQL, ticketID).Scan(&total); scanErr != nil {
		return nil, 0, fmt.Errorf("adapter: 统计工单 %d 的回复数失败: %w", ticketID, scanErr)
	}
	if total == 0 {
		return []ticket.Reply{}, 0, nil
	}

	rows, err := ex.QueryContext(ctx, ticketListRepliesPageSQL, ticketID, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 分页读取工单 %d 的回复失败: %w", ticketID, err)
	}
	defer rows.Close()

	out := make([]ticket.Reply, 0, limit)
	for rows.Next() {
		var row dbgen.TicketReply
		if serr := rows.Scan(
			&row.ID,
			&row.TicketID,
			&row.UserID,
			&row.Content,
			&row.IsStaff,
			&row.Attachments,
			&row.QuoteReplyID,
			&row.RecalledAt,
			&row.CreatedAt,
		); serr != nil {
			return nil, 0, fmt.Errorf("adapter: 扫描工单 %d 的回复行失败: %w", ticketID, serr)
		}
		reply, convErr := ticketReplyFromRow(&row)
		if convErr != nil {
			return nil, 0, convErr
		}
		out = append(out, *reply)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历工单 %d 的回复失败: %w", ticketID, rerr)
	}
	// 计数与分页查询不在同一事务里：并发写入会让 total 与 items 短暂不一致。
	// 与 TicketRepo 的列表方法同一取舍（列表本身也会随翻页变化）。
	return out, total, nil
}

// GetMemberBrief 读会员摘要；不存在（含软删）返回 (nil, nil)。
func (r *TicketExtraRepo) GetMemberBrief(
	ctx context.Context, userID uint64,
) (*ticket.MemberBrief, error) {
	if r == nil || r.TicketRepo == nil || !r.ready() {
		return nil, errTicketExtraRepoNotReady
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}
	var (
		brief ticket.MemberBrief
		phone sql.NullString
	)
	scanErr := ex.QueryRowContext(ctx, ticketMemberBriefSQL, userID).Scan(
		&brief.ID, &brief.Account, &brief.DisplayName, &phone, &brief.CustomerType,
	)
	if scanErr != nil {
		if errors.Is(scanErr, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 读取会员 %d 摘要失败: %w", userID, scanErr)
	}
	if phone.Valid {
		v := phone.String
		brief.PhoneMasked = &v
	}
	return &brief, nil
}

// GetStaffBrief 读客服摘要；不存在返回 (nil, nil)。
//
// 显示名优先 nickname（迁移列注释是「显示昵称」），为空时回退 username：
// 两者都为空是不可能的（username NOT NULL 且唯一），因此不会输出空显示名。
func (r *TicketExtraRepo) GetStaffBrief(
	ctx context.Context, adminID uint64,
) (*ticket.StaffBrief, error) {
	if r == nil || r.TicketRepo == nil || !r.ready() {
		return nil, errTicketExtraRepoNotReady
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}
	var (
		brief    ticket.StaffBrief
		username string
		nickname sql.NullString
	)
	scanErr := ex.QueryRowContext(ctx, ticketStaffBriefSQL, adminID).Scan(
		&brief.ID, &username, &nickname,
	)
	if scanErr != nil {
		if errors.Is(scanErr, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 读取客服 %d 摘要失败: %w", adminID, scanErr)
	}
	brief.DisplayName = username
	if nickname.Valid && nickname.String != "" {
		brief.DisplayName = nickname.String
	}
	return &brief, nil
}

// TicketSummary 读取管理端统计摘要。
func (r *TicketExtraRepo) TicketSummary(ctx context.Context) (ticket.TicketSummary, error) {
	var out ticket.TicketSummary
	if r == nil || r.TicketRepo == nil || !r.ready() {
		return out, errTicketExtraRepoNotReady
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return out, err
	}
	if scanErr := ex.QueryRowContext(ctx, ticketSummarySQL).Scan(
		&out.Open, &out.InProgress, &out.Resolved, &out.Closed, &out.Unassigned,
	); scanErr != nil {
		return out, fmt.Errorf("adapter: 读取工单统计失败: %w", scanErr)
	}
	return out, nil
}
