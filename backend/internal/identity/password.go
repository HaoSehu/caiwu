// password.go —— 口令格式识别、校验与惰性重哈希（L1/L2/L3 三层）。
//
// 本文件是整个 identity 域**风险最高**的一段代码：`identity_users.password_hash`
// 里同时存在两类互不兼容的存储形态，选错校验器会让一整批用户永久无法登录。
//
//	L1 bcrypt    `$2y$` / `$2a$` / `$2b$`（PHP password_hash / Go x-crypto / OpenBSD）
//	L2 ZJMF md5  `###` + 32 位十六进制 md5（ZJMF 迁移遗留，旧插件提供校验）
//	L3 收敛      登录成功后把 L1/L2 的旧形态惰性重哈希为新系统唯一形态 `$2y$12$`
//
// 设计真源：reconstruction/docs/design/p1/PASSWORD-HASH.md（下称 PH）。
//
// 五条不可协商的裁决（PH §0.1），每条都对应一段事故：
//
//	D-1 新哈希一律 `$2y$` 前缀。Go 的 bcrypt 只输出 `$2a$`，而旧 Laravel 在
//	    verify=true 时对 `$2a$` 抛异常——落 `$2a$` 等于断掉回滚路。写入前改第 3
//	    个字节即可，二者算法字节完全相同（PH B-1）。
//	D-2 格式识别**只看内容**，不看 `password_algo` 列。ETL 贴错标就会锁死人。
//	D-3 未知/畸形/超成本哈希 → 统一的「口令错误」+ 告警，**禁止 500**，禁止
//	    回落到另一种算法（PH §2.2：x/crypto 的解析极宽松，会接受 `$2x$`/`$2Y$`）。
//	D-4 重哈希用 CAS（`WHERE password_hash = 旧值`），失败不影响登录。
//	D-5 legacy 校验不依赖插件启用状态，必须是本域一等能力。
//
// 为什么不用 `bcrypt.CompareHashAndPassword` 直接吞掉一切：它只校验首字节 `$`，
// minor 位任意字符都接受（实测接受 `$2x$`/`$2Y$`/`$2Z$`，甚至 59 字节的畸形值）。
// 直接调用会把「本应判为不可用」的数据损坏行当成正常哈希，也会绕过成本上限——
// 一行 `$2y$31$…` 能让单次登录消耗天量 CPU（PH §2.4）。因此顺序固定为：
// **先正则定格式 → 再按格式校验 → 不认识就拒绝**，永不「猜」。
package identity

import (
	"crypto/md5" //nolint:gosec // G401/G501 弱哈希：为校验 ZJMF 迁移遗留的 ###md5 口令所必需，只在 L2 校验路径使用，且成功后立即惰性 rehash 为 bcrypt
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"caiwu/reconstruction/internal/platform/errs"
)

// PasswordFormat 是按**存储内容**识别出的口令形态。
//
// 注意它与 PasswordAlgo（DB 标签）是两件事：本类型来自对内容的正则判定，
// 是鉴权的唯一依据；PasswordAlgo 只是写入时的观测标签（D-2）。
type PasswordFormat int

const (
	// FormatUnknown 无法识别的形态（空串、明文、argon2id、`$2x$`、尾部垃圾…）
	FormatUnknown PasswordFormat = iota
	// FormatBcrypt bcrypt 族，成本与版本见 bcryptVersion
	FormatBcrypt
	// FormatLegacyZJMFMD5 ZJMF 遗留 `###` + 32 位十六进制
	FormatLegacyZJMFMD5
)

// String 返回稳定的小写标识，供日志与指标标签使用（不含任何哈希片段）。
func (f PasswordFormat) String() string {
	switch f {
	case FormatBcrypt:
		return "bcrypt"
	case FormatLegacyZJMFMD5:
		return "legacy_md5"
	case FormatUnknown:
		return formatLabelUnknown
	}
	return formatLabelUnknown
}

// 口令成本约束，对齐 PH §2.4 与 §3.5。
const (
	// defaultTargetCost 与旧 Laravel 框架默认一致（≈200ms）
	defaultTargetCost = 12
	// defaultMaxCost 是校验的成本上限（≈800ms）。
	//
	// 成本 ≥15 的哈希**在调用 bcrypt 之前**就被判为不可用：bcrypt 成本每 +1
	// 计算量翻倍，一行 `$2y$31$…` 足以让单次登录消耗天量 CPU，这是
	// 「数据损坏 → 登录接口被拖垮」的放大器。
	defaultMaxCost = 14
	// bcryptMaxPasswordBytes 是 bcrypt 实际参与运算的字节数。
	//
	// 写入侧必须先截断：Go 的 GenerateFromPassword 对 >72 字节直接返回
	// ErrPasswordTooLong，而 PHP 是静默截断——不截断会让 >72 字节的新口令
	// 「既改不了也登不上」（PH §3.3）。
	bcryptMaxPasswordBytes = 72
	// maxPlaintextBytes 是校验入口的硬上限（PH S0），先于任何哈希计算。
	//
	// 没有它时一次请求就能用 1 MiB 明文喂给 bcrypt 做 200ms 的 CPU 放大，
	// 而攻击成本只有一次网络往返。
	maxPlaintextBytes = 1024
	// minNewPasswordRunes 是新口令的最小长度（与 OpenAPI `:302` 一致）。
	//
	// 登录入口不做长度下限：存量里可能存在 <6 字节的旧口令，加了就永远登不上
	// （PH F-2 的前提风险）。下限只作用于**写入新口令**的路径。
	minNewPasswordRunes = 8
	// maxNewPasswordRunes 是新口令的字符上限（OpenAPI 128 字符）。
	maxNewPasswordRunes = 128
)

// 三条格式正则，严格、按序、互斥（PH §2.1）。
//
// bcrypt 正则把成本锁在 04..31：更低会被 x/crypto 静默提升到默认成本，
// 更高则先在正则层被限制，再由 maxCost 做第二道闸——两道闸都必须有，
// 因为正则只能表达静态范围，成本上限要允许部署时调整。
var (
	// 用 `[12]\d` 而不是 `[12][0-9]`：两者等价，后者会被 regexpSimplify 判为
	// 可简化写法。正则的可读性在这里不是首要目标——它已由下方注释与测试表覆盖。
	bcryptRe = regexp.MustCompile(`^\$2([aby])\$(0[4-9]|[12]\d|3[01])\$[./A-Za-z0-9]{53}$`)
	// legacyRe 只认长度恰为 35 且后 32 位全为十六进制；大小写都接受，
	// 比对时两侧小写化（比旧实现宽一档，PH M-6：旧实现大小写敏感导致
	// 大写 hex 的存量用户永远判负）。
	legacyRe = regexp.MustCompile(`^###[0-9a-fA-F]{32}$`)
)

// guardHash 是时序均一用的固定 bcrypt 哈希（明文 `caiwu-timing-guard-v1`）。
//
// 为什么需要：F2（md5）路径与 S1 的各拒绝分支都比 bcrypt 快几个数量级，攻击者
// 可用响应时间区分「账号不存在」「口令错」「走的是 legacy」「格式损坏」，
// 从而枚举账号或针对性爆破（PH F-4）。因此凡未执行 bcrypt 的失败路径，
// 都要用这个常量补一次等量计算。
//
// 必须是 `$2y$` + targetCost 的固定常量，**不得从配置读取**：部署差异会让
// 不同实例的时序不同，反而成为新的指纹。其明文无任何授权意义。
const guardHash = "$2y$12$fqS08uA3.Vjb9WQ8H8ZOu.UQC8ibI6juTD.NbfY2ZixmUAvsxLh1G"

// 结构化的内部失败原因。**禁止**写进对外响应或 problem+json 的 detail（PH §3.2）：
// 它们能区分账号是否存在、口令格式与数据是否损坏。
const (
	reasonEmptyInput    = "empty_input"
	reasonTooLong       = "too_long"
	reasonNoStoredHash  = "no_stored_hash"
	reasonFormatUnrecog = "format_unrecognized"
	reasonCostAboveCap  = "cost_above_cap"
	reasonBadPassword   = "bad_password"
	// formatLabelUnknown 是 FormatUnknown 的指标标签。抽成常量是因为它同时
	// 出现在 String 的 case 与 default 两处，字面量重复会让标签在改动时漂移。
	formatLabelUnknown = "unknown"
)

// ErrUnusableStored 表示存储值不可用（空串/畸形/超成本）。
//
// 对外必须与「口令错误」同形同码（401），本错误只用于内部告警与指标。
// 单独成哨兵是因为调用方（登录用例）需要区分「数据损坏需运维处置」与
// 「用户就是输错了」——但区分只在日志里，不在响应里。
var ErrUnusableStored = errors.New("identity: 口令存储值不可用")

// PasswordCostConfig 是口令成本配置。
type PasswordCostConfig struct {
	// TargetCost 是目标成本；低于它的 bcrypt 会被标记 NeedRehash
	TargetCost int
	// MaxCost 是校验上限；超过它的哈希直接判为不可用
	MaxCost int
}

// DefaultPasswordCostConfig 返回默认成本配置（12 / 14）。
func DefaultPasswordCostConfig() PasswordCostConfig {
	return PasswordCostConfig{TargetCost: defaultTargetCost, MaxCost: defaultMaxCost}
}

// PasswordDeps 是可注入的密码学原语，供单测断言「某条路径根本不该调用 bcrypt」。
//
// 为什么把这几个函数做成可注入字段而不是直接调包级函数：PH §6.2 的 T-4/T-5/T-6
// 要求「未知格式不得调用 bcrypt」「成本 31 的行 bcrypt 调用次数 = 0」——
// 只有把调用点变成可计数的依赖，这些断言才不是靠肉眼看代码。
type PasswordDeps struct {
	// Compare 等价于 bcrypt.CompareHashAndPassword
	Compare func(hashedPassword, plaintext []byte) error
	// Generate 等价于 bcrypt.GenerateFromPassword
	Generate func(plaintext []byte, cost int) ([]byte, error)
}

// PasswordOption 是 PasswordVerifier 的可选配置。
type PasswordOption func(*PasswordVerifier)

// WithPasswordDeps 替换密码学原语（只应在测试中使用）。
func WithPasswordDeps(d PasswordDeps) PasswordOption {
	return func(v *PasswordVerifier) { v.deps = d }
}

// WithPasswordClock 替换时钟（只应在测试中使用）。
func WithPasswordClock(now func() time.Time) PasswordOption {
	return func(v *PasswordVerifier) { v.now = now }
}

// PasswordVerifier 是口令校验与哈希的唯一入口。
//
// **无内部可变状态**，可并发共享：并发登录是最常见的场景，带可变状态的
// 校验器会引入数据竞争。
type PasswordVerifier struct {
	targetCost int
	maxCost    int
	deps       PasswordDeps
	now        func() time.Time
}

// NewPasswordVerifier 构造校验器。
//
// **fail-closed**：成本配置越界或依赖为 nil 一律拒绝构造，而不是等到第一次
// 登录才 panic。装配错误必须在启动阶段暴露（cmd/ 的构造链会立刻失败）。
func NewPasswordVerifier(cfg PasswordCostConfig, opts ...PasswordOption) (*PasswordVerifier, error) {
	if cfg.TargetCost < bcrypt.MinCost || cfg.TargetCost > cfg.MaxCost {
		return nil, errs.Newf(errs.CodePLTInternal,
			"identity: TargetCost=%d 非法（必须在 %d..MaxCost 之间）", cfg.TargetCost, bcrypt.MinCost)
	}
	if cfg.MaxCost > bcrypt.MaxCost {
		return nil, errs.Newf(errs.CodePLTInternal,
			"identity: MaxCost=%d 超过 bcrypt 上限 %d", cfg.MaxCost, bcrypt.MaxCost)
	}
	v := &PasswordVerifier{
		targetCost: cfg.TargetCost,
		maxCost:    cfg.MaxCost,
		deps: PasswordDeps{
			Compare:  bcrypt.CompareHashAndPassword,
			Generate: bcrypt.GenerateFromPassword,
		},
		now: time.Now,
	}
	for _, opt := range opts {
		opt(v)
	}
	if v.deps.Compare == nil || v.deps.Generate == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: 口令校验依赖不完整（Compare/Generate 不能为 nil）")
	}
	if v.now == nil {
		return nil, errs.New(errs.CodePLTInternal, "identity: 口令校验时钟不能为 nil")
	}
	return v, nil
}

// Verdict 是一次校验的完整结论。
//
// Reason 是**内部**诊断信息：禁止进入响应、禁止进入 problem+json。
type Verdict struct {
	// OK 表示口令正确
	OK bool
	// Format 是按内容识别出的形态
	Format PasswordFormat
	// Cost 是 bcrypt 成本（legacy 为 0）
	Cost int
	// NeedRehash 表示「口令正确且该存储形态应当收敛」
	NeedRehash bool
	// Reason 是内部失败原因（成功时为空）
	Reason string
}

// Detect 按内容识别存储形态（纯函数，可单测，也是 ETL 打标的共享实现）。
//
// 返回成本只对 bcrypt 有意义；成本越界不在本函数判断，由 Verify 施加
// maxCost 闸——Detect 只回答「它长什么样」。
//
// 返回值命名是为了让调用点读起来不必猜哪个是成本：
// `format, cost := Detect(stored)`。命名结果同时也是 gocritic unnamedResult 的整改。
func Detect(stored string) (format PasswordFormat, cost int) {
	if m := bcryptRe.FindStringSubmatch(stored); m != nil {
		// m[2] 是两位十进制成本，正则已保证落在 04..31
		return FormatBcrypt, int(m[2][0]-'0')*10 + int(m[2][1]-'0')
	}
	if legacyRe.MatchString(stored) {
		return FormatLegacyZJMFMD5, 0
	}
	return FormatUnknown, 0
}

// Verify 校验口令。
//
// 返回 error 的语义严格限定为「存储值不可用」（ErrUnusableStored 包装），
// 调用方因此可以把「用户输错」与「数据损坏」分别计数，但**对外必须同形**。
// 任何情况下不 panic、不返回 5xx 语义、不做跨格式回落。
func (v *PasswordVerifier) Verify(stored string, plaintext []byte) (Verdict, error) {
	if v == nil {
		return Verdict{}, errs.New(errs.CodePLTInternal,
			"identity: PasswordVerifier 未初始化（必须用 NewPasswordVerifier 构造）")
	}
	// ── S0 入参护栏：先于任何哈希计算，避免 CPU 放大 ──
	if len(plaintext) == 0 {
		return Verdict{Format: FormatUnknown, Reason: reasonEmptyInput}, nil
	}
	if len(plaintext) > maxPlaintextBytes {
		return Verdict{Format: FormatUnknown, Reason: reasonTooLong}, nil
	}
	if stored == "" {
		return Verdict{Format: FormatUnknown, Reason: reasonNoStoredHash},
			fmt.Errorf("%w: %s", ErrUnusableStored, reasonNoStoredHash)
	}

	// ── S1 格式识别：只看内容，不看 password_algo 列（D-2） ──
	format, cost := Detect(stored)
	switch format {
	case FormatBcrypt:
		if cost > v.maxCost {
			// 必须在调用 bcrypt 之前拦住，否则这一行就是一次 CPU DoS
			return Verdict{Format: format, Cost: cost, Reason: reasonCostAboveCap},
				fmt.Errorf("%w: %s（cost=%d）", ErrUnusableStored, reasonCostAboveCap, cost)
		}
	case FormatLegacyZJMFMD5:
		// cost 为 0，无需闸门
	case FormatUnknown:
		return Verdict{Format: format, Reason: reasonFormatUnrecog},
			fmt.Errorf("%w: %s", ErrUnusableStored, reasonFormatUnrecog)
	}

	// ── S2 校验：各格式独立，绝不跨格式回落 ──
	//
	// 这里用 matched 布尔而不是直接 `if err := Compare(...); err != nil { return ..., nil }`：
	// 「比对失败」是**业务结果**（reason=bad_password，返回 nil error），
	// 而 nilerr 静态检查会把「有 err 却返回 nil」当成缺陷。先落成布尔，
	// 让「错误」与「校验不通过」在类型上就分开——这也正是本函数 error 语义的
	// 唯一含义：只有「存储值不可用」才是 error。
	matched := false
	if format == FormatBcrypt {
		matched = v.deps.Compare([]byte(stored), plaintext) == nil
	} else {
		matched = verifyLegacyMD5(stored, plaintext)
		if !matched {
			// S3 时序均一：md5 路径失败也要付一次 bcrypt 的成本
			v.equalizeTiming(plaintext)
		}
	}
	if !matched {
		return Verdict{Format: format, Cost: cost, Reason: reasonBadPassword}, nil
	}

	// ── S5 收敛决策：只产出建议，不写库 ──
	return Verdict{
		OK:         true,
		Format:     format,
		Cost:       cost,
		NeedRehash: v.needsRehash(format, cost, stored, plaintext),
	}, nil
}

// verifyLegacyMD5 校验 ZJMF 遗留的 `###`+md5。
//
// 三条与旧实现刻意的差异：
//  1. **按原始字节算 md5**，不做 trim、不做 Unicode 归一化——旧系统就是按字节
//     算的，任何「顺手规范化」都会让含全角字符或尾部空格的存量用户登不上。
//  2. **两侧小写化**后比较：旧实现用 `hash_equals` 区分大小写，导致大写 hex 的
//     存量用户永远判负（PH M-6）。放宽只影响我们比旧系统更宽容，不影响安全。
//  3. **常量时间比较**：md5 是弱哈希，普通 `==` 的逐字节短路比较会泄露前缀匹配
//     长度，给在线爆破提供时序侧信道。
func verifyLegacyMD5(stored string, plaintext []byte) bool {
	sum := md5.Sum(plaintext) //nolint:gosec // G401：见 import 处说明，L2 兼容校验
	want := hex.EncodeToString(sum[:])
	got := strings.ToLower(stored[3:]) // 正则已保证长度 ≥35
	return subtle.ConstantTimeCompare([]byte(want), []byte(got)) == 1
}

// EqualizeTiming 对外暴露时序均一，供「账号不存在」等**不进入 Verify** 的
// 失败路径补齐等量计算。
//
// 这类路径连存储值都没有，无法走 Verify；若直接返回，响应时间会比「口令错」
// 快一个数量级，账号枚举只需要拿秒表（PH S3 的同类问题）。
func (v *PasswordVerifier) EqualizeTiming(plaintext []byte) {
	if v == nil {
		return
	}
	if len(plaintext) > maxPlaintextBytes {
		// 超长输入在 Verify 里会被 S0 直接拒绝（不做哈希），这里保持同一策略，
		// 否则超长明文反而成了「最慢的那条路径」，形成新的可观测差异。
		return
	}
	v.equalizeTiming(plaintext)
}

// equalizeTiming 用固定 GuardHash 补一次 bcrypt 计算，丢弃结果。
//
// 目的只是「消耗等量 CPU」，任何返回值都没有业务含义。用 discardCompare
// 而不是 `_ =`：errcheck 配置了 check-blank，裸 `_ =` 会被判为未检查错误，
// 而加 //nolint 又会掩盖「这里确实有一个不该被检查的调用」这个事实。
func (v *PasswordVerifier) equalizeTiming(plaintext []byte) {
	discardCompare(v.deps.Compare, []byte(guardHash), plaintext)
}

// discardCompare 执行一次比对并显式丢弃结果。
//
// 把「刻意忽略」收敛到一个函数里，比在每个调用点写 //nolint 更可审计：
// 全仓只有这一处可以忽略 bcrypt 的返回值。
func discardCompare(compare func(hashedPassword, plaintext []byte) error,
	hashed, plaintext []byte) {
	_ = compare(hashed, plaintext) //nolint:errcheck // 只为时序均一，结果无业务含义
}

// needsRehash 实现 PH §3.1 S5 的收敛决策。
//
// 关键边界 B-2：legacy 且明文 >72 字节时**不重哈希**。md5 用了全部字节，
// bcrypt 只能用前 72 字节；重哈希后「前 72 字节相同、尾部不同」的口令也能
// 登录，等于静默削弱该用户口令。这批用户在下一次主动改密时自然收敛。
func (v *PasswordVerifier) needsRehash(format PasswordFormat, cost int, stored string, plaintext []byte) bool {
	switch format {
	case FormatLegacyZJMFMD5:
		return len(plaintext) <= bcryptMaxPasswordBytes
	case FormatBcrypt:
		if cost < v.targetCost {
			return true
		}
		// 2a/2b 归一为 2y（D-1）；已是最新形态时不再写库
		return !strings.HasPrefix(stored, "$2y$")
	case FormatUnknown:
		// 没有可信的「明文—哈希」对应关系，重哈希无从谈起
		return false
	}
	return false
}

// Hash 生成新系统唯一形态的口令哈希（`$2y$` + targetCost）。
//
// **只用于「用户正在设置新口令」的路径**（改密 / 重置），因此会执行新口令
// 长度策略。惰性重哈希**必须**用 Rehash 而不是本方法：存量 legacy 用户里
// 可能存在短于下限的旧口令（旧登录入口要求 6 位，ZJMF 侧无证据），
// 走本方法会让这批人永远无法从 md5 收敛，等于把弱哈希永久留在库里。
//
// 返回的哈希可直接落库；`password_algo` 应同时写 `bcrypt`。
func (v *PasswordVerifier) Hash(plaintext []byte) (string, error) {
	if v == nil {
		return "", errs.New(errs.CodePLTInternal,
			"identity: PasswordVerifier 未初始化（必须用 NewPasswordVerifier 构造）")
	}
	if err := ValidateNewPassword(string(plaintext)); err != nil {
		return "", err
	}
	return v.hashUnchecked(plaintext)
}

// Rehash 生成惰性收敛用的哈希（**不施加新口令策略**）。
//
// 为什么必须与 Hash 分开：重哈希的输入是**用户已有的旧口令**，我们无权也
// 无法改变它的长度。若在这里套用 min-8 甚至 min-6 的策略，任何一位存量短口令
// 用户每次登录都会收敛失败——哈希始终停在 `###`md5，弱哈希（32 位 md5，
// 可离线秒破）就永久留存，与 L3 收敛层的目的完全相反。
//
// 调用前提：**口令已经校验通过**（Verify 返回 OK 且 NeedRehash）。
// 因此这里不接受「未验证的输入」——本方法不改变任何安全语义，只改变存储形态。
func (v *PasswordVerifier) Rehash(plaintext []byte) (string, error) {
	if v == nil {
		return "", errs.New(errs.CodePLTInternal,
			"identity: PasswordVerifier 未初始化（必须用 NewPasswordVerifier 构造）")
	}
	if len(plaintext) == 0 {
		// 空口令在 Verify 的 S0 就被拒绝了，走到这里说明调用方跳过了校验。
		// 拒绝而不是生成一个空口令的哈希：那种哈希会被当成合法凭据落库。
		return "", errs.New(errs.CodePLTInternal,
			"identity: 重哈希需要非空口令（调用方必须先用 Verify 校验通过）")
	}
	return v.hashUnchecked(plaintext)
}

// hashUnchecked 是生成 bcrypt 哈希的实际实现，不做任何策略校验。
//
// 策略校验（新口令长度）在 Hash 里；调用前提（口令已校验通过）在 Rehash 里。
// 这里只负责「字节 → `$2y$` 哈希」这一步，职责单一，也便于两条路径共用。
func (v *PasswordVerifier) hashUnchecked(plaintext []byte) (string, error) {
	raw, err := v.deps.Generate(truncateForBcrypt(plaintext), v.targetCost)
	if err != nil {
		// 不把底层错误原文透出：它可能包含口令长度等结构性信息
		return "", errs.New(errs.CodePLTInternal, "identity: 生成口令哈希失败").WithCause(err)
	}
	return normalizeToBcrypt2y(string(raw))
}

// truncateForBcrypt 按字节截断到 bcrypt 可处理的长度。
//
// 截断而非报错：旧系统静默截断，报错会让 >72 字节的新口令「既改不了也登不上」。
// 截断后哈希与「前 72 字节」等价，是旧系统已有的语义，不是新增缺陷。
func truncateForBcrypt(plaintext []byte) []byte {
	if len(plaintext) > bcryptMaxPasswordBytes {
		return plaintext[:bcryptMaxPasswordBytes]
	}
	return plaintext
}

// normalizeToBcrypt2y 把 Go 生成的 `$2a$` 前缀改写为 `$2y$`（D-1）。
//
// 二者**算法字节完全相同**，只有版本标记不同；实测互验通过。改写不重算哈希，
// 成本可以忽略。若忘做这一步，回滚到旧 Laravel 后凡是切流后登录过的用户
// 都会在 `Hash::check` 处抛异常。
func normalizeToBcrypt2y(hash string) (string, error) {
	if format, _ := Detect(hash); format != FormatBcrypt {
		// 生成器的输出不符合我们的格式闸，说明依赖被替换成了别的东西。
		// 宁可失败也不能把「我们认不出的哈希」写进库。
		return "", errs.New(errs.CodePLTInternal,
			"identity: 生成器输出的口令哈希不符合 bcrypt 格式（依赖配置错误）")
	}
	if strings.HasPrefix(hash, "$2a$") || strings.HasPrefix(hash, "$2b$") {
		return "$2y$" + hash[4:], nil
	}
	return hash, nil
}

// ValidateNewPassword 校验**新口令**的策略（写入路径专用）。
//
// 只对「设置新口令」生效，登录路径绝不调用：存量旧口令可能短于下限，
// 加上会让这批用户永远登不上（PH F-2）。
func ValidateNewPassword(plain string) error {
	if plain == "" {
		return errs.New(errs.CodePLTValidationFailed, "新口令不能为空")
	}
	// 按 rune 计长度：中文口令按字符数判断才符合用户直觉，按字节会让
	// 「四个汉字 = 12 字节」被当成 12 个字符通过更严格的策略。
	n := len([]rune(plain))
	if n < minNewPasswordRunes {
		return errs.Newf(errs.CodePLTValidationFailed,
			"新口令至少 %d 个字符（当前 %d）", minNewPasswordRunes, n)
	}
	if n > maxNewPasswordRunes {
		return errs.Newf(errs.CodePLTValidationFailed,
			"新口令最多 %d 个字符（当前 %d）", maxNewPasswordRunes, n)
	}
	return nil
}

// String 让 Verdict 可用于结构化日志而不会泄露哈希（只含形态/成本/原因）。
func (v Verdict) String() string {
	return fmt.Sprintf("ok=%t format=%s cost=%d rehash=%t reason=%s",
		v.OK, v.Format, v.Cost, v.NeedRehash, v.Reason)
}
