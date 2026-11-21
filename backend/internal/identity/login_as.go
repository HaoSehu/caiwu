// login_as.go —— 管理员「以用户身份登录」（代登录）的用例层。
//
// # 两段式设计（与旧库 AuthService::issueAdminLoginAsCode / exchangeAdminLoginAsCode 等价）
//
//	管理端（已登录，权限 user.login_as）
//	    POST /admin/identity/users/{id}/login_as      → 一次性 exchange_code（TTL 120s）
//	客户端（匿名）
//	    POST /admin/auth/login_as/exchange            → 客户端令牌（TTL 30min，scopes 固定）
//
// 兑换码只在管理端响应里出现一次：缓存里只存**码的 sha256**，服务端不保留
// 可直接使用的副本（与旧库 CacheKey::adminLoginAs 的 `sha256($code)` 一致）。
//
// # 为什么兑换码要绑定 UA
//
// 兑换码一旦泄露到别的设备，攻击者拿到就是**目标会员的完整客户端令牌**。
// 绑定 UA 摘要能挡住「管理端浏览器 → 攻击者脚本」的直接挪用。IP 刻意不校验：
// Admin 端与 Client 端可能经过不同代理链（旧库注释点名的既有事实），
// 校验 IP 会让正常代登录在多数生产拓扑下直接失败。
//
// # TTL 与 scope（**与契约的偏差，已在交付说明登记**）
//
// 契约只给 TokenPair（access token），没有 refresh。旧库签发的是 30 分钟专用
// 令牌（`client:read` + `client:service-actions`）。本实现沿用旧库的 scope 与
// 30 分钟语义，但令牌由 platform/authz 统一签发——**实际 TTL 由 AccessTTL
// 配置决定（默认 15 分钟）**，代登录无法单独延长。这是产品裁决项：
// 若必须 30 分钟，需要 authz 支持 per-issue TTL（当前不支持）。
//
// # 与 identity 域的 adminCreateLoginAs 的关系
//
// 签发端 `adminCreateLoginAs` 属于 identity 域（路径在 /admin/identity/users/{id}/），
// 本文件提供 `LoginAsService.Issue`；兑换端在 auth 域（本批次交付）。
// **本域单独交付时兑换无法端到端验收**——签发端由 identity 域批次接线。
package identity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// 代登录的时间常量（与旧库逐字一致）。
const (
	// loginAsCodeTTL 是兑换码有效期（旧库 ADMIN_LOGIN_AS_CODE_SECONDS = 120）。
	loginAsCodeTTL = 120 * time.Second
	// loginAsMaxCodeLen 是兑换码入参长度上限（256 bit base64url ≈ 43 字符）。
	loginAsMaxCodeLen = 256
	// loginAsMaxTargetURLLen 是 target_url 的长度上限（VARCHAR 级，防止写进超长配置）。
	loginAsMaxTargetURLLen = 2048
)

// loginAsScopes 是代登录令牌的固定 scope（与旧库一致）。
//
// 刻意只给「只读 + 服务动作」：代登录用于排障，不该带出售卖/改密/提现类权限。
var loginAsScopes = []string{"client:read", "client:service-actions"}

// ── 领域哨兵 ────────────────────────────────────────────────────────────

var (
	// ErrLoginAsCodeInvalid 兑换码不存在 / 已过期 / 已被消费 / UA 不匹配（统一同形）。
	ErrLoginAsCodeInvalid = errors.New("identity: 代登录凭证无效")
	// ErrLoginAsUserUnavailable 目标会员不可用（禁用或软删）。
	ErrLoginAsUserUnavailable = errors.New("identity: 目标会员账号不可用")
	// ErrLoginAsTargetURLUnconfigured 客户端控制台地址未配置。
	ErrLoginAsTargetURLUnconfigured = errors.New("identity: CLIENT_CONSOLE_URL 未配置")
)

// ── 消费方契约 ──────────────────────────────────────────────────────────

// LoginAsCodeStore 是兑换码的存储（Redis；键里是码的 sha256）。
type LoginAsCodeStore interface {
	// PutCode 写入兑换码载荷（TTL 固定 loginAsCodeTTL）。
	PutCode(ctx context.Context, codeDigest string, payload *LoginAsCodePayload) error
	// TakeCode 原子取出并删除；不存在返回 (nil, nil)。
	TakeCode(ctx context.Context, codeDigest string) (*LoginAsCodePayload, error)
}

// LoginAsCodePayload 是兑换码载荷。
//
// 只存 ID：目标会员的账号/昵称在兑换时现查（**不存快照**）——代登录是
// 「以用户身份进场」，用旧快照展示会把改过名的用户显示成旧名。
type LoginAsCodePayload struct {
	UserID   uint64    `json:"user_id"`
	AdminID  uint64    `json:"admin_id"`
	UADigest string    `json:"ua_digest"`
	IssuedAt time.Time `json:"issued_at"`
}

// LoginAsUserReader 是目标会员的只读能力（由 cmd/ 用 identity 域自身的仓储实现）。
type LoginAsUserReader interface {
	Get(ctx context.Context, id uint64) (*User, error)
}

// LoginAsAuditor 写代登录审计；可为 nil（以 WARN 显式告警）。
type LoginAsAuditor interface {
	// RecordLoginAs 记录 issue / exchange 两类事件。
	RecordLoginAs(ctx context.Context, ev *LoginAsAuditEvent) error
}

// LoginAsAuditEvent 是一条代登录审计。
type LoginAsAuditEvent struct {
	// Action 取值见 ActionAdminLoginAsIssue / ActionClientLoginAsExchange。
	Action string
	// ActorType 是 admin（issue）或 client（exchange）。
	ActorType string
	// ActorID 是操作者（issue 时是管理员，exchange 时是目标会员）。
	ActorID string
	// TargetUserID 是目标会员。
	TargetUserID uint64
	// AdminID 是发起代登录的管理员（exchange 时来自兑换码载荷）。
	AdminID  uint64
	ClientIP string
	Detail   string
	At       time.Time
}

// ── 结果类型 ────────────────────────────────────────────────────────────

// LoginAsIssueResult 是签发兑换码的输出。
//
// 字段名与已上线前端的 `userApi.loginAs` 一致（login_code / target_url / user），
// 契约里的 exchange_code 由 HTTP 层以同值补充（只增字段）。
type LoginAsIssueResult struct {
	LoginCode    string
	ExchangeCode string
	ExpiresIn    int
	UserID       uint64
	Account      string
	Nickname     string
	TargetURL    string
}

// LoginAsExchangeResult 是兑换成功的输出。
type LoginAsExchangeResult struct {
	UserID   uint64
	Account  string
	Nickname string
	Scopes   []string
	AdminID  uint64
}

// ── 服务 ────────────────────────────────────────────────────────────────

// ConsoleURLProvider 提供客户端控制台根地址（已校验为 http(s) 根地址）。
//
// 装配层用 platform/config 的 SiteConfig / 专用字段实现。返回空串表示未配置。
type ConsoleURLProvider interface {
	ClientConsoleURL() string
}

// LoginAsServiceDeps 是 LoginAsService 的依赖集合。
type LoginAsServiceDeps struct {
	Codes   LoginAsCodeStore
	Users   LoginAsUserReader
	Console ConsoleURLProvider
	Auditor LoginAsAuditor
	Clock   func() time.Time
}

// LoginAsService 是代登录的用例层。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewLoginAsService 构造。
type LoginAsService struct {
	codes   LoginAsCodeStore
	users   LoginAsUserReader
	console ConsoleURLProvider
	auditor LoginAsAuditor
	clock   func() time.Time
}

// NewLoginAsService 构造服务；codes 与 users 必填（fail-closed）。
func NewLoginAsService(deps LoginAsServiceDeps) (*LoginAsService, error) {
	if deps.Codes == nil {
		return nil, errs.New(errs.CodePLTInternal, "identity: LoginAsCodeStore 不能为 nil（兑换码无处存放）")
	}
	if deps.Users == nil {
		return nil, errs.New(errs.CodePLTInternal, "identity: LoginAsUserReader 不能为 nil（目标会员无法校验）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	return &LoginAsService{
		codes: deps.Codes, users: deps.Users, console: deps.Console,
		auditor: deps.Auditor, clock: clock,
	}, nil
}

// ready 报告服务是否可用。
func (s *LoginAsService) ready() error {
	if s == nil || s.codes == nil || s.users == nil || s.clock == nil {
		return errs.New(errs.CodePLTInternal, "identity: LoginAsService 未初始化（必须用 NewLoginAsService 构造）")
	}
	return nil
}

// Issue 为一个会员签发一次性兑换码（调用方必须是已授权管理员）。
//
// 前置：目标会员必须存在、未软删、状态正常。三者任一不满足都拒绝签发——
// 给一个禁用账号发兑换码，等于让管理员绕过「禁用」这道闸。
func (s *LoginAsService) Issue(ctx context.Context, adminID, userID uint64,
	userAgent, clientIP string) (*LoginAsIssueResult, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if adminID == 0 {
		return nil, errs.New(errs.CodeIDNUnauthenticated, "")
	}
	if userID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	user, err := s.users.Get(ctx, userID)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			return nil, errs.New(errs.CodePLTNotFound, "会员不存在").WithCause(err)
		}
		return nil, fmt.Errorf("identity: 查询会员失败: %w", err)
	}
	if uerr := user.LoginAllowed(); uerr != nil {
		return nil, errs.New(errs.CodeIDNAccountDisabled, "该客户账号不可用，无法代登录").
			WithCause(errors.Join(ErrLoginAsUserUnavailable, uerr))
	}
	targetURL, err := s.targetURL()
	if err != nil {
		return nil, err
	}
	code, err := newOpaqueToken()
	if err != nil {
		return nil, err
	}
	now := s.clock().UTC()
	payload := &LoginAsCodePayload{
		UserID:   user.ID,
		AdminID:  adminID,
		UADigest: loginUADigest(userAgent),
		IssuedAt: now,
	}
	if err := s.codes.PutCode(ctx, loginAsCodeDigest(code), payload); err != nil {
		return nil, fmt.Errorf("identity: 保存代登录兑换码失败: %w", err)
	}
	s.audit(ctx, &LoginAsAuditEvent{
		Action: ActionAdminLoginAsIssue, ActorType: "admin", ActorID: idString(adminID),
		TargetUserID: user.ID, AdminID: adminID, ClientIP: clientIP,
		Detail: "签发代登录凭证", At: now,
	})
	return &LoginAsIssueResult{
		LoginCode: code, ExchangeCode: code, ExpiresIn: int(loginAsCodeTTL / time.Second),
		UserID: user.ID, Account: user.Account, Nickname: user.DisplayName,
		TargetURL: targetURL,
	}, nil
}

// Exchange 用兑换码换取客户端令牌所需的身份信息。
//
// 顺序：取码（消费）→ UA 摘要 → 会员存在 → 会员可用。任一步失败对外都是
// 统一错误（不区分「码不存在 / 已过期 / UA 不符」），避免兑换码状态探测。
// **取码即删**：即使后续校验失败，凭证也不会复活。
func (s *LoginAsService) Exchange(ctx context.Context, code string,
	env LoginEnv) (*LoginAsExchangeResult, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	code = strings.TrimSpace(code)
	if code == "" || len(code) > loginAsMaxCodeLen {
		return nil, errs.New(errs.CodePLTValidationFailed, "代登录凭证不能为空或过长").
			WithCause(ErrLoginAsCodeInvalid)
	}
	if err := env.Validate(); err != nil {
		return nil, err
	}
	now := s.clock().UTC()
	payload, err := s.codes.TakeCode(ctx, loginAsCodeDigest(code))
	if err != nil {
		return nil, fmt.Errorf("identity: 读取代登录兑换码失败: %w", err)
	}
	if payload == nil {
		return nil, errs.New(errs.CodeIDNUnauthenticated, "代登录凭证已失效，请重新发起").
			WithCause(ErrLoginAsCodeInvalid)
	}
	if !uaDigestMatches(payload.UADigest, loginUADigest(env.Browser)) {
		return nil, errs.New(errs.CodeIDNUnauthenticated, "代登录凭证已失效，请重新发起").
			WithCause(ErrLoginAsCodeInvalid)
	}
	user, err := s.users.Get(ctx, payload.UserID)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			return nil, errs.New(errs.CodePLTNotFound, "目标用户不存在").WithCause(err)
		}
		return nil, fmt.Errorf("identity: 查询会员失败: %w", err)
	}
	if uerr := user.LoginAllowed(); uerr != nil {
		return nil, errs.New(errs.CodeIDNAccountDisabled, "该客户账号不可用，无法代登录").
			WithCause(errors.Join(ErrLoginAsUserUnavailable, uerr))
	}
	scopes := append([]string(nil), loginAsScopes...)
	s.audit(ctx, &LoginAsAuditEvent{
		Action: ActionClientLoginAsExchange, ActorType: "client", ActorID: idString(user.ID),
		TargetUserID: user.ID, AdminID: payload.AdminID, ClientIP: env.ClientIP,
		Detail: "兑换代登录令牌", At: now,
	})
	return &LoginAsExchangeResult{
		UserID: user.ID, Account: user.Account, Nickname: user.DisplayName,
		Scopes: scopes, AdminID: payload.AdminID,
	}, nil
}

// targetURL 返回客户端控制台代登录页地址。
//
// 未配置时**拒绝签发**（500 语义）而不是回一个空串：空 target_url 会让管理端
// 弹出一个 about:blank 窗口，用户看到的是「点了没反应」，故障现场远离配置项。
func (s *LoginAsService) targetURL() (string, error) {
	if s.console == nil {
		return "", errs.New(errs.CodePLTInternal,
			"identity: 客户端控制台地址未配置，无法生成代登录链接").WithCause(ErrLoginAsTargetURLUnconfigured)
	}
	base := strings.TrimRight(strings.TrimSpace(s.console.ClientConsoleURL()), "/")
	if base == "" {
		return "", errs.New(errs.CodePLTInternal,
			"identity: CLIENT_CONSOLE_URL 未配置，无法生成客户端代登录链接").WithCause(ErrLoginAsTargetURLUnconfigured)
	}
	url := base + "/client/login-as"
	if len(url) > loginAsMaxTargetURLLen {
		return "", errs.New(errs.CodePLTInternal, "identity: 客户端控制台地址过长").WithCause(ErrLoginAsTargetURLUnconfigured)
	}
	return url, nil
}

// audit 写一条代登录审计；失败只记日志（不影响签发/兑换结论）。
func (s *LoginAsService) audit(ctx context.Context, ev *LoginAsAuditEvent) {
	if s.auditor == nil {
		slog.WarnContext(ctx, "identity: 代登录审计未接入，事件未落库",
			slog.String("action", ev.Action),
			slog.String("target_user_id", idString(ev.TargetUserID)),
			slog.String("request_id", errs.RequestIDFromContext(ctx)))
		return
	}
	if err := s.auditor.RecordLoginAs(ctx, ev); err != nil {
		slog.ErrorContext(ctx, "identity: 代登录审计写入失败",
			slog.String("action", ev.Action),
			slog.String("request_id", errs.RequestIDFromContext(ctx)),
			slog.String("error", err.Error()))
	}
}

// loginAsCodeDigest 是兑换码在存储里的键（sha256，与旧库 CacheKey 口径一致）。
//
// 键里放摘要而不是原文：兑换码是客户端可控的任意字符串，直接拼键会制造大键，
// 并在键列表里泄露凭证原文。
func loginAsCodeDigest(code string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(code)))
	return hex.EncodeToString(sum[:])
}

// 编译期断言：LoginAsService 满足 MFAHandler 的兑换契约。
var _ LoginAsExchanger = (*LoginAsService)(nil)
