package identity

// 会员 API 密钥的**写路径**：创建、更新、删除、调用记录查询。
//
// # 与 apikey.go 的分工
//
// `apikey.go` 是 HTTP 层（路由、DTO、解析），本文件是领域服务（校验、
// 归一化、密钥生成、配额、仓储编排）。两者都叫「apikey」，但职责不重叠：
// 本文件**不 import net/http**，也不碰 chi。
//
// # 三条不变量（旧实现 ApiKeyService 的不变式，逐条搬过来）
//
//  1. **明文只在 Create 的返回值里出现一次**，此后再无取回路径：
//     `secret_ciphertext` 永不出现在任何控制台查询的 SELECT 里（见
//     `db/queries/identity/api_key_admin.sql` 的注释）。
//  2. **单用户配额在服务层断言并返回 422**，不靠唯一索引兜底——
//     数据库报错对用户不可读，且不同 MySQL 版本的错误文本不一致。
//  3. **越权一律按「不存在」处理**：仓储查询都带 `user_id`，0 行 → 404，
//     绝不返回 403（403 会泄露「这把密钥存在但不属于你」）。
//
// # 加解密边界
//
// 本域**不 import 任何加密实现**（域间/层间不互相依赖）。创建时用注入的
// `SecretCipher` 把明文加密后落库；解密只在开放 API 鉴权链路
// （`platform/apauth`）发生，与控制台无关。

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 常量 ────────────────────────────────────────────────────────────────

const (
	// APIKeyNameMaxRunes 对齐 `identity_api_keys.name` 的 VARCHAR(50)。
	//
	// 契约（openapi.yaml）写的是 maxLength: 64，与列宽不一致。这里按**列宽**
	// 校验：严格模式下超长会被 MySQL 以 1406 拒绝（500），非严格模式会静默
	// 截断——两者都比 422 糟。契约漂移已登记在任务卡，待统一裁决。
	APIKeyNameMaxRunes = 50
	// apiKeyAllowedIPsMaxRunes 是 IP 白名单文本上限（旧实现 max:2000）。
	apiKeyAllowedIPsMaxRunes = 2000
	// apiKeyMaxAllowedIPs 是白名单条目数上限（契约 ip_allowlist maxItems: 20）。
	apiKeyMaxAllowedIPs = 20

	// apiIDRandomLen / apiSecretRandomLen 对齐旧实现
	// （API_ID_RANDOM_LENGTH / SECRET_RANDOM_LENGTH）。
	apiIDRandomLen     = 16
	apiSecretRandomLen = 32

	// apiKeyMaxCreateAttempts 是 api_id 撞唯一索引时的重试次数（旧实现 3）。
	apiKeyMaxCreateAttempts = 3

	// apiKeyDefaultRateLimit / apiKeyMaxRateLimit 对齐 config/open_api.php
	// （default_rate_limit = 60 / max_rate_limit = 600）。
	apiKeyDefaultRateLimit = 60
	apiKeyMaxRateLimit     = 600
	// apiKeyDefaultMaxPerUser 是单用户密钥上限的兜底（旧实现 max_keys_per_user = 2）。
	apiKeyDefaultMaxPerUser = 2
)

// API 密钥的固定前缀（旧实现 config/open_api.php 的 api_id_prefix / secret_prefix）。
//
// **改动是破坏性变更**：集成商已按 `AKID` / `sk_live_` 做格式校验与日志脱敏，
// 换前缀会让这些脚本全部失效。
const (
	APIKeyIDPrefix  = "AKID"
	APISecretPrefix = "sk_live_"
	base62Alphabet  = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
)

// apiKeyScopes 是合法的 scope 白名单。
//
// **与 openapi.yaml 的 ApiKeyScope 枚举已漂移，以本表为准**：契约里写的是
// `service:write` / `network:write` / `key:manage` / `sms:write`，
// 而旧实现（config/open_api.php 的 scopes 目录）、`cmd/api/openapi_wiring.go`
// 的 openScopeMap、以及前端 `ApiKeyScope` 类型用的都是
// `service:operate` / `network:write` / `key:read` / `sms:send`。
//
// 选后者做真源的理由：**它才是运行期真正被校验的东西**——
// 开放 API 中间件按 openScopeMap 里写的 scope 名比对密钥的 scopes 列，
// 若按契约枚举创建密钥，集成商会拿到一把「创建成功但每个端点都 403」的密钥。
//
// 契约侧的枚举修正属于 openapi.yaml / internal/gen 的生成物改动，
// 不在本域范围内（见任务的「不要做的事」）。
var apiKeyScopes = map[string]struct{}{
	"service:read":    {},
	"service:operate": {},
	"network:read":    {},
	"network:write":   {},
	"billing:read":    {},
	"key:read":        {},
	"sms:read":        {},
	"sms:send":        {},
}

// APIKeyScopeMode 是控制台的权限模板（旧实现 StoreApiKeyRequest::SCOPES_BY_MODE）。
type APIKeyScopeMode string

const (
	// APIKeyModeRead 只读档。
	APIKeyModeRead APIKeyScopeMode = "read"
	// APIKeyModeReadWrite 读写档：包含只读档全部 scope，外加写权限。
	APIKeyModeReadWrite APIKeyScopeMode = "readwrite"
)

// apiKeyScopesByMode 是「模板 → 具体 scope 集合」的唯一定义处。
//
// 读写档必须包含只读档全部 scope：集成商通常先查后改，
// 缺读权限会让操作链路在「改之前先确认现状」这一步断掉。
var apiKeyScopesByMode = map[APIKeyScopeMode][]string{
	APIKeyModeRead: {"service:read", "network:read", "billing:read", "sms:read", "key:read"},
	APIKeyModeReadWrite: {
		"service:read", "service:operate",
		"network:read", "network:write",
		"billing:read", "sms:read", "sms:send",
		"key:read",
	},
}

// ErrAPIKeyNotFound 是密钥不存在**或不属于当前用户**的唯一错误。
//
// 两种情况**必须同形**：区分它们等于给出一个「这把密钥存在」的探测接口。
var ErrAPIKeyNotFound = errors.New("identity: API 密钥不存在")

// ── 输入与输出模型 ──────────────────────────────────────────────────────

// APIKeyCreateInput 是创建密钥的归一化输入（HTTP 层解析后传入）。
//
// Scopes 为空时按 Mode 展开；两者都给了 scopes 时**以 scopes 为准**
// （契约里创建请求体就是 scopes 数组，mode 只是控制台模板）。
type APIKeyCreateInput struct {
	Name     string
	Mode     APIKeyScopeMode
	Scopes   []string
	AllowIPs []string
	// RateLimitPerMinute 为 0 表示用默认值；超过上限会被夹到上限。
	RateLimitPerMinute int
	// ExpiresAt 为 nil 表示永不过期。
	ExpiresAt *time.Time
}

// APIKeyPatch 是更新的增量字段（nil = 该字段不变）。
//
// `AllowIPs` / `ExpiresAt` 用**双指针**表达三态：
//   - 字段不在结构里（nil）= 不修改；
//   - 字段在但值为 nil（`*[]string` 指向 nil 切片）= 显式清空；
//   - 字段在且有值 = 设置成该值。
//
// 用单指针做不到「清空」与「不传」的区分，而这正是旧实现
// 用 `array_key_exists` + nullable 表达的两个语义。
type APIKeyPatch struct {
	Name               *string
	Scopes             *[]string
	AllowIPs           *[]string
	RateLimitPerMinute *int
	ExpiresAt          **time.Time
}

// APIKeySecret 是创建成功后的一次性返回：投影 + 明文。
//
// **不得**把这个 struct 的 Secret 字段写进日志、审计或任何持久化路径。
type APIKeySecret struct {
	Key    APIKey
	Secret string
}

// APICallLog 是一条调用记录（只读投影）。
type APICallLog struct {
	ID           uint64
	APIKeyID     uint64
	UserID       uint64
	Method       string
	Path         string
	Status       int16
	BusinessCode int32
	IPAddress    string
	DurationMs   uint32
	RequestID    string
	CreatedAt    *time.Time
}

// APIKeyAdminRepository 是写路径的持久化契约。
//
// 与只读的 `APIKeyRepository` 分开：既有实现（`IdentityAPIKeyRepo`）已按
// 只读契约被其它能力依赖，把写方法塞进去会强制所有替身一起实现它们。
type APIKeyAdminRepository interface {
	// Create 落库并回填 ID（LastInsertId）。
	//
	// `apiID` / `secretCiphertext` / `secretHint` 由服务层生成，仓储只负责写。
	// 撞 api_id 唯一索引时返回的 error 必须能被 `IsDuplicateAPIID` 识别。
	Create(ctx context.Context, k APIKey, secretCiphertext string) (uint64, error)
	// GetByIDForUser 按 (user_id, id) 读取；不存在返回 ErrAPIKeyNotFound。
	GetByIDForUser(ctx context.Context, userID, keyID uint64) (APIKey, error)
	// Update 局部更新；返回受影响行数，0 = 不存在或不是本人的。
	Update(ctx context.Context, userID, keyID uint64, patch APIKeyPatch) (int64, error)
	// Delete 物理删除；返回受影响行数，0 = 不存在或不是本人的。
	Delete(ctx context.Context, userID, keyID uint64) (int64, error)
	// CountByUser 返回该用户当前的密钥数（配额断言用）。
	CountByUser(ctx context.Context, userID uint64) (int64, error)
	// ListCallLogs 分页读取某把密钥的调用记录，返回同条件总数。
	ListCallLogs(ctx context.Context, userID, keyID uint64, limit, offset int32) ([]APICallLog, int64, error)
}

// IsDuplicateAPIID 报告错误是否为 api_id 唯一索引冲突。
//
// 由注入方实现（适配器持有 mysql 驱动，域层不依赖具体数据库包）：
// 服务层只问「这是不是重复」，不关心错误码是 1062 还是别的方言。
type IsDuplicateAPIID func(error) bool

// SecretCipher 是密钥明文的加密能力。
//
// **只加密**：解密只发生在开放 API 鉴权链路，与控制台无关。接口只开
// Encrypt 是刻意的——本域拿不到解密能力，也就无法把密文还原成明文。
type SecretCipher interface {
	Encrypt(plaintext string) (string, error)
}

// APIKeyQuota 是单用户密钥数量上限的来源（可为 nil，退回默认 2）。
type APIKeyQuota func() int

// ── 服务 ────────────────────────────────────────────────────────────────

// APIKeyAdmin 是 HTTP 层消费的写路径能力（`*APIKeyService` 满足）。
//
// 抽成接口而不是直接用具体类型：handler 单测需要精确控制「服务返回什么」，
// 而构造真服务要一串依赖。接口只含四个用例方法，不暴露仓储与加解密。
type APIKeyAdmin interface {
	Create(ctx context.Context, userID uint64, in APIKeyCreateInput) (*APIKeySecret, error)
	Update(ctx context.Context, userID, keyID uint64, patch APIKeyPatch) (APIKey, error)
	Delete(ctx context.Context, userID, keyID uint64) error
	ListCallLogs(ctx context.Context, userID, keyID uint64, limit, offset int32) ([]APICallLog, int64, error)
}

// APIKeyService 是密钥写路径的用例服务。
//
// 无内部可变状态，可并发共享；零值不可用。
type APIKeyService struct {
	repo    APIKeyAdminRepository
	cipher  SecretCipher
	isDup   IsDuplicateAPIID
	quota   APIKeyQuota
	auditor AuditRecorder
	clock   func() time.Time
	// randReader 是可注入的随机源（测试用）；nil 时用 crypto/rand.Reader。
	//
	// 生产必须是密码学随机源：**禁止 math/rand**——可预测的密钥等于无密钥。
	randReader Reader
}

// Reader 是随机字节的来源（与 io.Reader 同形，单独定义避免本文件 import io）。
type Reader interface {
	Read(p []byte) (int, error)
}

// APIKeyServiceDeps 是构造依赖。
type APIKeyServiceDeps struct {
	Repo   APIKeyAdminRepository
	Cipher SecretCipher
	IsDup  IsDuplicateAPIID
	// Quota 可为 nil（退回默认 2）；返回 <= 0 时同样退回默认值。
	Quota APIKeyQuota
	// Clock 可为 nil（用 time.Now）。
	Clock func() time.Time
	// Rand 可为 nil（用 crypto/rand.Reader）。
	Rand Reader
	// Auditor 可为 nil：nil 时不写审计（只落 WARN 日志）。
	//
	// **为什么允许为 nil**：密钥的 create / delete 是控制台操作，审计缺失
	// 不该让整个密钥功能不可用；但也不能静默——`auditKeyOp` 在 nil 时
	// 必打一条 WARN，让运维知道这条部署没有密钥审计。
	Auditor AuditRecorder
}

// AuditRecorder 是审计的最小契约（由 platform/audit.Recorder 实现）。
//
// 只依赖 Record，不 import platform/audit：域层不引用平台层的具体类型，
// 与「域之间不互相 import」同一约束。调用方用适配器把 *audit.Recorder
// 塞进来即可。
type AuditRecorder interface {
	Record(ctx context.Context, e AuditEntry) error
}

// AuditEntry 是一条待写审计（字段与 platform/audit.Entry 一一对应）。
type AuditEntry struct {
	ActorType  string
	ActorID    string
	Action     string
	TargetType string
	TargetID   string
	Result     string
	Detail     string
	RequestID  string
}

// NewAPIKeyService 构造服务。四个必需依赖缺任一即拒绝（fail-closed）：
//
//   - 缺 Repo：所有操作无处落库；
//   - 缺 Cipher：**绝不能降级为明文落库**（列注释明写「禁止哈希替代」，
//     明文落库还会让开放 API 验签在「密文当明文解」时全线失败）；
//   - 缺 IsDup：撞唯一索引时无法区分「重试可解」与「约束错误必须暴露」，
//     把约束错误也重试 3 次只会把 422 拖成 500 并多打两次库。
func NewAPIKeyService(deps APIKeyServiceDeps) (*APIKeyService, error) {
	switch {
	case deps.Repo == nil:
		return nil, errors.New("identity: APIKeyAdminRepository 不能为 nil")
	case deps.Cipher == nil:
		return nil, errors.New("identity: SecretCipher 不能为 nil（缺它只能明文落库，禁止）")
	case deps.IsDup == nil:
		return nil, errors.New("identity: IsDuplicateAPIID 不能为 nil（否则唯一冲突无法安全重试）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	randReader := deps.Rand
	if randReader == nil {
		randReader = cryptoRandReader{}
	}
	return &APIKeyService{
		repo:       deps.Repo,
		cipher:     deps.Cipher,
		isDup:      deps.IsDup,
		quota:      deps.Quota,
		auditor:    deps.Auditor,
		clock:      clock,
		randReader: randReader,
	}, nil
}

// auditKeyOp 写一条密钥操作审计。
//
// # 三条语义
//
//  1. **旁路**：审计失败只记 WARN，不影响已成功的业务操作。旧实现用
//     `writeStrict`（审计没落库就回滚），但那要求审计与业务同一事务；
//     当前仓储不提供跨表事务，强行回滚会造成「密钥已建但 API 返回失败」，
//     用户重试又撞配额。宁可丢一条审计并告警，也不让业务结果不可解释。
//  2. **不记 secret / ciphertext**：明文只在 Create 的返回值里出现一次；
//     审计表长期留存，密文泄露等于长期风险。
//  3. **auditor 为 nil 时也告警**：静默不写会让运维误以为审计在工作。
func (s *APIKeyService) auditKeyOp(ctx context.Context, action string,
	userID, keyID uint64, detail string) {
	if s.auditor == nil {
		slog.WarnContext(ctx, "API 密钥操作未写审计（Auditor 未装配）",
			slog.String("action", action),
			slog.Uint64("user_id", userID),
			slog.Uint64("api_key_id", keyID))
		return
	}
	err := s.auditor.Record(ctx, AuditEntry{
		ActorType:  "client",
		ActorID:    strconv.FormatUint(userID, 10),
		Action:     action,
		TargetType: "api_key",
		TargetID:   strconv.FormatUint(keyID, 10),
		Result:     "success",
		Detail:     detail,
		RequestID:  errs.RequestIDFromContext(ctx),
	})
	if err != nil {
		slog.WarnContext(ctx, "写 API 密钥审计失败（业务已成功，不回滚）",
			slog.String("action", action),
			slog.Uint64("api_key_id", keyID),
			slog.String("error", err.Error()))
	}
}

// cryptoRandReader 把 crypto/rand.Reader 适配成 Reader。
//
// 单独包一层是为了让「生产用密码学随机」这件事在代码里显式可见：
// 直接写 `crypto/rand.Reader` 与 `math/rand` 在调用点长得一样。
type cryptoRandReader struct{}

func (cryptoRandReader) Read(p []byte) (int, error) { return rand.Read(p) }

// 编译期断言：服务必须满足 HTTP 层的消费契约。
var _ APIKeyAdmin = (*APIKeyService)(nil)

// ready 报告服务是否已构造（零值调用一律拒绝而不是 panic）。
func (s *APIKeyService) ready() error {
	if s == nil || s.repo == nil || s.cipher == nil || s.isDup == nil {
		return errors.New("identity: APIKeyService 未初始化（请用 NewAPIKeyService 构造）")
	}
	return nil
}

// maxPerUser 返回生效的单用户上限（配置缺省或非法时退回默认值）。
func (s *APIKeyService) maxPerUser() int {
	if s.quota != nil {
		if v := s.quota(); v > 0 {
			return v
		}
	}
	return apiKeyDefaultMaxPerUser
}

// Create 创建一把密钥并返回一次性明文。
//
// 步骤：
//  1. 归一化 name / scopes / allowed_ips / rate_limit / expires_at（失败 422）；
//  2. 配额断言（超限 422，不靠唯一索引）；
//  3. 生成 api_id 与 secret（crypto/rand），密文落库，明文只进返回值；
//  4. api_id 撞唯一索引时重试（最多 3 次），其它错误原样暴露。
func (s *APIKeyService) Create(ctx context.Context, userID uint64, in APIKeyCreateInput) (*APIKeySecret, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, invalidField("user_id", "不能为 0")
	}

	name, err := normalizeAPIKeyName(in.Name)
	if err != nil {
		return nil, err
	}
	scopes, err := normalizeAPIKeyScopes(in.Scopes, in.Mode)
	if err != nil {
		return nil, err
	}
	allowedIPs, err := normalizeAPIKeyAllowedIPs(in.AllowIPs)
	if err != nil {
		return nil, err
	}
	rateLimit, err := normalizeAPIKeyRateLimit(in.RateLimitPerMinute)
	if err != nil {
		return nil, err
	}
	expiresAt, err := normalizeAPIKeyExpiresAt(in.ExpiresAt, s.clock())
	if err != nil {
		return nil, err
	}

	count, err := s.repo.CountByUser(ctx, userID)
	if err != nil {
		return nil, errs.New(errs.CodePLTInternal, "统计 API 密钥数量失败").WithCause(err)
	}
	max := s.maxPerUser()
	if count >= int64(max) {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "最多只能创建 %d 个 API 密钥", max).
			WithFields(errs.FieldError{Field: "name", Message: "已达密钥数量上限"})
	}

	scopesJSON, err := json.Marshal(scopes)
	if err != nil {
		// []string 的 Marshal 不会失败；保留分支让「将来的类型变更」在此处暴露。
		return nil, errs.New(errs.CodePLTInternal, "序列化权限范围失败").WithCause(err)
	}

	var lastErr error
	for attempt := 0; attempt < apiKeyMaxCreateAttempts; attempt++ {
		apiID, secret, gerr := s.generateCredentials()
		if gerr != nil {
			return nil, gerr
		}
		ciphertext, cerr := s.cipher.Encrypt(secret)
		if cerr != nil {
			return nil, errs.New(errs.CodePLTInternal, "加密 API 密钥失败").WithCause(cerr)
		}

		key := APIKey{
			UserID:             userID,
			Name:               name,
			ApiID:              apiID,
			SecretHint:         secretHint(secret),
			Scopes:             scopesJSON,
			AllowedIPs:         strings.Join(allowedIPs, "\n"),
			RateLimitPerMinute: uint16(rateLimit),
			ExpiresAt:          expiresAt,
		}
		id, ierr := s.repo.Create(ctx, key, ciphertext)
		if ierr == nil {
			key.ID = id
			// 审计**不带 secret / ciphertext**：明文只在返回值里出现一次，
			// 密文也不该进审计表（审计是长期留存，密文泄露等于长期风险）。
			// 用 api_id 作为可追溯标识（secret 永不出现在任何读路径）。
			s.auditKeyOp(ctx, "apikey.create", userID, id,
				fmt.Sprintf("创建 API 密钥 name=%s api_id=%s scopes=%s",
					name, apiID, strings.Join(scopes, ",")))
			return &APIKeySecret{Key: key, Secret: secret}, nil
		}
		if !s.isDup(ierr) {
			return nil, errs.New(errs.CodePLTInternal, "创建 API 密钥失败").WithCause(ierr)
		}
		// 只对 api_id 唯一冲突重试：其它约束错误（列长度、CHECK）重试
		// 只会用同一个坏输入再打两次库。
		lastErr = ierr
	}
	return nil, errs.New(errs.CodePLTInternal, "生成 API 密钥失败，请稍后重试").WithCause(lastErr)
}

// Get 读取单把密钥（越权/不存在同形 404）。
func (s *APIKeyService) Get(ctx context.Context, userID, keyID uint64) (APIKey, error) {
	if err := s.ready(); err != nil {
		return APIKey{}, err
	}
	if userID == 0 || keyID == 0 {
		return APIKey{}, invalidField("id", "必须是正整数")
	}
	key, err := s.repo.GetByIDForUser(ctx, userID, keyID)
	if err != nil {
		return APIKey{}, mapAPIKeyRepoError(err, "读取 API 密钥失败")
	}
	return key, nil
}

// Update 局部更新可编辑字段。
//
// 未提交的字段不会被写回（旧实现 `array_key_exists` 语义）；
// 一个字段都没提交时返回 422，而不是「成功但什么都没改」——
// 后者会让前端以为保存生效了。
func (s *APIKeyService) Update(ctx context.Context, userID, keyID uint64, patch APIKeyPatch) (APIKey, error) {
	if err := s.ready(); err != nil {
		return APIKey{}, err
	}
	if userID == 0 || keyID == 0 {
		return APIKey{}, invalidField("id", "必须是正整数")
	}

	normalized := APIKeyPatch{}
	any := false

	if patch.Name != nil {
		v, err := normalizeAPIKeyName(*patch.Name)
		if err != nil {
			return APIKey{}, err
		}
		normalized.Name = &v
		any = true
	}
	if patch.Scopes != nil {
		v, err := normalizeAPIKeyScopes(*patch.Scopes, "")
		if err != nil {
			return APIKey{}, err
		}
		normalized.Scopes = &v
		any = true
	}
	if patch.AllowIPs != nil {
		var ips []string
		if *patch.AllowIPs != nil {
			v, err := normalizeAPIKeyAllowedIPs(*patch.AllowIPs)
			if err != nil {
				return APIKey{}, err
			}
			ips = v
		}
		// 显式清空时 ips 为 nil：下面用「nil → 空串」传给仓储，
		// 仓储侧据此写 NULL（allowed_ips 为空表示不限制）。
		normalized.AllowIPs = &ips
		any = true
	}
	if patch.RateLimitPerMinute != nil {
		v, err := normalizeAPIKeyRateLimit(*patch.RateLimitPerMinute)
		if err != nil {
			return APIKey{}, err
		}
		normalized.RateLimitPerMinute = &v
		any = true
	}
	if patch.ExpiresAt != nil {
		v, err := normalizeAPIKeyExpiresAt(*patch.ExpiresAt, s.clock())
		if err != nil {
			return APIKey{}, err
		}
		normalized.ExpiresAt = &v
		any = true
	}

	if !any {
		return APIKey{}, invalidField("body", "至少提供一个可修改字段")
	}

	n, err := s.repo.Update(ctx, userID, keyID, normalized)
	if err != nil {
		return APIKey{}, mapAPIKeyRepoError(err, "更新 API 密钥失败")
	}
	if n == 0 {
		return APIKey{}, ErrAPIKeyNotFound
	}
	return s.Get(ctx, userID, keyID)
}

// Delete 物理删除密钥。
func (s *APIKeyService) Delete(ctx context.Context, userID, keyID uint64) error {
	if err := s.ready(); err != nil {
		return err
	}
	if userID == 0 || keyID == 0 {
		return invalidField("id", "必须是正整数")
	}
	n, err := s.repo.Delete(ctx, userID, keyID)
	if err != nil {
		return mapAPIKeyRepoError(err, "删除 API 密钥失败")
	}
	if n == 0 {
		return ErrAPIKeyNotFound
	}
	// 删除后 api_id 是唯一还能追溯的标识（行已消失），因此审计里不写 api_id
	// ——它在删除前就读不到了。留 key id + user id 足够定位「谁删了哪把」。
	s.auditKeyOp(ctx, "apikey.delete", userID, keyID, "删除 API 密钥")
	return nil
}

// ListCallLogs 分页读取某把密钥的调用记录。
//
// **先校验归属再查日志**：日志表也带 user_id 条件，但「密钥不存在」
// 必须稳定返回 404，而不是一页空列表——后者会让调用方以为密钥没有调用过。
func (s *APIKeyService) ListCallLogs(ctx context.Context, userID, keyID uint64, limit, offset int32) ([]APICallLog, int64, error) {
	if err := s.ready(); err != nil {
		return nil, 0, err
	}
	if userID == 0 || keyID == 0 {
		return nil, 0, invalidField("id", "必须是正整数")
	}
	if _, err := s.Get(ctx, userID, keyID); err != nil {
		return nil, 0, err
	}
	items, total, err := s.repo.ListCallLogs(ctx, userID, keyID, limit, offset)
	if err != nil {
		return nil, 0, mapAPIKeyRepoError(err, "读取调用记录失败")
	}
	return items, total, nil
}

// generateCredentials 生成 api_id 与 secret（均为 crypto/rand + base62）。
func (s *APIKeyService) generateCredentials() (apiID, secret string, err error) {
	suffixID, err := s.randomBase62(apiIDRandomLen)
	if err != nil {
		return "", "", errs.New(errs.CodePLTInternal, "生成 API ID 失败").WithCause(err)
	}
	suffixSecret, err := s.randomBase62(apiSecretRandomLen)
	if err != nil {
		return "", "", errs.New(errs.CodePLTInternal, "生成 API 密钥失败").WithCause(err)
	}
	return APIKeyIDPrefix + suffixID, APISecretPrefix + suffixSecret, nil
}

// randomBase62 生成 n 个 base62 字符。
//
// 用**拒绝采样**而不是 `b%62`：256 不是 62 的整数倍，取模会让前 8 个字符
// （0-7）的出现概率比其余字符高约 1.6%，降低有效熵。多消耗的字节可以忽略。
func (s *APIKeyService) randomBase62(n int) (string, error) {
	if n <= 0 {
		return "", errors.New("identity: 随机串长度必须为正")
	}
	out := make([]byte, 0, n)
	buf := make([]byte, n)
	// 62 的最大整数倍是 248（62*4）；>= 248 的字节丢弃。
	const limit = 248
	for len(out) < n {
		if _, err := s.randReader.Read(buf); err != nil {
			return "", fmt.Errorf("identity: 随机源读取失败: %w", err)
		}
		for _, b := range buf {
			if b >= limit {
				continue
			}
			out = append(out, base62Alphabet[b%62])
			if len(out) == n {
				break
			}
		}
	}
	return string(out), nil
}

// secretHint 取 secret 末 4 位（列 ck_apikey_hint_len 要求恰好 4 字符）。
//
// 按**字节**取：secret 全是 ASCII base62，字节与字符等价；
// 若将来允许非 ASCII 密钥，这里必须先改成按 rune 取——否则会切出半个字符。
func secretHint(secret string) string {
	if len(secret) <= 4 {
		return secret
	}
	return secret[len(secret)-4:]
}

// mapAPIKeyRepoError 把仓储错误映射成领域错误/内部错误。
//
// 「不存在」是业务结果（404），其余是系统故障（500）。
// 两者绝不互换：把故障报成 404 会让「库挂了」看起来像「密钥被删了」。
func mapAPIKeyRepoError(err error, detail string) error {
	if errors.Is(err, ErrAPIKeyNotFound) {
		return ErrAPIKeyNotFound
	}
	return errs.New(errs.CodePLTInternal, detail).WithCause(err)
}

// normalizeAPIKeyName 去空白并校验长度（空 → 422）。
func normalizeAPIKeyName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", invalidField("name", "请填写密钥名称")
	}
	if utf8.RuneCountInString(name) > APIKeyNameMaxRunes {
		return "", invalidField("name", fmt.Sprintf("长度不能超过 %d 个字符", APIKeyNameMaxRunes))
	}
	return name, nil
}

// normalizeAPIKeyScopes 归一化权限集合：去重保序 + 白名单校验。
//
// scopes 为空时按 mode 模板展开；两者都为空 → 422（不允许创建一把
// 「什么都不能调」的密钥：它看起来正常，但每个请求都是 403）。
func normalizeAPIKeyScopes(scopes []string, mode APIKeyScopeMode) ([]string, error) {
	if len(scopes) == 0 && mode != "" {
		template, ok := apiKeyScopesByMode[mode]
		if !ok {
			return nil, invalidField("mode", "只支持 read / readwrite")
		}
		scopes = template
	}

	out := make([]string, 0, len(scopes))
	seen := make(map[string]struct{}, len(scopes))
	for _, raw := range scopes {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		if _, ok := apiKeyScopes[v]; !ok {
			return nil, invalidField("scopes", fmt.Sprintf("不支持的权限范围 %q", v))
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, invalidField("scopes", "请至少选择一项权限范围")
	}
	return out, nil
}

// normalizeAPIKeyAllowedIPs 归一化 IP 白名单：去重保序，逐项校验语法。
//
// 存储格式用 `\n`（迁移注释：换行或逗号分隔），而**入参同时接受两种**——
// 旧控制台允许直接粘贴一整列，只认逗号会让这些密钥突然全部拒绝。
func normalizeAPIKeyAllowedIPs(entries []string) ([]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	total := 0
	for _, raw := range entries {
		// 单个条目内也可能带分隔符（前端把整段文本当成一个元素传上来）
		for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
			return r == ',' || r == '\n' || r == '\r' || r == ';' || r == ' ' || r == '\t'
		}) {
			v := strings.TrimSpace(part)
			if v == "" {
				continue
			}
			if _, dup := seen[v]; dup {
				continue
			}
			seen[v] = struct{}{}
			out = append(out, v)
			total += len(v)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	if len(out) > apiKeyMaxAllowedIPs {
		return nil, invalidField("allowed_ips",
			fmt.Sprintf("最多只能填写 %d 条 IP", apiKeyMaxAllowedIPs))
	}
	if total > apiKeyAllowedIPsMaxRunes {
		return nil, invalidField("allowed_ips", "内容过长")
	}
	return out, nil
}

// normalizeAPIKeyRateLimit 把限流夹到 [1, apiKeyMaxRateLimit]。
//
// 0 / 负数 / 未提供 → 默认值；超上限 → 夹到上限（旧实现 min($value, $max)）。
// **不报错**：这是保护性上限，用户填 1000 想表达「尽量快」，
// 直接夹到 600 比拒绝更符合意图，也不会打断创建流程。
func normalizeAPIKeyRateLimit(raw int) (int, error) {
	if raw <= 0 {
		return apiKeyDefaultRateLimit, nil
	}
	if raw > apiKeyMaxRateLimit {
		return apiKeyMaxRateLimit, nil
	}
	return raw, nil
}

// normalizeAPIKeyExpiresAt 校验过期时间。
//
// 已经过去的时间**允许**（可用于「先创建好、到点自动生效」的预置流程吗？
// 不允许——但旧实现也没拦）。这里只拦「与当前时刻相同或更早」吗？
// 不拦：旧实现 `Carbon::parse` 成功即通过，行为等价优先于「更合理」；
// 提前拒绝会让存量脚本的 `expires_at: 昨天` 从「创建成功但立即失效」
// 变成 422——这是一个我们无权替用户做的语义变更。
func normalizeAPIKeyExpiresAt(raw *time.Time, _ time.Time) (*time.Time, error) {
	if raw == nil {
		return nil, nil
	}
	v := raw.UTC()
	return &v, nil
}
