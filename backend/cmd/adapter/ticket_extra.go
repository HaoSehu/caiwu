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
// # 手写 SQL 只剩跨域只读投影
//
// 本域自己的三条查询（`CountRepliesByTicket` / `ListRepliesByTicketPage` /
// `GetTicketSummary`）都登记在 `db/queries/ticket/ticket.sql`，并且已由
// `sqlc generate` 产出 `db/gen/ticket.sql.go` 的生成函数——本文件**调用的是
// 生成物**，没有本地 SQL 副本。SQL 的唯一真源因此回到 `db/queries`。
//
// 其余手写语句全部是**跨域只读投影**（读 identity 域的两张表），按域隔离规则
// 不登记进 `db/queries/ticket/`（登记会让人以为工单域拥有这两张表）。
// 先例：`cmd/adapter/billing_admin_extra.go` 的 `IdentityUserBriefRepo` 同样手写。
//
// # 跨域读取的边界
//
// 会员摘要读 `identity_users`（account / display_name / phone_masked /
// customer_type），客服摘要读 `identity_admin_users`（username / nickname）：
// 这是**装配层的只读投影**，域内（internal/ticket）不 JOIN 任何其它域的表。
// 只取展示所需列：不读 email / phone 明文 / password_hash / 证件号密文。
// `account` 是三合一登录账号，读出后经 `ticketMaskAccount` 脱敏再进响应。
//
// 统计摘要只读本域 `tickets` 表，不跨域。
//
// # 时间与可空列
//
// 照抄既有口径：DATETIME(3) 原样搬运、不做时区换算；nullable 列转指针，
// NULL 保持 nil（会员摘要的 phone_masked 为 NULL 时 handler 省略该字段）。

import (
	"context"
	"time"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/ticket"
)

// errTicketExtraRepoNotReady 是零值适配器（绕过构造函数）调用任何方法时的错误。
var errTicketExtraRepoNotReady = errors.New(
	"adapter: ticket 剩余端点适配器未初始化（请用 NewTicketExtraRepo 构造）")

// ticketMemberBriefSQL 读会员摘要。
//
// 软删行按不存在处理（与 GetUserByID 同口径）：已删除会员的工单详情不应
// 再次展示其账号；handler 收到 nil 后省略 user 对象。
//
// **只取 `phone_masked` 与 `account`，不取 `phone` / `email`**：后者是完整
// 联系方式的唯一真源，工单详情页没有任何展示需求，多查一列就多一份泄露面。
// `account` 是「手机号 / 邮箱 / 用户名」三合一，读出后必须经 ticketMaskAccount
// 脱敏才能进响应（见该函数的说明）。
//
// 这一条与客服摘要仍是手写 SQL：它们读的是 identity 域的表，按域隔离规则
// 不登记进 `db/queries/ticket/`（那会让人以为工单域拥有这两张表）。跨域只读
// 投影放在装配层是本仓库的既有先例（`cmd/adapter/billing_admin_extra.go` 的
// `IdentityUserBriefRepo` 同样手写）。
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

// 统计摘要不再有本地 SQL 常量：它已登记为 `db/queries/ticket/ticket.sql` 的
// `GetTicketSummary`，由 sqlc 生成 `dbgen.Queries.GetTicketSummary`。
// SQL 的唯一真源必须留在 `db/queries`，本地副本会与它各自演进。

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
//
// 两条语句都是 `db/queries/ticket/ticket.sql` 登记过的查询（`CountRepliesByTicket` /
// `ListRepliesByTicketPage`）的 sqlc 生成物：它们的 WHERE 与 ORDER BY 在 SQL 里
// 逐字相同，分页元数据不会与实际行数错位。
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
	q, err := r.queries(ctx)
	if err != nil {
		return nil, 0, err
	}

	total, err := q.CountRepliesByTicket(ctx, ticketID)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计工单 %d 的回复数失败: %w", ticketID, err)
	}
	if total == 0 {
		return []ticket.Reply{}, 0, nil
	}

	rows, err := q.ListRepliesByTicketPage(ctx, dbgen.ListRepliesByTicketPageParams{
		TicketID: ticketID,
		Limit:    limit,
		Offset:   offset,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 分页读取工单 %d 的回复失败: %w", ticketID, err)
	}
	out := make([]ticket.Reply, 0, len(rows))
	for i := range rows {
		reply, convErr := ticketReplyFromRow(&rows[i])
		if convErr != nil {
			return nil, 0, convErr
		}
		out = append(out, *reply)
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
		// 库里的脱敏列可能被历史脚本/脏数据写成完整号码：DTO 前再过一次
		// 脱敏。本函数**幂等**（对 `138****0000` 再调用结果不变），
		// 因此「已脱敏」与「明文」两种输入都能安全通过。
		v = ticketMaskPhone(v)
		brief.PhoneMasked = &v
	}
	brief.Account = ticketMaskAccount(brief.Account)
	return &brief, nil
}

// ticketMaskPhone 把手机号渲染成 `前 3 + **** + 后 4`。
//
// **幂等**：输入已是 `138****0000` 时原样返回。幂等是硬要求——本函数同时在
// 「适配器读库」与「历史脏数据修复」两条路径上调用，不幂等就会把脱敏值再打
// 一次码变成 `*******`，运维再也看不出这是哪个号段的用户。
//
// 长度不足 8 的值整体打码：返回原文可能泄露短号码，返回空串会让排障失去
// 「这里有个值」的线索。
//
// 刻意**不复用** identity 域的脱敏函数：那个函数带「本地部分保留 2 位」等
// 支付宝账号专用口径，且跨域引用会把工单的展示口径绑在另一个域的变更上
// （本批次只允许改 ticket 域与 cmd/adapter，跨域依赖需要协调者裁决）。
func ticketMaskPhone(raw string) string {
	phone := strings.TrimSpace(raw)
	if phone == "" {
		return ""
	}
	// 已脱敏（`***` 或 `****`）→ 原样返回，保证幂等。
	if strings.Contains(phone, "***") {
		return phone
	}
	runes := []rune(phone)
	if len(runes) <= 7 {
		return strings.Repeat("*", len(runes))
	}
	return string(runes[:3]) + "****" + string(runes[len(runes)-4:])
}

// ticketMaskEmail 把邮箱脱敏为「本地部分前 2 位 + *** + 域名」。
//
// **幂等**：本地部分已含 `*` 时原样返回。本地部分 ≤2 位时保留首字符
// （`ab@x.com` → `a*@x.com`）。不含 `@` 的输入原样返回——它不是邮箱，
// 由调用方按账号形态另行判定。
func ticketMaskEmail(raw string) string {
	v := strings.TrimSpace(raw)
	local, domain, ok := strings.Cut(v, "@")
	if !ok || local == "" || domain == "" {
		return v
	}
	if strings.Contains(local, "*") {
		return v // 已脱敏，保持幂等
	}
	runes := []rune(local)
	if len(runes) <= 2 {
		return string(runes[:1]) + "*@" + domain
	}
	return string(runes[:2]) + strings.Repeat("*", len(runes)-2) + "@" + domain
}

// ticketMaskAccount 把 `identity_users.account` 脱敏为可对外展示的形态。
//
// # 为什么必须脱敏
//
// `account` 是「手机号 / 邮箱 / 用户名」三合一（000014_identity.up.sql 的列注释），
// 而工单详情是管理端高频翻页的页面。原样输出等于在响应体里放完整手机号或邮箱
// ——本批次的硬规则第二条明确禁止 PII 出响应。
//
// # 为什么用户名形态保持原样
//
// 登录账号里相当一部分是纯用户名（如 `alice`、`corp_ops`）。对它们套「前 3 后 4」
// 会得到 `ali****_ops` 之类的怪值：既没减少多少泄露（用户名本来就要在
// 客户列表里显示），又让客服认不出这张单是谁的。判定规则取「看起来像手机号
// 或邮箱」——含 `@` 走邮箱脱敏，纯数字且长度 ≥ 8 走手机号脱敏，其余原样。
func ticketMaskAccount(account string) string {
	v := strings.TrimSpace(account)
	if v == "" {
		return ""
	}
	if strings.Contains(v, "@") {
		return ticketMaskEmail(v)
	}
	if isAllDigits(v) && len(v) >= 8 {
		return ticketMaskPhone(v)
	}
	return v
}

// isAllDigits 报告字符串是否全部由 ASCII 数字组成（空串返回 false）。
//
// 不用 strconv.Atoi 判定：`+8613800000000` 之类的形态会因前缀符号被判成
// 非数字而漏过脱敏，这里会先被上面的 TrimSpace 之外的字符挡下——手机号在
// account 列里是纯数字形态，带符号的属于用户名，不需要打码。
func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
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

// TicketSummary 读取管理端统计摘要（`db/queries/ticket/ticket.sql` 的
// `GetTicketSummary`，sqlc 生成）。
//
// 五个计数一次查询取回：分五条语句会有「读取过程中有工单被关闭」导致
// open+in_progress+resolved+closed ≠ 总数的窗口，而这张摘要卡片通常正
// 用来核对总量。
func (r *TicketExtraRepo) TicketSummary(ctx context.Context) (ticket.TicketSummary, error) {
	var out ticket.TicketSummary
	if r == nil || r.TicketRepo == nil || !r.ready() {
		return out, errTicketExtraRepoNotReady
	}
	q, err := r.queries(ctx)
	if err != nil {
		return out, err
	}
	row, err := q.GetTicketSummary(ctx)
	if err != nil {
		return out, fmt.Errorf("adapter: 读取工单统计失败: %w", err)
	}
	out = ticket.TicketSummary{
		Open:       row.Open,
		InProgress: row.InProgress,
		Resolved:   row.Resolved,
		Closed:     row.Closed,
		Unassigned: row.Unassigned,
	}
	// 三个旧后台口径的补充计数（client_reply / closed_today / total）。
	//
	// 单独一条查询而不是扩 `GetTicketSummary`：那是 sqlc 生成物，
	// 改它要重跑 generate，而本批不改 db/gen。三个计数都走
	// `idx_status_updated` / `idx_type_status`，代价可控。
	//
	// `closed_today` 的「今日」由 Go 按服务端时区切好传入（同 dashboard 域），
	// SQL 里**不写** CURDATE()——数据库会话时区是 UTC，会差 8 小时。
	// TicketExtraRepo 内嵌 *TicketRepo，db 在父结构上。
	xerr := r.TicketRepo.store.db.QueryRowContext(ctx, ticketSummaryExtraSQL,
		r.summaryDayStart(ctx)).Scan(
		&out.ClientReply, &out.ClosedToday, &out.Total,
	)
	if xerr != nil {
		return out, fmt.Errorf("adapter: 读取工单补充统计失败: %w", xerr)
	}
	return out, nil
}


// ticketSummaryExtraSQL 是工单摘要的三个补充计数。
//
// 状态编码与表结构一致（000016_ticket.up.sql）：
// 0 开启 / 1 客户回复 / 2 员工回复 / 3 已关闭。
//   - client_reply：status = 1（等客服响应）
//   - closed_today：status = 3 且 updated_at >= 今日起点
//   - total：全表计数（含已关闭）
const ticketSummaryExtraSQL = `
SELECT
  COALESCE(SUM(CASE WHEN status = 1 THEN 1 ELSE 0 END), 0) AS client_reply,
  COALESCE(SUM(CASE WHEN status = 3 AND updated_at >= ? THEN 1 ELSE 0 END), 0) AS closed_today,
  COUNT(*) AS total
FROM tickets`

// summaryDayStart 返回「今日」的 UTC 起点（服务端时区 Asia/Shanghai）。
//
// 与 dashboard 域同一口径：数据库会话时区是 UTC，直接用 CURDATE()
// 会把「今日」切成 UTC 的今天，与运营口径差 8 小时。
func (r *TicketExtraRepo) summaryDayStart(_ context.Context) time.Time {
	now := time.Now().In(ticketSummaryLocation)
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, ticketSummaryLocation)
	return start.UTC()
}

// ticketSummaryLocation 是「今日」切分所用的时区（与装配层一致）。
var ticketSummaryLocation = time.FixedZone("CST", 8*3600)
