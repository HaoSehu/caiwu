package sms

// 本文件是账户（`sms_accounts`）与接入信息（`/client/sms/access_info`）的用例层。
//
// # 对应端点
//
//	GET /api/v1/client/sms/account      → clientGetSmsAccount
//	GET /api/v1/client/sms/access_info  → clientGetSmsAccessInfo
//
// # 口径（最容易混淆的一条）
//
// **条数是条数、金额是金额。** 账户概览里的 `available_messages` /
// `package_messages` / `used_messages_this_month` 是「条」，而
// `price_per_message_cents` / `balance_cents` 是「分」。`PaygAvailableMessages`
// 是把余额按单价折算成条数的**派生值**，只在（已开通按量 + 计费正常 +
// 账户未停用 + 单价 > 0）时计算，其余情况一律为 0——把一个欠费账户的
// `balance/price` 直接展示成「还能发 X 条」会让用户以为欠费不影响发送。
//
// # 与 finance 域的关系
//
// 现金余额属于 finance 域。本域**不 import finance**，只声明消费方接口
// `BalanceReader`，由 `cmd/` 注入（适配器对 `finance_accounts` 做只读投影）。
// 读余额失败必须冒泡成 500——把失败吞成 0 会让用户看到「余额 0」并反复充值。
//
// # 账户不存在
//
// 未开通短信时 `sms_accounts` 没有行。**不伪造一个 0 余额的账户**：
// 返回 404 + 明确说明「尚未开通」，否则用户无法区分「没买过」与
// 「买了但余额/余量被清零」。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ─────────────────────────────────────────────────────────────
// 仓储契约
// ─────────────────────────────────────────────────────────────

// AccountRepository 是短信账户的只读持久化契约。
//
// 本批只做只读：账户的开通/停用/改配置属于管理端批次，不在本文件。
type AccountRepository interface {
	// GetByUser 按租户读账户；无行时返回 `ErrAccountNotFound`
	// （**不要**返回 (nil, nil)，也不要把 sql.ErrNoRows 原样透出）。
	GetByUser(ctx context.Context, userID uint64) (*Account, error)
	// PackageSummary 聚合该租户的资源包可用余量（条数）。
	//
	// 口径与旧库 `SmsPackageService::summaryForUser` 一致：
	// 仅统计 `status='active'`、`expires_at > now`、`remaining_count > 0` 的包。
	PackageSummary(ctx context.Context, userID uint64, now time.Time) (PackageSummary, error)
	// MonthPaygUsage 统计 [monthStart, ∞) 内按量扣费条数之和
	// （`sms_payg_charges` 中 status ∈ charged / waived）。
	MonthPaygUsage(ctx context.Context, userID uint64, monthStart time.Time) (int64, error)
	// ResolveUnitPriceCents 解析对 `quantity` 条生效的单价（分/条）。
	//
	// 优先级与旧库 `SmsPackageService::resolveUnitPriceCents` 一致：
	// 租户专属规则 > 全局阶梯（min_count <= quantity）> 0（无规则）。
	// 无规则时返回 (0, nil)——「没配价格」不是故障。
	ResolveUnitPriceCents(ctx context.Context, userID uint64, quantity int64, now time.Time) (int64, error)
}

// BalanceReader 是现金余额的**只读**消费方契约（finance 域实现，装配层注入）。
//
// 返回可用余额（分）。账户不存在时由实现决定（返回 0 即可——
// 「还没有现金账户」等价于「余额 0」，与「读取失败」是两回事）。
type BalanceReader interface {
	AvailableCents(ctx context.Context, userID uint64) (int64, error)
}

// ─────────────────────────────────────────────────────────────
// 服务
// ─────────────────────────────────────────────────────────────

// AccountService 是账户概览用例层。
type AccountService struct {
	repo     AccountRepository
	balances BalanceReader
	clock    func() time.Time
}

// NewAccountService 构造服务。
//
// **fail-closed**：任一依赖为 nil 直接拒绝，而不是等第一个请求才 panic。
// 漏注入属于装配错误，必须在启动阶段暴露。
func NewAccountService(repo AccountRepository, balances BalanceReader, clock func() time.Time) (*AccountService, error) {
	if repo == nil {
		return nil, errors.New("sms: AccountRepository 不能为 nil（服务装配缺失）")
	}
	if balances == nil {
		return nil, errors.New("sms: BalanceReader 不能为 nil（概览需要现金余额）")
	}
	if clock == nil {
		clock = time.Now
	}
	return &AccountService{repo: repo, balances: balances, clock: clock}, nil
}

// Get 读取当前租户的短信账户（不含聚合读数）。
func (s *AccountService) Get(ctx context.Context, userID uint64) (*Account, error) {
	if userID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "用户 ID 不能为 0")
	}
	acc, err := s.repo.GetByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	if acc == nil {
		// 仓储契约要求无行返回哨兵；这里再兜一次 nil，
		// 否则调用方会在下一跳解引用 panic（错误被推迟到别处）。
		return nil, ErrAccountNotFound
	}
	return acc, nil
}

// Overview 汇总账户概览（账户 + 资源包余量 + 本月按量 + 单价 + 现金余额）。
//
// 四个读数分别来自四张表/域；任何一个失败都整体失败（不返回部分结果）：
// 半套数据会让「余额 0 但余量 500」这类假象被当成真实状态。
func (s *AccountService) Overview(ctx context.Context, userID uint64) (*AccountOverview, error) {
	acc, err := s.Get(ctx, userID)
	if err != nil {
		return nil, err
	}

	now := s.clock().UTC()
	// 账单月口径按 UTC 月初：库里的 DATETIME(3) 全部按 UTC 存储，
	// 用本地时区算月初会让月末/月初的扣费落到错误的月份。
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)

	pkg, err := s.repo.PackageSummary(ctx, userID, now)
	if err != nil {
		return nil, fmt.Errorf("sms: 汇总资源包余量失败: %w", err)
	}
	if pkg.AvailableRemaining < 0 {
		return nil, errs.Newf(errs.CodePLTInternal,
			"资源包可用余量为负（%d），数据或仓储适配器异常，需人工核查", pkg.AvailableRemaining)
	}

	used, err := s.repo.MonthPaygUsage(ctx, userID, monthStart)
	if err != nil {
		return nil, fmt.Errorf("sms: 统计本月按量扣费失败: %w", err)
	}
	if used < 0 {
		return nil, errs.Newf(errs.CodePLTInternal,
			"本月按量条数为负（%d），数据或仓储适配器异常，需人工核查", used)
	}

	price, err := s.repo.ResolveUnitPriceCents(ctx, userID, 1, now)
	if err != nil {
		return nil, fmt.Errorf("sms: 解析单价失败: %w", err)
	}
	if price < 0 {
		return nil, errs.Newf(errs.CodePLTInternal,
			"单价为负（%d），数据异常，需人工核查", price)
	}

	balance, err := s.balances.AvailableCents(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("sms: 读取现金余额失败: %w", err)
	}

	paygAvailable := paygAvailableMessages(acc, price, balance)

	return &AccountOverview{
		Account:               acc,
		PackageMessages:       pkg.AvailableRemaining,
		PaygAvailableMessages: paygAvailable,
		AvailableMessages:     pkg.AvailableRemaining + paygAvailable,
		UsedMessagesThisMonth: used,
		PricePerMessageCents:  price,
		BalanceCents:          balance,
	}, nil
}

// paygAvailableMessages 把现金余额按单价折算成「还能发多少条」。
//
// 四个前提**缺一不可**，任一不成立一律返回 0：
//  1. 已开通按量（`PaygEnabled`）；
//  2. 计费状态正常（`ok`）——欠费时按量已停；
//  3. 账户未停用（`active`）；
//  4. 单价 > 0（没配价格时除法没有意义）。
//
// 抽成包级函数是为了让管理端账户列表（`AdminReadService`）复用**同一份**
// 判据：管理端列表里「还能发 X 条」与会员端账户页若各写一份，迟早会在
// 「欠费但余额为正」这类边界上给出两个数字，运营与客户对账时互相打脸。
//
// 返回的是**条数**，入参 `price` / `balance` 是**分**：这是本域唯一允许
// 让两套量纲相遇的地方，且只做除法（不做加减）。
func paygAvailableMessages(acc *Account, price, balance int64) int64 {
	if acc == nil || !acc.PaygEnabled ||
		acc.BillingStatus != BillingStatusOK ||
		acc.Status != AccountStatusActive ||
		price <= 0 || balance <= 0 {
		return 0
	}
	return balance / price
}

// ─────────────────────────────────────────────────────────────
// 接入信息
// ─────────────────────────────────────────────────────────────

// 接入信息的固定值。
const (
	// SignatureAlgorithm 是开放 API 的签名算法标识（契约里是 const）。
	SignatureAlgorithm = "CAIWU-HMAC-SHA256"

	// DefaultAPIBase 是未显式配置时的开放 API 根地址。
	//
	// 与 `errs.ProblemTypeBase` 的 `api.caiwu.example` 同一主机口径；
	// 生产部署由装配层用真实域名覆盖。
	DefaultAPIBase = "https://api.caiwu.example"

	// DefaultDocsURL 是开放 API 文档地址（未配置时）。
	DefaultDocsURL = "https://api.caiwu.example/client/api-docs"
)

// smsScopes 是短信模块在开放 API 上使用的 scope 清单。
//
// 与 `/open/sms/*` 的契约描述一致（`sms:read` 读、`sms:send` 发）。
//
// TODO(contract): `ApiKeyScope` 的枚举写的是 `sms:write`，而开放 API 端点
// 的 description 写的是 `sms:send`。两者需在契约层统一；本实现按端点
// description（实际鉴权口径）返回 `sms:send`。
var smsScopes = []string{"sms:read", "sms:send"}

// AccessInfo 是接入信息（`GET /client/sms/access_info` 的领域视图）。
//
// 只读，**不含任何密钥明文**：密钥的创建/查看/重置在 API 密钥页完成，
// 短信模块不复制这条链路。
type AccessInfo struct {
	APIBase            string
	SignatureAlgorithm string
	AvailableScopes    []string
	DocsURL            string
}

// AccessInfoConfig 是接入信息的可配置项。
type AccessInfoConfig struct {
	// APIBase 开放 API 根地址；空时用 DefaultAPIBase。
	APIBase string
	// DocsURL 文档地址；空时用 DefaultDocsURL。
	DocsURL string
}

// AccessInfoService 提供接入信息。
type AccessInfoService struct {
	cfg AccessInfoConfig
}

// NewAccessInfoService 构造接入信息服务；空配置回落到默认值。
//
// 这里对空配置宽容而非常规的 fail-closed：它是**只读展示**配置，
// 缺失时给出平台默认值不会造成资金或权限风险；而依赖（仓储/claims）
// 缺失才是装配错误，由 Handler 构造器把关。
func NewAccessInfoService(cfg AccessInfoConfig) *AccessInfoService {
	if cfg.APIBase == "" {
		cfg.APIBase = DefaultAPIBase
	}
	if cfg.DocsURL == "" {
		cfg.DocsURL = DefaultDocsURL
	}
	return &AccessInfoService{cfg: cfg}
}

// Get 返回接入信息。
func (s *AccessInfoService) Get(context.Context, uint64) (*AccessInfo, error) {
	if s == nil {
		return nil, errors.New("sms: AccessInfoService 未初始化")
	}
	scopes := make([]string, len(smsScopes))
	copy(scopes, smsScopes)
	return &AccessInfo{
		APIBase:            s.cfg.APIBase,
		SignatureAlgorithm: SignatureAlgorithm,
		AvailableScopes:    scopes,
		DocsURL:            s.cfg.DocsURL,
	}, nil
}

// ─────────────────────────────────────────────────────────────
// HTTP 层
// ─────────────────────────────────────────────────────────────

// handleClientAccount 处理 GET /client/sms/account。
func (h *Handler) handleClientAccount(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}

	ov, err := h.accounts.Overview(r.Context(), userID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAccountDTO(ov))
}

// handleClientAccessInfo 处理 GET /client/sms/access_info。
func (h *Handler) handleClientAccessInfo(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}

	info, err := h.accessInfo.Get(r.Context(), userID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAccessInfoDTO(info))
}

// ─────────────────────────────────────────────────────────────
// 响应映射
// ─────────────────────────────────────────────────────────────

// accountDTO 是账户概览的对外表示（对应 schema `SmsAccount`）。
//
// 字段与契约逐字对应，**不夹带**内部字段：
//   - `notify_email`（PII）、`pricing_rule_id`、`allow_*` 开关不下发；
//   - `observation_ends_at` 为 nil 时输出 null。
//
// `created_at` 在库里可空（历史 ETL 行）；nil 时输出 null，与工单等
// 既有实现一致（空值用 null，不伪造时间）。
type accountDTO struct {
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
}

// newAccountDTO 把领域概览映射为响应 DTO。
//
// `billing_status` 按领域真源输出 `ok / insufficient`（见 `AccountOverview`
// 的 TODO(contract)：契约枚举 `active/suspended/observation` 待对齐）。
//
// 这是**纯搬运**：观察期已过的历史值原样输出、账户停用也不改写状态——
// 语义判断留给客户端展示，服务端不替它「修正」数据。
func newAccountDTO(ov *AccountOverview) accountDTO {
	acc := ov.Account
	return accountDTO{
		UserID:                smsFormatID(acc.UserID),
		PaygEnabled:           acc.PaygEnabled,
		BillingStatus:         string(acc.BillingStatus),
		ObservationEndsAt:     smsFormatOptionalTime(acc.ObservationUntil),
		AvailableMessages:     ov.AvailableMessages,
		PackageMessages:       ov.PackageMessages,
		UsedMessagesThisMonth: ov.UsedMessagesThisMonth,
		PricePerMessageCents:  ov.PricePerMessageCents,
		BalanceCents:          ov.BalanceCents,
		CreatedAt:             smsFormatOptionalTime(acc.CreatedAt),
	}
}

// accessInfoDTO 是接入信息的对外表示（对应 schema `SmsAccessInfo`）。
type accessInfoDTO struct {
	APIBase            string   `json:"api_base"`
	SignatureAlgorithm string   `json:"signature_algorithm"`
	AvailableScopes    []string `json:"available_scopes"`
	DocsURL            string   `json:"docs_url"`
}

// newAccessInfoDTO 映射接入信息。
func newAccessInfoDTO(info *AccessInfo) accessInfoDTO {
	scopes := info.AvailableScopes
	if scopes == nil {
		scopes = []string{} // 序列化为 [] 而不是 null
	}
	return accessInfoDTO{
		APIBase:            info.APIBase,
		SignatureAlgorithm: info.SignatureAlgorithm,
		AvailableScopes:    scopes,
		DocsURL:            info.DocsURL,
	}
}
