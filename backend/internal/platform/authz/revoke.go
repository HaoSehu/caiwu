// 本文件是 Package authz 的吊销列表存储层。
//
// 实现顺序：Redis（生产）→ 进程内（本地开发与测试）。
//
// 设计依据：
//   - docs/API-DESIGN.md §1.7「jti 写入 Redis 吊销列表（TTL = token 剩余有效期）」
//   - docs/DOMAIN-MODEL.md §3.4「用户被禁用时立即把该用户全部 jti 加入吊销列表」（C-IDN-025）
//
// 约束：
//   - 条目必须带 TTL，过期自动消失；不维护永久黑名单
//   - 查询失败必须返回 error 而不是 false，由调用方 fail-closed
//   - 错误信息不得包含 token 原文
package authz

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"
)

// key 布局（Redis 与内存实现共用，便于排障时对照）：
//
//	authz:revoked:jti:<jti>              单令牌条目，值为 "1"，TTL = 剩余有效期
//	authz:revoked:sub:<typ>:<subject>    主体水位，值为签发时间 Unix 秒
const (
	revokedJTIPrefix = "authz:revoked:jti:"
	revokedSubPrefix = "authz:revoked:sub:"
)

// MinWaterlineTTL 是水位条目的**最小存活时长**（红队 A-1 第三次修正）。
//
// **导出**：Redis 适配层（`platform/cache`）需要在 Lua 里用同一个值做下限保护。
// 若在那边手抄一份，两处会静默分叉（第一道 §3.5 指出过这个风险）。
//
// 即使调用方算出的 expireAt 已在过去或极近，存储侧也必须把条目至少保留这么久，
// 否则「禁用用户」会因为条目瞬间消失而完全无效。
//
// 取值依据：必须 ≥ 一个 access token 的完整寿命（决策表 15min）；
// 留到 1 小时是为了让「时钟异常」有足够窗口被发现并修好，同时成本可忽略
// （每用户一条几十字节的 key）。
const MinWaterlineTTL = time.Hour

// maxWaterlineSkew 是水位线**值**允许的最大时钟偏斜（第二道终审发现）。
//
// 与 cache 包的同名常量必须一致（两包不能互相 import，各自定义）。
// 取 5 分钟：远大于正常 NTP 偏差（秒级），又远小于「禁用后仍能用一小时」。
const maxWaterlineSkew = 5 * time.Minute

// revokeJTIKey 拼接 jti 对应的 key。jti 已经过 validJTI 字符白名单校验。
func revokeJTIKey(jti string) string { return revokedJTIPrefix + jti }

// revokeSubKey 拼接主体水位的 key。
func revokeSubKey(principal, subject string) string {
	return revokedSubPrefix + principal + ":" + subject
}

// errInvalidJTI 是统一的 jti 校验错误；不携带原值，避免把伪造串写进日志。
func errInvalidJTI(jti string) error {
	return fmt.Errorf("authz: jti 非法（长度 %d）", len(jti))
}

// validateRef 校验吊销判定所需的 ref 字段完整。
//
// Subject 必须非空、Type 必须是两端之一——缺任一项就无法计算主体水位键，
// 此时**必须报错而不是跳过主体级检查**（跳过即 fail-open）。
func validateRef(ref TokenRef) error {
	if ref.Type != TypAdmin && ref.Type != TypClient {
		return fmt.Errorf("authz: 吊销查询需要合法的主体类型")
	}
	if ref.Subject == "" {
		return errors.New("authz: 吊销查询需要 subject")
	}
	if len(ref.Subject) > maxSubjectLen {
		return fmt.Errorf("authz: subject 长度 %d 超过上限 %d", len(ref.Subject), maxSubjectLen)
	}
	return nil
}

// RedisClient 是本包对 Redis 的最小依赖。
//
// 由 cmd/ 用 go-redis 适配注入；平台包不绑定具体客户端库，
// 避免把驱动与连接池生命周期拖进鉴权包。
//
// **所有写入都传绝对过期时刻（expireAt），不传时长**：
// 时长必须由「本机 now」相减得出，而多实例时钟不同步会让吊销寿命被缩短
// （偏移 ≥ accessTTL 时条目干脆不写）。传绝对时刻后，寿命由 token 的 exp
// （签发方确定）与 Redis 服务器时钟共同决定，与处理请求的实例无关。
// 适配层用 `SET key val NX EXAT <unix>` / `SET ... EXAT` 实现。
//
// 为什么必须提供批量读：Revoked 在**每个已认证请求**上都会跑，
// 若单令牌条目与主体水位各查一次，认证路径的 P99 直接翻倍。
// MGet 一次往返返回「存在性 + 值」，正好覆盖两种粒度的判定。
type RedisClient interface {
	// SetNXAt 仅在 key 不存在时写入，并在 expireAt 过期；返回是否写入成功。
	SetNXAt(ctx context.Context, key, value string, expireAt time.Time) (bool, error)
	// MGet 批量读取，一次 round-trip；两个返回切片均与 keys 等长，
	// found[i] 为 false 表示 key 不存在。
	MGet(ctx context.Context, keys []string) (values []string, found []bool, err error)
	// SetMaxIntAt 同时把**值**与**过期时刻**都取 max，返回生效值。
	//
	// minTTL 是「条目最小存活时长」——由 authz 传入，**适配层不自行定义**
	// （避免 cache 依赖 authz 的常量，进而让两个包无法独立部署/回滚）。
	//
	// 语义（三项都必须满足，缺一即为 BLOCKER）：
	//   - value    = max(当前值, value)               ← 水位只能升
	//   - expireAt = max(当前 TTL 截止, expireAt)      ← 过期时刻只能延后
	//   - expireAt = max(expireAt, **存储侧 now** + MinWaterlineTTL) ← 下限保护
	//
	// 第 1 项与第 2 项防「两次写入把 TTL 改早」（红队 A-1 第一次）。
	// **第 3 项防「首次写入即过去」**（红队 A-1 第二次，更严重）：
	// 若调用方时钟落后 δ ≥ accessTTL+clockSkew，它算出的 expireAt 在存储侧已是过去，
	// `SET … EXAT <过去>` 会立即删 key —— 禁用/改密码零效果。
	// 由于本接口拿不到存储侧时钟，适配层**必须**用 Redis 的 `TIME` 命令取服务端时间，
	// 并把 expireAt 抬到 `max(expireAt, serverNow + MinWaterlineTTL)`。
	//
	// 必须**原子**实现（适配层用 Lua）。key 不存在时等价于 `SET value EXAT expireAt`。
	// 当前值非整数时应返回 error，不得静默覆盖——水位被写坏意味着吊销判定不可信。
	SetMaxIntAt(ctx context.Context, key string, value int64, expireAt time.Time, minTTL time.Duration) (int64, error)
}

// RedisRevoker 是基于 Redis 的吊销列表。
type RedisRevoker struct {
	client RedisClient
}

// NewRedisRevoker 构造 Redis 吊销列表；client 不得为 nil。
func NewRedisRevoker(client RedisClient) (*RedisRevoker, error) {
	if client == nil || isTypedNil(client) {
		return nil, errors.New("authz: Redis 客户端不能为 nil")
	}
	return &RedisRevoker{client: client}, nil
}

// Revoke 写入单令牌吊销条目，过期时刻取 token 自己的 exp。
//
// 使用 SET NX 而非 SET：同一 jti 重复吊销不会延长条目寿命。
//
// **即使 expireAt 已过也照常写入**：过期由存储侧时钟判定，
// 本机时钟是否偏移不再影响结果；写一条即刻过期的条目是无害的代价，
// 而「因为本机认为已过期就跳过」会在时钟偏移时造成静默漏吊销。
func (r *RedisRevoker) Revoke(ctx context.Context, jti string, expireAt time.Time) (bool, error) {
	if !validJTI(jti) {
		return false, errInvalidJTI(jti)
	}
	if expireAt.IsZero() {
		return false, errors.New("authz: 吊销需要明确的过期时刻")
	}
	// SetNXAt 返回「是否写入成功」——false 表示该 jti 的条目已存在。
	// 这正是「是否首次吊销」的答案，直接透传，无需额外查询。
	first, err := r.client.SetNXAt(ctx, revokeJTIKey(jti), "1", expireAt)
	if err != nil {
		return false, fmt.Errorf("authz: 写入吊销列表失败: %w", err)
	}
	return first, nil
}

// Revoked 查询令牌是否被吊销：命中单令牌条目，或签发时间早于主体水位。
//
// 两次查询合并为**一次** MGet（同一 round-trip），键顺序固定：
// 先 jti，后主体水位。
//
// 必须比对水位的**数值**而不是仅看 key 是否存在：若只看存在性，
// 用户被解禁后重新登录拿到的新令牌会在水位 TTL 内被误拒。
//
// **ref 不完整时返回错误，绝不跳过主体级检查**：TokenRef 与 Revoker 都是导出符号，
// 若「Subject 为空则只查 jti」，任何调用方（含未来的 identity 域）直接调用本方法
// 都能绕过禁用用户的吊销——那正是本包最不能有的 fail-open 默认。
func (r *RedisRevoker) Revoked(ctx context.Context, ref TokenRef) (bool, error) {
	if !validJTI(ref.JTI) {
		return false, errInvalidJTI(ref.JTI)
	}
	if err := validateRef(ref); err != nil {
		return false, err
	}
	keys := []string{revokeJTIKey(ref.JTI), revokeSubKey(ref.Type, ref.Subject)}

	values, found, err := r.client.MGet(ctx, keys)
	if err != nil {
		return false, fmt.Errorf("authz: 查询吊销列表失败: %w", err)
	}
	if len(values) != len(keys) || len(found) != len(keys) {
		return false, fmt.Errorf("authz: 吊销列表返回 %d 项，期望 %d 项", len(values), len(keys))
	}
	if found[0] {
		return true, nil
	}
	if !found[1] {
		return false, nil
	}

	waterline, ok := parseWaterline(values[1])
	if !ok {
		// 值损坏说明数据被外部写坏：fail-closed，宁可拒绝也不能放行
		return false, fmt.Errorf("authz: 主体水位值损坏，无法判定吊销状态")
	}
	return ref.IssuedAt < waterline, nil
}

// RevokeSubject 写入主体水位：before 及之前签发的令牌全部失效。
//
// 水位**单调上升**（本方法只接受更大的 before 生效）：更晚的 before 覆盖
// 更多令牌。这由存储侧原子原语保证，没有「读-改-写」竞态。
//
// 为什么必须允许抬高：用户被解禁后再次登录，随后又被禁用——此时水位
// 必须前移，否则第二次禁用期间的令牌仍然可用。
func (r *RedisRevoker) RevokeSubject(ctx context.Context, principal, subject string, before int64, expireAt time.Time) error {
	if principal != TypAdmin && principal != TypClient {
		return errors.New("authz: RevokeSubject 需要合法的主体类型")
	}
	if err := validateSubject(subject); err != nil {
		return err
	}
	if before <= 0 {
		return errors.New("authz: RevokeSubject 需要正的签发时间水位")
	}
	if expireAt.IsZero() {
		return errors.New("authz: RevokeSubject 需要明确的过期时刻")
	}
	if _, err := r.client.SetMaxIntAt(ctx, revokeSubKey(principal, subject), before, expireAt, MinWaterlineTTL); err != nil {
		return fmt.Errorf("authz: 写入主体吊销水位失败: %w", err)
	}
	return nil
}

// validateSubject 校验主体 ID 长度。
//
// **写路径与查询路径必须同源**：若写入时不拦、查询时拦，
// 超长 subject 会写进一条**永远查不回来**的条目——既污染存储，
// 又让该主体的禁用看起来「已生效」实际不生效。
func validateSubject(subject string) error {
	if subject == "" {
		return errors.New("authz: 吊销需要 subject")
	}
	if len(subject) > maxSubjectLen {
		return fmt.Errorf("authz: subject 长度 %d 超过上限 %d", len(subject), maxSubjectLen)
	}
	return nil
}

// parseWaterline 解析水位值；非数字视为损坏。
func parseWaterline(raw string) (int64, bool) {
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

// MemoryRevoker 是进程内吊销列表，**仅**用于本地开发与测试。
//
// 多实例部署必须使用 RedisRevoker，否则各实例吊销状态不一致——
// 「禁用用户」可能在某些实例不生效。装配处（cmd/）须在 prod 环境拒绝本实现。
type MemoryRevoker struct {
	mu    sync.Mutex
	clock func() time.Time
	jtis  map[string]time.Time // jti -> 过期时刻
	subs  map[string]subEntry  // 主体 key -> 水位
}

// subEntry 是主体水位条目。
type subEntry struct {
	before int64     // 该时刻之前签发的令牌失效
	expire time.Time // 条目过期时刻
}

// NewMemoryRevoker 构造进程内吊销列表；clock 为 nil 时使用 time.Now。
func NewMemoryRevoker(clock func() time.Time) *MemoryRevoker {
	if clock == nil {
		clock = time.Now
	}
	return &MemoryRevoker{
		clock: clock,
		jtis:  make(map[string]time.Time),
		subs:  make(map[string]subEntry),
	}
}

// Revoke 写入单令牌条目，过期时刻即 token 的 exp。
//
// 与 Redis 实现一致：过期由条目自带的时刻判定，不看本机时钟。
func (r *MemoryRevoker) Revoke(_ context.Context, jti string, expireAt time.Time) (bool, error) {
	if !validJTI(jti) {
		return false, errInvalidJTI(jti)
	}
	if expireAt.IsZero() {
		return false, errors.New("authz: 吊销需要明确的过期时刻")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// 与 Redis 实现语义一致：已存在（且未过期）即不是首次。
	// 已过期的条目视为不存在——它下面的凭据早已自然失效。
	if exp, ok := r.jtis[jti]; ok && r.clock().Before(exp) {
		return false, nil
	}
	r.jtis[jti] = expireAt
	return true, nil
}

// Revoked 查询令牌是否被吊销；过期条目会被惰性清理。
//
// 与 Redis 实现一致：ref 不完整时报错，不跳过主体级检查（防 fail-open）。
func (r *MemoryRevoker) Revoked(_ context.Context, ref TokenRef) (bool, error) {
	if !validJTI(ref.JTI) {
		return false, errInvalidJTI(ref.JTI)
	}
	if err := validateRef(ref); err != nil {
		return false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.clock()

	if exp, ok := r.jtis[ref.JTI]; ok {
		if now.Before(exp) {
			return true, nil
		}
		delete(r.jtis, ref.JTI)
	}
	key := revokeSubKey(ref.Type, ref.Subject)
	s, ok := r.subs[key]
	if !ok {
		return false, nil
	}
	if !now.Before(s.expire) {
		delete(r.subs, key)
		return false, nil
	}
	return ref.IssuedAt < s.before, nil
}

// RevokeSubject 写入主体水位，过期时刻由调用方按「签发侧基准」算出后传入。
//
// 与 Redis 实现一致：水位单调上升，更早的水位不得覆盖更晚的。
func (r *MemoryRevoker) RevokeSubject(_ context.Context, principal, subject string, before int64, expireAt time.Time) error {
	if principal != TypAdmin && principal != TypClient {
		return errors.New("authz: RevokeSubject 需要合法的主体类型")
	}
	if err := validateSubject(subject); err != nil {
		return err
	}
	if before <= 0 {
		return errors.New("authz: RevokeSubject 需要正的签发时间水位")
	}
	if expireAt.IsZero() {
		return errors.New("authz: RevokeSubject 需要明确的过期时刻")
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	key := revokeSubKey(principal, subject)
	now := r.clock()
	// 下限保护（红队 A-1）：本实现的 clock 即「存储侧时钟」（同进程）。
	// 若调用方传的 expireAt 已在过去或极近，抬到 now+MinWaterlineTTL，
	// 否则条目会立刻被当作过期删除，禁用完全失效。
	if floor := now.Add(MinWaterlineTTL); expireAt.Before(floor) {
		expireAt = floor
	}
	// 值下限保护（第二道终审发现）：水位线**值**也必须以存储侧时钟为准。
	//
	// 攻击路径：掉队实例时钟落后 δ，它写 before=本地now，比真实时刻小 δ。
	// 「禁用用户」于是只覆盖 δ 秒前签发的令牌，这 δ 秒内的令牌禁用后仍可用。
	// 抬到 now - maxWaterlineSkew：偏严安全（多吊销几秒），偏松危险（禁用无效）。
	if floorVal := now.Unix() - int64(maxWaterlineSkew/time.Second); before < floorVal {
		before = floorVal
	}
	if s, ok := r.subs[key]; ok && now.Before(s.expire) && s.before >= before {
		return nil
	}
	r.subs[key] = subEntry{before: before, expire: expireAt}
	return nil
}

// waterlineFor 返回某主体的当前水位线值（测试与本地诊断用）。
//
// 0 表示没有水位线（从未禁用过）。
func (r *MemoryRevoker) waterlineFor(principal, subject string) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := revokeSubKey(principal, subject)
	if e, ok := r.subs[key]; ok {
		return e.before
	}
	return 0
}

// size 返回当前未清理的条目数（测试与本地诊断用）。
func (r *MemoryRevoker) size() (jtis, subjects int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.jtis), len(r.subs)
}
