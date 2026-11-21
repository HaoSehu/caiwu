package adapter

// sms 域**上游提审状态**适配器的 sqlmock 单测（第五批）。
//
// # 断言的三件事（与 `sqlmock_test.go` 的约定一致）
//
//  1. **SQL 文本**：`fragmentMatcher`（空白归一后的子串匹配）钉死
//     「语句里出现哪些列、哪些 WHERE 条件」——少一条 `user_id = ?`
//     就是越权，少一条 `status = ?` 就是 CAS 失效。
//  2. **参数顺序**：`WithArgs(...)` 逐位断言。参数错位会让 A 的
//     provider_status 写进 B 的行，或让 reject_reason 覆盖 provider_reason。
//  3. **扫描目标**：`NewRows` 的列顺序与 `scan*` 的参数顺序一致。
//
// # 为什么只覆盖这四个方法
//
// 本批适配器只有四个方法（两读两写）。四条端点（submit/sync × 签名/模板）
// 全部经由它们，因此**逐个覆盖**——不像前几批那样需要挑「风险最高的几类」。
//
// # 额外钉死的两条
//
//   - **越权条件必须写进 SQL**：`WHERE id = ? AND user_id = ? AND is_platform = 0`
//     三件套缺一不可（缺 user_id 能读他人；缺 is_platform 会把平台预留行
//     当成租户资源）。
//   - **「NULL = 不改」的写法**：`COALESCE(?, provider_submitted_at)` 与
//     `CASE WHEN ? = 1 THEN NULL ELSE reviewed_by END` 是本批的核心语义，
//     任何改写（比如 `IFNULL`/`IF`）都会在 MySQL 严格模式下改变行为，
//     必须在 SQL 文本层面钉住。

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/sms"
)

// ─────────────────────────────────────────────────────────────
// 辅助
// ─────────────────────────────────────────────────────────────

// newSmsProviderRepoMock 构造带 sqlmock 的提审状态仓储。
func newSmsProviderRepoMock(t *testing.T) (*SmsProviderRepo, sqlmock.Sqlmock) {
	t.Helper()
	db, mock := newMockDB(t)
	repo, err := NewSmsProviderRepo(db)
	if err != nil {
		t.Fatalf("构造 SmsProviderRepo 失败: %v", err)
	}
	return repo, mock
}

// signatureProviderRowColumns 是 `signatureProviderColumns` 的列名（顺序必须一致）。
func signatureProviderRowColumns() []string {
	return []string{
		"id", "user_id", "name", "normalized_name", "status",
		"channel_type", "sign_type", "remark", "reject_reason",
		"provider_key", "provider_sign_id", "provider_sign_name",
		"provider_status", "provider_status_text", "provider_reason",
		"is_default", "reviewed_by", "reviewed_at", "submitted_at",
	}
}

// signatureProviderRowValues 是一行签名提审投影数据。
func signatureProviderRowValues() []driver.Value {
	return []driver.Value{
		uint64(10), uint64(508), "我的公司", "我的公司", "pending",
		"enterprise", "", "业务通知", "",
		"mcloud", "remote-sig-1", "我的公司",
		"pending", "审核中", "",
		false, nil, nil, testTime,
	}
}

// templateProviderRowColumns 是 `templateProviderColumns` 的列名（顺序必须一致）。
func templateProviderRowColumns() []string {
	return []string{
		"id", "user_id", "name", "scene", "content", "remark", "status", "reject_reason",
		"provider_key", "provider_template_id", "provider_status",
		"provider_status_text", "provider_reason", "reviewed_by", "reviewed_at",
	}
}

// templateProviderRowValues 是一行模板提审投影数据。
func templateProviderRowValues() []driver.Value {
	return []driver.Value{
		uint64(20), uint64(508), "通知模板", "notify", "您好 {name}", "",
		"pending", "",
		"mcloud", "remote-tpl-1", "pending",
		"审核中", "", nil, nil,
	}
}

// ─────────────────────────────────────────────────────────────
// 读：越权条件与扫描目标
// ─────────────────────────────────────────────────────────────

// TestSQLGetSignatureProviderStateIncludesOwnership 归属三件套必须写进 WHERE。
func TestSQLGetSignatureProviderStateIncludesOwnership(t *testing.T) {
	repo, mock := newSmsProviderRepoMock(t)
	mock.ExpectQuery("FROM sms_signatures WHERE id = ? AND user_id = ? AND is_platform = 0").
		WithArgs(uint64(10), uint64(508)).
		WillReturnRows(sqlmock.NewRows(signatureProviderRowColumns()).
			AddRow(signatureProviderRowValues()...))

	rec, err := repo.GetSignatureProviderState(context.Background(), 508, 10)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if rec.ID != 10 || rec.UserID != 508 {
		t.Fatalf("主键/归属错位：%+v", rec)
	}
	// 扫描目标逐一核对（列顺序漂移会在这里暴露）。
	if rec.ProviderKey != "mcloud" || rec.ProviderSignID != "remote-sig-1" {
		t.Fatalf("provider_key/provider_sign_id 错位：%q / %q", rec.ProviderKey, rec.ProviderSignID)
	}
	if rec.ProviderStatusText != "审核中" || rec.ProviderReason != "" {
		t.Fatalf("provider_status_text/provider_reason 错位：%q / %q",
			rec.ProviderStatusText, rec.ProviderReason)
	}
	if rec.Remark != "业务通知" || rec.RejectReason != "" {
		t.Fatalf("remark/reject_reason 错位：%q / %q", rec.Remark, rec.RejectReason)
	}
	if rec.ReviewedBy != nil {
		t.Fatalf("reviewed_by 为 NULL 时应是 nil，实际 %v", *rec.ReviewedBy)
	}
	if rec.SubmittedAt == nil || !rec.SubmittedAt.Equal(testTime) {
		t.Fatalf("submitted_at 未扫到：%v", rec.SubmittedAt)
	}
	mustMet(t, mock)
}

// TestSQLGetSignatureProviderStateNoRows 无行 → ErrWriteNotFound（handler 404）。
func TestSQLGetSignatureProviderStateNoRows(t *testing.T) {
	repo, mock := newSmsProviderRepoMock(t)
	mock.ExpectQuery("FROM sms_signatures").
		WithArgs(uint64(10), uint64(999)).
		WillReturnRows(sqlmock.NewRows(signatureProviderRowColumns()))

	_, err := repo.GetSignatureProviderState(context.Background(), 999, 10)
	if !errors.Is(err, sms.ErrWriteNotFound) {
		t.Fatalf("无行应返回 ErrWriteNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLGetSignatureProviderStateZeroIDsRejected 入口拒绝 0（0 不是合法主键）。
func TestSQLGetSignatureProviderStateZeroIDsRejected(t *testing.T) {
	repo, mock := newSmsProviderRepoMock(t)
	if _, err := repo.GetSignatureProviderState(context.Background(), 0, 10); err == nil {
		t.Fatal("userID=0 必须拒绝")
	}
	if _, err := repo.GetSignatureProviderState(context.Background(), 508, 0); err == nil {
		t.Fatal("id=0 必须拒绝")
	}
	// 两次都在入口返回，不应有任何 SQL。
	mustMet(t, mock)
}

// TestSQLGetTemplateProviderStateIncludesOwnership 模板侧的归属三件套。
func TestSQLGetTemplateProviderStateIncludesOwnership(t *testing.T) {
	repo, mock := newSmsProviderRepoMock(t)
	mock.ExpectQuery("FROM sms_templates WHERE id = ? AND user_id = ? AND is_platform = 0").
		WithArgs(uint64(20), uint64(508)).
		WillReturnRows(sqlmock.NewRows(templateProviderRowColumns()).
			AddRow(templateProviderRowValues()...))

	rec, err := repo.GetTemplateProviderState(context.Background(), 508, 20)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if rec.Scene != "notify" || rec.Content != "您好 {name}" {
		t.Fatalf("scene/content 错位：%q / %q", rec.Scene, rec.Content)
	}
	if rec.ProviderTemplateID != "remote-tpl-1" || rec.ProviderStatusText != "审核中" {
		t.Fatalf("provider 列错位：%+v", rec)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 写：NULL = 不改、CAS、参数顺序
// ─────────────────────────────────────────────────────────────

// TestSQLSaveSignatureProviderStateShape SQL 形状与参数顺序逐位核对。
//
// 参数（16 个）：
//
//	provider_key, provider_sign_id, provider_sign_name, provider_status,
//	provider_status_text, provider_reason, provider_submitted_at, provider_synced_at,
//	status, reject_reason, reset_is_default, clear_reviewed_by, reviewed_at,
//	id, user_id, expected_status
func TestSQLSaveSignatureProviderStateShape(t *testing.T) {
	repo, mock := newSmsProviderRepoMock(t)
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
	approved := sms.SignatureApproved
	reason := ""
	submitted := testTime
	reviewed := testTime
	mock.ExpectExec(query).
		WithArgs(
			"mcloud", "remote-sig-1", "我的公司", "approved",
			"已通过", "",
			submitted, testTime,
			string(approved), reason,
			0, 1, reviewed,
			uint64(10), uint64(508), "pending",
		).
		WillReturnResult(sqlmock.NewResult(0, 1))

	err := repo.SaveSignatureProviderState(context.Background(), 508, 10, sms.SignaturePending,
		sms.SignatureProviderWrite{
			ProviderKey: "mcloud", ProviderSignID: "remote-sig-1",
			ProviderSignName: "我的公司", ProviderStatus: sms.ProviderStatusApproved,
			ProviderStatusText: "已通过", ProviderReason: "",
			SubmittedAt: &submitted, SyncedAt: testTime,
			Status: &approved, RejectReason: &reason,
			ClearReviewedBy: true, ReviewedAt: &reviewed,
		})
	if err != nil {
		t.Fatalf("写回失败: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLSaveSignatureProviderStateNullsAreNil 可空字段为 nil 时必须是 SQL NULL。
//
// 这条钉住「NULL = 保持不变」：如果哪天有人把 nil 换成零值（"" / 零时刻），
// 同步会把 provider_submitted_at 抹成 1970、把 status 写成空串。
func TestSQLSaveSignatureProviderStateNullsAreNil(t *testing.T) {
	repo, mock := newSmsProviderRepoMock(t)
	mock.ExpectExec("UPDATE sms_signatures").
		WithArgs(
			"mcloud", "", "", "pending",
			"", "",
			nil, testTime, // provider_submitted_at = NULL（同步不改）
			nil, nil, // status / reject_reason = NULL（不改）
			0, 0, nil, // 两个开关都不开 / reviewed_at = NULL
			uint64(10), uint64(508), "pending",
		).
		WillReturnResult(sqlmock.NewResult(0, 1))

	err := repo.SaveSignatureProviderState(context.Background(), 508, 10, sms.SignaturePending,
		sms.SignatureProviderWrite{
			ProviderKey: "mcloud", ProviderStatus: sms.ProviderStatusPending,
			SyncedAt: testTime,
		})
	if err != nil {
		t.Fatalf("写回失败: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLSaveSignatureProviderStateZeroRowsIsConflict CAS 0 行 → ErrWriteConflict。
func TestSQLSaveSignatureProviderStateZeroRowsIsConflict(t *testing.T) {
	repo, mock := newSmsProviderRepoMock(t)
	mock.ExpectExec("UPDATE sms_signatures").
		WillReturnResult(sqlmock.NewResult(0, 0))

	err := repo.SaveSignatureProviderState(context.Background(), 508, 10, sms.SignaturePending,
		sms.SignatureProviderWrite{ProviderKey: "mcloud", ProviderStatus: sms.ProviderStatusPending, SyncedAt: testTime})
	if !errors.Is(err, sms.ErrWriteConflict) {
		t.Fatalf("0 行应返回 ErrWriteConflict，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLSaveSignatureProviderStateRepositoryFailure 驱动故障原样冒泡（→ 500）。
func TestSQLSaveSignatureProviderStateRepositoryFailure(t *testing.T) {
	repo, mock := newSmsProviderRepoMock(t)
	mock.ExpectExec("UPDATE sms_signatures").
		WillReturnError(errors.New("connection reset by peer"))

	err := repo.SaveSignatureProviderState(context.Background(), 508, 10, sms.SignaturePending,
		sms.SignatureProviderWrite{ProviderKey: "mcloud", ProviderStatus: sms.ProviderStatusPending, SyncedAt: testTime})
	if err == nil {
		t.Fatal("驱动故障必须冒泡")
	}
	if errors.Is(err, sms.ErrWriteConflict) || errors.Is(err, sms.ErrWriteNotFound) {
		t.Fatalf("驱动故障不得被折叠成业务哨兵：%v", err)
	}
	mustMet(t, mock)
}

// TestSQLSaveSignatureProviderStateZeroSyncedAtRejected 零时刻在入口拒绝。
//
// 零值写进 DATETIME(3) 会变成 0001-01-01，让「最近同步」排障彻底失效。
func TestSQLSaveSignatureProviderStateZeroSyncedAtRejected(t *testing.T) {
	repo, mock := newSmsProviderRepoMock(t)
	err := repo.SaveSignatureProviderState(context.Background(), 508, 10, sms.SignaturePending,
		sms.SignatureProviderWrite{ProviderKey: "mcloud", ProviderStatus: sms.ProviderStatusPending})
	if err == nil {
		t.Fatal("SyncedAt 零值必须拒绝")
	}
	mustMet(t, mock)
}

// TestSQLSaveTemplateProviderStateShape 模板侧 SQL 形状与参数顺序（14 个）。
func TestSQLSaveTemplateProviderStateShape(t *testing.T) {
	repo, mock := newSmsProviderRepoMock(t)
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
	rejected := sms.SignatureRejected
	reason := "模板变量与行业不符"
	mock.ExpectExec(query).
		WithArgs(
			"mcloud", "remote-tpl-1", "rejected",
			"驳回", reason,
			nil, testTime,
			string(rejected), reason,
			0, nil,
			uint64(20), uint64(508), "pending",
		).
		WillReturnResult(sqlmock.NewResult(0, 1))

	err := repo.SaveTemplateProviderState(context.Background(), 508, 20, sms.SignaturePending,
		sms.TemplateProviderWrite{
			ProviderKey: "mcloud", ProviderTemplateID: "remote-tpl-1",
			ProviderStatus: sms.ProviderStatusRejected, ProviderStatusText: "驳回",
			ProviderReason: reason, SyncedAt: testTime,
			Status: &rejected, RejectReason: &reason,
		})
	if err != nil {
		t.Fatalf("写回失败: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLSaveTemplateProviderStateZeroRowsIsConflict 模板侧 CAS 0 行 → 409。
func TestSQLSaveTemplateProviderStateZeroRowsIsConflict(t *testing.T) {
	repo, mock := newSmsProviderRepoMock(t)
	mock.ExpectExec("UPDATE sms_templates").
		WillReturnResult(sqlmock.NewResult(0, 0))

	err := repo.SaveTemplateProviderState(context.Background(), 508, 20, sms.SignaturePending,
		sms.TemplateProviderWrite{ProviderKey: "mcloud", ProviderStatus: sms.ProviderStatusPending, SyncedAt: testTime})
	if !errors.Is(err, sms.ErrWriteConflict) {
		t.Fatalf("0 行应返回 ErrWriteConflict，实际 %v", err)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 零值适配器与列裁剪
// ─────────────────────────────────────────────────────────────

// TestSmsProviderRepoZeroValueRejected 零值适配器必须拒绝（不是 panic）。
func TestSmsProviderRepoZeroValueRejected(t *testing.T) {
	var repo SmsProviderRepo
	if _, err := repo.GetSignatureProviderState(context.Background(), 508, 10); err == nil {
		t.Fatal("零值适配器必须返回错误")
	}
	if err := repo.SaveSignatureProviderState(context.Background(), 508, 10, sms.SignaturePending,
		sms.SignatureProviderWrite{SyncedAt: testTime}); err == nil {
		t.Fatal("零值适配器必须返回错误")
	}
	if _, err := NewSmsProviderRepo(nil); err == nil {
		t.Fatal("nil DB 必须拒绝构造（fail-closed）")
	}
}

// TestSmsProviderSQLNeverSelectsSensitiveColumns 列裁剪守卫。
//
// 响应不得含完整手机号 / 完整邮箱 / 渠道凭据 / 上游密钥。本适配器只要
// 扫了这些列，就一定可能进响应或日志，因此从**列清单**层面断言。
func TestSmsProviderSQLNeverSelectsSensitiveColumns(t *testing.T) {
	forbidden := []string{
		"notify_email", "credentials", "ciphertext", "key_id",
		"phone", "email", "password", "secret",
	}
	for _, cols := range []string{signatureProviderColumns, templateProviderColumns} {
		lower := strings.ToLower(cols)
		for _, bad := range forbidden {
			if strings.Contains(lower, bad) {
				t.Fatalf("提审投影列集不得包含 %q：%s", bad, cols)
			}
		}
	}
}

// TestClipProviderSQLRuneAware 按字符数截断（不是字节数）+ 不越界。
func TestClipProviderSQLRuneAware(t *testing.T) {
	if got := clipProviderSQL("  测试签名  ", 2); got != "测试" {
		t.Fatalf("应按字符截断，实际 %q", got)
	}
	if got := clipProviderSQL("abc", 10); got != "abc" {
		t.Fatalf("未超限不应改动，实际 %q", got)
	}
	if got := clipProviderSQL("abc", 0); got != "" {
		t.Fatalf("limit=0 应返回空串，实际 %q", got)
	}
}

// TestBoolArgMapsToOneZero MySQL 的 `? = 1` 需要整数。
func TestBoolArgMapsToOneZero(t *testing.T) {
	if boolArg(true) != 1 || boolArg(false) != 0 {
		t.Fatalf("boolArg 映射错误：%d / %d", boolArg(true), boolArg(false))
	}
}

// TestNullSignatureStatusArg 可空状态转参数：nil → NULL，非 nil → 字符串。
func TestNullSignatureStatusArg(t *testing.T) {
	if got := nullSignatureStatusArg(nil); got != nil {
		t.Fatalf("nil 应转成 nil，实际 %v", got)
	}
	st := sms.SignatureApproved
	if got := nullSignatureStatusArg(&st); got != "approved" {
		t.Fatalf("应转成字符串，实际 %v", got)
	}
}
