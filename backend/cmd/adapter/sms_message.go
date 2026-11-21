package adapter

// sms 域「模板与发送批次」的只读仓储适配器（并行批次 3-C / 3-D 的只读部分）。
//
// # 对应关系
//
//	SMSReadRepo → sms.TemplateReadRepository
//	            → sms.MessageReadRepository
//
// 七个端点：
//
//	GET /api/v1/client/sms/templates                    → ListTemplates + 配对数
//	GET /api/v1/client/sms/templates/platform           → ListPlatformTemplates
//	GET /api/v1/client/sms/templates/{id}               → GetTemplate
//	GET /api/v1/client/sms/messages                     → ListMessages + 配对数
//	GET /api/v1/client/sms/messages/{id}                → GetMessage
//	GET /api/v1/client/sms/messages/{id}/recipients     → GetMessage + ListRecipients + 配对数
//	GET /api/v1/client/sms/messages/aggregates          → AggregateMessages
//
// 两个接口放在同一个类型上：依赖完全相同（一个 `*sql.DB`），且
// `NewTemplateReadService` / `NewMessageReadService` 都要求整体非 nil——
// 拆开只会让装配层多几次 nil 判断（同 NotificationNoticeRepo 的理由）。
//
// # 为什么手写参数化 SQL 而不是用 sqlc 生成物
//
// `db/queries/sms/sms_message.sql` 已登记全部语句，且经 `sqlc compile` 验证
// 可**编译**；但生成物的类型在两类形态上不合适：
//
//  1. **三选一 GROUP BY 表达式**（day / template / signature）：实测 sqlc 的
//     MySQL 引擎把 `template` / `signature` 两个聚合的 `bucket_key` 推成
//     `interface{}`（day 能推成 string）。扫码目标是 `interface{}` 时类型安全
//     完全丢失，任何列序漂移都只在运行期表现为一串问号。
//  2. **`FIND_IN_SET` 展开**：`(? = '' OR FIND_IN_SET(status, ?))` 的参数在
//     生成物里是 `interface{}`，与 1 同一问题。
//
// 因此本适配器用等价的**手写参数化 SQL**，把列名与扫描目标写在相邻位置
// （`scanMessageRow` 紧邻 `messageReadColumns`），并靠 sqlmock 的
// 参数顺序断言补足生成物本应提供的保护。
//
// 项目允许「sqlc + 手写参数化 SQL」（禁止的是 ORM 与拼接用户输入；先例见
// `cmd/adapter/billing_admin_extra.go` 与 `cmd/adapter/catalog_admin_extra.go`）。
// 本文件构造的 SQL **只拼接包内常量**，用户输入一律走 `?` 占位符。
//
// 协调者收口时可以直接 `sqlc generate`：生成物会带 `BucketKey interface{}`，
// 不影响本适配器编译（本适配器不 import 这些生成函数）。
//
// # 列裁剪（本文件最重要的约束）
//
// 见 `db/queries/sms/sms_message.sql` 的文件头。这里再强调两条：
//
//   - `sms_messages` 的查询**逐字不出现** `request_snapshot_json` /
//     `provider_message_id` / `content_rendered` / `idempotency_key` /
//     `request_hash` / `api_key_id` / `ip_address` / `trace_id` /
//     `error_message` / `unit_price_cents`；
//   - `sms_message_recipients` 的查询**逐字不出现** `recipient` 与
//     `recipient_hash`，只取 `recipient_masked`。
//
// `sms_message_test.go` 的守卫测试用 `strings.Contains` 断言上述两条，
// 任何人加一列都会立即变红。
//
// # 归属与越权
//
// 所有租户侧查询都带 `user_id = ?`；模板详情额外要求 `is_platform = 0`。
// 查无此行返回 `sms.ErrTemplateNotFound` / `sms.ErrMessageNotFound`，
// handler 统一 404——「存在但不属于你」不承认，否则 ID 可被枚举。
//
// `ListRecipients` **不带 user_id**（sms_message_recipients 没有该列）：
// 归属判定由服务层先调 `GetMessage` 完成。适配器在入口拒绝 `messageID = 0`，
// 防止「忘了先判定归属」的调用方直接扫到空批次（0 不是合法主键）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"caiwu/reconstruction/internal/sms"
)

// errSMSReadRepoNotReady 是零值适配器（绕过构造函数）调用任何方法时的错误。
//
// 把「装配错误」报成普通 error 而不是让 nil 指针 panic：panic 在 HTTP
// handler 里会被兜底成 500，把装配问题伪装成「服务端 bug」。
var errSMSReadRepoNotReady = errors.New(
	"adapter: sms 模板/消息只读仓储未初始化（请用 NewSMSReadRepo 构造）")

// SMSReadRepo 实现 sms 域的模板与消息只读契约。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewSMSReadRepo 构造。
type SMSReadRepo struct {
	db *sql.DB
}

// NewSMSReadRepo 构造只读仓储；nil DB 直接拒绝（fail-closed）。
func NewSMSReadRepo(db *sql.DB) (*SMSReadRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（SMSReadRepo）")
	}
	return &SMSReadRepo{db: db}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var (
	_ sms.TemplateReadRepository = (*SMSReadRepo)(nil)
	_ sms.MessageReadRepository  = (*SMSReadRepo)(nil)
)

// ready 报告适配器是否已构造。
func (r *SMSReadRepo) ready() error {
	if r == nil || r.db == nil {
		return errSMSReadRepoNotReady
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// SQL 常量（只拼接包内常量）
// ─────────────────────────────────────────────────────────────

// templateReadColumns 是模板查询的列集（与 scanTemplateRow 的顺序同序）。
//
// 刻意**不含** provider_key / provider_template_id / provider_status* /
// provider_reason / provider_synced_at / reviewed_by / reviewed_at /
// usage_count / remark / submitted_at：spec 未声明，且属上游/管理端维度。
const templateReadColumns = `id, user_id, is_platform, name, scene, content,
       variables_json, reject_reason, status, created_at`

// templateListWhere 是租户模板列表与配对数的**共用** WHERE（从 WHERE 之后开始）。
//
// 列表与配对数的 WHERE 必须逐字一致：任何漂移都会让分页出现「最后一页之后
// 还有数据」。用同一个常量拼接是唯一能保证单源的方式。
const templateListWhere = ` user_id = ?
  AND is_platform = 0
  AND (? = '' OR status = ?)`

const listTemplatesSQL = `SELECT ` + templateReadColumns + `
FROM sms_templates
WHERE` + templateListWhere + `
ORDER BY id DESC
LIMIT ? OFFSET ?`

const countTemplatesSQL = `SELECT COUNT(*)
FROM sms_templates
WHERE` + templateListWhere

const listPlatformTemplatesSQL = `SELECT ` + templateReadColumns + `
FROM sms_templates
WHERE is_platform = 1
  AND user_id = 0
  AND status = 'approved'
ORDER BY id ASC
LIMIT ?`

const getTemplateSQL = `SELECT ` + templateReadColumns + `
FROM sms_templates
WHERE id = ?
  AND user_id = ?
  AND is_platform = 0`

// messageReadColumns 是批次查询的列集（与 scanMessageRow 的顺序同序）。
//
// `t.name AS template_name` 来自 LEFT JOIN：sms_messages 只存 template_id，
// 没有名称快照；模板被删除后为 NULL。
//
// 列集里**没有** request_snapshot_json / provider_message_id /
// content_rendered / idempotency_key / request_hash / api_key_id /
// ip_address / trace_id / error_message / unit_price_cents 等列。
const messageReadColumns = `m.id, m.message_id, m.signature_id, m.signature_name_snapshot,
       m.template_id, t.name AS template_name, m.status,
       m.total_count, m.success_count, m.blocked_count, m.billable_count,
       m.balance_cost_cents, m.created_at`

// messageListWhere 是批次列表与配对数的**共用** WHERE。
//
// 参数顺序（列表与计数一致）：
//
//  1. user_id
//  2. statusCSV（” 表示不过滤）
//  3. statusCSV
//  4. from（nil 表示不过滤）
//  5. from
//  6. to（nil 表示不过滤）
//  7. to
//
// `FIND_IN_SET` 表达「spec 一个状态 → 落库多个状态」：逐行过滤会破坏分页
// （本页条数与配对总数对不上）。CSV 由服务层给出的闭集词表拼成，不含用户输入。
const messageListWhere = ` m.user_id = ?
  AND (? = '' OR FIND_IN_SET(m.status, ?))
  AND (? IS NULL OR m.created_at >= ?)
  AND (? IS NULL OR m.created_at <= ?)`

const listMessagesSQL = `SELECT ` + messageReadColumns + `
FROM sms_messages m
LEFT JOIN sms_templates t ON t.id = m.template_id
WHERE` + messageListWhere + `
ORDER BY m.created_at DESC, m.id DESC
LIMIT ? OFFSET ?`

const countMessagesSQL = `SELECT COUNT(*)
FROM sms_messages m
WHERE` + messageListWhere

const getMessageSQL = `SELECT ` + messageReadColumns + `
FROM sms_messages m
LEFT JOIN sms_templates t ON t.id = m.template_id
WHERE m.id = ?
  AND m.user_id = ?`

// recipientReadColumns 是号码明细的列集。
//
// **只取 recipient_masked**：`recipient`（完整号码）与 `recipient_hash`
// （HMAC，可用于跨批次关联同一号码）不得出现在任何客户端查询里。
const recipientReadColumns = `id, recipient_masked, status, reason_text,
       provider_code, billable_count`

const listRecipientsSQL = `SELECT ` + recipientReadColumns + `
FROM sms_message_recipients
WHERE batch_id = ?
ORDER BY seq ASC, id ASC
LIMIT ? OFFSET ?`

const countRecipientsSQL = `SELECT COUNT(*)
FROM sms_message_recipients
WHERE batch_id = ?`

// aggregateSelectTail 是三个聚合查询共用的 SELECT 尾段（合计列）。
//
// 金额/条数一律 `CAST(COALESCE(SUM(...), 0) AS SIGNED)`：`SUM(INT UNSIGNED)`
// 在 MySQL 里是 DECIMAL，必须先转 SIGNED 再扫进 int64，禁止经 float64。
const aggregateSelectTail = `
       CAST(COALESCE(SUM(m.total_count), 0) AS SIGNED)    AS total,
       CAST(COALESCE(SUM(m.success_count), 0) AS SIGNED)  AS success,
       CAST(COALESCE(SUM(m.failed_count), 0) AS SIGNED)   AS failed,
       CAST(COALESCE(SUM(m.blocked_count), 0) AS SIGNED)  AS blocked,
       CAST(COALESCE(SUM(m.billable_count), 0) AS SIGNED) AS billable_count`

// aggregateWhere 是三个聚合共用的 WHERE（闭区间，参数顺序 userID, from, to）。
const aggregateWhere = ` m.user_id = ?
  AND m.created_at >= ?
  AND m.created_at <= ?`

// aggregateByDaySQL 按 UTC 自然日聚合（DATETIME(3) 按 UTC 存储）。
const aggregateByDaySQL = `SELECT DATE_FORMAT(m.created_at, '%Y-%m-%d') AS bucket_key,` +
	aggregateSelectTail + `
FROM sms_messages m
WHERE` + aggregateWhere + `
GROUP BY bucket_key
ORDER BY bucket_key ASC`

// aggregateByTemplateSQL 按模板聚合。
//
// `COALESCE(CAST(x AS CHAR), ”)` 的顺序不能反：`CAST(COALESCE(x, 0) AS CHAR)`
// 会把 NULL 变成字符串 "0"，前端会把它当成模板 ID 0 去跳转。
const aggregateByTemplateSQL = `SELECT COALESCE(CAST(m.template_id AS CHAR), '') AS bucket_key,` +
	aggregateSelectTail + `
FROM sms_messages m
WHERE` + aggregateWhere + `
GROUP BY bucket_key
ORDER BY total DESC, bucket_key ASC`

// aggregateBySignatureSQL 按签名聚合（未指定签名的批次归 ”）。
const aggregateBySignatureSQL = `SELECT COALESCE(CAST(m.signature_id AS CHAR), '') AS bucket_key,` +
	aggregateSelectTail + `
FROM sms_messages m
WHERE` + aggregateWhere + `
GROUP BY bucket_key
ORDER BY total DESC, bucket_key ASC`

// ─────────────────────────────────────────────────────────────
// 模板
// ─────────────────────────────────────────────────────────────

// ListTemplates 分页列出该租户的自建模板（不含平台模板），按 id 倒序。
//
// q.Status 是 **DB 词表**（服务层已把 spec 的 `pending_review` 翻成 `pending`）。
func (r *SMSReadRepo) ListTemplates(
	ctx context.Context, q sms.TemplateListQuery,
) ([]sms.TemplateRecord, int64, error) {
	if err := r.ready(); err != nil {
		return nil, 0, err
	}
	if q.UserID == 0 {
		return nil, 0, errors.New("adapter: 模板列表的 user_id 不能为 0")
	}
	limit, offset, err := pageArgs(q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}

	var total int64
	if err = r.db.QueryRowContext(ctx, countTemplatesSQL,
		q.UserID, q.Status, q.Status).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计用户 %d 的模板失败: %w", q.UserID, err)
	}

	rows, err := r.db.QueryContext(ctx, listTemplatesSQL,
		q.UserID, q.Status, q.Status, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 列出用户 %d 的模板失败: %w", q.UserID, err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sms.TemplateRecord, 0, limit)
	for rows.Next() {
		rec, serr := scanTemplateRow(rows)
		if serr != nil {
			return nil, 0, serr
		}
		out = append(out, *rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历模板结果集失败: %w", rerr)
	}
	return out, total, nil
}

// ListPlatformTemplates 列出平台预置且已通过的模板，按 id 升序。
//
// limit 由服务层传「上限 + 1」以检测越界；这里只做边界校验（必须为正）。
func (r *SMSReadRepo) ListPlatformTemplates(
	ctx context.Context, limit int,
) ([]sms.TemplateRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, fmt.Errorf("adapter: 平台模板查询的 limit 必须为正，实际 %d", limit)
	}
	rows, err := r.db.QueryContext(ctx, listPlatformTemplatesSQL, limit)
	if err != nil {
		return nil, fmt.Errorf("adapter: 列出平台模板失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sms.TemplateRecord, 0, limit)
	for rows.Next() {
		rec, serr := scanTemplateRow(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, *rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历平台模板结果集失败: %w", rerr)
	}
	return out, nil
}

// GetTemplate 读取单个租户自建模板；越权/不存在返回 sms.ErrTemplateNotFound。
func (r *SMSReadRepo) GetTemplate(
	ctx context.Context, userID, id uint64,
) (*sms.TemplateRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errors.New("adapter: 模板详情的 user_id 不能为 0")
	}
	if id == 0 {
		return nil, errors.New("adapter: 模板 ID 不能为 0")
	}
	rec, err := scanTemplateRow(r.db.QueryRowContext(ctx, getTemplateSQL, id, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sms.ErrTemplateNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取模板 %d 失败: %w", id, err)
	}
	return rec, nil
}

// scanTemplateRow 扫描一行模板；nullTime 由 sms.TemplateRecord 的 *time.Time 承载。
//
// 列序必须与 templateReadColumns 一致。`variables_json` 是 JSON 列，驱动可能
// 返回 []byte 或 nil：nil 表示 SQL NULL（解析为 nil 切片），非法 JSON 视为
// 数据损坏并显式报错（静默当成空变量列表会让发送页漏填变量）。
func scanTemplateRow(row interface{ Scan(...any) error }) (*sms.TemplateRecord, error) {
	var (
		rec        sms.TemplateRecord
		isPlatform bool
		variables  []byte
		createdAt  sql.NullTime
	)
	if err := row.Scan(
		&rec.ID, &rec.UserID, &isPlatform, &rec.Name, &rec.Scene, &rec.Content,
		&variables, &rec.RejectReason, &rec.Status, &createdAt,
	); err != nil {
		return nil, err
	}
	rec.IsPlatform = isPlatform
	rec.CreatedAt = nullTimePtr(createdAt)
	vars, err := decodeVariablesJSON(variables)
	if err != nil {
		return nil, fmt.Errorf("adapter: 模板 %d 的 variables_json 非法: %w", rec.ID, err)
	}
	rec.Variables = vars
	return &rec, nil
}

// ─────────────────────────────────────────────────────────────
// 发送批次
// ─────────────────────────────────────────────────────────────

// ListMessages 分页列出该租户的发送批次，按 created_at 倒序。
//
// q.Statuses 是 **DB 词表集合**（服务层已完成 spec→DB 映射），空集合表示不过滤。
func (r *SMSReadRepo) ListMessages(
	ctx context.Context, q sms.MessageListQuery,
) ([]sms.MessageRecord, int64, error) {
	if err := r.ready(); err != nil {
		return nil, 0, err
	}
	if q.UserID == 0 {
		return nil, 0, errors.New("adapter: 批次列表的 user_id 不能为 0")
	}
	limit, offset, err := pageArgs(q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}
	statusCSV, err := statusCSVArg(q.Statuses)
	if err != nil {
		return nil, 0, err
	}
	// 时间参数用 sql.NullTime 而不是裸 nil：
	//   · 驱动把 sql.NullTime{Valid:false} 序列化为**有类型的** NULL，
	//     与列类型（DATETIME）的相容性由驱动的 column 元数据推导；
	//   · untyped nil 在部分 MySQL 分支/连接模式下会被当作字符串 "NULL"
	//     参与比较，`? IS NULL` 于是为假，过滤条件静默失效（返回全量）。
	// 两条查询的参数列表必须与 messageListWhere 的四组谓词一一对应：
	// (user_id) (statusCSV×2) (from×2) (to×2)。
	fromArg := sql.NullTime{}
	if q.From != nil {
		fromArg = sql.NullTime{Time: q.From.UTC(), Valid: true}
	}
	toArg := sql.NullTime{}
	if q.To != nil {
		toArg = sql.NullTime{Time: q.To.UTC(), Valid: true}
	}

	var total int64
	if err = r.db.QueryRowContext(ctx, countMessagesSQL,
		q.UserID, statusCSV, statusCSV, fromArg, fromArg, toArg, toArg,
	).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计用户 %d 的发送批次失败: %w", q.UserID, err)
	}

	rows, err := r.db.QueryContext(ctx, listMessagesSQL,
		q.UserID, statusCSV, statusCSV, fromArg, fromArg, toArg, toArg,
		limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 列出用户 %d 的发送批次失败: %w", q.UserID, err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sms.MessageRecord, 0, limit)
	for rows.Next() {
		rec, serr := scanMessageRow(rows)
		if serr != nil {
			return nil, 0, serr
		}
		out = append(out, *rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历批次结果集失败: %w", rerr)
	}
	return out, total, nil
}

// GetMessage 读取单个发送批次；越权/不存在返回 sms.ErrMessageNotFound。
func (r *SMSReadRepo) GetMessage(
	ctx context.Context, userID, id uint64,
) (*sms.MessageRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errors.New("adapter: 批次详情的 user_id 不能为 0")
	}
	if id == 0 {
		return nil, errors.New("adapter: 批次 ID 不能为 0")
	}
	rec, err := scanMessageRow(r.db.QueryRowContext(ctx, getMessageSQL, id, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sms.ErrMessageNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取批次 %d 失败: %w", id, err)
	}
	return rec, nil
}

// ListRecipients 按批次主键分页读取号码明细（按 seq 升序）。
//
// 归属判定由调用方先经 GetMessage 完成（见文件头）；这里拒绝 0 值主键。
func (r *SMSReadRepo) ListRecipients(
	ctx context.Context, messageID uint64, limit, offset int,
) ([]sms.RecipientRecord, int64, error) {
	if err := r.ready(); err != nil {
		return nil, 0, err
	}
	if messageID == 0 {
		return nil, 0, errors.New("adapter: 号码明细的批次 ID 不能为 0")
	}
	lim, off, err := pageArgs(limit, offset)
	if err != nil {
		return nil, 0, err
	}

	var total int64
	if err = r.db.QueryRowContext(ctx, countRecipientsSQL, messageID).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计批次 %d 的号码明细失败: %w", messageID, err)
	}

	rows, err := r.db.QueryContext(ctx, listRecipientsSQL, messageID, lim, off)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 列出批次 %d 的号码明细失败: %w", messageID, err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sms.RecipientRecord, 0, lim)
	for rows.Next() {
		var rec sms.RecipientRecord
		var billable int64
		if serr := rows.Scan(
			&rec.ID, &rec.PhoneMasked, &rec.Status,
			&rec.ReasonText, &rec.ProviderCode, &billable,
		); serr != nil {
			return nil, 0, fmt.Errorf("adapter: 扫描号码明细行失败: %w", serr)
		}
		rec.BillableCount = billable
		out = append(out, rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历号码明细结果集失败: %w", rerr)
	}
	return out, total, nil
}

// AggregateMessages 按 q.GroupBy 分组汇总。
//
// 三个维度各用一条**固定** SQL（不拼接用户输入）：GROUP BY 的关键字由
// 服务层白名单校验后传入，适配器用 switch 选择常量语句，默认分支显式报错。
func (r *SMSReadRepo) AggregateMessages(
	ctx context.Context, q sms.MessageAggregateQuery,
) ([]sms.AggregateRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if q.UserID == 0 {
		return nil, errors.New("adapter: 聚合查询的 user_id 不能为 0")
	}
	if q.From.IsZero() || q.To.IsZero() {
		return nil, errors.New("adapter: 聚合查询的 from / to 必须明确")
	}
	if q.To.Before(q.From) {
		return nil, errors.New("adapter: 聚合查询的 to 不能早于 from")
	}

	var query string
	switch q.GroupBy {
	case sms.GroupByDay:
		query = aggregateByDaySQL
	case sms.GroupByTemplate:
		query = aggregateByTemplateSQL
	case sms.GroupBySignature:
		query = aggregateBySignatureSQL
	default:
		return nil, fmt.Errorf("adapter: 不支持的聚合维度 %q", q.GroupBy)
	}

	rows, err := r.db.QueryContext(ctx, query, q.UserID, q.From.UTC(), q.To.UTC())
	if err != nil {
		return nil, fmt.Errorf("adapter: 聚合发送数据失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sms.AggregateRecord, 0, 32)
	for rows.Next() {
		var rec sms.AggregateRecord
		if serr := rows.Scan(
			&rec.Key, &rec.Total, &rec.Success, &rec.Failed,
			&rec.Blocked, &rec.BillableCount,
		); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描聚合行失败: %w", serr)
		}
		out = append(out, rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历聚合结果集失败: %w", rerr)
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────
// 内部工具
// ─────────────────────────────────────────────────────────────

// scanMessageRow 扫描一行批次；列序必须与 messageReadColumns 一致。
//
// `signature_id` / `template_id` 是 BIGINT UNSIGNED NULL：负值只可能来自
// 数据损坏，转 uint64 前必须显式拒绝（-1 会静默变成 18446744073709551615）。
func scanMessageRow(row interface{ Scan(...any) error }) (*sms.MessageRecord, error) {
	var (
		rec          sms.MessageRecord
		signatureID  sql.NullInt64
		templateID   sql.NullInt64
		templateName sql.NullString
	)
	if err := row.Scan(
		&rec.ID, &rec.BatchNo, &signatureID, &rec.SignatureName,
		&templateID, &templateName, &rec.Status,
		&rec.RecipientCount, &rec.SuccessCount, &rec.BlockedCount,
		&rec.BillableCount, &rec.ChargeCents, &rec.CreatedAt,
	); err != nil {
		return nil, err
	}
	sid, err := nullUint64(signatureID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 批次 %d 的 signature_id 非法: %w", rec.ID, err)
	}
	tid, err := nullUint64(templateID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 批次 %d 的 template_id 非法: %w", rec.ID, err)
	}
	rec.SignatureID = sid
	rec.TemplateID = tid
	if templateName.Valid {
		name := templateName.String
		rec.TemplateName = &name
	}
	return &rec, nil
}

// statusCSVArg 把落库状态集合拼成 FIND_IN_SET 用的逗号串。
//
// 两个约束：
//   - **空集合必须返回空串**（SQL 里 `” = ”` 命中「不过滤」分支），
//     不能直接 `strings.Join` 后得到 "" 之外的任何值；
//   - **集合内元素必须来自落库闭集词表**（pending/partial/success/failed/
//     blocked/unknown）。值来自服务层，但适配器仍校验一次：`FIND_IN_SET`
//     的第一个参数是逗号分隔值列表，含逗号或引号的输入会改变语义。
func statusCSVArg(statuses []string) (string, error) {
	if len(statuses) == 0 {
		return "", nil
	}
	seen := make(map[string]struct{}, len(statuses))
	for _, s := range statuses {
		if _, ok := messageStatusVocabulary[s]; !ok {
			return "", fmt.Errorf("adapter: 批次状态 %q 不在落库词表内", s)
		}
		seen[s] = struct{}{}
	}
	// 保持输入顺序（去掉重复）：FIND_IN_SET 对顺序不敏感，但稳定的 SQL
	// 文本让 sqlmock 的片段匹配可复现。
	out := make([]string, 0, len(statuses))
	for _, s := range statuses {
		if _, dup := seen[s]; !dup {
			continue
		}
		delete(seen, s)
		out = append(out, s)
	}
	return strings.Join(out, ","), nil
}

// messageStatusVocabulary 是 `sms_messages.status` 的落库闭集
// （与迁移 000039 的 `ck_sms_status` 一致）。
var messageStatusVocabulary = map[string]struct{}{
	"pending": {},
	"partial": {},
	"success": {},
	"failed":  {},
	"blocked": {},
	"unknown": {},
}

// decodeVariablesJSON 解析 `variables_json`。
//
// NULL → nil（服务层会渲染为 `[]`）；非法 JSON → 错误（数据损坏必须暴露，
// 静默当成空列表会让发送页漏填变量，用户收到缺参数的短信）。
func decodeVariablesJSON(raw []byte) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var vars []string
	if err := json.Unmarshal(raw, &vars); err != nil {
		return nil, err
	}
	if vars == nil {
		return []string{}, nil
	}
	return vars, nil
}
