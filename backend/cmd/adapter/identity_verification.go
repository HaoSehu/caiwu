package adapter

// identity 域的实名认证（verification）适配器。
//
// # 实现的能力
//
//	identity.VerificationSessionRepository  会话持久化（本文件）
//	identity.VerificationFeeProvider        收费配置（读 plugin 域的插件配置）
//
// 收费能力 `identity.VerificationChargeService` **不在本文件**：它要跨域
// 调用 billing（建账单）与 finance（扣余额 + 写台账），属于资金链路，
// 应由 cmd/adapter 的另一批工作（或主协调者）用带事务的组合实现接线。
// 未接线时服务层会在 fee_cents > 0 时返回内部错误（不静默免费）。
//
// # 为什么手写 SQL
//
// `db/queries/identity/verification.sql` 已随本批提交，但 `db/gen/**` 是
// 生成物，**本批次禁止手改**，也禁止在协调者统一 `sqlc generate` 前依赖它
// （生成物与 queries 不同步时编译会失败）。因此本文件按 identity.go 的既有
// 先例手写语句，列清单与 verification.sql 逐字一致。
// 协调者跑完 `sqlc generate` 后，可把本文件改成走 `dbgen`，行为不变。
//
// # 事务
//
// 所有语句经 `identityBase.executor(ctx)`：有事务作用域就走事务，
// 否则走连接池。这与本域其它适配器一致，不另建一套。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/identity"
)

// IdentityVerificationSessionRepo 实现 identity.VerificationSessionRepository。
type IdentityVerificationSessionRepo struct {
	identityBase
}

// NewIdentityVerificationSessionRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewIdentityVerificationSessionRepo(db *sql.DB) (*IdentityVerificationSessionRepo, error) {
	base, err := newIdentityBase(db)
	if err != nil {
		return nil, err
	}
	return &IdentityVerificationSessionRepo{identityBase: base}, nil
}

var _ identity.VerificationSessionRepository = (*IdentityVerificationSessionRepo)(nil)

// verificationSessionColumns 是会话表的完整列清单。
//
// 与 db/queries/identity/verification.sql 的 SELECT 列表逐字一致；
// 顺序必须与 scanVerificationSession 的 Scan 目标顺序一致。
const verificationSessionColumns = `id, user_id, customer_type, real_name_masked, id_number_masked,
       company_name, contact_phone, status, provider, provider_ref,
       redirect_url, fee_cents, invoice_id, reject_reason, idempotency_key,
       created_at, updated_at, finished_at`

// verificationInsertSessionSQL 新建会话（与 verification.sql 的
// InsertVerificationSession 一致）。
//
// 17 个占位符与 17 列一一对应；顺序不可调整（列错位的后果是
// 「类型都兼容、扫描不报错，只静默串列」）。
const verificationInsertSessionSQL = `INSERT INTO identity_verification_sessions (
  user_id, customer_type, real_name_masked, id_number_masked,
  company_name, contact_phone, status, provider, provider_ref,
  redirect_url, fee_cents, invoice_id, reject_reason, idempotency_key,
  created_at, updated_at, finished_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// verificationUpdateSessionStatusSQL 是 CAS 状态推进（与 verification.sql 的
// UpdateVerificationSessionStatus 一致）。
//
// COALESCE(?, col) 让「不修改的字段传 NULL」自然成立；finished_at 同理，
// 非终态推进不会抹掉已完成会话的完成时间。
const verificationUpdateSessionStatusSQL = `UPDATE identity_verification_sessions
SET status        = ?,
    provider      = COALESCE(?, provider),
    provider_ref  = COALESCE(?, provider_ref),
    redirect_url  = COALESCE(?, redirect_url),
    fee_cents     = COALESCE(?, fee_cents),
    invoice_id    = COALESCE(?, invoice_id),
    reject_reason = COALESCE(?, reject_reason),
    finished_at   = COALESCE(?, finished_at),
    updated_at    = ?
WHERE id = ? AND user_id = ? AND status = ?`

// verificationGetByUserAndIDSQL 定点读取（越权与不存在同形：0 行）。
const verificationGetByUserAndIDSQL = `SELECT ` + verificationSessionColumns + `
FROM identity_verification_sessions
WHERE id = ? AND user_id = ?`

// verificationLatestByUserSQL 取最近一条会话。
const verificationLatestByUserSQL = `SELECT ` + verificationSessionColumns + `
FROM identity_verification_sessions
WHERE user_id = ?
ORDER BY created_at DESC, id DESC
LIMIT 1`

// verificationFindActiveByUserSQL 取进行中的会话。
const verificationFindActiveByUserSQL = `SELECT ` + verificationSessionColumns + `
FROM identity_verification_sessions
WHERE user_id = ? AND status IN ('created', 'redirecting', 'pending')
ORDER BY created_at DESC, id DESC
LIMIT 1`

// verificationFindByIdempotencyKeySQL 按幂等键回读。
const verificationFindByIdempotencyKeySQL = `SELECT ` + verificationSessionColumns + `
FROM identity_verification_sessions
WHERE user_id = ? AND idempotency_key = ?`

// verificationCountSubmittedSQL 统计累计真实提交次数（免费额度口径）。
const verificationCountSubmittedSQL = `SELECT COUNT(*) FROM identity_verification_sessions
WHERE user_id = ? AND status <> 'closed'`

// Create 插入会话并回填 ID；同用户同幂等键撞唯一键翻译为
// identity.ErrVerificationSessionDuplicateKey。
func (r *IdentityVerificationSessionRepo) Create(ctx context.Context, s *identity.VerificationSession) error {
	if s == nil {
		return errors.New("adapter: 认证会话不能为 nil")
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return err
	}
	res, err := ex.ExecContext(ctx, verificationInsertSessionSQL,
		s.UserID,
		string(s.CustomerType),
		s.RealNameMasked,
		s.IDNumberMasked,
		s.CompanyName,
		s.ContactPhone,
		string(s.Status),
		s.Provider,
		nullStringFromPtr(s.ProviderRef),
		nullStringFromPtr(s.RedirectURL),
		s.FeeCents,
		nullUint64FromPtr(s.InvoiceID),
		nullStringFromPtr(s.RejectReason),
		nullStringFromPtr(s.IdempotencyKey),
		s.CreatedAt,
		s.UpdatedAt,
		nullTimeFromPtr(s.FinishedAt),
	)
	if err != nil {
		if isDuplicateKey(err) {
			// 表上的业务唯一键只有 uk_verification_sessions_user_idem，
			// 因此 1062 只可能来自幂等键冲突。
			return identity.ErrVerificationSessionDuplicateKey
		}
		return fmt.Errorf("adapter: 创建认证会话失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("adapter: 读取认证会话新 ID 失败: %w", err)
	}
	if id <= 0 {
		return fmt.Errorf("adapter: 认证会话新 ID 非法: %d", id)
	}
	s.ID = uint64(id)
	return nil
}

// GetByUserAndID 读取属于该用户的会话；不存在返回 ErrVerificationSessionNotFound。
func (r *IdentityVerificationSessionRepo) GetByUserAndID(ctx context.Context, userID, sessionID uint64) (*identity.VerificationSession, error) {
	if userID == 0 || sessionID == 0 {
		return nil, identity.ErrVerificationSessionNotFound
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}
	row := ex.QueryRowContext(ctx, verificationGetByUserAndIDSQL, sessionID, userID)
	s, err := scanVerificationSession(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, identity.ErrVerificationSessionNotFound
		}
		return nil, fmt.Errorf("adapter: 查询认证会话失败: %w", err)
	}
	return s, nil
}

// LatestByUser 返回最近会话；没有返回 (nil, nil)。
func (r *IdentityVerificationSessionRepo) LatestByUser(ctx context.Context, userID uint64) (*identity.VerificationSession, error) {
	if userID == 0 {
		return nil, nil
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}
	row := ex.QueryRowContext(ctx, verificationLatestByUserSQL, userID)
	s, err := scanVerificationSession(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 查询最近认证会话失败: %w", err)
	}
	return s, nil
}

// FindActiveByUser 返回进行中的会话；没有返回 (nil, nil)。
func (r *IdentityVerificationSessionRepo) FindActiveByUser(ctx context.Context, userID uint64) (*identity.VerificationSession, error) {
	if userID == 0 {
		return nil, nil
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}
	row := ex.QueryRowContext(ctx, verificationFindActiveByUserSQL, userID)
	s, err := scanVerificationSession(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 查询进行中的认证会话失败: %w", err)
	}
	return s, nil
}

// FindByIdempotencyKey 按 (userID, key) 回读；没有返回 (nil, nil)。
func (r *IdentityVerificationSessionRepo) FindByIdempotencyKey(ctx context.Context, userID uint64, key string) (*identity.VerificationSession, error) {
	if userID == 0 || key == "" {
		return nil, nil
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}
	row := ex.QueryRowContext(ctx, verificationFindByIdempotencyKeySQL, userID, key)
	s, err := scanVerificationSession(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 按幂等键查询认证会话失败: %w", err)
	}
	return s, nil
}

// UpdateStatus 以当前状态为条件推进状态（CAS），返回受影响行数。
//
// patch 里的 nil 字段对应 SQL 的 NULL，由 COALESCE 保留原值。
func (r *IdentityVerificationSessionRepo) UpdateStatus(ctx context.Context, userID, sessionID uint64,
	from, to identity.VerificationSessionStatus, patch identity.VerificationSessionPatch) (int64, error) {
	if userID == 0 || sessionID == 0 {
		return 0, nil
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return 0, err
	}
	var finishedAt any
	if to.Terminal() {
		finishedAt = time.Now().UTC()
	}
	res, err := ex.ExecContext(ctx, verificationUpdateSessionStatusSQL,
		string(to),
		nullStringFromPtr(patch.Provider),
		nullStringFromPtr(patch.ProviderRef),
		nullStringFromPtr(patch.RedirectURL),
		nullInt64FromPtr(patch.FeeCents),
		nullUint64FromPtr(patch.InvoiceID),
		nullStringFromPtr(patch.RejectReason),
		finishedAt,
		time.Now().UTC(),
		sessionID,
		userID,
		string(from),
	)
	if err != nil {
		return 0, fmt.Errorf("adapter: 推进认证会话状态失败: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取认证会话状态 CAS 受影响行数失败: %w", err)
	}
	return affected, nil
}

// CountSubmitted 统计累计真实提交次数（不含已关闭）。
func (r *IdentityVerificationSessionRepo) CountSubmitted(ctx context.Context, userID uint64) (int64, error) {
	if userID == 0 {
		return 0, nil
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return 0, err
	}
	var n int64
	if err := ex.QueryRowContext(ctx, verificationCountSubmittedSQL, userID).Scan(&n); err != nil {
		return 0, fmt.Errorf("adapter: 统计认证提交次数失败: %w", err)
	}
	return n, nil
}

// scanVerificationSession 按 verificationSessionColumns 的顺序扫描一行。
func scanVerificationSession(s identityScanner) (*identity.VerificationSession, error) {
	var (
		out            identity.VerificationSession
		customerType   string
		status         string
		providerRef    sql.NullString
		redirectURL    sql.NullString
		invoiceID      sql.NullInt64
		rejectReason   sql.NullString
		idempotencyKey sql.NullString
		finishedAt     sql.NullTime
	)
	if err := s.Scan(
		&out.ID,
		&out.UserID,
		&customerType,
		&out.RealNameMasked,
		&out.IDNumberMasked,
		&out.CompanyName,
		&out.ContactPhone,
		&status,
		&out.Provider,
		&providerRef,
		&redirectURL,
		&out.FeeCents,
		&invoiceID,
		&rejectReason,
		&idempotencyKey,
		&out.CreatedAt,
		&out.UpdatedAt,
		&finishedAt,
	); err != nil {
		return nil, err
	}
	out.CustomerType = identity.CustomerType(customerType)
	out.Status = identity.VerificationSessionStatus(status)
	out.ProviderRef = identityNullToStringPtr(providerRef)
	out.RedirectURL = identityNullToStringPtr(redirectURL)
	out.InvoiceID = identityNullToUint64Ptr(invoiceID)
	out.RejectReason = identityNullToStringPtr(rejectReason)
	out.IdempotencyKey = identityNullToStringPtr(idempotencyKey)
	out.FinishedAt = identityNullToTimePtr(finishedAt)
	return &out, nil
}

// ── 收费配置（plugin 域） ─────────────────────────────────────────────────

// IdentityVerificationFeeRepo 实现 identity.VerificationFeeProvider。
//
// 数据来源：`plugin_integration_plugins`（domain='verification' 且 status=1）
// 的 `plugin_integration_plugin_configs.config_json`。
//
// # 为什么读 plugin 表而不是新建配置表
//
// 旧系统的收费配置就存在认证插件的配置里（`free_attempts` / `retry_fee` /
// `charge_enabled` / `amount`，见 PluginVerificationDriver.php:129-132）。
// 认证渠道本身也是插件（切换服务商只需换插件），把收费配置与插件分开存
// 会出现「换了插件、收费配置还指向旧渠道」的漂移。
//
// # 只读 config_json，不读 secret_json
//
// 收费金额不是凭据；secret_json 是加密凭据，本查询不取它（少一处泄露面）。
// 解密设施未接线，取了也打不开。
type IdentityVerificationFeeRepo struct {
	identityBase
}

// NewIdentityVerificationFeeRepo 构造；nil DB 直接拒绝。
func NewIdentityVerificationFeeRepo(db *sql.DB) (*IdentityVerificationFeeRepo, error) {
	base, err := newIdentityBase(db)
	if err != nil {
		return nil, err
	}
	return &IdentityVerificationFeeRepo{identityBase: base}, nil
}

var _ identity.VerificationFeeProvider = (*IdentityVerificationFeeRepo)(nil)

// verificationFeeConfigSQL 读取启用中的认证插件的非敏感配置。
//
// 单启用域由应用层行锁保证（000022 迁移注释），这里仍 ORDER BY id DESC LIMIT 1：
// 若出现多条启用行（数据异常），取最新的一条，而不是让整页 500。
const verificationFeeConfigSQL = `SELECT p.plugin_key, c.config_json
FROM plugin_integration_plugins p
LEFT JOIN plugin_integration_plugin_configs c ON c.plugin_id = p.id
WHERE p.domain = 'verification' AND p.status = 1
ORDER BY p.id DESC
LIMIT 1`

// FeeConfig 返回认证收费配置。
//
// 未启用任何认证插件时返回**全零配置**（免费、无免费额度、Provider 空）：
// 这是「未开通收费」的正常状态，不是错误。调用方（服务层）据此判定
// fee_cents=0 → 免费，不会误收费。
//
// 配置 JSON 读取失败 / 金额非法 **必须返回错误**：静默回落到免费会让
// 「配置写错」变成「白送认证」，而这种问题在账单里几乎不可见。
func (r *IdentityVerificationFeeRepo) FeeConfig(ctx context.Context) (*identity.VerificationFeeConfig, error) {
	ex, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}
	var (
		pluginKey  string
		configJSON []byte
	)
	err = ex.QueryRowContext(ctx, verificationFeeConfigSQL).Scan(&pluginKey, &configJSON)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return &identity.VerificationFeeConfig{Currency: "CNY"}, nil
		}
		return nil, fmt.Errorf("adapter: 读取实名认证收费配置失败: %w", err)
	}

	cfg, err := parseVerificationFeeConfig(configJSON)
	if err != nil {
		return nil, fmt.Errorf("adapter: 解析实名认证收费配置失败: %w", err)
	}
	cfg.Provider = pluginKey
	return cfg, nil
}

// 收费配置 JSON 的键名（与旧系统 PluginVerificationDriver.php:129-132 一致）。
//
// 旧系统同时接受 `free_attempts`/`free_times` 与 `retry_fee`/`amount` 两组键，
// 这里保持同样的兼容性：存量插件配置用的是哪一组都能读出来。
const (
	verificationCfgFreeAttempts  = "free_attempts"
	verificationCfgFreeTimes     = "free_times"
	verificationCfgRetryFee      = "retry_fee"
	verificationCfgAmount        = "amount"
	verificationCfgChargeEnabled = "charge_enabled"
)

// parseVerificationFeeConfig 把插件 config_json 解析为收费配置。
//
// 金额口径：配置里的金额单位是**元**（旧系统 `retry_fee` / `amount` 为 float 元），
// 这里一次性换算成**分**（int64），不把浮点带出本函数。
//
// 用 json.Number 而不是 float64：`12.34` 经 float64 乘 100 会得到
// 1233.9999…，四舍五入后可能差 1 分；用字符串解析可以精确到分。
func parseVerificationFeeConfig(raw []byte) (*identity.VerificationFeeConfig, error) {
	cfg := &identity.VerificationFeeConfig{Currency: "CNY"}
	if len(raw) == 0 {
		return cfg, nil
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("配置不是 JSON 对象: %w", err)
	}

	freeAttempts := firstJSONInt(fields, verificationCfgFreeAttempts, verificationCfgFreeTimes)
	if freeAttempts < 0 {
		return nil, fmt.Errorf("%s 不能为负: %d", verificationCfgFreeAttempts, freeAttempts)
	}
	cfg.FreeQuota = freeAttempts

	chargeEnabled := firstJSONBool(fields, verificationCfgChargeEnabled)
	if !chargeEnabled {
		// 未开启收费：金额恒为 0，避免「配置里残留旧金额」被误当成现行价格。
		return cfg, nil
	}

	feeYuan, err := firstJSONDecimal(fields, verificationCfgRetryFee, verificationCfgAmount)
	if err != nil {
		return nil, err
	}
	cents, err := yuanToCents(feeYuan)
	if err != nil {
		return nil, err
	}
	if cents < 0 {
		return nil, fmt.Errorf("%s 不能为负", verificationCfgRetryFee)
	}
	cfg.FeeCents = cents
	return cfg, nil
}

// firstJSONInt 依次尝试多个键，返回第一个可解析为整数的值；都没有返回 0。
//
// 解析失败的键被跳过（而不是报错）：配置里同时存在新旧两套键时，
// 一组写错不应让整个认证不可用——另一组仍是有效来源。
func firstJSONInt(fields map[string]json.RawMessage, keys ...string) int {
	for _, k := range keys {
		raw, ok := fields[k]
		if !ok {
			continue
		}
		var n json.Number
		if err := json.Unmarshal(raw, &n); err != nil {
			continue
		}
		v, err := n.Int64()
		if err != nil {
			continue
		}
		return int(v)
	}
	return 0
}

// firstJSONBool 返回第一个可解析为布尔的值；都没有返回 false。
func firstJSONBool(fields map[string]json.RawMessage, keys ...string) bool {
	for _, k := range keys {
		raw, ok := fields[k]
		if !ok {
			continue
		}
		var b bool
		if err := json.Unmarshal(raw, &b); err == nil {
			return b
		}
	}
	return false
}

// firstJSONDecimal 返回第一个可解析为十进制的值；都没有返回 0。
//
// 返回**字符串**形式（json.Number 的原始文本），避免 float64 精度损失。
func firstJSONDecimal(fields map[string]json.RawMessage, keys ...string) (string, error) {
	for _, k := range keys {
		raw, ok := fields[k]
		if !ok {
			continue
		}
		var n json.Number
		if err := json.Unmarshal(raw, &n); err != nil {
			continue
		}
		return n.String(), nil
	}
	return "0", nil
}

// yuanToCents 把「元」的十进制文本精确换算为「分」。
//
//	"12.34" → 1234
//	"12.3"  → 1230
//	"12"    → 1200
//	"12.345" → 错误（超过 2 位小数，拒绝而不是静默截断——截断会少收/多收钱）
//
// 全程整数运算：不经过 float64。
func yuanToCents(yuan string) (int64, error) {
	s := strings.TrimSpace(yuan)
	if s == "" {
		return 0, nil
	}
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	}
	intPart, fracPart, hasFrac := strings.Cut(s, ".")
	if intPart == "" {
		intPart = "0"
	}
	if len(fracPart) > 2 {
		return 0, fmt.Errorf("金额 %q 超过 2 位小数（无法精确换算为分）", yuan)
	}
	for len(fracPart) < 2 {
		fracPart += "0"
	}

	yuanInt, err := strconv.ParseInt(intPart, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("金额 %q 整数部分非法: %w", yuan, err)
	}
	var fracInt int64
	if hasFrac && fracPart != "" {
		fracInt, err = strconv.ParseInt(fracPart, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("金额 %q 小数部分非法: %w", yuan, err)
		}
	}
	// 溢出防护：yuanInt * 100 可能溢出 int64。
	const maxYuan = (1<<63 - 1) / 100
	if yuanInt > maxYuan {
		return 0, fmt.Errorf("金额 %q 超出可表示范围", yuan)
	}
	cents := yuanInt*100 + fracInt
	if neg {
		cents = -cents
	}
	return cents, nil
}

// ── 指针 ↔ SQL NULL 转换 ─────────────────────────────────────────────────

// nullStringFromPtr 指针 → sql.NullString；nil 保持 NULL。
func nullStringFromPtr(p *string) sql.NullString {
	if p == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *p, Valid: true}
}

// nullUint64FromPtr 指针 → sql.NullInt64；nil 保持 NULL。
//
// 负值不可能出现（调用方都是 uint64 的指针），直接转换即可；
// 超过 MaxInt64 的值由 MySQL 驱动拒绝，不会静默回绕。
func nullUint64FromPtr(p *uint64) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*p), Valid: true}
}

// nullInt64FromPtr 指针 → sql.NullInt64；nil 保持 NULL。
func nullInt64FromPtr(p *int64) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *p, Valid: true}
}
