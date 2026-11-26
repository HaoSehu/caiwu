package adapter

// sms 域**上游提审状态**的持久化适配器（第五批）。
//
// # 对应关系
//
//	SmsProviderRepo → sms.ProviderStateRepository
//
// 四条端点共用它：
//
//	POST /client/sms/signatures/{id}/submit   clientSubmitSmsSignature
//	POST /client/sms/signatures/{id}/sync     clientSyncSmsSignature
//	POST /client/sms/templates/{id}/submit    clientSubmitSmsTemplate
//	POST /client/sms/templates/{id}/sync      clientSyncSmsTemplate
//
// # 为什么与 `sms_write.go` 分开
//
// 理由与第四批的 `sms_client_write.go` 相同：往已发布的
// `SignatureWriteRepository` / `TemplateWriteRepository` 上加方法，会强制
// `SmsWriteRepo` 同步长出实现——两批改动耦合在一起，回滚任何一批都要动另一批。
// 另外本批需要读出 `provider_status_text` / `provider_reason` / `reviewed_by`
// 这些写路径刻意不读的列（见 `db/queries/sms/provider.sql` 文件头）。
//
// # SQL 来源
//
// 逐字对应 `db/queries/sms/provider.sql`（供协调者统一 `sqlc generate`）。
// 硬约束不允许改 `db/gen/**`、也不允许执行生成，因此这里是**逐字等价的手写
// 参数化 SQL**（先例：`cmd/adapter/sms_write.go` / `sms_client_write.go` /
// `sms_message.go`）。生成后可按 `TODO(sqlc)` 逐条替换，列集与参数顺序不变。
// 本文件构造的 SQL **只拼接包内常量**，用户输入一律走 `?` 占位符。
//
// # 错误翻译
//
//	sql.ErrNoRows            → sms.ErrWriteNotFound（→ handler 404，越权同形）
//	RowsAffected() == 0      → sms.ErrWriteConflict（→ 409：状态已变）
//	其余驱动错误              → 原样包装（→ 500）
//
// CAS 的 0 行**不**再查一次区分「不存在」与「状态已变」：那会引入 TOCTOU
// 窗口，且对客户端的行为没有区别（都该先 GET 再决定重试）。
//
// # 列裁剪（硬约束）
//
// 本文件的查询逐字不出现：`notify_email`、`credentials`、`platform_secrets`、
// 完整手机号、完整邮箱、上游密钥。响应因此不可能包含它们。

import (
	"context"
	"fmt"
	"database/sql"
	"errors"
	"strings"

	"caiwu/reconstruction/internal/sms"
)

// errSmsProviderRepoNotReady 是零值适配器被调用时的错误。
var errSmsProviderRepoNotReady = errors.New(
	"adapter: sms 提审状态仓储未初始化（请用 NewSmsProviderRepo 构造）")

// SmsProviderRepo 实现 sms.ProviderStateRepository。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 `NewSmsProviderRepo` 构造。
type SmsProviderRepo struct {
	db *sql.DB
}

// NewSmsProviderRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewSmsProviderRepo(db *sql.DB) (*SmsProviderRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（SmsProviderRepo）")
	}
	return &SmsProviderRepo{db: db}, nil
}

// 编译期守卫：接口方法集合变化会在编译期暴露。
var _ sms.ProviderStateRepository = (*SmsProviderRepo)(nil)

func (r *SmsProviderRepo) ready() error {
	if r == nil || r.db == nil {
		return errSmsProviderRepoNotReady
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 签名
// ─────────────────────────────────────────────────────────────

// signatureProviderColumns 是签名提审投影的列集（与 provider.sql 逐字一致）。
//
// 列顺序必须与 `scanSignatureProvider` 的参数顺序**完全一致**：任何漂移都会
// 让 `provider_status` 被读进 `provider_status_text` 这类静默错位
// （sqlmock 用例会钉住顺序）。
const signatureProviderColumns = `
id, user_id, name, normalized_name, status,
channel_type, sign_type, remark, reject_reason,
provider_key, provider_sign_id, provider_sign_name,
provider_status, provider_status_text, provider_reason,
is_default, reviewed_by, reviewed_at, submitted_at`

// scanSignatureProvider 扫描一行签名提审投影。
func scanSignatureProvider(scan func(dest ...any) error) (*sms.SignatureProviderState, error) {
	var rec sms.SignatureProviderState
	var status, providerStatus string
	var reviewedBy sql.NullInt64
	var reviewedAt, submittedAt sql.NullTime
	if err := scan(
		&rec.ID, &rec.UserID, &rec.Name, &rec.NormalizedName, &status,
		&rec.ChannelType, &rec.SignType, &rec.Remark, &rec.RejectReason,
		&rec.ProviderKey, &rec.ProviderSignID, &rec.ProviderSignName,
		&providerStatus, &rec.ProviderStatusText, &rec.ProviderReason,
		&rec.IsDefault, &reviewedBy, &reviewedAt, &submittedAt,
	); err != nil {
		return nil, translateWriteErr(err, sms.ErrWriteNotFound, "扫描签名提审状态")
	}
	rec.Status = sms.SignatureStatus(status)
	rec.ProviderStatus = sms.ProviderStatus(providerStatus)
	rec.ReviewedBy = smsNullInt64ToUint64Ptr(reviewedBy)
	rec.ReviewedAt = smsNullTimeToPtr(reviewedAt)
	rec.SubmittedAt = smsNullTimeToPtr(submittedAt)
	return &rec, nil
}

// GetSignatureProviderState 读取提审/同步所需的签名投影。
//
// 归属写进 WHERE：无行 = 不存在或属于他人（handler 统一 404）。
func (r *SmsProviderRepo) GetSignatureProviderState(
	ctx context.Context, userID, id uint64,
) (*sms.SignatureProviderState, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if id == 0 || userID == 0 {
		return nil, errors.New("adapter: 签名 ID 与 userID 都必须非 0")
	}
	const query = `SELECT ` + signatureProviderColumns + `
FROM sms_signatures
WHERE id = ? AND user_id = ? AND is_platform = 0`
	return scanSignatureProvider(r.db.QueryRowContext(ctx, query, id, userID).Scan)
}

// SaveSignatureProviderState 写回提审状态（CAS：expected 是读到的旧状态）。
//
// 参数顺序与 `provider.sql` 的 16 个占位符逐位对应；`COALESCE(?, 列)` 用于
// 「nil = 保持不变」，`CASE WHEN ? = 1` 用于布尔开关。
func (r *SmsProviderRepo) SaveSignatureProviderState(
	ctx context.Context, userID, id uint64,
	expected sms.SignatureStatus, next sms.SignatureProviderWrite,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	if id == 0 || userID == 0 {
		return errors.New("adapter: 签名 ID 与 userID 都必须非 0")
	}
	if next.SyncedAt.IsZero() {
		// 同步时刻是必填：零值写进 DATETIME(3) 会变成 0001-01-01，
		// 让「最近同步」排障彻底失效。
		return errors.New("adapter: 提审写回的 SyncedAt 不能是零值")
	}
	const query = `UPDATE sms_signatures
SET provider_key = ?,
    provider_sign_id = ?,
    provider_sign_name = ?,
    provider_status = ?,
    provider_status_text = ?,
    provider_reason = ?,
    provider_submitted_at = COALESCE(?, provider_submitted_at),
    provider_synced_at = ?,
    status = COALESCE(?, status),
    reject_reason = COALESCE(?, reject_reason),
    is_default = CASE WHEN ? = 1 THEN 0 ELSE is_default END,
    reviewed_by = CASE WHEN ? = 1 THEN NULL ELSE reviewed_by END,
    reviewed_at = COALESCE(?, reviewed_at)
WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?`
	res, err := r.db.ExecContext(ctx, query,
		clipProviderSQL(next.ProviderKey, 64),
		clipProviderSQL(next.ProviderSignID, 120),
		clipProviderSQL(next.ProviderSignName, 64),
		string(next.ProviderStatus),
		clipProviderSQL(next.ProviderStatusText, 32),
		clipProviderSQL(next.ProviderReason, 500),
		nullTimeArg(next.SubmittedAt),
		next.SyncedAt,
		nullSignatureStatusArg(next.Status),
		nullStringArg(next.RejectReason),
		boolArg(next.ResetIsDefault),
		boolArg(next.ClearReviewedBy),
		nullTimeArg(next.ReviewedAt),
		id, userID, string(expected),
	)
	if err != nil {
		return translateWriteErr(err, nil, "写回签名提审状态")
	}
	return requireAffected(res, "写回签名提审状态")
}

// ─────────────────────────────────────────────────────────────
// 模板
// ─────────────────────────────────────────────────────────────

// templateProviderColumns 是模板提审投影的列集（与 provider.sql 逐字一致）。
const templateProviderColumns = `
id, user_id, name, scene, content, remark, status, reject_reason,
provider_key, provider_template_id, provider_status,
provider_status_text, provider_reason, reviewed_by, reviewed_at`

// scanTemplateProvider 扫描一行模板提审投影。
//
// 注意：`submitted_at` 不在列集里——同步判定不需要它，而提审写回时它由
// 写载荷给出。少读一列就少一份错位面。
func scanTemplateProvider(scan func(dest ...any) error) (*sms.TemplateProviderState, error) {
	var rec sms.TemplateProviderState
	var status, providerStatus string
	var reviewedBy sql.NullInt64
	var reviewedAt sql.NullTime
	if err := scan(
		&rec.ID, &rec.UserID, &rec.Name, &rec.Scene, &rec.Content, &rec.Remark,
		&status, &rec.RejectReason,
		&rec.ProviderKey, &rec.ProviderTemplateID, &providerStatus,
		&rec.ProviderStatusText, &rec.ProviderReason, &reviewedBy, &reviewedAt,
	); err != nil {
		return nil, translateWriteErr(err, sms.ErrWriteNotFound, "扫描模板提审状态")
	}
	rec.Status = sms.SignatureStatus(status)
	rec.ProviderStatus = sms.ProviderStatus(providerStatus)
	rec.ReviewedBy = smsNullInt64ToUint64Ptr(reviewedBy)
	rec.ReviewedAt = smsNullTimeToPtr(reviewedAt)
	return &rec, nil
}

// GetTemplateProviderState 读取提审/同步所需的模板投影。
func (r *SmsProviderRepo) GetTemplateProviderState(
	ctx context.Context, userID, id uint64,
) (*sms.TemplateProviderState, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if id == 0 || userID == 0 {
		return nil, errors.New("adapter: 模板 ID 与 userID 都必须非 0")
	}
	const query = `SELECT ` + templateProviderColumns + `
FROM sms_templates
WHERE id = ? AND user_id = ? AND is_platform = 0`
	return scanTemplateProvider(r.db.QueryRowContext(ctx, query, id, userID).Scan)
}

// SaveTemplateProviderState 写回模板提审状态（CAS）。
//
// 参数顺序与 `provider.sql` 的 14 个占位符逐位对应。
func (r *SmsProviderRepo) SaveTemplateProviderState(
	ctx context.Context, userID, id uint64,
	expected sms.SignatureStatus, next sms.TemplateProviderWrite,
) error {
	if err := r.ready(); err != nil {
		return err
	}
	if id == 0 || userID == 0 {
		return errors.New("adapter: 模板 ID 与 userID 都必须非 0")
	}
	if next.SyncedAt.IsZero() {
		return errors.New("adapter: 提审写回的 SyncedAt 不能是零值")
	}
	const query = `UPDATE sms_templates
SET provider_key = ?,
    provider_template_id = ?,
    provider_status = ?,
    provider_status_text = ?,
    provider_reason = ?,
    provider_submitted_at = COALESCE(?, provider_submitted_at),
    provider_synced_at = ?,
    status = COALESCE(?, status),
    reject_reason = COALESCE(?, reject_reason),
    reviewed_by = CASE WHEN ? = 1 THEN NULL ELSE reviewed_by END,
    reviewed_at = COALESCE(?, reviewed_at)
WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?`
	res, err := r.db.ExecContext(ctx, query,
		clipProviderSQL(next.ProviderKey, 64),
		clipProviderSQL(next.ProviderTemplateID, 120),
		string(next.ProviderStatus),
		clipProviderSQL(next.ProviderStatusText, 32),
		clipProviderSQL(next.ProviderReason, 500),
		nullTimeArg(next.SubmittedAt),
		next.SyncedAt,
		nullSignatureStatusArg(next.Status),
		nullStringArg(next.RejectReason),
		boolArg(next.ClearReviewedBy),
		nullTimeArg(next.ReviewedAt),
		id, userID, string(expected),
	)
	if err != nil {
		return translateWriteErr(err, nil, "写回模板提审状态")
	}
	return requireAffected(res, "写回模板提审状态")
}

// ─────────────────────────────────────────────────────────────
// 参数整形
// ─────────────────────────────────────────────────────────────

// clipProviderSQL 去空白并按**字符数**截断到列宽上限（库列宽是字符数，
// 不是字节数）。
//
// 为什么在适配器再截一次：领域层已经截过（`sms.providerClip`），但适配器是
// 「SQL 与列宽」的最后一个知情人——下游若新增一个调用方忘了截，MySQL
// 严格模式会以 1406 报错（500），而错误信息指向 SQL 而不是「哪个字段超长」。
// 这一层兜底让超长退化成「截断」而不是「写不进去」。
//
// 先去空白再截断：反过来会把 `"  测试签名  "` 截成 `"  "`——一个看起来
// 「写成功了」但语义为空的脏值，比直接报错更难查。
func clipProviderSQL(raw string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if r := []rune(strings.TrimSpace(raw)); len(r) > limit {
		return string(r[:limit])
	}
	return strings.TrimSpace(raw)
}

// nullTimeArg / nullStringArg 复用同包的通用实现（`content.go`）：
// 「nil → SQL NULL」这条转换只应有一份，否则两处对零值时间的处理迟早分叉。

// nullSignatureStatusArg 把可空状态转成驱动参数（nil = SQL NULL）。
func nullSignatureStatusArg(v *sms.SignatureStatus) any {
	if v == nil {
		return nil
	}
	return string(*v)
}

// boolArg 把布尔开关转成 0/1（MySQL 的 `? = 1` 需要整数）。
func boolArg(v bool) int {
	if v {
		return 1
	}
	return 0
}

// ── 批量同步：列出待同步项（管理端）─────────────────────────────────────

// listPendingSignaturesSQL 跨租户列出「还在等上游审核结果」的签名。
//
// 只取 `status = 'pending'`：approved/rejected 是终态，再同步不会改变任何东西，
// 把它们也扫一遍只是浪费上游调用配额。
//
// 列集复用 `signatureProviderColumns`，扫描复用 `scanSignatureProvider`——
// 详情/批量必须是同一套形状，否则两处字段会各自漂移。
const listPendingSignaturesSQL = `SELECT ` + signatureProviderColumns + `
FROM sms_signatures
WHERE status = 'pending' AND is_platform = 0
ORDER BY id ASC
LIMIT ?`

// ListPendingSignatureStates 实现 sms.ProviderStateRepository。
func (r *SmsProviderRepo) ListPendingSignatureStates(
	ctx context.Context, limit int,
) ([]sms.SignatureProviderState, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		// 上限 200：批量同步要逐个回写，无上限会让一次请求跑几分钟。
		limit = 50
	}
	rows, err := r.db.QueryContext(ctx, listPendingSignaturesSQL, limit)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询待同步签名失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sms.SignatureProviderState, 0, limit)
	for rows.Next() {
		rec, serr := scanSignatureProvider(rows.Scan)
		if serr != nil {
			return nil, fmt.Errorf("adapter: 扫描待同步签名失败: %w", serr)
		}
		out = append(out, *rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历待同步签名失败: %w", rerr)
	}
	return out, nil
}

// listPendingTemplatesSQL 同上，针对模板（排除平台模板）。
const listPendingTemplatesSQL = `SELECT ` + templateProviderColumns + `
FROM sms_templates
WHERE status = 'pending' AND is_platform = 0
ORDER BY id ASC
LIMIT ?`

// ListPendingTemplateStates 实现 sms.ProviderStateRepository。
func (r *SmsProviderRepo) ListPendingTemplateStates(
	ctx context.Context, limit int,
) ([]sms.TemplateProviderState, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := r.db.QueryContext(ctx, listPendingTemplatesSQL, limit)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询待同步模板失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]sms.TemplateProviderState, 0, limit)
	for rows.Next() {
		rec, serr := scanTemplateProvider(rows.Scan)
		if serr != nil {
			return nil, fmt.Errorf("adapter: 扫描待同步模板失败: %w", serr)
		}
		out = append(out, *rec)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历待同步模板失败: %w", rerr)
	}
	return out, nil
}
