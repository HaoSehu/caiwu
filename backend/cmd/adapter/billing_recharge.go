package adapter

// 充值域（`recharges`）的仓储适配器。
//
// # 对应关系
//
//	BillingRechargeRepo      → billing.AdminRechargeRepository（管理端充值列表）
//	                         → billing.ClientRechargeRepository（客户端按单号查充值）
//	PluginRechargeChannelRepo → billing.RechargeChannelReader（可用充值渠道投影）
//
// 前两个接口放在同一个类型上：都以 `billing_payments` 为唯一事实源，
// 列集与转换规则必须一致（同一笔充值在管理端与客户端不能出现两种状态），
// 拆成两个类型会让这份规则复制两份。
//
// # 为什么手写 SQL 而不是 sqlc
//
// 与 `billing_admin_extra.go` 头部同一条理由：sqlc 的 `db/gen/querier.go`
// 与 `db/gen/models.go` 是全局聚合文件，只能由协调者串行重生成。
// 对应语句已登记在 `db/queries/billing/recharges.sql`，
// **列集、WHERE 与参数顺序必须与那里一致**，由
// `cmd/adapter/billing_recharge_test.go` 的 sqlmock 用例逐字钉死。
//
// # 跨域读取
//
// 渠道列表读 plugin 域的两张表（`plugin_integration_plugins` /
// `plugin_integration_plugin_bindings`）。`internal/billing` 不得 import
// plugin 域包，因此由本文件做只读投影——与 `IdentityUserBriefRepo` 读
// `identity_users`、`SmsUserBriefRepo` 读 `identity_users` 同一口径：
// 只做形状转换，不做业务裁决（归一化、去重、枚举过滤都在域层）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/billing"
)

// errBillingRechargeRepoNotReady 是零值仓储被调用时的错误。
var errBillingRechargeRepoNotReady = errors.New(
	"adapter: 充值仓储未初始化（请用 NewBillingRechargeRepo 构造）")

// BillingRechargeRepo 实现充值域的读路径。
type BillingRechargeRepo struct {
	db *sql.DB
}

// NewBillingRechargeRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewBillingRechargeRepo(db *sql.DB) (*BillingRechargeRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &BillingRechargeRepo{db: db}, nil
}

var (
	_ billing.AdminRechargeRepository  = (*BillingRechargeRepo)(nil)
	_ billing.ClientRechargeRepository = (*BillingRechargeRepo)(nil)
)

// ─────────────────────────────────────────────────────────────
// 充值写入：预建账单 + 作废（clientCreateRecharge）
// ─────────────────────────────────────────────────────────────

// BillingRechargeWriteRepo 实现 `billing.RechargeInvoiceWriter`。
//
// # 为什么独立于 `BillingInvoiceRepo`
//
// 充值只需要「插一张未付充值账单」与「CAS 作废未收款账单」两个动作，
// 而 `BillingInvoiceRepo` 的 `Insert` 是通用入口（要求调用方填全 24 列）。
// 这里把列子集固定下来，写入形状与充值语义一一对应，避免调用方漏填
// `requires_refund_state` 之类会被 DB CHECK 拒绝的列。
//
// # 复用的列集
//
// INSERT 直接复用 `insertBillingInvoiceSQL`（`billing.go`）——同一份列序与
// 参数序，避免「账单插入有两份写法、其中一份少一列」这类漂移。
type BillingRechargeWriteRepo struct {
	db *sql.DB
}

// NewBillingRechargeWriteRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewBillingRechargeWriteRepo(db *sql.DB) (*BillingRechargeWriteRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &BillingRechargeWriteRepo{db: db}, nil
}

var _ billing.RechargeInvoiceWriter = (*BillingRechargeWriteRepo)(nil)

// InsertUnpaidRecharge 写一张 `type='recharge'`、`status='unpaid'` 的账单。
//
// 校验分三层，任一层不满足都在**写库前**拒绝：
//   - 金额必须 > 0（充值不存在 0 元单，红字账单走 `InsertManualReversal`）；
//   - 状态必须是 unpaid（充值账单由回调推进，此处不该出现已付/已取消）；
//   - 类型必须是 recharge（读路径按它筛选，写错会让这笔充值不出现在列表里）。
func (r *BillingRechargeWriteRepo) InsertUnpaidRecharge(ctx context.Context, inv *billing.Invoice) (uint64, error) {
	if r == nil || r.db == nil {
		return 0, errBillingAdapterNotReady
	}
	if inv == nil {
		return 0, errors.New("adapter: 充值账单不能为 nil")
	}
	if inv.Type != billing.InvoiceTypeRecharge {
		return 0, fmt.Errorf("adapter: 充值账单类型必须是 %q（收到 %q）",
			billing.InvoiceTypeRecharge, inv.Type)
	}
	if inv.Status != billing.InvoiceUnpaid {
		return 0, fmt.Errorf("adapter: 充值账单初始状态必须是 unpaid（收到 %q）", inv.Status)
	}
	if inv.AmountCents <= 0 || inv.PayableCents != inv.AmountCents {
		return 0, fmt.Errorf(
			"adapter: 充值账单金额非法（amount=%d payable=%d，要求 payable == amount > 0）",
			inv.AmountCents, inv.PayableCents)
	}
	if inv.UserID == 0 {
		return 0, errors.New("adapter: 充值账单缺少 user_id")
	}
	if strings.TrimSpace(inv.InvoiceNo) == "" {
		return 0, errors.New("adapter: 充值账单缺少 invoice_no")
	}
	state := inv.RequiresRefundState
	if state == "" {
		state = billing.RefundStateNone
	}

	res, err := billingConn(ctx, r.db).ExecContext(ctx, insertBillingInvoiceSQL,
		inv.InvoiceNo,
		inv.UserID,
		nullU64Arg(inv.OrderID),
		nullU64Arg(inv.OriginInvoiceID),
		nullU64Arg(inv.ProductID),
		inv.Type,
		string(inv.Status),
		inv.Currency,
		nullStringArg(billingOptionalString(inv.BillingCycle)),
		inv.Quantity,
		inv.AmountCents,
		inv.DiscountCents,
		inv.MemberDiscountCents,
		inv.PayableCents,
		inv.PaidCents,
		inv.RefundCents,
		nullTimeArg(inv.DueAt),
		nullTimeArg(inv.PaidAt),
		nullTimeArg(inv.CancelledAt),
		boolToUint8(inv.FulfillmentPending),
		boolToUint8(inv.RequiresRefund),
		string(state),
		inv.CreatedAt,
		inv.UpdatedAt,
	)
	if err != nil {
		if isDuplicateKey(err) {
			return 0, fmt.Errorf("adapter: 充值账单号 %s 已存在（唯一键冲突）: %w", inv.InvoiceNo, err)
		}
		return 0, fmt.Errorf("adapter: 插入充值账单失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取充值账单自增 ID 失败: %w", err)
	}
	if id <= 0 {
		return 0, fmt.Errorf("adapter: 插入充值账单后得到非法自增 ID %d", id)
	}
	inv.ID = uint64(id)
	return inv.ID, nil
}

// cancelUnpaidRechargeSQL 以 CAS 作废未收款的充值账单。
//
// 三个条件缺一不可：
//   - `status = 'unpaid'`：已付/已取消的账单不能被这次补偿改掉；
//   - `paid_cents = 0`：并发下用户可能已经付掉，作废一笔真实收款会留下孤儿；
//   - `type = 'recharge'`：这张仓储只服务充值，误传 ID 不得改到别的账单。
const cancelUnpaidRechargeSQL = `
UPDATE billing_invoices
SET status = 'cancelled', cancelled_at = ?, updated_at = ?
WHERE id = ? AND status = 'unpaid' AND paid_cents = 0 AND type = 'recharge'`

// CancelUnpaidRecharge 以 CAS 作废未收款的充值账单。
//
// 返回受影响行数：0 表示状态已被并发推进（例如用户刚付掉），调用方据此
// 判断是否需要人工核对——**不把 0 行当成功**。
func (r *BillingRechargeWriteRepo) CancelUnpaidRecharge(ctx context.Context, invoiceID uint64, at time.Time) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errBillingAdapterNotReady
	}
	if invoiceID == 0 {
		return 0, errors.New("adapter: 作废充值账单需要非零账单 ID")
	}
	res, err := billingConn(ctx, r.db).ExecContext(ctx, cancelUnpaidRechargeSQL, at, at, invoiceID)
	if err != nil {
		return 0, fmt.Errorf("adapter: 作废充值账单 %d 失败: %w", invoiceID, err)
	}
	n, rerr := res.RowsAffected()
	if rerr != nil {
		return 0, fmt.Errorf("adapter: 读取作废充值账单 %d 的影响行数失败: %w", invoiceID, rerr)
	}
	return n, nil
}

// ─────────────────────────────────────────────────────────────
// 列集与行扫描
// ─────────────────────────────────────────────────────────────

// billingRechargeColumns 是充值行读取的完整列集（列表与按单号查询共用）。
//
// `plugin_name` / `option_name` 是**历史快照**：旧库曾把「插件名 - 渠道名」
// 拼进 option_name，展示前必须剥前缀（规则在领域层的 `ChannelName()`）。
// 两列都不下发用户端，只参与名称推导。
const billingRechargeColumns = `
  p.id, p.payment_no, p.user_id, p.invoice_id, p.gateway_key, p.payment_type,
  p.plugin_name, p.option_name,
  p.amount_cents, p.currency, p.status, p.gateway_trade_no, p.paid_at, p.created_at`

// billingRechargeRow 是充值行的原始形状。
type billingRechargeRow struct {
	ID             uint64
	PaymentNo      string
	UserID         uint64
	InvoiceID      sql.NullInt64
	GatewayKey     sql.NullString
	PaymentType    string
	PluginName     sql.NullString
	OptionName     sql.NullString
	AmountCents    int64
	Currency       string
	Status         string
	GatewayTradeNo sql.NullString
	PaidAt         sql.NullTime
	CreatedAt      time.Time
}

// scan 按 billingRechargeColumns 的列顺序填充。
func (r *billingRechargeRow) scan(s billingScanner) error {
	return s.Scan(&r.ID, &r.PaymentNo, &r.UserID, &r.InvoiceID, &r.GatewayKey,
		&r.PaymentType, &r.PluginName, &r.OptionName,
		&r.AmountCents, &r.Currency, &r.Status, &r.GatewayTradeNo, &r.PaidAt,
		&r.CreatedAt)
}

// toRechargeRecord 把行转成领域读模型。
//
// **不做状态翻译**：`DBStatus` 原样保留，由领域层的 `Status()` 统一翻译
// （翻译规则属于领域，管理端与客户端必须同源）。
func toRechargeRecord(row *billingRechargeRow) (*billing.RechargeRecord, error) {
	invoiceID, err := nullUint64(row.InvoiceID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 充值 %d 的 invoice_id 非法: %w", row.ID, err)
	}
	return &billing.RechargeRecord{
		PaymentID:      row.ID,
		PaymentNo:      row.PaymentNo,
		UserID:         row.UserID,
		InvoiceID:      invoiceID,
		GatewayKey:     billingStringOrEmpty(row.GatewayKey),
		PaymentType:    row.PaymentType,
		PluginNameRaw:  billingStringOrEmpty(row.PluginName),
		OptionNameRaw:  billingStringOrEmpty(row.OptionName),
		AmountCents:    row.AmountCents,
		Currency:       row.Currency,
		DBStatus:       row.Status,
		GatewayTradeNo: billingStringOrEmpty(row.GatewayTradeNo),
		PaidAt:         nullTimePtr(row.PaidAt),
		CreatedAt:      row.CreatedAt,
	}, nil
}

// ─────────────────────────────────────────────────────────────
// 管理端列表
// ─────────────────────────────────────────────────────────────

// rechargeWhere 把仓储筛选条件编译成 WHERE 片段与参数。
//
// **片段是常量，值全部走占位符**——这是唯一的注入防线。
// 返回的片段不带 `WHERE` 关键字（由调用方拼）。
//
// 充值口径（`invoice_id IS NULL OR i.type = 'recharge'`）是**恒定条件**，
// 不属于筛选：它不是调用方可选的，写进 here 会让「列表与计数」两处
// 各写一遍而漂移，因此固定在下方两条 SQL 的共享前缀里。
func rechargeWhere(q *billing.RechargeQuery) (clause string, args []any) {
	conds := make([]string, 0, 3)
	args = make([]any, 0, 3)

	if len(q.DBStatuses) > 0 {
		placeholders := make([]string, len(q.DBStatuses))
		for i, st := range q.DBStatuses {
			placeholders[i] = "?"
			args = append(args, st)
		}
		conds = append(conds, "p.status IN ("+strings.Join(placeholders, ",")+")")
	}
	if q.GatewayKey != nil {
		// 库内 gateway_key 可空：NULL 不匹配任何枚举筛选（第一版口径，
		// 与旧库「回查 payment_callbacks 还原渠道」的差异已登记在交付说明）。
		conds = append(conds, "p.gateway_key = ?")
		args = append(args, *q.GatewayKey)
	}
	if len(conds) == 0 {
		return "", args
	}
	return " AND " + strings.Join(conds, " AND "), args
}

// rechargeOrderBy 把排序键翻译成 ORDER BY 片段。
//
// switch 而不是拼接：即使上游忘了做白名单校验，这里也只会产出两个固定
// 字符串之一；非法值直接报错。alias 是固定字面量，不由用户输入决定。
func rechargeOrderBy(sortBy string, desc bool) (string, error) {
	var col string
	switch sortBy {
	case billing.AdminSortByCreatedAt:
		col = "created_at"
	case billing.AdminSortByID:
		col = "id"
	default:
		return "", fmt.Errorf("adapter: 不支持的排序字段 %q", sortBy)
	}
	dir := "ASC"
	if desc {
		dir = "DESC"
	}
	return " ORDER BY p." + col + " " + dir, nil
}

// ListAdmin 分页列充值记录。
func (r *BillingRechargeRepo) ListAdmin(ctx context.Context, q *billing.RechargeQuery, limit, offset int32) ([]billing.RechargeRecord, error) {
	if r == nil || r.db == nil {
		return nil, errBillingRechargeRepoNotReady
	}
	if q == nil {
		return nil, errors.New("adapter: 充值筛选条件不能为 nil")
	}
	if limit <= 0 {
		return nil, errors.New("adapter: limit 必须大于 0")
	}
	if offset < 0 {
		return nil, errors.New("adapter: offset 不能为负")
	}
	where, args := rechargeWhere(q)
	orderBy, err := rechargeOrderBy(q.SortBy, q.SortDesc)
	if err != nil {
		return nil, err
	}
	query := "SELECT " + billingRechargeColumns + rechargeFromClause + where + orderBy + " LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := billingConn(ctx, r.db).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询管理端充值记录失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]billing.RechargeRecord, 0, limit)
	for rows.Next() {
		var row billingRechargeRow
		if serr := row.scan(rows); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描充值记录行失败: %w", serr)
		}
		rec, cerr := toRechargeRecord(&row)
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, *rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历充值记录结果集失败: %w", rerr)
	}
	return out, nil
}

// CountAdmin 统计充值记录数（与 ListAdmin 同一 WHERE）。
func (r *BillingRechargeRepo) CountAdmin(ctx context.Context, q *billing.RechargeQuery) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errBillingRechargeRepoNotReady
	}
	if q == nil {
		return 0, errors.New("adapter: 充值筛选条件不能为 nil")
	}
	where, args := rechargeWhere(q)
	query := "SELECT COUNT(*) " + rechargeFromClause + where

	var total int64
	if err := billingConn(ctx, r.db).QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("adapter: 统计充值记录数失败: %w", err)
	}
	return total, nil
}

// rechargeFromClause 是列表与计数共用的 FROM + 充值口径条件。
//
// 抽成常量而不是各写一遍：两处一旦分叉，分页元数据（total）就会与
// 列表条数不一致，而这种漂移只在「有非充值支付混入」时才暴露。
//
// LEFT JOIN 而不是 JOIN：`invoice_id IS NULL` 的直达充值支付必须保留
// （旧库充值下单先建 payments 再挂账单）。
const rechargeFromClause = `
FROM billing_payments p
LEFT JOIN billing_invoices i ON i.id = p.invoice_id
WHERE (p.invoice_id IS NULL OR i.type = 'recharge')`

// ─────────────────────────────────────────────────────────────
// 客户端：按支付单号
// ─────────────────────────────────────────────────────────────

// GetByPaymentNo 按支付单号读一笔充值。
//
// **不存在返回 (nil, nil)**：与 `BillingPaymentRepo.GetByID` 同契约，
// 由领域层统一收敛成 `billing.ErrRechargeNotFound`。
// **不做归属校验**：那需要 claims 里的用户 ID，属于服务层（见领域层注释）。
func (r *BillingRechargeRepo) GetByPaymentNo(ctx context.Context, paymentNo string) (*billing.RechargeRecord, error) {
	if r == nil || r.db == nil {
		return nil, errBillingRechargeRepoNotReady
	}
	no := strings.TrimSpace(paymentNo)
	if no == "" {
		return nil, errors.New("adapter: 支付单号不能为空")
	}
	var row billingRechargeRow
	err := row.scan(billingConn(ctx, r.db).QueryRowContext(ctx,
		getRechargeByPaymentNoSQL, no))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil // 契约：不存在返回 (nil, nil)
		}
		return nil, fmt.Errorf("adapter: 读取充值单 %s 失败: %w", no, err)
	}
	return toRechargeRecord(&row)
}

// getRechargeByPaymentNoSQL 与 rechargeFromClause 共用同一口径：
// 充值端点不应能查到新购/续费订单的支付单。
const getRechargeByPaymentNoSQL = "SELECT " + billingRechargeColumns +
	rechargeFromClause + " AND p.payment_no = ?"

// ─────────────────────────────────────────────────────────────
// 客户端：可用渠道（plugin 域只读投影）
// ─────────────────────────────────────────────────────────────

// PluginRechargeChannelRepo 实现 `billing.RechargeChannelReader`。
//
// 读 `plugin_integration_plugins`（domain='payment' 且 status=1），
// 并要求存在启用的 payment 绑定：没有绑定等于「装了但没配」，展示给用户
// 只会得到一个点了就失败的渠道。
type PluginRechargeChannelRepo struct {
	db *sql.DB
}

// NewPluginRechargeChannelRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewPluginRechargeChannelRepo(db *sql.DB) (*PluginRechargeChannelRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &PluginRechargeChannelRepo{db: db}, nil
}

var _ billing.RechargeChannelReader = (*PluginRechargeChannelRepo)(nil)

// listEnabledPaymentChannelsSQL 返回已启用的支付插件。
//
// 用 EXISTS 而不是 JOIN：同一插件可能有多条 payment 绑定（不同 bindable 对象），
// JOIN 会把同一插件翻成多行、用户端出现重复渠道。
//
// 不选 `config_schema_json` / `secret_json`：渠道列表只需要标识与名称。
const listEnabledPaymentChannelsSQL = `
SELECT p.id, p.plugin_key, p.name, c.config_json
FROM plugin_integration_plugins p
LEFT JOIN plugin_integration_plugin_configs c ON c.plugin_id = p.id
WHERE p.domain = 'payment'
  AND p.status = 1
  AND EXISTS (
    SELECT 1 FROM plugin_integration_plugin_bindings b
    WHERE b.plugin_id = p.id
      AND b.status = 1
      AND b.binding_type = 'payment'
  )
ORDER BY p.id ASC`

// ListRechargeChannels 返回已启用的支付插件（code = plugin_key）。
//
// 返回**未归一化**的候选集：contract 枚举过滤、历史别名归一、去重与
// 名称兜底都在领域层完成（业务规则不落在存储层）。
func (r *PluginRechargeChannelRepo) ListRechargeChannels(ctx context.Context) ([]billing.RechargeChannel, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("adapter: 充值渠道仓储未初始化（请用 NewPluginRechargeChannelRepo 构造）")
	}
	rows, err := billingConn(ctx, r.db).QueryContext(ctx, listEnabledPaymentChannelsSQL)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询支付插件失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]billing.RechargeChannel, 0, 8)
	for rows.Next() {
		var (
			id        uint64
			key       string
			name      sql.NullString
			rawConfig []byte
		)
		if serr := rows.Scan(&id, &key, &name, &rawConfig); serr != nil {
			return nil, fmt.Errorf("adapter: 扫描支付插件行失败: %w", serr)
		}
		pluginName := billingStringOrEmpty(name)
		out = append(out, billing.RechargeChannel{
			Code:       key,
			Name:       pluginName,
			Enabled:    true, // WHERE status = 1 已保证
			PluginName: pluginName,
			// payment_types 来自插件 config_json（易支付可同时开 alipay/wxpay）。
			// 解析失败时留空：领域层会回落到「单渠道」，不会让整个列表失败。
			PaymentTypes: paymentTypesFromConfig(rawConfig),
		})
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历支付插件结果集失败: %w", rerr)
	}
	return out, nil
}

// paymentTypesFromConfig 从插件 `config_json` 里提取 `payment_types`。
//
// 三种存法都要接受（旧库是 checkbox，可能存成数组、JSON 串或逗号串）；
// 解析失败返回 nil，由领域层回落到单渠道——一个插件的配置格式问题
// 不该让整张渠道列表 500。
func paymentTypesFromConfig(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil
	}
	value, ok := cfg["payment_types"]
	if !ok {
		return nil
	}
	switch t := value.(type) {
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		trimmed := strings.TrimSpace(t)
		if trimmed == "" {
			return nil
		}
		parts := strings.Split(trimmed, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if v := strings.TrimSpace(p); v != "" {
				out = append(out, v)
			}
		}
		return out
	default:
		return nil
	}
}
