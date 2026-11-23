// 本文件是 finance 域的 HTTP 适配层。
//
// 职责边界（《重构任务文档》第二节）：**解析请求 → 调服务 → 写响应**。
// 这里不出现账务规则、不访问仓储、不拼 SQL；余额是否充足、事件类型是否合规、
// 分页归一化都由域服务完成，本层只做传输层映射。
//
// 契约依据：docs/API-DESIGN.md §1
//   - 路由挂载在 `/api/v1` 下：`/client/finance/*`、`/admin/finance/*`
//   - 成功：直接返回数据或 {data, meta, links}（httpx.NewPage）
//   - 错误：RFC 9457 application/problem+json（统一经 errs.WriteProblem）
//   - **不用 code=0 信封**
//   - 金额一律 int64 分，JSON 里保持整数（不转字符串、不转 float）
//   - ID 对外用字符串（避免 JS 精度丢失），内部仍是 uint64
//
// # 身份边界（本文件最重要的一条）
//
// client 端的用户身份**只**来自鉴权中间件写入 context 的 claims，
// **绝不接受** `user_id` 查询参数——否则任何已登录用户都能读他人余额与流水。
// 请求里出现 `user_id` 一律 422（明确拒绝，而不是静默忽略：静默忽略会让
// 「筛选没生效」变成难查的线上问题）。claims 缺失时返回 401，不得返回 500，
// 也不得把 userID 回退成 0（0 在服务层会被当成「系统」）。
//
// claims 访问器由装配层注入（签名与 `authz.ClaimsFrom(ctx)` 一致）：
// 该函数目前在 `platform/authz` 尚未提供（见 docs/design/p1/BILLING-LIFECYCLE.md §7.3），
// 且本批次不得改动 platform 层。注入还让本包可被单测替身驱动。
package finance

import (
	"context"
	"errors"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

const (
	// clientLedgerDefaultPageSize 是客户端流水的默认每页条数（API-DESIGN §1.2：client 15）。
	clientLedgerDefaultPageSize = 15
	// adminLedgerDefaultPageSize 是管理端流水的默认每页条数（API-DESIGN §1.2：admin 20）。
	adminLedgerDefaultPageSize = 20

	// fieldUserID 是用户 ID 的查询参数名。
	//
	// client 端出现该参数一律拒绝；admin 端用它跨用户筛选。
	fieldUserID = "user_id"

	// maxAccountTypeLen / maxSourceTypeLen 是过滤条件字符串的长度上限。
	// 只做边界约束，不做枚举白名单：account_type 的取值由域层定义，
	// 仓储对未知类型返回空集（而不是错误），新增类型不需要改本文件。
	maxAccountTypeLen = 32
	maxSourceTypeLen  = 64

	// maxPageParam 是 page 的上界。
	//
	// Offset 是 `(page-1)*page_size` 的整数乘法。若放任 page 取到上限，
	// 乘法可能溢出成负数，SQL OFFSET 直接报错或返回错误数据。
	// 取 (MaxInt32 / MaxQueryLimit) + 1，保证乘积不溢出 int32。
	maxPageParam = math.MaxInt32/MaxQueryLimit + 1
)

// accountTypePattern 是 account_type 过滤条件的字符集约束。
var accountTypePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// LedgerQueryReader 是流水查询能力（本层需要的**只读**子集）。
//
// 单独定义接口而不是直接持有 *LedgerQueryService：
//   - 单测可用替身驱动，不需要构造仓储；
//   - 暴露面只在本文件可见，域实现变化不会穿透到装配层。
type LedgerQueryReader interface {
	ServiceLedgerReader
	// QueryClient 强制以 userID 限定范围（用户端）。
	QueryClient(ctx context.Context, userID uint64, q *LedgerQuery) ([]LedgerEntry, int64, error)
	// QueryAdmin 可跨用户查询（管理端）。
	QueryAdmin(ctx context.Context, q *LedgerQuery) ([]LedgerEntry, int64, error)
}

// 编译期断言：域服务满足本层定义的两个能力接口。
var (
	_ LedgerQueryReader = (*LedgerQueryService)(nil)
	_ AccountReader     = (*AccountService)(nil)
)

// HandlerDeps 是 HTTP 层的依赖集合。
//
// 全部字段**必须非 nil**：资金链路上缺任何一环都应启动失败，而不是运行时降级。
// 字段类型是接口而非具体实现，便于接入替身与后续替换。
type HandlerDeps struct {
	// Stuck 滞留支付查询。**可为 nil**：它是运维能力，未接线时
	// stuck_payments 端点不挂载，不影响余额/流水等核心读路径。
	Stuck *StuckPaymentService
	// NewCustomers 新客户日报；**可为 nil**，同上。
	NewCustomers *NewCustomerReportService
	// ReferralWithdrawals 推荐提现审批队列；**可为 nil**，同上——
	// 未接线时列表端点返回 404（明确的「还没接」），而不是 200 空列表。
	ReferralWithdrawals *ReferralWithdrawalService
	// ReferralWithdrawalActions 推荐提现写动作（当前只有打款确认）；**可为 nil**，
	// 未接线时对应端点返回 404。三个需要改推荐账户余额的动作（approve/reject/
	// payment_failures）因缺 `referral_accounts` 表未实现，见该端点文件头。
	ReferralWithdrawalActions *ReferralWithdrawalActionService
	// StuckReplay 滞留回补的按 id 重放；**可为 nil**，未接线时该端点保持
	// 「路径不存在」（见 MountAdminFinanceWrites）。
	StuckReplay *StuckReplayService
	// Adjustments 是手工调账执行器；**可为 nil**，未接线时端点返回 501。
	Adjustments *AdjustmentExecutor
	// Accounts 提供余额读取（finance.AccountReader）。
	Accounts AccountReader
	// Ledger 提供流水查询（本文件定义的 LedgerQueryReader）。
	Ledger LedgerQueryReader
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入 authz.ClaimsFrom）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是 finance 域的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewHandler 构造。
type Handler struct {
	accounts   AccountReader
	ledger     LedgerQueryReader
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
	// stuck 是滞留支付查询；nil 表示未接线，相关路由不挂载（404 而非 500）。
	stuck *StuckPaymentService
	// newCustomers 是新客户日报；nil 时端点返回 404。
	newCustomers *NewCustomerReportService
	// referralWithdrawals 是推荐提现审批队列；nil 时端点返回 404。
	referralWithdrawals *ReferralWithdrawalService
	// referralWithdrawalActions 是推荐提现写动作；nil 时端点返回 404。
	referralWithdrawalActions *ReferralWithdrawalActionService
	// stuckReplay 是滞留回补的按 id 重放；nil 时路由不挂载（见 MountAdminFinanceWrites）。
	stuckReplay *StuckReplayService
	// adjustments 是手工调账执行器；nil 时端点返回 501（装配缺口）。
	adjustments *AdjustmentExecutor
}

// NewHandler 构造 Handler；任一依赖为 nil 即拒绝（fail-closed）。
//
// 漏注入属于装配错误，必须在启动阶段暴露，而不是等第一个请求才 panic。
func NewHandler(deps HandlerDeps) (*Handler, error) {
	switch {
	case deps.Accounts == nil:
		return nil, errors.New("finance: HandlerDeps.Accounts 不能为 nil（handler 装配缺失）")
	case deps.Ledger == nil:
		return nil, errors.New("finance: HandlerDeps.Ledger 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errors.New("finance: HandlerDeps.ClaimsFrom 不能为 nil（否则无法取当前用户）")
	}
	return &Handler{
		accounts:                  deps.Accounts,
		ledger:                    deps.Ledger,
		claimsFrom:                deps.ClaimsFrom,
		stuck:                     deps.Stuck,
		newCustomers:              deps.NewCustomers,
		referralWithdrawals:       deps.ReferralWithdrawals,
		referralWithdrawalActions: deps.ReferralWithdrawalActions,
		stuckReplay:               deps.StuckReplay,
		adjustments:               deps.Adjustments,
	}, nil
}

// SetAdjustments 在构造后补装手工调账执行器。
//
// 晚绑定的理由与 SetStuckReplay 相同：执行器依赖账户服务与账本写入，
// 两者都在 NewHandler 之后才构造完成。只允许装配一次。
func (h *Handler) SetAdjustments(exec *AdjustmentExecutor) error {
	if h == nil {
		return errors.New("finance: Handler 为 nil")
	}
	if exec == nil {
		return errors.New("finance: AdjustmentExecutor 不能为 nil")
	}
	if h.adjustments != nil {
		return errors.New("finance: 手工调账执行器已装配，不允许重复改写")
	}
	h.adjustments = exec
	return nil
}

// SetStuckReplay 在构造后补装滞留回放能力。
//
// # 为什么要晚绑定
//
// 重放依赖余额回补通道（`BalanceBridge`），而后者的构造又依赖账户、台账、
// 批次记录器——整条链在装配函数里位于 `NewHandler` 之后。用 Option 只能
// 在构造时一次性给定，拿不到那时还不存在的通道。
//
// 只允许装配一次：重复写入会让两个重放实现混用（表现为「重放成功但余额
// 没回来」）。
func (h *Handler) SetStuckReplay(svc *StuckReplayService) error {
	if h == nil {
		return errors.New("finance: Handler 为 nil")
	}
	if svc == nil {
		return errors.New("finance: StuckReplayService 不能为 nil")
	}
	if h.stuckReplay != nil {
		return errors.New("finance: 滞留回放已装配，不允许重复改写")
	}
	h.stuckReplay = svc
	return nil
}

// MountClient 注册客户端路由（装配层负责套 `requireAuth(manager, authz.TypClient)`）。
//
// 路径相对 `/api/v1` 挂载点，即最终为 `/api/v1/client/finance/*`。
func (h *Handler) MountClient(r chi.Router) {
	r.Get("/client/finance/balance", h.handleClientBalance)
	r.Get("/client/finance/ledger", h.handleClientLedger)
	r.Get("/client/finance/services/{serviceId}/ledger", h.handleServiceLedger)
}

// MountAdmin 注册管理端路由（装配层负责套 `requireAuth(manager, authz.TypAdmin)`）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/finance/ledger", h.handleAdminLedger)
	if h.stuck != nil {
		r.Get("/admin/finance/stuck_payments", h.handleAdminListStuckPayments)
	}
	// 日报始终注册：未接线时返回明确的「尚未接线」，而不是 404——
	// 后者会让调用方以为路径写错。
	r.Get("/admin/finance/reports/new_customer_daily", h.handleAdminNewCustomerDaily)
}

// MountAdminReferralWithdrawals 注册推荐提现审批队列（`/admin/referral_withdrawals`）。
//
// **刻意不并入 MountAdmin**：`cmd/api` 的 `verifyRouteTable` 会双向核对
// 「chi 注册的路由」与 `apiRoutes` 表，**任一方向不匹配都会在启动期 panic**。
// 本批不得修改 `cmd/api/routes.go`，因此路由表里还没有这一条；若现在就在
// MountAdmin 里注册，整台服务起不来。
//
// 协调者收口时三处一起改（缺任一处都会失败，这是有意的）：
//  1. `cmd/api/routes.go` 的 `apiRoutes` 增加**两条**（不是一条）：
//     `{http.MethodGet, "/admin/referral_withdrawals", authAdmin, "finance", true, ""}`
//     `{http.MethodPost, "/admin/referral_withdrawals/{id}/payment_confirmations", authAdmin, "finance", true, ""}`
//     且 `buildHandlers` 里 `finance.NewHandler(HandlerDeps{...})` 注入
//     `ReferralWithdrawals: <只读列表服务>` 与
//     `ReferralWithdrawalActions: <打款确认服务>`（两者都**不校验 nil**，
//     漏注入不会启动失败，只在请求时 404——必须靠路由表与测试兜住）。
//  2. `mountAPIRoutes` 的管理端分组里调用 `handlers.finance.MountAdminReferralWithdrawals(r)`
//  3. `probeCovered` 里同样调用一次（否则路由会被 `registerLeftovers` 兜成 503）
//
// ⚠️ **两条路由必须同批进表**：`referralWithdrawalActions` 非 nil 时本方法会
// 注册 POST 那条，而 `apiRoutes` 少了它 `verifyRouteTable` 会 panic
// 「已注册但不在 apiRoutes 表中」。装配了服务却没加表行 = 服务起不来。
//
// 装配层负责套 `requireAuth(manager, authz.TypAdmin)`；本方法只挂路径。
//
// 打款确认注册条件：`referralWithdrawalActions` 非 nil 才挂——未装配时保持
// 「路径不存在」，避免一个永远 404「尚未接线」的写端点被写进路由表。
//
// approve / reject / payment_failures 因缺 `referral_accounts` 表未实现
// （见 `referral_withdrawal_action.go` 文件头），在表落地前不得挂载——
// 挂了就只能返回 501/500，比不挂更难排查。
func (h *Handler) MountAdminReferralWithdrawals(r chi.Router) {
	r.Get("/admin/referral_withdrawals", h.handleAdminListReferralWithdrawals)
	if h.referralWithdrawalActions != nil {
		r.Post("/admin/referral_withdrawals/{id}/payment_confirmations",
			h.handleAdminConfirmReferralWithdrawalPayment)
		r.Post("/admin/referral_withdrawals/{id}/approve",
			h.handleAdminApproveReferralWithdrawal)
		r.Post("/admin/referral_withdrawals/{id}/reject",
			h.handleAdminRejectReferralWithdrawal)
		r.Post("/admin/referral_withdrawals/{id}/payment_failures",
			h.handleAdminFailReferralWithdrawalPayment)
	}
}

// Routes 返回包含本域全部路由的子路由器。
//
// 生产装配应分别调用 MountClient / MountAdmin，以便套不同的 requireAuth；
// Routes 主要用于测试，或整域一次性挂载的场景。**不要**与 MountClient /
// MountAdmin 同时挂到同一个 router 上（chi 会因重复路径 panic）。
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountClient(r)
	h.MountAdmin(r)
	return r
}

// ── 客户端 ──────────────────────────────────────────────────────────────

// handleClientBalance 处理 GET /client/finance/balance。
//
// 用户身份只来自 claims；currency 缺省 CNY（当前唯一支持的币种）。
// 账户不存在返回 404 而不是伪造一个 0 余额：账户缺失说明初始化链路有问题，
// 静默返回 0 会让「钱去哪了」无从排查。
func (h *Handler) handleClientBalance(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.clientUserID(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	currency, err := parseCurrency(r.URL.Query().Get("currency"))
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	acc, err := h.accounts.Get(ctx, userID, currency)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newBalanceDTO(acc))
}

// handleClientLedger 处理 GET /client/finance/ledger。
//
// 分页用统一的 page/page_size；过滤条件见 parseLedgerQuery。
// 排序固定由仓储决定（时间倒序），因此不接受 sort 参数——传了会被
// ParsePage 以「不支持的排序字段」拒绝，而不是假装生效。
func (h *Handler) handleClientLedger(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.clientUserID(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	// 显式拒绝而不是忽略：静默忽略会让客户端误以为筛选生效。
	if raw := strings.TrimSpace(r.URL.Query().Get(fieldUserID)); raw != "" {
		h.writeError(w, r, errs.New(errs.CodePLTValidationFailed,
			"client 端不接受 user_id，用户身份由访问令牌确定").
			WithFields(errs.FieldError{Field: fieldUserID, Message: "该参数仅管理端可用"}))
		return
	}

	page, err := httpx.ParsePage(r, clientLedgerDefaultPageSize, nil)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	page = clampPage(page)

	q, err := parseLedgerQuery(r, page)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	// QueryClient 会再次强制覆盖 q.UserID，双保险防越权。
	entries, total, err := h.ledger.QueryClient(ctx, userID, q)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	items := make([]ledgerEntryDTO, 0, len(entries))
	for i := range entries {
		items = append(items, newLedgerEntryDTO(&entries[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, pageTotal(total), items, r))
}

// ── 管理端 ──────────────────────────────────────────────────────────────

// handleAdminLedger 处理 GET /admin/finance/ledger（全站流水）。
//
// 与 client 端的差异：`user_id` 可选，缺省表示**不限用户**（Q4 的
// ack_pending / 对账差异只能靠这个入口核查）。
func (h *Handler) handleAdminLedger(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}

	page, err := httpx.ParsePage(r, adminLedgerDefaultPageSize, nil)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	page = clampPage(page)

	q, err := parseLedgerQuery(r, page)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if raw := strings.TrimSpace(r.URL.Query().Get(fieldUserID)); raw != "" {
		userID, perr := positiveUint64(raw, fieldUserID)
		if perr != nil {
			h.writeError(w, r, perr)
			return
		}
		q.UserID = userID
	}

	entries, total, err := h.ledger.QueryAdmin(ctx, q)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	items := make([]adminLedgerEntryDTO, 0, len(entries))
	for i := range entries {
		items = append(items, newAdminLedgerEntryDTO(&entries[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, pageTotal(total), items, r))
}

// ── 身份 ────────────────────────────────────────────────────────────────

// claims 读取中间件写入的 claims；缺失即 401（不是 500、也不是匿名放行）。
func (h *Handler) claims(ctx context.Context) (*authz.Claims, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return nil, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	return c, nil
}

// clientUserID 返回 client 端当前用户 ID。
//
// 先校验令牌端（防止装配层漏套中间件时 admin 令牌混入），
// 再解析 subject。解析失败一律 403——**不得回退到 0**。
func (h *Handler) clientUserID(ctx context.Context) (uint64, error) {
	c, err := h.claims(ctx)
	if err != nil {
		return 0, err
	}
	if terr := authz.RequireType(c, authz.TypClient); terr != nil {
		return 0, terr
	}
	return subjectID(c)
}

// requireAdmin 校验管理端令牌；handler 不在响应里使用管理员 ID（无需审计主体）。
func (h *Handler) requireAdmin(ctx context.Context) error {
	c, err := h.claims(ctx)
	if err != nil {
		return err
	}
	return authz.RequireType(c, authz.TypAdmin)
}

// claimsSubjectID 返回管理端当前管理员 ID（写操作的审计主体）。
//
// 与 `clientUserID` 的区别只在令牌端：这里要求 admin。校验顺序同样是
// 「先令牌端、再解析 subject」——装配层漏套中间件时 client 令牌混入必须
// 被挡住，而不是被当成一个合法的管理员 ID（那等于提权）。
func (h *Handler) claimsSubjectID(ctx context.Context) (uint64, error) {
	c, err := h.claims(ctx)
	if err != nil {
		return 0, err
	}
	if terr := authz.RequireType(c, authz.TypAdmin); terr != nil {
		return 0, terr
	}
	return subjectID(c)
}

// subjectID 把 claims.sub 解析为 uint64 用户 ID。
func subjectID(c *authz.Claims) (uint64, error) {
	id, err := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if err != nil || id == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的用户 ID")
	}
	return id, nil
}

// ── 请求解析 ────────────────────────────────────────────────────────────

// parseLedgerQuery 解析流水查询的**公共**过滤条件（不含身份）。
//
// 这里只做语法与边界校验；语义校验（时间区间、事件类型白名单）在服务层
// 仍会再做一次——本层提前做只为把错误定位到具体字段。
func parseLedgerQuery(r *http.Request, page httpx.PageRequest) (*LedgerQuery, error) {
	query := r.URL.Query()
	q := &LedgerQuery{
		Limit:  page.PageSize,
		Offset: page.Offset(),
	}

	if raw := strings.TrimSpace(query.Get("account_type")); raw != "" {
		if len(raw) > maxAccountTypeLen || !accountTypePattern.MatchString(raw) {
			return nil, invalidField("account_type", "格式非法")
		}
		q.AccountType = raw
	}

	if raw := strings.TrimSpace(query.Get("event_type")); raw != "" {
		et := EventType(raw)
		if !et.Valid() {
			return nil, invalidField("event_type", "未登记的事件类型")
		}
		q.EventType = et
	}

	if raw := strings.TrimSpace(query.Get("source_type")); raw != "" {
		if len(raw) > maxSourceTypeLen {
			return nil, invalidField("source_type", "长度超出上限")
		}
		q.SourceType = raw
	}

	if raw := strings.TrimSpace(query.Get("source_id")); raw != "" {
		id, err := positiveUint64(raw, "source_id")
		if err != nil {
			return nil, err
		}
		q.SourceID = &id
	}

	from, err := parseOptionalTime(query.Get("from"), "from")
	if err != nil {
		return nil, err
	}
	to, err := parseOptionalTime(query.Get("to"), "to")
	if err != nil {
		return nil, err
	}
	q.From, q.To = from, to

	// 提前给出字段级错误：服务层的 FIN_AMOUNT_INVALID 对时间区间语义不准。
	if from != nil && to != nil && from.After(*to) {
		return nil, invalidField("from", "必须不晚于 to")
	}
	return q, nil
}

// parseCurrency 解析可选的 currency 参数（缺省 CNY）。
func parseCurrency(raw string) (Currency, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return CurrencyCNY, nil
	}
	c := Currency(raw)
	if !c.Valid() {
		return "", invalidField("currency", "只支持 CNY")
	}
	return c, nil
}

// parseOptionalTime 解析 RFC 3339 时间参数（空串表示不过滤）。
func parseOptionalTime(raw, field string) (*time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, invalidField(field, "必须是 RFC 3339 时间")
	}
	return &t, nil
}

// positiveUint64 解析正整数 ID。
func positiveUint64(raw, field string) (uint64, error) {
	v, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil || v == 0 {
		return 0, invalidField(field, "必须是正整数")
	}
	return v, nil
}

// invalidField 构造字段级 422 错误。
func invalidField(field, msg string) error {
	return errs.Newf(errs.CodePLTValidationFailed, "%s：%s", field, msg).
		WithFields(errs.FieldError{Field: field, Message: msg})
}

// clampPage 限制 page 上界，避免 `(page-1)*size` 溢出。
func clampPage(p httpx.PageRequest) httpx.PageRequest {
	if p.Page > maxPageParam {
		p.Page = maxPageParam
	}
	return p
}

// pageTotal 把 int64 总数安全收敛到 httpx.NewPage 的 int 入参。
func pageTotal(total int64) int {
	if total < 0 {
		return 0
	}
	if total > math.MaxInt32 {
		return math.MaxInt32
	}
	return int(total)
}

// ── 错误映射 ────────────────────────────────────────────────────────────

// writeError 把服务层错误映射为 RFC 9457 problem+json。
//
// 顺序：
//  1. 业务错误（errs.As 命中）按其错误码原样输出；
//  2. 域哨兵「账户不存在」→ 404（错误码表暂无专属 FIN 码，用通用 PLT_NOT_FOUND）；
//  3. 域哨兵「推荐提现单不存在」→ 404（同理；管理端全站视图下「不存在」与
//     「不是你的」同形，不区分才能避免把提现单 ID 变成可枚举资源）；
//  4. 其余一律交给 errs.From 归一为 PLT_INTERNAL（detail 不对外泄露）。
//
// 手写错误 JSON 是禁止的——所有出口都经 errs.WriteProblem。
func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	if errors.Is(err, ErrAccountNotFound) {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "资金账户不存在（可能尚未初始化）"))
		return
	}
	if errors.Is(err, ErrReferralWithdrawalNotFound) {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "推荐提现单不存在"))
		return
	}
	// 滞留记录不存在 → 404。重放接口按 id 定位，路径 ID 写错必须与
	// 「已闭环（409）」区分：前者让调用方去核对 ID，后者让它去刷新状态。
	if errors.Is(err, ErrPendingRestoreNotFound) {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "滞留回补记录不存在"))
		return
	}
	if errors.Is(err, ErrPendingRestoreAlreadyReplayed) {
		errs.WriteProblem(w, r, errs.New(errs.CodeFINConcurrentModified,
			"该滞留记录已闭环（可能已被其他管理员重放），请刷新后核对回补结果"))
		return
	}
	errs.WriteProblem(w, r, errs.From(err))
}

// ── 响应 DTO 与映射 ─────────────────────────────────────────────────────
//
// 与域模型分开：只暴露该暴露的字段。
//   - 金额一律 int64（整数分），不字符串化、不转 float（红线）
//   - ID 对外是字符串（API-DESIGN §1.1：避免 JS 大整数精度问题）
//   - 空字符串统一输出 null（API-DESIGN §1.1：空值用 null）

// balanceDTO 是余额的对外表示。
//
// **不含** Version / AccountID：前者是乐观锁内部字段，后者客户端用不上。
type balanceDTO struct {
	Currency       string `json:"currency"`
	AvailableCents int64  `json:"available_cents"`
	FrozenCents    int64  `json:"frozen_cents"`
}

// newBalanceDTO 把账户映射为响应 DTO。
func newBalanceDTO(a *Account) balanceDTO {
	return balanceDTO{
		Currency:       string(a.Currency),
		AvailableCents: a.AvailableCents,
		FrozenCents:    a.FrozenCents,
	}
}

// ledgerEntryDTO 是流水的**客户端可见**字段。
//
// 刻意不含 user_id / account_id / operator_* / trace_id：
// 用户只关心「谁在什么时候让余额变了多少」。
// 作为 adminLedgerEntryDTO 的匿名嵌入字段，JSON 序列化时会被展平。
type ledgerEntryDTO struct {
	ID                string  `json:"id"`
	EntryNo           string  `json:"entry_no"`
	AccountType       string  `json:"account_type"`
	EventType         string  `json:"event_type"`
	ChangeCents       int64   `json:"change_cents"`
	BalanceAfterCents int64   `json:"balance_after_cents"`
	Currency          string  `json:"currency"`
	SourceType        *string `json:"source_type"`
	SourceID          *string `json:"source_id"`
	Remark            *string `json:"remark"`
	CreatedAt         string  `json:"created_at"`
}

// adminLedgerEntryDTO 是管理端流水，额外带归属与操作人信息（供核查）。
//
// 仍不含 origin_* / funding_lot_id：那些是资金批次内部链路，
// 当前运营场景（ack_pending、对账差异）用不上；需要时再单独评估暴露。
type adminLedgerEntryDTO struct {
	ledgerEntryDTO
	UserID       string  `json:"user_id"`
	AccountID    *string `json:"account_id"`
	OperatorType *string `json:"operator_type"`
	OperatorID   *string `json:"operator_id"`
	OperatorName *string `json:"operator_name"`
	TraceID      *string `json:"trace_id"`
}

// newLedgerEntryDTO 映射客户端可见字段。
func newLedgerEntryDTO(e *LedgerEntry) ledgerEntryDTO {
	return ledgerEntryDTO{
		ID:                formatID(e.ID),
		EntryNo:           e.EntryNo,
		AccountType:       e.AccountType,
		EventType:         string(e.EventType),
		ChangeCents:       e.ChangeCents,
		BalanceAfterCents: e.BalanceAfterCents,
		Currency:          string(e.Currency),
		SourceType:        optString(e.SourceType),
		SourceID:          formatOptID(e.SourceID),
		Remark:            optString(e.Remark),
		CreatedAt:         formatTime(e.CreatedAt),
	}
}

// newAdminLedgerEntryDTO 在客户端字段之上追加管理端字段。
func newAdminLedgerEntryDTO(e *LedgerEntry) adminLedgerEntryDTO {
	return adminLedgerEntryDTO{
		ledgerEntryDTO: newLedgerEntryDTO(e),
		UserID:         formatID(e.UserID),
		AccountID:      formatOptID(e.AccountID),
		OperatorType:   optString(e.OperatorType),
		OperatorID:     formatOptID(e.OperatorID),
		OperatorName:   optString(e.OperatorName),
		TraceID:        optString(e.TraceID),
	}
}

// formatID 把自增主键渲染成字符串（API-DESIGN §1.1）。
func formatID(id uint64) string { return strconv.FormatUint(id, 10) }

// formatOptID 渲染可空 ID（nil → null）。
func formatOptID(id *uint64) *string {
	if id == nil {
		return nil
	}
	s := formatID(*id)
	return &s
}

// formatTime 以 RFC 3339（UTC）渲染时间（API-DESIGN §1.1）。
func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// optString 把空字符串渲染为 null。
func optString(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return &s
}
