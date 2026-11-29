package sms

// 本文件是 sms 域**管理端只读**的第一批：10 个端点。
//
// # 对应端点（api/openapi.yaml）
//
//	GET  /api/v1/admin/sms/accounts                         adminListSmsAccounts
//	GET  /api/v1/admin/sms/accounts/{user_id}               adminGetSmsAccount
//	GET  /api/v1/admin/sms/templates                        adminListSmsTemplates
//	GET  /api/v1/admin/sms/monitor/overview                 adminGetSmsMonitorOverview
//	GET  /api/v1/admin/sms/monitor/events                   adminListSmsMonitorEvents
//	GET  /api/v1/admin/sms/channels                         adminListSmsChannels
//	GET  /api/v1/admin/sms/channels/{id}                    adminGetSmsChannel
//	GET  /api/v1/admin/sms/channel_routes                   adminListSmsChannelRoutes
//	POST /api/v1/admin/sms/channel_routes/resolve_preview   adminPreviewSmsChannelResolution
//	GET  /api/v1/admin/sms/pricing                          adminGetSmsPricing
//
// 写路径（PATCH 账户、发放资源包、审核签名/模板、增删改通道与路由、
// PUT 定价）不在本批；`MountAdmin` 也不注册它们，运行期 404 而非 500。
//
// # 为什么独立 Handler / 独立 Service
//
// 管理端的依赖与会员端完全不同：它要跨租户读账户、要读通道与路由、
// 要读平台设置。塞进 `Handler`（账户与签名）会让「只想看通道列表」的装配
// 也必须构造会员端的余额读取器。独立后装配层按端点分组注入（同
// `ReadHandler` / `PackageHandler` 的先例）。
//
// # 身份边界
//
// 管理端身份**只**来自 claims：缺失 401、令牌端不是 admin 403（见
// `requireAdmin`，与 `api.go` 共用同一实现）。管理端可以跨租户读，
// 因此**没有**「越权 404」这一档；但「资源不存在」仍是 404，
// 且不能与「服务端故障」混同（后者必须 5xx）。
//
// # 两套量纲（本文件头号约束）
//
// `total` / `success` / `failed` / `blocked` / `billable_count` /
// `available_messages` / `package_messages` / `used_messages_this_month`
// 全是**条数**；`price_per_message_cents` / `balance_cents` / `charge_cents` /
// `default_price_cents` 是**金额（分）**。两者只在
// `paygAvailableMessages` 里相遇，且只做除法（余额 ÷ 单价 = 条数）。
// 任何把摘要里的条数与金额相加的代码都是错的。
//
// # 凭据与 PII（硬约束）
//
//   - `sms_channels` 的凭据在 `platform_secrets`，本文件只输出
//     `secrets_configured` 布尔值，**从不**读 `ciphertext` / `key_id`；
//   - `sms_accounts.notify_email` 是 PII，不进模型也不进响应；
//   - 会员摘要只带 `phone_masked`（`UserBrief` 已是这个形状，DTO 层再过一次
//     `MaskPhone`）；
//   - 监控事件的 detail 只含规则与计数，不含号码。
//
// # spec 与数据库的口径差异（显式记录）
//
//  1. `SmsAccount.billing_status` 按**领域真源**输出 `ok / insufficient`
//     （与 `newAccountDTO` 同一口径；契约的 `active/suspended/observation`
//     是历史遗留，见 `AccountOverview` 的 TODO(contract)）。
//  2. `SmsChannel.driver` ← `provider_key`；`enabled` ← `status`。
//     SQL 里不改名（迁移 000042 的「可等价推导不加列」判定）。
//  3. `SmsChannelRoute.scope` ← `user_id IS NULL`；`enabled` ← `status`。
//  4. `SmsChannelResolution` 的 `matched_level` 取四级：
//     `tenant_explicit`（租户账户绑定了 preferred_channel 并命中）、
//     `tenant_route`、`global_route`、`none`（解析链硬失败）。
//     **本批没有 preferred_channel 列**（`sms_accounts` 无该列，契约的
//     `preferred_channel_id` 无处落库），因此 `tenant_explicit` 恒不产生；
//     已在 coordinatorTodo 登记。
//  5. `SmsPricing.rules[].category` 无从取值（定价表没有类目维度）：
//     `rules` 返回空数组 + coordinatorTodo，**不**把阶梯价硬塞进类目枚举。
//  6. `SmsMonitorEvent.kind` 缺省时**跨来源合并**（四类按时间倒序），
//     由单条 `UNION ALL` + 每分支的可选谓词实现（见
//     `db/queries/sms/admin_read.sql` §4 与 `monitorEventsSQL`）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ─────────────────────────────────────────────────────────────
// 领域错误
// ─────────────────────────────────────────────────────────────

// ErrAdminAccountNotFound 表示该租户没有短信账户（未开通）。
//
// 与会员端的 `ErrAccountNotFound` 是**同一业务事实**，但两者刻意不共用：
// 会员端要把「未开通」解释成「请先购买资源包」，管理端要说「该租户尚未开通
// 短信账户」——两种话术服务两类读者。共用哨兵会让 handler 无法区分语境。
var ErrAdminAccountNotFound = errors.New("sms: 该租户尚未开通短信账户")

// ErrAdminChannelNotFound 表示通道不存在。
//
// 管理端没有「越权」概念（可跨租户），所以这只是单纯的「不存在」；
// 仍与仓储故障严格区分：前者 404，后者 5xx。
var ErrAdminChannelNotFound = errors.New("sms: 通道不存在")

// ─────────────────────────────────────────────────────────────
// 管理端账户（列表 / 详情）
// ─────────────────────────────────────────────────────────────

// AdminAccountRecord 是管理端账户行：账户本身 + 四个读时聚合读数。
//
// 聚合读数在**一条 SQL** 里随账户行一起算出（相关子查询），避免
// 「本页 100 行 × 4 次往返」的 N+1。四个读数的口径与会员端
// `AccountService.Overview` **逐条一致**：
//
//	PackageMessages       资源包可用余量（条）
//	UsedMessages         本月按量扣费条数（条）
//	PricePerMessageCents  对 1 条生效的单价（分/条，租户专属 > 全局阶梯 > 0）
//	BalanceCents         现金余额（分）
//
// 金额与条数分字段承载、不预计算：`AvailableMessages` 由服务层用
// `paygAvailableMessages` 现算，保证与会员端同一份判据。
type AdminAccountRecord struct {
	Account Account
	// PackageMessages 资源包可用条数。
	PackageMessages int64
	// UsedMessages 本月按量扣费条数。
	UsedMessages int64
	// PricePerMessageCents 单价（分/条）；0 = 未配置。
	PricePerMessageCents int64
	// BalanceCents 现金余额（分）。
	BalanceCents int64
}

// AdminAccountSummary 是管理端账户视图（列表与详情共用）。
//
// 刻意**不含** `notify_email`（PII）、`pricing_rule_id`、`allow_*` 开关：
// 契约 `AdminSmsAccount` = `SmsAccount` + `user` + `preferred_channel_id`，
// 后两者有明确形状；多带一列就多一份泄露面。
type AdminAccountSummary struct {
	UserID uint64
	// PaygEnabled 是否开通按量计费。
	PaygEnabled           bool
	BillingStatus         BillingStatus
	ObservationEndsAt     *time.Time
	AvailableMessages     int64
	PackageMessages       int64
	UsedMessagesThisMonth int64
	PricePerMessageCents  int64
	BalanceCents          int64
	CreatedAt             *time.Time
	// User 会员摘要；nil 表示会员行不存在（历史脏数据），展示层不渲染该列。
	User *UserBrief
}

// AdminAccountQuery 是账户列表的过滤条件。
//
// `Enabled` 是**可空**三态：nil = 不过滤；非 nil 时按 `Account.Status`
// 判定（契约参数名是 `enabled`，语义是「账户是否启用」，不是
// `billing_status`——后者是计费状态，两回事）。
type AdminAccountQuery struct {
	Enabled *bool
	// Keyword 匹配会员登录账号 / 昵称 / user_id（与旧库 keyword 口径一致）。
	Keyword string
	Limit   int
	Offset  int
	// Now 由服务层从注入的时钟取（**不允许适配器自己调 time.Now**）：
	// 「本月用量」的月初边界与资源包过半判据都依赖它，测试要能钉死。
	Now time.Time
}

// AdminAccountRepository 是管理端账户只读契约。
type AdminAccountRepository interface {
	// ListAdminAccounts 分页列出账户（跨租户），并附四个聚合读数。
	ListAdminAccounts(ctx context.Context, q AdminAccountQuery) ([]AdminAccountRecord, int64, error)
	// GetAdminAccount 按租户读账户；无行返回 `ErrAdminAccountNotFound`。
	// now 的口径与 ListAdminAccounts 的 `AdminAccountQuery.Now` 相同。
	GetAdminAccount(ctx context.Context, userID uint64, now time.Time) (*AdminAccountRecord, error)
}

// ─────────────────────────────────────────────────────────────
// 管理端模板
// ─────────────────────────────────────────────────────────────

// AdminTemplateRecord 是管理端模板行（含绑定的签名名与归属租户）。
//
// 与会员端 `TemplateRecord` 的差异：管理端要跨租户、要按 `is_platform`
// 过滤、要显示签名名。刻意**不复用**会员端的仓储方法——会员端的 WHERE
// 强制 `user_id = ? AND is_platform = 0`，管理端恰恰要看全部。
type AdminTemplateRecord struct {
	ID            uint64
	UserID        uint64
	IsPlatform    bool
	Name          string
	Content       string
	Scene         string
	Variables     []string
	RejectReason  string
	Status        string
	SignatureID   *uint64
	SignatureName string
	CreatedAt     *time.Time
}

// AdminTemplateQuery 是模板审核列表的过滤条件。
//
// `Status` 是 **DB 词表**（服务层完成 spec → DB 映射，同 `templateStatusFilter`）；
// `IsPlatform` 为 nil 表示不过滤。
type AdminTemplateQuery struct {
	Status     string
	IsPlatform *bool
	Limit      int
	Offset     int
}

// AdminTemplateRepository 是管理端模板只读契约。
type AdminTemplateRepository interface {
	ListAdminTemplates(ctx context.Context, q AdminTemplateQuery) ([]AdminTemplateRecord, int64, error)
	// GetForAdminTemplate 按 ID 读任意租户的模板（管理端详情）。
	// 不存在返回 `ErrTemplateNotFound`。
	GetForAdminTemplate(ctx context.Context, id uint64) (*AdminTemplateRecord, error)
}

// ─────────────────────────────────────────────────────────────
// 管理端监控
// ─────────────────────────────────────────────────────────────

// MonitorOverview 是全局发送监控的汇总（`SmsMonitorOverview`）。
//
// **前五个字段是条数，`ChargeCents` 是金额（分）**：两套量纲分字段承载，
// 不存在任何聚合值把两者混在一起。
type MonitorOverview struct {
	Total         int64
	Success       int64
	Failed        int64
	Blocked       int64
	BillableCount int64
	// ChargeCents 区间内实际从余额扣除的金额（分）。
	ChargeCents int64
	ByChannel   []MonitorChannelStat
}

// MonitorChannelStat 是按通道分组的条数。
//
// `ChannelID` 为 nil 表示历史批次没有通道快照（「渠道默认」）。
type MonitorChannelStat struct {
	ChannelID   *uint64
	ChannelName string
	Total       int64
	Failed      int64
}

// MonitorEventKind 是异常事件的来源类型（契约闭集）。
type MonitorEventKind string

const (
	// MonitorEventGuard 防刷命中。
	MonitorEventGuard MonitorEventKind = "guard"
	// MonitorEventAnomaly 智能检查触发（不含额度耗尽）。
	MonitorEventAnomaly MonitorEventKind = "anomaly"
	// MonitorEventQuotaExhausted 额度耗尽类异常。
	MonitorEventQuotaExhausted MonitorEventKind = "quota_exhausted"
	// MonitorEventUpstreamBlocked 整批被上游拦截。
	MonitorEventUpstreamBlocked MonitorEventKind = "upstream_blocked"
)

// Valid 报告 kind 是否在契约闭集内。
func (k MonitorEventKind) Valid() bool {
	switch k {
	case MonitorEventGuard, MonitorEventAnomaly,
		MonitorEventQuotaExhausted, MonitorEventUpstreamBlocked:
		return true
	default:
		return false
	}
}

// MonitorEvent 是一条异常事件（`SmsMonitorEvent`）。
//
// `ID` 带来源前缀（`guard:12`）：两张来源表各自自增，裸 id 跨来源会撞车，
// 前端把它当 key 时会渲染出重复行。
type MonitorEvent struct {
	ID        string
	Kind      MonitorEventKind
	UserID    *uint64
	ChannelID *uint64
	Detail    *string
	CreatedAt time.Time
}

// MonitorRepository 是监控只读契约。
type MonitorRepository interface {
	// Overview 汇总 [from, to] 的发送量与金额。
	Overview(ctx context.Context, from, to time.Time) (*MonitorOverview, error)
	// Events 按 kind 分页列出事件。kind 由调用方归一（闭集内），
	// 空串表示跨来源合并（适配器据此放开全部分支）。
	Events(ctx context.Context, kind MonitorEventKind, limit, offset int) ([]MonitorEvent, int64, error)
	// Trends 按天聚合 [from, to] 的发送量与成功率。
	//
	// 只返回**有数据**的日期；补齐空日期由 handler 完成——SQL 里造日期序列
	// 需要递归 CTE，代价与可读性都不划算。
	Trends(ctx context.Context, from, to time.Time) ([]MonitorTrendPoint, error)
	// Messages 跨租户分页列出消息批次（管理端监控用，可按租户与状态过滤）。
	Messages(ctx context.Context, f MonitorMessageFilter, limit, offset int) ([]MonitorMessage, int64, error)
}

// MonitorTrendPoint 是单日聚合点。
type MonitorTrendPoint struct {
	// Bucket 是日期（YYYY-MM-DD，按服务端时区切分）。
	Bucket  string
	Sent    int64
	Success int64
	Failed  int64
	Blocked int64
}

// MonitorMessageFilter 是管理端消息列表的过滤条件。
type MonitorMessageFilter struct {
	// UserID 为 0 表示不限租户。
	UserID uint64
	// Status 空串表示不限状态。
	Status string
}

// MonitorMessage 是管理端视角的单条消息批次。
type MonitorMessage struct {
	MessageID      string
	UserID         uint64
	Source         string
	SignatureName  string
	ChannelName    string
	ContentPreview string
	TotalCount     int64
	SuccessCount   int64
	FailedCount    int64
	BlockedCount   int64
	BillableCount  int64
	CostCents      int64
	Status         string
	ErrorCode      int64
	ErrorMessage   string
	CreatedAt      time.Time
}

// ─────────────────────────────────────────────────────────────
// 管理端通道与路由
// ─────────────────────────────────────────────────────────────

// Channel 是发信通道（`SmsChannel` 的领域视图）。
//
// 凭据**不在模型里**：`SecretsConfigured` 只表示「platform_secrets 有
// credentials 行」。模型刻意不承载密文、指纹或任何可用于反推凭据的字段。
type Channel struct {
	ID   uint64
	Code string
	Name string
	// Driver 上游驱动标识（库列 provider_key）。
	Driver string
	// Enabled 由库列 status 推导。
	Enabled bool
	// Priority 数值越小优先级越高。
	Priority uint16
	// SecretsConfigured 是否已配置凭据。
	SecretsConfigured bool
	// Endpoint 上游网关地址；nil = 未配置。
	Endpoint  *string
	UpdatedAt *time.Time
}

// ChannelQuery 是通道列表的过滤条件。
type ChannelQuery struct {
	// Enabled 三态：nil = 不过滤。
	Enabled *bool
	// Driver 空串 = 不过滤（精确匹配 provider_key）。
	Driver string
}

// ChannelRepository 是通道只读契约。
type ChannelRepository interface {
	ListChannels(ctx context.Context, q ChannelQuery) ([]Channel, error)
	// GetChannel 无行返回 `ErrAdminChannelNotFound`。
	GetChannel(ctx context.Context, id uint64) (*Channel, error)
}

// ChannelRoute 是一条通道路由（`SmsChannelRoute` 的领域视图）。
//
// `UserID` 为 nil 表示全局规则（契约的 `scope=global`）。
type ChannelRoute struct {
	ID        uint64
	UserID    *uint64
	ChannelID uint64
	Priority  uint16
	// SignatureID / TemplateID / Category 是 000042 新增的匹配维度；
	// nil = 不限。三者与下面的历史 MatchType/MatchValue 是**并存**的两套维度。
	SignatureID *uint64
	TemplateID  *uint64
	Category    *string
	// MatchType 历史匹配方式：all / phone_prefix / signature。
	MatchType string
	// MatchValue 历史匹配值（前缀或签名归一化名）。
	MatchValue  string
	Enabled     bool
	ChannelName string
	CreatedAt   *time.Time
}

// Scope 返回路由的作用域（`tenant` / `global`）。
func (r *ChannelRoute) Scope() string {
	if r.UserID == nil {
		return "global"
	}
	return "tenant"
}

// ChannelRouteQuery 是路由列表的过滤条件（全部为「零值 = 不过滤」）。
type ChannelRouteQuery struct {
	// Scope "" / "tenant" / "global"。
	Scope     string
	UserID    uint64
	ChannelID uint64
}

// ResolutionLevel 是解析链命中的规则层级（契约闭集）。
type ResolutionLevel string

const (
	// ResolutionTenantExplicit 租户显式选择的通道。
	//
	// **本批恒不产生**：`sms_accounts` 没有 preferred_channel 列，
	// 契约的 `preferred_channel_id` 无处落库（见 coordinatorTodo）。
	// 保留常量是为了让 DTO 的枚举与本文件的语义映射完整。
	ResolutionTenantExplicit ResolutionLevel = "tenant_explicit"
	// ResolutionTenantRoute 租户路由。
	ResolutionTenantRoute ResolutionLevel = "tenant_route"
	// ResolutionGlobalRoute 全局路由。
	ResolutionGlobalRoute ResolutionLevel = "global_route"
	// ResolutionNone 解析链硬失败（没有命中任何规则）。
	ResolutionNone ResolutionLevel = "none"
)

// ChannelResolution 是解析预览的结果（`SmsChannelResolution`）。
type ChannelResolution struct {
	Resolved       bool
	ChannelID      *uint64
	ChannelName    *string
	MatchedLevel   ResolutionLevel
	MatchedRouteID *uint64
}

// ResolveCandidate 是一条候选路由（含其通道的启用状态）。
type ResolveCandidate struct {
	Route ChannelRoute
	// ChannelEnabled 通道是否启用；停用的通道在解析时跳过。
	ChannelEnabled bool
}

// SignatureBrief 是解析预览需要的签名信息（只有归一化名参与匹配）。
type SignatureBrief struct {
	ID             uint64
	NormalizedName string
}

// ResolveInput 是解析预览的输入。
//
// `Category` 为空串表示「未给类目」——此时**只匹配不限类目的规则**，
// 而不是匹配任意类目（把「没给」当成「任意」会让预览谎报命中）。
type ResolveInput struct {
	UserID      uint64
	SignatureID uint64
	Category    string
}

// ChannelRouteRepository 是通道路由只读契约。
type ChannelRouteRepository interface {
	ListChannelRoutes(ctx context.Context, q ChannelRouteQuery) ([]ChannelRoute, error)
	// ResolveCandidates 返回该租户 + 全局的启用路由（含通道启用状态）。
	ResolveCandidates(ctx context.Context, userID uint64) ([]ResolveCandidate, error)
	// GetSignatureBrief 读签名；不存在时返回 `ErrSignatureNotFound`。
	GetSignatureBrief(ctx context.Context, id uint64) (*SignatureBrief, error)
}

// ─────────────────────────────────────────────────────────────
// 管理端定价
// ─────────────────────────────────────────────────────────────

// PricingRule 是一条全局阶梯定价规则（`sms_pricing_rules`）。
type PricingRule struct {
	ID             uint64
	MinCount       int64
	UnitPriceCents int64
	Currency       string
	Enabled        bool
	EffectiveFrom  *time.Time
	EffectiveTo    *time.Time
}

// Pricing 是定价视图（`SmsPricing`）。
//
// `DefaultPriceCents` 取 `MinCount = 0` 那条的单价（旧库
// `SmsSettingsController::pricing` 同一口径：没有 0 档时给 0，不猜阶梯价）。
// `Tiers` 是全部全局规则（含停用），按 `MinCount` 升序 —— 运营需要看到
// 停用的档位才能解释「为什么某批量走了另一个价」。
type Pricing struct {
	DefaultPriceCents int64
	Currency          string
	Tiers             []PricingRule
	// ObservationDays 观察期天数；nil = 未配置。
	ObservationDays *int64
}

// PricingRepository 是定价只读契约。
type PricingRepository interface {
	ListGlobalPricingRules(ctx context.Context) ([]PricingRule, error)
	// ObservationDays 读平台默认观察期；无行返回 nil（不是错误）。
	ObservationDays(ctx context.Context) (*int64, error)
}

// ─────────────────────────────────────────────────────────────
// 服务
// ─────────────────────────────────────────────────────────────

// AdminReadService 是管理端只读用例层。
//
// 五个仓储按端点分组注入；**全部必须非 nil**（fail-closed）：管理端每块
// 数据都有独立数据源，缺任何一块都应在启动期暴露，而不是让某个端点
// 在第一个请求时 panic 成 500。
type AdminReadService struct {
	accounts  AdminAccountRepository
	users     UserBriefReader
	templates AdminTemplateRepository
	monitor   MonitorRepository
	channels  ChannelRepository
	routes    ChannelRouteRepository
	pricing   PricingRepository
	// detail 读账户详情的四个扩展块；可为 nil（未注入时详情只回扁平概览）。
	detail SmsAccountDetailReader
	clock  func() time.Time
}

// AdminReadDeps 是 AdminReadService 的依赖集合。
type AdminReadDeps struct {
	Accounts  AdminAccountRepository
	Users     UserBriefReader
	Templates AdminTemplateRepository
	Monitor   MonitorRepository
	Channels  ChannelRepository
	Routes    ChannelRouteRepository
	Pricing   PricingRepository
	// Detail 读账户详情扩展块；可为 nil。
	Detail SmsAccountDetailReader
	Clock  func() time.Time
}

// NewAdminReadService 构造管理端只读服务；任一依赖为 nil 即拒绝。
func NewAdminReadService(deps AdminReadDeps) (*AdminReadService, error) {
	switch {
	case deps.Accounts == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: AdminAccountRepository 不能为 nil（服务装配缺失）")
	case deps.Users == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: UserBriefReader 不能为 nil（管理端账户列表需要会员摘要）")
	case deps.Templates == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: AdminTemplateRepository 不能为 nil（服务装配缺失）")
	case deps.Monitor == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: MonitorRepository 不能为 nil（服务装配缺失）")
	case deps.Channels == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: ChannelRepository 不能为 nil（服务装配缺失）")
	case deps.Routes == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: ChannelRouteRepository 不能为 nil（服务装配缺失）")
	case deps.Pricing == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: PricingRepository 不能为 nil（服务装配缺失）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	return &AdminReadService{
		accounts:  deps.Accounts,
		users:     deps.Users,
		templates: deps.Templates,
		monitor:   deps.Monitor,
		channels:  deps.Channels,
		routes:    deps.Routes,
		pricing:   deps.Pricing,
		clock:     clock,
	}, nil
}

// ready 拒绝未初始化/绕过构造器的服务。
func (s *AdminReadService) ready() error {
	if s == nil || s.accounts == nil {
		return errs.New(errs.CodePLTInternal,
			"sms: AdminReadService 未初始化（必须用 NewAdminReadService 构造）")
	}
	return nil
}

// ListAccounts 分页列出账户（含聚合读数与会员摘要）。
//
// 会员摘要缺失（`GetBriefs` 里没有该 id）时 `User` 为 nil，**不失败**：
// 摘要是展示附加项，为它整体降级会让账户列表打不开（与 `ListAdmin` 同一
// 判断）。但**读取失败**必须冒泡——那与「会员不存在」是两件事。
func (s *AdminReadService) ListAccounts(ctx context.Context, q AdminAccountQuery) ([]AdminAccountSummary, int64, error) {
	if err := s.ready(); err != nil {
		return nil, 0, err
	}
	if q.Limit <= 0 {
		return nil, 0, errs.New(errs.CodePLTValidationFailed, "分页 limit 必须为正")
	}
	q.Now = s.clock().UTC()
	records, total, err := s.accounts.ListAdminAccounts(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	if total < 0 {
		return nil, 0, errs.Newf(errs.CodePLTInternal, "账户计数为负：%d，数据或仓储适配器异常", total)
	}
	briefs, err := s.briefs(ctx, records)
	if err != nil {
		return nil, 0, err
	}
	out := make([]AdminAccountSummary, 0, len(records))
	for i := range records {
		rec := &records[i]
		summary := newAdminAccountSummary(rec)
		if b, ok := briefs[rec.Account.UserID]; ok {
			bc := b
			summary.User = &bc
		}
		out = append(out, summary)
	}
	return out, total, nil
}

// GetAccount 读取单个租户的账户（含聚合读数与会员摘要）。
func (s *AdminReadService) GetAccount(ctx context.Context, userID uint64) (*AdminAccountSummary, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "user_id 必须是正整数").
			WithFields(errs.FieldError{Field: "user_id", Message: "必须是正整数"})
	}
	rec, err := s.accounts.GetAdminAccount(ctx, userID, s.clock().UTC())
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, errs.New(errs.CodePLTInternal, "账户读取未返回数据（实现缺陷）").
			WithCause(ErrAdminAccountNotFound)
	}
	summary := newAdminAccountSummary(rec)
	briefs, err := s.users.GetBriefs(ctx, []uint64{rec.Account.UserID})
	if err != nil {
		return nil, fmt.Errorf("sms: 读取会员摘要失败: %w", err)
	}
	if b, ok := briefs[rec.Account.UserID]; ok {
		bc := b
		summary.User = &bc
	}
	return &summary, nil
}

// briefs 批量取会员摘要（一次查询，禁止 N+1）。
func (s *AdminReadService) briefs(ctx context.Context, records []AdminAccountRecord) (map[uint64]UserBrief, error) {
	ids := make([]uint64, 0, len(records))
	seen := make(map[uint64]struct{}, len(records))
	for i := range records {
		id := records[i].Account.UserID
		if id == 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return map[uint64]UserBrief{}, nil
	}
	out, err := s.users.GetBriefs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("sms: 读取会员摘要失败: %w", err)
	}
	if out == nil {
		return map[uint64]UserBrief{}, nil
	}
	return out, nil
}

// newAdminAccountSummary 把仓储行映射为视图，并用**与会员端同一份判据**
// 折算按量可用条数。
func newAdminAccountSummary(rec *AdminAccountRecord) AdminAccountSummary {
	acc := &rec.Account
	paygAvailable := paygAvailableMessages(acc, rec.PricePerMessageCents, rec.BalanceCents)
	packageMessages := smsReadNonNegative(rec.PackageMessages)
	return AdminAccountSummary{
		UserID:                acc.UserID,
		PaygEnabled:           acc.PaygEnabled,
		BillingStatus:         acc.BillingStatus,
		ObservationEndsAt:     acc.ObservationUntil,
		AvailableMessages:     packageMessages + paygAvailable,
		PackageMessages:       packageMessages,
		UsedMessagesThisMonth: smsReadNonNegative(rec.UsedMessages),
		PricePerMessageCents:  rec.PricePerMessageCents,
		BalanceCents:          rec.BalanceCents,
		CreatedAt:             acc.CreatedAt,
	}
}

// ListTemplates 分页列出模板（跨租户，含平台模板）。
//
// status 是 **spec 值**；`is_platform` 为 nil 表示不过滤。非法状态值返回
// 422（与会员端 `templateStatusFilter` 同一张词表）。
func (s *AdminReadService) ListTemplates(
	ctx context.Context, status string, isPlatform *bool, limit, offset int,
) ([]AdminTemplateView, int64, error) {
	if err := s.ready(); err != nil {
		return nil, 0, err
	}
	if limit <= 0 {
		return nil, 0, errs.New(errs.CodePLTValidationFailed, "分页 limit 必须为正")
	}
	dbStatus, err := templateStatusFilter(status)
	if err != nil {
		return nil, 0, err
	}
	records, total, err := s.templates.ListAdminTemplates(ctx, AdminTemplateQuery{
		Status:     dbStatus,
		IsPlatform: isPlatform,
		Limit:      limit,
		Offset:     offset,
	})
	if err != nil {
		return nil, 0, err
	}
	if total < 0 {
		return nil, 0, errs.Newf(errs.CodePLTInternal, "模板计数为负：%d，数据或仓储适配器异常", total)
	}
	out := make([]AdminTemplateView, 0, len(records))
	for i := range records {
		out = append(out, newAdminTemplateView(&records[i]))
	}
	return out, total, nil
}

// Overview 汇总 [from, to] 的全局发送监控。
//
// from / to 必填且必须是闭区间；`to` 早于 `from` 返回 422 而不是空结果
// （空结果会被读成「这段时间真的没有发送」）。
func (s *AdminReadService) Overview(ctx context.Context, from, to time.Time) (*MonitorOverview, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if from.IsZero() || to.IsZero() {
		return nil, errs.New(errs.CodePLTValidationFailed, "from 与 to 均为必填时间").
			WithFields(errs.FieldError{Field: "from", Message: "必填"})
	}
	if to.Before(from) {
		return nil, errs.New(errs.CodePLTValidationFailed, "to 不能早于 from").
			WithFields(errs.FieldError{Field: "to", Message: "不能早于 from"})
	}
	return s.monitor.Overview(ctx, from.UTC(), to.UTC())
}

// ListEvents 按 kind 分页列出异常事件。
//
// kind 为空串时**跨来源合并**（四类按时间倒序）；闭集外的值返回 422。
// 空串归一为 `""` 再交给仓储，而不是替调用方猜一个来源——运维点进
// 「异常事件」页时默认就该看到全部来源。
func (s *AdminReadService) ListEvents(
	ctx context.Context, kind string, limit, offset int,
) ([]MonitorEvent, int64, error) {
	if err := s.ready(); err != nil {
		return nil, 0, err
	}
	if limit <= 0 {
		return nil, 0, errs.New(errs.CodePLTValidationFailed, "分页 limit 必须为正")
	}
	k := MonitorEventKind(strings.TrimSpace(kind))
	if k != "" && !k.Valid() {
		return nil, 0, errs.Newf(errs.CodePLTValidationFailed,
			"kind 只允许 guard / anomaly / quota_exhausted / upstream_blocked，实际 %q", kind).
			WithFields(errs.FieldError{Field: "kind", Message: "取值不在允许的事件类型内"})
	}
	events, total, err := s.monitor.Events(ctx, k, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	if total < 0 {
		return nil, 0, errs.Newf(errs.CodePLTInternal, "事件计数为负：%d，数据或仓储适配器异常", total)
	}
	return events, total, nil
}

// ListChannels 列出通道（不分页：契约无分页参数）。
func (s *AdminReadService) ListChannels(ctx context.Context, q ChannelQuery) ([]Channel, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if drv := strings.TrimSpace(q.Driver); drv != "" && len(drv) > 64 {
		return nil, errs.New(errs.CodePLTValidationFailed, "driver 过长（上限 64 字节）").
			WithFields(errs.FieldError{Field: "driver", Message: "过长"})
	}
	q.Driver = strings.TrimSpace(q.Driver)
	items, err := s.channels.ListChannels(ctx, q)
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []Channel{}, nil
	}
	return items, nil
}

// GetChannel 读取单个通道。
func (s *AdminReadService) GetChannel(ctx context.Context, id uint64) (*Channel, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, smsReadInvalidID("通道 ID 必须为正整数")
	}
	ch, err := s.channels.GetChannel(ctx, id)
	if err != nil {
		return nil, err
	}
	if ch == nil {
		return nil, errs.New(errs.CodePLTInternal, "通道读取未返回数据（实现缺陷）").
			WithCause(ErrAdminChannelNotFound)
	}
	return ch, nil
}

// ListRoutes 列出通道路由（不分页）。
func (s *AdminReadService) ListRoutes(ctx context.Context, q ChannelRouteQuery) ([]ChannelRoute, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	switch q.Scope {
	case "", "tenant", "global":
	default:
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"scope 只允许 tenant / global，实际 %q", q.Scope).
			WithFields(errs.FieldError{Field: "scope", Message: "取值不在允许范围内"})
	}
	items, err := s.routes.ListChannelRoutes(ctx, q)
	if err != nil {
		return nil, err
	}
	if items == nil {
		return []ChannelRoute{}, nil
	}
	return items, nil
}

// PreviewResolution 模拟「给定租户 + 签名 + 类目，会命中哪条渠道路由」。
//
// # 纯计算，不落库
//
// 读一次候选集（该租户 + 全局的启用路由、通道启用）与签名归一化名，
// 之后全部在内存里按优先序判定。**不写任何行**，也不触发上游调用。
//
// # 解析链（与旧库 `SmsChannelService::resolveByRoutes` 一致 + 新维度）
//
//	① 租户显式选择（`tenant_explicit`）——本批无落库列，恒不命中；
//	② 租户路由（`user_id = 租户`）；
//	③ 全局路由（`user_id IS NULL`）；
//	④ 都没命中 → `none`（对应发送链路的 42207 硬失败）。
//
// 同一级内排序：`priority` 升序 → `id` 升序（旧库 `orderBy('priority')
// ->orderBy('id')`）。**租户优先于全局优先于 priority**：旧库的
// `CASE WHEN user_id IS NULL THEN 1 ELSE 0 END` 放在 priority 之前，
// 所以一条 priority=100 的租户规则会先于 priority=1 的全局规则命中。
//
// # 单条规则的匹配条件（全部满足才算命中）
//
//   - `status = 1` 且通道 `status = 1`（停用的路由/通道跳过，不报错）；
//   - `signature_id` 为 NULL 或等于输入签名；
//   - `template_id`（本批输入无模板）→ 只匹配 NULL；
//   - `category` 为 NULL 或等于输入类目；输入类目为空时**只匹配 NULL**
//     （把「没给类目」当成「任意」会让预览谎报命中）；
//   - 历史 `match_type`：`all` 恒真；`signature` 要求 `match_value`
//     等于签名的归一化名；`phone_prefix` 无号码上下文 → 不命中
//     （与旧库一致）；未知 `match_type` → 不命中。
//
// 签名不存在时**不报 404**：预览的用途是自检配置，签名被删后更需要看到
// 「现在会落到哪条规则」。此时 `match_type='signature'` 的规则一律不命中
// （没有归一化名可比），其余规则照常判定。
func (s *AdminReadService) PreviewResolution(ctx context.Context, in ResolveInput) (*ChannelResolution, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if in.UserID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "user_id 必须是正整数").
			WithFields(errs.FieldError{Field: "user_id", Message: "必须是正整数"})
	}
	if in.SignatureID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "signature_id 必须是正整数").
			WithFields(errs.FieldError{Field: "signature_id", Message: "必须是正整数"})
	}
	category := strings.TrimSpace(in.Category)
	if category != "" && !validResolutionCategory(category) {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"category 只允许 verification / notification / marketing，实际 %q", in.Category).
			WithFields(errs.FieldError{Field: "category", Message: "取值不在允许的类目内"})
	}

	normalizedName, err := s.signatureNormalizedName(ctx, in.SignatureID)
	if err != nil {
		return nil, err
	}

	candidates, err := s.routes.ResolveCandidates(ctx, in.UserID)
	if err != nil {
		return nil, err
	}

	ordered := orderResolveCandidates(candidates, in.UserID)
	for i := range ordered {
		cand := &ordered[i]
		// 防御性拒绝：仓储契约保证候选集只含「本租户 + 全局」，但若实现
		// 漏了 WHERE，绝不能把**别的租户**的规则当成全局规则命中——
		// 那会把一条私有专线当成公共兜底，是跨租户配置泄露。
		if cand.Route.UserID != nil && *cand.Route.UserID != in.UserID {
			continue
		}
		if !cand.ChannelEnabled {
			continue
		}
		if !routeMatches(cand.Route, in.SignatureID, normalizedName, category) {
			continue
		}
		level := ResolutionGlobalRoute
		if cand.Route.UserID != nil && *cand.Route.UserID == in.UserID {
			level = ResolutionTenantRoute
		}
		channelID := cand.Route.ChannelID
		channelName := cand.Route.ChannelName
		routeID := cand.Route.ID
		return &ChannelResolution{
			Resolved:       true,
			ChannelID:      &channelID,
			ChannelName:    &channelName,
			MatchedLevel:   level,
			MatchedRouteID: &routeID,
		}, nil
	}
	return &ChannelResolution{MatchedLevel: ResolutionNone}, nil
}

// signatureNormalizedName 读签名归一化名；签名不存在时返回空串（不报错）。
func (s *AdminReadService) signatureNormalizedName(ctx context.Context, id uint64) (string, error) {
	brief, err := s.routes.GetSignatureBrief(ctx, id)
	if err != nil {
		if errors.Is(err, ErrSignatureNotFound) {
			return "", nil
		}
		return "", err
	}
	if brief == nil {
		return "", nil
	}
	return brief.NormalizedName, nil
}

// Pricing 读取全局定价与观察期天数。
func (s *AdminReadService) Pricing(ctx context.Context) (*Pricing, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	rules, err := s.pricing.ListGlobalPricingRules(ctx)
	if err != nil {
		return nil, err
	}
	days, err := s.pricing.ObservationDays(ctx)
	if err != nil {
		return nil, err
	}
	out := &Pricing{Tiers: make([]PricingRule, 0, len(rules)), ObservationDays: days}
	for i := range rules {
		rule := rules[i]
		out.Tiers = append(out.Tiers, rule)
		if rule.MinCount == 0 && out.DefaultPriceCents == 0 {
			// 只认第一条 0 档（SQL 已按 id 升序，重复 0 档时取先建的那条，
			// 与旧库 `firstWhere('min_count', 0)` 一致）。
			out.DefaultPriceCents = rule.UnitPriceCents
			out.Currency = rule.Currency
		}
	}
	if out.Currency == "" {
		out.Currency = "CNY" // 旧库未配置时的默认币种
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────
// 解析辅助（纯函数，可单测）
// ─────────────────────────────────────────────────────────────

// validResolutionCategory 校验解析预览的类目取值。
func validResolutionCategory(c string) bool {
	switch c {
	case "verification", "notification", "marketing":
		return true
	default:
		return false
	}
}

// orderResolveCandidates 按解析链语义排序候选：
//
//	租户规则在前（CASE WHEN user_id IS NULL THEN 1 ELSE 0 END）→
//	priority 升序 → id 升序。
//
// 不与 SQL 的 ORDER BY 二选一：SQL 只负责给出确定性的行集，**语义顺序**
// 在这里表达，这样「租户优先于全局」这条规则只有一个真源。
//
// 排序是稳定的：`sort.SliceStable` + 完整的三级比较让同 priority 同 id
// （不可能，id 唯一）之外不会出现抖动。
func orderResolveCandidates(cands []ResolveCandidate, tenantID uint64) []ResolveCandidate {
	out := make([]ResolveCandidate, len(cands))
	copy(out, cands)
	sort.SliceStable(out, func(i, j int) bool {
		ti := out[i].Route.UserID != nil && *out[i].Route.UserID == tenantID
		tj := out[j].Route.UserID != nil && *out[j].Route.UserID == tenantID
		if ti != tj {
			return ti // 租户规则优先
		}
		if out[i].Route.Priority != out[j].Route.Priority {
			return out[i].Route.Priority < out[j].Route.Priority
		}
		return out[i].Route.ID < out[j].Route.ID
	})
	return out
}

// routeMatches 判定一条路由是否命中给定的「签名 + 类目」上下文。
//
// 见 `PreviewResolution` 的条件清单。**缺省即不限**：所有 nil 维度都视为
// 「该维度不约束」，这是路由规则的设计语义（000042 的列注释）。
func routeMatches(route ChannelRoute, signatureID uint64, normalizedName, category string) bool {
	if route.SignatureID != nil && *route.SignatureID != signatureID {
		return false
	}
	// 本批输入不含模板：带 template_id 的规则只能靠「不限模板」才命中。
	if route.TemplateID != nil {
		return false
	}
	if route.Category != nil {
		if category == "" || *route.Category != category {
			return false
		}
	}
	switch route.MatchType {
	case "", "all":
		return true
	case "signature":
		// 签名不存在（归一化名为空）时无法比较，按不命中处理：
		// 否则空串会匹配上「match_value 为空」的脏规则。
		return normalizedName != "" && route.MatchValue == normalizedName
	default:
		// phone_prefix 需要逐号上下文；未知 match_type 不猜。
		return false
	}
}

// ─────────────────────────────────────────────────────────────
// 视图类型（HTTP 层与测试共用）
// ─────────────────────────────────────────────────────────────

// AdminTemplateView 是 spec `AdminSmsTemplate` 的 JSON 形状。
//
// `signature_id` / `signature_name` 在库列可空（000042 新增），
// 契约也允许 null —— 与会员端 `TemplateView`（恒 null）不同：
// 管理端能读到真实绑定关系。
type AdminTemplateView struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Content       string   `json:"content"`
	SignatureID   *string  `json:"signature_id"`
	SignatureName *string  `json:"signature_name"`
	Category      string   `json:"category"`
	Status        string   `json:"status"`
	IsPlatform    bool     `json:"is_platform"`
	Variables     []string `json:"variables"`
	RejectReason  *string  `json:"reject_reason"`
	CreatedAt     string   `json:"created_at"`
}

// newAdminTemplateView 把仓储行映射为 spec 形状。
func newAdminTemplateView(rec *AdminTemplateRecord) AdminTemplateView {
	variables := rec.Variables
	if variables == nil {
		variables = []string{}
	}
	return AdminTemplateView{
		ID:            smsReadFormatID(rec.ID),
		Name:          rec.Name,
		Content:       rec.Content,
		SignatureID:   smsReadIDPtrToOptional(rec.SignatureID),
		SignatureName: smsReadOptionalString(rec.SignatureName),
		Category:      toAPIStatus(templateCategoryFromScene, rec.Scene),
		Status:        toAPIStatus(templateStatusToAPI, rec.Status),
		IsPlatform:    rec.IsPlatform,
		Variables:     variables,
		RejectReason:  smsReadOptionalString(rec.RejectReason),
		CreatedAt:     smsReadFormatTime(rec.CreatedAt),
	}
}

// smsReadIDPtrToOptional 把可空 ID 渲染为 `*string`（nil 输出 null）。
func smsReadIDPtrToOptional(id *uint64) *string {
	if id == nil {
		return nil
	}
	s := smsReadFormatID(*id)
	return &s
}

// ─────────────────────────────────────────────────────────────
// HTTP 层
// ─────────────────────────────────────────────────────────────

// AdminReadHandler 是管理端只读的 10 个端点。
//
// 零值不可用；必须以 NewAdminReadHandler 构造（fail-closed）。
type AdminReadHandler struct {
	svc        *AdminReadService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// AdminReadHandlerDeps 是 handler 的依赖集合。
type AdminReadHandlerDeps struct {
	Service    *AdminReadService
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewAdminReadHandler 构造 handler；nil 依赖即拒绝。
func NewAdminReadHandler(deps AdminReadHandlerDeps) (*AdminReadHandler, error) {
	switch {
	case deps.Service == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: AdminReadHandlerDeps.Service 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: AdminReadHandlerDeps.ClaimsFrom 不能为 nil（否则无法识别管理员）")
	}
	return &AdminReadHandler{svc: deps.Service, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdmin 注册 10 条只读路由（相对 `/api/v1`）。
//
// **注册顺序**：`/channel_routes/resolve_preview`（POST）与
// `/channel_routes`（GET）不冲突（方法不同）；但 `/channels/{id}` 与
// `/channels` 同前缀，静态段在前更显眼。`/companies` 一类无静态段冲突。
func (h *AdminReadHandler) MountAdmin(r chi.Router) {
	r.Get("/admin/sms/accounts", h.handleListAccounts)
	r.Get("/admin/sms/accounts/{user_id}", h.handleGetAccount)
	r.Get("/admin/sms/templates", h.handleListTemplates)
	// `{id}` 详情：管理端跨租户阅读。
	r.Get("/admin/sms/templates/{id}", h.handleGetTemplate)
	r.Get("/admin/sms/monitor/overview", h.handleMonitorOverview)
	r.Get("/admin/sms/monitor/events", h.handleListMonitorEvents)
	r.Get("/admin/sms/monitor/trends", h.handleMonitorTrends)
	r.Get("/admin/sms/monitor/messages", h.handleListMonitorMessages)
	r.Get("/admin/sms/channels", h.handleListChannels)
	r.Get("/admin/sms/channels/{id}", h.handleGetChannel)
	r.Get("/admin/sms/channel_routes", h.handleListRoutes)
	r.Post("/admin/sms/channel_routes/resolve_preview", h.handlePreviewResolution)
	r.Get("/admin/sms/pricing", h.handleGetPricing)
}

// Routes 返回包含本批全部路由的子路由器（仅供测试）。
func (h *AdminReadHandler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountAdmin(r)
	return r
}

// requireAdmin 校验管理端令牌；失败时已写出响应。
//
// 复用包级 `requireAdminClaims`（与 `Handler.requireAdmin` 同一实现）：
// 管理端身份解析若有两份代码，迟早会在「claims 为 nil 该 401 还是 403」
// 这类细节上分叉。
func (h *AdminReadHandler) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	return requireAdminClaims(w, r, h.claimsFrom)
}

// ── 账户 ──────────────────────────────────────────────────────────

func (h *AdminReadHandler) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	enabled, err := smsParseOptionalBool(r, "enabled")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	keyword, err := smsParseKeyword(r, "q", 100)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	page, err := httpx.ParsePage(r, adminSmsPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items, total, err := h.svc.ListAccounts(r.Context(), AdminAccountQuery{
		Enabled: enabled,
		Keyword: keyword,
		Limit:   page.Limit(),
		Offset:  page.Offset(),
	})
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	out := make([]adminAccountDTO, 0, len(items))
	for i := range items {
		out = append(out, newAdminAccountDTO(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, smsSafeInt(total), out, r))
}

func (h *AdminReadHandler) handleGetAccount(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	userID, err := smsAdminPathUint64(r, "user_id")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	summary, err := h.svc.GetAccount(r.Context(), userID)
	if err != nil {
		errs.WriteProblem(w, r, smsMapAdminReadError(err))
		return
	}
	// 详情抽屉读五个键：account / anti_abuse / smart_check / packages /
	// recent_charges。扩展块读失败**不阻断**详情主体——少一块展示不该让整页 500。
	extra, _ := h.svc.AccountDetailExtra(r.Context(), userID)
	httpx.WriteJSON(w, http.StatusOK, newAdminAccountDetailDTO(summary, extra))
}

// ── 模板 ──────────────────────────────────────────────────────────

func (h *AdminReadHandler) handleListTemplates(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	isPlatform, err := smsParseOptionalBool(r, "is_platform")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	page, err := httpx.ParsePage(r, adminSmsPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items, total, err := h.svc.ListTemplates(r.Context(),
		smsTrimQuery(r, "status"), isPlatform, page.Limit(), page.Offset())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, smsSafeInt(total), items, r))
}

// AccountDetailExtra 读账户详情的四个扩展块。
//
// `detail` 未注入时返回 (nil, nil)：详情端点据此只输出扁平概览，
// 不把「没接线」伪装成「没有资源包」的空数组。
func (s *AdminReadService) AccountDetailExtra(
	ctx context.Context, userID uint64,
) (*SmsAccountDetailExtra, error) {
	if s.detail == nil {
		return nil, nil
	}
	if userID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "user_id 必须是正整数")
	}
	return s.detail.AccountDetailExtra(ctx, userID)
}

// GetAdminTemplate 读单条模板（管理端跨租户）。
func (s *AdminReadService) GetAdminTemplate(ctx context.Context, id uint64) (*AdminTemplateRecord, error) {
	if id == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "模板 ID 不能为 0")
	}
	return s.templates.GetForAdminTemplate(ctx, id)
}

// ── 监控 ──────────────────────────────────────────────────────────

func (h *AdminReadHandler) handleMonitorOverview(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	from, to, err := parseRequiredTimeRange(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	overview, err := h.svc.Overview(r.Context(), from, to)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newMonitorOverviewDTO(overview))
}

func (h *AdminReadHandler) handleListMonitorEvents(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	page, err := httpx.ParsePage(r, adminSmsPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	events, total, err := h.svc.ListEvents(r.Context(),
		smsTrimQuery(r, "kind"), page.Limit(), page.Offset())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	out := make([]monitorEventDTO, 0, len(events))
	for i := range events {
		out = append(out, newMonitorEventDTO(&events[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, smsSafeInt(total), out, r))
}

// ── 通道与路由 ────────────────────────────────────────────────────

func (h *AdminReadHandler) handleListChannels(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	enabled, err := smsParseOptionalBool(r, "enabled")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items, err := h.svc.ListChannels(r.Context(), ChannelQuery{
		Enabled: enabled,
		Driver:  smsTrimQuery(r, "driver"),
	})
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	// 契约形状是 `{data: [...]}`：WriteJSON 会包成
	// `{"code":0,"message":"ok","data":[...]}`，与 schema 的
	// `properties.data.type: array` 逐字对应（同 handlePackageCatalog）。
	out := make([]channelDTO, 0, len(items))
	for i := range items {
		out = append(out, newChannelDTO(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

func (h *AdminReadHandler) handleGetChannel(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	id, err := smsAdminPathUint64(r, "id")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	ch, err := h.svc.GetChannel(r.Context(), id)
	if err != nil {
		errs.WriteProblem(w, r, smsMapAdminReadError(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newChannelDTO(ch))
}

func (h *AdminReadHandler) handleListRoutes(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	q := ChannelRouteQuery{Scope: smsTrimQuery(r, "scope")}
	if raw := smsTrimQuery(r, "user_id"); raw != "" {
		id, err := smsPositiveUint64(raw, "user_id")
		if err != nil {
			errs.WriteProblem(w, r, err)
			return
		}
		q.UserID = id
	}
	if raw := smsTrimQuery(r, "channel_id"); raw != "" {
		id, err := smsPositiveUint64(raw, "channel_id")
		if err != nil {
			errs.WriteProblem(w, r, err)
			return
		}
		q.ChannelID = id
	}
	items, err := h.svc.ListRoutes(r.Context(), q)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	out := make([]channelRouteDTO, 0, len(items))
	for i := range items {
		out = append(out, newChannelRouteDTO(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

// resolvePreviewRequest 是解析预览的请求体。
//
// 契约只要求 user_id + signature_id；`category` 是本实现的**可选**扩展
// （000042 新增的路由维度需要它才能验证「按类目路由」的配置）。
// 用指针区分「没给」与「给了空串」——后者是 422（给了但非法）。
type resolvePreviewRequest struct {
	UserID      string  `json:"user_id"`
	SignatureID string  `json:"signature_id"`
	Category    *string `json:"category"`
}

func (h *AdminReadHandler) handlePreviewResolution(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	var req resolvePreviewRequest
	if err := httpx.DecodeJSON(w, r, &req, 0); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	userID, err := smsPositiveUint64(strings.TrimSpace(req.UserID), "user_id")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	signatureID, err := smsPositiveUint64(strings.TrimSpace(req.SignatureID), "signature_id")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	in := ResolveInput{UserID: userID, SignatureID: signatureID}
	if req.Category != nil {
		in.Category = *req.Category
	}
	res, err := h.svc.PreviewResolution(r.Context(), in)
	if err != nil {
		errs.WriteProblem(w, r, smsMapAdminReadError(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newChannelResolutionDTO(res))
}

// ── 定价 ──────────────────────────────────────────────────────────

func (h *AdminReadHandler) handleGetPricing(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	pricing, err := h.svc.Pricing(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newPricingDTO(pricing))
}

// ─────────────────────────────────────────────────────────────
// 参数解析辅助
// ─────────────────────────────────────────────────────────────

// adminSmsPageSize 是管理端短信列表的默认页大小（API-DESIGN §1.2：admin 20）。
const adminSmsPageSize = 20

// smsParseOptionalBool 解析可空布尔查询参数（缺省 = nil，不过滤）。
//
// 只接受 true/false/1/0：`strconv.ParseBool` 还接受 t/T/TRUE/T/True 等变体，
// 把「拼错的值恰好被识别」变成难查的线上问题（与 `parseOptionalBool` 同口径）。
func smsParseOptionalBool(r *http.Request, field string) (*bool, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(field))
	switch raw {
	case "":
		return nil, nil
	case "true", "1":
		v := true
		return &v, nil
	case "false", "0":
		v := false
		return &v, nil
	default:
		return nil, errs.Newf(errs.CodePLTValidationFailed, "%s 只允许 true / false", field).
			WithFields(errs.FieldError{Field: field, Message: "只允许 true / false"})
	}
}

// smsParseKeyword 解析可选关键字（去空白；超长 422）。
func smsParseKeyword(r *http.Request, field string, maxLen int) (string, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(field))
	if raw == "" {
		return "", nil
	}
	if len([]rune(raw)) > maxLen {
		return "", errs.Newf(errs.CodePLTValidationFailed, "%s 过长（上限 %d 字符）", field, maxLen).
			WithFields(errs.FieldError{Field: field, Message: "过长"})
	}
	return raw, nil
}

// smsAdminPathUint64 解析路径参数（必须是正整数）。
//
// 管理端路径里的 `{user_id}` / `{id}` 非法格式返回 422：这是**参数错误**，
// 不是「资源不存在」——管理端已认证，明确告知比伪装成 404 更有用。
func smsAdminPathUint64(r *http.Request, field string) (uint64, error) {
	raw := strings.TrimSpace(chi.URLParam(r, field))
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || v == 0 {
		return 0, errs.Newf(errs.CodePLTValidationFailed, "%s 必须是正整数：%q", field, raw).
			WithFields(errs.FieldError{Field: field, Message: "必须是正整数"})
	}
	return v, nil
}

// smsMapAdminReadError 把管理端域哨兵映射为 404。
//
// 只映射哨兵：其余错误原样冒泡 → `errs.From` 归一为 500。
// **不能**把仓储故障也映射成 404——那会让管理员以为数据被删了。
func smsMapAdminReadError(err error) error {
	switch {
	case errors.Is(err, ErrAdminAccountNotFound):
		return errs.New(errs.CodePLTNotFound, "该租户尚未开通短信账户").WithCause(err)
	case errors.Is(err, ErrAdminChannelNotFound):
		return errs.New(errs.CodePLTNotFound, "通道不存在").WithCause(err)
	default:
		return err
	}
}

// ─────────────────────────────────────────────────────────────
// 响应映射
// ─────────────────────────────────────────────────────────────

// adminAccountDTO 是 `SmsAccount` 的 JSON 形状（列表与详情共用）。
//
// 与会员端 `accountDTO` 的字段逐字一致；差异只在管理端额外带 `user`。
type adminAccountDTO struct {
	UserID                string  `json:"user_id"`
	PaygEnabled           bool    `json:"payg_enabled"`
	BillingStatus         string  `json:"billing_status"`
	ObservationEndsAt     *string `json:"observation_ends_at"`
	AvailableMessages     int64   `json:"available_messages"`
	PackageMessages       int64   `json:"package_messages"`
	UsedMessagesThisMonth int64   `json:"used_messages_this_month"`
	PricePerMessageCents  int64   `json:"price_per_message_cents"`
	BalanceCents          int64   `json:"balance_cents"`
	CreatedAt             *string `json:"created_at"`
	// User 会员摘要（schema `AdminSmsAccount.allOf[1].user`）。
	User *adminUserBriefDTO `json:"user"`
	// PreferredChannelID 恒为 null：`sms_accounts` 没有该列（见 coordinatorTodo）。
	PreferredChannelID *string `json:"preferred_channel_id"`
}

// newAdminAccountDTO 把视图映射为响应 DTO。
func newAdminAccountDTO(s *AdminAccountSummary) adminAccountDTO {
	dto := adminAccountDTO{
		UserID:                smsFormatID(s.UserID),
		PaygEnabled:           s.PaygEnabled,
		BillingStatus:         string(s.BillingStatus),
		ObservationEndsAt:     smsFormatOptionalTime(s.ObservationEndsAt),
		AvailableMessages:     s.AvailableMessages,
		PackageMessages:       s.PackageMessages,
		UsedMessagesThisMonth: s.UsedMessagesThisMonth,
		PricePerMessageCents:  s.PricePerMessageCents,
		BalanceCents:          s.BalanceCents,
		CreatedAt:             smsFormatOptionalTime(s.CreatedAt),
		PreferredChannelID:    nil, // 无落库列，不伪造
	}
	if s.User != nil {
		dto.User = newAdminUserBriefDTO(s.User)
	}
	return dto
}

// monitorOverviewDTO 是 `SmsMonitorOverview` 的 JSON 形状。
type monitorOverviewDTO struct {
	Total         int64                   `json:"total"`
	Success       int64                   `json:"success"`
	Failed        int64                   `json:"failed"`
	Blocked       int64                   `json:"blocked"`
	BillableCount int64                   `json:"billable_count"`
	ChargeCents   int64                   `json:"charge_cents"`
	ByChannel     []monitorChannelStatDTO `json:"by_channel"`
}

// monitorChannelStatDTO 是按通道分组的条数。
type monitorChannelStatDTO struct {
	ChannelID   *string `json:"channel_id"`
	ChannelName string  `json:"channel_name"`
	Total       int64   `json:"total"`
	Failed      int64   `json:"failed"`
}

// newMonitorOverviewDTO 映射监控概览；计数一律收敛到 >= 0（spec minimum: 0）。
func newMonitorOverviewDTO(o *MonitorOverview) monitorOverviewDTO {
	channels := make([]monitorChannelStatDTO, 0, len(o.ByChannel))
	for i := range o.ByChannel {
		c := &o.ByChannel[i]
		channels = append(channels, monitorChannelStatDTO{
			ChannelID:   smsReadIDPtrToOptional(c.ChannelID),
			ChannelName: c.ChannelName,
			Total:       smsReadNonNegative(c.Total),
			Failed:      smsReadNonNegative(c.Failed),
		})
	}
	return monitorOverviewDTO{
		Total:         smsReadNonNegative(o.Total),
		Success:       smsReadNonNegative(o.Success),
		Failed:        smsReadNonNegative(o.Failed),
		Blocked:       smsReadNonNegative(o.Blocked),
		BillableCount: smsReadNonNegative(o.BillableCount),
		ChargeCents:   o.ChargeCents,
		ByChannel:     channels,
	}
}

// monitorEventDTO 是 `SmsMonitorEvent` 的 JSON 形状。
type monitorEventDTO struct {
	ID        string  `json:"id"`
	Kind      string  `json:"kind"`
	UserID    *string `json:"user_id"`
	ChannelID *string `json:"channel_id"`
	Detail    *string `json:"detail"`
	CreatedAt string  `json:"created_at"`
}

// newMonitorEventDTO 映射事件行。
func newMonitorEventDTO(e *MonitorEvent) monitorEventDTO {
	return monitorEventDTO{
		ID:        e.ID,
		Kind:      string(e.Kind),
		UserID:    smsReadIDPtrToOptional(e.UserID),
		ChannelID: smsReadIDPtrToOptional(e.ChannelID),
		Detail:    e.Detail,
		CreatedAt: e.CreatedAt.UTC().Format(time.RFC3339),
	}
}

// channelDTO 是 `SmsChannel` 的 JSON 形状。
//
// **没有凭据字段**：只有 `secrets_configured` 布尔值。契约的
// `credentials` 只出现在入参（`SmsChannelInput`），出参里没有。
type channelDTO struct {
	ID                string  `json:"id"`
	Code              string  `json:"code"`
	Name              string  `json:"name"`
	Driver            string  `json:"driver"`
	Enabled           bool    `json:"enabled"`
	Priority          int     `json:"priority"`
	SecretsConfigured bool    `json:"secrets_configured"`
	Endpoint          *string `json:"endpoint"`
	UpdatedAt         *string `json:"updated_at"`
}

// newChannelDTO 映射通道；`driver` ← provider_key，`enabled` ← status。
func newChannelDTO(c *Channel) channelDTO {
	return channelDTO{
		ID:                smsFormatID(c.ID),
		Code:              c.Code,
		Name:              c.Name,
		Driver:            c.Driver,
		Enabled:           c.Enabled,
		Priority:          int(c.Priority),
		SecretsConfigured: c.SecretsConfigured,
		Endpoint:          c.Endpoint,
		UpdatedAt:         smsFormatOptionalTime(c.UpdatedAt),
	}
}

// channelRouteDTO 是 `SmsChannelRoute` 的 JSON 形状。
//
// `scope` / `enabled` 是派生字段；其余逐字对应契约。
type channelRouteDTO struct {
	ID          string  `json:"id"`
	Scope       string  `json:"scope"`
	UserID      *string `json:"user_id"`
	ChannelID   string  `json:"channel_id"`
	ChannelName string  `json:"channel_name"`
	SignatureID *string `json:"signature_id"`
	TemplateID  *string `json:"template_id"`
	Category    *string `json:"category"`
	Priority    int     `json:"priority"`
	Enabled     bool    `json:"enabled"`
	CreatedAt   *string `json:"created_at"`
}

// newChannelRouteDTO 映射路由。
func newChannelRouteDTO(r *ChannelRoute) channelRouteDTO {
	return channelRouteDTO{
		ID:          smsFormatID(r.ID),
		Scope:       r.Scope(),
		UserID:      smsReadIDPtrToOptional(r.UserID),
		ChannelID:   smsFormatID(r.ChannelID),
		ChannelName: r.ChannelName,
		SignatureID: smsReadIDPtrToOptional(r.SignatureID),
		TemplateID:  smsReadIDPtrToOptional(r.TemplateID),
		Category:    r.Category,
		Priority:    int(r.Priority),
		Enabled:     r.Enabled,
		CreatedAt:   smsFormatOptionalTime(r.CreatedAt),
	}
}

// channelResolutionDTO 是 `SmsChannelResolution` 的 JSON 形状。
type channelResolutionDTO struct {
	Resolved     bool    `json:"resolved"`
	ChannelID    *string `json:"channel_id"`
	ChannelName  *string `json:"channel_name"`
	MatchedLevel string  `json:"matched_level"`
	RouteID      *string `json:"route_id"`
}

// newChannelResolutionDTO 映射解析结果。
func newChannelResolutionDTO(r *ChannelResolution) channelResolutionDTO {
	return channelResolutionDTO{
		Resolved:     r.Resolved,
		ChannelID:    smsReadIDPtrToOptional(r.ChannelID),
		ChannelName:  r.ChannelName,
		MatchedLevel: string(r.MatchedLevel),
		RouteID:      smsReadIDPtrToOptional(r.MatchedRouteID),
	}
}

// pricingDTO 是 `SmsPricing` 的 JSON 形状。
//
// `rules` 恒为数组（空时 `[]` 而不是 null）：契约把它声明为 array，
// 而本批的定价表没有类目维度（见文件头差异 5），只能回空数组。
type pricingDTO struct {
	DefaultPriceCents int64            `json:"default_price_cents"`
	Rules             []pricingRuleDTO `json:"rules"`
	ObservationDays   *int64           `json:"observation_days"`
}

// pricingRuleDTO 是契约 `SmsPricing.rules[]` 的元素。
type pricingRuleDTO struct {
	Category   string `json:"category"`
	PriceCents int64  `json:"price_cents"`
}

// newPricingDTO 映射定价。
//
// **不带阶梯明细**：契约的 rules[] 是「类目 → 单价」，库里是「min_count →
// 单价」，两者不是同一维度。把阶梯塞进 rules[] 会让前端显示成
// 「verification: 5 分、notification: 4 分」这类根本不存在的类目差价。
// 阶梯明细留给未来的 PUT/PATCH 契约扩展（已登记 coordinatorTodo）。
func newPricingDTO(p *Pricing) pricingDTO {
	return pricingDTO{
		DefaultPriceCents: p.DefaultPriceCents,
		Rules:             []pricingRuleDTO{},
		ObservationDays:   p.ObservationDays,
	}
}

// ─────────────────────────────────────────────────────────────
// 装配清单（协调者在串行收口阶段必须完成）
// ─────────────────────────────────────────────────────────────
//
//  1. `cmd/adapter/sms_admin_read.go` 提供 `SmsAdminReadRepo`（一次构造，
//     实现上面七个仓储接口中的全部方法）。
//
//  2. `buildHandlers` 里：
//
//     smsAdminRepo, err := adapter.NewSmsAdminReadRepo(db)
//     smsAdminSvc, err := sms.NewAdminReadService(sms.AdminReadDeps{
//         Accounts:  smsAdminRepo,
//         Users:     smsUserRepo,     // 复用 sms.go 的 SmsUserBriefRepo
//         Templates: smsAdminRepo,
//         Monitor:   smsAdminRepo,
//         Channels:  smsAdminRepo,
//         Routes:    smsAdminRepo,
//         Pricing:   smsAdminRepo,
//     })
//     h.smsAdminRead, err = sms.NewAdminReadHandler(sms.AdminReadHandlerDeps{
//         Service: smsAdminSvc, ClaimsFrom: claimsFromContext,
//     })
//
//  3. admin 路由组挂 `handlers.smsAdminRead.MountAdmin(r)`，并给 10 条
//     `apiRoutes` 登记 `domain "sms"` + `wired=true`。
//
//  4. `api/openapi.yaml` 里 10 个 operation 的 `x-implemented` 改为 true。
//
//  5. `cmd/api/routes.go` 的 `probe` 装配（启动期自检）也要挂一次。

// ── 短信签名与模板概览（adminGetSmsSignatureSummary / TemplateSummary）──

// SmsAuditStats 是「待审 / 通过 / 驳回 / 下线」四态计数。
//
// 签名与模板共用同一形状：两者的 `status` 都是 VARCHAR 枚举
// （draft / pending / approved / rejected / offline，见 000019 建表），
// **不是** TINYINT——写错会让计数恒为 0。
type SmsAuditStats struct {
	Pending  int64
	Approved int64
	Rejected int64
	Offline  int64
}

// SmsAuditStatsReader 是签名/模板概览的只读能力。
//
// 一个方法两个调用点（签名 / 模板）：两者的差别只有表名与是否限定
// `is_platform = false`，由实现方按 kind 区分，避免两份几乎相同的接口。
type SmsAuditStatsReader interface {
	SignatureStats(ctx context.Context) (SmsAuditStats, error)
	TemplateStats(ctx context.Context) (SmsAuditStats, error)
}

// handleMonitorTrends 处理 GET /admin/sms/monitor/trends。
//
// 参数 from/to 为 RFC3339（与 overview 同口径）。返回逐日聚合，
// **只含有数据的日期**——前端按数组长度画图，缺口由它自己补齐；
// 在 SQL 里造日期序列需要递归 CTE，代价不划算。
func (h *AdminReadHandler) handleMonitorTrends(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	from, to, terr := parseRequiredTimeRange(r)
	if terr != nil {
		errs.WriteProblem(w, r, terr)
		return
	}
	points, err := h.svc.monitor.Trends(r.Context(), from, to)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	out := make([]struct {
		Bucket      string  `json:"bucket"`
		Sent        int64   `json:"sent"`
		Success     int64   `json:"success"`
		Failed      int64   `json:"failed"`
		Blocked     int64   `json:"blocked"`
		SuccessRate float64 `json:"success_rate"`
		BlockRate   float64 `json:"block_rate"`
	}, 0, len(points))
	for _, p := range points {
		rec := struct {
			Bucket      string  `json:"bucket"`
			Sent        int64   `json:"sent"`
			Success     int64   `json:"success"`
			Failed      int64   `json:"failed"`
			Blocked     int64   `json:"blocked"`
			SuccessRate float64 `json:"success_rate"`
			BlockRate   float64 `json:"block_rate"`
		}{Bucket: p.Bucket, Sent: p.Sent, Success: p.Success, Failed: p.Failed, Blocked: p.Blocked}
		// 比率为 0 时分母保护：空日期不返回，但全 blocked 的日期 sent 可能为 0。
		if p.Sent > 0 {
			rec.SuccessRate = float64(p.Success) / float64(p.Sent)
			rec.BlockRate = float64(p.Blocked) / float64(p.Sent)
		}
		out = append(out, rec)
	}
	httpx.WriteJSON(w, http.StatusOK, struct {
		Granularity string `json:"granularity"`
		List        any    `json:"list"`
	}{Granularity: "day", List: out})
}

// handleListMonitorMessages 处理 GET /admin/sms/monitor/messages。
//
// 跨租户：管理端监控需要看到全部租户的批次。可按 user_id 与 status 过滤。
func (h *AdminReadHandler) handleListMonitorMessages(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	preq, err := httpx.ParsePage(r, 20, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	var f MonitorMessageFilter
	if raw := strings.TrimSpace(r.URL.Query().Get("user_id")); raw != "" {
		id, cerr := strconv.ParseUint(raw, 10, 64)
		if cerr != nil {
			errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed, "user_id 非法"))
			return
		}
		f.UserID = id
	}
	f.Status = strings.TrimSpace(r.URL.Query().Get("status"))

	rows, total, lerr := h.svc.monitor.Messages(r.Context(), f, preq.PageSize, preq.Offset())
	if lerr != nil {
		errs.WriteProblem(w, r, lerr)
		return
	}
	out := make([]struct {
		MessageID      string `json:"message_id"`
		UserID         string `json:"user_id"`
		Source         string `json:"source"`
		SignatureName  string `json:"signature_name"`
		ChannelName    string `json:"channel_name"`
		ContentPreview string `json:"content_preview"`
		TotalCount     int64  `json:"total_count"`
		SuccessCount   int64  `json:"success_count"`
		FailedCount    int64  `json:"failed_count"`
		BlockedCount   int64  `json:"blocked_count"`
		BillableCount  int64  `json:"billable_count"`
		CostCents      int64  `json:"cost_cents"`
		Status         string `json:"status"`
		ErrorCode      int64  `json:"error_code"`
		ErrorMessage   string `json:"error_message"`
		CreatedAt      string `json:"created_at"`
	}, 0, len(rows))
	for _, m := range rows {
		out = append(out, struct {
			MessageID      string `json:"message_id"`
			UserID         string `json:"user_id"`
			Source         string `json:"source"`
			SignatureName  string `json:"signature_name"`
			ChannelName    string `json:"channel_name"`
			ContentPreview string `json:"content_preview"`
			TotalCount     int64  `json:"total_count"`
			SuccessCount   int64  `json:"success_count"`
			FailedCount    int64  `json:"failed_count"`
			BlockedCount   int64  `json:"blocked_count"`
			BillableCount  int64  `json:"billable_count"`
			CostCents      int64  `json:"cost_cents"`
			Status         string `json:"status"`
			ErrorCode      int64  `json:"error_code"`
			ErrorMessage   string `json:"error_message"`
			CreatedAt      string `json:"created_at"`
		}{
			MessageID: m.MessageID, UserID: smsFormatID(m.UserID), Source: m.Source,
			SignatureName: m.SignatureName, ChannelName: m.ChannelName,
			ContentPreview: m.ContentPreview, TotalCount: m.TotalCount,
			SuccessCount: m.SuccessCount, FailedCount: m.FailedCount,
			BlockedCount: m.BlockedCount, BillableCount: m.BillableCount,
			CostCents: m.CostCents, Status: m.Status, ErrorCode: m.ErrorCode,
			ErrorMessage: m.ErrorMessage,
			CreatedAt:    smsTimeString(m.CreatedAt),
		})
	}
	httpx.WriteJSON(w, http.StatusOK, struct {
		List  any   `json:"list"`
		Total int64 `json:"total"`
	}{List: out, Total: total})
}

// smsTimeString 把时间格式化为 RFC3339 字符串（零值回空串）。
//
// 与 `smsFormatOptionalTime` 的区别：那个返回 `*string`（用于可空列），
// 这里返回 `string`（用于 DTO 的必填时间字段）。
func smsTimeString(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// handleGetTemplate 处理 GET /admin/sms/templates/{id}。
func (h *AdminReadHandler) handleGetTemplate(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	id, err := smsAdminPathUint64(r, "id")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	rec, err := h.svc.GetAdminTemplate(r.Context(), id)
	if err != nil {
		// 领域哨兵不能落到 PLT_INTERNAL：不存在是 404，不是服务故障。
		if errors.Is(err, ErrTemplateNotFound) {
			errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "模板不存在").WithCause(err))
			return
		}
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, rec)
}

// ── 账户详情扩展（adminGetSmsAccount 的子结构）────────────────────────────
//
// 前端账户抽屉读五个键：account / anti_abuse / smart_check / packages /
// recent_charges。原有的 `GetAccount` 只返回扁平概览，这四块全缺——
// 抽屉打开后除基本信息外都是空白。
//
// 拆成独立能力而不是塞进 `AdminAccountRepository`：这四块来自不同的表
// （账户配置 / 资源包 / 按量扣费），且只有**详情**需要；列表逐行查会让
// 一页 N 个账户变成 3N 次查询。

// SmsAntiAbuseConfig 是租户级防刷配置（`sms_accounts` 上的列）。
type SmsAntiAbuseConfig struct {
	Enabled         bool
	IntervalSec     int64
	PhoneHourLimit  int64
	PhoneDayLimit   int64
	AccountDayLimit int64
}

// SmsSmartCheckConfig 是租户级智能检查配置。
//
// `Overrides` 是该租户覆盖的阈值（原样透传 JSON），nil 表示全用平台默认。
type SmsSmartCheckConfig struct {
	Enabled   bool
	Overrides json.RawMessage
}

// SmsAccountPackage 是租户名下的一条资源包。
type SmsAccountPackage struct {
	PackageNo      string
	Name           string
	RemainingCount int64
	ExpiresAt      *time.Time
	Status         string
	Usable         bool
}

// SmsAccountCharge 是一条按量扣费记录。
type SmsAccountCharge struct {
	MessageID   string
	Quantity    int64
	AmountCents int64
	Status      string
	CreatedAt   time.Time
}

// SmsAccountDetailExtra 是账户详情的四个扩展块。
type SmsAccountDetailExtra struct {
	AntiAbuse     SmsAntiAbuseConfig
	SmartCheck    SmsSmartCheckConfig
	Packages      []SmsAccountPackage
	RecentCharges []SmsAccountCharge
}

// SmsAccountDetailReader 读账户详情的四个扩展块。
//
// **一个方法**读完四块：调用方是详情端点，分四次调用只会多三次往返，
// 且各块之间可能跨过扣费动作，出现互相矛盾的快照。
type SmsAccountDetailReader interface {
	AccountDetailExtra(ctx context.Context, userID uint64) (*SmsAccountDetailExtra, error)
}

// newAdminAccountDetailDTO 组装账户详情（五个键）。
//
// `account` 是原有的扁平概览（保住既有消费方）；其余四块来自扩展读取。
// `extra` 为 nil（未接线或读取失败）时四块输出**空值**而不是省略：
// 前端抽屉直接 `detail.packages || []`，缺键与空数组的表现相同，
// 显式输出空数组更不容易被误读成「后端没实现」。
func newAdminAccountDetailDTO(
	summary *AdminAccountSummary, extra *SmsAccountDetailExtra,
) any {
	type antiAbuseDTO struct {
		Enabled         bool  `json:"enabled"`
		IntervalSec     int64 `json:"interval_seconds"`
		PhoneHourLimit  int64 `json:"phone_hour_limit"`
		PhoneDayLimit   int64 `json:"phone_day_limit"`
		AccountDayLimit int64 `json:"account_day_limit"`
	}
	type smartCheckDTO struct {
		Enabled   bool            `json:"enabled"`
		Overrides json.RawMessage `json:"overrides"`
	}
	type packageDTO struct {
		PackageNo      string  `json:"package_no"`
		Name           string  `json:"name"`
		RemainingCount int64   `json:"remaining_count"`
		ExpiresAt      *string `json:"expires_at"`
		Status         string  `json:"status"`
		Usable         bool    `json:"usable"`
	}
	type chargeDTO struct {
		MessageID   string `json:"message_id"`
		Quantity    int64  `json:"quantity"`
		AmountCents int64  `json:"amount_cents"`
		Status      string `json:"status"`
		CreatedAt   string `json:"created_at"`
	}

	packages := make([]packageDTO, 0, 8)
	charges := make([]chargeDTO, 0, 8)
	anti := antiAbuseDTO{}
	smart := smartCheckDTO{}
	if extra != nil {
		anti = antiAbuseDTO{
			Enabled:         extra.AntiAbuse.Enabled,
			IntervalSec:     extra.AntiAbuse.IntervalSec,
			PhoneHourLimit:  extra.AntiAbuse.PhoneHourLimit,
			PhoneDayLimit:   extra.AntiAbuse.PhoneDayLimit,
			AccountDayLimit: extra.AntiAbuse.AccountDayLimit,
		}
		smart = smartCheckDTO{Enabled: extra.SmartCheck.Enabled, Overrides: extra.SmartCheck.Overrides}
		for _, p := range extra.Packages {
			packages = append(packages, packageDTO{
				PackageNo: p.PackageNo, Name: p.Name, RemainingCount: p.RemainingCount,
				ExpiresAt: smsFormatOptionalTime(p.ExpiresAt), Status: p.Status, Usable: p.Usable,
			})
		}
		for _, c := range extra.RecentCharges {
			charges = append(charges, chargeDTO{
				MessageID: c.MessageID, Quantity: c.Quantity, AmountCents: c.AmountCents,
				Status: c.Status, CreatedAt: smsTimeString(c.CreatedAt),
			})
		}
	}

	return struct {
		Account       adminAccountDTO `json:"account"`
		AntiAbuse     antiAbuseDTO    `json:"anti_abuse"`
		SmartCheck    smartCheckDTO   `json:"smart_check"`
		Packages      []packageDTO    `json:"packages"`
		RecentCharges []chargeDTO     `json:"recent_charges"`
	}{
		Account:       newAdminAccountDTO(summary),
		AntiAbuse:     anti,
		SmartCheck:    smart,
		Packages:      packages,
		RecentCharges: charges,
	}
}
