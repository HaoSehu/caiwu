// 本文件是 identity 域的 HTTP 适配层。
//
// 职责边界（《重构任务文档》第二节）：**解析请求 → 调服务 → 写响应**。
// 这里不出现口令规则、不判账号状态、不访问仓储、不拼 SQL：
// 「账号不存在 / 口令错 / 存储值损坏」三者的同形处理、禁用后吊销全部会话、
// 改密后吊销全部会话，全部由域服务（user.go / admin.go / password.go）完成。
//
// # API 契约（docs/API-DESIGN.md §1、§2.2）
//
//   - 路由挂在 `/api/v1` 下：`/client/auth/*`、`/admin/identity/*`
//   - 成功：直接返回数据；列表用 `{data, meta, links}`（httpx.NewPage）
//   - 错误：RFC 9457 `application/problem+json`（统一经 errs.WriteProblem）
//   - **不用 code=0 信封**
//   - ID 对外是字符串（避免 JS 大整数精度丢失），内部仍是 uint64
//   - 金额（total_sales_cents）是 int64 分，不转字符串、不转 float
//
// # 两条登录红线（本文件是它们最后的守门人）
//
//  1. **登录是公开路由**：handler 不读 claims（匿名请求没有 claims）。
//     反过来，登出/当前用户/改密**必须**从 claims 取用户 ID，绝不接受
//     查询参数或请求体里的 `user_id`（否则任何登录用户都能操作他人账号）。
//  2. **登录失败不区分「账号不存在」与「口令错误」**：服务层已把两者都归为
//     `IDN_UNAUTHENTICATED`，本层再经 `writeLoginFailure` 把它**重写成同一条**
//     固定 detail 的 401。这样即使将来有人在服务层给其中一条加了口径，响应体
//     也不会变成账号枚举结果集。管理端同形（口令正确后才允许出现 403 禁用）。
//
// # claims 的获取方式
//
// `Deps.ClaimsFrom` 是注入的只读访问器（签名与设计文档中的
// `authz.ClaimsFrom(ctx) (*authz.Claims, bool)` 一致），与 finance/billing/catalog
// 的写法一致。该访问器目前在 `platform/authz` 尚未提供（见
// docs/design/p1/BILLING-LIFECYCLE.md §7.3），且本批次不得改动 platform 层。
//
// # 令牌签发/吊销
//
// 登录只负责「校验凭据」，令牌由 `platform/authz.Manager` 签发。域服务不
// import authz（它自己的 SessionRevoker 契约就说明了这个边界），因此本层定义
// `TokenIssuer` / `TokenRevoker` 两个最小接口，由 cmd/ 注入 *authz.Manager。
// 文件末尾的编译期断言保证二者与 authz.Manager 的真实签名一致。
package identity

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/ratelimit"
)

const (
	// clientLoginBodyLimit 是登录请求体的上限（账号 + 口令 + 可选 captcha）。
	// 默认 1MB 对一个登录请求过大：更大的体积只可能是攻击流量。
	clientLoginBodyLimit = 8 << 10
	// clientProfileBodyLimit 是改资料请求体的上限（三个短字段）。
	clientProfileBodyLimit = 16 << 10

	// adminUsersDefaultPageSize 是管理端会员列表的默认每页条数（API-DESIGN §1.2：admin 20）。
	adminUsersDefaultPageSize = 20

	// maxSearchKeywordRunes 是 `q` 的长度上限（OpenAPI `adminListUsers` 为 100）。
	maxSearchKeywordRunes = 100
	// maxCompanyRunes 对齐 identity_users.company 的 VARCHAR(100)。
	// 模型层没有为它定义常量（该列不参与鉴权），这里只为 422 定位到字段。
	maxCompanyRunes = 100
	// maxUserAgentRunes 对齐 LoginEnv.Validate 的 browser 列宽（VARCHAR(64)）。
	//
	// 真实 User-Agent 经常超过 64 字符。若原样传给服务层，LoginEnv.Validate
	// 会以 422 拒绝——表现为「某些浏览器就是登不上」。因此在**传输层**按 rune
	// 截断：审计列只要一个可读前缀，认证结论与 UA 无关。
	maxUserAgentRunes = 64

	// maxPageParam 是 page 的上界。
	//
	// Offset 是 `(page-1)*page_size` 的整数乘法；放任 page 取到 int32 上限会让
	// 乘积溢出成负数，SQL OFFSET 直接报错或返回错误数据。取
	// (MaxInt32 / MaxPageSize) + 1，保证乘积不溢出 int32。
	maxPageParam = math.MaxInt32/httpx.MaxPageSize + 1

	// pathParamID 是 chi 路由里的 ID 参数名。
	pathParamID = "id"
)

// 查询参数 `status` 的取值（OpenAPI `AdminListUsersParams`）。
const (
	statusParamActive   = "active"
	statusParamDisabled = "disabled"
)

// 响应里枚举值的稳定字符串形式（前端按它做展示与筛选，改动须同步契约）。
const (
	labelNone             = "none"
	labelPending          = "pending"
	labelVerified         = "verified"
	labelFailed           = "failed"
	labelUnknown          = "unknown"
	labelTokenBearer      = "Bearer"
	detailLoginRejected   = "账号或口令错误"
	detailMissingAuth     = "缺少认证信息"
	errorDetailBadSubject = "令牌主体不是合法的用户 ID"
)

// TokenIssuer 是访问令牌签发能力（*authz.Manager 满足）。
//
// 只取 `Issue`：本层没有其他令牌操作，暴露面越窄越好。
type TokenIssuer interface {
	Issue(subject, principal string, scopes []string) (*authz.IssuedToken, error)
}

// TokenRevoker 是单令牌吊销能力（*authz.Manager 满足）。
//
// 登出只吊销**当前**令牌（其它设备不受影响）；改密/禁用走服务层的
// SessionRevoker（主体级水位），两者语义不同，不要混用。
// TokenRevoker 是「让凭据立即失效」的能力。
//
// 方法分离的理由（红队「严重-1」）：
//   - `Revoke` 只按 jti 拉黑**一个** access token——精确，但管不到刷新令牌；
//   - `RevokeAllForSubject` 写**主体水位**，`iat < waterline` 的凭据一律失效，
//     能覆盖该用户已签发的全部 access 与 refresh token。
//
// 登出必须两者都做：只做前者时，被偷的刷新令牌在登出后仍能续期到它的
// 自然到期日（7 天），登出形同虚设。
type TokenRevoker interface {
	Revoke(ctx context.Context, c *authz.Claims) error
	RevokeAllForSubject(ctx context.Context, principal, subject string) error
}

// UserListQuery 是管理端会员列表的查询条件。
//
// Status / CustomerType 为 nil 表示不过滤。分页由 HTTP 层归一化后传入，
// 服务实现不得再做 page→offset 的二次换算（两处各算一次必然漂移）。
type UserListQuery struct {
	Status       *UserStatus
	CustomerType *CustomerType
	// Keyword 按账号 / 手机号 / 邮箱模糊搜索；空串表示不搜索。
	Keyword string
	Limit   int32
	Offset  int32
}

// UserSummary 是会员列表的**脱敏**行视图（不含口令哈希、不含完整 PII）。
//
// 必须与 User 分开：列表一次返回 N 行，任何一次把 User 直接透出都会把
// 口令哈希与完整手机号带进前端缓存。EmailMasked 由实现方负责脱敏；
// 当前没有 email_masked 列，实现方可返回 nil（响应里是 null）。
type UserSummary struct {
	ID                 uint64
	Account            string
	DisplayName        string
	CustomerType       CustomerType
	MemberLevelID      *uint64
	PhoneMasked        *string
	EmailMasked        *string
	VerificationStatus VerificationStatus
	TotalSalesCents    int64
	Status             UserStatus
	CreatedAt          time.Time
}

// UserDirectory 是会员列表读取能力。
//
// 以接口而不是具体服务注入：域服务目前**没有**列表用例（用户列表需要
// 跨行的 status / customer_type / 模糊搜索组合），本层定义消费方契约，
// 由 cmd/ 用 db/gen 的 ListUsers/CountUsers 适配实现。
//
// 实现方要求：
//   - 必须真正应用所有非 nil 过滤条件；做不到就返回错误，**不得静默忽略**
//     （静默忽略会让「筛选没生效」变成难查的线上问题）；
//   - 软删行不得出现在列表里；
//   - 只返回脱敏列，不得读取 password_hash / phone / id_card_encrypted。
type UserDirectory interface {
	ListUsers(ctx context.Context, q UserListQuery) ([]UserSummary, int64, error)
}

// ProfilePatch 是改资料的增量字段（nil = 该字段不变）。
type ProfilePatch struct {
	DisplayName *string
	Company     *string
	// Timezone 在 identity_users 里**没有对应列**（见 000014 迁移）。
	// 本层只做透传：是否落库、落到哪里（如 settings）由注入的实现决定；
	// 实现不支持时应返回 422，而不是假装成功。
	Timezone *string
}

// ProfileUpdater 是「会员更新自己的资料」能力。
//
// 域服务目前只有只读的 Profile()，写路径（列白名单 + 长度校验 + 审计）
// 属于服务层职责，本层不替它决定。接口注入还让 HTTP 层可以在单测里
// 断言「handler 传下去的 patch 到底是什么」。
type ProfileUpdater interface {
	UpdateProfile(ctx context.Context, userID uint64, patch ProfilePatch) (*UserProfile, error)
}

// HandlerDeps 是 HTTP 层的依赖集合。
//
// 全部字段**必须非 nil**：身份链路上缺任何一环都应启动失败，而不是运行时
// 降级（例如缺 Revoker 会导致登出静默不生效）。
type HandlerDeps struct {
	// Users 是会员用例层（登录 / 详情 / 启用禁用 / 改密）。
	Users *UserService
	// Admins 是管理员用例层（登录 / 审计 / 权限）。
	Admins *AdminService
	// Directory 提供管理端会员列表。
	Directory UserDirectory
	// Profiles 提供会员自助改资料。
	Profiles ProfileUpdater
	// UserServices 提供管理端「某会员的服务实例」列表（数据归 catalog 域）。
	UserServices UserServiceLister
	// VerificationDirectory 提供管理端实名审核列表（只读）。
	VerificationDirectory VerificationDirectory
	// VerificationStats 读实名概览计数；可为 nil（未注入时 summary 端点 500）。
	VerificationStats AdminVerificationStatsReader
	// UserDetails 提供详情页的额外运营字段（admin_note / 推广大使档位）。
	UserDetails AdminUserDetailReader
	// Verifications 是实名状态机（approve/reject 的 CAS 推进）。
	Verifications *VerificationService
	// ClaimsFrom 读取中间件写入 context 的已校验 claims（装配层注入）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
	// Issuer 签发访问令牌（装配层注入 *authz.Manager）。
	Issuer TokenIssuer
	// Revoker 吊销当前令牌（登出）。
	Revoker TokenRevoker
	// RefreshTokens 签发刷新令牌，口令登录与验证码登录共用同一写出路径。
	//
	// **可为 nil**：未注入时不返回 refresh_token（契约中该字段可选），
	// 不得伪造字段；装配层应注入与 AuthExtra 相同的 codec。
	RefreshTokens RefreshTokenCodec
	// APIKeys 读/切换会员 API 密钥。
	//
	// **可为 nil**：密钥能力是新增的，未接线时相关路由不挂载（404 而非 500）。
	// 这与其它必填依赖不同——缺它不影响登录、资料、认证等核心路径。
	APIKeys APIKeyRepository
	// APIKeyAdmin 是会员 API 密钥的写路径（创建/更新/删除/调用记录）。
	//
	// **可为 nil**，理由同 APIKeys：它比读路径多一项加密器依赖，
	// 未接线时只是那四条写路由不挂载。
	APIKeyAdmin APIKeyAdmin
	// Clock 为 nil 时用 time.Now（DTO 的派生字段 enabled 依赖它）。
	Clock func() time.Time
	// Roles 是管理端角色的写路径（列表 / 新建 / 修改 / 删除 / 复制）。
	//
	// **可为 nil**：角色管理不在登录、资料、认证等核心路径上，未接线时
	// 角色路由不挂载（404 而非 500），与 APIKeys 同一处理方式。
	Roles *RoleService
	// Limiter 是登录/认证端点的限流器（防撞库、防暴力破解）。
	//
	// **可为 nil**：未接线时登录不限流（降级而非拒绝）——安全属性有损，
	// 但不会让登录完全不可用。生产装配必须注入。见 requireAuth 注释。
	Limiter ratelimit.AllowChecker
}

// Handler 是 identity 域的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewHandler 构造。
type Handler struct {
	users     *UserService
	admins    *AdminService
	directory UserDirectory
	profiles  ProfileUpdater
	// userServices / verificationDirectory / verifications 支撑管理端审核与
	// 跨域服务列表（见 admin_ops.go）。三者都必须非 nil。
	userServices          UserServiceLister
	verificationDirectory VerificationDirectory
	// verificationStats 为 nil 时 summary 端点返回 500（不编造 0）。
	verificationStats AdminVerificationStatsReader
	userDetails       AdminUserDetailReader
	verifications     *VerificationService
	claimsFrom        func(ctx context.Context) (*authz.Claims, bool)
	issuer            TokenIssuer
	revoker           TokenRevoker
	// refreshTokens 为 nil 时登录只返回 access_token（契约可选字段）。
	refreshTokens RefreshTokenCodec
	// apiKeys 读/切换 API 密钥；nil 表示未接线，此时不挂载密钥路由（见 apikey.go）。
	apiKeys APIKeyRepository
	// apiKeyAdmin 是密钥写路径（创建/更新/删除/调用记录）。
	//
	// **可为 nil**：它比读路径多一项「加密器」依赖。未接线时那四条路由不挂载，
	// 而 list / disable / enable 仍然可用（两者独立，见 apikey.go 的文件头）。
	apiKeyAdmin APIKeyAdmin
	// roles 是角色写路径；nil 表示未接线，此时不挂载角色路由（见 role_http.go）。
	roles *RoleService
	// limiter 是登录/认证端点的限流器；nil 表示未接线（不限流）。
	limiter ratelimit.AllowChecker
	// clock 是服务层与 DTO 共用的时钟；nil 时用 time.Now。
	clock func() time.Time
}

// NewHandler 构造 Handler；任一依赖为 nil 即拒绝（fail-closed）。
//
//nolint:gocritic // hugeParam：HandlerDeps 只在启动期传入一次，按值传递让调用方无需关心逃逸与生命周期；指针化会让「零值 HandlerDeps」变成可解引用的错误形态。
func NewHandler(deps HandlerDeps) (*Handler, error) {
	switch {
	case deps.Users == nil:
		return nil, errors.New("identity: HandlerDeps.Users 不能为 nil（handler 装配缺失）")
	case deps.Admins == nil:
		return nil, errors.New("identity: HandlerDeps.Admins 不能为 nil（handler 装配缺失）")
	case deps.Directory == nil:
		return nil, errors.New("identity: HandlerDeps.Directory 不能为 nil（否则管理端列表无法取数）")
	case deps.Profiles == nil:
		return nil, errors.New("identity: HandlerDeps.Profiles 不能为 nil（否则改资料无实现）")
	case deps.UserServices == nil:
		return nil, errors.New("identity: HandlerDeps.UserServices 不能为 nil（否则管理端服务列表无法取数）")
	case deps.VerificationDirectory == nil:
		return nil, errors.New("identity: HandlerDeps.VerificationDirectory 不能为 nil（否则实名审核列表无法取数）")
	case deps.UserDetails == nil:
		return nil, errors.New("identity: HandlerDeps.UserDetails 不能为 nil（否则详情页缺运营字段）")
	case deps.Verifications == nil:
		return nil, errors.New("identity: HandlerDeps.Verifications 不能为 nil（否则审核无法推进状态）")
	case deps.ClaimsFrom == nil:
		return nil, errors.New("identity: HandlerDeps.ClaimsFrom 不能为 nil（否则无法取当前用户）")
	case deps.Issuer == nil:
		return nil, errors.New("identity: HandlerDeps.Issuer 不能为 nil（否则登录无法签发令牌）")
	case deps.Revoker == nil:
		return nil, errors.New("identity: HandlerDeps.Revoker 不能为 nil（否则登出静默不生效）")
	}
	return &Handler{
		apiKeys:               deps.APIKeys,
		apiKeyAdmin:           deps.APIKeyAdmin,
		roles:                 deps.Roles,
		limiter:               deps.Limiter,
		clock:                 deps.Clock,
		users:                 deps.Users,
		admins:                deps.Admins,
		directory:             deps.Directory,
		profiles:              deps.Profiles,
		userServices:          deps.UserServices,
		verificationDirectory: deps.VerificationDirectory,
		verificationStats:     deps.VerificationStats,
		userDetails:           deps.UserDetails,
		verifications:         deps.Verifications,
		claimsFrom:            deps.ClaimsFrom,
		issuer:                deps.Issuer,
		revoker:               deps.Revoker,
		refreshTokens:         deps.RefreshTokens,
	}, nil
}

// MountPublic 注册公开路由（**不得**套鉴权中间件）。
//
// 登录是匿名入口：装配层若误把它放进 requireAuth 分组，所有用户都会在
// 拿到令牌之前先收到 401——这是最容易犯且最容易被「本地测试有 token」掩盖的错。
func (h *Handler) MountPublic(r chi.Router) {
	r.Post("/client/auth/login", h.handleClientLogin)
	r.Post("/admin/auth/login", h.handleAdminLogin)
}

// MountClient 注册会员端路由（装配层负责套 `requireAuth(manager, authz.TypClient)`）。
func (h *Handler) MountClient(r chi.Router) {
	r.Post("/client/auth/logout", h.handleClientLogout)
	r.Get("/client/auth/me", h.handleClientGetMe)
	r.Patch("/client/auth/me", h.handleClientUpdateMe)
	// API-DESIGN §2.2 与 api/openapi.yaml 写的是 PUT；本批次执行卡写的是 POST。
	// 两条都注册到同一处理器：语义完全一致（改密后吊销全部会话），
	// 客户端按任一份文档实现都能用；待契约收敛后删除其一。
	r.Post("/client/auth/me/password", h.handleClientChangePassword)
	r.Put("/client/auth/me/password", h.handleClientChangePassword)
	// API 密钥：repo 未接线时不挂载（见 apikey.go 的 mountAPIKeyRoutes 注释）。
	h.mountAPIKeyRoutes(r)
}

// MountAdmin 注册管理端路由（装配层负责套 `requireAuth(manager, authz.TypAdmin)`）。
func (h *Handler) MountAdmin(r chi.Router) {
	// 自助会话：刷新页面重建权限、主动登出。
	// 与 MFA 自助同属「只校验 admin 令牌、不校验具体权限码」的那一组。
	r.Get("/admin/auth/me", h.handleAdminGetMe)
	r.Post("/admin/auth/logout", h.handleAdminLogout)
	r.Get("/admin/identity/users", h.handleAdminListUsers)
	r.Get("/admin/identity/users/{id}", h.handleAdminGetUser)
	r.Post("/admin/identity/users/{id}/disable", h.handleAdminDisableUser)
	r.Post("/admin/identity/users/{id}/enable", h.handleAdminEnableUser)
	// 跨域：服务实例归 catalog，由注入的 UserServiceLister 提供数据。
	r.Get("/admin/identity/users/{id}/services", h.handleAdminListUserServices)
	// 实名审核（见 admin_ops.go）；{id} 是会员 ID，状态挂在 identity_users。
	r.Get("/admin/identity/verifications", h.handleAdminListVerifications)
	r.Post("/admin/identity/verifications/{id}/approve", h.handleAdminApproveVerification)
	r.Post("/admin/identity/verifications/{id}/reject", h.handleAdminRejectVerification)
	// `/summary` 静态段优先于 `{id}`，顺序不影响匹配，但写在前面更清楚。
	r.Get("/admin/identity/verifications/summary", h.handleAdminVerificationStats)
	// 角色写路径（见 role_http.go）；未接线时不挂载（404 而非 500）。
	h.mountRoleRoutes(r)
}

// Routes 返回包含本域全部路由的子路由器。
//
// 生产装配应分别调用 MountPublic / MountClient / MountAdmin，以便套不同
// （或不套）鉴权中间件；Routes 主要用于测试。**不要**与 Mount* 同时挂到
// 同一个 router 上（chi 会因重复路径 panic）。
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountPublic(r)
	h.MountClient(r)
	h.MountAdmin(r)
	return r
}

// ── 公开端：登录 ────────────────────────────────────────────────────────

// handleClientLogin 处理 POST /client/auth/login（公开）。
//
// 不读 claims：匿名请求没有 claims，读它只会换来 401 或 nil 解引用。
// allowAuth 对认证端点按 (route + 客户端 IP) 限流，超限写 429 并返回 false。
//
// 限流 key 带端点名与 IP：不带端点名会让登录与注册共用配额，不带 IP 会让
// 一个攻击者耗光所有人的配额。limiter 为 nil 表示未接线（不限流）。
func (h *Handler) allowAuth(w http.ResponseWriter, r *http.Request, route string) bool {
	if h.limiter == nil {
		return true
	}
	res, rlErr := h.limiter.Allow(r.Context(), "identity:auth:"+route+":"+clientIP(r), ratelimit.AuthAttempt)
	if rlErr != nil {
		h.writeError(w, r, errs.New(errs.CodePLTInternal, "限流服务暂时不可用"))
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

func (h *Handler) handleClientLogin(w http.ResponseWriter, r *http.Request) {
	if !h.allowAuth(w, r, "client-login") {
		return
	}
	var body clientLoginRequest
	if err := httpx.DecodeJSON(w, r, &body, clientLoginBodyLimit); err != nil {
		h.writeError(w, r, err)
		return
	}
	account, err := validateLoginAccount(body.Account)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	// **禁止**在登录路径上施加新口令的长度下限（PASSWORD-HASH F-2）：
	// 存量里可能存在 <6 位的旧口令，加了就永远登不上。只拦 Verifier 的
	// 明文上限（1024 字节），它是 CPU 放大防护，不涉及口令策略。
	if len(body.Password) > maxPlaintextBytes {
		h.writeError(w, r, invalidField("password", "口令过长"))
		return
	}

	res, err := h.users.Login(r.Context(), account, []byte(body.Password), loginEnvFrom(r))
	if err != nil {
		h.writeLoginFailure(w, r, err)
		return
	}

	h.writeLoginTokens(w, r, res.User.ID, http.StatusOK, "")
}

// handleAdminLogin 处理 POST /admin/auth/login（公开）。
//
// 失败同形：账号不存在、口令错、存储值损坏全部是 IDN_UNAUTHENTICATED；
// 只有**口令已正确**的禁用账号才会得到 403（由服务层保证）。
func (h *Handler) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	if !h.allowAuth(w, r, "admin-login") {
		return
	}
	var body adminLoginRequest
	if err := httpx.DecodeJSON(w, r, &body, clientLoginBodyLimit); err != nil {
		h.writeError(w, r, err)
		return
	}
	username := strings.TrimSpace(body.Username)
	if username == "" {
		h.writeError(w, r, invalidField("username", "不能为空"))
		return
	}
	if utf8.RuneCountInString(username) > maxAdminUsernameLen {
		h.writeError(w, r, invalidField("username", "长度超出上限"))
		return
	}
	if len(body.Password) > maxPlaintextBytes {
		h.writeError(w, r, invalidField("password", "口令过长"))
		return
	}

	res, err := h.admins.Login(r.Context(), username, []byte(body.Password), loginEnvFrom(r))
	if err != nil {
		h.writeLoginFailure(w, r, err)
		return
	}
	// 已启用双因素：**不签发令牌**，只回一次性挑战（第二步走 /admin/auth/login/mfa）。
	// 响应里 admin 只放身份摘要，roles/scopes 在第二步成功后才给出——
	// 提前下发等于让「密码正确」这一步就拿到了权限清单。
	if res.MFARequired {
		httpx.WriteJSON(w, http.StatusOK, adminMFARequiredResponse{
			MFARequired:    true,
			ChallengeToken: res.ChallengeToken,
			Admin: adminIdentityDTO{
				ID:          idString(res.Admin.ID),
				Username:    res.Admin.Username,
				DisplayName: res.Admin.Nickname,
			},
		})
		return
	}
	token, err := h.issueToken(res.Admin.ID, authz.TypAdmin, res.Scopes)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAdminLoginResponse(token, res))
}

// handleAdminGetMe 处理 GET /admin/auth/me。
//
// 身份只来自 claims，权限码每次回源重算（不读令牌里的 scopes）：
// 管理员改完角色后刷新页面就应当生效，而不是等令牌过期。
func (h *Handler) handleAdminGetMe(w http.ResponseWriter, r *http.Request) {
	adminID, err := h.adminUserID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	profile, err := h.admins.Profile(r.Context(), adminID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAdminMeResponse(profile))
}

// handleAdminLogout 处理 POST /admin/auth/logout。
//
// 与会员端登出同口径（见 handleClientLogout 的长注释）：先按 jti 吊销当前令牌，
// 再写主体水位覆盖该管理员的其它会话。管理端会话权限更大，既然不做区分，
// 就不能只吊销「本设备」。
func (h *Handler) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	c, err := h.adminClaims(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if revErr := h.revoker.Revoke(r.Context(), c); revErr != nil {
		h.writeError(w, r, errs.New(errs.CodePLTInternal, "登出失败，请重试").WithCause(revErr))
		return
	}
	if subErr := h.revoker.RevokeAllForSubject(r.Context(), authz.TypAdmin, c.Subject); subErr != nil {
		slog.WarnContext(r.Context(), "登出时写主体水位失败：其它会话可能仍可用",
			slog.String("subject", c.Subject),
			slog.String("error", subErr.Error()))
	}
	httpx.NoContent(w)
}

// ── 会员端 ──────────────────────────────────────────────────────────────

// handleClientLogout 处理 POST /client/auth/logout。
//
// # 为什么既要按 jti 吊销，又要写主体水位（红队「严重-1」）
//
// 只吊销当前 access token 的 jti 时，**刷新令牌完全不受影响**：
// 它按自己的 jti 与主体水位校验，两者都没变，于是一把被偷的 refresh token
// 在用户「退出登录」后仍能续期到 7 天后——登出形同虚设。
//
// 写主体水位（`iat < waterline` 一律失效）能覆盖该用户**已签发的全部凭据**，
// 包括刷新令牌。代价是「登出会踢掉其它设备」——但这正是安全的默认方向：
// 用户主动登出时期望的是「我的凭据不再可用」，而不是「只在这台机器上失效」。
// 需要「只登出本设备」语义时应显式传参，而不是把默认做成不安全的那个。
func (h *Handler) handleClientLogout(w http.ResponseWriter, r *http.Request) {
	c, err := h.clientClaims(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	// 先按 jti 吊销当前令牌（精确、立即可见）。
	if revErr := h.revoker.Revoke(r.Context(), c); revErr != nil {
		h.writeError(w, r, errs.New(errs.CodePLTInternal, "登出失败，请重试").WithCause(revErr))
		return
	}
	// 再写主体水位，覆盖该用户的刷新令牌与其它设备的 access token。
	//
	// 失败只记日志、**不改变响应**：jti 已吊销，当前令牌必然失效；
	// 水位写失败只意味着「刷新令牌仍可用」，而这属于需要运维介入的
	// 降级状态——不该让用户看到「登出失败」（他会反复重试并困惑）。
	if subErr := h.revoker.RevokeAllForSubject(r.Context(), authz.TypClient, c.Subject); subErr != nil {
		slog.WarnContext(r.Context(), "登出时写主体水位失败：刷新令牌可能仍可用",
			slog.String("subject", c.Subject),
			slog.String("error", subErr.Error()))
	}
	httpx.NoContent(w)
}

// handleClientGetMe 处理 GET /client/auth/me。
//
// 用户身份只来自 claims；Profile 只回脱敏字段（不含口令哈希、不含完整手机号）。
func (h *Handler) handleClientGetMe(w http.ResponseWriter, r *http.Request) {
	userID, err := h.clientUserID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	profile, err := h.users.Profile(r.Context(), userID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newClientProfileDTO(profile))
}

// handleClientUpdateMe 处理 PATCH /client/auth/me。
//
// 只做字段级校验（列宽）；「哪些字段允许改、改了要不要审计」由
// ProfileUpdater 的实现决定。
func (h *Handler) handleClientUpdateMe(w http.ResponseWriter, r *http.Request) {
	userID, err := h.clientUserID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body clientUpdateMeRequest
	if derr := httpx.DecodeJSON(w, r, &body, clientProfileBodyLimit); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	patch, err := buildProfilePatch(body)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	profile, err := h.profiles.UpdateProfile(r.Context(), userID, patch)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newClientProfileDTO(profile))
}

// handleClientChangePassword 处理 POST/PUT /client/auth/me/password。
//
// 服务层在成功后**吊销该用户全部会话**（主体级水位），所以本层只需 204：
// 当前令牌也随之失效，客户端应回登录页。
func (h *Handler) handleClientChangePassword(w http.ResponseWriter, r *http.Request) {
	userID, err := h.clientUserID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body clientChangePasswordRequest
	if derr := httpx.DecodeJSON(w, r, &body, clientProfileBodyLimit); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	if body.CurrentPassword == "" {
		h.writeError(w, r, invalidField("current_password", "不能为空"))
		return
	}
	if body.NewPassword == "" {
		h.writeError(w, r, invalidField("new_password", "不能为空"))
		return
	}
	if err := h.users.ChangePassword(r.Context(), userID,
		[]byte(body.CurrentPassword), []byte(body.NewPassword)); err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// ── 管理端 ──────────────────────────────────────────────────────────────

// handleAdminListUsers 处理 GET /admin/identity/users。
func (h *Handler) handleAdminListUsers(w http.ResponseWriter, r *http.Request) {
	preq, ok := h.beginAdminList(w, r)
	if !ok {
		return
	}
	q, err := parseUserListQuery(r, preq)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	rows, total, err := h.directory.ListUsers(r.Context(), q)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	items := make([]adminUserDTO, 0, len(rows))
	for i := range rows {
		items = append(items, newAdminUserDTOFromSummary(&rows[i]))
	}
	writeAdminListPage(w, r, preq, total, items)
}

// beginAdminList 是管理端列表的公共前置：鉴权 + 分页解析 + page 上界收敛。
//
// 抽出来是为了让四个管理端列表（会员 / 服务 / 实名）走**同一份**分页与鉴权
// 口径——任何一处单独写都会在 page 溢出或 claims 缺失时产生不同行为。
// 返回 false 表示响应已写出（错误已映射），调用方直接 return。
func (h *Handler) beginAdminList(w http.ResponseWriter, r *http.Request) (httpx.PageRequest, bool) {
	if err := h.requireAdmin(r.Context()); err != nil {
		h.writeError(w, r, err)
		return httpx.PageRequest{}, false
	}
	preq, err := httpx.ParsePage(r, adminUsersDefaultPageSize, nil)
	if err != nil {
		h.writeError(w, r, err)
		return httpx.PageRequest{}, false
	}
	return clampPage(preq), true
}

// writeAdminListPage 写出列表分页信封（total 已安全收敛到 int）。
func writeAdminListPage[T any](w http.ResponseWriter, r *http.Request,
	preq httpx.PageRequest, total int64, items []T) {
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, safeTotal(total), items, r))
}

// handleAdminGetUser 处理 GET /admin/identity/users/{id}。
//
// 详情允许看到比列表更多的运营字段，但**仍然不含**口令哈希、完整手机号、
// 证件号密文：这些列没有任何管理端展示需求，多回一列就多一份泄露面。
func (h *Handler) handleAdminGetUser(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		h.writeError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	u, err := h.users.Get(r.Context(), id)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	// 详情页额外运营字段（admin_note / promotion_ambassador_id）单独一次定点读：
	// 它们不在 User 的 25 列契约里（见 admin_ops.go 的 AdminUserDetail 注释）。
	// 读失败按「会员不存在」之外的仓储故障处理，不返回半份详情。
	detail, derr := h.userDetails.GetAdminUserDetail(r.Context(), id)
	if derr != nil {
		h.writeError(w, r, derr)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAdminUserDTOFromUser(u, detail))
}

// handleAdminDisableUser 处理 POST /admin/identity/users/{id}/disable。
//
// 服务层顺序是「先落库禁用、再吊销全部会话」；吊销失败会返回 500，
// 此时账号已禁用但旧令牌可能仍在有效期内——响应必须如实反映，不能报成功。
func (h *Handler) handleAdminDisableUser(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		h.writeError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if err := h.users.DisableUser(r.Context(), id); err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// handleAdminEnableUser 处理 POST /admin/identity/users/{id}/enable。
//
// 启用**不**吊销会话（服务层语义）：禁用期间的会话已被吊销且水位仍在
// 有效期内，用户必须重新登录。
func (h *Handler) handleAdminEnableUser(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		h.writeError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if err := h.users.EnableUser(r.Context(), id); err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// ── 身份与请求解析 ──────────────────────────────────────────────────────

// claims 读取中间件写入的 claims；缺失即 401（不是 500、也不是匿名放行）。
func (h *Handler) claims(ctx context.Context) (*authz.Claims, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return nil, errs.New(errs.CodeIDNUnauthenticated, detailMissingAuth)
	}
	return c, nil
}

// clientUserID 返回 client 端当前用户 ID；角色不符 403，主体非法 403。
//
// **不得回退到 0**：0 在服务层会被当成「系统」或直接判非法，两种都不是
// 「当前用户」的合理替代。
func (h *Handler) clientUserID(ctx context.Context) (uint64, error) {
	c, err := h.clientClaims(ctx)
	if err != nil {
		return 0, err
	}
	return subjectID(c)
}

// clientClaims 读取 claims 并校验令牌端为 client。
func (h *Handler) clientClaims(ctx context.Context) (*authz.Claims, error) {
	c, err := h.claims(ctx)
	if err != nil {
		return nil, err
	}
	if terr := authz.RequireType(c, authz.TypClient); terr != nil {
		return nil, terr
	}
	return c, nil
}

// requireAdmin 校验管理端令牌。
func (h *Handler) requireAdmin(ctx context.Context) error {
	c, err := h.claims(ctx)
	if err != nil {
		return err
	}
	return authz.RequireType(c, authz.TypAdmin)
}

// adminUserID 返回管理端当前管理员 ID；角色不符 403，主体非法 403。
func (h *Handler) adminUserID(ctx context.Context) (uint64, error) {
	c, err := h.adminClaims(ctx)
	if err != nil {
		return 0, err
	}
	return subjectID(c)
}

// adminClaims 读取 claims 并校验令牌端为 admin。
func (h *Handler) adminClaims(ctx context.Context) (*authz.Claims, error) {
	c, err := h.claims(ctx)
	if err != nil {
		return nil, err
	}
	if terr := authz.RequireType(c, authz.TypAdmin); terr != nil {
		return nil, terr
	}
	return c, nil
}

// subjectID 把 claims.sub 解析为 uint64 用户 ID。
func subjectID(c *authz.Claims) (uint64, error) {
	id, err := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if err != nil || id == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, errorDetailBadSubject)
	}
	return id, nil
}

// pathID 解析路径参数 `{id}`（正整数）。
func pathID(r *http.Request) (uint64, error) {
	return positiveUint64(chi.URLParam(r, pathParamID), pathParamID)
}

// positiveUint64 解析正整数。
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

// validateLoginAccount 校验登录账号的**语法**（不判断账号是否存在）。
func validateLoginAccount(raw string) (string, error) {
	account := strings.TrimSpace(raw)
	if account == "" {
		return "", invalidField("account", "不能为空")
	}
	if utf8.RuneCountInString(account) > maxAccountLen {
		return "", invalidField("account", "长度超出上限")
	}
	return account, nil
}

// parseUserListQuery 解析管理端列表的过滤条件与分页。
//
// 枚举值用白名单（而不是原样透传）：未知取值要么是客户端拼错、要么是新枚举
// 未同步，静默当成「不过滤」会返回一整页用户，看起来像筛选生效了。
func parseUserListQuery(r *http.Request, preq httpx.PageRequest) (UserListQuery, error) {
	query := r.URL.Query()
	q := UserListQuery{
		Limit:  clampToInt32(preq.PageSize),
		Offset: clampToInt32(preq.Offset()),
	}

	switch raw := strings.TrimSpace(query.Get("status")); raw {
	case "":
		// 不过滤
	case statusParamActive:
		s := UserActive
		q.Status = &s
	case statusParamDisabled:
		s := UserDisabled
		q.Status = &s
	default:
		return UserListQuery{}, invalidField("status", "只支持 active / disabled")
	}

	if raw := strings.TrimSpace(query.Get("customer_type")); raw != "" {
		ct := CustomerType(raw)
		if !ct.Valid() {
			return UserListQuery{}, invalidField("customer_type",
				"只支持 personal / enterprise / channel")
		}
		q.CustomerType = &ct
	}

	keyword := strings.TrimSpace(query.Get("q"))
	if utf8.RuneCountInString(keyword) > maxSearchKeywordRunes {
		return UserListQuery{}, invalidField("q", "长度超出上限")
	}
	q.Keyword = keyword

	return q, nil
}

// buildProfilePatch 把请求体转换成增量 patch（nil = 不变）。
func buildProfilePatch(body clientUpdateMeRequest) (ProfilePatch, error) {
	var patch ProfilePatch
	if body.DisplayName != nil {
		v := strings.TrimSpace(*body.DisplayName)
		if utf8.RuneCountInString(v) > maxDisplayNameLen {
			return ProfilePatch{}, invalidField("display_name", "长度超出上限")
		}
		patch.DisplayName = &v
	}
	if body.Company != nil {
		v := strings.TrimSpace(*body.Company)
		if utf8.RuneCountInString(v) > maxCompanyRunes {
			return ProfilePatch{}, invalidField("company", "长度超出上限")
		}
		patch.Company = &v
	}
	if body.Timezone != nil {
		v := strings.TrimSpace(*body.Timezone)
		if utf8.RuneCountInString(v) > maxUserAgentRunes {
			return ProfilePatch{}, invalidField("timezone", "长度超出上限")
		}
		patch.Timezone = &v
	}
	if patch.DisplayName == nil && patch.Company == nil && patch.Timezone == nil {
		return ProfilePatch{}, invalidField("body", "至少提供一个可修改字段")
	}
	return patch, nil
}

// loginEnvFrom 抽取登录环境（IP + UA 前缀），用于审计与管理端快照。
//
// IP 只取连接对端：`X-Forwarded-For` 是客户端可伪造的，网关未做可信代理时
// 采信它等于让审计里的 IP 变成攻击者填的值。
func loginEnvFrom(r *http.Request) LoginEnv {
	return LoginEnv{
		ClientIP: clientIP(r),
		Browser:  truncRunes(strings.TrimSpace(r.UserAgent()), maxUserAgentRunes),
	}
}

// clientIP 从 RemoteAddr 取 IP（去掉端口）。
func clientIP(r *http.Request) string {
	raw := strings.TrimSpace(r.RemoteAddr)
	host, _, err := net.SplitHostPort(raw)
	if err != nil {
		return raw
	}
	return host
}

// clampPage 限制 page 上界，避免 `(page-1)*size` 溢出。
func clampPage(p httpx.PageRequest) httpx.PageRequest {
	if p.Page > maxPageParam {
		p.Page = maxPageParam
	}
	return p
}

// safeTotal 把 int64 总数安全收敛到 httpx.NewPage 的 int 入参。
func safeTotal(total int64) int {
	if total < 0 {
		return 0
	}
	if total > math.MaxInt32 {
		return math.MaxInt32
	}
	return int(total)
}

// clampToInt32 把分页整数收敛到 int32 范围。
//
// 为什么需要：`page` 与 `page_size` 由调用方给出，clampPage 只钳了 page 的
// 上界，而 `(page-1)*page_size` 的结果仍可能超过 int32（Go 里 int 是 64 位，
// 直接 `int32(...)` 是**截断**而不是溢出报错，会把 offset 变成随机负数）。
// 钳到 MaxInt32 后，SQL 得到的是一个巨大但合法的 OFFSET（返回空页），
// 而不是一条因负 offset 直接报错的查询。
func clampToInt32(v int) int32 {
	if v < 0 {
		return 0
	}
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(v) // 上两行已把范围钳进 int32
}

// ── 令牌 ────────────────────────────────────────────────────────────────

// issueToken 签发访问令牌，并把签发器故障归一为 500。
//
// 空令牌同样按内部错误处理：把 `""` 当 access_token 下发，客户端会以
// 「Bearer 」去调所有接口，401 的现场远离真正的故障点。
func (h *Handler) issueToken(subject uint64, principal string, scopes []string) (*authz.IssuedToken, error) {
	token, err := h.issuer.Issue(idString(subject), principal, scopes)
	if err != nil {
		return nil, errs.New(errs.CodePLTInternal, "签发访问令牌失败").WithCause(err)
	}
	if token == nil || strings.TrimSpace(token.Value) == "" || token.Claims == nil {
		return nil, errs.New(errs.CodePLTInternal, "令牌签发器返回了空令牌")
	}
	return token, nil
}

// tokenExpiresIn 返回 access token 的有效期（秒）。
func tokenExpiresIn(c *authz.Claims) int64 {
	if c == nil {
		return 0
	}
	d := c.ExpiresAt - c.IssuedAt
	if d <= 0 {
		return 0
	}
	return d
}

// ── 错误映射 ────────────────────────────────────────────────────────────

// writeError 把服务层错误映射为 RFC 9457 problem+json。
//
//  1. 业务错误（errs.As 命中）按其错误码原样输出；
//  2. 域哨兵「不存在」→ 404（错误码表暂无专属 IDN 码，用通用 PLT_NOT_FOUND）；
//  3. 其余交给 errs.From 归一为 PLT_INTERNAL（detail 不对外泄露）。
//
// 手写错误 JSON 是禁止的——所有出口都经 errs.WriteProblem。
func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	switch {
	case errors.Is(err, ErrUserNotFound),
		errors.Is(err, ErrAdminNotFound),
		errors.Is(err, ErrRoleNotFound),
		errors.Is(err, ErrMemberLevelNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "资源不存在").WithCause(err))
	case errors.Is(err, ErrAPIKeyNotFound):
		// 密钥的 404 用**自己的文案**：前端要显示「API 密钥不存在」，
		// 而不是泛化的「资源不存在」。越权与不存在在此处同形（都由这个哨兵
		// 承载），因此文案不会泄露「这把密钥存在但不属于你」。
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "API 密钥不存在").WithCause(err))
	default:
		errs.WriteProblem(w, r, errs.From(err))
	}
}

// writeLoginFailure 是登录失败的**唯一**出口（防账号枚举）。
//
// 服务层已把「账号不存在 / 口令错 / 存储值损坏」统一成 IDN_UNAUTHENTICATED，
// 这里再把它重写成固定的 401（固定码 + 固定 detail）：即便将来服务层给某条
// 分支补了 detail，响应体也不会因此变成「这个账号是否存在」的结果集。
// 其余错误（仓储故障、禁用账号）原样交给 writeError。
func (h *Handler) writeLoginFailure(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil && e.Code == errs.CodeIDNUnauthenticated {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, detailLoginRejected))
		return
	}
	h.writeError(w, r, err)
}

// ── 请求体 ──────────────────────────────────────────────────────────────

// clientLoginRequest 是会员登录请求体（OpenAPI clientLogin）。
//
// 保留 Captcha 字段只为**不把契约内的字段判成 unknown**：人机验证
// （C-EXT-004）本批次未接入，内容不参与判定；接入时应在此处校验。
type clientLoginRequest struct {
	Account  string         `json:"account"`
	Password string         `json:"password"`
	Captcha  *captchaAnswer `json:"captcha,omitempty"`
}

// captchaAnswer 是人机验证答案的传输形状（当前仅用于兼容请求体）。
type captchaAnswer struct {
	Provider string `json:"provider,omitempty"`
	Token    string `json:"token,omitempty"`
}

// adminLoginRequest 是管理员登录请求体（OpenAPI adminLogin）。
type adminLoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// clientUpdateMeRequest 是改资料的增量请求体；nil 表示该字段不修改。
type clientUpdateMeRequest struct {
	DisplayName *string `json:"display_name,omitempty"`
	Company     *string `json:"company,omitempty"`
	Timezone    *string `json:"timezone,omitempty"`
}

// clientChangePasswordRequest 是改密请求体。
type clientChangePasswordRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

// ── 响应 DTO 与映射 ─────────────────────────────────────────────────────
//
// 与域模型分开：只暴露该暴露的字段。
//   - 永不含 password_hash / password_algo / id_card_encrypted / phone（完整 PII）
//   - ID 对外是字符串（API-DESIGN §1.1）
//   - 金额是 int64 分，JSON 里仍是整数

// tokenResponse 是仅含 access token 的旧载荷形状。
//
// 客户端登录已统一走 tokenPairDTO（含可选 refresh_token）；本类型保留
// 供兼容测试与不需要刷新令牌的内部路径使用。
type tokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int64  `json:"expires_in"`
}

// newTokenResponse 映射签发结果。
func newTokenResponse(t *authz.IssuedToken) tokenResponse {
	return tokenResponse{
		AccessToken: t.Value,
		TokenType:   labelTokenBearer,
		ExpiresIn:   tokenExpiresIn(t.Claims),
	}
}

// writeTokenPair 是口令登录与验证码登录共用的令牌写出路径。
//
// refreshTokens 为 nil 时只写 access_token（契约字段可选）；
// 注入后签发失败**不得降级**为仅 access——静默缺字段只会让客户端
// 在凭据过期后收到一次莫名其妙的 401。
func writeTokenPair(w http.ResponseWriter, r *http.Request,
	issue func() (*authz.IssuedToken, error),
	refreshTokens RefreshTokenCodec,
	clock func() time.Time,
	userID uint64,
	status int,
	location string,
	writeError func(http.ResponseWriter, *http.Request, error),
) {
	token, err := issue()
	if err != nil {
		writeError(w, r, err)
		return
	}
	var refresh *RefreshToken
	if refreshTokens != nil {
		at := time.Now()
		if clock != nil {
			at = clock()
		}
		rt, rerr := refreshTokens.IssueRefreshToken(r.Context(), idString(userID), at)
		if rerr != nil {
			writeError(w, r, errs.New(errs.CodePLTInternal, "签发刷新令牌失败").WithCause(rerr))
			return
		}
		refresh = rt
	}
	dto := newTokenPairDTO(token, refresh)
	if location != "" {
		httpx.Created(w, location, dto)
		return
	}
	httpx.WriteJSON(w, status, dto)
}

// writeLoginTokens 是 base Handler 的登录令牌写出入口（口令登录使用）。
func (h *Handler) writeLoginTokens(w http.ResponseWriter, r *http.Request,
	userID uint64, status int, location string) {
	writeTokenPair(w, r,
		func() (*authz.IssuedToken, error) { return h.issueToken(userID, authz.TypClient, nil) },
		h.refreshTokens, h.clock, userID, status, location, h.writeError)
}

// adminLoginResponse 是管理员登录成功的载荷。
//
// MFARequired 在成功路径上恒为 false（字段保留是为了与「要求第二步」的响应
// 同形，客户端可以只按一个形状解析）。要求第二步时由 mfa_http.go 的
// adminMFARequiredResponse 返回——那种响应**没有** access_token。
type adminLoginResponse struct {
	MFARequired bool             `json:"mfa_required"`
	AccessToken string           `json:"access_token"`
	TokenType   string           `json:"token_type"`
	ExpiresIn   int64            `json:"expires_in"`
	Admin       adminIdentityDTO `json:"admin"`
	Roles       []string         `json:"roles"`
	Scopes      []string         `json:"scopes"`
}

// adminIdentityDTO 是登录响应里的管理员身份摘要。
type adminIdentityDTO struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
}

// adminMeResponse 是 GET /admin/auth/me 的载荷。
//
// 字段与登录成功响应保持同名同义（admin/roles/scopes），前端两条路径
// 可以共用同一个归一化函数，不必为「刷新」单独写一套映射。
type adminMeResponse struct {
	Admin  adminIdentityDTO `json:"admin"`
	Roles  []string         `json:"roles"`
	Scopes []string         `json:"scopes"`
}

// newAdminMeResponse 映射管理员资料。
func newAdminMeResponse(p *AdminProfile) adminMeResponse {
	roles := make([]string, 0, len(p.Roles))
	for i := range p.Roles {
		roles = append(roles, p.Roles[i].Name)
	}
	scopes := p.Scopes
	if scopes == nil {
		scopes = []string{} // 序列化为 [] 而不是 null
	}
	return adminMeResponse{
		Admin: adminIdentityDTO{
			ID:          idString(p.Admin.ID),
			Username:    p.Admin.Username,
			DisplayName: p.Admin.Nickname,
		},
		Roles:  roles,
		Scopes: scopes,
	}
}

// newAdminLoginResponse 映射管理员登录结果。
func newAdminLoginResponse(t *authz.IssuedToken, res *AdminLoginResult) adminLoginResponse {
	roles := make([]string, 0, len(res.Roles))
	for i := range res.Roles {
		roles = append(roles, res.Roles[i].Name)
	}
	scopes := res.Scopes
	if scopes == nil {
		scopes = []string{} // 序列化为 [] 而不是 null
	}
	return adminLoginResponse{
		MFARequired: false,
		AccessToken: t.Value,
		TokenType:   labelTokenBearer,
		ExpiresIn:   tokenExpiresIn(t.Claims),
		Admin: adminIdentityDTO{
			ID:          idString(res.Admin.ID),
			Username:    res.Admin.Username,
			DisplayName: res.Admin.Nickname,
		},
		Roles:  roles,
		Scopes: scopes,
	}
}

// clientProfileDTO 是会员自述资料。
//
// 不含 balance_cents / referral_balance_cents：余额属于 finance 域，
// 本域不持有第二份资金真源（用户中心需要余额时应并发调用 finance 接口）。
type clientProfileDTO struct {
	ID                 string  `json:"id"`
	Account            string  `json:"account"`
	DisplayName        string  `json:"display_name"`
	Email              *string `json:"email"`
	PhoneMasked        *string `json:"phone_masked"`
	CustomerType       string  `json:"customer_type"`
	MemberLevelID      *string `json:"member_level_id"`
	VerificationStatus string  `json:"verification_status"`
	Verified           bool    `json:"verified"`
	Status             string  `json:"status"`
	CreatedAt          string  `json:"created_at"`
}

// newClientProfileDTO 把脱敏视图映射为响应 DTO。
func newClientProfileDTO(p *UserProfile) clientProfileDTO {
	return clientProfileDTO{
		ID:                 idString(p.ID),
		Account:            p.Account,
		DisplayName:        p.DisplayName,
		Email:              optText(p.Email),
		PhoneMasked:        optText(p.PhoneMasked),
		CustomerType:       string(p.CustomerType),
		MemberLevelID:      optIDString(p.MemberLevelID),
		VerificationStatus: verificationLabel(p.VerificationStatus),
		Verified:           p.VerificationStatus == VerificationVerified,
		Status:             userStatusLabel(p.Status),
		CreatedAt:          timeValue(p.CreatedAt),
	}
}

// adminUserDTO 是管理端的会员视图（列表与详情共用）。
//
// 刻意不含 email：当前没有 email_masked 列，而完整邮箱属于 PII；
// 宁可字段缺省（null）也不把明文邮箱放进列表响应。
//
// 详情页需要的运营字段（real_name / verified_at / referral_* / admin_note 等）
// 只在 newAdminUserDTOFromUser 里填充：列表行不查这些列，字段留零值。
// 列表与详情共用一个 DTO 是为了前端只维护一套形状——但**列表行绝不因此
// 多查一列 PII**，缺省即 null/空串。
type adminUserDTO struct {
	ID                 string  `json:"id"`
	Account            string  `json:"account"`
	DisplayName        string  `json:"display_name"`
	PhoneMasked        *string `json:"phone_masked"`
	CustomerType       string  `json:"customer_type"`
	MemberLevelID      *string `json:"member_level_id"`
	VerificationStatus string  `json:"verification_status"`
	Verified           bool    `json:"verified"`
	Status             string  `json:"status"`
	TotalSalesCents    int64   `json:"total_sales_cents"`
	Company            string  `json:"company"`
	// 以下是详情页字段（列表行为零值）。
	//
	// RealName 是实名姓名（非证件号）：审核与客服需要看到「实名是谁」，
	// 而证件号是密文、恒不回显（见 admin_ops.go 的说明）。
	RealName       string  `json:"real_name"`
	VerifiedAt     *string `json:"verified_at"`
	ReferralCode   *string `json:"referral_code"`
	ReferrerUserID *string `json:"referrer_user_id"`
	// AdminNote / PromotionAmbassadorID 只由详情路径填充（见 AdminUserDetail）。
	AdminNote             *string `json:"admin_note"`
	PromotionAmbassadorID *string `json:"promotion_ambassador_id"`
	LastLoginAt           *string `json:"last_login_at"`
	LastLoginIP           *string `json:"last_login_ip"`
	CreatedAt             string  `json:"created_at"`
}

// newAdminUserDTOFromSummary 映射列表行。
func newAdminUserDTOFromSummary(s *UserSummary) adminUserDTO {
	return adminUserDTO{
		ID:                 idString(s.ID),
		Account:            s.Account,
		DisplayName:        s.DisplayName,
		PhoneMasked:        optText(s.PhoneMasked),
		CustomerType:       string(s.CustomerType),
		MemberLevelID:      optIDString(s.MemberLevelID),
		VerificationStatus: verificationLabel(s.VerificationStatus),
		Verified:           s.VerificationStatus == VerificationVerified,
		Status:             userStatusLabel(s.Status),
		TotalSalesCents:    s.TotalSalesCents,
		CreatedAt:          timeValue(s.CreatedAt),
	}
}

// newAdminUserDTOFromUser 映射详情（含运营字段，仍不含任何凭据/完整 PII）。
//
// detail 为 nil 时（例如测试里的简化替身）不填充额外字段，其余字段照常。
func newAdminUserDTOFromUser(u *User, detail *AdminUserDetail) adminUserDTO {
	dto := adminUserDTO{
		ID:                 idString(u.ID),
		Account:            u.Account,
		DisplayName:        u.DisplayName,
		PhoneMasked:        optText(u.PhoneMasked),
		CustomerType:       string(u.CustomerType),
		MemberLevelID:      optIDString(u.MemberLevelID),
		VerificationStatus: verificationLabel(u.VerificationStatus),
		Verified:           u.VerificationStatus == VerificationVerified,
		Status:             userStatusLabel(u.Status),
		TotalSalesCents:    u.TotalSalesCents,
		Company:            u.Company,
		RealName:           u.RealName,
		VerifiedAt:         optTimeValue(u.VerifiedAt),
		ReferralCode:       optText(u.ReferralCode),
		ReferrerUserID:     optIDString(u.ReferrerUserID),
		LastLoginAt:        optTimeValue(u.LastLoginAt),
		LastLoginIP:        optText(u.LastLoginIP),
		CreatedAt:          timeValue(u.CreatedAt),
	}
	if detail != nil {
		dto.AdminNote = detail.AdminNote
		dto.PromotionAmbassadorID = optIDString(detail.PromotionAmbassadorID)
	}
	return dto
}

// verificationLabel 把实名状态映射为稳定字符串。
func verificationLabel(s VerificationStatus) string {
	switch s {
	case VerificationNone:
		return labelNone
	case VerificationPending:
		return labelPending
	case VerificationVerified:
		return labelVerified
	case VerificationFailed:
		return labelFailed
	default:
		return labelUnknown
	}
}

// userStatusLabel 把启用状态映射为稳定字符串（与查询参数同形）。
func userStatusLabel(s UserStatus) string {
	switch s {
	case UserActive:
		return statusParamActive
	case UserDisabled:
		return statusParamDisabled
	default:
		return labelUnknown
	}
}

// idString 把自增主键渲染成字符串（API-DESIGN §1.1）。
func idString(id uint64) string { return strconv.FormatUint(id, 10) }

// optIDString 渲染可空 ID（nil → null）。
func optIDString(id *uint64) *string {
	if id == nil {
		return nil
	}
	s := idString(*id)
	return &s
}

// timeValue 以 RFC 3339（UTC）渲染时间。
func timeValue(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// optTimeValue 渲染可空时间（nil → null）。
func optTimeValue(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := timeValue(*t)
	return &s
}

// optText 把空字符串渲染为 null。
func optText(s *string) *string {
	if s == nil || strings.TrimSpace(*s) == "" {
		return nil
	}
	return s
}

// 编译期断言：platform/authz 的 Manager 满足本层定义的两个接口。
//
// 签名一旦漂移，这里先失败，而不是等到登录时把 token 签成空串。
var (
	_ TokenIssuer  = (*authz.Manager)(nil)
	_ TokenRevoker = (*authz.Manager)(nil)
)

// handleAdminVerificationStats 处理 GET /admin/identity/verifications/summary。
//
// 鉴权由装配层的 admin 中间件承担（与本域其它 admin 端点同约定）。
// 统计器未注入时返回 500 而不是全 0：全 0 会让运营以为「没有待审实名」。
func (h *Handler) handleAdminVerificationStats(w http.ResponseWriter, r *http.Request) {
	if h.verificationStats == nil {
		h.writeError(w, r, errs.New(errs.CodePLTInternal, "实名概览未接线"))
		return
	}
	got, err := h.verificationStats.VerificationStats(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, struct {
		Total    int64 `json:"total"`
		Verified int64 `json:"verified"`
		Pending  int64 `json:"pending"`
		Failed   int64 `json:"failed"`
		Unbound  int64 `json:"unbound"`
	}{
		Total:    got.Total,
		Verified: got.Verified,
		Pending:  got.Pending,
		Failed:   got.Failed,
		Unbound:  got.Unbound,
	})
}
