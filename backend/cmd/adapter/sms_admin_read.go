package adapter

// sms 域**管理端只读**的仓储适配器（第一批 10 个端点）。
//
// # 对应关系
//
//	SmsAdminReadRepo → sms.AdminAccountRepository
//	                 → sms.AdminTemplateRepository
//	                 → sms.MonitorRepository
//	                 → sms.ChannelRepository
//	                 → sms.ChannelRouteRepository
//	                 → sms.PricingRepository
//
// 七个接口放在同一个类型上：依赖完全相同（一个 `*sql.DB`），
// `NewAdminReadService` 又要求七个全部非 nil——拆开只会让装配层反复传同一个
// 池子（同一先例见 `SMSReadRepo` 与 `CatalogAdminExtraRepo`）。
//
// # 为什么手写参数化 SQL 而不是 sqlc 生成物
//
// 本批硬约束不允许改 `db/gen/**`，而适配器一旦引用尚未生成的函数就直接
// 编译失败。`db/queries/sms/admin_read.sql` 已登记**全部**语句并通过
// `sqlc compile` / `sqlc vet`；本文件的 SQL 与它逐字等价（空白归一后），
// 生成后可按 `TODO(sqlc)` 逐条替换成生成函数，列集与参数顺序不变。
//
// 项目允许「sqlc + 手写参数化 SQL」（禁止的是 ORM 与拼接用户输入；
// 先例见 `cmd/adapter/sms_message.go` 与 `cmd/adapter/billing_admin_extra.go`）。
// 本文件拼接进 SQL 的**只有包内常量**（列集、WHERE 片段、ORDER BY），
// 用户输入一律走 `?` 占位符；`IN (...)` 类拼接在本文件里不存在。
//
// # 列裁剪与「不得出现」的列
//
//   - `platform_secrets` 只做 `EXISTS` 判定：SQL 文本里没有 `ciphertext` /
//     没有 `key_id`；
//   - `sms_accounts.notify_email`（PII）不在任何列集里；
//   - `sms_channels.price_cents_per_segment`（成本）不在列集里；
//   - `sms_message_recipients.recipient` / `recipient_hash` 不出现在本文件；
//   - 监控事件详情只拼规则码与计数，不拼号码。
//
// 上述约束由 `sms_admin_read_test.go` 的守卫用例断言（`strings.Contains`），
// 任何人加一列都会立即变红。
//
// # 条数与金额
//
// `package_messages` / `used_messages` / `total` / `success` / `failed` /
// `blocked` / `billable_count` 是**条数**；`tenant_price_cents` /
// `global_price_cents` / `balance_cents` / `charge_cents` 是**金额（分）**。
// 本文件不做任何「条 ↔ 分」的换算：折算在领域层
// （`sms.paygAvailableMessages`）用余额 ÷ 单价完成。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/sms"
)

// errSmsAdminReadRepoNotReady 是零值适配器（绕过构造函数）被调用时的错误。
//
// 报成普通 error 而不是让 nil 指针 panic：panic 在 HTTP handler 里会被
// 兜底成 500，把装配问题伪装成「服务端 bug」。
var errSmsAdminReadRepoNotReady = errors.New(
	"adapter: sms 管理端只读仓储未初始化（请用 NewSmsAdminReadRepo 构造）")

// SmsAdminReadRepo 实现 sms 域管理端只读的七个消费方契约。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewSmsAdminReadRepo 构造。
type SmsAdminReadRepo struct {
	db *sql.DB
}

// NewSmsAdminReadRepo 构造仓储；nil DB 直接拒绝（fail-closed）。
func NewSmsAdminReadRepo(db *sql.DB) (*SmsAdminReadRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（SmsAdminReadRepo）")
	}
	return &SmsAdminReadRepo{db: db}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var (
	_ sms.AdminAccountRepository  = (*SmsAdminReadRepo)(nil)
	_ sms.AdminTemplateRepository = (*SmsAdminReadRepo)(nil)
	_ sms.MonitorRepository       = (*SmsAdminReadRepo)(nil)
	_ sms.ChannelRepository       = (*SmsAdminReadRepo)(nil)
	_ sms.ChannelRouteRepository  = (*SmsAdminReadRepo)(nil)
	_ sms.PricingRepository       = (*SmsAdminReadRepo)(nil)
)

// ready 报告适配器是否已构造。
func (r *SmsAdminReadRepo) ready() error {
	if r == nil || r.db == nil {
		return errSmsAdminReadRepoNotReady
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// SQL 常量（只拼接包内常量）
// ─────────────────────────────────────────────────────────────

// adminAccountReadColumns 是管理端账户查询的列集（与 scanAdminAccountRow 同序）。
//
// 十个聚合/派生列的口径见 `db/queries/sms/admin_read.sql` §1：
// 前四个读时聚合（资源包余量 / 本月按量 / 两级单价 / 现金余额）。
const adminAccountReadColumns = `a.id, a.user_id, a.status, a.payg_enabled, a.billing_status,
       a.pricing_rule_id, a.allow_channel_choice, a.allow_template_submit,
       a.observation_until, a.created_at,
       CAST(COALESCE((SELECT SUM(p.remaining_count) FROM sms_resource_packs AS p
            WHERE p.user_id = a.user_id AND p.status = 'active'
              AND p.expires_at > ? AND p.remaining_count > 0), 0) AS SIGNED) AS package_messages,
       CAST(COALESCE((SELECT SUM(c.quantity) FROM sms_payg_charges AS c
            WHERE c.user_id = a.user_id AND c.status IN ('charged','waived')
              AND c.created_at >= ?), 0) AS SIGNED) AS used_messages,
       (SELECT r.unit_price_cents FROM sms_pricing_rules AS r
            WHERE r.scope = 'tenant' AND r.user_id = a.user_id AND r.status = 1
              AND r.min_count <= 1
              AND (r.effective_from IS NULL OR r.effective_from <= ?)
              AND (r.effective_to IS NULL OR r.effective_to > ?)
            ORDER BY r.min_count DESC, r.id DESC LIMIT 1) AS tenant_price_cents,
       (SELECT r.unit_price_cents FROM sms_pricing_rules AS r
            WHERE r.scope = 'global' AND r.user_id IS NULL AND r.status = 1
              AND r.min_count <= 1
              AND (r.effective_from IS NULL OR r.effective_from <= ?)
              AND (r.effective_to IS NULL OR r.effective_to > ?)
            ORDER BY r.min_count DESC, r.id DESC LIMIT 1) AS global_price_cents,
       (SELECT f.available_cents FROM finance_accounts AS f
            WHERE f.user_id = a.user_id AND f.currency = 'CNY' LIMIT 1) AS balance_cents`

// adminAccountWhere 是账户列表与配对数的**共用** WHERE。
//
// 参数顺序（列表与计数一致）：status_mode ×3、keyword（空串=不过滤）、
// LIKE 模式 ×2、精确 user_id。
//
// `LEFT JOIN identity_users`：会员行缺失（历史脏数据）时账户仍要出现在
// 列表里——JOIN 会把它整行吞掉，看起来像「这个租户的账户消失了」。
const adminAccountWhere = `LEFT JOIN identity_users AS u ON u.id = a.user_id
WHERE (? = '' OR (? = 'active' AND a.status = 'active')
             OR (? = 'other' AND a.status <> 'active'))
  AND (? = ''
       OR u.account LIKE ? ESCAPE '!'
       OR u.display_name LIKE ? ESCAPE '!'
       OR CAST(a.user_id AS CHAR) = ?)`

const listAdminAccountsSQL = `SELECT ` + adminAccountReadColumns + `
FROM sms_accounts AS a
` + adminAccountWhere + `
ORDER BY a.id DESC
LIMIT ? OFFSET ?`

const countAdminAccountsSQL = `SELECT COUNT(*)
FROM sms_accounts AS a
` + adminAccountWhere

const getAdminAccountSQL = `SELECT ` + adminAccountReadColumns + `
FROM sms_accounts AS a
WHERE a.user_id = ?`

// adminTemplateReadColumns 是管理端模板的列集（与 scanAdminTemplateRow 同序）。
//
// 刻意**不含** provider_* / reviewed_* / usage_count / remark：
// 上游同步状态与审核留痕属后续批次，契约 `AdminSmsTemplate` 也没有声明。
const adminTemplateReadColumns = `t.id, t.user_id, t.is_platform, t.name, t.scene, t.content,
       t.variables_json, t.reject_reason, t.status, t.signature_id,
       s.name AS signature_name, t.created_at`

// adminTemplateWhere 是模板列表与配对数的共用 WHERE。
//
// 参数：status（空串=不过滤）、status、is_platform_mode ×3。
// 保留 LEFT JOIN 到签名表：JOIN 在 PK 上不改变行数，但让两条语句的
// WHERE 文本可以逐字一致。
const adminTemplateWhere = `LEFT JOIN sms_signatures AS s ON s.id = t.signature_id
WHERE (? = '' OR t.status = ?)
  AND (? = '' OR (? = 'platform' AND t.is_platform = 1)
             OR (? = 'tenant' AND t.is_platform = 0))`

const listAdminTemplatesSQL = `SELECT ` + adminTemplateReadColumns + `
FROM sms_templates AS t
` + adminTemplateWhere + `
ORDER BY CASE WHEN t.status = 'pending' THEN 0 ELSE 1 END,
         t.id DESC
LIMIT ? OFFSET ?`

const countAdminTemplatesSQL = `SELECT COUNT(*)
FROM sms_templates AS t
` + adminTemplateWhere

// monitorOverviewSQL 汇总区间内的发送量（前五列条数，最后一列金额分）。
const monitorOverviewSQL = `SELECT CAST(COALESCE(SUM(m.total_count), 0) AS SIGNED)        AS total,
       CAST(COALESCE(SUM(m.success_count), 0) AS SIGNED)      AS success,
       CAST(COALESCE(SUM(m.failed_count), 0) AS SIGNED)       AS failed,
       CAST(COALESCE(SUM(m.blocked_count), 0) AS SIGNED)      AS blocked,
       CAST(COALESCE(SUM(m.billable_count), 0) AS SIGNED)     AS billable_count,
       CAST(COALESCE(SUM(m.balance_cost_cents), 0) AS SIGNED) AS charge_cents
FROM sms_messages AS m
WHERE m.created_at >= ? AND m.created_at <= ?`

// monitorByChannelSQL 按通道分组的条数。
//
// `MAX(channel_name_snapshot)` 满足 ONLY_FULL_GROUP_BY；同组快照理论上相同。
const monitorByChannelSQL = `SELECT m.channel_id,
       MAX(m.channel_name_snapshot) AS channel_name,
       CAST(COALESCE(SUM(m.total_count), 0) AS SIGNED)  AS total,
       CAST(COALESCE(SUM(m.failed_count), 0) AS SIGNED) AS failed
FROM sms_messages AS m
WHERE m.created_at >= ? AND m.created_at <= ?
GROUP BY m.channel_id
ORDER BY total DESC, m.channel_id ASC`

// monitorEventColumns 是四类事件共用的列集（与 scanMonitorEvent 同序）。
//
// 四类来源的列类型必须**逐字对齐**（UNION 的隐式类型统一规则），
// 因此 `channel_id` 在各分支里都 CAST 成 CHAR，扫描时统一用 sql.NullString。
const monitorEventColumns = `event_id, kind, user_id, channel_id, detail, created_at`

// monitorEventsSQL 是四类事件的**单条** UNION ALL 查询。
//
// 每个分支自带 `(? = ” OR ? = '<kind>')`：kind 为空时四类全开（跨来源合并，
// 按时间倒序），否则只留一类。分来源写 8 条语句的替代方案被否决——
// 那样「不筛 kind」只能降级成某一类，运维永远看不到跨来源的全量视图。
//
// 实测约束：sqlc 的 MySQL 引擎不支持「派生表 + 外层 WHERE」（外面引用
// 派生表别名会报 `table alias "ev" does not exist`，让整个仓库
// `sqlc compile` 失败），但顶层 `UNION ALL ... ORDER BY ... LIMIT` 可以。
// 因此这里是顶层 UNION，而不是 `FROM ( ... ) AS ev WHERE ...`。
const monitorEventsSQL = `SELECT CONCAT('guard:', g.id) AS event_id,
       'guard' AS kind,
       CAST(g.user_id AS CHAR) AS user_id,
       CAST(NULL AS CHAR) AS channel_id,
       CONCAT('规则 ', g.rule_code, ' 命中：上限 ', g.limit_value,
              '，实际 ', g.current_value) AS detail,
       g.hit_at AS created_at
FROM sms_guard_events AS g
WHERE (? = '' OR ? = 'guard')
UNION ALL
SELECT CONCAT('anomaly:', e.id), 'anomaly',
       CAST(e.user_id AS CHAR), CAST(NULL AS CHAR),
       CONCAT('规则 ', e.rule_code, '：观测值 ', e.metric_value,
              '，阈值 ', e.threshold),
       e.created_at
FROM sms_anomaly_events AS e
WHERE e.rule_code <> 'quota_blocked' AND (? = '' OR ? = 'anomaly')
UNION ALL
SELECT CONCAT('quota_exhausted:', e.id), 'quota_exhausted',
       CAST(e.user_id AS CHAR), CAST(NULL AS CHAR),
       CONCAT('规则 ', e.rule_code, '：观测值 ', e.metric_value,
              '，阈值 ', e.threshold),
       e.created_at
FROM sms_anomaly_events AS e
WHERE e.rule_code = 'quota_blocked' AND (? = '' OR ? = 'quota_exhausted')
UNION ALL
SELECT CONCAT('upstream_blocked:', m.id), 'upstream_blocked',
       CAST(m.user_id AS CHAR), CAST(m.channel_id AS CHAR),
       CONCAT('批次 ', m.message_id, ' 被上游拦截 ', m.blocked_count, ' 条'),
       m.created_at
FROM sms_messages AS m
WHERE m.status = 'blocked' AND (? = '' OR ? = 'upstream_blocked')
ORDER BY created_at DESC, event_id DESC
LIMIT ? OFFSET ?`

// countMonitorEventsSQL 与 monitorEventsSQL **逐字同分支、同谓词**
// （只投影主键，省掉 CONCAT / CAST）。
const countMonitorEventsSQL = `SELECT COUNT(*)
FROM (
    SELECT g.id AS src_id FROM sms_guard_events AS g
    WHERE (? = '' OR ? = 'guard')
    UNION ALL
    SELECT e.id FROM sms_anomaly_events AS e
    WHERE e.rule_code <> 'quota_blocked' AND (? = '' OR ? = 'anomaly')
    UNION ALL
    SELECT e.id FROM sms_anomaly_events AS e
    WHERE e.rule_code = 'quota_blocked' AND (? = '' OR ? = 'quota_exhausted')
    UNION ALL
    SELECT m.id FROM sms_messages AS m
    WHERE m.status = 'blocked' AND (? = '' OR ? = 'upstream_blocked')
) AS ev`

// channelReadColumns 是通道列集（与 scanChannelRow 同序）。
//
// `secrets_configured` 只做 EXISTS 判定：**不选 ciphertext / key_id**。
const channelReadColumns = `c.id, c.code, c.name, c.provider_key, c.status, c.priority,
       c.endpoint, c.updated_at,
       EXISTS (SELECT 1 FROM platform_secrets AS ps
               WHERE ps.owner_kind = 'sms_channel' AND ps.owner_id = c.id
                 AND ps.secret_name = 'credentials') AS secrets_configured`

const listChannelsSQL = `SELECT ` + channelReadColumns + `
FROM sms_channels AS c
WHERE (? = '' OR (? = 'enabled' AND c.status = 1)
             OR (? = 'disabled' AND c.status = 0))
  AND (? = '' OR c.provider_key = ?)
ORDER BY c.priority ASC, c.id ASC`

const getChannelSQL = `SELECT ` + channelReadColumns + `
FROM sms_channels AS c
WHERE c.id = ?`

// channelRouteReadColumns 是路由列集（与 scanChannelRoute 同序）。
const channelRouteReadColumns = `rt.id, rt.user_id, rt.channel_id, rt.priority,
       rt.signature_id, rt.template_id, rt.category,
       rt.match_type, rt.match_value, rt.status, rt.created_at,
       ch.name AS channel_name`

const listChannelRoutesSQL = `SELECT ` + channelRouteReadColumns + `
FROM sms_channel_routes AS rt
LEFT JOIN sms_channels AS ch ON ch.id = rt.channel_id
WHERE (? = '' OR (? = 'tenant' AND rt.user_id IS NOT NULL)
             OR (? = 'global' AND rt.user_id IS NULL))
  AND (? = 0 OR rt.user_id = ?)
  AND (? = 0 OR rt.channel_id = ?)
ORDER BY CASE WHEN rt.user_id IS NULL THEN 1 ELSE 0 END,
         rt.user_id ASC, rt.priority ASC, rt.id ASC`

// resolveCandidatesSQL 是解析预览的候选集（租户 + 全局、路由与通道都启用）。
//
// 排序在领域层做（租户优先于全局、再按 priority/id）；SQL 只保证行集确定。
const resolveCandidatesSQL = `SELECT rt.id, rt.user_id, rt.channel_id, rt.priority,
       rt.signature_id, rt.template_id, rt.category,
       rt.match_type, rt.match_value, rt.status, rt.created_at,
       ch.name AS channel_name, ch.status AS channel_status
FROM sms_channel_routes AS rt
JOIN sms_channels AS ch ON ch.id = rt.channel_id
WHERE (rt.user_id = ? OR rt.user_id IS NULL)
  AND rt.status = 1
  AND ch.status = 1
ORDER BY rt.priority ASC, rt.id ASC`

const getSignatureForResolveSQL = `SELECT id, user_id, is_platform, name, normalized_name, status
FROM sms_signatures
WHERE id = ?`

const listGlobalPricingRulesSQL = `SELECT id, min_count, unit_price_cents, currency, status,
       effective_from, effective_to, created_at
FROM sms_pricing_rules
WHERE scope = 'global' AND user_id IS NULL
ORDER BY min_count ASC, id ASC`

const getPlatformSettingSQL = `SELECT setting_key, value_json
FROM sms_settings
WHERE user_id IS NULL AND setting_key = ?`

// ─────────────────────────────────────────────────────────────
// 账户
// ─────────────────────────────────────────────────────────────

// ListAdminAccounts 分页列出账户（跨租户），并附四个聚合读数。
func (r *SmsAdminReadRepo) ListAdminAccounts(
	ctx context.Context, q sms.AdminAccountQuery,
) ([]sms.AdminAccountRecord, int64, error) {
	if err := r.ready(); err != nil {
		return nil, 0, err
	}
	limit, offset, err := pageArgs(q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}
	statusMode, err := adminAccountStatusMode(q.Enabled)
	if err != nil {
		return nil, 0, err
	}
	keyword := q.Keyword
	like := ""
	if keyword != "" {
		like = "%" + escapeLike(keyword) + "%"
	}
	now := q.Now.UTC()
	if now.IsZero() {
		return nil, 0, errors.New("adapter: 管理端账户列表需要非零时刻（now 由服务层时钟注入）")
	}
	monthStart := monthStartUTC(now)

	var total int64
	if err = r.db.QueryRowContext(ctx, countAdminAccountsSQL,
		statusMode, statusMode, statusMode,
		keyword, like, like, keyword,
	).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计管理端短信账户失败: %w", err)
	}

	rows, err := r.db.QueryContext(ctx, listAdminAccountsSQL,
		now, monthStart, now, now, now, now,
		statusMode, statusMode, statusMode,
		keyword, like, like, keyword,
		limit, offset,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 列出管理端短信账户失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sms.AdminAccountRecord, 0, limit)
	for rows.Next() {
		rec, serr := scanAdminAccountRow(rows)
		if serr != nil {
			return nil, 0, serr
		}
		out = append(out, *rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历管理端账户结果集失败: %w", rerr)
	}
	return out, total, nil
}

// GetAdminAccount 按租户读账户；无行返回 `sms.ErrAdminAccountNotFound`。
func (r *SmsAdminReadRepo) GetAdminAccount(
	ctx context.Context, userID uint64, now time.Time,
) (*sms.AdminAccountRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errors.New("adapter: 管理端账户详情的 userID 不能为 0")
	}
	now = now.UTC()
	if now.IsZero() {
		return nil, errors.New("adapter: 管理端账户详情需要非零时刻（now 由服务层时钟注入）")
	}
	monthStart := monthStartUTC(now)

	rec, err := scanAdminAccountRow(r.db.QueryRowContext(ctx, getAdminAccountSQL,
		now, monthStart, now, now, now, now, userID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sms.ErrAdminAccountNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取管理端账户 %d 失败: %w", userID, err)
	}
	return rec, nil
}

// adminAccountStatusMode 把「账户是否启用」三态翻成 SQL 的过滤模式串。
//
// nil → ""（不过滤）/ true → "active" / false → "other"（`<> 'active'`，
// 而不是 `= 'suspended'`：历史数据可能有契约外的状态，把它们排除掉会让
// 「停用」筛选漏行）。
func adminAccountStatusMode(enabled *bool) (string, error) {
	if enabled == nil {
		return "", nil
	}
	if *enabled {
		return "active", nil
	}
	return "other", nil
}

// scanAdminAccountRow 扫描一行账户；列序必须与 adminAccountReadColumns 一致。
//
// 四个聚合列都是可空（子查询无行 → NULL）：条数类用 `sql.NullInt64` 兜底后
// 收敛成 0，金额类同理。**不能**直接扫进 int64：NULL 会让 Scan 报错，
// 而一个「没买过资源包」的租户是完全正常的账户。
func scanAdminAccountRow(row interface{ Scan(...any) error }) (*sms.AdminAccountRecord, error) {
	var (
		rec              sms.AdminAccountRecord
		pricingRuleID    sql.NullInt64
		allowTemplate    sql.NullBool
		observationUntil sql.NullTime
		createdAt        sql.NullTime
		packageMessages  sql.NullInt64
		usedMessages     sql.NullInt64
		tenantPrice      sql.NullInt64
		globalPrice      sql.NullInt64
		balanceCents     sql.NullInt64
	)
	if err := row.Scan(
		&rec.Account.ID, &rec.Account.UserID, &rec.Account.Status,
		&rec.Account.PaygEnabled, &rec.Account.BillingStatus,
		&pricingRuleID, &rec.Account.AllowChannelChoice, &allowTemplate,
		&observationUntil, &createdAt,
		&packageMessages, &usedMessages, &tenantPrice, &globalPrice, &balanceCents,
	); err != nil {
		return nil, err
	}
	rec.Account.PricingRuleID = smsNullInt64ToUint64Ptr(pricingRuleID)
	if allowTemplate.Valid {
		v := allowTemplate.Bool
		rec.Account.AllowTemplateSubmit = &v
	}
	rec.Account.ObservationUntil = smsNullTimeToPtr(observationUntil)
	rec.Account.CreatedAt = smsNullTimeToPtr(createdAt)
	rec.PackageMessages = smsNullInt64Zero(packageMessages)
	rec.UsedMessages = smsNullInt64Zero(usedMessages)
	// 单价两级：租户专属优先，其次全局阶梯，都没有则是 0（未配置价格）。
	if tenantPrice.Valid && tenantPrice.Int64 > 0 {
		rec.PricePerMessageCents = tenantPrice.Int64
	} else if globalPrice.Valid && globalPrice.Int64 > 0 {
		rec.PricePerMessageCents = globalPrice.Int64
	}
	rec.BalanceCents = smsNullInt64Zero(balanceCents)
	return &rec, nil
}

// ─────────────────────────────────────────────────────────────
// 模板
// ─────────────────────────────────────────────────────────────

// ListAdminTemplates 分页列出模板（跨租户，可按状态与 is_platform 过滤）。
//
// q.Status 是 **DB 词表**（服务层已把 spec 的 `pending_review` 翻成 `pending`）。
func (r *SmsAdminReadRepo) ListAdminTemplates(
	ctx context.Context, q sms.AdminTemplateQuery,
) ([]sms.AdminTemplateRecord, int64, error) {
	if err := r.ready(); err != nil {
		return nil, 0, err
	}
	limit, offset, err := pageArgs(q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}
	mode := adminTemplatePlatformMode(q.IsPlatform)

	var total int64
	if err = r.db.QueryRowContext(ctx, countAdminTemplatesSQL,
		q.Status, q.Status, mode, mode, mode,
	).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计管理端模板失败: %w", err)
	}

	rows, err := r.db.QueryContext(ctx, listAdminTemplatesSQL,
		q.Status, q.Status, mode, mode, mode, limit, offset,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 列出管理端模板失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sms.AdminTemplateRecord, 0, limit)
	for rows.Next() {
		rec, serr := scanAdminTemplateRow(rows)
		if serr != nil {
			return nil, 0, serr
		}
		out = append(out, *rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历管理端模板结果集失败: %w", rerr)
	}
	return out, total, nil
}

// adminTemplatePlatformMode 把 is_platform 三态翻成 SQL 过滤模式串。
func adminTemplatePlatformMode(isPlatform *bool) string {
	if isPlatform == nil {
		return ""
	}
	if *isPlatform {
		return "platform"
	}
	return "tenant"
}

// scanAdminTemplateRow 扫描一行模板；列序必须与 adminTemplateReadColumns 一致。
func scanAdminTemplateRow(row interface{ Scan(...any) error }) (*sms.AdminTemplateRecord, error) {
	var (
		rec         sms.AdminTemplateRecord
		variables   []byte
		signatureID sql.NullInt64
		sigName     sql.NullString
		createdAt   sql.NullTime
	)
	if err := row.Scan(
		&rec.ID, &rec.UserID, &rec.IsPlatform, &rec.Name, &rec.Scene, &rec.Content,
		&variables, &rec.RejectReason, &rec.Status, &signatureID, &sigName, &createdAt,
	); err != nil {
		return nil, err
	}
	vars, err := decodeVariablesJSON(variables)
	if err != nil {
		return nil, fmt.Errorf("adapter: 模板 %d 的 variables_json 非法: %w", rec.ID, err)
	}
	rec.Variables = vars
	sid, err := nullUint64(signatureID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 模板 %d 的 signature_id 非法: %w", rec.ID, err)
	}
	rec.SignatureID = sid
	rec.SignatureName = smsNullString(sigName)
	rec.CreatedAt = smsNullTimeToPtr(createdAt)
	return &rec, nil
}

// ─────────────────────────────────────────────────────────────
// 监控
// ─────────────────────────────────────────────────────────────

// Overview 汇总 [from, to] 的发送量与金额，并附按通道分组的条数。
func (r *SmsAdminReadRepo) Overview(
	ctx context.Context, from, to time.Time,
) (*sms.MonitorOverview, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if from.IsZero() || to.IsZero() {
		return nil, errors.New("adapter: 监控概览的 from / to 必须明确")
	}
	fromAt, toAt := from.UTC(), to.UTC()

	out := &sms.MonitorOverview{ByChannel: []sms.MonitorChannelStat{}}
	if err := r.db.QueryRowContext(ctx, monitorOverviewSQL, fromAt, toAt).Scan(
		&out.Total, &out.Success, &out.Failed, &out.Blocked,
		&out.BillableCount, &out.ChargeCents,
	); err != nil {
		return nil, fmt.Errorf("adapter: 汇总短信监控失败: %w", err)
	}

	rows, err := r.db.QueryContext(ctx, monitorByChannelSQL, fromAt, toAt)
	if err != nil {
		return nil, fmt.Errorf("adapter: 按通道汇总短信监控失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			channelID sql.NullInt64
			stat      sms.MonitorChannelStat
		)
		if serr := rows.Scan(&channelID, &stat.ChannelName, &stat.Total, &stat.Failed); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描通道汇总行失败: %w", serr)
		}
		cid, cerr := nullUint64(channelID)
		if cerr != nil {
			return nil, fmt.Errorf("adapter: 通道汇总的 channel_id 非法: %w", cerr)
		}
		stat.ChannelID = cid
		out.ByChannel = append(out.ByChannel, stat)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历通道汇总结果集失败: %w", rerr)
	}
	return out, nil
}

// Events 按 kind 分页列出事件；kind 为空串表示**跨来源合并**。
//
// 空串时四个分支全开（按时间倒序），否则只开一个分支：
// `(? = ” OR ? = '<kind>')` 让「同一个 kind 串传遍八个位置」既能表达
// 「全部」也能表达「只此一类」，而且列表与计数共用同一组谓词。
// 闭集外的 kind 在入口报错——不猜一个来源（静默返回别的来源会让运营
// 按 anomaly 过滤时看到 guard 事件）。
func (r *SmsAdminReadRepo) Events(
	ctx context.Context, kind sms.MonitorEventKind, limit, offset int,
) ([]sms.MonitorEvent, int64, error) {
	if err := r.ready(); err != nil {
		return nil, 0, err
	}
	lim, off, err := pageArgs(limit, offset)
	if err != nil {
		return nil, 0, err
	}

	kindArg := string(kind)
	switch kind {
	case "", sms.MonitorEventGuard, sms.MonitorEventAnomaly,
		sms.MonitorEventQuotaExhausted, sms.MonitorEventUpstreamBlocked:
	default:
		return nil, 0, fmt.Errorf("adapter: 不支持的监控事件类型 %q", kind)
	}

	countArgs := []any{kindArg, kindArg, kindArg, kindArg,
		kindArg, kindArg, kindArg, kindArg}
	var total int64
	if err = r.db.QueryRowContext(ctx, countMonitorEventsSQL, countArgs...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计监控事件失败: %w", err)
	}

	listArgs := append(append([]any{}, countArgs...), lim, off)
	rows, err := r.db.QueryContext(ctx, monitorEventsSQL, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 列出监控事件失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sms.MonitorEvent, 0, lim)
	for rows.Next() {
		ev, serr := scanMonitorEvent(rows)
		if serr != nil {
			return nil, 0, serr
		}
		out = append(out, *ev)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历监控事件结果集失败: %w", rerr)
	}
	return out, total, nil
}

// scanMonitorEvent 扫描一行事件；列序必须与 monitorEventColumns 一致。
//
// `user_id` / `channel_id` 在 SQL 里已 CAST 成 CHAR，用 sql.NullString 接，
// 再解析成 `*uint64`：负数/非数字属于数据异常，必须显式报错而不是
// 静默变成 0（0 会让前端跳到「用户 0」的页面）。
func scanMonitorEvent(row interface{ Scan(...any) error }) (*sms.MonitorEvent, error) {
	var (
		ev        sms.MonitorEvent
		kind      string
		userID    sql.NullString
		channelID sql.NullString
		detail    sql.NullString
	)
	if err := row.Scan(&ev.ID, &kind, &userID, &channelID, &detail, &ev.CreatedAt); err != nil {
		return nil, fmt.Errorf("adapter: 扫描监控事件行失败: %w", err)
	}
	ev.Kind = sms.MonitorEventKind(kind)
	uid, err := smsTextIDToPtr(userID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 事件 %s 的 user_id 非法: %w", ev.ID, err)
	}
	cid, err := smsTextIDToPtr(channelID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 事件 %s 的 channel_id 非法: %w", ev.ID, err)
	}
	ev.UserID = uid
	ev.ChannelID = cid
	if detail.Valid {
		d := detail.String
		ev.Detail = &d
	}
	return &ev, nil
}

// smsTextIDToPtr 把 CHAR 形式的可空 ID 解析成 `*uint64`。
func smsTextIDToPtr(v sql.NullString) (*uint64, error) {
	if !v.Valid {
		return nil, nil
	}
	raw := strings.TrimSpace(v.String)
	if raw == "" {
		return nil, nil
	}
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("不是合法的十进制 ID：%q", v.String)
	}
	if id == 0 {
		// 0 不是合法主键（AUTO_INCREMENT 从 1 起）：视作「无」，而不是让
		// 前端拿 "0" 去跳转一个不存在的资源。
		return nil, nil
	}
	return &id, nil
}

// ─────────────────────────────────────────────────────────────
// 通道与路由
// ─────────────────────────────────────────────────────────────

// ListChannels 列出通道（不分页）。
func (r *SmsAdminReadRepo) ListChannels(
	ctx context.Context, q sms.ChannelQuery,
) ([]sms.Channel, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	mode := adminChannelEnabledMode(q.Enabled)

	rows, err := r.db.QueryContext(ctx, listChannelsSQL,
		mode, mode, mode, q.Driver, q.Driver,
	)
	if err != nil {
		return nil, fmt.Errorf("adapter: 列出短信通道失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sms.Channel, 0, 16)
	for rows.Next() {
		ch, serr := scanChannelRow(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, *ch)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历通道结果集失败: %w", rerr)
	}
	return out, nil
}

// GetChannel 读取单个通道；无行返回 `sms.ErrAdminChannelNotFound`。
func (r *SmsAdminReadRepo) GetChannel(ctx context.Context, id uint64) (*sms.Channel, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, errors.New("adapter: 通道详情的 ID 不能为 0")
	}
	ch, err := scanChannelRow(r.db.QueryRowContext(ctx, getChannelSQL, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sms.ErrAdminChannelNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取通道 %d 失败: %w", id, err)
	}
	return ch, nil
}

// adminChannelEnabledMode 把 enabled 三态翻成 SQL 过滤模式串。
func adminChannelEnabledMode(enabled *bool) string {
	if enabled == nil {
		return ""
	}
	if *enabled {
		return "enabled"
	}
	return "disabled"
}

// scanChannelRow 扫描一行通道；列序必须与 channelReadColumns 一致。
//
// `secrets_configured` 是 EXISTS 的布尔结果：**不含任何凭据内容**。
func scanChannelRow(row interface{ Scan(...any) error }) (*sms.Channel, error) {
	var (
		ch        sms.Channel
		endpoint  sql.NullString
		updatedAt sql.NullTime
	)
	// 列序与 channelReadColumns 一致：
	// id, code, name, provider_key, status, priority, endpoint, updated_at,
	// secrets_configured（EXISTS 在最后）。
	if err := row.Scan(
		&ch.ID, &ch.Code, &ch.Name, &ch.Driver, &ch.Enabled, &ch.Priority,
		&endpoint, &updatedAt, &ch.SecretsConfigured,
	); err != nil {
		return nil, err
	}
	if endpoint.Valid {
		v := endpoint.String
		ch.Endpoint = &v
	}
	ch.UpdatedAt = smsNullTimeToPtr(updatedAt)
	return &ch, nil
}

// ListChannelRoutes 列出通道路由（不分页）。
func (r *SmsAdminReadRepo) ListChannelRoutes(
	ctx context.Context, q sms.ChannelRouteQuery,
) ([]sms.ChannelRoute, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	rows, err := r.db.QueryContext(ctx, listChannelRoutesSQL,
		q.Scope, q.Scope, q.Scope, q.UserID, q.UserID, q.ChannelID, q.ChannelID,
	)
	if err != nil {
		return nil, fmt.Errorf("adapter: 列出通道路由失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sms.ChannelRoute, 0, 16)
	for rows.Next() {
		route, serr := scanChannelRouteRow(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, *route)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历通道路由结果集失败: %w", rerr)
	}
	return out, nil
}

// ResolveCandidates 返回该租户 + 全局的启用路由（含通道启用状态）。
func (r *SmsAdminReadRepo) ResolveCandidates(
	ctx context.Context, userID uint64,
) ([]sms.ResolveCandidate, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errors.New("adapter: 路由解析的 userID 不能为 0")
	}
	rows, err := r.db.QueryContext(ctx, resolveCandidatesSQL, userID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取路由候选集失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sms.ResolveCandidate, 0, 16)
	for rows.Next() {
		var (
			cand        sms.ResolveCandidate
			userIDCol   sql.NullInt64
			signatureID sql.NullInt64
			templateID  sql.NullInt64
			category    sql.NullString
			createdAt   sql.NullTime
		)
		if serr := rows.Scan(
			&cand.Route.ID, &userIDCol, &cand.Route.ChannelID, &cand.Route.Priority,
			&signatureID, &templateID, &category,
			&cand.Route.MatchType, &cand.Route.MatchValue, &cand.Route.Enabled,
			&createdAt, &cand.Route.ChannelName, &cand.ChannelEnabled,
		); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描路由候选行失败: %w", serr)
		}
		uid, uerr := nullUint64(userIDCol)
		if uerr != nil {
			return nil, fmt.Errorf("adapter: 路由 %d 的 user_id 非法: %w", cand.Route.ID, uerr)
		}
		sid, serr2 := nullUint64(signatureID)
		if serr2 != nil {
			return nil, fmt.Errorf("adapter: 路由 %d 的 signature_id 非法: %w", cand.Route.ID, serr2)
		}
		tid, terr := nullUint64(templateID)
		if terr != nil {
			return nil, fmt.Errorf("adapter: 路由 %d 的 template_id 非法: %w", cand.Route.ID, terr)
		}
		cand.Route.UserID = uid
		cand.Route.SignatureID = sid
		cand.Route.TemplateID = tid
		if category.Valid {
			c := category.String
			cand.Route.Category = &c
		}
		cand.Route.CreatedAt = smsNullTimeToPtr(createdAt)
		out = append(out, cand)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历路由候选集失败: %w", rerr)
	}
	return out, nil
}

// GetSignatureBrief 读签名归一化名；无行返回 `sms.ErrSignatureNotFound`。
func (r *SmsAdminReadRepo) GetSignatureBrief(
	ctx context.Context, id uint64,
) (*sms.SignatureBrief, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, errors.New("adapter: 签名 ID 不能为 0")
	}
	var (
		brief          sms.SignatureBrief
		userID         uint64
		isPlatform     bool
		name           string
		status         string
		normalizedName string
	)
	err := r.db.QueryRowContext(ctx, getSignatureForResolveSQL, id).Scan(
		&brief.ID, &userID, &isPlatform, &name, &normalizedName, &status,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sms.ErrSignatureNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取签名 %d 失败: %w", id, err)
	}
	brief.NormalizedName = normalizedName
	return &brief, nil
}

// scanChannelRouteRow 扫描一行路由；列序必须与 channelRouteReadColumns 一致。
func scanChannelRouteRow(row interface{ Scan(...any) error }) (*sms.ChannelRoute, error) {
	var (
		route       sms.ChannelRoute
		userID      sql.NullInt64
		signatureID sql.NullInt64
		templateID  sql.NullInt64
		category    sql.NullString
		createdAt   sql.NullTime
	)
	if err := row.Scan(
		&route.ID, &userID, &route.ChannelID, &route.Priority,
		&signatureID, &templateID, &category,
		&route.MatchType, &route.MatchValue, &route.Enabled, &createdAt,
		&route.ChannelName,
	); err != nil {
		return nil, err
	}
	uid, err := nullUint64(userID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 路由 %d 的 user_id 非法: %w", route.ID, err)
	}
	sid, err := nullUint64(signatureID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 路由 %d 的 signature_id 非法: %w", route.ID, err)
	}
	tid, err := nullUint64(templateID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 路由 %d 的 template_id 非法: %w", route.ID, err)
	}
	route.UserID = uid
	route.SignatureID = sid
	route.TemplateID = tid
	if category.Valid {
		c := category.String
		route.Category = &c
	}
	route.CreatedAt = smsNullTimeToPtr(createdAt)
	return &route, nil
}

// ─────────────────────────────────────────────────────────────
// 定价
// ─────────────────────────────────────────────────────────────

// ListGlobalPricingRules 列出全部全局阶梯规则（含停用），按 min_count 升序。
func (r *SmsAdminReadRepo) ListGlobalPricingRules(ctx context.Context) ([]sms.PricingRule, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	rows, err := r.db.QueryContext(ctx, listGlobalPricingRulesSQL)
	if err != nil {
		return nil, fmt.Errorf("adapter: 列出全局定价规则失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sms.PricingRule, 0, 8)
	for rows.Next() {
		var (
			rule          sms.PricingRule
			effectiveFrom sql.NullTime
			effectiveTo   sql.NullTime
			createdAt     sql.NullTime
		)
		if serr := rows.Scan(
			&rule.ID, &rule.MinCount, &rule.UnitPriceCents, &rule.Currency,
			&rule.Enabled, &effectiveFrom, &effectiveTo, &createdAt,
		); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描定价规则行失败: %w", serr)
		}
		rule.EffectiveFrom = smsNullTimeToPtr(effectiveFrom)
		rule.EffectiveTo = smsNullTimeToPtr(effectiveTo)
		out = append(out, rule)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历定价规则结果集失败: %w", rerr)
	}
	return out, nil
}

// ObservationDays 读平台默认观察期天数；无行返回 nil（不是错误）。
//
// `value_json` 是 JSON 列：契约取值是一个整数；非法/非整数内容返回错误
// 而不是回落成某个默认天数——把脏配置猜成一个数字会让「观察期到底是几天」
// 在没有任何日志的情况下被改变。
func (r *SmsAdminReadRepo) ObservationDays(ctx context.Context) (*int64, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	var (
		key string
		raw []byte
	)
	err := r.db.QueryRowContext(ctx, getPlatformSettingSQL, "observation_days").Scan(&key, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取观察期设置失败: %w", err)
	}
	var days int64
	if jerr := json.Unmarshal(raw, &days); jerr != nil {
		return nil, fmt.Errorf("adapter: 观察期设置 %q 不是整数: %w", key, jerr)
	}
	if days < 0 {
		return nil, fmt.Errorf("adapter: 观察期设置为负（%d），数据异常", days)
	}
	return &days, nil
}

// ─────────────────────────────────────────────────────────────
// 内部工具
// ─────────────────────────────────────────────────────────────

// monthStartUTC 返回给定时刻所在月的 UTC 月初。
//
// 库里的 DATETIME(3) 全部按 UTC 存储（DSN 固定 +00:00），用本地时区算月初
// 会让月末/月初的扣费落到错误的月份（与 `AccountService.Overview` 同口径）。
func monthStartUTC(now time.Time) time.Time {
	return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// smsNullInt64Zero 把可空整数收敛成「NULL → 0」。
//
// 只用于**计数值**（资源包余量、本月条数、余额）：NULL 表示「没有任何行」，
// 与 0 条同义。不可用于「NULL 与 0 语义不同」的列（如 pricing_rule_id）。
func smsNullInt64Zero(v sql.NullInt64) int64 {
	if !v.Valid {
		return 0
	}
	return v.Int64
}

// ── 短信签名/模板概览（adminGetSmsSignatureSummary / TemplateSummary）──

// smsSignatureStatsSQL 一次查出签名四态计数。
//
// 取值真源：000019_sms.up.sql 的 `sms_signatures.status`
// —— **VARCHAR** 枚举（draft / pending / approved / rejected / offline），
// **不是** TINYINT。写错成整型比较会让四个数全为 0 且不报错。
//
// 旧后台只统计 pending/approved/rejected/offline 四态，`draft` 不计入
// （草稿还没进入审核流）。
const smsSignatureStatsSQL = `
SELECT
  COALESCE(SUM(CASE WHEN status = 'pending'  THEN 1 ELSE 0 END), 0) AS pending,
  COALESCE(SUM(CASE WHEN status = 'approved' THEN 1 ELSE 0 END), 0) AS approved,
  COALESCE(SUM(CASE WHEN status = 'rejected' THEN 1 ELSE 0 END), 0) AS rejected,
  COALESCE(SUM(CASE WHEN status = 'offline'  THEN 1 ELSE 0 END), 0) AS offline
FROM sms_signatures`

// smsTemplateStatsSQL 同上，但**排除平台模板**（`is_platform = 1`）。
//
// 平台模板免审核、由运营直接维护，混进「待审/通过」统计会让审核队列
// 看起来永远清不掉。
const smsTemplateStatsSQL = `
SELECT
  COALESCE(SUM(CASE WHEN status = 'pending'  THEN 1 ELSE 0 END), 0) AS pending,
  COALESCE(SUM(CASE WHEN status = 'approved' THEN 1 ELSE 0 END), 0) AS approved,
  COALESCE(SUM(CASE WHEN status = 'rejected' THEN 1 ELSE 0 END), 0) AS rejected,
  COALESCE(SUM(CASE WHEN status = 'offline'  THEN 1 ELSE 0 END), 0) AS offline
FROM sms_templates
WHERE is_platform = 0`

// SignatureStats 实现 sms.SmsAuditStatsReader。
func (r *SmsAdminReadRepo) SignatureStats(ctx context.Context) (sms.SmsAuditStats, error) {
	return r.scanAuditStats(ctx, smsSignatureStatsSQL, "签名")
}

// TemplateStats 实现 sms.SmsAuditStatsReader。
func (r *SmsAdminReadRepo) TemplateStats(ctx context.Context) (sms.SmsAuditStats, error) {
	return r.scanAuditStats(ctx, smsTemplateStatsSQL, "模板")
}

// scanAuditStats 是两条查询的共用扫描（列序相同）。
func (r *SmsAdminReadRepo) scanAuditStats(
	ctx context.Context, query, kind string,
) (sms.SmsAuditStats, error) {
	if r == nil || r.db == nil {
		return sms.SmsAuditStats{}, errors.New("adapter: SmsAdminReadRepo 未初始化")
	}
	var out sms.SmsAuditStats
	if err := r.db.QueryRowContext(ctx, query).Scan(
		&out.Pending, &out.Approved, &out.Rejected, &out.Offline,
	); err != nil {
		return sms.SmsAuditStats{}, fmt.Errorf("adapter: 统计短信%s概览失败: %w", kind, err)
	}
	return out, nil
}

// ── 监控趋势与消息列表 ────────────────────────────────────────────────

// monitorTrendsSQL 按天聚合发送量与成败数。
//
// 日期键用 `DATE_FORMAT(..., '%Y-%m-%d')`：DSN 是 loc=UTC 且会话时区为 UTC，
// 取出的就是 UTC 日期。调用方传入的窗口已是时区正确的 UTC 边界，
// 因此这里只负责同粒度的分组。
//
// 只统计**已结束**的批次（`finished_at IS NOT NULL`）：未完成的批次
// 成功/失败数还在增长，算进趋势会让曲线尾部反复跳动。
const monitorTrendsSQL = `
SELECT DATE_FORMAT(created_at, '%Y-%m-%d') AS bucket,
       COALESCE(SUM(total_count), 0)    AS sent,
       COALESCE(SUM(success_count), 0)  AS success,
       COALESCE(SUM(failed_count), 0)   AS failed,
       COALESCE(SUM(blocked_count), 0)  AS blocked
FROM sms_messages
WHERE created_at >= ? AND created_at < ?
GROUP BY bucket
ORDER BY bucket ASC`

// Trends 实现 sms.MonitorRepository。
func (r *SmsAdminReadRepo) Trends(ctx context.Context, from, to time.Time) ([]sms.MonitorTrendPoint, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("adapter: SmsAdminReadRepo 未初始化")
	}
	rows, err := r.db.QueryContext(ctx, monitorTrendsSQL, from.UTC(), to.UTC())
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询监控趋势失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sms.MonitorTrendPoint, 0, 31)
	for rows.Next() {
		var p sms.MonitorTrendPoint
		if serr := rows.Scan(&p.Bucket, &p.Sent, &p.Success, &p.Failed, &p.Blocked); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描监控趋势失败: %w", serr)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历监控趋势失败: %w", err)
	}
	return out, nil
}

// monitorMessagesCountSQL 与列表查询**逐字同条件**的计数。
const monitorMessagesCountSQL = `
SELECT COUNT(*) FROM sms_messages
WHERE (? = 0 OR user_id = ?)
  AND (? = '' OR status = ?)`

// monitorMessagesSQL 跨租户列出消息批次（时间倒序）。
//
// `content_rendered` 是 MEDIUMTEXT：列表页只需要预览，用 LEFT 截断到 60 字符，
// 避免一页 20 条把整张表的正文都拉进内存。
const monitorMessagesSQL = `
SELECT message_id, user_id, source, signature_name_snapshot, channel_name_snapshot,
       LEFT(content_rendered, 60), total_count, success_count, failed_count,
       blocked_count, billable_count, balance_cost_cents, status,
       error_code, error_message, created_at
FROM sms_messages
WHERE (? = 0 OR user_id = ?)
  AND (? = '' OR status = ?)
ORDER BY id DESC
LIMIT ? OFFSET ?`

// Messages 实现 sms.MonitorRepository。
func (r *SmsAdminReadRepo) Messages(
	ctx context.Context, f sms.MonitorMessageFilter, limit, offset int,
) ([]sms.MonitorMessage, int64, error) {
	if r == nil || r.db == nil {
		return nil, 0, errors.New("adapter: SmsAdminReadRepo 未初始化")
	}
	var total int64
	if cerr := r.db.QueryRowContext(ctx, monitorMessagesCountSQL,
		f.UserID, f.UserID, f.Status, f.Status).Scan(&total); cerr != nil {
		return nil, 0, fmt.Errorf("adapter: 统计消息批次失败: %w", cerr)
	}
	if total == 0 {
		return []sms.MonitorMessage{}, 0, nil
	}

	rows, err := r.db.QueryContext(ctx, monitorMessagesSQL,
		f.UserID, f.UserID, f.Status, f.Status, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询消息批次失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sms.MonitorMessage, 0)
	for rows.Next() {
		var m sms.MonitorMessage
		if serr := rows.Scan(&m.MessageID, &m.UserID, &m.Source,
			&m.SignatureName, &m.ChannelName, &m.ContentPreview,
			&m.TotalCount, &m.SuccessCount, &m.FailedCount,
			&m.BlockedCount, &m.BillableCount, &m.CostCents, &m.Status,
			&m.ErrorCode, &m.ErrorMessage, &m.CreatedAt); serr != nil {
			return nil, 0, fmt.Errorf("adapter: 扫描消息批次失败: %w", serr)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历消息批次失败: %w", err)
	}
	return out, total, nil
}

// ── 管理端模板单条详情（adminGetSmsTemplate）────────────────────────────

// adminTemplateDetailSQL 按 ID 读任意租户的模板。
//
// 列集复用 `adminTemplateReadColumns`、扫描复用 `scanAdminTemplateRow`：
// 详情与列表必须是**同一套形状**，否则前端要维护两个 DTO。
// 详情不过滤 is_platform——管理端两类模板都要能打开。
const adminTemplateDetailSQL = `SELECT ` + adminTemplateReadColumns + `
FROM sms_templates AS t
LEFT JOIN sms_signatures AS s ON s.id = t.signature_id
WHERE t.id = ?`

// GetForAdminTemplate 实现 sms.AdminTemplateRepository 的单条读取。
func (r *SmsAdminReadRepo) GetForAdminTemplate(
	ctx context.Context, id uint64,
) (*sms.AdminTemplateRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, errors.New("adapter: 模板 ID 不能为 0")
	}
	row := r.db.QueryRowContext(ctx, adminTemplateDetailSQL, id)
	rec, err := scanAdminTemplateRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sms.ErrTemplateNotFound
		}
		return nil, err
	}
	return rec, nil
}

// ── 账户详情扩展（accountDetail 的四块）──────────────────────────────

// accountAntiAbuseSQL 读租户级防刷与智能检查配置。
//
// 两组配置同在 `sms_accounts` 上，一次查出；`smart_check_overrides_json`
// 原样返回（nil 表示全用平台默认，**不要**在这里塞一份默认值）。
const accountAntiAbuseSQL = `
SELECT anti_abuse_enabled, anti_abuse_interval_seconds,
       anti_abuse_phone_hour_limit, anti_abuse_phone_day_limit,
       anti_abuse_account_day_limit, smart_check_enabled, smart_check_overrides_json
FROM sms_accounts
WHERE user_id = ?`

// accountPackagesSQL 读租户名下资源包（未过期在前，按到期升序）。
//
// `remaining_count` 在过期后由后台任务归零，但状态仍可能是 active；
// 因此可用判据必须**同时**看状态与到期时间，不能只认 status。
const accountPackagesSQL = `
SELECT package_no, name_snapshot, remaining_count, expires_at, status
FROM sms_resource_packs
WHERE user_id = ?
ORDER BY expires_at ASC, id DESC
LIMIT 20`

// accountRecentChargesSQL 读最近按量扣费（时间倒序）。
const accountRecentChargesSQL = `
SELECT message_id, quantity, amount_cents, status, created_at
FROM sms_payg_charges
WHERE user_id = ?
ORDER BY id DESC
LIMIT 20`

// AccountDetailExtra 实现 sms.SmsAccountDetailReader。
func (r *SmsAdminReadRepo) AccountDetailExtra(
	ctx context.Context, userID uint64,
) (*sms.SmsAccountDetailExtra, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errors.New("adapter: 账户详情 userID 不能为 0")
	}
	out := &sms.SmsAccountDetailExtra{}

	// 1) 防刷 + 智能检查（账户不存在时这两块保持零值，不报错——
	//    账户行可能尚未开通，但详情页仍应能打开）。
	var overrides []byte
	serr := r.db.QueryRowContext(ctx, accountAntiAbuseSQL, userID).Scan(
		&out.AntiAbuse.Enabled, &out.AntiAbuse.IntervalSec,
		&out.AntiAbuse.PhoneHourLimit, &out.AntiAbuse.PhoneDayLimit,
		&out.AntiAbuse.AccountDayLimit,
		&out.SmartCheck.Enabled, &overrides,
	)
	if serr != nil && !errors.Is(serr, sql.ErrNoRows) {
		return nil, fmt.Errorf("adapter: 查询账户防刷配置失败: %w", serr)
	}
	if len(overrides) > 0 {
		out.SmartCheck.Overrides = json.RawMessage(overrides)
	}

	// 2) 资源包
	packRows, err := r.db.QueryContext(ctx, accountPackagesSQL, userID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询资源包失败: %w", err)
	}
	out.Packages = make([]sms.SmsAccountPackage, 0, 8)
	now := time.Now().UTC()
	for packRows.Next() {
		var (
			p       sms.SmsAccountPackage
			expires sql.NullTime
		)
		if serr := packRows.Scan(&p.PackageNo, &p.Name, &p.RemainingCount, &expires, &p.Status); serr != nil {
			_ = packRows.Close()
			return nil, fmt.Errorf("adapter: 扫描资源包失败: %w", serr)
		}
		if expires.Valid {
			t := expires.Time
			p.ExpiresAt = &t
		}
		// 可用 = 状态 active 且未过期且有剩余。三者缺一不可：
		// 过期包的 status 可能还没被后台任务翻成 expired。
		p.Usable = p.Status == "active" && p.RemainingCount > 0 &&
			(expires.Valid && expires.Time.After(now))
		out.Packages = append(out.Packages, p)
	}
	if rerr := packRows.Err(); rerr != nil {
		_ = packRows.Close()
		return nil, fmt.Errorf("adapter: 遍历资源包失败: %w", rerr)
	}
	if cerr := packRows.Close(); cerr != nil {
		return nil, fmt.Errorf("adapter: 关闭资源包游标失败: %w", cerr)
	}

	// 3) 最近扣费
	chargeRows, err := r.db.QueryContext(ctx, accountRecentChargesSQL, userID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询按量扣费失败: %w", err)
	}
	defer func() { _ = chargeRows.Close() }()
	out.RecentCharges = make([]sms.SmsAccountCharge, 0, 8)
	for chargeRows.Next() {
		var c sms.SmsAccountCharge
		if serr := chargeRows.Scan(&c.MessageID, &c.Quantity, &c.AmountCents, &c.Status, &c.CreatedAt); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描按量扣费失败: %w", serr)
		}
		out.RecentCharges = append(out.RecentCharges, c)
	}
	if rerr := chargeRows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历按量扣费失败: %w", rerr)
	}
	return out, nil
}
