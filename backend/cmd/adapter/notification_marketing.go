package adapter

// 营销与场景配置的持久化适配器
// （`notification.SceneStore` / `CouponCampaignStore` / `AmbassadorStore` / `ReceiptStore`）。
//
// # 对应端点
//
//	GET  /api/v1/admin/message_scenes          → ListScenes
//	POST /api/v1/admin/message_scenes          → CreateScene
//	GET  /api/v1/admin/coupon_campaigns        → ListCouponCampaigns
//	POST /api/v1/admin/coupon_campaigns        → CreateCouponCampaign
//	GET  /api/v1/admin/promotion_ambassadors   → ListPromotionAmbassadors
//	POST /api/v1/admin/promotion_ambassadors   → CreatePromotionAmbassador
//	POST /api/v1/client/messages/{id}/receipt  → ApplyReceipt
//
// 四个接口放在同一个类型上：依赖完全相同（一个 `*sql.DB`），且
// `notification.NewMarketingService` 要求四者同时非 nil——拆开只会让装配层
// 多三次 nil 判断（同一先例见 `NotificationAdminRepo` / `BillingCouponRepo`）。
//
// # SQL 来源与「为什么手写」
//
// 语句已登记在 `db/queries/notification/marketing.sql`，`sqlc generate` 能产出
// 同名函数。但本批硬约束禁止改 `db/gen/**`（那是协调者的收口动作），
// 因此这里用**参数化手写 SQL**，文本与 .sql 文件逐字等价（空白归一后），
// 生成物落地后可逐条替换为 `dbgen.Queries` 调用而不改变行为
// （先例：`alerts.go` / `catalog_marketing_group.go` / `billing_coupon.go`）。
//
// 拼接进 SQL 的**只有包内常量**（列清单、ORDER BY、WHERE 片段）；
// 用户输入一律走 `?` 占位符。
//
// # 跨域只读投影（不写别的域）
//
//   - `billing_coupons`：发券活动创建时**复制**券模板的面额与适用范围
//     （活动表自己的 discount_* 列是 NOT NULL，见 000010 迁移）；
//   - `identity_users`：大使列表读 `promotion_ambassador_id` 的指派关系与脱敏摘要。
//
// 两处都只读、只做形状转换。**写** `identity_users.promotion_ambassador_id`
// （即「把某会员指派到某档位」）属于身份域的写权，本批不做，见 coordinatorTodo。
//
// # 密文边界
//
// `notification_message_configurations.configuration_encrypted` 是密文：
// 本文件只透传（写入由域层给出的密文、读出时**不解密**），
// 不打印、不拼接、不进错误信息（P0 R-23）。
//
// # 时间口径
//
// 表列是 `DATETIME(3)`，驱动按 DSN 的 `loc=UTC` 解析。写入前显式 `.UTC()`：
// 传本地时区进去会被驱动当成 UTC 字面值，表现为「写入时刻偏移 8 小时」。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/notification"
	"caiwu/reconstruction/internal/platform/errs"
)

// errNotificationMarketingNotReady 表示零值适配器被调用。
//
// 与 notification_admin.go 的 errNotificationAdminNotReady 分开：
// 复用会让排障者去查一个与本次故障无关的构造函数。
var errNotificationMarketingNotReady = errors.New(
	"adapter: notification 营销适配器未初始化（请用 NewNotificationMarketingRepo 构造）")

// NotificationMarketingRepo 实现营销与场景配置的四个持久化契约。
//
// 无内部可变状态，可并发共享；零值不可用。
type NotificationMarketingRepo struct {
	db *sql.DB
}

// NewNotificationMarketingRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewNotificationMarketingRepo(db *sql.DB) (*NotificationMarketingRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（NotificationMarketingRepo）")
	}
	return &NotificationMarketingRepo{db: db}, nil
}

// 编译期断言：四个接口任一签名漂移，本包直接编译失败。
var (
	_ notification.SceneStore          = (*NotificationMarketingRepo)(nil)
	_ notification.CouponCampaignStore = (*NotificationMarketingRepo)(nil)
	_ notification.AmbassadorStore     = (*NotificationMarketingRepo)(nil)
	_ notification.ReceiptStore        = (*NotificationMarketingRepo)(nil)
)

// ready 报告适配器是否已构造。
func (r *NotificationMarketingRepo) ready() error {
	if r == nil || r.db == nil {
		return errNotificationMarketingNotReady
	}
	return nil
}

// conn 返回「当前应当使用的连接」：有事务作用域就用事务的连接。
func (r *NotificationMarketingRepo) conn(ctx context.Context) (sqlExecer, error) {
	if s := scopeFrom(ctx); s != nil {
		if s.tx == nil {
			return nil, errors.New("adapter: 事务作用域里的连接为 nil")
		}
		return s.tx, nil
	}
	if err := r.ready(); err != nil {
		return nil, err
	}
	return r.db, nil
}

// isDuplicateKey 报告驱动错误是否为 MySQL 1062（唯一键冲突）。
//
// 直接复用 content.go 的同名函数（包内唯一实现）：两处各写一份会在驱动升级、
// 错误类型变化时让其中一处静默退化成 false —— 唯一键冲突被当成 500，
// 前端看不到「已存在」。
// （实现位于 content.go，本文件不重复定义。）

// ─────────────────────────────────────────────────────────────
// 消息场景
// ─────────────────────────────────────────────────────────────

// sceneAudienceCond 是受众过滤片段（空串表示不过滤）。
//
// 片段是常量、值走占位符：这是唯一的注入防线（同 alerts.go 的 alertWhere）。
func sceneAudienceCond(audience string) (clause string, args []any) {
	if strings.TrimSpace(audience) == "" {
		return "", nil
	}
	return " AND audience = ?", []any{audience}
}

// listScenesSQL 是场景列表的归并查询。
//
// # 为什么是 UNION 而不是一次 JOIN
//
// 库里**没有场景表**（见 internal/notification/marketing.go 文件头错配 1）：
// 场景的全集是「配置行的 (audience, message_type)」与「关联行的
// (audience, scene_code)」的并集。INNER JOIN 会丢掉只配了模板、尚未建配置的场景
// （旧库确实存在这种行），那会让运营看不到「半配置」的场景。
//
// `MAX(has_config)` 折叠「有配置行」；`GROUP_CONCAT(channel)` 折叠渠道集合
// （MySQL 的 GROUP_CONCAT 忽略 NULL，因此配置分支贡献的 NULL 不会污染结果）。
// 排序固定 `audience, scene_code`：无 ORDER BY 时 InnoDB 顺序不可依赖，分页会漏行。
const listScenesSQL = `SELECT audience, scene_code,
       MAX(CASE WHEN has_config = 1 THEN updated_at END) AS config_updated_at,
       MAX(has_config) AS has_config,
       MAX(updated_at) AS updated_at,
       GROUP_CONCAT(channel ORDER BY channel SEPARATOR ',') AS channels
FROM (
  SELECT audience AS audience, message_type AS scene_code, updated_at AS updated_at,
         1 AS has_config, NULL AS channel
  FROM notification_message_configurations
  UNION ALL
  SELECT audience, scene_code, updated_at, 0, channel
  FROM notification_message_scene_templates
) u
GROUP BY audience, scene_code
ORDER BY audience, scene_code
LIMIT ? OFFSET ?`

// countScenesSQL 是上面 UNION 的配对数。
//
// 用 UNION（去重）而不是 UNION ALL + COUNT(DISTINCT)：两分支的「场景身份」
// 就是 (audience, scene_code)，去重的语义与 GROUP BY 完全一致。
//
// **配置表没有 `scene_code` 列**（只有 `message_type`），两处必须先起别名
// 再 UNION——漏掉别名会让整条语句以 1054 Unknown column 失败（实测踩过）。
const countScenesSQL = `SELECT COUNT(*) FROM (
  SELECT audience, message_type AS scene_code FROM notification_message_configurations
  UNION
  SELECT audience, scene_code FROM notification_message_scene_templates
) u`

// ListScenes 列出消息场景（按受众过滤、按 audience+scene_code 排序分页）。
func (r *NotificationMarketingRepo) ListScenes(
	ctx context.Context, q *notification.SceneQuery,
) ([]notification.MessageScene, int64, error) {
	if q == nil {
		return nil, 0, errors.New("adapter: 场景查询条件不能为 nil")
	}
	limit, offset, err := pageArgs(q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}
	conn, err := r.conn(ctx)
	if err != nil {
		return nil, 0, err
	}

	audience := ""
	if q.Audience != nil {
		audience = string(*q.Audience)
	}
	cond, condArgs := sceneAudienceCond(audience)

	countSQL := countScenesSQL
	countArgs := make([]any, 0, len(condArgs)*2)
	if cond != "" {
		// 两个分支各有一个 audience 过滤，参数按出现顺序重复两次。
		countSQL = `SELECT COUNT(*) FROM (
  SELECT audience, scene_code FROM notification_message_configurations WHERE 1=1` + cond + `
  UNION
  SELECT audience, scene_code FROM notification_message_scene_templates WHERE 1=1` + cond + `
) u`
		countArgs = append(countArgs, condArgs...)
		countArgs = append(countArgs, condArgs...)
	}
	var total int64
	if err = conn.QueryRowContext(ctx, countSQL, countArgs...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计消息场景失败: %w", err)
	}

	listSQL := listScenesSQL
	listArgs := make([]any, 0, len(condArgs)*2+2)
	if cond != "" {
		listSQL = `SELECT audience, scene_code,
       MAX(CASE WHEN has_config = 1 THEN updated_at END) AS config_updated_at,
       MAX(has_config) AS has_config,
       MAX(updated_at) AS updated_at,
       GROUP_CONCAT(channel ORDER BY channel SEPARATOR ',') AS channels
FROM (
  SELECT audience AS audience, message_type AS scene_code, updated_at AS updated_at,
         1 AS has_config, NULL AS channel
  FROM notification_message_configurations WHERE 1=1` + cond + `
  UNION ALL
  SELECT audience, scene_code, updated_at, 0, channel
  FROM notification_message_scene_templates WHERE 1=1` + cond + `
) u
GROUP BY audience, scene_code
ORDER BY audience, scene_code
LIMIT ? OFFSET ?`
		listArgs = append(listArgs, condArgs...)
		listArgs = append(listArgs, condArgs...)
	}
	listArgs = append(listArgs, limit, offset)

	rows, err := conn.QueryContext(ctx, listSQL, listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 列出消息场景失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]notification.MessageScene, 0, limit)
	for rows.Next() {
		var (
			audienceRaw string
			key         string
			configAt    sql.NullTime
			hasConfig   bool
			updatedAt   sql.NullTime
			channelsRaw sql.NullString
		)
		if serr := rows.Scan(&audienceRaw, &key, &configAt, &hasConfig, &updatedAt, &channelsRaw); serr != nil {
			return nil, 0, fmt.Errorf("adapter: 扫描消息场景行失败: %w", serr)
		}
		scene := notification.MessageScene{
			Audience: notification.Audience(audienceRaw),
			Key:      key,
			// 名称无从库内读取（密文内），回落为场景编码（见域层文件头错配 2）。
			Name:              key,
			Channels:          parseSceneChannels(channelsRaw.String),
			SecretsConfigured: hasConfig,
			UpdatedAt:         sceneUpdatedAt(configAt, updatedAt),
		}
		out = append(out, scene)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历消息场景结果集失败: %w", rerr)
	}
	return out, total, nil
}

// parseSceneChannels 把 `GROUP_CONCAT` 的库口径渠道串映射为契约渠道。
//
// 未知库值是数据异常：跳过并在结果里体现为「该渠道不存在」，而不是在
// 适配器里 panic。跳过而不是回落到默认渠道——把 sms 显示成 inapp 会让
// 运营以为短信已配置。
func parseSceneChannels(raw string) []notification.SceneChannel {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []notification.SceneChannel{}
	}
	parts := strings.Split(raw, ",")
	out := make([]notification.SceneChannel, 0, len(parts))
	for _, part := range parts {
		sc, ok := sceneChannelMapping(notification.Channel(strings.TrimSpace(part)))
		if !ok {
			continue
		}
		out = append(out, sc)
	}
	return out
}

// sceneChannelMapping 是库渠道 → 契约渠道的映射（与域层 `sceneChannelOf` 同源）。
//
// 域层的那份函数不导出，适配器不能复制词表：两处各写一份会在加渠道时漏改。
// 这里通过导出的 `notification.SceneChannelsOf` 统一取词表。
func sceneChannelMapping(ch notification.Channel) (notification.SceneChannel, bool) {
	return notification.SceneChannelOf(ch)
}

// sceneUpdatedAt 取「配置行更新时间」与「模板行更新时间」的较大者。
//
// 两者都没有时返回零值：handler 会把它渲染为 omitempty 的空串，
// 而不是 1970 年（零值渲染成 `0001-01-01T00:00:00Z` 会让前端显示「1970 年前」）。
func sceneUpdatedAt(configAt, templateAt sql.NullTime) time.Time {
	var out time.Time
	if configAt.Valid && configAt.Time.After(out) {
		out = configAt.Time
	}
	if templateAt.Valid && templateAt.Time.After(out) {
		out = templateAt.Time
	}
	return out
}

// insertSceneConfigSQL 插入场景配置行（revision 从 1 起，与迁移 CHECK 一致）。
const insertSceneConfigSQL = `INSERT INTO notification_message_configurations
  (audience, message_type, configuration_encrypted, revision, created_at, updated_at)
VALUES (?, ?, ?, 1, CURRENT_TIMESTAMP(3), CURRENT_TIMESTAMP(3))`

// CreateScene 创建一条场景配置。
//
// # 只写配置行，不写场景↔模板关联
//
// `notification_message_scene_templates.template_code` 是 NOT NULL 且必须指向
// 真实模板；契约的创建入参不含模板编码（只有渠道），因此无法在此构造关联行。
// 迁移注释已声明「关联完整性由模板维护接口保证」——模板维护路径负责补关联，
// 本方法不越界插入一个指向不存在模板的关联行（那会让 ResolveForScene 在
// 投递期才失败，比创建期失败晚得多）。渠道声明 **存进密文载荷**，
// 供将来的投递链路与旧系统兼容读取使用。
//
// # 唯一键冲突
//
// `uk_audience_type (audience, message_type)` 冲突必须翻译成域哨兵（409 语义）。
// 不透出驱动原文：1062 的消息里含冲突的受众与场景编码（内部配置项），
// 错误文本会把它带进响应。
func (r *NotificationMarketingRepo) CreateScene(
	ctx context.Context, in *notification.MessageSceneCreate,
) (*notification.MessageScene, error) {
	if in == nil {
		return nil, errors.New("adapter: 场景创建入参不能为 nil")
	}
	if strings.TrimSpace(in.ConfigurationEncrypted) == "" {
		// 兜底：域层已校验，这里再挡一次，防止适配器被其它装配路径直接调用。
		return nil, errsValidation("场景配置密文不能为空（必须加密存储）")
	}
	conn, err := r.conn(ctx)
	if err != nil {
		return nil, err
	}
	if _, err = conn.ExecContext(ctx, insertSceneConfigSQL,
		string(in.Audience), in.Key, in.ConfigurationEncrypted,
	); err != nil {
		if isDuplicateKey(err) {
			return nil, notification.ErrSceneExists
		}
		return nil, fmt.Errorf("adapter: 创建消息场景失败: %w", err)
	}
	return &notification.MessageScene{
		Audience: in.Audience,
		Key:      in.Key,
		Name:     in.Name,
		// 渠道：入参的库口径 → 契约口径（关联行尚未建立，以声明为准）。
		Channels:          sceneChannelsFromLib(in.Channels),
		SecretsConfigured: true,
		UpdatedAt:         notification.ClockNow(),
	}, nil
}

// sceneChannelsFromLib 把库口径渠道集合映射为契约口径（升序、去重）。
func sceneChannelsFromLib(in []notification.Channel) []notification.SceneChannel {
	out := make([]notification.SceneChannel, 0, len(in))
	seen := make(map[notification.SceneChannel]struct{}, len(in))
	for _, ch := range in {
		sc, ok := notification.SceneChannelOf(ch)
		if !ok {
			continue
		}
		if _, dup := seen[sc]; dup {
			continue
		}
		seen[sc] = struct{}{}
		out = append(out, sc)
	}
	// 固定顺序 inapp → email → sms，保证同一配置两次读取的数组顺序一致。
	order := map[notification.SceneChannel]int{
		notification.SceneChannelInApp: 0,
		notification.SceneChannelEmail: 1,
		notification.SceneChannelSMS:   2,
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && order[out[j]] < order[out[j-1]]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// ─────────────────────────────────────────────────────────────
// 发券活动
// ─────────────────────────────────────────────────────────────

// campaignColumns 是活动行的列清单（顺序与 scanCouponCampaign 一一对应）。
//
// 派生列放在最后两列：`coupon_id`（从已生成的券反推，见域层文件头错配 3）
// 与 `dispatched_total`（已生成券张数）。子查询都过滤 `deleted_at`：
// 软删的券不属于「该活动发过的券」，计入会让统计虚高。
const campaignColumns = `c.id, c.name, c.weekdays, c.trigger_time, c.status,
       c.last_dispatched_at, c.created_at,
       COALESCE((SELECT cp.id FROM billing_coupons cp
                  WHERE cp.coupon_campaign_id = c.id AND cp.deleted_at IS NULL
                  ORDER BY cp.id DESC LIMIT 1), 0) AS last_coupon_template_id,
       (SELECT COUNT(*) FROM billing_coupons cp2
         WHERE cp2.coupon_campaign_id = c.id AND cp2.deleted_at IS NULL) AS dispatched_total`

// listCouponCampaignsSQL 是活动列表。
//
// 排序固定 `sort_order DESC, id DESC`（与旧系统 adminList 相同口径）：
// 运营新配的活动排前面；同 sort_order 用 id 兜底保证分页稳定。
const listCouponCampaignsSQL = `SELECT ` + campaignColumns + `
FROM billing_coupon_campaigns c
ORDER BY c.sort_order DESC, c.id DESC
LIMIT ? OFFSET ?`

// countCouponCampaignsSQL 是列表配对数。
const countCouponCampaignsSQL = `SELECT COUNT(*) FROM billing_coupon_campaigns`

// getCouponCampaignSQL 按主键读一行（创建后回读）。
const getCouponCampaignSQL = `SELECT ` + campaignColumns + `
FROM billing_coupon_campaigns c WHERE c.id = ?`

// listPaged 是「先计数、再按 LIMIT/OFFSET 取一页」的公共流程。
//
// 三个列表（场景除外——它的 UNION 结构不同）的骨架完全一致：
// pageArgs 校验 → 取连接 → COUNT → SELECT → 逐行 scan → rows.Err。
// 各写一遍时，任何一处漏 `rows.Err()` 都会静默丢弃「遍历到一半出错」
// （表现为列表比 total 少几行，且没有任何日志）。
//
// 泛型参数 T 是域条目；scan 由每个端点提供（列顺序与 SQL 常量成对维护）。
// 两个 label 只用于错误文案（`adapter: 统计<label>失败`）。
func listPaged[T any](
	ctx context.Context,
	conn sqlExecer,
	countSQL, listSQL string,
	countLabel, listLabel string,
	limit, offset int32,
	scan func(rowScanner) (*T, error),
) (items []T, total int64, err error) {
	if cerr := conn.QueryRowContext(ctx, countSQL).Scan(&total); cerr != nil {
		return nil, 0, fmt.Errorf("adapter: 统计%s失败: %w", countLabel, cerr)
	}
	rows, err := conn.QueryContext(ctx, listSQL, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 列出%s失败: %w", listLabel, err)
	}
	defer func() { _ = rows.Close() }()

	items = make([]T, 0, limit)
	for rows.Next() {
		item, serr := scan(rows)
		if serr != nil {
			return nil, 0, serr
		}
		items = append(items, *item)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历%s结果集失败: %w", listLabel, rerr)
	}
	return items, total, nil
}

// lastInsertID 读取自增主键并转成 uint64。
//
// 复用 billing_callback.go 的同名函数（包内唯一实现，已做 `<= 0` 检查）：
// 负数会被直接转成天文数字，后续按该 ID 回读必然查不到，报错文案会变成
// 「写入后读回失败（事务可见性异常）」——把「驱动返回了负 ID」这个真因掩盖掉。
// （实现位于 billing_callback.go，本文件不重复定义。）

// ListCouponCampaigns 分页列出活动。
func (r *NotificationMarketingRepo) ListCouponCampaigns(
	ctx context.Context, q *notification.CouponCampaignQuery,
) ([]notification.CouponCampaign, int64, error) {
	if q == nil {
		return nil, 0, errors.New("adapter: 活动查询条件不能为 nil")
	}
	limit, offset, err := pageArgs(q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}
	conn, err := r.conn(ctx)
	if err != nil {
		return nil, 0, err
	}
	return listPaged(ctx, conn, countCouponCampaignsSQL, listCouponCampaignsSQL,
		"发券活动", "券活动", limit, offset, scanCouponCampaign)
}

// rowScanner 是 `*sql.Row` 与 `*sql.Rows` 的共同能力（一行扫描）。
//
// 复用 catalog_group_write.go 的同名接口（包内唯一实现）：
// 重复声明会让「哪一份是权威」变得模糊，且两份永远不会同步演进。
// （实现位于 catalog_group_write.go，本文件不重复定义。）

// scanCouponCampaign 按 campaignColumns 的列顺序扫描一行。
//
// 列顺序漂移会在这里立刻变红（字段会互相串位）：这是把「扫描目标」与
// 「SQL 列清单」绑在一起的唯一手段。
func scanCouponCampaign(row rowScanner) (*notification.CouponCampaign, error) {
	var (
		item        notification.CouponCampaign
		weekdaysRaw []byte
		triggerTime string
		status      int8
		lastAt      sql.NullTime
		createdAt   time.Time
		couponID    uint64
		dispatched  int64
	)
	if err := row.Scan(&item.ID, &item.Name, &weekdaysRaw, &triggerTime, &status,
		&lastAt, &createdAt, &couponID, &dispatched); err != nil {
		return nil, fmt.Errorf("adapter: 扫描券活动行失败: %w", err)
	}
	weekdays, err := notification.ParseWeekdaysJSON(weekdaysRaw)
	if err != nil {
		return nil, err
	}
	normalized, ok := notification.NormalizeTriggerTime(triggerTime)
	if !ok {
		// 库里存了非法时刻（`99:99` 这类历史脏数据）：报错而不是回落到
		// 某个默认时刻——静默回落会让运营看到「配置正确」却永远不触发。
		return nil, errs.Newf(errs.CodePLTInternal,
			"发券活动 %d 的触发时刻 %q 非法（数据异常，需人工修正）", item.ID, triggerTime)
	}
	item.Weekdays = weekdays
	item.TriggerTime = normalized
	item.Audience = "all"
	item.Enabled = status == 1
	item.CouponID = couponID
	item.DispatchedTotal = dispatched
	item.LastDispatchedAt = adminNullTime(lastAt)
	item.CreatedAt = createdAt
	return &item, nil
}

// insertCouponCampaignSQL 从券模板复制面额与适用范围，创建活动。
//
// # 为什么是一条 INSERT ... SELECT
//
// 活动表的 `discount_scope` / `discount_type` / `discount_value_cents` 都是
// NOT NULL 且带 CHECK 约束（000010 迁移），而契约的 `CouponCampaignInput`
// 只有 name/coupon_id/weekdays/trigger_time/audience/enabled——面额必须来自
// 被引用的券模板。用 INSERT ... SELECT 把「券模板存在性」与「复制」合成一条语句：
// 先查后插在并发下会漏掉「查完就被软删」的券模板，而 RowsAffected = 0
// 精确表示「券模板不存在或已软删」。
//
// weekdays 以 JSON 字面量参数写入：MySQL 接受字符串到 JSON 列的隐式转换，
// 且非法 JSON 会以 3140 在插入期失败（比写入一段坏 JSON 更早暴露）。
const insertCouponCampaignSQL = `INSERT INTO billing_coupon_campaigns
  (name, description, weekdays, trigger_time, issue_quantity, valid_duration_hours,
   discount_scope, discount_type, discount_value_cents, discount_percent_bp,
   min_amount_cents, max_discount_amount_cents, billing_cycles, product_ids,
   requires_product_ids, first_order_only, only_old_client, is_discount,
   per_user_limit, status, sort_order, created_at, updated_at)
SELECT ?, cp.description, CAST(? AS JSON), ?, 1, NULL,
       cp.discount_scope, cp.discount_type, cp.discount_value_cents, cp.discount_percent_bp,
       cp.min_amount_cents, cp.max_discount_amount_cents, cp.billing_cycles, cp.product_ids,
       cp.requires_product_ids, cp.first_order_only, cp.only_old_client, cp.is_discount,
       cp.per_user_limit, ?, 0, CURRENT_TIMESTAMP(3), CURRENT_TIMESTAMP(3)
FROM billing_coupons cp
WHERE cp.id = ? AND cp.deleted_at IS NULL`

// CreateCouponCampaign 创建活动并从券模板复制面额。
func (r *NotificationMarketingRepo) CreateCouponCampaign(
	ctx context.Context, in *notification.CouponCampaignCreate,
) (*notification.CouponCampaign, error) {
	if in == nil {
		return nil, errors.New("adapter: 活动创建入参不能为 nil")
	}
	weekdaysJSON, err := notification.MarshalWeekdaysJSON(in.Weekdays)
	if err != nil {
		return nil, err
	}
	status := int8(0)
	if in.Enabled {
		status = 1
	}
	conn, err := r.conn(ctx)
	if err != nil {
		return nil, err
	}
	res, err := conn.ExecContext(ctx, insertCouponCampaignSQL,
		in.Name, weekdaysJSON, in.TriggerTime, status, in.CouponID,
	)
	if err != nil {
		return nil, fmt.Errorf("adapter: 创建发券活动失败: %w", err)
	}
	affected, aerr := res.RowsAffected()
	if aerr != nil {
		return nil, fmt.Errorf("adapter: 读取活动写入行数失败: %w", aerr)
	}
	if affected == 0 {
		// 券模板不存在 / 已软删：契约要求 coupon_id 必填，引用不到就是入参错误。
		return nil, notification.ErrCouponTemplateNotFound
	}
	id, ierr := lastInsertID(res, "发券活动")
	if ierr != nil {
		return nil, ierr
	}
	created, err := r.getCouponCampaign(ctx, id)
	if err != nil {
		return nil, err
	}
	return created, nil
}

// getCouponCampaign 按主键读一行（仅供创建后回读）。
func (r *NotificationMarketingRepo) getCouponCampaign(
	ctx context.Context, id uint64,
) (*notification.CouponCampaign, error) {
	conn, err := r.conn(ctx)
	if err != nil {
		return nil, err
	}
	item, err := scanCouponCampaign(conn.QueryRowContext(ctx, getCouponCampaignSQL, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errs.New(errs.CodePLTInternal,
				"发券活动写入后读回失败（事务可见性异常）")
		}
		return nil, err
	}
	return item, nil
}

// ─────────────────────────────────────────────────────────────
// 推广大使
// ─────────────────────────────────────────────────────────────

// ambassadorColumns 是档位行的列清单（顺序与 scanPromotionAmbassador 对应）。
//
// 会员摘要经 `LEFT JOIN identity_users` 取：指派列在身份域，本适配器只读。
// `u.id = (SELECT MIN(...))` 而不是直接 JOIN 条件：同一档位若被多名会员共享，
// 直接 JOIN 会让一个档位在列表里重复出现（分页 total 与实际行数不符）。
const ambassadorColumns = `a.id, a.name, a.reward_rate_bp, a.renewal_reward_rate_bp,
       a.status, a.remark, a.created_at, a.updated_at,
       u.id, u.account, u.display_name, u.phone_masked, u.customer_type`

// ambassadorJoin 是档位 ↔ 指派会员的连接片段。
const ambassadorJoin = `
LEFT JOIN identity_users AS u ON u.id = (
  SELECT MIN(u2.id) FROM identity_users u2
   WHERE u2.promotion_ambassador_id = a.id AND u2.deleted_at IS NULL
)`

// listPromotionAmbassadorsSQL 是档位列表（按 id 升序，与旧系统一致）。
const listPromotionAmbassadorsSQL = `SELECT ` + ambassadorColumns + `
FROM marketing_promotion_ambassadors AS a` + ambassadorJoin + `
ORDER BY a.id
LIMIT ? OFFSET ?`

// countPromotionAmbassadorsSQL 是列表配对数。
const countPromotionAmbassadorsSQL = `SELECT COUNT(*) FROM marketing_promotion_ambassadors`

// getPromotionAmbassadorSQL 按主键读一行（创建后回读）。
const getPromotionAmbassadorSQL = `SELECT ` + ambassadorColumns + `
FROM marketing_promotion_ambassadors AS a` + ambassadorJoin + `
WHERE a.id = ?`

// selectAmbassadorUserSQL 读取被指派/被创建的会员摘要（只查脱敏列）。
const selectAmbassadorUserSQL = `SELECT id, account, display_name, phone_masked, customer_type
FROM identity_users WHERE id = ? AND deleted_at IS NULL`

// countAmbassadorNameSQL 是名称判重（库里无唯一键，应用层判重）。
const countAmbassadorNameSQL = `SELECT COUNT(*) FROM marketing_promotion_ambassadors WHERE name = ?`

// insertPromotionAmbassadorSQL 插入档位。
//
// 契约只有一个 `rebate_bp`，而表里分新购/续费两个比率：本实现把两者写成
// **同值**（契约未区分）。旧系统这两个比率独立可配，若产品要求恢复区分，
// 需在契约里加字段——本批不擅自编造第二个值。
const insertPromotionAmbassadorSQL = `INSERT INTO marketing_promotion_ambassadors
  (name, reward_rate_bp, renewal_reward_rate_bp, status, remark, created_at, updated_at)
VALUES (?, ?, ?, 1, NULL, CURRENT_TIMESTAMP(3), CURRENT_TIMESTAMP(3))`

// ListPromotionAmbassadors 分页列出档位（含指派会员的脱敏摘要）。
func (r *NotificationMarketingRepo) ListPromotionAmbassadors(
	ctx context.Context, q *notification.AmbassadorQuery,
) ([]notification.PromotionAmbassador, int64, error) {
	if q == nil {
		return nil, 0, errors.New("adapter: 大使查询条件不能为 nil")
	}
	limit, offset, err := pageArgs(q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}
	conn, err := r.conn(ctx)
	if err != nil {
		return nil, 0, err
	}
	return listPaged(ctx, conn, countPromotionAmbassadorsSQL, listPromotionAmbassadorsSQL,
		"推广大使档位", "推广大使档位", limit, offset, scanPromotionAmbassador)
}

// scanPromotionAmbassador 按 ambassadorColumns 的列顺序扫描一行。
//
// 会员列为 NULL（该档位尚无指派）时 `User` 保持 nil；handler 会渲染成
// 契约要求的零值对象（`user` 是 required 字段）。
func scanPromotionAmbassador(row rowScanner) (*notification.PromotionAmbassador, error) {
	var (
		item         notification.PromotionAmbassador
		status       bool
		remark       sql.NullString
		createdAt    time.Time
		updatedAt    time.Time
		userID       sql.NullInt64
		account      sql.NullString
		displayName  sql.NullString
		phoneMasked  sql.NullString
		customerType sql.NullString
	)
	if err := row.Scan(&item.ID, &item.Name, &item.RewardRateBp, &item.RenewalRewardRateBp,
		&status, &remark, &createdAt, &updatedAt,
		&userID, &account, &displayName, &phoneMasked, &customerType); err != nil {
		return nil, fmt.Errorf("adapter: 扫描推广大使档位失败: %w", err)
	}
	item.Enabled = status
	item.Remark = marketingNullString(remark)
	item.CreatedAt = createdAt
	item.UpdatedAt = updatedAt
	if userID.Valid && userID.Int64 > 0 {
		// 守卫形式改写为 `id > 0` 再转换：gosec G115 只认这种可被静态证明的写法，
		// 写成 `userID.Int64 > 0` 它会报警（虽然语义等价）。
		id := userID.Int64
		if id > 0 {
			item.User = &notification.PromotionAmbassadorUser{
				ID:           uint64(id),
				Account:      account.String,
				DisplayName:  displayName.String,
				PhoneMasked:  phoneMasked.String,
				CustomerType: customerType.String,
			}
		}
	}
	return &item, nil
}

// CreatePromotionAmbassador 创建档位。
//
// # 三步顺序与并发
//
//  1. 读会员（存在性 + 名称来源）：不存在 → `ErrAmbassadorUserNotFound`；
//  2. 名称判重：库里没有唯一键，只能应用层判。并发下两个同名请求可能双双通过
//     判重并插入两行——这是**已知**的弱保证（旧系统同样如此）。不加唯一索引是因为
//     索引属于迁移（本批禁改），已在 coordinatorTodo 记录；
//  3. 插入并回读。
//
// 承载的会员不在本方法里写（跨域写权，见文件头）。返回的 `User` 用第 1 步
// 读到的摘要填充，保证创建响应符合契约；列表里该档位的 `user` 为空，
// 直到身份域完成指派。
func (r *NotificationMarketingRepo) CreatePromotionAmbassador(
	ctx context.Context, in *notification.AmbassadorCreate,
) (*notification.PromotionAmbassador, error) {
	if in == nil {
		return nil, errors.New("adapter: 大使创建入参不能为 nil")
	}
	if in.UserID == 0 {
		return nil, errsValidation("user_id 必须为正整数")
	}
	conn, err := r.conn(ctx)
	if err != nil {
		return nil, err
	}

	user, err := readAmbassadorUser(ctx, conn, in.UserID)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, notification.ErrAmbassadorUserNotFound
	}
	name := notification.AmbassadorNameFromUser(user.DisplayName, user.Account)
	if strings.TrimSpace(name) == "" {
		return nil, errsValidation("无法从该会员的信息派生档位名称（账号与显示名均为空）")
	}

	var sameName int64
	if err = conn.QueryRowContext(ctx, countAmbassadorNameSQL, name).Scan(&sameName); err != nil {
		return nil, fmt.Errorf("adapter: 校验大使档位名称失败: %w", err)
	}
	if sameName > 0 {
		return nil, notification.ErrAmbassadorNameExists
	}

	res, err := conn.ExecContext(ctx, insertPromotionAmbassadorSQL,
		name, in.RebateBp, in.RebateBp)
	if err != nil {
		return nil, fmt.Errorf("adapter: 创建推广大使档位失败: %w", err)
	}
	id, ierr := lastInsertID(res, "推广大使档位")
	if ierr != nil {
		return nil, ierr
	}
	created, err := r.getPromotionAmbassador(ctx, id)
	if err != nil {
		return nil, err
	}
	if created.User == nil {
		// 指派关系没有落库（跨域写权不在本批），创建响应按已校验的会员回显。
		created.User = user
	}
	return created, nil
}

// getPromotionAmbassador 按主键读一行（创建后回读）。
func (r *NotificationMarketingRepo) getPromotionAmbassador(
	ctx context.Context, id uint64,
) (*notification.PromotionAmbassador, error) {
	conn, err := r.conn(ctx)
	if err != nil {
		return nil, err
	}
	item, err := scanPromotionAmbassador(conn.QueryRowContext(ctx, getPromotionAmbassadorSQL, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errs.New(errs.CodePLTInternal,
				"推广大使档位写入后读回失败（事务可见性异常）")
		}
		return nil, err
	}
	return item, nil
}

// readAmbassadorUser 读取会员摘要；不存在返回 (nil, nil)。
func readAmbassadorUser(
	ctx context.Context, conn sqlExecer, userID uint64,
) (*notification.PromotionAmbassadorUser, error) {
	var (
		u           notification.PromotionAmbassadorUser
		phoneMasked sql.NullString
		displayName string
	)
	err := conn.QueryRowContext(ctx, selectAmbassadorUserSQL, userID).Scan(
		&u.ID, &u.Account, &displayName, &phoneMasked, &u.CustomerType)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取会员 %d 失败: %w", userID, err)
	}
	u.DisplayName = displayName
	u.PhoneMasked = phoneMasked.String
	return &u, nil
}

// ─────────────────────────────────────────────────────────────
// 渠道回执
// ─────────────────────────────────────────────────────────────

// receiptOwnedDeliverySQL 按「投递 + 接收人归属」定位任务。
//
// 归属经接收人行判定：`notification_message_recipients.audience = 'customer'
// AND account_id = ?`。不按 `deliveries.recipient_id` 直接比对用户 ID——
// recipient_id 是接收人行主键，与用户 ID 不在同一命名空间。
const receiptOwnedDeliverySQL = `SELECT d.status
FROM notification_message_deliveries d
JOIN notification_message_recipients r ON r.id = d.recipient_id
WHERE d.id = ? AND r.audience = 'customer' AND r.account_id = ?`

// markReceiptDeliveredSQL 把投递标记为已送达。
//
// # 归属条件必须在**这条 UPDATE 里**
//
// 回执端点由任意一把开放 API 密钥调用，只按 `id` 更新等于让任何密钥
// 都能改他人的投递状态（越权写）。归属经接收人行判定并写进同一条
// `UPDATE ... JOIN`：既保证原子（不需要先读后判断），也保证不存在
// 「校验与写入之间被人插队」的窗口。
//
// # CAS 条件
//
// `status <> 'delivered'`：delivered 是**可覆盖其它状态**的更强事实
// （渠道确认送达能修正我们侧超时误判的 failed/unknown），但重复上报不重复写。
// 清空租约字段：任务已落定，残留租约会让 worker 的回收扫描把它当成「可回收」。
const markReceiptDeliveredSQL = `UPDATE notification_message_deliveries d
JOIN notification_message_recipients r ON r.id = d.recipient_id
SET d.status = 'delivered',
    d.error_code = '',
    d.lease_key = '',
    d.lease_until = NULL,
    d.updated_at = CURRENT_TIMESTAMP(3)
WHERE d.id = ? AND r.audience = 'customer' AND r.account_id = ?
  AND d.status <> 'delivered'`

// markReceiptFailedSQL 把投递标记为失败。
//
// CAS 条件只允许从**非终态**（pending / processing / accepted）迁入 failed：
// 已经 delivered 的任务不能被一条迟到的失败回执推翻（那会让「用户其实收到了」
// 变成「没收到」）；unknown 是「不可判定」终态，失败回执不能把它变成确定失败
// （会误导人工重试的判断）。两种情况下都返回「已忽略」而不是报错——
// 回执是外部系统的尽力而为，报错只会让它无限重试同一堆无效回执。
//
// `error_code` 写固定安全码（`ReceiptFailureCode`），不写渠道原文：
// 该列语义是「不含厂商响应正文的安全编码」，且会进排障列表与告警聚合。
const markReceiptFailedSQL = `UPDATE notification_message_deliveries d
JOIN notification_message_recipients r ON r.id = d.recipient_id
SET d.status = 'failed',
    d.error_code = ?,
    d.lease_key = '',
    d.lease_until = NULL,
    d.updated_at = CURRENT_TIMESTAMP(3)
WHERE d.id = ? AND r.audience = 'customer' AND r.account_id = ?
  AND d.status IN ('pending', 'processing', 'accepted')`

// ApplyReceipt 应用一条渠道回执（幂等，不倒退）。
//
// # 只发一条写语句，判定全在它的 WHERE 里
//
// 「先读状态 → 判断能否迁移 → 再 UPDATE」在并发下有窗口：两次读之间任务可能
// 被 worker 领取（processing）或被另一条回执改掉，于是判断基于过时快照；
// 更糟的是若把归属校验放在前置读、把写放在另一条不带归属条件的 UPDATE，
// 就会让任意密钥改他人投递状态（越权写）。因此归属 + 状态白名单
// **全部写进同一条 UPDATE ... JOIN 的 WHERE**（见两条 markReceipt*SQL）。
//
// 0 行时再读一次**仅用于分类**（重复 / 冲突 / 不存在），不参与决策。
// 同 `NotificationAdminRepo.RetryDelivery` 的 CAS 口径。
func (r *NotificationMarketingRepo) ApplyReceipt(
	ctx context.Context, in *notification.ReceiptInput,
) (notification.ReceiptOutcome, error) {
	if in == nil {
		return notification.ReceiptIgnored, errors.New("adapter: 回执入参不能为 nil")
	}
	if in.DeliveryID == 0 || in.UserID == 0 {
		return notification.ReceiptIgnored, errsValidation("投递任务 ID 与归属用户都必须为正整数")
	}
	conn, err := r.conn(ctx)
	if err != nil {
		return notification.ReceiptIgnored, err
	}

	switch in.Status {
	case notification.ReceiptDelivered:
		// 占位符顺序：`WHERE d.id = ? AND ... AND r.account_id = ?`。
		return applyReceiptTransition(ctx, conn, in,
			notification.DeliveryDelivered, markReceiptDeliveredSQL,
			in.DeliveryID, in.UserID)
	case notification.ReceiptFailed:
		// 占位符顺序：`SET d.error_code = ?` 在前，`WHERE d.id = ? ... r.account_id = ?` 在后。
		return applyReceiptTransition(ctx, conn, in,
			notification.DeliveryFailed, markReceiptFailedSQL,
			notification.ReceiptFailureCode, in.DeliveryID, in.UserID)
	default:
		return notification.ReceiptIgnored, errsValidation("回执状态只允许 delivered / failed")
	}
}

// applyReceiptTransition 执行一次 CAS 并按「受影响行数 + 读回状态」分类结果。
//
// 分类规则（见 `notification.ReceiptOutcome`）：
//   - 影响 1 行              → Applied；
//   - 影响 0 行且已是目标态   → Duplicate（重复上报的幂等命中）；
//   - 影响 0 行且归属读不到   → ErrDeliveryNotFound（不存在或不属于该密钥，同形 404）；
//   - 影响 0 行且非目标态     → Ignored（被更强的终态占据，保持原状）。
//
// 读回是必要的：0 行的原因有三种（已是目标态 / 被更强状态占据 / 行在窗口内被删），
// 只有读一次才能把它们区分开——而「不存在」必须报 404，不能静默 204。
func applyReceiptTransition(
	ctx context.Context, conn sqlExecer, in *notification.ReceiptInput,
	target notification.DeliveryStatus, query string, args ...any,
) (notification.ReceiptOutcome, error) {
	res, err := conn.ExecContext(ctx, query, args...)
	if err != nil {
		return notification.ReceiptIgnored, fmt.Errorf("adapter: 应用投递 %d 回执失败: %w", in.DeliveryID, err)
	}
	affected, aerr := res.RowsAffected()
	if aerr != nil {
		return notification.ReceiptIgnored, fmt.Errorf("adapter: 读取回执行数失败: %w", aerr)
	}
	if affected > 0 {
		return notification.ReceiptApplied, nil
	}
	var latest string
	if err = conn.QueryRowContext(ctx, receiptOwnedDeliverySQL, in.DeliveryID, in.UserID).
		Scan(&latest); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return notification.ReceiptIgnored, notification.ErrDeliveryNotFound
		}
		return notification.ReceiptIgnored, fmt.Errorf("adapter: 回执后读回投递 %d 状态失败: %w", in.DeliveryID, err)
	}
	if notification.DeliveryStatus(latest) == target {
		return notification.ReceiptDuplicate, nil
	}
	return notification.ReceiptIgnored, nil
}

// ─────────────────────────────────────────────────────────────
// 小工具
// ─────────────────────────────────────────────────────────────

// marketingNullString 把 sql.NullString 转成 *string（**空串同样视为 NULL**）。
//
// 与 catalog_admin.go 的 `adminNullString` 有意不同：后者只把 SQL NULL 转 nil，
// 空串原样保留。这里空串也视为 nil，因为 `remark` / `display_name` 这类
// 「可选说明」列在旧库里既有 NULL 也有空串两种「没填」的表达，不归一的话
// 同一个字段会在响应里出现 null 与 "" 两种形态（前端得写两套判空）。
// 因此不能用既有函数，也不改名复用——两者的语义差异就是它们存在的理由。
func marketingNullString(v sql.NullString) *string {
	if !v.Valid || strings.TrimSpace(v.String) == "" {
		return nil
	}
	s := v.String
	return &s
}
