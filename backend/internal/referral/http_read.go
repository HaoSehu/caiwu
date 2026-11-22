package referral

// 本文件是 referral 域的 **HTTP 传输层**（第 1 批：3 个只读 client 端点
// + 1 个 admin 端点）。
//
// # 覆盖的端点与路径
//
//	GET /client/referral/rewards           → handleClientListRewards
//	GET /client/referral/ledger_entries    → handleClientListLedgerEntries
//	GET /client/referral/withdrawals       → handleClientListWithdrawals
//	GET /admin/referral/overview           → handleAdminOverview
//
// **不注册**的两个端点（运行期 404 而不是 500）：
//
//	GET  /client/referral/overview   —— 缺 `referral_accounts` 表（见 service.go）
//	POST /client/referral/withdrawals —— 资金写路径，需同表 + finance 行锁记账
//
// # 分层硬规则
//
// 本文件**不写 SQL、不算账务规则**：只做
//   ① 从 claims 取 user_id（401 / 403 / 404）；
//   ② 解析分页与筛选参数（422）；
//   ③ 调 service，把领域模型转 DTO；
//   ④ `httpx.WriteJSON` / `httpx.NewPage` 输出。
//
// # 身份边界（本文件最重要的一条）
//
// client 端用户身份**只**来自鉴权中间件写入 context 的 claims（`Deps.ClaimsFrom`），
// **绝不接受** `user_id` 查询参数——否则任何已登录会员都能读他人推荐数据。
// 出现 `user_id` 一律 422（明确拒绝而不是静默忽略）。
//
// # 响应形状
//
// 列表用 `httpx.NewPage`（分页 + links）；概览是单对象。
// 金额一律 int64 分（`Money` schema 是 `type: integer`），**不做元转换**：
// 元/分换算只能有一处（前端格式化），后端再转一次会产生双重换算。
//
// # ID 序列化
//
// 对外 ID 是十进制**字符串**（ADR-014：JS number 只安全到 2^53）。
// 用 `strconv.FormatUint` 输出，不用 `json.Number`。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// Deps 是 Handler 的依赖集合。
//
// 全部**必须非 nil**（fail-closed）：缺依赖应在启动期失败，
// 而不是让某个端点运行时 500。
type Deps struct {
	// Service 只读用例服务。
	Service *Service
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入
	// `cmd/api` 的 `claimsFromContext`）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
	// InviteBaseURL 是会员端站点根地址（可选）：为空时邀请链接输出空串。
	InviteBaseURL string
}

// Handler 是 referral 域的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewHandler 构造。
type Handler struct {
	svc        *Service
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
	// inviteBaseURL 是会员端站点根地址，用于拼邀请链接。
	//
	// 为空时概览的 invite_url 输出空串（前端隐藏「复制邀请链接」），
	// 而不是从 Host 头推断——后者是开放重定向的入口。
	inviteBaseURL string
}

// NewHandler 构造 Handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewHandler(deps Deps) (*Handler, error) {
	switch {
	case deps.Service == nil:
		return nil, errors.New("referral: Deps.Service 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errors.New("referral: Deps.ClaimsFrom 不能为 nil（否则无法取当前用户）")
	}
	return &Handler{
		svc: deps.Service, claimsFrom: deps.ClaimsFrom, inviteBaseURL: deps.InviteBaseURL,
	}, nil
}

// MountClient 注册客户端路由。
//
// 装配层负责套 `requireAuth(manager, authz.TypClient)`；路径相对 `/api/v1`。
func (h *Handler) MountClient(r chi.Router) {
	// 概览依赖 `referral_accounts`（迁移 000045）。服务未注入该仓储时
	// 不注册，让它落回 404——挂一条恒 500 的路由比不挂更难排查。
	if h.svc.member != nil {
		r.Get("/client/referral/overview", h.handleClientOverview)
	}
	r.Get("/client/referral/rewards", h.handleClientListRewards)
	r.Get("/client/referral/ledger_entries", h.handleClientListLedgerEntries)
	r.Get("/client/referral/withdrawals", h.handleClientListWithdrawals)
	// 提现申请要同时有「建单」与「搬余额」两种能力才挂载；
	// 只挂一半会造出资金事实不一致的窗口（见 withdrawal_create.go）。
	if h.svc.memberWrite != nil && h.svc.withdrawLedger != nil {
		r.Post("/client/referral/withdrawals", h.handleClientCreateWithdrawal)
	}
}

// MountAdmin 注册管理端路由。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/referral/overview", h.handleAdminOverview)
}

// Routes 返回包含本批全部路由的子路由器（测试用）。
//
// 生产装配应分别调用 MountClient / MountAdmin，以便套不同的 requireAuth。
// **不要**与 Mount* 同时挂到同一个 router（chi 会 panic）。
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountClient(r)
	h.MountAdmin(r)
	return r
}

// ─────────────────────────────────────────────────────────────
// 身份
// ─────────────────────────────────────────────────────────────

// clientUserID 从 claims 解析当前会员 ID；失败时已写出响应。
func (h *Handler) clientUserID(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	return requireClientUserID(w, r, h.claimsFrom)
}

// requireClientUserID 顺序：claims 缺失 401 → 令牌端不是 client 403 →
// sub 非法 403。**绝不回退成 0**（0 是「系统」身份，会命中平台预留数据）。
func requireClientUserID(
	w http.ResponseWriter, r *http.Request,
	claimsFrom func(context.Context) (*authz.Claims, bool),
) (uint64, bool) {
	claims, ok := claimsFrom(r.Context())
	if !ok || claims == nil || claims.Subject == "" {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, "缺少有效的访问令牌"))
		return 0, false
	}
	if err := authz.RequireType(claims, authz.TypClient); err != nil {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNForbidden, "该令牌不能访问会员端资源"))
		return 0, false
	}
	userID, parseErr := strconv.ParseUint(strings.TrimSpace(claims.Subject), 10, 64)
	if parseErr != nil || userID == 0 {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的用户 ID"))
		return 0, false
	}
	return userID, true
}

// requireAdmin 校验管理端令牌；失败时已写出响应。
func (h *Handler) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	claims, ok := h.claimsFrom(r.Context())
	if !ok || claims == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, "缺少有效的访问令牌"))
		return false
	}
	if err := authz.RequireType(claims, authz.TypAdmin); err != nil {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNForbidden, "该令牌不能访问管理端资源"))
		return false
	}
	return true
}

// rejectClientUserIDParam 拒绝 client 端请求里的 `user_id` 查询参数。
//
// 出现即 422（不是静默忽略）：静默忽略会让「筛选没生效」变成难查的
// 线上问题，也会让攻击者以为越权参数被接受了。
func rejectClientUserIDParam(w http.ResponseWriter, r *http.Request) bool {
	raw := strings.TrimSpace(r.URL.Query().Get("user_id"))
	if raw == "" {
		return true
	}
	errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed,
		"client 端不接受 user_id，用户身份由访问令牌确定").
		WithFields(errs.FieldError{Field: "user_id", Message: "该参数仅管理端可用"}))
	return false
}

// ─────────────────────────────────────────────────────────────
// 错误映射
// ─────────────────────────────────────────────────────────────

// writeError 把域错误映射为 RFC 9457 problem+json。
//
// 越权与不存在共用同一个 404（本批只有提现单会用到，第 2 批起）。
func writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrWithdrawalNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "提现单不存在"))
	default:
		// 业务错误（*errs.Error）自带码与状态；其余归一为 500 且不暴露原文。
		errs.WriteProblem(w, r, errs.From(err))
	}
}

// ─────────────────────────────────────────────────────────────
// DTO
// ─────────────────────────────────────────────────────────────

// overviewDTO 是 ReferralOverview schema 的响应形状。
//
// 字段顺序与 spec 一致，便于逐字段核对。
// `invite_code` / `invite_url` / `referred_count` / `total_reward_cents` 在
// spec 里是可选；**始终输出**（不加 omitempty）：缺失字段与零值在前端是
// 两种分支，少一种更好维护。
type overviewDTO struct {
	InviteCode        string `json:"invite_code"`
	InviteURL         string `json:"invite_url"`
	ReferredCount     int    `json:"referred_count"`
	FrozenCents       int64  `json:"frozen_cents"`
	AvailableCents    int64  `json:"available_cents"`
	PendingWithdrawal int64  `json:"pending_withdrawal_cents"`
	WithdrawnCents    int64  `json:"withdrawn_cents"`
	TotalRewardCents  int64  `json:"total_reward_cents"`
}

// rewardDTO 是 ReferralReward schema 的响应形状。
//
// spec 必填：id / amount_cents / status / created_at。
// `release_at` 是 nullable，**必须能输出 null**（不带 omitempty）：
// 「无释放时间」与「字段不存在」在前端是两种分支。
type rewardDTO struct {
	ID            string  `json:"id"`
	RefereeMasked string  `json:"referee_masked,omitempty"`
	AmountCents   int64   `json:"amount_cents"`
	Status        string  `json:"status"`
	ReleaseAt     *string `json:"release_at"`
	CreatedAt     string  `json:"created_at"`
}

// ledgerEntryDTO 是 ReferralLedgerEntry schema 的响应形状。
type ledgerEntryDTO struct {
	ID                string `json:"id"`
	Type              string `json:"type"`
	AmountCents       int64  `json:"amount_cents"`
	BalanceAfterCents int64  `json:"balance_after_cents"`
	CreatedAt         string `json:"created_at"`
}

// withdrawalDTO 是 ReferralWithdrawal schema 的响应形状。
//
// 五个可空字段**必须能输出 null**：空串与 null 是「有值但为空」与
// 「没有这个概念」的区别，用空串代替 null 会让「未打款」与
// 「打款凭证是空字符串」混为一谈。
type withdrawalDTO struct {
	ID                  string  `json:"id"`
	AmountCents         int64   `json:"amount_cents"`
	Status              string  `json:"status"`
	AlipayAccountMasked *string `json:"alipay_account_masked"`
	RejectReason        *string `json:"reject_reason"`
	VoucherNo           *string `json:"voucher_no"`
	ReviewerName        *string `json:"reviewer_name"`
	CreatedAt           string  `json:"created_at"`
	PaidAt              *string `json:"paid_at"`
}

// ─────────────────────────────────────────────────────────────
// 端点
// ─────────────────────────────────────────────────────────────

// handleClientListRewards 处理 GET /client/referral/rewards。
func (h *Handler) handleClientListRewards(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	page, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items, total, err := h.svc.ListRewards(r.Context(), userID, RewardQuery{
		Status: r.URL.Query().Get("status"),
		Limit:  page.Limit(),
		Offset: page.Offset(),
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	views := make([]rewardDTO, 0, len(items))
	for i := range items {
		views = append(views, toRewardDTO(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, total, views, r))
}

// handleClientListLedgerEntries 处理 GET /client/referral/ledger_entries。
func (h *Handler) handleClientListLedgerEntries(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	page, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items, total, err := h.svc.ListLedgerEntries(r.Context(), userID, LedgerQuery{
		Type:   r.URL.Query().Get("type"),
		Limit:  page.Limit(),
		Offset: page.Offset(),
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	views := make([]ledgerEntryDTO, 0, len(items))
	for i := range items {
		views = append(views, toLedgerEntryDTO(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, total, views, r))
}

// handleClientListWithdrawals 处理 GET /client/referral/withdrawals。
func (h *Handler) handleClientListWithdrawals(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	page, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items, total, err := h.svc.ListWithdrawals(r.Context(), userID, WithdrawalQuery{
		Status: r.URL.Query().Get("status"),
		Limit:  page.Limit(),
		Offset: page.Offset(),
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	views := make([]withdrawalDTO, 0, len(items))
	for i := range items {
		views = append(views, toWithdrawalDTO(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, total, views, r))
}

// handleAdminOverview 处理 GET /admin/referral/overview。
//
// `from`/`to` 按 `format: date`（YYYY-MM-DD）解析；解析失败 422。
// 解析成功但非空时同样 422（`REF_UNSUPPORTED_FILTER`）——
// **不静默忽略**（见 Service.AdminOverview 注释）。
func (h *Handler) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	from, err := parseDateParam(r, "from")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	to, err := parseDateParam(r, "to")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	if from != nil || to != nil {
		errs.WriteProblem(w, r, errs.New(errs.CodeREFUnsupportedFilter,
			"admin 推荐概览暂不支持按时间范围聚合（from/to）"))
		return
	}
	ov, err := h.svc.AdminOverview(r.Context())
	if err != nil {
		writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, toOverviewDTO(ov))
}

// handleClientOverview 处理 GET /client/referral/overview。
//
// 身份只来自 claims（`Deps.ClaimsFrom`）；**不接受** user_id 查询参数。
func (h *Handler) handleClientOverview(w http.ResponseWriter, r *http.Request) {
	claims, ok := h.claimsFrom(r.Context())
	if !ok || claims == nil || claims.Subject == "" {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, "缺少有效的访问令牌"))
		return
	}
	if claims.Type != authz.TypClient {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNForbidden, "该端点仅限会员端令牌"))
		return
	}
	userID, err := strconv.ParseUint(claims.Subject, 10, 64)
	if err != nil || userID == 0 {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNForbidden, "令牌主体非法"))
		return
	}
	if r.URL.Query().Get("user_id") != "" {
		errs.WriteProblem(w, r, errs.New(errs.CodeREFUnsupportedFilter,
			"推荐概览不接受 user_id 参数：身份只来自访问令牌"))
		return
	}

	ov, overErr := h.svc.MemberOverview(r.Context(), userID)
	if overErr != nil {
		writeError(w, r, overErr)
		return
	}
	dto := toOverviewDTO(ov)
	// 邀请链接由装配层配置的站点根地址拼（服务层不读配置）。
	if ov.InviteCode != "" && h.inviteBaseURL != "" {
		dto.InviteURL = strings.TrimRight(h.inviteBaseURL, "/") + "/register?ref=" + url.QueryEscape(ov.InviteCode)
	}
	httpx.WriteJSON(w, http.StatusOK, dto)
}

// parseDateParam 解析 `format: date` 的查询参数（YYYY-MM-DD，UTC 零点）。
//
// 空串返回 nil（不过滤）。**非法值必须 422**：回退成零值时间会让查询
// 返回空结果，客户端会以为「这段时间没数据」而不是「我参数写错了」。
func parseDateParam(r *http.Request, name string) (*time.Time, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return nil, nil
	}
	t, err := time.Parse("2006-01-02", raw)
	if err != nil {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "%s 必须是 YYYY-MM-DD 格式的日期", name).
			WithFields(errs.FieldError{Field: name, Message: "日期格式必须是 YYYY-MM-DD"}).
			WithCause(err)
	}
	utc := t.UTC()
	return &utc, nil
}

// ─────────────────────────────────────────────────────────────
// 模型 → DTO
// ─────────────────────────────────────────────────────────────

func toOverviewDTO(ov *Overview) overviewDTO {
	return overviewDTO{
		InviteCode:        ov.InviteCode,
		InviteURL:         ov.InviteURL,
		ReferredCount:     ov.ReferredCount,
		FrozenCents:       ov.FrozenCents,
		AvailableCents:    ov.AvailableCents,
		PendingWithdrawal: ov.PendingWithdrawal,
		WithdrawnCents:    ov.WithdrawnCents,
		TotalRewardCents:  ov.TotalRewardCents,
	}
}

func toRewardDTO(rw *Reward) rewardDTO {
	out := rewardDTO{
		ID:            strconv.FormatUint(rw.ID, 10),
		RefereeMasked: rw.RefereeMasked,
		AmountCents:   rw.RewardAmountCents,
		Status:        rw.Status,
		CreatedAt:     formatTime(rw.CreatedAt),
	}
	// release_at 的语义是「冻结期满可释放时间」：优先 released_at（已释放），
	// 否则 available_at（待释放）。两者都没有则 null。
	if rw.ReleasedAt != nil {
		s := formatTime(*rw.ReleasedAt)
		out.ReleaseAt = &s
	} else if rw.AvailableAt != nil {
		s := formatTime(*rw.AvailableAt)
		out.ReleaseAt = &s
	}
	return out
}

func toLedgerEntryDTO(e *LedgerEntry) ledgerEntryDTO {
	return ledgerEntryDTO{
		ID:                strconv.FormatUint(e.ID, 10),
		Type:              e.Type,
		AmountCents:       e.ChangeCents,
		BalanceAfterCents: e.BalanceAfterCents,
		CreatedAt:         formatTime(e.CreatedAt),
	}
}

func toWithdrawalDTO(wd *Withdrawal) withdrawalDTO {
	return withdrawalDTO{
		ID:                  strconv.FormatUint(wd.ID, 10),
		AmountCents:         wd.AmountCents,
		Status:              wd.Status,
		AlipayAccountMasked: nullableString(wd.AlipayAccountMasked),
		RejectReason:        nullableString(wd.RejectReason),
		VoucherNo:           nullableString(wd.VoucherNo),
		ReviewerName:        nullableString(wd.ReviewerName),
		CreatedAt:           formatTime(wd.CreatedAt),
		PaidAt:              nullableTime(wd.PaidAt),
	}
}

// formatTime 输出 RFC 3339（UTC）。
//
// 统一 UTC：DB 连接 DSN 已固定 `loc=UTC`，转换在展示层由前端按用户时区做。
// 后端再按某个时区输出会让多端（console/admin/app）看到不同时间。
func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// nullableTime 把可空时间转成可空字符串；nil → null。
func nullableTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := formatTime(*t)
	return &s
}

// nullableString 把空串视为「无值」→ null。
//
// **空串必须变 null**：spec 里这些字段是 `['string','null']`，
// 输出 "" 会让前端把「没有凭证号」渲染成一个空标签。
func nullableString(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	v := s
	return &v
}

// handleClientCreateWithdrawal 处理 POST /client/referral/withdrawals。
//
// 幂等键（`Idempotency-Key`）在这里只用于派生 trace_id：真正的幂等由
// 外层 finance 的 OperationService 承担。派生而不是直接使用，是因为
// trace_id 会落进唯一列，需要一个固定长度、无特殊字符的形态。
func (h *Handler) handleClientCreateWithdrawal(w http.ResponseWriter, r *http.Request) {
	claims, ok := h.claimsFrom(r.Context())
	if !ok || claims == nil || claims.Subject == "" {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, "缺少有效的访问令牌"))
		return
	}
	if claims.Type != authz.TypClient {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNForbidden, "该端点仅限会员端令牌"))
		return
	}
	userID, err := strconv.ParseUint(claims.Subject, 10, 64)
	if err != nil || userID == 0 {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNForbidden, "令牌主体非法"))
		return
	}
	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idemKey == "" {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed,
			"缺少 Idempotency-Key 请求头（资金写操作必须幂等）"))
		return
	}

	var body struct {
		AmountCents int64  `json:"amount_cents"`
		Remark      string `json:"remark"`
	}
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	if verr := ValidateWithdrawalAmount(body.AmountCents); verr != nil {
		errs.WriteProblem(w, r, verr)
		return
	}

	created, createErr := h.svc.CreateWithdrawal(r.Context(), userID, WithdrawalRequest{
		AmountCents: body.AmountCents,
		Remark:      body.Remark,
		TraceID:     "ref-wd-" + traceDigest(userID, idemKey),
	})
	if createErr != nil {
		writeError(w, r, createErr)
		return
	}
	httpx.Created(w, "/api/v1/client/referral/withdrawals/"+strconv.FormatUint(created.ID, 10),
		toWithdrawalDTO(created))
}

// traceDigest 把 (用户, 幂等键) 收敛成定长十六进制串（trace_id 列宽 64）。
//
// **必须包含 userID**：trace_id 是唯一列，只按幂等键派生时，两个不同用户用
// 相同键会撞同一条 trace_id——第二个用户被误判为「已有待审核提现」或被当成
// 别人的重复单（REF-WD-IDEM-03）。加用户维度后不同用户互不干扰。
func traceDigest(userID uint64, key string) string {
	sum := sha256.Sum256([]byte(strconv.FormatUint(userID, 10) + "\x00" + key))
	return hex.EncodeToString(sum[:16])
}
