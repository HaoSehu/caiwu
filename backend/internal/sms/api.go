package sms

// 本文件是 sms 域**账户与签名**部分的对外导出面与 HTTP 装配点。
//
// # 为什么导出面集中在此
//
// 《重构任务文档》第一节域隔离硬规则：其它域只能 import `internal/sms`
// （本包根），不得 import 其子目录；对外符号集中列在一个文件里，便于审计
// 「这个域暴露了什么」。本批新增的账户与签名符号在此显式登记。
//
// # Handler 的构成
//
// 同包的 `package.go`（资源包）自带独立 `PackageHandler`；模板/消息
// （`template.go` / `message.go`）只提供领域服务与装配清单。本文件把本批
// 的账户（`clientGetSmsAccount` / `clientGetSmsAccessInfo`）与签名
// （`clientListSmsSignatures` / `clientGetSmsSignature` /
// `adminListSmsSignatures`）五个端点收进一个 `Handler`，由协调者在
// `cmd/api/routes.go` 分别调用 `MountClient` / `MountAdmin`。
//
// # 身份边界（本文件最重要的一条）
//
// client 端用户身份**只**来自鉴权中间件写入 context 的 claims
// （`Deps.ClaimsFrom` 注入），**绝不接受** `user_id` 查询参数——否则任何
// 已登录会员都能读他人短信账户与签名。请求里出现 `user_id` 一律 422
// （明确拒绝而不是静默忽略：静默忽略会让「筛选没生效」变成难查的线上问题）。
// claims 缺失返回 401，令牌端不是 client 返回 403，主体解析失败返回 403，
// **不得回退成 0**（0 在服务层是「系统」的身份语义，会命中平台预留行）。
//
// # 错误出口
//
// 全包唯一出口 `writeError`：域哨兵（`ErrAccountNotFound` /
// `ErrSignatureNotFound` / `ErrTemplateNotFound` / `ErrMessageNotFound` /
// `ErrResourcePackNotFound`）→ 404；其余经 `errs.From` 归一到 problem+json。
// 本文件只处理本批的两个哨兵；模板/消息/资源包由各自的 handler/服务自行
// 映射（本批不改它们的文件）。
//
// # 依赖与 fail-closed
//
// `NewHandler` 对 nil 依赖一律拒绝：漏注入属于装配错误，必须在启动阶段暴露，
// 而不是等第一个请求才 panic（panic 在 HTTP 层会变成 500，把装配问题
// 伪装成「服务端 bug」）。
//
// # 本批端点清单与路由（相对 `/api/v1`）
//
//	GET /client/sms/account               → handleClientAccount
//	GET /client/sms/access_info           → handleClientAccessInfo
//	GET /client/sms/signatures            → handleClientListSignatures
//	GET /client/sms/signatures/{id}       → handleClientGetSignature
//	GET /admin/sms/signatures             → handleAdminListSignatures
//
// 其余账户/签名端点（提交、修改、删除、审核通过/驳回/下线）依赖写状态机
// 与上游提审，不在本批；`Mount*` 也不注册它们，运行期 404 而非 500。

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// 本批对外导出的符号：
//
//	模型：Account / AccountOverview / AccountStatus / BillingStatus /
//	      Signature / SignatureStatus / SignatureQuery / SignaturePage /
//	      AdminSignatureRow / UserBrief / PackageSummary
//	枚举：AccountStatusActive / AccountStatusSuspended /
//	      BillingStatusOK / BillingStatusInsufficient /
//	      SignatureDraft / SignaturePending / SignatureApproved /
//	      SignatureRejected / SignatureOffline
//	函数：ParseSignatureStatus / MaskPhone / (Signature).Sendable /
//	      (SignatureStatus).ContractValue
//	仓储：AccountRepository / SignatureRepository / BalanceReader /
//	      UserBriefReader
//	服务：NewAccountService / (*AccountService).Get / .Overview /
//	      NewSignatureService / (*SignatureService).ListOwn / .GetOwned /
//	      .ListAdmin /
//	      NewAccessInfoService / (*AccessInfoService).Get /
//	      NewHandler / (*Handler).MountClient / .MountAdmin / .Routes
//	接入：SignatureAlgorithm / DefaultAPIBase / DefaultDocsURL /
//	      AccessInfo / AccessInfoConfig / AccessInfoService
//	错误：ErrAccountNotFound / ErrSignatureNotFound

// Deps 是本批 handler 的依赖集合。
//
// 全部**必须非 nil**（fail-closed）：短信账户与签名是计费与发送的前置
// 数据，缺任何一环都应启动失败，而不是运行时降级。
type Deps struct {
	// Accounts 账户概览服务。
	Accounts *AccountService
	// Signatures 签名只读服务。
	Signatures *SignatureService
	// AccessInfo 接入信息服务。
	AccessInfo *AccessInfoService
	// Stats 读签名/模板四态计数；可为 nil（未注入时 summary 端点 500）。
	Stats SmsAuditStatsReader
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入
	// `authz.ClaimsFrom` / `cmd/api` 的 `claimsFromContext`）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是 sms 域账户与签名的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewHandler 构造。
type Handler struct {
	accounts   *AccountService
	signatures *SignatureService
	accessInfo *AccessInfoService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
	// stats 为 nil 时签名/模板 summary 端点返回 500（不编造 0）。
	stats SmsAuditStatsReader
}

// NewHandler 构造 Handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewHandler(deps Deps) (*Handler, error) {
	switch {
	case deps.Accounts == nil:
		return nil, errors.New("sms: Deps.Accounts 不能为 nil（handler 装配缺失）")
	case deps.Signatures == nil:
		return nil, errors.New("sms: Deps.Signatures 不能为 nil（handler 装配缺失）")
	case deps.AccessInfo == nil:
		return nil, errors.New("sms: Deps.AccessInfo 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errors.New("sms: Deps.ClaimsFrom 不能为 nil（否则无法取当前用户）")
	}
	return &Handler{
		accounts:   deps.Accounts,
		signatures: deps.Signatures,
		accessInfo: deps.AccessInfo,
		stats:      deps.Stats,
		claimsFrom: deps.ClaimsFrom,
	}, nil
}

// MountClient 注册客户端路由（装配层负责套 `requireAuth(manager, authz.TypClient)`）。
//
// 路径相对 `/api/v1` 挂载点，即最终为 `/api/v1/client/sms/*`。
func (h *Handler) MountClient(r chi.Router) {
	r.Get("/client/sms/account", h.handleClientAccount)
	r.Get("/client/sms/access_info", h.handleClientAccessInfo)
	r.Get("/client/sms/signatures", h.handleClientListSignatures)
	r.Get("/client/sms/signatures/{id}", h.handleClientGetSignature)
}

// MountAdmin 注册管理端路由（装配层负责套 `requireAuth(manager, authz.TypAdmin)`）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/sms/signatures", h.handleAdminListSignatures)
	// `/summary` 静态段优先于 `{id}`。
	r.Get("/admin/sms/signatures/summary", h.adminSignatureStats)
	// `{id}` 详情：管理端跨租户阅读，审核页从这里取数据。
	r.Get("/admin/sms/signatures/{id}", h.handleAdminGetSignature)
	r.Get("/admin/sms/templates/summary", h.adminTemplateStats)
}

// Routes 返回包含本批全部路由的子路由器。
//
// 生产装配应分别调用 MountClient / MountAdmin，以便套不同的 requireAuth；
// Routes 主要用于测试。**不要**与 Mount* 同时挂到同一个 router（chi 会 panic）。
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
//
// 顺序：claims 缺失 → 401；令牌端不是 client → 403；sub 非法 → 403。
// **绝不回退成 0**（0 是「系统」身份，会命中平台预留签名与账户行）。
func (h *Handler) clientUserID(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	return requireClientUserID(w, r, h.claimsFrom)
}

// requireClientUserID 是 clientUserID 的包级实现。
//
// 独立成包级函数是为了让 `ReadHandler`（模板与消息）复用同一套校验：
// 两份实现迟早会在「sub 为 0 该 403 还是 422」这类细节上分叉，
// 而身份解析的分叉就是安全漏洞的温床。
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
	return requireAdminClaims(w, r, h.claimsFrom)
}

// requireAdminClaims 是 requireAdmin 的包级实现。
//
// 独立成包级函数是为了让 `AdminReadHandler`（管理端只读）复用同一套校验：
// 两份实现在「claims 为 nil 算 401 还是 403」这类细节上分叉，就是权限漏洞
// 的温床（与 `requireClientUserID` 同一理由）。
func requireAdminClaims(
	w http.ResponseWriter, r *http.Request,
	claimsFrom func(context.Context) (*authz.Claims, bool),
) bool {
	claims, ok := claimsFrom(r.Context())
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
// 出现即 422（不是静默忽略）：静默忽略会让「筛选没生效」变成难查的线上
// 问题，也会让攻击者以为越权参数被接受了。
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
// 越权与不存在共用同一个 404：403 会泄露「这个主键存在但不是你的」。
func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrAccountNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound,
			"短信服务尚未开通（请先购买资源包或联系管理员开通）"))
	case errors.Is(err, ErrSignatureNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "签名不存在"))
	default:
		if e := errs.As(err); e != nil {
			errs.WriteProblem(w, r, e)
			return
		}
		errs.WriteProblem(w, r, errs.From(err))
	}
}


// ── 短信签名/模板概览（adminGetSmsSignatureSummary / TemplateSummary）──

// adminSignatureStats 处理 GET /admin/sms/signatures/summary。
func (h *Handler) adminSignatureStats(w http.ResponseWriter, r *http.Request) {
	if h.stats == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "短信签名概览未接线"))
		return
	}
	got, err := h.stats.SignatureStats(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	writeSmsAuditStats(w, got)
}

// adminTemplateStats 处理 GET /admin/sms/templates/summary。
func (h *Handler) adminTemplateStats(w http.ResponseWriter, r *http.Request) {
	if h.stats == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "短信模板概览未接线"))
		return
	}
	got, err := h.stats.TemplateStats(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	writeSmsAuditStats(w, got)
}

// writeSmsAuditStats 输出四态计数（签名与模板共用同一形状）。
func writeSmsAuditStats(w http.ResponseWriter, got SmsAuditStats) {
	httpx.WriteJSON(w, http.StatusOK, struct {
		Pending  int64 `json:"pending"`
		Approved int64 `json:"approved"`
		Rejected int64 `json:"rejected"`
		Offline  int64 `json:"offline"`
	}{Pending: got.Pending, Approved: got.Approved, Rejected: got.Rejected, Offline: got.Offline})
}


// handleAdminGetSignature 处理 GET /admin/sms/signatures/{id}。
//
// 跨租户读取（管理端审核页需要看任意租户的签名）。与会员端
// `handleClientGetSignature` 的关键差别：**不校验归属**——用 `GetOwned`
// 会因为归属不符返回 404，审核页点进去直接空白。
func (h *Handler) handleAdminGetSignature(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	id, err := smsPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	got, err := h.signatures.GetForAdmin(r.Context(), id)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAdminSignatureDTO(&AdminSignatureRow{
		Signature: got.Signature,
		User:      got.User,
	}))
}
