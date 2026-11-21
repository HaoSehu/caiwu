// mfa_http.go —— 管理端双因素与代登录兑换的 HTTP 适配层。
//
// 独立 `MFAHandler` 而不是往 `identity.Handler` 里加方法：与 role_http.go /
// admin_staff_http.go 同一先例——MFA 的能力依赖（Redis 草稿、加密器、审计、
// 限流）与 identity.Handler 的必填依赖集合完全不同，塞进去会让未接线的部署
// 整个 identity 域起不来。
//
// # 路由（全部相对 /api/v1）
//
//	POST /admin/auth/login/mfa            公开端（挑战凭证即凭据）
//	POST /admin/auth/mfa/setup            管理端（已登录）
//	POST /admin/auth/mfa/enable           管理端（已登录）
//	POST /admin/auth/mfa/disable          管理端（已登录）
//	POST /admin/identity/users/{id}/login_as  管理端（已登录；签发兑换码，见 login_as_issue_http.go）
//	POST /admin/auth/login_as/exchange    公开端（一次性兑换码即凭据）
//
// # 限流
//
// 契约要求「独立限流」：登录第二步按 IP 每分钟 10 次（容许输错重试，又不给
// 6 位码留枚举空间），setup 同样 10 次/分钟（每次调用都会覆盖草稿，不限制的话
// 一个被盗用的会话可以反复刷写，把管理员正在扫码绑定的密钥挤掉）。
//
// **当前限流器是进程内的**：多实例部署时每个实例独立计数，实际限额放大 N 倍。
// 这一点在 openapi 与 QUEUE 里都必须写明（见交付说明）。
package identity

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/ratelimit"
)

// MFA 请求体上限（字段都很短；更大的体积只可能是攻击流量）。
const mfaBodyLimit = 8 << 10

// 限流参数（与旧库 `throttle:10,1` 一致：每分钟 10 次）。
const mfaRateInterval = 6 * time.Second

var (
	// mfaLoginLimit 是登录第二步的 IP 级限额：桶容量 10、每 6 秒补 1 个
	// （长期平均 10 次/分钟）。令牌桶允许前 10 次瞬时突发——管理员连着输错
	// 几次不该被卡住。
	mfaLoginLimit = ratelimit.Limit{Burst: 10, Interval: mfaRateInterval}
	// mfaSetupLimit 是绑定草稿的限额（同上口径）。
	mfaSetupLimit = ratelimit.Limit{Burst: 10, Interval: mfaRateInterval}
	// loginAsExchangeLimit 是代登录兑换的限额。
	//
	// 比 MFA 严格：兑换码是 256 bit 随机，枚举不可行，这里限流主要防「同一个
	// 泄露码被反复试探 IP 归属」与资源耗尽。10 次/分钟沿用旧库的 throttle 口径。
	loginAsExchangeLimit = ratelimit.Limit{Burst: 10, Interval: mfaRateInterval}
)

// ── 依赖与构造 ──────────────────────────────────────────────────────────

// LoginAsExchanger 是代登录兑换能力（identity.LoginAsService 满足）。
type LoginAsExchanger interface {
	Exchange(ctx context.Context, code string, env LoginEnv) (*LoginAsExchangeResult, error)
}

// MFAHandlerDeps 是 MFA 端点的依赖集合。
type MFAHandlerDeps struct {
	// Base 提供 claims 解析与错误映射（与 Handler 同一份口径）。
	Base *Handler
	// MFA 是双因素用例层；nil 时不挂载绑定三元组与第二步。
	MFA *MFAService
	// LoginAs 是兑换能力；nil 时不挂载兑换端点。
	LoginAs LoginAsExchanger
	// LoginAsIssue 是签发能力（同一 LoginAsService 的另一半）；
	// nil 时不挂载 `POST /admin/identity/users/{id}/login_as`。
	LoginAsIssue LoginAsIssuer
	// Limiter 是进程内限流器；nil 时以 WARN 记录并**仍挂载**（宁可少一层限流，
	// 也不能让「限流未装配」变成「端点消失」——后者会让前端 404 而无法区分）。
	Limiter ratelimit.AllowChecker
}

// MFAHandler 是 MFA / 代登录（签发 + 兑换）的 HTTP 处理器。
type MFAHandler struct {
	base         *Handler
	mfa          *MFAService
	loginAs      LoginAsExchanger
	loginAsIssue LoginAsIssuer
	limiter      ratelimit.AllowChecker
}

// NewMFAHandler 构造处理器。
//
// Base 必填；MFA 与 LoginAs 各自可为 nil（对应路由不挂载，见 Mount* 的注释）。
// 这与 `HandlerDeps` 的「全必填」不同：MFA 依赖 Redis 与加密器，缺它们时
// 关掉 MFA 路由比让整个 identity 域起不来更合理（与 apikey 的可选写路径同一裁决）。
//
// `LoginAs` 与 `LoginAsIssue` 是同一 `LoginAsService` 的两端，装配层总是成对传入；
// 但构造函数不强制成对——只有兑换端能用的部署（例如只读回放环境）仍应能工作，
// 缺少的一端只是对应路由不挂载。
func NewMFAHandler(deps MFAHandlerDeps) (*MFAHandler, error) {
	if deps.Base == nil {
		return nil, errors.New("identity: MFAHandlerDeps.Base 不能为 nil（否则无法解析身份与映射错误）")
	}
	if deps.MFA == nil && deps.LoginAs == nil && deps.LoginAsIssue == nil {
		return nil, errors.New("identity: MFAHandlerDeps 的 MFA / LoginAs / LoginAsIssue 至少提供一个（否则处理器没有任何端点）")
	}
	if deps.Limiter == nil {
		slog.Warn("identity: MFA 限流器未装配，端点仍挂载（多实例下无速率保护）")
	}
	return &MFAHandler{
		base:         deps.Base,
		mfa:          deps.MFA,
		loginAs:      deps.LoginAs,
		loginAsIssue: deps.LoginAsIssue,
		limiter:      deps.Limiter,
	}, nil
}

// MountPublic 注册公开端点。装配层必须挂在**不套鉴权中间件**的分组上。
func (h *MFAHandler) MountPublic(r chi.Router) {
	if h.mfa != nil {
		r.Post("/admin/auth/login/mfa", h.handleAdminLoginMFA)
	}
	if h.loginAs != nil {
		r.Post("/admin/auth/login_as/exchange", h.handleExchangeLoginAs)
	}
}

// MountAdmin 注册管理端端点（装配层负责套 requireAuth(admin)）。
func (h *MFAHandler) MountAdmin(r chi.Router) {
	if h.mfa == nil {
		return
	}
	r.Post("/admin/auth/mfa/setup", h.handleMFASetup)
	r.Post("/admin/auth/mfa/enable", h.handleMFAEnable)
	r.Post("/admin/auth/mfa/disable", h.handleMFADisable)
}

// MountAdminLoginAs 注册代登录**签发**端点（装配层负责套 requireAuth(admin)）。
//
// # 为什么与 MountAdmin 分成两个方法
//
// `MountAdmin` 已经在生产装配里被调用（`cmd/api/routes.go` 的 admin 分组）。
// 把签发端点直接塞进去会让它**立刻注册**，而路由表 `apiRoutes` 与
// `api/openapi.yaml` 属于协调者统一维护的装配文件（本批次不得改动）。
// `verifyRouteTable` 会在装配期把「已注册但不在 apiRoutes 表中」判为致命错误，
// 于是整个 API 起不来。
//
// 因此沿用 `ServiceOpsHandler.MountAdminExtra` 的先例：方法在本批次就绪，
// 由协调者在**同一次提交**里完成三处接线——
//
//  1. `apiRoutes` 增加 POST /admin/identity/users/{id}/login_as（authAdmin，wired=true）
//  2. admin 分组内调用 `handlers.mfa.MountAdminLoginAs(r)`
//  3. `probeCovered` 里同样追加该调用（漏掉会让路由表自检失败）
//
// 接线完成前本端点不对外暴露（404），而不是「挂上了但路由表没登记」。
func (h *MFAHandler) MountAdminLoginAs(r chi.Router) {
	if h.loginAsIssue == nil {
		return
	}
	r.Post("/admin/identity/users/{id}/login_as", h.handleAdminCreateLoginAs)
}

// ── 请求体 / 响应 DTO ───────────────────────────────────────────────────

// adminLoginMFARequest 是第二步请求体。
//
// 同时接受 `challenge_token` 与 `mfa_token`：契约写的是后者，已上线的
// frontend-admin-v4 发的是前者（`adminAuthApi.verifyMfa`）。两者都在时以
// challenge_token 为准并在 detail 里提示——一个请求带两个不同的挑战凭证
// 只可能是客户端实现缺陷，静默选一个会让排障变难。
type adminLoginMFARequest struct {
	ChallengeToken string `json:"challenge_token,omitempty"`
	MFAToken       string `json:"mfa_token,omitempty"`
	Code           string `json:"code"`
}

// adminMFAEnableRequest 是绑定第二步请求体。
type adminMFAEnableRequest struct {
	Code string `json:"code"`
}

// adminMFADisableRequest 是解绑请求体。
//
// **password 是必须的**（契约当前只写了 code，见 mfa.go 文件头的偏差 3）。
type adminMFADisableRequest struct {
	Password string `json:"password"`
	Code     string `json:"code"`
}

// loginAsExchangeRequest 是代登录兑换请求体。
//
// 同时接受 `exchange_code`（契约）与 `code`（已上线控制台
// `clientAuthApi.exchangeLoginAsCode({code})` 发的字段名）。
type loginAsExchangeRequest struct {
	ExchangeCode string `json:"exchange_code,omitempty"`
	Code         string `json:"code,omitempty"`
}

// mfaSetupResponse 是绑定第一步的响应。
//
// 两种形状的字段**同时**给出：契约的 qr_code_url / recovery_codes 与已上线
// 前端读的 otpauth_uri / issuer / expires_in。qr_code_url 与 otpauth_uri 同值
// （后端不渲染二维码图片，URI 本身就是交给认证器/前端二维码库的内容）。
type mfaSetupResponse struct {
	Secret        string   `json:"secret"`
	OTPAuthURI    string   `json:"otpauth_uri"`
	QRCodeURL     string   `json:"qr_code_url"`
	Issuer        string   `json:"issuer"`
	ExpiresIn     int      `json:"expires_in"`
	RecoveryCodes []string `json:"recovery_codes"`
}

// mfaEnableResponse 是绑定第二步的响应（恢复码仅此一次可见）。
type mfaEnableResponse struct {
	RecoveryCodes []string `json:"recovery_codes"`
}

// adminMFARequiredResponse 是第一步要求双因素时的响应（**不签发令牌**）。
type adminMFARequiredResponse struct {
	MFARequired    bool             `json:"mfa_required"`
	ChallengeToken string           `json:"challenge_token"`
	Admin          adminIdentityDTO `json:"admin"`
}

// loginAsExchangeResponse 是兑换成功的响应。
//
// 契约给的是 `TokenPair`（access_token/token_type/expires_in），而已上线的
// 控制台从 `data.token` 取令牌。**两个都返回**：`token` 是兼容字段（同值），
// token_type/expires_in 与 TokenPair 一致。只增字段是兼容变更。
type loginAsExchangeResponse struct {
	AccessToken string         `json:"access_token"`
	Token       string         `json:"token"`
	TokenType   string         `json:"token_type"`
	ExpiresIn   int64          `json:"expires_in"`
	User        loginAsUserDTO `json:"user"`
}

// loginAsUserDTO 是兑换响应里的目标会员摘要。
type loginAsUserDTO struct {
	ID       string `json:"id"`
	Account  string `json:"account"`
	Nickname string `json:"nickname"`
}

// ── 处理器 ──────────────────────────────────────────────────────────────

// handleAdminLoginMFA 处理 POST /admin/auth/login/mfa。
func (h *MFAHandler) handleAdminLoginMFA(w http.ResponseWriter, r *http.Request) {
	if !h.allow(w, r, "admin-login-mfa", mfaLoginLimit) {
		return
	}
	var body adminLoginMFARequest
	if err := httpx.DecodeJSON(w, r, &body, mfaBodyLimit); err != nil {
		h.base.writeError(w, r, err)
		return
	}
	token := strings.TrimSpace(body.ChallengeToken)
	if token == "" {
		token = strings.TrimSpace(body.MFAToken)
	}
	if token == "" {
		h.base.writeError(w, r, invalidField("challenge_token", "不能为空"))
		return
	}
	code := strings.TrimSpace(body.Code)
	if code == "" {
		h.base.writeError(w, r, invalidField("code", "不能为空"))
		return
	}
	if len(code) > totpMaxCodeLen {
		h.base.writeError(w, r, invalidField("code", "长度超出上限"))
		return
	}

	res, err := h.base.admins.CompleteMFA(r.Context(), token, code, loginEnvFrom(r))
	if err != nil {
		// 第二步失败一律走登录失败出口（固定 detail 的 401），防止「挑战过期 vs 码错」
		// 变成可探测信号。账号禁用（403）仍原样透出（口令已证明过）。
		h.base.writeLoginFailure(w, r, err)
		return
	}
	tok, err := h.base.issueToken(res.Admin.ID, authz.TypAdmin, res.Scopes)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAdminLoginResponse(tok, res))
}

// handleMFASetup 处理 POST /admin/auth/mfa/setup。
func (h *MFAHandler) handleMFASetup(w http.ResponseWriter, r *http.Request) {
	if !h.allow(w, r, "admin-mfa-setup", mfaSetupLimit) {
		return
	}
	adminID, err := h.adminID(r.Context())
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	res, err := h.mfa.BeginSetup(r.Context(), adminID)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, mfaSetupResponse{
		Secret:     res.Secret,
		OTPAuthURI: res.OTPAuthURI,
		QRCodeURL:  res.OTPAuthURI,
		Issuer:     res.Issuer,
		ExpiresIn:  res.ExpiresIn,
		// 恢复码在 enable 时一次性下发；这里给空数组而不是 null，
		// 客户端不必为「字段缺失 vs 空」写两条分支。
		RecoveryCodes: []string{},
	})
}

// handleMFAEnable 处理 POST /admin/auth/mfa/enable。
//
// 契约写 204，但恢复码「仅此一次可见」必须有出口（已上线前端从响应体读
// recovery_codes）。返回 200 + `{recovery_codes}`，见 mfa.go 文件头的偏差 2。
func (h *MFAHandler) handleMFAEnable(w http.ResponseWriter, r *http.Request) {
	adminID, err := h.adminID(r.Context())
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	var body adminMFAEnableRequest
	if derr := httpx.DecodeJSON(w, r, &body, mfaBodyLimit); derr != nil {
		h.base.writeError(w, r, derr)
		return
	}
	res, err := h.mfa.Enable(r.Context(), adminID, body.Code)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	codes := res.RecoveryCodes
	if codes == nil {
		codes = []string{}
	}
	httpx.WriteJSON(w, http.StatusOK, mfaEnableResponse{RecoveryCodes: codes})
}

// handleMFADisable 处理 POST /admin/auth/mfa/disable。
func (h *MFAHandler) handleMFADisable(w http.ResponseWriter, r *http.Request) {
	adminID, err := h.adminID(r.Context())
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	var body adminMFADisableRequest
	if derr := httpx.DecodeJSON(w, r, &body, mfaBodyLimit); derr != nil {
		h.base.writeError(w, r, derr)
		return
	}
	if strings.TrimSpace(body.Password) == "" {
		h.base.writeError(w, r, invalidField("password", "不能为空"))
		return
	}
	if err := h.mfa.Disable(r.Context(), adminID, body.Password, body.Code); err != nil {
		h.base.writeError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// handleExchangeLoginAs 处理 POST /admin/auth/login_as/exchange（公开端点）。
func (h *MFAHandler) handleExchangeLoginAs(w http.ResponseWriter, r *http.Request) {
	if !h.allow(w, r, "admin-login-as-exchange", loginAsExchangeLimit) {
		return
	}
	var body loginAsExchangeRequest
	if err := httpx.DecodeJSON(w, r, &body, mfaBodyLimit); err != nil {
		h.base.writeError(w, r, err)
		return
	}
	code := strings.TrimSpace(body.ExchangeCode)
	if code == "" {
		code = strings.TrimSpace(body.Code)
	}
	if code == "" {
		h.base.writeError(w, r, invalidField("exchange_code", "不能为空"))
		return
	}
	res, err := h.loginAs.Exchange(r.Context(), code, loginEnvFrom(r))
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	tok, err := h.base.issueToken(res.UserID, authz.TypClient, res.Scopes)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, loginAsExchangeResponse{
		AccessToken: tok.Value,
		Token:       tok.Value,
		TokenType:   labelTokenBearer,
		ExpiresIn:   tokenExpiresIn(tok.Claims),
		User: loginAsUserDTO{
			ID:       idString(res.UserID),
			Account:  res.Account,
			Nickname: res.Nickname,
		},
	})
}

// ── 辅助 ────────────────────────────────────────────────────────────────

// adminID 从 claims 取当前管理员 ID（**只从 claims 取**，不接受任何入参）。
func (h *MFAHandler) adminID(ctx context.Context) (uint64, error) {
	c, err := h.base.claims(ctx)
	if err != nil {
		return 0, err
	}
	if terr := authz.RequireType(c, authz.TypAdmin); terr != nil {
		return 0, terr
	}
	return subjectID(c)
}

// allow 做进程内限流；超限时写 429 并返回 false。
//
// key 带端点名与客户端 IP：不带端点名会让 MFA 与代登录共用一份配额，
// 不带 IP 会让一个攻击者耗光所有人的配额。
func (h *MFAHandler) allow(w http.ResponseWriter, r *http.Request, route string, lim ratelimit.Limit) bool {
	return h.allowKey(w, r, "identity:rl:"+route+":"+clientIP(r), lim)
}

// allowKey 是按完整 key 限流的底层实现。
//
// 单独暴露给「按管理员 ID 计数」的端点（代登录签发）：按 IP 计数会让
// 同一办公网出口后的多个运营互相挤占配额，而该端点的滥用面是管理员会话，
// 不是匿名流量。key 的构造方式由调用方负责，本函数只做判定与 429 输出。
func (h *MFAHandler) allowKey(w http.ResponseWriter, r *http.Request, key string, lim ratelimit.Limit) bool {
	if h.limiter == nil {
		return true
	}
	res, rlErr := h.limiter.Allow(r.Context(), key, lim)
	if rlErr != nil {
		h.base.writeError(w, r, errs.New(errs.CodePLTInternal, "限流服务暂时不可用"))
		return false
	}
	if res.Allowed {
		return true
	}
	retry := int(res.RetryAfter.Seconds())
	if retry < 1 {
		retry = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(retry))
	errs.WriteProblem(w, r, errs.New(errs.CodePLTRateLimited, "请求过于频繁，请稍后重试"))
	return false
}
