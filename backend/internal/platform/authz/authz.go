// Package authz 实现 JWT 签发/校验与吊销列表。
//
// 设计依据：
//   - docs/API-DESIGN.md §1.7（载荷 sub/typ/jti/iat/exp/scopes，及吊销语义）
//   - docs/DOMAIN-MODEL.md §3.4 C-IDN-025（禁用用户须立即吊销其全部会话）
//   - docs/ENGINEERING.md §2（鉴权与权限码统一收敛到 platform/authz）
//
// 分层（从上到下，禁止跨层反向依赖）：
//
//	Manager   策略层：签发、校验、吊销；唯一对外入口
//	codec     编解码：紧凑序列化、HMAC、声明语义校验；不导出，见 codec.go
//	Revoker   存储层：吊销列表，实现见 revoke.go
//
// 硬规则：
//   - 算法由服务端固定为 HS256；alg=none / RS* / HS512 等一律拒绝（防算法混淆）
//   - 密钥只来自 config.JWT.Secret，禁止硬编码
//   - token 明文不得进日志：本包不写日志，错误 cause 只描述结构性原因
//   - 吊销列表不可用即失败关闭（fail-closed），绝不因存储故障放行
//   - 编解码器不导出：调用方无法绕过 Manager 直接验签，也就无法跳过吊销检查
//
// 吊销的两级粒度（缺一不可）：
//
//	单令牌：按 jti 拉黑，用于「退出登录 / 改密码」等已知令牌的场景
//	主体级：按 (typ, sub) 记录「该时刻之前签发的令牌一律失效」的水位，
//	        用于「禁用用户」——此时服务端并不掌握该用户手上有哪些 jti
package authz

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"caiwu/reconstruction/internal/platform/config"
	"caiwu/reconstruction/internal/platform/errs"
)

// RequireScope 校验权限码；缺失返回 IDN_FORBIDDEN（403）。
//
// 使用 HasPermission 而非 HasScope：后者是逐字比较，会让持有超管通配 `*`
// 的令牌（存量超管）被误拒。空权限码由 HasPermission 判为不通过（fail-closed）。
func RequireScope(c *Claims, scope string) error {
	if c != nil && c.HasPermission(scope) {
		return nil
	}
	return errs.New(errs.CodeIDNForbidden, "")
}

// RequireType 校验令牌主体类型，防 admin / client 令牌跨端使用。
//
// 不匹配返回 IDN_FORBIDDEN（403）：调用方已通过认证，只是无权访问该端资源。
func RequireType(c *Claims, want string) error {
	if c != nil && c.Type == want {
		return nil
	}
	return errs.New(errs.CodeIDNForbidden, "")
}

// TokenRef 是判定「是否被吊销」所需的令牌标识。
//
// 只要这四个字段：jti 定位单令牌条目，(typ, sub, iat) 用于主体级水位比对。
// 不传整个 Claims，避免存储层被迫依赖载荷的其余字段。
type TokenRef struct {
	JTI      string
	Type     string
	Subject  string
	IssuedAt int64
}

// Revoker 是吊销列表的最小契约。
//
// **所有写入都接收绝对过期时刻 time.Time，不接收时长。**
// 时长必须由「本机 now」相减得出，而多实例时钟不同步会让吊销寿命被缩短
// （偏移 ≥ accessTTL 时条目干脆不写，退出登录静默失效）。
// 传绝对时刻后，条目寿命由 token 的 exp（签发方确定）+ 存储侧时钟决定，
// 与处理请求的实例无关。
//
// 其它语义要求：
//   - Revoked 是热路径（每请求一次），实现方必须把「单令牌」与「主体水位」
//     合并为**一次**存储往返（Redis 用 MGET，或 Lua）
//   - 任何存储错误必须返回 error，不得以 false 表示「查不到」
//   - RevokeSubject 写入的水位只能单调上升，并发调用不得把水位写低
type Revoker interface {
	// Revoke 写入单令牌吊销条目。
	//
	// 返回 `first` 表示**本次调用是否首次写入**（此前不存在该 jti 的条目）。
	//
	// 为什么需要这个返回值（第 1 道审查 B-3）：
	// 刷新令牌轮换要求「作废旧 jti」与「签发新令牌」构成一次原子消费。
	// 若 `Revoke` 只返回 error，两个并发请求都会拿到 nil 并各自签发新令牌——
	// 同一个 refresh token 换出两组凭据，重放检测等于失效，而且攻击者
	// 可以主动制造这个并发（不需要碰巧）。`first=false` 让调用方能识别
	// 「这一把已经被别人消费过了」并拒绝签发。
	Revoke(ctx context.Context, jti string, expireAt time.Time) (first bool, err error)
	Revoked(ctx context.Context, ref TokenRef) (bool, error)
	RevokeSubject(ctx context.Context, principal, subject string, before int64, expireAt time.Time) error
}

// IssuedToken 是一次签发的结果。
//
// Value 是可直接下发给客户端的凭证，**禁止写入日志**。
type IssuedToken struct {
	Value  string
	Claims *Claims
}

// Manager 负责签发、校验与吊销 access token。
//
// 无内部可变状态，可被并发共享（吊销状态在注入的 Revoker 里）。
type Manager struct {
	codec     *codec
	accessTTL time.Duration
	clock     func() time.Time
	revoker   Revoker
	// credentialTTL 是**该主体可能持有的最长凭据寿命**。
	//
	// 主体水位的过期时刻必须取它，而不是 accessTTL。原因见
	// `RevokeAllForSubject` 的注释：水位条目一旦过期，`iat < waterline`
	// 的判定就失去依据，所有「签发时刻早于水位」的凭据全部复活——
	// 包括寿命远长于 access token 的刷新令牌。
	credentialTTL time.Duration
}

// Option 是 Manager 的可选配置。
type Option func(*Manager)

// WithClock 注入时钟，供测试使用（不注入时用 time.Now）。
//
// 显式传 nil 视为配置错误，由 New 返回错误而不是静默回退：静默回退会让
// 「本想注入固定时钟却传了 nil」的测试在生产语义下悄悄通过。
//
// 生产环境不得注入固定时钟：签发时间与过期判定都依赖它。
func WithClock(clock func() time.Time) Option {
	return func(m *Manager) {
		m.clock = clock
	}
}

// WithCredentialTTL 声明该主体可能持有的最长凭据寿命（含刷新令牌）。
//
// # 为什么必须显式声明（红队审查「严重-2」）
//
// 主体水位的过期时刻默认取 `accessTTL + clockSkew`（约 16 分钟，存储侧抬到 1 小时）。
// 但刷新令牌寿命是 7 天，且它同样靠 `iat < waterline` 判定是否被吊销。
// 水位条目在 1 小时后被删除，于是：
//
//	t0        用户改密码（写水位 now+1h）
//	t0+1h     水位过期，条目消失
//	t0+1h+ε   被盗的 refresh token（iat < 水位）重新通过校验 → 续期成功
//
// 这正是 openapi 在「重置密码」处承诺的「access/refresh 全部失效，
// 而不是等 refresh 自然到期」——不设置本项就落进契约自己批判的坑。
//
// 传 0 或负值被忽略（保持默认），避免误传把水位缩到 0。
func WithCredentialTTL(ttl time.Duration) Option {
	return func(m *Manager) {
		if ttl > m.credentialTTL {
			m.credentialTTL = ttl
		}
	}
}

// New 构造 Manager。
//
// 密钥只能来自 config.JWT.Secret（禁止硬编码）；revoker 必填且不得为
// typed-nil——吊销检查不允许被静默跳过。
func New(cfg config.JWTConfig, revoker Revoker, opts ...Option) (*Manager, error) {
	if cfg.AccessTTL <= 0 {
		return nil, errors.New("authz: JWT access ttl 必须为正")
	}
	// 下界（红队 A-2）：iat/exp 都是秒精度。若 AccessTTL < 1s，
	// `now.Add(ttl).Unix()` 可能等于 `now.Unix()`，签出的 exp <= iat，
	// 而 Verify 明确拒绝 `exp <= iat` —— 表现为「登录成功但每个请求 401」。
	if cfg.AccessTTL < time.Second {
		return nil, fmt.Errorf("authz: JWT access ttl %v 过短（必须 ≥1s，否则 exp 可能与 iat 同秒被 Verify 拒绝）", cfg.AccessTTL)
	}
	// 上界防护（ASSUMPTIONS A-11 的 L-9）：AccessTTL 决定签出的 exp，
	// 而 Revoke 会按 exp 写一条同样长寿的吊销条目。配置错成「一年」时，
	// 既让令牌长期有效，也让吊销记录长期占用存储。
	if cfg.AccessTTL > maxAccessTTL {
		return nil, fmt.Errorf("authz: JWT access ttl %v 超过上限 %v（拒绝可疑配置）", cfg.AccessTTL, maxAccessTTL)
	}
	// typed-nil（如 (*RedisRevoker)(nil) 装进接口）会漏过 == nil
	if revoker == nil || isTypedNil(revoker) {
		return nil, errors.New("authz: revoker 不能为 nil（吊销检查必须 fail-closed）")
	}
	c, err := newCodec(cfg.Secret, cfg.Issuer)
	if err != nil {
		return nil, err
	}

	m := &Manager{
		codec:     c,
		accessTTL: cfg.AccessTTL,
		clock:     time.Now,
		revoker:   revoker,
		// 默认只考虑 access token；`WithCredentialTTL` 会把它抬到
		// 刷新令牌的寿命（见该 Option 的注释）。
		credentialTTL: cfg.AccessTTL,
	}
	for _, opt := range opts {
		opt(m)
	}
	// Option 可能把 clock 置 nil（WithClock(nil)），在此统一拦截
	if m.clock == nil {
		return nil, errors.New("authz: clock 不能为 nil")
	}
	return m, nil
}

// AccessTTL 返回签发令牌使用的有效期。
func (m *Manager) AccessTTL() time.Duration { return m.accessTTL }

// Issue 签发 access token，TTL 取 config.JWT.AccessTTL。
func (m *Manager) Issue(subject, principal string, scopes []string) (*IssuedToken, error) {
	claims, token, err := m.codec.issue(subject, principal, scopes, m.clock(), m.accessTTL)
	if err != nil {
		return nil, err
	}
	return &IssuedToken{Value: token, Claims: claims}, nil
}

// Verify 校验 token 并返回已验证的载荷。
//
// 除签名与声明外，**必须**查询吊销状态：存储不可用时返回 PLT_INTERNAL，
// 由调用方转 500——绝不放行。
func (m *Manager) Verify(ctx context.Context, token string) (*Claims, error) {
	claims, err := m.codec.parse(token, m.clock())
	if err != nil {
		return nil, err
	}
	revoked, err := m.revoker.Revoked(ctx, TokenRef{
		JTI:      claims.ID,
		Type:     claims.Type,
		Subject:  claims.Subject,
		IssuedAt: claims.IssuedAt,
	})
	if err != nil {
		// 吊销列表不可用 → fail-closed，不能因为 Redis 故障放行
		return nil, errs.New(errs.CodePLTInternal, "").WithCause(err)
	}
	if revoked {
		return nil, unauthenticated(errors.New("authz: 令牌已在吊销范围"))
	}
	return claims, nil
}

// Revoke 把 claims 的 jti 写入吊销列表，条目的过期时刻即该 token 的 exp。
//
// **只吊销这一个令牌**。若要「改密码 / 禁用用户后全部设备下线」，
// 必须用 RevokeAllSessions 或 RevokeAllForSubject——用本方法只能踢掉
// 调用方手里那一个 claims，其它设备的令牌仍可用到过期。
//
// **即使 token 已过期也照常写入**：过期由存储侧时钟判定。本机时钟偏移时
// 「认为已过期就跳过」会造成静默漏吊销（红队 R-1 实测：偏移 20 分钟时
// Revoke 返回 nil 却什么都没写）。
func (m *Manager) Revoke(ctx context.Context, c *Claims) error {
	if c == nil || !validJTI(c.ID) {
		return errors.New("authz: 吊销需要带合法 jti 的 claims")
	}
	expireAt := time.Unix(c.ExpiresAt, 0).UTC()
	if expireAt.Unix() <= 0 {
		return errors.New("authz: 吊销需要明确的过期时刻（claims.exp 非法）")
	}
	// Manager 层不关心「是否首次」：它的语义是「确保这枚令牌被吊销」，
	// 重复调用是幂等的。需要原子消费语义的调用方（刷新令牌轮换）
	// 直接使用 Revoker 接口。
	_, err := m.revoker.Revoke(ctx, c.ID, expireAt)
	return err
}

// RevokeAllSessions 是「该主体全部会话立即失效」的**唯一推荐入口**。
//
// 用于「改密码 / 退出所有设备 / 禁用用户 / 越权事件处置」。
// 同时做两件事，调用方不需要在二者之间做选择：
//
//  1. 写入主体水位：`iat < waterline` 的令牌一律失效（覆盖其它设备）
//  2. 若传入当前令牌的 claims，额外按 jti 拉黑（应对水位精度的边界）
//
// **不要**只用 Revoke 实现「改密码」：那只能踢掉当前设备（红队 H-3）。
//
// **返回 error 的语义**（红队 R-6）：先写水位、再写 jti。若 jti 写入失败，
// 当前令牌**已被水位覆盖并失效**（其 `iat < waterline`），返回的 error 只表示
// 「有一个动作未完成」，**不代表令牌仍可用**。调用方不必因此回滚或提示用户重试。
func (m *Manager) RevokeAllSessions(ctx context.Context, principal, subject string, current *Claims) error {
	if err := m.RevokeAllForSubject(ctx, principal, subject); err != nil {
		return err
	}
	if current != nil && current.ID != "" {
		return m.Revoke(ctx, current)
	}
	return nil
}

// RevokeAllForSubject 吊销某主体在**当前时刻之前**签发的全部令牌。
//
// 适用场景：服务端不掌握该用户手上已有令牌的 jti 集合（禁用用户、改密码），
// 只能按签发时间水位一刀切。
//
// **水位的过期时刻取 `now + accessTTL + clockSkew`**：超过这个时长后，
// 早于水位的令牌本身也已自然过期，条目无需继续保留。
// 这里的 `now` 只影响条目**保留多久**，不影响「哪些令牌失效」的判定准确性
// （判定用 iat 与水位的数值比较）。因此即使本机时钟偏移，失效集合仍正确，
// 最坏是条目多留或少留 `δ`，而 token 自身的 exp 仍由 Verify 独立把关。
func (m *Manager) RevokeAllForSubject(ctx context.Context, principal, subject string) error {
	if principal != TypAdmin && principal != TypClient {
		return errors.New("authz: RevokeAllForSubject 需要合法的主体类型")
	}
	if err := validateSubject(subject); err != nil {
		return err
	}
	now := m.clock()
	before := now.Unix()
	if before <= 0 {
		return errors.New("authz: 系统时钟异常（Unix 时间非正），拒绝写入吊销水位")
	}
	// 用「严格小于」语义，需要把水位设为当前秒 + 1：
	// 本秒内签发的令牌 iat == before，若用 iat < before 判定则会漏放。
	// 因此水位取 before+1，覆盖到本秒为止的全部令牌。
	// 水位必须覆盖**最长凭据寿命**，否则寿命更长的刷新令牌会在水位过期后复活。
	// 默认 credentialTTL == accessTTL；装配层通过 WithCredentialTTL 抬到
	// refresh TTL（见该 Option 的注释与 openapi 的「重置密码」契约）。
	expireAt := now.Add(m.credentialTTL + clockSkew).UTC()
	// 防御「出生即死」（红队 A-1）：
	//
	// 问题：`expireAt` 由**调用侧** now 推出。若本实例时钟落后 δ，
	// 且 δ ≥ accessTTL+clockSkew，`expireAt` 在**存储侧**看来已是过去 ——
	// Redis `SET … EXAT <过去>` 会立即删 key，Memory 也当它不存在，
	// 于是「禁用/改密码」完全未生效，却返回 nil。
	//
	// **下限保护不在这一层做**（第一道 B-4）：
	// 这里无法读存储侧时钟，而 `expireAt = now + accessTTL + clockSkew` 与 `now`
	// 一同偏移——任何「expireAt 是否晚于 now」的判断在落后实例上恒成立，
	// 是死代码（accessTTL ≥ 1s + clockSkew 60s ⇒ 恒 > 0）。
	//
	// 真正的下限保护在**存储侧**：`revoke.go` 的 `minWaterlineTTL` 用存储侧时钟
	// 把 expireAt 抬到 `max(请求值, serverNow + 1h)`，Redis 侧在 Lua 里调 `TIME`。
	// 回归测试：`TestLaggingInstanceDoesNotProduceDeadEntry`（变异验证变红）。
	return m.revoker.RevokeSubject(ctx, principal, subject, before+1, expireAt)
}

// isTypedNil 报告接口值是否为「装有 nil 指针」的 typed-nil。
//
// `var r *RedisRevoker; New(cfg, r)` 会得到一个 != nil 的接口值，
// 若漏判，则在 Verify 挂运行时 panic 或（更糟）静默跳过吊销检查。
//
// 用 Kind 比较而非 switch：switch 会触发 exhaustive 对 reflect.Kind 的全枚举要求，
// 而这里只需关心可 nil 的六种 Kind。
func isTypedNil(v any) bool {
	rv := reflect.ValueOf(v)
	if !rv.IsValid() {
		return true // nil 接口
	}
	k := rv.Kind()
	nilable := k == reflect.Ptr || k == reflect.Map || k == reflect.Slice ||
		k == reflect.Func || k == reflect.Chan || k == reflect.Interface
	return nilable && rv.IsNil()
}
