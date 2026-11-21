package billing

// 充值域（`recharges`）的领域层：管理端充值记录、客户端充值状态、可用充值渠道。
//
// # 本文件覆盖的 operationId（`docs/pending-by-domain.json` 的 recharges 分组）
//
//	GET  /admin/recharges                       adminListRecharges
//	GET  /client/recharges/channels             clientListRechargeChannels
//	GET  /client/recharges/{payment_no}         clientGetRecharge
//
// `clientCreateRecharge`（POST /client/recharges）**不在本批次**：
// 它依赖三项尚未具备的能力——网关预下单/查询实现（`PaymentGatewayQuerier`
// 在生产装配中没有任何实现）、回调验签器（当前是显式拒绝桩
// `adapter.UnconfiguredCallbackVerifier`）、以及到账链路（加余额 + RECHARGE 台账 +
// `billing_recharge_records` 四件套）。挂一个「一定能创建但永远不到账」的
// 端点比不挂更糟：用户会真的付款。因此该端点保持 `x-implemented: false`，
// 由装配层的 `registerLeftovers` 兜底成 503。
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
		if _, dup := seen[code]; dup {
			continue
		}
		seen[code] = struct{}{}
		name := strings.TrimSpace(ch.Name)
		if name == "" {
			name = RechargeChannelLabel(code)
		}
		out = append(out, RechargeChannel{Code: code, Name: name, Enabled: ch.Enabled})
	}
	return out, nil
}

// normalizeRechargeChannelCode 归一插件标识。
//
// 只处理旧库 `PaymentGatewayCode::normalize` 里明确存在的两个历史别名
// （`ali_pay` → `alipay`、`yi_pay` → `yipay`）与小写化；
// **不臆造新映射**。`alipay_f2f` 在契约里有独立取值，保持原样。
func normalizeRechargeChannelCode(code string) string {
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
