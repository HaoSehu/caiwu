package billing

// 充值域（`recharges`）的领域层：管理端充值记录、客户端充值状态、可用充值渠道。
//
// # 本文件覆盖的 operationId（`docs/pending-by-domain.json` 的 recharges 分组）
//
//	GET  /admin/recharges                       adminListRecharges
//	POST /client/recharges                      clientCreateRecharge
//	GET  /client/recharges/channels             clientListRechargeChannels
//	GET  /client/recharges/{payment_no}         clientGetRecharge
//
// # 创建充值的两个前置条件（缺一即 501，不静默降级）
//
// `clientCreateRecharge` 复用 `MixGateway.CreatePendingPayment`（「先落库再预下单、
// 失败不留可支付单」的顺序由该接口的实现负责）。本域**没有**自己再写一套预下单：
//   - 网关预下单能力（`MixGateway` 的实现）未注入 → handler 返回 501，
//     detail 指明「需要装配 `MixGateway`（真实网关 Precreator）」；
//   - 到账链路（回调验签 + 加余额 + RECHARGE 台账 + `billing_recharge_records`）
//     **仍未接线**：本端点只负责创建待支付单并给出支付链接。
//
// **装配红线**：只要真实网关预下单能力（`adapter.Precreator`）还是 nil，
// 装配层就**不得**把 `MixGateway` 注入 `RechargeDeps.Placer`。否则用户可以真的
// 付款，而本仓没有任何链路会把钱入账——这正是「挂一个一定能创建但永远不到账的
// 端点比不挂更糟」。
//
// # 为什么要先建一张 `type='recharge'` 的账单
//
// `billing_payments.invoice_id` 在本域是「这笔钱归到哪张结算凭证」的锚点：
//   - `MixGatewayBridge` 的实现（`PaymentService.CreatePayment`）要求
//     `invoice_id != 0`，并在锁内校验归属、状态与尚欠金额——复用这套校验
//     比自己再写一遍「金额是否合法」可靠；
//   - 管理端/客户端两条读路径的充值口径本来就接受 `invoice.type = 'recharge'`
//     （见 `db/queries/billing/recharges.sql`）。
//
// 与旧库的**有意差异**：旧库充值先把 `payments.invoice_id` 写成 NULL，到账后
// 再由 `ensureRechargeInvoiceProjection` 补建账单。新实现先建未付账单、再挂支付，
// 好处是金额与归属在**发起时**就受账单级校验保护，账单列表也不会出现「付了钱却
// 没有凭证」的窗口。到账链路接线时必须复用这张预建账单（按 `invoice_id` 匹配），
// 不得再补建第二张。
//
// # 三条口径
//
//  1. **充值口径**：只把「已挂 `type='recharge'` 账单」或「尚未挂账单」
//     的支付算作充值。新购/续费/升级的支付不属于充值——否则管理端的
//     「充值额」会被购买额污染（旧库 AdminFinanceQueryService::paginateRecharges
//     的口径）。
//  2. **金额一律 int64 分**：本文件不做任何浮点换算。
//  3. **身份只来自 claims**：归属判定在服务层用 `userID` 入参完成，
//     从不接受调用方自报的 user_id（见 `ClientRechargeService.Get`）。
//
// # 状态枚举的两处坑
//
//   - 库内 `ck_payment_status` 只允许 pending/succeeded/cancelled/refunded，
//     **没有 failed**；而契约 `Recharge.status` 的枚举是
//     pending/succeeded/failed/cancelled（没有 refunded）。
//     因此 `failed` 与 `cancelled` 在本域是**等价筛选值**（都落成库内的
//     cancelled/refunded 一档），输出永远只会出现 pending/succeeded/cancelled
//     三者。把两个库内值硬拆成 failed/cancelled 会让「按 failed 筛出来的行
//     显示成 cancelled」，列表与筛选自相矛盾。
//   - `refunded` 在契约里没有对应值，归入同一档（资金并未留存）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ─────────────────────────────────────────────────────────────
// 状态与展示名
// ─────────────────────────────────────────────────────────────

// RechargeStatus 是契约 `Recharge.status` 的枚举值。
//
// 注意：`RechargeFailed` 只作为**筛选值**出现。库内没有 failed，
// 读回时不会产出该值（见文件头「状态枚举的两处坑」）。
type RechargeStatus string

const (
	// RechargePending 待支付
	RechargePending RechargeStatus = "pending"
	// RechargeSucceeded 已支付
	RechargeSucceeded RechargeStatus = "succeeded"
	// RechargeFailed 支付失败（筛选别名，等价于 cancelled）
	RechargeFailed RechargeStatus = "failed"
	// RechargeCancelled 已取消/已关闭
	RechargeCancelled RechargeStatus = "cancelled"
)

// Valid 报告状态是否属于契约枚举。
func (s RechargeStatus) Valid() bool {
	switch s {
	case RechargePending, RechargeSucceeded, RechargeFailed, RechargeCancelled:
		return true
	}
	return false
}

// rechargeDBStatuses 把契约状态翻译成库内 `billing_payments.status` 白名单。
//
// 空切片表示「不筛」。`failed` 与 `cancelled` 落成同一档：
// 库内 cancelled 无法区分「支付失败」与「用户取消」，refunded 在契约里
// 也没有独立取值（资金未留存，与关闭同档）。
func rechargeDBStatuses(s *RechargeStatus) []string {
	if s == nil {
		return nil
	}
	switch *s {
	case RechargePending:
		return []string{"pending"}
	case RechargeSucceeded:
		return []string{"succeeded"}
	case RechargeFailed, RechargeCancelled:
		return []string{"cancelled", "refunded"}
	default:
		return nil
	}
}

// RechargeStatusFromDB 把库内支付状态翻译成契约 `Recharge.status`。
//
// 返回值是**契约枚举**，绝不回传契约外的字符串（前端按枚举渲染标签，
// 出现未知值只会显示成空白）。未知库内值返回 false，由调用方决定
// 是报错还是按 cancelled 兜底——本域统一按 cancelled 展示并留待对账发现。
func RechargeStatusFromDB(dbStatus string) (RechargeStatus, bool) {
	switch dbStatus {
	case "pending":
		return RechargePending, true
	case "succeeded":
		return RechargeSucceeded, true
	case "cancelled", "refunded":
		return RechargeCancelled, true
	default:
		return "", false
	}
}

// rechargeChannelLabels 是渠道的展示名（契约 `RechargeChannel.name` 的兜底值）。
//
// 只覆盖契约 `PaymentGatewayCode` 的五个取值。渠道的权威名称来自
// 插件注册表（`plugin_integration_plugins.name`）；这里只在插件缺失时
// 提供一个人能读懂的兜底名，**不臆造插件名**（插件名是管理端维度，
// 不得出现在用户端）。
var rechargeChannelLabels = map[string]string{
	"alipay":     "支付宝",
	"wechat":     "微信支付",
	"yipay":      "易支付",
	"stripe":     "Stripe 支付",
	"alipay_f2f": "支付宝当面付",
}

// RechargeChannelLabel 返回渠道的兜底展示名（未收录时回传 code 本身）。
func RechargeChannelLabel(code string) string {
	if label, ok := rechargeChannelLabels[code]; ok {
		return label
	}
	return code
}

// ─────────────────────────────────────────────────────────────
// 读模型
// ─────────────────────────────────────────────────────────────

// RechargeRecord 是一条充值支付的库内事实（跨批次共用：管理端列表与客户端详情）。
//
// 字段刻意保持「库内原样」：状态保留 `DBStatus` 原文，由 `RechargeStatus()`
// 翻译成契约枚举——**翻译规则属于领域**，不能散落在适配器里，
// 否则管理端与客户端两处会给出不同的状态。
type RechargeRecord struct {
	// PaymentID 是 `billing_payments.id`（对外渲染成字符串）
	PaymentID uint64
	// PaymentNo 是 `billing_payments.payment_no`（唯一键，客户端按它对账）
	PaymentNo string
	// UserID 是支付归属（归属校验的唯一依据）
	UserID uint64
	// InvoiceID 为 nil 表示这笔支付尚未挂账单（旧库充值下单的直达支付路径）
	InvoiceID *uint64
	// GatewayKey 是网关标识（库内可空；空值不等于「没有渠道」，
	// 只是历史行的渠道证据尚未迁移，见文件头与适配器注释）
	GatewayKey string
	// PaymentType 是通道快照（如 alipay / wxpay）
	PaymentType string
	// OptionNameRaw 是下单时选的通道名称快照原文（`billing_payments.option_name`）。
	// 旧库历史上曾把「插件名 - 渠道名」拼进该列，展示前必须经
	// `ChannelName()` 剥掉插件名前缀。
	OptionNameRaw string
	// PluginNameRaw 是插件名称快照（`billing_payments.plugin_name`）。
	// 只用于从 `option_name` 里剥前缀，**不下发给用户端**（插件名是管理端维度）。
	PluginNameRaw string
	// AmountCents 是充值金额（整数分）
	AmountCents int64
	// Currency 币种（三位大写）
	Currency string
	// DBStatus 是库内 `billing_payments.status` 原文
	DBStatus string
	// GatewayTradeNo 是网关流水号（可为空）
	GatewayTradeNo string
	// PaidAt 到账时间（未支付为 nil）
	PaidAt *time.Time
	// CreatedAt 发起时间
	CreatedAt time.Time
}

// Status 返回契约枚举状态。
//
// 未知库内值按 cancelled 展示：它不是「待支付」也不是「已到账」，
// 归到「不会再到账」这一档最安全（前端据此不再轮询）。这类数据应通过
// 对账发现，而不是在这里静默创造一个新的枚举值。
func (r *RechargeRecord) Status() RechargeStatus {
	if st, ok := RechargeStatusFromDB(r.DBStatus); ok {
		return st
	}
	return RechargeCancelled
}

// ChannelCode 返回契约 `PaymentGatewayCode` 口径的渠道值。
//
// 优先级：`gateway_key` → `payment_type` → 空串。
//
// **空串是真实存在的结果**：历史行的 gateway_key 为空，而旧库靠回查
// `payment_callbacks` 还原渠道（PaymentChannelLabel::resolveGatewayKey），
// Go 侧尚未迁移该还原能力。此时宁可返回空串（前端显示「—」），
// **不猜**——猜错会让账单上的支付方式与真实收款渠道不一致，比留空更糟。
//
// # 与旧库的一处显式差异（更宽容）
//
// 旧库 `PaymentGatewayCode::normalize` 只做别名替换、**不改大小写**，
// 因此库里存 'ALIPAY' 时旧库读出来不匹配第三方清单（展示为空）。
// 这里额外做了小写化，于是 'ALIPAY' 会被识别成 `alipay`。
// 这是**读方向**的宽容化：输出仍然只可能是契约枚举内的值，
// 不会产生枚举外字符串，也不会改变任何写入行为。
// 保留它的理由是减少「明明有渠道却显示空」的运营困惑；
// 若审查要求严格对齐旧库，删掉这一行 `ToLower` 即可。
func (r *RechargeRecord) ChannelCode() string {
	for _, candidate := range []string{r.GatewayKey, r.PaymentType} {
		c := strings.ToLower(strings.TrimSpace(candidate))
		if isSpecGatewayCode(c) {
			return c
		}
	}
	return ""
}

// ChannelName 返回渠道展示名。
//
// 规则与旧库 `PaymentChannelLabel::channelNameFromPayment` 对齐：
//
//  1. `option_name` 存在时剥掉「插件名 - 」前缀，剩下的就是渠道名；
//     若剥完等于插件名（旧链路曾用插件名填 option_name），视为无效；
//  2. 否则按网关标识回落到渠道级名称；
//  3. 仍为空返回空串（前端显示「—」，不臆造）。
func (r *RechargeRecord) ChannelName() string {
	if raw := strings.TrimSpace(r.OptionNameRaw); raw != "" {
		plugin := strings.TrimSpace(r.PluginNameRaw)
		if ch := stripPluginPrefix(raw, plugin); ch != "" && ch != plugin {
			return ch
		}
	}
	if code := r.ChannelCode(); code != "" {
		return RechargeChannelLabel(code)
	}
	return ""
}

// rechargeLegacySeparator 是旧库「插件名 - 渠道名」拼接串的分隔符
// （PaymentChannelLabel::LEGACY_SEPARATOR）。
const rechargeLegacySeparator = " - "

// stripPluginPrefix 去掉历史拼接串里的插件名前缀，只保留最后一个分隔符之后的渠道名。
//
// 与旧库 `PaymentChannelLabel::stripPluginPrefix` 同规则：
// 前缀是 `插件名 + " - "` 时先剥它，否则按**最后一个**分隔符切。
func stripPluginPrefix(optionName, pluginName string) string {
	if pluginName != "" {
		if trimmed, ok := strings.CutPrefix(optionName, pluginName+rechargeLegacySeparator); ok {
			return strings.TrimSpace(trimmed)
		}
	}
	idx := strings.LastIndex(optionName, rechargeLegacySeparator)
	if idx < 0 {
		return strings.TrimSpace(optionName)
	}
	return strings.TrimSpace(optionName[idx+len(rechargeLegacySeparator):])
}

// ─────────────────────────────────────────────────────────────
// 管理端：筛选与仓储契约
// ─────────────────────────────────────────────────────────────

// AdminRechargeFilter 是管理端充值列表的筛选条件（契约参数口径）。
//
// 全部字段可选：nil 表示不筛。分页不在这里（由服务层归一）。
type AdminRechargeFilter struct {
	// Status 是契约枚举（pending/succeeded/failed/cancelled）
	Status *RechargeStatus
	// Channel 是契约 `PaymentGatewayCode`（已通过接口层校验）
	Channel *string
	// SortBy 只能是 `created_at` / `id`（白名单在服务层复核）
	SortBy   string
	SortDesc bool
}

// RechargeQuery 是仓储可执行的筛选条件（状态已翻译成库内枚举）。
//
// 仓储不认识契约枚举：它只负责按库内值筛选，翻译放在领域层。
type RechargeQuery struct {
	// DBStatuses 是库内 `billing_payments.status` 白名单；空表示不筛
	DBStatuses []string
	// GatewayKey 精确匹配 `billing_payments.gateway_key`；nil 表示不筛。
	// 库内 NULL 行不匹配任何渠道筛选（第一版口径，差异见文件头）。
	GatewayKey *string
	// SortBy 是已校验的排序键
	SortBy   string
	SortDesc bool
}

// AdminRechargeRepository 是管理端充值查询的持久化契约。
type AdminRechargeRepository interface {
	ListAdmin(ctx context.Context, q *RechargeQuery, limit, offset int32) ([]RechargeRecord, error)
	CountAdmin(ctx context.Context, q *RechargeQuery) (int64, error)
}

// AdminRechargeView 是充值记录 + 会员摘要的组合视图。
type AdminRechargeView struct {
	Record  RechargeRecord
	User    *UserBrief
	Channel string // 契约渠道值（可能为空串）
	Name    string // 渠道展示名（可能为空串）
}

// AdminRechargeQueryService 是管理端充值查询用例。
type AdminRechargeQueryService struct {
	repo  AdminRechargeRepository
	users UserBriefReader
}

// NewAdminRechargeQueryService 构造。
//
// users 不得为 nil：列表要展示账号，缺失时应启动失败而不是悄悄返回
// 一份「没有用户信息」的列表（运营会以为数据丢了）。
func NewAdminRechargeQueryService(repo AdminRechargeRepository, users UserBriefReader) (*AdminRechargeQueryService, error) {
	if repo == nil {
		return nil, errors.New("billing: AdminRechargeRepository 不能为 nil")
	}
	if users == nil {
		return nil, errors.New("billing: UserBriefReader 不能为 nil（充值列表需要展示会员摘要）")
	}
	return &AdminRechargeQueryService{repo: repo, users: users}, nil
}

// List 分页列充值记录。
func (s *AdminRechargeQueryService) List(ctx context.Context, f *AdminRechargeFilter, page, size int32) (*Page[AdminRechargeView], error) {
	if f == nil {
		return nil, errors.New("billing: 充值筛选条件不能为 nil")
	}
	// 筛选值在**用例边界**再校验一次。
	//
	// HTTP 层（`parseAdminRechargeFilter`）已经挡住非法枚举，但服务层不能
	// 依赖调用方：`rechargeDBStatuses` 对非法值返回 nil，而 nil 的语义是
	// 「不筛」——漏掉这道校验就会把「我筛了失败单」静默变成「看到全部单」，
	// 与 `normalizeAdminSort` 的「不静默回落」口径不一致。
	if f.Status != nil && !f.Status.Valid() {
		return nil, invalidEnum("status", string(*f.Status))
	}
	// 渠道归一后下推：库内 `gateway_key` 是 utf8mb4_unicode_ci（大小写不敏感），
	// 但归一能让「服务层校验的值」与「真正进 WHERE 的值」是同一个，
	// 避免出现「校验用小写、SQL 用原文」的两份口径。
	var channel *string
	if f.Channel != nil {
		c := strings.ToLower(strings.TrimSpace(*f.Channel))
		if !isSpecGatewayCode(c) {
			return nil, invalidEnum("channel", *f.Channel)
		}
		channel = &c
	}
	sortBy, ok := normalizeAdminSort(f.SortBy)
	if !ok {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "不支持按 %s 排序", f.SortBy).
			WithFields(errs.FieldError{Field: "sort", Message: "不支持的排序字段: " + f.SortBy})
	}
	query := &RechargeQuery{
		DBStatuses: rechargeDBStatuses(f.Status),
		GatewayKey: channel,
		SortBy:     sortBy,
		SortDesc:   f.SortDesc,
	}

	page, size = normalizePaging(page, size)
	total, err := s.repo.CountAdmin(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("billing: 统计充值记录数失败: %w", err)
	}
	out := &Page[AdminRechargeView]{Data: []AdminRechargeView{}, Meta: metaFor(page, size, 0)}
	if total == 0 {
		out.Meta = metaFor(page, size, total)
		return out, nil
	}

	rows, err := s.repo.ListAdmin(ctx, query, size, (page-1)*size)
	if err != nil {
		return nil, fmt.Errorf("billing: 查询充值记录失败: %w", err)
	}
	items, err := attachUserBriefs(ctx, s.users, rows,
		func(r RechargeRecord) uint64 { return r.UserID },
		func(r RechargeRecord, b *UserBrief) AdminRechargeView {
			return AdminRechargeView{
				Record:  r,
				User:    b,
				Channel: r.ChannelCode(),
				Name:    r.ChannelName(),
			}
		})
	if err != nil {
		return nil, err
	}
	out.Data = items
	out.Meta = metaFor(page, size, total)
	return out, nil
}

// ─────────────────────────────────────────────────────────────
// 客户端：按支付单号查充值
// ─────────────────────────────────────────────────────────────

// ErrRechargeNotFound 表示充值单不存在，或不属于当前调用方。
//
// **两种情形共用一个哨兵**是刻意的：契约 `clientGetRecharge` 只声明
// 200/404（没有 403），越权必须与「不存在」同形，否则可以从状态码
// 反推出「这个 payment_no 真实存在」。
var ErrRechargeNotFound = errors.New("billing: 充值单不存在")

// ClientRechargeRepository 是客户端充值查询的持久化契约。
type ClientRechargeRepository interface {
	// GetByPaymentNo 按支付单号读充值记录。
	//
	// **归属校验不在这里**：调用方必须拿到记录后用 claims 里的 userID 判定，
	// 这样「不存在」与「属于别人」由服务层统一收敛成同一个错误。
	// 仓储层若把 user_id 揉进 WHERE，服务层就无法区分二者了。
	GetByPaymentNo(ctx context.Context, paymentNo string) (*RechargeRecord, error)
}

// ClientRechargeService 是客户端充值查询用例。
type ClientRechargeService struct {
	repo ClientRechargeRepository
}

// NewClientRechargeService 构造。
func NewClientRechargeService(repo ClientRechargeRepository) (*ClientRechargeService, error) {
	if repo == nil {
		return nil, errors.New("billing: ClientRechargeRepository 不能为 nil")
	}
	return &ClientRechargeService{repo: repo}, nil
}

// Get 读当前用户的一笔充值。
//
// 越权与不存在**同形**（`ErrRechargeNotFound` → 404）：
// 契约本端点没有 403 响应，泄露存在性会让 payment_no（虽不可枚举）
// 变成可探测的枚举面。
func (s *ClientRechargeService) Get(ctx context.Context, userID uint64, paymentNo string) (*RechargeRecord, error) {
	if err := validateUserID(userID); err != nil {
		return nil, err
	}
	no := strings.TrimSpace(paymentNo)
	if no == "" {
		return nil, errs.New(errs.CodePLTValidationFailed, "payment_no 不能为空").
			WithFields(errs.FieldError{Field: "payment_no", Message: "不能为空"})
	}
	if len(no) > rechargePaymentNoMaxLen {
		return nil, errs.New(errs.CodePLTValidationFailed, "payment_no 过长").
			WithFields(errs.FieldError{Field: "payment_no", Message: "超过长度上限"})
	}
	rec, err := s.repo.GetByPaymentNo(ctx, no)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, ErrRechargeNotFound
	}
	if rec.UserID != userID {
		// 不区分「属于别人」与「不存在」：见方法注释。
		return nil, ErrRechargeNotFound
	}
	return rec, nil
}

// rechargePaymentNoMaxLen 是 `billing_payments.payment_no` 的列宽（VARCHAR(40)）。
const rechargePaymentNoMaxLen = 40

// ─────────────────────────────────────────────────────────────
// 客户端：可用充值渠道
// ─────────────────────────────────────────────────────────────

// RechargeChannel 是用户端可见的充值渠道。
//
// `min_cents` / `max_cents` / `fee_bp`（契约中的可选项）**第一版不下发**：
// 旧库的渠道选项载荷里没有这三项（normalizeGatewayOption 只产出
// key/name/label/plugin_name/channel_name/plugin_id/plugin_key/option_key），
// 新库也没有定义它们的来源（platform_settings 还是插件 config_json）。
// 编一个默认限额会让用户按错误上限下单，因此宁可不声明。
type RechargeChannel struct {
	// Code 是契约 `PaymentGatewayCode` 取值
	Code string
	// Name 是渠道展示名（插件名优先，缺失时用 `RechargeChannelLabel` 兜底）
	Name string
	// Enabled 恒为 true：仓储只返回已启用插件（见适配器）
	Enabled bool
	// PluginName 是插件名（仅管理端展示，用户端不得渲染）。
	PluginName string
	// ChannelName 是支付方式展示名（用户端唯一可读的展示名）。
	ChannelName string
	// PaymentType 是网关内部的渠道参数（易支付的 `alipay` / `wxpay`）。
	PaymentType string
	// PaymentTypes 是插件配置里启用的支付方式列表（仓储投影用）。
	//
	// 与 `PaymentType` 分工：后者是**展开后**的单行字段，前者是展开**前**
	// 插件自报的集合（一个插件可开多个）。
	PaymentTypes []string
}

// OptionKey 返回用户选择的稳定键（`<网关>:<支付方式>`）。
//
// 无 `payment_type` 时退化为网关本身——契约里 `alipay` / `wechat` 这类
// 单通道网关没有更细的区分。
func (c RechargeChannel) OptionKey() string {
	if c.PaymentType == "" {
		return c.Code
	}
	return c.Code + ":" + c.PaymentType
}

// RechargeChannelReader 是充值渠道的只读投影。
//
// 由 `cmd/adapter` 实现（读 `plugin_integration_plugins` 与
// `plugin_integration_plugin_bindings` 两张 plugin 域的表）。
// billing 域**不 import plugin**：跨域同步读一律在消费方定义接口、
// 装配层注入——与 `UserBriefReader` 同构。
type RechargeChannelReader interface {
	// ListRechargeChannels 返回已启用的支付插件（code = plugin_key）。
	//
	// 返回的是**未过滤的候选集**：归一化、去重、跳过契约外取值都由
	// 领域层完成（那是业务规则，不是存储细节）。
	ListRechargeChannels(ctx context.Context) ([]RechargeChannel, error)
}

// RechargeChannelService 是用户端充值渠道查询用例。
type RechargeChannelService struct {
	reader RechargeChannelReader
}

// NewRechargeChannelService 构造。
func NewRechargeChannelService(reader RechargeChannelReader) (*RechargeChannelService, error) {
	if reader == nil {
		return nil, errors.New("billing: RechargeChannelReader 不能为 nil（渠道列表必须能读插件注册表）")
	}
	return &RechargeChannelService{reader: reader}, nil
}

// List 返回可用充值渠道。
//
// 对「插件缺失 / 插件标识不在契约枚举内」**跳过并记日志**，不让整体失败：
// 一个装了但没登记好的插件不应该让用户充不了值（旧库
// PaymentGatewayManager::availableThirdPartyGateways 对 isEnabled() 异常
// 也是 skip + warning）。日志保留是为了让运营能定位「配了却没出现」的原因。
//
// 同一 code 只保留**首个**（插件按 id 升序返回）：契约的 RechargeChannel
// 是按渠道聚合的形状，同一渠道出现两行会让前端渲染重复选项。
func (s *RechargeChannelService) List(ctx context.Context) ([]RechargeChannel, error) {
	raw, err := s.reader.ListRechargeChannels(ctx)
	if err != nil {
		return nil, fmt.Errorf("billing: 读取充值渠道失败: %w", err)
	}
	out := make([]RechargeChannel, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, ch := range raw {
		code := normalizeRechargeChannelCode(ch.Code)
		if !isSpecGatewayCode(code) {
			slog.WarnContext(ctx, "跳过契约枚举外的支付渠道",
				slog.String("plugin_key", ch.Code),
				slog.String("reason", "plugin_key 不在 PaymentGatewayCode 枚举内"))
			continue
		}
		pluginName := strings.TrimSpace(ch.PluginName)
		if pluginName == "" {
			pluginName = strings.TrimSpace(ch.Name)
		}
		if pluginName == "" {
			pluginName = RechargeChannelLabel(code)
		}

		// 同一网关可承载多个支付方式（易支付的 alipay + wxpay）。
		// 去重键必须带 payment_type，否则「同一插件两个渠道」会被误并成一行，
		// 用户就永远选不到第二个。
		paymentTypes := ch.PaymentTypes
		if len(paymentTypes) == 0 {
			paymentTypes = []string{""}
		}
		for _, pt := range paymentTypes {
			dedup := code + "|" + pt
			if _, dup := seen[dedup]; dup {
				continue
			}
			seen[dedup] = struct{}{}
			out = append(out, RechargeChannel{
				Code:        code,
				Name:        pluginName,
				Enabled:     ch.Enabled,
				PluginName:  pluginName,
				ChannelName: rechargeChannelDisplayName(code, pt),
				PaymentType: pt,
			})
		}
	}
	return out, nil
}

// rechargeChannelDisplayName 返回用户端展示名（支付方式维度）。
//
// 有 `payment_type` 时按支付方式命名（`wxpay` → 微信支付）；
// 否则回落到网关级名称（如 `alipay` → 支付宝）。
// 与旧库 `PaymentGatewayCode::channelLabel(gateway, paymentType)` 等价。
func rechargeChannelDisplayName(code, paymentType string) string {
	switch strings.ToLower(strings.TrimSpace(paymentType)) {
	case "wxpay":
		return "微信支付"
	case "alipay":
		return "支付宝"
	}
	return RechargeChannelLabel(code)
}

// normalizeRechargeChannelCode 归一插件标识。
//
// 只处理旧库 `PaymentGatewayCode::normalize` 里明确存在的两个历史别名
// （`ali_pay` → `alipay`、`yi_pay` → `yipay`）与小写化；
// **不臆造新映射**。`alipay_f2f` 在契约里有独立取值，保持原样。
func normalizeRechargeChannelCode(code string) string {
	return NormalizeGatewayKey(code)
}

// NormalizeGatewayKey 把插件目录名/历史别名归一成契约里的网关编码。
//
// 导出给网关适配器复用：同一个别名（`yi_pay`）若在渠道列表与下单客户端
// 两处被归一成不同结果，会出现「列表里能选、下单说通道不存在」。
// 规则与旧库 `PaymentGatewayCode::normalize` 等价，且**不做模糊匹配**——
// 未知值原样返回（小写去空格），让上层按白名单拒绝，而不是猜成某个网关。
func NormalizeGatewayKey(code string) string {
	c := strings.ToLower(strings.TrimSpace(code))
	switch c {
	case "ali_pay":
		return "alipay"
	case "yi_pay":
		return "yipay"
	default:
		return c
	}
}

// ─────────────────────────────────────────────────────────────
// 客户端：发起充值（clientCreateRecharge）
// ─────────────────────────────────────────────────────────────

// 充值金额上下界（整数分）。
//
// 与旧库 `StoreRequest` 的 `min:1|max:50000`（元）一一对应：
// 1 元 = 100 分，50000 元 = 5_000_000 分。**不沿用** `maxMixAmountCents`（2^53）：
// 那是算术安全线，不是业务上限；用它会让「充 100 万元」通过校验并在网关侧失败。
const (
	MinRechargeAmountCents = 100
	MaxRechargeAmountCents = 5_000_000
)

// ErrRechargeGatewayUnavailable 表示本部署未接入网关预下单能力。
//
// 由 handler 映射成 501：缺的是**能力本身**，不是临时故障，也不是客户端参数错误。
// 与 `adapter.MixGatewayBridge` 在 `Precreator == nil` 时的 fail-closed 一致。
var ErrRechargeGatewayUnavailable = errors.New("billing: 充值网关能力未接入")

// ErrRechargeChannelDisabled 表示请求的渠道不在当前已启用清单内。
//
// 422 而不是 409：契约只声明 409（幂等冲突）与 422，而「渠道没开」是
// 参数取值不被接受，客户端改参数才有意义（旧库抛的是 422 类业务异常）。
var ErrRechargeChannelDisabled = errors.New("billing: 充值渠道未启用")

// InvoiceTypeRecharge 是充值账单的类型（`ck_invoice_type` 的允许值之一）。
//
// 读路径（`db/queries/billing/recharges.sql`）用 `invoice.type = 'recharge'`
// 区分充值与管理端手工入账，因此这个值同时是**写入口径**与**筛选口径**。
const InvoiceTypeRecharge = "recharge"

// RechargePaymentReader 是「按支付单主键读回支付记录」的最小能力面。
//
// 为什么必须读回：`MixGateway.CreatePendingPayment` 只返回
// `(paymentID, payURL, err)`——`payment_no` 由适配器在写库时生成、不回填到
// 域模型（见 `adapter.BillingPaymentRepo.Insert` 的注释）。而契约
// `Recharge.payment_no` 是必填字段且客户端要靠它对账，因此必须按 ID 读回。
type RechargePaymentReader interface {
	// GetByID 不存在返回 (nil, nil)（与 `PaymentRepository` 同契约）。
	GetByID(ctx context.Context, id uint64) (*Payment, error)
}

// RechargeReplay 是幂等重放的首次结果（只带重建响应所需的最小信息）。
//
// 为什么不存整个 `RechargeCreateResult`：`pay_url` 是网关收银台地址，
// 往往带一次性参数或短过期时间，存下来再回放会让客户端拿到一个已失效的链接。
// 重放只回「哪张账单、哪个支付单」，`pay_url` 从当前读回的支付单取（可能为空）。
type RechargeReplay struct {
	InvoiceID uint64
	PaymentID uint64
}

// RechargeIdempotency 是充值幂等能力的依赖倒置契约。
//
// 语义必须与 `finance.OperationService` 一致（实现方直接复用它）：
//
//	| 场景                    | 行为                                    |
//	| ---                     | ---                                     |
//	| 首见                    | token 非 0，replay 为 nil（继续执行）    |
//	| 同键同内容 + 已完成      | replay 非 nil，token 为 0（直接重放）    |
//	| 同键异内容              | 业务错误 409 `FIN_IDEMPOTENCY_CONFLICT`  |
//	| 同键 + 处理中           | 业务错误 409（并发中）                   |
//
// **必须在业务事务之外调用**（DOMAIN-MODEL §2.1.3）：事务内记录会随回滚消失，
// 幂等退化成没有。
type RechargeIdempotency interface {
	Begin(ctx context.Context, key string, payload []byte, userID uint64) (token uint64, replay *RechargeReplay, err error)
	Succeed(ctx context.Context, token uint64, replay *RechargeReplay) error
	Fail(ctx context.Context, token uint64, cause error) error
}

// RechargeInvoiceWriter 是充值账单的写入契约。
//
// 只暴露「插入未付账单」与「作废未付账单」两个动作：充值账单的生命周期由
// 支付回调推进（`paid`），本域不在这里改已付账单。
type RechargeInvoiceWriter interface {
	// InsertUnpaidRecharge 写一张 `type='recharge'`、`status='unpaid'` 的账单。
	InsertUnpaidRecharge(ctx context.Context, inv *Invoice) (uint64, error)
	// CancelUnpaidRecharge 以 CAS 把**未收款**的充值账单推进到 cancelled。
	//
	// 条件必须包含 `paid_cents = 0 AND status = 'unpaid'`：并发下用户可能
	// 已经付掉了这张单，作废它会把一笔真实收款变成孤儿。
	// 返回受影响行数（0 = 状态已变或已有收款）。
	CancelUnpaidRecharge(ctx context.Context, invoiceID uint64, at time.Time) (int64, error)
}

// RechargeCreateRequest 是发起充值的入参（传输层已校验形状）。
type RechargeCreateRequest struct {
	UserID uint64
	// AmountCents 是充值金额（整数分）
	AmountCents int64
	// Channel 是契约 `PaymentGatewayCode` 取值（已归一为小写）
	Channel string
	// ReturnURL 是支付完成后的跳回地址（可空）。
	//
	// 当前**接受但不透传**：`MixGateway.CreatePendingPayment` 的签名不携带
	// 跳回地址（见 `mixpay_http.go` 对同一限制的处理）。接受它是为了不把
	// 「契约里合法的字段」变成 422——丢掉它只是少一次跳转，不影响资金。
	ReturnURL string
	// IdempotencyKey 必填（传输层已校验格式）
	IdempotencyKey string
	// PaymentType 是网关内部的渠道参数（易支付的 `alipay` / `wxpay`）。
	//
	// 为空表示该网关没有更细的渠道维度。易支付用 `yipay:wxpay` 表达
	// 「经易支付走微信」，因此必须有这一维，否则无法区分同插件的两个渠道。
	PaymentType string
}

// RechargeCreateResult 是发起充值的结果。
type RechargeCreateResult struct {
	// PaymentID 是 `billing_payments.id`
	PaymentID uint64
	// PaymentNo 是支付单号（客户端按它对账）
	PaymentNo string
	// InvoiceID 是本次预建的充值账单 ID
	InvoiceID uint64
	// AmountCents 是充值金额（整数分）
	AmountCents int64
	// Channel 是契约渠道值
	Channel string
	// PayURL 是网关返回的支付链接（可能为空：扫码类通道由前端生成二维码）
	PayURL string
	// CreatedAt 是支付单创建时间（响应 `created_at`）
	CreatedAt time.Time
	// UserID 是发起充值的用户（签发轮询凭证时绑定归属）。
	UserID uint64
	// PaymentType 是网关内部的渠道参数（易支付的 `alipay` / `wxpay`）。
	//
	// 为空表示该网关没有更细的渠道维度（直连支付宝/微信）。
	PaymentType string
}

// RechargeCreateService 是客户端发起充值的用例。
//
// 顺序契约：
//  1. 校验金额与渠道（便宜、无副作用，放在最前）；
//  2. 预建 `type='recharge'` 未付账单；
//  3. 调 `MixGateway.CreatePendingPayment`（落支付单 + 网关预下单）；
//  4. 第 3 步失败则作废第 2 步的账单，再把原始错误上抛。
//
// **为什么要作废账单**：`CreatePendingPayment` 的实现已经保证「失败不留可支付的
// 网关单」，但它无法回滚本服务预建的账单。留着会得到一张永远未付的充值账单，
// 污染账单列表与「待支付金额」统计。
//
// **为什么第 2、3 步不同事务**：第三方预下单不可回滚。放进同一事务会出现
// 「网关已建单、本地回滚」的对账黑洞——与 `MixPaymentService` 的两段式同一裁决
// （FIN-TX-2）。
type RechargeCreateService struct {
	invoices RechargeInvoiceWriter
	placer   MixGateway
	payments RechargePaymentReader
	guard    RechargeIdempotency
	now      func() time.Time
}

// NewRechargeCreateService 构造。
//
// placer 可为 nil：此时 `Create` 返回 `ErrRechargeGatewayUnavailable`（→ 501）。
//
// 为什么允许 nil 而不是拒绝构造：装配层可能先把路由与账单写入接通、网关留到
// 后面接（`Precreator` 仍为 nil）。这种情况下**能建账单但建不了支付单**，
// 结果是孤儿账单——所以 `Create` 在**写任何东西之前**就返回 501，
// 而不是建完账单再失败。路由注册与能力判定因此可以分离：
// 「装配漏了」由 `registerLeftovers` 报 503，「网关还没接」由本方法报 501。
//
// payments 同样必填：没有它就拿不到 `payment_no`，响应无法满足契约的必填字段
// （伪造一个号会让客户端拿去对账时查不到）。
//
// guard 必填：契约声明了 409，且这是资金类写操作。没有幂等，同键重试会建出
// 两张充值单与两张网关待支付单。
func NewRechargeCreateService(
	invoices RechargeInvoiceWriter,
	placer MixGateway,
	payments RechargePaymentReader,
	guard RechargeIdempotency,
) (*RechargeCreateService, error) {
	if invoices == nil {
		return nil, errors.New("billing: RechargeInvoiceWriter 不能为 nil（充值必须先建账单）")
	}
	if payments == nil {
		return nil, errors.New("billing: RechargePaymentReader 不能为 nil（响应需要真实 payment_no）")
	}
	if guard == nil {
		return nil, errors.New("billing: RechargeIdempotency 不能为 nil（资金写操作必须幂等）")
	}
	return &RechargeCreateService{invoices: invoices, placer: placer, payments: payments, guard: guard, now: time.Now}, nil
}

// Create 发起一次充值。
func (s *RechargeCreateService) Create(ctx context.Context, req *RechargeCreateRequest) (*RechargeCreateResult, error) {
	if req == nil {
		return nil, errors.New("billing: 充值请求不能为 nil")
	}
	if err := validateUserID(req.UserID); err != nil {
		return nil, err
	}
	if err := validateRechargeAmount(req.AmountCents); err != nil {
		return nil, err
	}
	channel := strings.ToLower(strings.TrimSpace(req.Channel))
	if !isSpecGatewayCode(channel) {
		return nil, invalidEnum("channel", req.Channel)
	}
	// 本域只支持 `IsRealGateway()` 的通道（当前 alipay/wechat）。其余三个
	// （yipay/stripe/alipay_f2f）在契约枚举内，但 `billing_payments` 的
	// C-BIL-003 只接受真实第三方流入，且没有任何网关适配器注册它们。
	if !PaymentChannel(channel).IsRealGateway() {
		return nil, errs.Newf(errs.CodeBILPaymentGatewayDisabled,
			"通道 %s 尚未接入（当前仅支持 %s/%s）",
			channel, ChannelAlipay, ChannelWechat).WithCause(ErrRechargeChannelDisabled)
	}
	key := strings.TrimSpace(req.IdempotencyKey)
	if key == "" {
		return nil, errs.New(errs.CodePLTIdempotencyKeyInvalid, "充值必须提供 Idempotency-Key")
	}
	if len(key) > maxIdempotencyKeyLen {
		return nil, errs.Newf(errs.CodePLTIdempotencyKeyInvalid,
			"幂等键超过 %d 字符", maxIdempotencyKeyLen)
	}
	// 能力检查必须**先于**任何写动作与幂等占用：
	//   - 先写会留下孤儿账单；
	//   - 先占幂等键会把一个「能力缺失」的错误记成一次业务失败，
	//     网关接好后同键仍可重试（Fail 允许重试），语义上没错但没必要。
	if s.placer == nil {
		return nil, fmt.Errorf(
			"billing: 充值网关能力未接入（MixGateway 为 nil，需装配真实网关 Precreator）: %w",
			ErrRechargeGatewayUnavailable)
	}

	// 幂等：同键同内容重放首次结果，同键异内容 409。
	//
	// 占用必须在建账单**之前**：否则并发的同键请求会各自建一张充值账单，
	// 各自预下单——用户拿到两张可支付单，而回调只能核销其中一张。
	payload, perr := rechargeFingerprint(req)
	if perr != nil {
		return nil, perr
	}
	token, replay, ierr := s.guard.Begin(ctx, key, payload, req.UserID)
	if ierr != nil {
		return nil, ierr
	}
	if replay != nil {
		return s.replayResult(ctx, replay)
	}

	res, cerr := s.createOnce(ctx, req, channel, key)
	if cerr != nil {
		// 失败必须落幂等终态，否则同键会永久卡在 processing——连合法重试都进不来。
		if ferr := s.abandon(token, cerr); ferr != nil {
			return nil, fmt.Errorf("billing: 充值失败且幂等记录未收敛，同键重试会被拒: %w",
				errors.Join(cerr, ferr))
		}
		return nil, cerr
	}
	if serr := s.guard.Succeed(ctx, token, &RechargeReplay{
		InvoiceID: res.InvoiceID, PaymentID: res.PaymentID,
	}); serr != nil {
		// 账单与支付单已成立：不能回滚。幂等记录未收敛意味着同键重放会 409，
		// 用户需换键重试——这比「重复建单」安全，但必须让上层看到。
		return nil, fmt.Errorf(
			"billing: 充值单已创建（payment=%d）但幂等记录未置成功，同键重试会被拒（需换键）: %w",
			res.PaymentID, serr)
	}
	return res, nil
}

// createOnce 执行一次真正的充值创建（已通过幂等占用）。
func (s *RechargeCreateService) createOnce(
	ctx context.Context,
	req *RechargeCreateRequest,
	channel, key string,
) (*RechargeCreateResult, error) {
	now := s.now().UTC()
	invoice := &Invoice{
		InvoiceNo:           newInvoiceNo(now, req.UserID),
		UserID:              req.UserID,
		Type:                InvoiceTypeRecharge,
		Status:              InvoiceUnpaid,
		Currency:            CurrencyCNY,
		Quantity:            1,
		AmountCents:         req.AmountCents,
		PayableCents:        req.AmountCents,
		RequiresRefundState: RefundStateNone,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	invoiceID, err := s.invoices.InsertUnpaidRecharge(ctx, invoice)
	if err != nil {
		return nil, fmt.Errorf("billing: 创建充值账单失败: %w", err)
	}
	if invoiceID == 0 {
		return nil, errs.New(errs.CodePLTInternal, "创建充值账单未返回主键（实现违约）")
	}

	// 预下单。`Payment` 必须带 InvoiceID：网关侧（`PaymentService.CreatePayment`）
	// 用它做归属/状态/尚欠金额的锁内校验，缺了会被直接拒绝。
	payment := &Payment{
		InvoiceID:   invoiceID,
		UserID:      req.UserID,
		Channel:     PaymentChannel(channel),
		Status:      PaymentPending,
		AmountCents: req.AmountCents,
		Currency:    CurrencyCNY,
		GatewayKey:  channel,
		// 支付方式（易支付的 alipay/wxpay）必须随支付单下传：
		// 只用 Channel 无法区分「经易支付走微信」，客户端选微信会拿到支付宝单。
		PaymentType: strings.TrimSpace(req.PaymentType),
	}
	paymentID, payURL, gerr := s.placer.CreatePendingPayment(ctx, payment, key)
	if gerr != nil {
		// 作废预建账单。作废失败不能吞：留着一张未付充值账单会让「待支付」
		// 统计长期虚高，必须让上层看到。
		if cerr := s.voidInvoice(ctx, invoiceID); cerr != nil {
			return nil, fmt.Errorf(
				"billing: 充值预下单失败且账单 %d 作废失败（需人工核对）: %w",
				invoiceID, errors.Join(gerr, cerr))
		}
		return nil, fmt.Errorf("billing: 充值预下单失败（账单 %d 已作废）: %w", invoiceID, gerr)
	}
	if paymentID == 0 {
		// 实现违约：没有支付单号就无法对账。按失败处理并作废账单，
		// 绝不返回一个「成功但查不到」的结果（与 MixPaymentService 同口径）。
		verr := errors.New("网关未返回支付单号（实现违约，支付单不可对账）")
		if cerr := s.voidInvoice(ctx, invoiceID); cerr != nil {
			return nil, fmt.Errorf(
				"billing: 充值未返回支付单号且账单 %d 作废失败（需人工核对）: %w",
				invoiceID, errors.Join(verr, cerr))
		}
		return nil, fmt.Errorf("billing: 充值未返回支付单号（账单 %d 已作废）: %w", invoiceID, verr)
	}

	created, nerr := s.lookupPaymentNo(ctx, paymentID, invoiceID)
	if nerr != nil {
		// 支付单已建、账单已挂：这是「成功了但拿不到单号」。
		// 不回滚（回滚会让已建的可支付网关单失去本地凭证），把错误上抛让上层告警。
		return nil, nerr
	}

	return &RechargeCreateResult{
		PaymentID:   paymentID,
		PaymentNo:   created,
		InvoiceID:   invoiceID,
		AmountCents: req.AmountCents,
		Channel:     channel,
		PayURL:      payURL,
		CreatedAt:   now,
		UserID:      req.UserID,
		PaymentType: req.PaymentType,
	}, nil
}

// replayResult 读回首次创建的支付单，构造重放结果。
//
// **不落 `pay_url`**：收银台地址往往带一次性参数或短过期时间，重放旧值会让客户端
// 跳到一个已失效的页面。重放只回「哪张账单、哪个支付单」，链接留空由客户端
// 按 `payment_no` 重新拉取（或直接展示「该充值单已创建」）。
func (s *RechargeCreateService) replayResult(ctx context.Context, replay *RechargeReplay) (*RechargeCreateResult, error) {
	if replay == nil || replay.PaymentID == 0 || replay.InvoiceID == 0 {
		return nil, errs.New(errs.CodePLTInternal,
			"充值幂等记录缺少账单/支付单 ID（实现缺陷，需人工核对）")
	}
	p, err := s.payments.GetByID(ctx, replay.PaymentID)
	if err != nil {
		return nil, fmt.Errorf("billing: 幂等重放读取支付单 %d 失败: %w", replay.PaymentID, err)
	}
	if p == nil {
		return nil, errs.Newf(errs.CodePLTInternal,
			"幂等重放找不到首次创建的支付单 %d（幂等记录与支付单不一致，需人工核对）",
			replay.PaymentID)
	}
	if p.InvoiceID != replay.InvoiceID {
		return nil, errs.Newf(errs.CodePLTInternal,
			"幂等重放的支付单 %d 挂在账单 %d 上，与记录中的账单 %d 不一致（需人工核对）",
			replay.PaymentID, p.InvoiceID, replay.InvoiceID)
	}
	if strings.TrimSpace(p.PaymentNo) == "" {
		return nil, errs.Newf(errs.CodePLTInternal,
			"幂等重放的支付单 %d 缺少 payment_no（实现违约）", replay.PaymentID)
	}
	return &RechargeCreateResult{
		PaymentID:   p.ID,
		PaymentNo:   p.PaymentNo,
		InvoiceID:   p.InvoiceID,
		AmountCents: p.AmountCents,
		Channel:     string(p.Channel),
		PayURL:      p.PayURL,
		CreatedAt:   p.CreatedAt,
	}, nil
}

// abandon 把已占用的幂等键标记为失败（允许同键重试）。
//
// 用 `WithoutCancel` 的原因与 `voidInvoice` 相同：请求可能已超时取消，但幂等
// 记录不收敛会让这个键永久卡住。
func (s *RechargeCreateService) abandon(token uint64, cause error) error {
	if token == 0 {
		return nil
	}
	if err := s.guard.Fail(context.WithoutCancel(context.Background()), token, cause); err != nil {
		return fmt.Errorf("billing: 释放充值幂等键失败（同键重试会被拒，需换键）: %w", err)
	}
	return nil
}

// rechargeFingerprint 生成幂等比对用的规范化请求摘要。
//
// 只包含**影响资金事实与收款渠道**的字段：改 `return_url` 不应让同键请求变成
// 409（跳转地址是展示细节），但改金额或渠道必须冲突——否则同一张充值单会被
// 用来收另一笔钱。
func rechargeFingerprint(req *RechargeCreateRequest) ([]byte, error) {
	buf, err := json.Marshal(struct {
		UserID      uint64 `json:"user_id"`
		AmountCents int64  `json:"amount_cents"`
		Channel     string `json:"channel"`
	}{
		UserID:      req.UserID,
		AmountCents: req.AmountCents,
		Channel:     strings.ToLower(strings.TrimSpace(req.Channel)),
	})
	if err != nil {
		return nil, fmt.Errorf("billing: 序列化充值幂等摘要失败: %w", err)
	}
	return buf, nil
}

// lookupPaymentNo 按支付单主键读回并核对 `payment_no`。
//
// 核对三件事，任一不满足都返回实现违约错误（而不是编一个号）：
//   - 读回来的行确实存在（适配器契约：不存在返回 (nil, nil)）；
//   - 它挂在**本次**的账单上（串单防护）；
//   - `payment_no` 非空（契约必填，客户端要拿它对账）。
func (s *RechargeCreateService) lookupPaymentNo(ctx context.Context, paymentID, invoiceID uint64) (string, error) {
	p, err := s.payments.GetByID(ctx, paymentID)
	if err != nil {
		return "", fmt.Errorf("billing: 读回支付单 %d 失败（支付单已建，需按 ID 核对）: %w", paymentID, err)
	}
	if p == nil {
		return "", errs.Newf(errs.CodePLTInternal,
			"支付单 %d 已创建但读不回来（实现违约，无法返回 payment_no）", paymentID)
	}
	if p.InvoiceID != invoiceID {
		return "", errs.Newf(errs.CodePLTInternal,
			"支付单 %d 挂在账单 %d 上，与本次充值账单 %d 不一致（实现违约）",
			paymentID, p.InvoiceID, invoiceID)
	}
	if strings.TrimSpace(p.PaymentNo) == "" {
		return "", errs.Newf(errs.CodePLTInternal,
			"支付单 %d 缺少 payment_no（实现违约，客户端无法对账）", paymentID)
	}
	return p.PaymentNo, nil
}

// voidInvoice 作废预建的充值账单（未收款才允许）。
func (s *RechargeCreateService) voidInvoice(ctx context.Context, invoiceID uint64) error {
	// 用 WithoutCancel：请求可能已因超时取消，但作废是补偿动作，必须在
	// 未被取消的上下文里完成，否则会留下一张无主的未付账单。
	if _, err := s.invoices.CancelUnpaidRecharge(context.WithoutCancel(ctx), invoiceID, s.now().UTC()); err != nil {
		return fmt.Errorf("billing: 作废充值账单 %d 失败: %w", invoiceID, err)
	}
	return nil
}

// ListEnabledChannels 返回当前已启用、且本域**真正支持**的充值渠道。
//
// 与 `RechargeChannelService.List` 的区别只在最后一步过滤：这里还要过
// `IsRealGateway()`。渠道列表可以展示「装了但本域不支持」的插件（那是配置
// 事实），但发起充值必须与之一致——否则用户会从列表里选到一个 created 就失败的渠道。
func (s *RechargeChannelService) EnabledChannels(ctx context.Context) ([]RechargeChannel, error) {
	all, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]RechargeChannel, 0, len(all))
	for _, ch := range all {
		if !PaymentChannel(ch.Code).IsRealGateway() {
			continue
		}
		out = append(out, ch)
	}
	return out, nil
}

// validateRechargeAmount 校验充值金额上下界。
func validateRechargeAmount(amountCents int64) error {
	if amountCents < MinRechargeAmountCents {
		return errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
			"充值金额 %d 分低于下限 %d 分（1 元）", amountCents, MinRechargeAmountCents).
			WithFields(errs.FieldError{Field: "amount_cents",
				Message: fmt.Sprintf("不得低于 %d", MinRechargeAmountCents)})
	}
	if amountCents > MaxRechargeAmountCents {
		return errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
			"充值金额 %d 分超过上限 %d 分（50000 元）", amountCents, MaxRechargeAmountCents).
			WithFields(errs.FieldError{Field: "amount_cents",
				Message: fmt.Sprintf("不得超过 %d", MaxRechargeAmountCents)})
	}
	return nil
}
