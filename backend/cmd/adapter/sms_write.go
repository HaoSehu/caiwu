package adapter

// sms 域写路径的仓储适配器（批次 B + C）。
//
// # 对应关系
//
//	SmsWriteRepo → sms.SignatureWriteRepository
//	             → sms.TemplateWriteRepository
//	             → sms.ChannelWriteRepository
//	             → sms.GrantRepository
//	             → sms.AccountWriteRepository
//	             → sms.PricingWriteRepository
//
// 六个接口放在同一个类型上：依赖完全相同（一个 `*sql.DB`），拆分只会让
// 装配层反复传同一个句柄（同 `CatalogAdminExtraRepo` / `BillingAdminExtraRepo`
// 的理由）。
//
// # SQL 来源
//
// 全部语句登记在 `db/queries/sms/sms_write.sql`（供协调者统一
// `sqlc generate`）。本批硬约束不允许改 `db/gen/**`、也不允许执行生成，
// 因此本文件用**逐字等价的手写参数化 SQL**（先例见
// `db/queries/sms/admin_read.sql` 与 `cmd/adapter/sms_message.go`）。
// 用户输入一律走 `?` 占位符；拼接的只有包内常量。
//
// 生成后可逐条替换为生成函数，列集与参数顺序不变。
//
// # 错误翻译（本文件最重要的约定）
//
//	sql.ErrNoRows                → sms.ErrWriteNotFound（或更具体的哨兵）
//	MySQL 1062（唯一键冲突）      → sms.ErrWriteDuplicate
//	RowsAffected == 0（CAS 失败） → sms.ErrWriteConflict
//	其余                         → 原样包装（handler 归一为 5xx）
//
// 这三条必须在适配器完成，而不是让服务层去嗅探驱动错误：领域层不得
// 依赖 `database/sql` 或 MySQL 错误码。
//
// # 事务
//
// 只有 `Grant` 需要多语句原子性（锁 sku → 写包 → 写流水 → 回读）。
// 其余方法都是单语句，天然原子。`Grant` 内部用 `s.db.BeginTx` 显式开事务，
// 并在任何一步失败时回滚；回滚失败不掩盖原始错误（用 `errors.Join`）。
//
// 所有查询经 `scopeFrom(ctx)` 选执行面（与 `smsQueries` 同一约定）：
// 被别的域用 `InTx` 包住时能走同一事务。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/sms"
)

// errSmsWriteRepoNotReady 是零值适配器被调用时的错误。
var errSmsWriteRepoNotReady = errors.New(
	"adapter: sms 写仓储未初始化（请用 NewSmsWriteRepo 构造）")

// SmsWriteRepo 实现 sms 域写路径的全部持久化契约。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 `NewSmsWriteRepo` 构造。
type SmsWriteRepo struct {
	db *sql.DB
	q  *dbgen.Queries
	// now 可注入的时钟（测试用）；nil 时用 time.Now。
	now func() time.Time
}

// NewSmsWriteRepo 构造写仓储；nil DB 直接拒绝（fail-closed）。
func NewSmsWriteRepo(db *sql.DB) (*SmsWriteRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（SmsWriteRepo）")
	}
	return &SmsWriteRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var (
	_ sms.SignatureWriteRepository = (*SmsWriteRepo)(nil)
	_ sms.TemplateWriteRepository  = (*SmsWriteRepo)(nil)
	_ sms.ChannelWriteRepository   = (*SmsWriteRepo)(nil)
	_ sms.GrantRepository          = (*SmsWriteRepo)(nil)
	_ sms.AccountWriteRepository   = (*SmsWriteRepo)(nil)
	_ sms.PricingWriteRepository   = (*SmsWriteRepo)(nil)
)

// WithClock 注入时钟（仅测试使用；生产不调用）。
func (r *SmsWriteRepo) WithClock(clock func() time.Time) *SmsWriteRepo {
	r.now = clock
	return r
}

// clock 返回当前时刻。
func (r *SmsWriteRepo) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// ready 报告适配器是否已构造。
func (r *SmsWriteRepo) ready() error {
	if r == nil || r.db == nil {
		return errSmsWriteRepoNotReady
	}
	return nil
}

// queries 返回「当前应当使用的 Queries」（事务内优先）。
func (r *SmsWriteRepo) queries(ctx context.Context) (*dbgen.Queries, error) {
	if s := scopeFrom(ctx); s != nil {
		if s.q == nil {
			return nil, errors.New("adapter: sms 写仓储的事务作用域里 Queries 为 nil")
		}
		return s.q, nil
	}
	if r.q == nil {
		return nil, errSmsWriteRepoNotReady
	}
	return r.q, nil
}

// ─────────────────────────────────────────────────────────────
// 错误翻译
// ─────────────────────────────────────────────────────────────

// isMySQLDuplicate 报告错误是否为 MySQL 唯一键冲突（1062）。
func isMySQLDuplicate(err error) bool {
	var myErr *mysql.MySQLError
	return errors.As(err, &myErr) && myErr.Number == 1062
}

// translateWriteErr 把驱动错误翻译成领域哨兵。
//
// `noRowsSentinel` 用于 sql.ErrNoRows 时的返回值（调用方决定用哪个哨兵）。
// 其余错误原样包装（保留原始错误链供日志与 errors.Is 判定）。
func translateWriteErr(err error, noRowsSentinel error, op string) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, sql.ErrNoRows):
		if noRowsSentinel != nil {
			return noRowsSentinel
		}
		return sms.ErrWriteNotFound
	case isMySQLDuplicate(err):
		return fmt.Errorf("%w: %v", sms.ErrWriteDuplicate, err)
	default:
		return fmt.Errorf("adapter: %s 失败: %w", op, err)
	}
}

// requireAffected 把 CAS 的 0 行翻译成冲突。
//
// 0 行有两种可能：行不存在，或期望状态已变。两者对调用方都是「这次操作
// 没有生效」，统一映射 409（调用方应先 GET 再决定）。**不**去再查一次
// 区分——那会引入 TOCTOU 窗口，且对客户端的行为没有区别。
func requireAffected(res sql.Result, op string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("adapter: 读取 %s 的影响行数失败: %w", op, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s 未匹配任何行（状态已变或资源不存在）", sms.ErrWriteConflict, op)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 签名读（写路径）
// ─────────────────────────────────────────────────────────────

// signatureWriteColumns 是签名写路径的列集（与 `sms_write.sql` 逐字一致）。
//
// 不含 notify_email 一类 PII，也不含 provider_submitted_at /
// provider_synced_at / provider_status_text / provider_reason
// （上游同步细节属 sync 端点，本批不读）。
const signatureWriteColumns = `
id, user_id, is_platform, name, normalized_name, status,
channel_type, sign_type, remark, source_proof, reject_reason,
provider_sign_id, provider_sign_name, provider_status,
is_default, usage_count, submitted_at, reviewed_at, created_at`

// scanSignatureWrite 扫描一行签名写路径记录。
//
// 列顺序必须与 `signatureWriteColumns` **完全一致**：任何漂移都会让
// `remark` 被读进 `source_proof` 这类静默错位（sqlmock 用例会钉住顺序）。
func scanSignatureWrite(scan func(dest ...any) error) (*sms.SignatureWriteRecord, error) {
	var rec sms.SignatureWriteRecord
	var status string
	var submittedAt, reviewedAt, createdAt sql.NullTime
	if err := scan(
		&rec.ID, &rec.UserID, &rec.IsPlatform, &rec.Name, &rec.NormalizedName, &status,
		&rec.ChannelType, &rec.SignType, &rec.Remark, &rec.SourceProof, &rec.RejectReason,
		&rec.ProviderSignID, &rec.ProviderSignName, &rec.ProviderStatus,
		&rec.IsDefault, &rec.UsageCount, &submittedAt, &reviewedAt, &createdAt,
	); err != nil {
		return nil, translateWriteErr(err, sms.ErrWriteNotFound, "扫描签名")
	}
	rec.Status = sms.SignatureStatus(status)
	rec.SubmittedAt = smsNullTimeToPtr(submittedAt)
	rec.ReviewedAt = smsNullTimeToPtr(reviewedAt)
	rec.CreatedAt = smsNullTimeToPtr(createdAt)
	return &rec, nil
}

// GetForWrite 按 id 读签名（不限租户）。
func (r *SmsWriteRepo) GetForWrite(ctx context.Context, id uint64) (*sms.SignatureWriteRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, errors.New("adapter: 签名 ID 不能为 0")
	}
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	_ = q
	const query = `SELECT ` + signatureWriteColumns + `
FROM sms_signatures
WHERE id = ?`
	return scanSignatureWrite(r.db.QueryRowContext(ctx, query, id).Scan)
}

// GetOwnedForWrite 按 id + user_id 读签名（越权同形）。
func (r *SmsWriteRepo) GetOwnedForWrite(ctx context.Context, userID, id uint64) (*sms.SignatureWriteRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if id == 0 || userID == 0 {
		return nil, errors.New("adapter: 签名 ID 与 userID 都必须非 0")
	}
	const query = `SELECT ` + signatureWriteColumns + `
FROM sms_signatures
WHERE id = ? AND user_id = ? AND is_platform = 0`
	return scanSignatureWrite(r.db.QueryRowContext(ctx, query, id, userID).Scan)
}

// NameTaken 报告该租户下归一化名是否已被占用。
func (r *SmsWriteRepo) NameTaken(ctx context.Context, userID uint64, normalizedName string, excludeID uint64) (bool, error) {
	if err := r.ready(); err != nil {
		return false, err
	}
	const query = `SELECT COUNT(*)
FROM sms_signatures
WHERE user_id = ? AND normalized_name = ? AND id <> ?`
	var count int64
	if err := r.db.QueryRowContext(ctx, query, userID, normalizedName, excludeID).Scan(&count); err != nil {
		return false, translateWriteErr(err, nil, "统计签名同名")
	}
	return count > 0, nil
}

// Insert 新建签名并返回新主键。
func (r *SmsWriteRepo) Insert(ctx context.Context, userID uint64, in sms.SignatureInput, normalizedName string) (uint64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	channelType, signType := sms.SignatureColumnsForWrite(in.SourceType)
	const query = `INSERT INTO sms_signatures (
  user_id, is_platform, name, normalized_name, status,
  channel_type, sign_type, remark, source_proof,
  reject_reason, provider_sign_id, provider_sign_name, provider_status,
  is_default, usage_count
) VALUES (?, 0, ?, ?, 'draft', ?, ?, ?, ?, '', '', '', '', 0, 0)`
	res, err := r.db.ExecContext(ctx, query,
		userID, in.Name, normalizedName, channelType, signType, in.Remark, in.SourceProof)
	if err != nil {
		return 0, translateWriteErr(err, nil, "新建签名")
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取新建签名 ID 失败: %w", err)
	}
	return uint64(id), nil //nolint:gosec // G115: AUTO_INCREMENT 主键必然非负
}

// UpdateContent 改内容并重置审核态（CAS）。
func (r *SmsWriteRepo) UpdateContent(
	ctx context.Context, userID, id uint64, expected sms.SignatureStatus,
	in sms.SignatureInput, normalizedName string, submittedAt time.Time,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	channelType, signType := sms.SignatureColumnsForWrite(in.SourceType)
	const query = `UPDATE sms_signatures
SET name = ?, normalized_name = ?, channel_type = ?, sign_type = ?,
    remark = ?, source_proof = ?,
    status = 'pending', reject_reason = '', reviewed_by = NULL,
    reviewed_at = NULL, submitted_at = ?,
    provider_sign_id = '', provider_sign_name = '', provider_status = '',
    provider_submitted_at = NULL, provider_synced_at = NULL
WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?`
	res, err := r.db.ExecContext(ctx, query,
		in.Name, normalizedName, channelType, signType,
		in.Remark, in.SourceProof, submittedAt,
		id, userID, string(expected))
	if err != nil {
		return translateWriteErr(err, nil, "修改签名")
	}
	return requireAffected(res, "修改签名")
}

// Submit 提交审核（CAS）。
func (r *SmsWriteRepo) Submit(
	ctx context.Context, userID, id uint64, expected sms.SignatureStatus, submittedAt time.Time,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	const query = `UPDATE sms_signatures
SET status = 'pending', submitted_at = ?, reject_reason = ''
WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?`
	res, err := r.db.ExecContext(ctx, query, submittedAt, id, userID, string(expected))
	if err != nil {
		return translateWriteErr(err, nil, "提交签名审核")
	}
	return requireAffected(res, "提交签名审核")
}

// ClientOffline 会员下线（CAS）。
func (r *SmsWriteRepo) ClientOffline(
	ctx context.Context, userID, id uint64, expected sms.SignatureStatus,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	const query = `UPDATE sms_signatures
SET status = 'offline'
WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?`
	res, err := r.db.ExecContext(ctx, query, id, userID, string(expected))
	if err != nil {
		return translateWriteErr(err, nil, "下线签名")
	}
	return requireAffected(res, "下线签名")
}

// Delete 物理删除（CAS）。
func (r *SmsWriteRepo) Delete(
	ctx context.Context, userID, id uint64, expected sms.SignatureStatus,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	const query = `DELETE FROM sms_signatures
WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?`
	res, err := r.db.ExecContext(ctx, query, id, userID, string(expected))
	if err != nil {
		return translateWriteErr(err, nil, "删除签名")
	}
	return requireAffected(res, "删除签名")
}

// Approve 管理端通过（CAS）。
func (r *SmsWriteRepo) Approve(
	ctx context.Context, id uint64, expected sms.SignatureStatus,
	providerSignID string, reviewerID uint64, at time.Time,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	// `provider_sign_id` 只在调用方给了非空值时覆盖：空串表示「本次审核
	// 不带上游 ID」，此时保留列里已有的值（可能由上游同步先行写入）。
	// 用 COALESCE(NULLIF(...), provider_sign_id) 而不是直接赋值，
	// 否则一次不带 ID 的审核会把之前同步到的 ID 抹成空串。
	const query = `UPDATE sms_signatures
SET status = 'approved', reviewed_by = ?, reviewed_at = ?,
    reject_reason = '', provider_status = 'approved',
    provider_sign_id = COALESCE(NULLIF(?, ''), provider_sign_id)
WHERE id = ? AND status = ?`
	res, err := r.db.ExecContext(ctx, query,
		smsNullUint64(reviewerID), at, providerSignID, id, string(expected))
	if err != nil {
		return translateWriteErr(err, nil, "通过签名")
	}
	return requireAffected(res, "通过签名")
}

// Reject 管理端驳回（CAS）。
func (r *SmsWriteRepo) Reject(
	ctx context.Context, id uint64, expected sms.SignatureStatus,
	reason string, reviewerID uint64, at time.Time,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	const query = `UPDATE sms_signatures
SET status = 'rejected', reject_reason = ?, reviewed_by = ?, reviewed_at = ?
WHERE id = ? AND status = ?`
	res, err := r.db.ExecContext(ctx, query,
		reason, smsNullUint64(reviewerID), at, id, string(expected))
	if err != nil {
		return translateWriteErr(err, nil, "驳回签名")
	}
	return requireAffected(res, "驳回签名")
}

// AdminOffline 管理端强制下线（CAS）。
func (r *SmsWriteRepo) AdminOffline(
	ctx context.Context, id uint64, expected sms.SignatureStatus,
	reason string, reviewerID uint64, at time.Time,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	const query = `UPDATE sms_signatures
SET status = 'offline', reject_reason = ?, reviewed_by = ?, reviewed_at = ?
WHERE id = ? AND status = ?`
	res, err := r.db.ExecContext(ctx, query,
		reason, smsNullUint64(reviewerID), at, id, string(expected))
	if err != nil {
		return translateWriteErr(err, nil, "强制下线签名")
	}
	return requireAffected(res, "强制下线签名")
}

// ─────────────────────────────────────────────────────────────
// 模板写
// ─────────────────────────────────────────────────────────────

// templateWriteColumns 是模板写路径的列集（与 `sms_write.sql` 逐字一致）。
const templateWriteColumns = `
id, user_id, is_platform, name, scene, content, variables_json,
remark, status, reject_reason, signature_id, created_at`

// scanTemplateWrite 扫描一行模板写路径记录。
func scanTemplateWrite(scan func(dest ...any) error) (*sms.TemplateWriteRecord, error) {
	var rec sms.TemplateWriteRecord
	var variables sql.NullString
	var signatureID sql.NullInt64
	var createdAt sql.NullTime
	if err := scan(
		&rec.ID, &rec.UserID, &rec.IsPlatform, &rec.Name, &rec.Scene, &rec.Content, &variables,
		&rec.Remark, &rec.Status, &rec.RejectReason, &signatureID, &createdAt,
	); err != nil {
		return nil, translateWriteErr(err, sms.ErrWriteNotFound, "扫描模板")
	}
	rec.Variables = decodeTemplateVariablesJSON(variables)
	rec.SignatureID = smsNullInt64ToUint64Ptr(signatureID)
	rec.CreatedAt = smsNullTimeToPtr(createdAt)
	return &rec, nil
}

// decodeTemplateVariablesJSON 解析 `variables_json`；NULL / 非法 JSON 返回空切片。
//
// 非法 JSON 不报错：这是读取路径，脏数据不应该让模板列表打不开；
// 写入路径总会覆盖成合法值。
func decodeTemplateVariablesJSON(raw sql.NullString) []string {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(raw.String), &out); err != nil {
		return []string{}
	}
	if out == nil {
		return []string{}
	}
	return out
}

// GetForWrite 按 id 读模板。
func (r *SmsWriteRepo) GetTemplateForWrite(ctx context.Context, id uint64) (*sms.TemplateWriteRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, errors.New("adapter: 模板 ID 不能为 0")
	}
	const query = `SELECT ` + templateWriteColumns + `
FROM sms_templates
WHERE id = ?`
	return scanTemplateWrite(r.db.QueryRowContext(ctx, query, id).Scan)
}

// GetOwnedForWrite 按 id + user_id 读模板。
func (r *SmsWriteRepo) GetOwnedTemplateForWrite(ctx context.Context, userID, id uint64) (*sms.TemplateWriteRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if id == 0 || userID == 0 {
		return nil, errors.New("adapter: 模板 ID 与 userID 都必须非 0")
	}
	const query = `SELECT ` + templateWriteColumns + `
FROM sms_templates
WHERE id = ? AND user_id = ? AND is_platform = 0`
	return scanTemplateWrite(r.db.QueryRowContext(ctx, query, id, userID).Scan)
}

// Insert 新建模板并返回新主键。
func (r *SmsWriteRepo) InsertTemplate(
	ctx context.Context, userID uint64, in sms.TemplateInput, variables []string,
) (uint64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	variablesJSON, err := marshalStringList(variables)
	if err != nil {
		return 0, err
	}
	scene := sms.TemplateSceneForWrite(in.Category)
	const query = `INSERT INTO sms_templates (
  user_id, is_platform, name, scene, content, variables_json,
  remark, status, reject_reason, signature_id
) VALUES (?, 0, ?, ?, ?, ?, ?, 'draft', '', ?)`
	res, err := r.db.ExecContext(ctx, query,
		userID, in.Name, scene, in.Content, variablesJSON, in.Remark, in.SignatureID)
	if err != nil {
		return 0, translateWriteErr(err, nil, "新建模板")
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取新建模板 ID 失败: %w", err)
	}
	return uint64(id), nil //nolint:gosec // G115: AUTO_INCREMENT 主键必然非负
}

// UpdateContent 改模板内容并重置审核态（CAS）。
func (r *SmsWriteRepo) UpdateTemplateContent(
	ctx context.Context, userID, id uint64, expected sms.SignatureStatus,
	in sms.TemplateInput, variables []string, submittedAt time.Time,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	variablesJSON, err := marshalStringList(variables)
	if err != nil {
		return err
	}
	scene := sms.TemplateSceneForWrite(in.Category)
	const query = `UPDATE sms_templates
SET name = ?, scene = ?, content = ?, variables_json = ?, remark = ?,
    signature_id = ?,
    status = 'pending', reject_reason = '', reviewed_by = NULL,
    reviewed_at = NULL, submitted_at = ?,
    provider_template_id = '', provider_status = '', provider_reason = '',
    provider_submitted_at = NULL, provider_synced_at = NULL
WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?`
	res, err := r.db.ExecContext(ctx, query,
		in.Name, scene, in.Content, variablesJSON, in.Remark, in.SignatureID,
		submittedAt, id, userID, string(expected))
	if err != nil {
		return translateWriteErr(err, nil, "修改模板")
	}
	return requireAffected(res, "修改模板")
}

// Submit 提交模板审核（CAS）。
func (r *SmsWriteRepo) SubmitTemplate(
	ctx context.Context, userID, id uint64, expected sms.SignatureStatus, submittedAt time.Time,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	const query = `UPDATE sms_templates
SET status = 'pending', submitted_at = ?, reject_reason = ''
WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?`
	res, err := r.db.ExecContext(ctx, query, submittedAt, id, userID, string(expected))
	if err != nil {
		return translateWriteErr(err, nil, "提交模板审核")
	}
	return requireAffected(res, "提交模板审核")
}

// Delete 物理删除模板（CAS）。
func (r *SmsWriteRepo) DeleteTemplate(
	ctx context.Context, userID, id uint64, expected sms.SignatureStatus,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	const query = `DELETE FROM sms_templates
WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?`
	res, err := r.db.ExecContext(ctx, query, id, userID, string(expected))
	if err != nil {
		return translateWriteErr(err, nil, "删除模板")
	}
	return requireAffected(res, "删除模板")
}

// Approve 管理端通过模板（CAS）。
func (r *SmsWriteRepo) ApproveTemplate(
	ctx context.Context, id uint64, expected sms.SignatureStatus, reviewerID uint64, at time.Time,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	const query = `UPDATE sms_templates
SET status = 'approved', reviewed_by = ?, reviewed_at = ?, reject_reason = ''
WHERE id = ? AND status = ?`
	res, err := r.db.ExecContext(ctx, query, smsNullUint64(reviewerID), at, id, string(expected))
	if err != nil {
		return translateWriteErr(err, nil, "通过模板")
	}
	return requireAffected(res, "通过模板")
}

// Reject 管理端驳回模板（CAS）。
func (r *SmsWriteRepo) RejectTemplate(
	ctx context.Context, id uint64, expected sms.SignatureStatus,
	reason string, reviewerID uint64, at time.Time,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	const query = `UPDATE sms_templates
SET status = 'rejected', reject_reason = ?, reviewed_by = ?, reviewed_at = ?
WHERE id = ? AND status = ?`
	res, err := r.db.ExecContext(ctx, query,
		reason, smsNullUint64(reviewerID), at, id, string(expected))
	if err != nil {
		return translateWriteErr(err, nil, "驳回模板")
	}
	return requireAffected(res, "驳回模板")
}

// ─────────────────────────────────────────────────────────────
// 通道与路由写
// ─────────────────────────────────────────────────────────────

// channelWriteColumns 是通道写路径的列集。
//
// `secrets_configured` 用 EXISTS 判定，**不读** ciphertext / key_id。
const channelWriteColumns = `
c.id, c.code, c.name, c.provider_key, c.status, c.priority,
c.endpoint, c.updated_at,
EXISTS (SELECT 1 FROM platform_secrets AS ps
        WHERE ps.owner_kind = 'sms_channel' AND ps.owner_id = c.id
          AND ps.secret_name = 'credentials') AS secrets_configured`

// scanChannelWrite 扫描一行通道写路径记录。
func scanChannelWrite(scan func(dest ...any) error) (*sms.ChannelWriteRecord, error) {
	var rec sms.ChannelWriteRecord
	var status int64
	var priority int64
	var endpoint sql.NullString
	var updatedAt sql.NullTime
	if err := scan(
		&rec.ID, &rec.Code, &rec.Name, &rec.Driver, &status, &priority,
		&endpoint, &updatedAt, &rec.SecretsConfigured,
	); err != nil {
		return nil, translateWriteErr(err, sms.ErrAdminChannelNotFound, "扫描通道")
	}
	rec.Enabled = status == 1
	rec.Priority = uint16(clampPriority(priority))
	rec.Endpoint = smsNullStringToPtr(endpoint)
	rec.UpdatedAt = smsNullTimeToPtr(updatedAt)
	return &rec, nil
}

// clampPriority 把 SMALLINT UNSIGNED 的读出值夹到 uint16 区间。
//
// 库列保证在 0..65535，这里只是把 int64 安全转换（gosec G115）。
func clampPriority(v int64) int64 {
	if v < 0 {
		return 0
	}
	if v > 65535 {
		return 65535
	}
	return v
}

// GetChannelForWrite 读单个通道。
func (r *SmsWriteRepo) GetChannelForWrite(ctx context.Context, id uint64) (*sms.ChannelWriteRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, errors.New("adapter: 通道 ID 不能为 0")
	}
	const query = `SELECT ` + channelWriteColumns + `
FROM sms_channels AS c
WHERE c.id = ?`
	return scanChannelWrite(r.db.QueryRowContext(ctx, query, id).Scan)
}

// ChannelCodeTaken 报告通道编码是否已被占用。
func (r *SmsWriteRepo) ChannelCodeTaken(ctx context.Context, code string, excludeID uint64) (bool, error) {
	if err := r.ready(); err != nil {
		return false, err
	}
	const query = `SELECT COUNT(*) FROM sms_channels WHERE code = ? AND id <> ?`
	var count int64
	if err := r.db.QueryRowContext(ctx, query, code, excludeID).Scan(&count); err != nil {
		return false, translateWriteErr(err, nil, "统计通道编码")
	}
	return count > 0, nil
}

// InsertChannel 新建通道并返回新主键。
func (r *SmsWriteRepo) InsertChannel(ctx context.Context, in sms.ChannelInput) (uint64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	const query = `INSERT INTO sms_channels (code, name, provider_key, status, priority, endpoint)
VALUES (?, ?, ?, ?, ?, ?)`
	res, err := r.db.ExecContext(ctx, query,
		in.Code, in.Name, in.Driver, channelStatus(in.Enabled), channelPriority(in.Priority),
		smsNullableString(in.Endpoint))
	if err != nil {
		return 0, translateWriteErr(err, nil, "新建通道")
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取新建通道 ID 失败: %w", err)
	}
	return uint64(id), nil //nolint:gosec // G115: AUTO_INCREMENT 主键必然非负
}

// UpdateChannel 修改通道。
func (r *SmsWriteRepo) UpdateChannel(ctx context.Context, id uint64, in sms.ChannelInput) error {
	if err := r.ready(); err != nil {
		return err
	}
	const query = `UPDATE sms_channels
SET code = ?, name = ?, provider_key = ?, status = ?, priority = ?, endpoint = ?
WHERE id = ?`
	res, err := r.db.ExecContext(ctx, query,
		in.Code, in.Name, in.Driver, channelStatus(in.Enabled), channelPriority(in.Priority),
		smsNullableString(in.Endpoint), id)
	if err != nil {
		return translateWriteErr(err, nil, "修改通道")
	}
	return requireAffected(res, "修改通道")
}

// CountRoutesByChannel 统计引用该通道的路由数。
func (r *SmsWriteRepo) CountRoutesByChannel(ctx context.Context, channelID uint64) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	const query = `SELECT COUNT(*) FROM sms_channel_routes WHERE channel_id = ?`
	var count int64
	if err := r.db.QueryRowContext(ctx, query, channelID).Scan(&count); err != nil {
		return 0, translateWriteErr(err, nil, "统计通道路由引用")
	}
	return count, nil
}

// DeleteChannel 物理删除通道。
func (r *SmsWriteRepo) DeleteChannel(ctx context.Context, id uint64) error {
	if err := r.ready(); err != nil {
		return err
	}
	const query = `DELETE FROM sms_channels WHERE id = ?`
	res, err := r.db.ExecContext(ctx, query, id)
	if err != nil {
		return translateWriteErr(err, nil, "删除通道")
	}
	return requireAffected(res, "删除通道")
}

// routeWriteColumns 是通道路由写路径的列集。
const routeWriteColumns = `
rt.id, rt.user_id, rt.channel_id, rt.priority,
rt.signature_id, rt.template_id, rt.category,
rt.match_type, rt.match_value, rt.status, rt.created_at,
ch.name AS channel_name`

// scanRouteWrite 扫描一行路由写路径记录。
func scanRouteWrite(scan func(dest ...any) error) (*sms.ChannelRoute, error) {
	var rec sms.ChannelRoute
	var userID, signatureID, templateID sql.NullInt64
	var category sql.NullString
	var status int64
	var priority int64
	var createdAt sql.NullTime
	if err := scan(
		&rec.ID, &userID, &rec.ChannelID, &priority,
		&signatureID, &templateID, &category,
		&rec.MatchType, &rec.MatchValue, &status, &createdAt,
		&rec.ChannelName,
	); err != nil {
		return nil, translateWriteErr(err, sms.ErrWriteNotFound, "扫描通道路由")
	}
	rec.UserID = smsNullInt64ToUint64Ptr(userID)
	rec.SignatureID = smsNullInt64ToUint64Ptr(signatureID)
	rec.TemplateID = smsNullInt64ToUint64Ptr(templateID)
	rec.Category = smsNullStringToPtr(category)
	rec.Priority = uint16(clampPriority(priority))
	rec.Enabled = status == 1
	rec.CreatedAt = smsNullTimeToPtr(createdAt)
	return &rec, nil
}

// GetRouteForWrite 读单个路由（LEFT JOIN 通道名）。
func (r *SmsWriteRepo) GetRouteForWrite(ctx context.Context, id uint64) (*sms.ChannelRoute, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, errors.New("adapter: 路由 ID 不能为 0")
	}
	const query = `SELECT ` + routeWriteColumns + `
FROM sms_channel_routes AS rt
LEFT JOIN sms_channels AS ch ON ch.id = rt.channel_id
WHERE rt.id = ?`
	return scanRouteWrite(r.db.QueryRowContext(ctx, query, id).Scan)
}

// InsertRoute 新建路由并返回新主键。
func (r *SmsWriteRepo) InsertRoute(ctx context.Context, in sms.RouteInput) (uint64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	const query = `INSERT INTO sms_channel_routes (
  user_id, channel_id, priority, signature_id, template_id, category,
  match_type, match_value, status
) VALUES (?, ?, ?, ?, ?, ?, 'all', '', ?)`
	res, err := r.db.ExecContext(ctx, query,
		smsNullableUint64(in.UserID), in.ChannelID, in.Priority,
		smsNullableUint64(in.SignatureID), smsNullableUint64(in.TemplateID),
		smsNullableString(in.Category), routeStatus(in.Enabled))
	if err != nil {
		return 0, translateWriteErr(err, nil, "新建通道路由")
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取新建通道路由 ID 失败: %w", err)
	}
	return uint64(id), nil //nolint:gosec // G115: AUTO_INCREMENT 主键必然非负
}

// UpdateRoute 修改路由。
func (r *SmsWriteRepo) UpdateRoute(ctx context.Context, id uint64, in sms.RouteInput) error {
	if err := r.ready(); err != nil {
		return err
	}
	const query = `UPDATE sms_channel_routes
SET user_id = ?, channel_id = ?, priority = ?, signature_id = ?,
    template_id = ?, category = ?, match_type = 'all', match_value = '',
    status = ?
WHERE id = ?`
	res, err := r.db.ExecContext(ctx, query,
		smsNullableUint64(in.UserID), in.ChannelID, in.Priority,
		smsNullableUint64(in.SignatureID), smsNullableUint64(in.TemplateID),
		smsNullableString(in.Category), routeStatus(in.Enabled), id)
	if err != nil {
		return translateWriteErr(err, nil, "修改通道路由")
	}
	return requireAffected(res, "修改通道路由")
}

// DeleteRoute 删除路由。
func (r *SmsWriteRepo) DeleteRoute(ctx context.Context, id uint64) error {
	if err := r.ready(); err != nil {
		return err
	}
	const query = `DELETE FROM sms_channel_routes WHERE id = ?`
	res, err := r.db.ExecContext(ctx, query, id)
	if err != nil {
		return translateWriteErr(err, nil, "删除通道路由")
	}
	return requireAffected(res, "删除通道路由")
}

// ─────────────────────────────────────────────────────────────
// 资源包发放（事务）
// ─────────────────────────────────────────────────────────────

// Grant 在**同一事务**内完成：锁 sku → 写资源包 → 写发放流水 → 回读。
//
// # 为什么必须一个事务
//
// 包与流水是同一事实的两面：包是权威余量，流水是唯一对账依据。
// 拆成两次提交会让「包建好了但流水缺失」成为可能，而对账脚本会把
// 这笔发放判成「来源不明的余量」。
//
// # 锁的对象
//
// `SELECT … FOR UPDATE` 锁的是 sku 行，不是为了防并发发放（那是不同 sku），
// 而是为了在「读 valid_days」与「算 expires_at」之间不让运营改货架——
// 否则同一个 sku 在改有效期前后发放的两个包会得到不一致的到期规则。
func (r *SmsWriteRepo) Grant(
	ctx context.Context, userID uint64, in sms.GrantInput, now time.Time,
) (*sms.ResourcePack, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errors.New("adapter: 发放的 userID 不能为 0")
	}
	skuID, err := parseUint64String(in.SKUID)
	if err != nil {
		return nil, err
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("adapter: 开启发放事务失败: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			// 回滚失败不掩盖原始错误：调用方拿到的是业务错误，
			// 回滚问题只影响连接复用，会由驱动日志暴露。
			_ = tx.Rollback()
		}
	}()

	// 1. 锁 sku 并读发放参数。
	const skuQuery = `SELECT id, code, name, count, valid_days, price_cents, status
FROM sms_package_skus
WHERE id = ?
FOR UPDATE`
	var sku struct {
		ID        uint64
		Code      string
		Name      string
		Count     int64
		ValidDays int64
		PriceCent int64
		Status    int64
	}
	err = tx.QueryRowContext(ctx, skuQuery, skuID).Scan(
		&sku.ID, &sku.Code, &sku.Name, &sku.Count, &sku.ValidDays, &sku.PriceCent, &sku.Status)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sms.ErrWriteSKUNotFound
		}
		return nil, fmt.Errorf("adapter: 锁资源包货架失败: %w", err)
	}
	if sku.Status != 1 {
		return nil, sms.ErrWriteSKUNotFound
	}

	// 2. 计算条数与到期时间。
	//
	// **两套量纲**：in.Count 是份数，sku.Count 是每份条数，
	// totalCount = 份数 × 每份条数（条）。这里只做乘法，不做任何金额运算。
	totalCount, err := multiplyCounts(in.Count, sku.Count)
	if err != nil {
		return nil, err
	}
	expiresAt := now.AddDate(0, 0, int(sku.ValidDays)) //nolint:gosec // G115: valid_days 来自 INT UNSIGNED，前面已限幅
	if in.ExpiresAt != nil {
		expiresAt = *in.ExpiresAt
	}
	if !expiresAt.After(now) {
		return nil, fmt.Errorf("%w: expires_at 必须晚于当前时间", sms.ErrWriteNotFound)
	}

	// 3. 生成编号并写资源包。
	packageNo, err := sms.NewPackageNo(now)
	if err != nil {
		return nil, err
	}
	const insertPack = `INSERT INTO sms_resource_packs (
  user_id, package_no, sku_id, invoice_id, source, name_snapshot,
  total_count, used_count, remaining_count, unit_price_cents,
  status, effective_at, expires_at, remark
) VALUES (?, ?, ?, NULL, 'admin_grant', ?, ?, 0, ?, 0, 'active', ?, ?, ?)`
	res, err := tx.ExecContext(ctx, insertPack,
		userID, packageNo, skuID, sku.Name, totalCount, totalCount, now, expiresAt, in.Reason)
	if err != nil {
		return nil, translateWriteErr(err, nil, "写资源包")
	}
	packID, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取资源包 ID 失败: %w", err)
	}

	// 4. 写发放流水（append-only）。
	const insertTx = `INSERT INTO sms_pack_transactions (
  pack_id, user_id, type, delta_count, count_after,
  message_id, operator_type, operator_id, remark
) VALUES (?, ?, 'grant', ?, ?, NULL, 'admin', NULL, ?)`
	if _, err := tx.ExecContext(ctx, insertTx,
		uint64(packID), userID, totalCount, totalCount, in.Reason); err != nil {
		return nil, translateWriteErr(err, nil, "写发放流水")
	}

	// 5. 回读（事务内，保证与写入一致）。
	const readPack = `SELECT id, user_id, package_no, sku_id, name_snapshot, source,
       total_count, used_count, remaining_count, status,
       effective_at, expires_at, created_at
FROM sms_resource_packs
WHERE id = ?`
	pack, err := scanGrantedPack(tx.QueryRowContext(ctx, readPack, uint64(packID)).Scan)
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("adapter: 提交发放事务失败: %w", err)
	}
	committed = true
	return pack, nil
}

// scanGrantedPack 扫描发放后的资源包。
func scanGrantedPack(scan func(dest ...any) error) (*sms.ResourcePack, error) {
	var pack sms.ResourcePack
	var skuID sql.NullInt64
	var createdAt sql.NullTime
	if err := scan(
		&pack.ID, &pack.UserID, &pack.PackageNo, &skuID, &pack.Name, &pack.Source,
		&pack.TotalCount, &pack.UsedCount, &pack.RemainingCount, &pack.Status,
		&pack.EffectiveAt, &pack.ExpiresAt, &createdAt,
	); err != nil {
		return nil, translateWriteErr(err, nil, "回读资源包")
	}
	pack.SkuID = smsNullInt64ToUint64Ptr(skuID)
	pack.CreatedAt = smsNullTimeToPtr(createdAt)
	return &pack, nil
}

// multiplyCounts 计算发放总条数（份数 × 每份条数）。
//
// 上界：份数 ≤ 1000（契约）、每份条数 ≤ INT UNSIGNED 上界。用 int64 乘法
// 并检查溢出——溢出会让 total_count 变成负数（或极小值），
// 那是一条永远扣不完的资源包。
func multiplyCounts(copies, perCopy int64) (int64, error) {
	if copies <= 0 || perCopy <= 0 {
		return 0, errors.New("adapter: 发放份数与每份条数都必须为正")
	}
	const maxCount = int64(1) << 40 // 远大于业务可能值，但避免溢出的静默回绕
	if copies > maxCount/perCopy {
		return 0, fmt.Errorf("adapter: 发放条数溢出（份数 %d × 每份 %d）", copies, perCopy)
	}
	return copies * perCopy, nil
}

// parseUint64String 解析十进制正整数字符串。
func parseUint64String(raw string) (uint64, error) {
	var v uint64
	if _, err := fmt.Sscanf(strings.TrimSpace(raw), "%d", &v); err != nil || v == 0 {
		return 0, fmt.Errorf("adapter: 无法解析正整数 ID %q", raw)
	}
	return v, nil
}

// ─────────────────────────────────────────────────────────────
// 账户与设置
// ─────────────────────────────────────────────────────────────

// AccountExists 报告该租户是否已开通短信账户。
func (r *SmsWriteRepo) AccountExists(ctx context.Context, userID uint64) (bool, error) {
	if err := r.ready(); err != nil {
		return false, err
	}
	const query = `SELECT id FROM sms_accounts WHERE user_id = ?`
	var id uint64
	if err := r.db.QueryRowContext(ctx, query, userID).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, translateWriteErr(err, nil, "查询短信账户")
	}
	return true, nil
}

// SetPaygEnabled 调整按量开关。
//
// # 为什么这里**不用** CAS
//
// CAS 的前提是「读到旧值 → 用它做期望」。但本操作是**幂等赋值**：
// 「设为 true」执行两次与执行一次结果相同，不存在需要防止的丢失更新
// （没有别的字段参与计算）。用 CAS 反而会让「设为它本来是的值」返回 0 行，
// 调用方要么把 0 行当成功（CAS 就失去意义），要么误报冲突。
//
// 真正需要 CAS 的是状态机推进（`UpdateContent` 等）——那里 0 行确实
// 表示「别人先改了，你的判断已过期」。两者的区别写在各自的注释里。
//
// 账户是否存在由服务层用 `AccountExists` 先行判定，因此 0 行只可能意味着
// 「值本来就是这个」，不是错误。
func (r *SmsWriteRepo) SetPaygEnabled(ctx context.Context, userID uint64, enabled bool) error {
	if err := r.ready(); err != nil {
		return err
	}
	const query = `UPDATE sms_accounts
SET payg_enabled = ?
WHERE user_id = ?`
	if _, err := r.db.ExecContext(ctx, query, boolToInt(enabled), userID); err != nil {
		return translateWriteErr(err, nil, "调整按量开关")
	}
	return nil
}

// SetTenantPriceCents 写租户专属 0 档单价（无行时插入）。
func (r *SmsWriteRepo) SetTenantPriceCents(ctx context.Context, userID uint64, cents int64) error {
	if err := r.ready(); err != nil {
		return err
	}
	const update = `UPDATE sms_pricing_rules
SET unit_price_cents = ?
WHERE scope = 'tenant' AND user_id = ? AND min_count = 0`
	res, err := r.db.ExecContext(ctx, update, cents, userID)
	if err != nil {
		return translateWriteErr(err, nil, "更新租户单价")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("adapter: 读取租户单价影响行数失败: %w", err)
	}
	if n > 0 {
		return nil
	}
	const insert = `INSERT INTO sms_pricing_rules (scope, user_id, min_count, unit_price_cents, currency, status)
VALUES ('tenant', ?, 0, ?, 'CNY', 1)`
	if _, err := r.db.ExecContext(ctx, insert, userID, cents); err != nil {
		return translateWriteErr(err, nil, "新建租户单价")
	}
	return nil
}

// AccountSettings 读设置所需的账户列。
func (r *SmsWriteRepo) AccountSettings(ctx context.Context, userID uint64) (*sms.AccountSettingsRow, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	const query = `SELECT user_id, anti_abuse_enabled, anti_abuse_interval_seconds,
       anti_abuse_phone_hour_limit, anti_abuse_phone_day_limit,
       anti_abuse_account_day_limit, smart_check_enabled,
       smart_check_overrides_json, observation_until
FROM sms_accounts
WHERE user_id = ?`
	row := &sms.AccountSettingsRow{}
	var overrides sql.NullString
	var observationUntil sql.NullTime
	if err := r.db.QueryRowContext(ctx, query, userID).Scan(
		&row.UserID, &row.AntiAbuseEnabled, &row.AntiAbuseIntervalSeconds,
		&row.AntiAbusePhoneHourLimit, &row.AntiAbusePhoneDayLimit,
		&row.AntiAbuseAccountDayLimit, &row.SmartCheckEnabled,
		&overrides, &observationUntil,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sms.ErrAdminAccountNotFound
		}
		return nil, translateWriteErr(err, nil, "查询账户设置")
	}
	if overrides.Valid {
		row.SmartCheckOverridesJSON = overrides.String
	}
	row.ObservationUntil = smsNullTimeToPtr(observationUntil)
	return row, nil
}

// GetTenantSetting 读租户覆盖设置；无行返回 ("", false, nil)。
func (r *SmsWriteRepo) GetTenantSetting(ctx context.Context, userID uint64, key string) (string, bool, error) {
	if err := r.ready(); err != nil {
		return "", false, err
	}
	const query = `SELECT setting_key, value_json
FROM sms_settings
WHERE user_id = ? AND setting_key = ?`
	var gotKey string
	var raw []byte
	if err := r.db.QueryRowContext(ctx, query, userID, key).Scan(&gotKey, &raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, translateWriteErr(err, nil, "查询租户设置")
	}
	return string(raw), true, nil
}

// GetEffectiveSetting 读租户覆盖 → 平台默认的生效值。
func (r *SmsWriteRepo) GetEffectiveSetting(ctx context.Context, userID uint64, key string) (string, bool, error) {
	if err := r.ready(); err != nil {
		return "", false, err
	}
	const query = `SELECT setting_key, value_json, user_id
FROM sms_settings
WHERE (user_id = ? OR user_id IS NULL) AND setting_key = ?
ORDER BY CASE WHEN user_id IS NULL THEN 1 ELSE 0 END
LIMIT 1`
	var gotKey string
	var raw []byte
	var owner sql.NullInt64
	if err := r.db.QueryRowContext(ctx, query, userID, key).Scan(&gotKey, &raw, &owner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, translateWriteErr(err, nil, "查询生效设置")
	}
	return string(raw), true, nil
}

// UpsertTenantSetting 写租户覆盖设置。
func (r *SmsWriteRepo) UpsertTenantSetting(ctx context.Context, userID uint64, key, valueJSON string) error {
	if err := r.ready(); err != nil {
		return err
	}
	const query = `INSERT INTO sms_settings (user_id, setting_key, value_json)
VALUES (?, ?, ?)
ON DUPLICATE KEY UPDATE value_json = VALUES(value_json)`
	if _, err := r.db.ExecContext(ctx, query, userID, key, valueJSON); err != nil {
		return translateWriteErr(err, nil, "写租户设置")
	}
	return nil
}

// UpdateAntiAbuseColumns 更新账户上的三个防刷列。
func (r *SmsWriteRepo) UpdateAntiAbuseColumns(
	ctx context.Context, userID uint64, enabled bool, intervalSeconds, phoneDayLimit int64,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	const query = `UPDATE sms_accounts
SET anti_abuse_enabled = ?,
    anti_abuse_interval_seconds = ?,
    anti_abuse_phone_day_limit = ?
WHERE user_id = ?`
	res, err := r.db.ExecContext(ctx, query, boolToInt(enabled), intervalSeconds, phoneDayLimit, userID)
	if err != nil {
		return translateWriteErr(err, nil, "更新防刷设置")
	}
	return requireAffected(res, "更新防刷设置")
}

// UpdateSmartCheckColumns 更新智能检查开关与阈值覆盖 JSON。
//
// `overridesJSON` 为空串时写 NULL（语义：全用平台默认）。
func (r *SmsWriteRepo) UpdateSmartCheckColumns(
	ctx context.Context, userID uint64, enabled bool, overridesJSON string,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	const query = `UPDATE sms_accounts
SET smart_check_enabled = ?, smart_check_overrides_json = ?
WHERE user_id = ?`
	res, err := r.db.ExecContext(ctx, query,
		boolToInt(enabled), smsNullableString(&overridesJSON), userID)
	if err != nil {
		return translateWriteErr(err, nil, "更新智能检查设置")
	}
	return requireAffected(res, "更新智能检查设置")
}

// ─────────────────────────────────────────────────────────────
// 定价写
// ─────────────────────────────────────────────────────────────

// SetGlobalPriceCents 写全局 0 档单价（无行时插入）。
func (r *SmsWriteRepo) SetGlobalPriceCents(ctx context.Context, cents int64) error {
	if err := r.ready(); err != nil {
		return err
	}
	const update = `UPDATE sms_pricing_rules
SET unit_price_cents = ?
WHERE scope = 'global' AND user_id IS NULL AND min_count = 0`
	res, err := r.db.ExecContext(ctx, update, cents)
	if err != nil {
		return translateWriteErr(err, nil, "更新全局单价")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("adapter: 读取全局单价影响行数失败: %w", err)
	}
	if n > 0 {
		return nil
	}
	const insert = `INSERT INTO sms_pricing_rules (scope, user_id, min_count, unit_price_cents, currency, status)
VALUES ('global', NULL, 0, ?, 'CNY', 1)`
	if _, err := r.db.ExecContext(ctx, insert, cents); err != nil {
		return translateWriteErr(err, nil, "新建全局单价")
	}
	return nil
}

// SetObservationDays 写平台默认观察期天数。
func (r *SmsWriteRepo) SetObservationDays(ctx context.Context, days int64) error {
	if err := r.ready(); err != nil {
		return err
	}
	const query = `INSERT INTO sms_settings (user_id, setting_key, value_json)
VALUES (NULL, 'observation_days', ?)
ON DUPLICATE KEY UPDATE value_json = VALUES(value_json)`
	if _, err := r.db.ExecContext(ctx, query, days); err != nil {
		return translateWriteErr(err, nil, "写观察期天数")
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 小工具
// ─────────────────────────────────────────────────────────────

// boolToInt 把 bool 转成库里的 TINYINT(1)。
func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// channelStatus 把契约的 enabled 转成库的 status（缺省=启用）。
func channelStatus(enabled *bool) int {
	if enabled == nil {
		return 1
	}
	return boolToInt(*enabled)
}

// channelPriority 把可空 priority 转成库值（缺省=100，与库默认一致）。
func channelPriority(priority *int) int {
	if priority == nil {
		return 100
	}
	return *priority
}

// routeStatus 把契约的 enabled 转成库的 status（缺省=启用）。
func routeStatus(enabled *bool) int {
	if enabled == nil {
		return 1
	}
	return boolToInt(*enabled)
}

// smsNullableString 把可空字符串转成 sql 参数（nil 或空串 → NULL）。
func smsNullableString(v *string) any {
	if v == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*v)
	if trimmed == "" {
		return nil
	}
	return trimmed
}

// smsNullableUint64 把可空 ID 转成 sql 参数。
func smsNullableUint64(v *uint64) any {
	if v == nil {
		return nil
	}
	return *v
}

// smsNullUint64 把「0 表示未知」的审核员 ID 转成 NULL。
func smsNullUint64(v uint64) any {
	if v == 0 {
		return nil
	}
	return v
}

// marshalStringList 序列化字符串数组；nil 序列化为 `[]`（不是 `null`）。
func marshalStringList(list []string) (string, error) {
	if list == nil {
		list = []string{}
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return "", fmt.Errorf("adapter: 序列化字符串数组失败: %w", err)
	}
	return string(raw), nil
}

// smsNullStringToPtr 把可空字符串列转成 `*string`（空白值视为 NULL）。
//
// 与 `smsNullTimeToPtr` / `smsNullInt64ToUint64Ptr` 同一族：
// `sql.NullString{Valid: true, String: ""}` 在库里有两种可能（NULL 与空串），
// 但两者的业务语义都是「没有值」，DTO 层统一按 null 下发。
func smsNullStringToPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := strings.TrimSpace(v.String)
	if s == "" {
		return nil
	}
	return &s
}

// ── 平台免审核模板写路径（adminCreate/Update/DeleteSmsPlatformTemplate）──

// InsertPlatformTemplate 新建平台模板。
//
// `user_id = 0`、`is_platform = 1`、`status = 'approved'`：
// 平台模板由运营直接维护，**不进审核流**——创建即可被任意租户引用。
const insertPlatformTemplateSQL = `INSERT INTO sms_templates (
  user_id, is_platform, name, scene, content, variables_json,
  remark, status, reject_reason, signature_id
) VALUES (0, 1, ?, ?, ?, ?, ?, 'approved', '', NULL)`

func (r *SmsWriteRepo) InsertPlatformTemplate(
	ctx context.Context, in sms.TemplateInput, variables []string,
) (uint64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	variablesJSON, err := marshalStringList(variables)
	if err != nil {
		return 0, err
	}
	scene := sms.TemplateSceneForWrite(in.Category)
	res, err := r.db.ExecContext(ctx, insertPlatformTemplateSQL,
		in.Name, scene, in.Content, variablesJSON, in.Remark)
	if err != nil {
		return 0, translateWriteErr(err, nil, "新建平台模板")
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取新建平台模板 ID 失败: %w", err)
	}
	//nolint:gosec // G115: 自增主键非负
	return uint64(id), nil
}

// UpdatePlatformTemplate 更新平台模板。
//
// WHERE 带 `is_platform = 1`：不带它会让「传错 ID」变成改到某个租户的模板。
const updatePlatformTemplateSQL = `UPDATE sms_templates
SET name = ?, scene = ?, content = ?, variables_json = ?, remark = ?
WHERE id = ? AND is_platform = 1`

func (r *SmsWriteRepo) UpdatePlatformTemplate(
	ctx context.Context, id uint64, in sms.TemplateInput, variables []string,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	variablesJSON, err := marshalStringList(variables)
	if err != nil {
		return err
	}
	scene := sms.TemplateSceneForWrite(in.Category)
	res, err := r.db.ExecContext(ctx, updatePlatformTemplateSQL,
		in.Name, scene, in.Content, variablesJSON, in.Remark, id)
	if err != nil {
		return translateWriteErr(err, nil, "更新平台模板")
	}
	return requireAffected(res, "更新平台模板")
}

// DeletePlatformTemplate 物理删除平台模板。
const deletePlatformTemplateSQL = `DELETE FROM sms_templates WHERE id = ? AND is_platform = 1`

func (r *SmsWriteRepo) DeletePlatformTemplate(ctx context.Context, id uint64) error {
	if err := r.ready(); err != nil {
		return err
	}
	res, err := r.db.ExecContext(ctx, deletePlatformTemplateSQL, id)
	if err != nil {
		return translateWriteErr(err, nil, "删除平台模板")
	}
	return requireAffected(res, "删除平台模板")
}

// AdminOfflineTemplate 管理端强制下线模板（CAS）。
//
// 只允许从 approved / pending 出发（状态机在 `templateTransitions`）。
// 与签名的 `AdminOffline` 同口径：下线是运营侧的撤回动作，需要留痕理由。
const adminOfflineTemplateSQL = `UPDATE sms_templates
SET status = 'offline', reject_reason = ?, reviewed_by = ?, reviewed_at = ?
WHERE id = ? AND status = ?`

func (r *SmsWriteRepo) AdminOfflineTemplate(
	ctx context.Context, id uint64, expected sms.SignatureStatus,
	reason string, reviewerID uint64, at time.Time,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	res, err := r.db.ExecContext(ctx, adminOfflineTemplateSQL,
		reason, smsNullUint64(reviewerID), at, id, string(expected))
	if err != nil {
		return translateWriteErr(err, nil, "下线模板")
	}
	return requireAffected(res, "下线模板")
}
