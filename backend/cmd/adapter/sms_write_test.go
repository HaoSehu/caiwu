package adapter

// sms 域写仓储适配器的 sqlmock 单测。
//
// # 断言的三件事（与 `sqlmock_test.go` 的约定一致）
//
//  1. **SQL 文本**：用 `fragmentMatcher`（空白归一后的子串匹配）钉死
//     「语句里出现哪些列、哪些 WHERE 条件」——少一条 `user_id = ?` 就是越权。
//  2. **参数顺序**：`WithArgs(...)` 逐位断言。参数错位会让 CAS 失效或
//     把 A 的备注写进 B 的行。
//  3. **扫描目标**：`NewRows` 的列顺序与 `scan*` 的参数顺序必须一致；
//     错位会让 `remark` 被读进 `source_proof`（金额/文本全错但不报错）。
//
// # 为什么覆盖这些方法
//
// 写路径有 30+ 个方法，逐一写 sqlmock 用例会让测试文件膨胀到无法维护。
// 这里挑**风险最高的六类**：
//
//   - `GetOwnedForWrite`：越权判定的核心（WHERE 必须含 user_id + is_platform）；
//   - `UpdateContent`：C-SMS-004 的落点（SET 里必须有 status='pending' 与清空语句）；
//   - `UpdateContent` 的 CAS：`status = ?` 必须在 WHERE 里；
//   - `Delete`：只允许指定旧状态（WHERE 含 status）；
//   - `Grant`：事务 + 三段 SQL 的顺序与参数（锁 sku → 插包 → 插流水）；
//   - `translateWriteErr` / `requireAffected` / `multiplyCounts`：错误翻译与溢出守卫。
//
// 其余方法（Insert / Submit / Approve / 通道 CRUD …）走同一套模板，
// 由编译期接口断言（`var _ sms.SignatureWriteRepository = ...`）保证签名正确；
// 它们的 SQL 形状在 `db/queries/sms/sms_write.sql` 里集中登记，供协调者生成后比对。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/sms"
)

// ─────────────────────────────────────────────────────────────
// 辅助
// ─────────────────────────────────────────────────────────────

// newSmsWriteRepoMock 构造带 sqlmock 的写仓储。
func newSmsWriteRepoMock(t *testing.T) (*SmsWriteRepo, sqlmock.Sqlmock) {
	t.Helper()
	db, mock := newMockDB(t)
	repo, err := NewSmsWriteRepo(db)
	if err != nil {
		t.Fatalf("构造 SmsWriteRepo 失败: %v", err)
	}
	return repo, mock
}

// signatureWriteRowColumns 是 `signatureWriteColumns` 的列名（顺序必须一致）。
func signatureWriteRowColumns() []string {
	return []string{
		"id", "user_id", "is_platform", "name", "normalized_name", "status",
		"channel_type", "sign_type", "remark", "source_proof", "reject_reason",
		"provider_sign_id", "provider_sign_name", "provider_status",
		"is_default", "usage_count", "submitted_at", "reviewed_at", "created_at",
	}
}

// signatureWriteRowValues 是一行签名写路径数据。
//
// 返回 `[]driver.Value` 而不是 `[]any`：`sqlmock.Rows.AddRow` 的签名就是
// `...driver.Value`，`[]any` 无法直接展开（编译期会被拒绝）。
func signatureWriteRowValues() []driver.Value {
	return []driver.Value{
		uint64(10), uint64(508), false, "我的公司", "我的公司", "draft",
		"enterprise", "", "业务通知", "营业执照号", "",
		"", "", "",
		false, int64(0), nil, nil, time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC),
	}
}

// ─────────────────────────────────────────────────────────────
// 签名
// ─────────────────────────────────────────────────────────────

// TestSQLGetSignatureOwnedForWriteIncludesOwnership 越权判定写进 SQL。
//
// WHERE 必须同时含 `user_id = ?` 与 `is_platform = 0`：
// 少了 user_id 就能读到他人签名；少了 is_platform 就会把平台预留行
// 当成租户资源返回（平台行的 user_id=0，攻击者无法猜到，但语义仍错）。
func TestSQLGetSignatureOwnedForWriteIncludesOwnership(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	mock.ExpectQuery("FROM sms_signatures WHERE id = ? AND user_id = ? AND is_platform = 0").
		WithArgs(uint64(10), uint64(508)).
		WillReturnRows(sqlmock.NewRows(signatureWriteRowColumns()).AddRow(signatureWriteRowValues()...))

	rec, err := repo.GetOwnedForWrite(context.Background(), 508, 10)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if rec.ID != 10 || rec.UserID != 508 || rec.Status != sms.SignatureDraft {
		t.Fatalf("扫描目标错位：%+v", rec)
	}
	// 扫描目标逐一核对（列顺序漂移会在这里暴露）。
	if rec.Remark != "业务通知" || rec.SourceProof != "营业执照号" {
		t.Fatalf("remark/source_proof 错位：remark=%q proof=%q", rec.Remark, rec.SourceProof)
	}
	if rec.ChannelType != "enterprise" || rec.SignType != "" {
		t.Fatalf("channel_type/sign_type 错位：%q / %q", rec.ChannelType, rec.SignType)
	}
	mustMet(t, mock)
}

// TestSQLGetSignatureOwnedForWriteNoRows 无行 → ErrWriteNotFound（不是裸 sql.ErrNoRows）。
func TestSQLGetSignatureOwnedForWriteNoRows(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	mock.ExpectQuery("FROM sms_signatures").
		WithArgs(uint64(10), uint64(999)).
		WillReturnRows(sqlmock.NewRows(signatureWriteRowColumns()))

	_, err := repo.GetOwnedForWrite(context.Background(), 999, 10)
	if !errors.Is(err, sms.ErrWriteNotFound) {
		t.Fatalf("无行应返回 ErrWriteNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLUpdateSignatureContentResetsReview C-SMS-004：SET 必须回 pending 并清空审核。
func TestSQLUpdateSignatureContentResetsReview(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	mock.ExpectExec("SET name = ?, normalized_name = ?, channel_type = ?, sign_type = ?").
		WithArgs("新名字", "新名字", "", "app", "备注", "资质",
			time.Date(2026, 11, 21, 13, 0, 0, 0, time.UTC),
			uint64(10), uint64(508), "approved").
		WillReturnResult(sqlmock.NewResult(0, 1))

	err := repo.UpdateContent(context.Background(), 508, 10, sms.SignatureApproved,
		sms.SignatureInput{Name: "新名字", SourceType: "app", Remark: "备注", SourceProof: "资质"},
		"新名字", time.Date(2026, 11, 21, 13, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("修改失败: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLUpdateSignatureContentCASMismatch CAS 失败（0 行）→ ErrWriteConflict。
func TestSQLUpdateSignatureContentCASMismatch(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	mock.ExpectExec("WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?").
		WithArgs("n", "n", "", "app", "", "",
			time.Date(2026, 11, 21, 13, 0, 0, 0, time.UTC),
								uint64(10), uint64(508), "draft").
		WillReturnResult(sqlmock.NewResult(0, 0)) // 0 行

	err := repo.UpdateContent(context.Background(), 508, 10, sms.SignatureDraft,
		sms.SignatureInput{Name: "n", SourceType: "app"}, "n",
		time.Date(2026, 11, 21, 13, 0, 0, 0, time.UTC))
	if !errors.Is(err, sms.ErrWriteConflict) {
		t.Fatalf("0 行应返回 ErrWriteConflict，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLDeleteSignatureCASInWhere 删除也必须带旧状态（approved 不能被删）。
func TestSQLDeleteSignatureCASInWhere(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	mock.ExpectExec("DELETE FROM sms_signatures WHERE id = ? AND user_id = ? AND is_platform = 0 AND status = ?").
		WithArgs(uint64(10), uint64(508), "rejected").
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.Delete(context.Background(), 508, 10, sms.SignatureRejected); err != nil {
		t.Fatalf("删除失败: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLInsertSignatureDraftDefaults 新建签名必须写 draft 且 is_platform=0。
func TestSQLInsertSignatureDraftDefaults(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	mock.ExpectExec("VALUES (?, 0, ?, ?, 'draft', ?, ?, ?, ?, '', '', '', '', 0, 0)").
		WithArgs(uint64(508), "我的公司", "我的公司", "enterprise", "", "备注", "资质").
		WillReturnResult(sqlmock.NewResult(77, 1))

	id, err := repo.Insert(context.Background(), 508,
		sms.SignatureInput{Name: "我的公司", SourceType: "enterprise", Remark: "备注", SourceProof: "资质"},
		"我的公司")
	if err != nil {
		t.Fatalf("新建失败: %v", err)
	}
	if id != 77 {
		t.Fatalf("新建 ID 应为 77，实际 %d", id)
	}
	mustMet(t, mock)
}

// TestSQLInsertSignatureDuplicateMapsToSentinel 1062 → ErrWriteDuplicate。
func TestSQLInsertSignatureDuplicateMapsToSentinel(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	mock.ExpectExec("INSERT INTO sms_signatures").
		WithArgs(uint64(508), "x", "x", "", "app", "", "").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry"})

	_, err := repo.Insert(context.Background(), 508,
		sms.SignatureInput{Name: "x", SourceType: "app"}, "x")
	if !errors.Is(err, sms.ErrWriteDuplicate) {
		t.Fatalf("1062 应返回 ErrWriteDuplicate，实际 %v", err)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 模板
// ─────────────────────────────────────────────────────────────

// TestSQLGetTemplateOwnedForWriteIncludesOwnership 模板越权同样写进 SQL。
func TestSQLGetTemplateOwnedForWriteIncludesOwnership(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	cols := []string{
		"id", "user_id", "is_platform", "name", "scene", "content", "variables_json",
		"remark", "status", "reject_reason", "signature_id", "created_at",
	}
	mock.ExpectQuery("FROM sms_templates WHERE id = ? AND user_id = ? AND is_platform = 0").
		WithArgs(uint64(500), uint64(508)).
		WillReturnRows(sqlmock.NewRows(cols).AddRow(
			uint64(500), uint64(508), false, "验证码", "verify", "内容 {code}",
			`["code"]`, "说明", "draft", "", uint64(9001),
			time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)))

	rec, err := repo.GetOwnedTemplateForWrite(context.Background(), 508, 500)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if len(rec.Variables) != 1 || rec.Variables[0] != "code" {
		t.Fatalf("variables 解析错误：%v", rec.Variables)
	}
	if rec.SignatureID == nil || *rec.SignatureID != 9001 {
		t.Fatalf("signature_id 映射错误：%v", rec.SignatureID)
	}
	mustMet(t, mock)
}

// TestSQLInsertTemplateWritesVariablesJSON 新建模板必须写 draft 与变量 JSON。
func TestSQLInsertTemplateWritesVariablesJSON(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	mock.ExpectExec("VALUES (?, 0, ?, ?, ?, ?, ?, 'draft', '', ?)").
		WithArgs(uint64(508), "验证码", "verify", "内容 {code}", `["code"]`, "说明", uint64(9001)).
		WillReturnResult(sqlmock.NewResult(501, 1))

	id, err := repo.InsertTemplate(context.Background(), 508, sms.TemplateInput{
		Name: "验证码", Content: "内容 {code}", SignatureID: 9001,
		Category: "verification", Remark: "说明",
	}, []string{"code"})
	if err != nil {
		t.Fatalf("新建失败: %v", err)
	}
	if id != 501 {
		t.Fatalf("新建 ID 应为 501，实际 %d", id)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 通道与路由
// ─────────────────────────────────────────────────────────────

// TestSQLGetChannelDoesNotReadCiphertext 通道读不碰凭据列。
func TestSQLGetChannelDoesNotReadCiphertext(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	cols := []string{"id", "code", "name", "provider_key", "status", "priority",
		"endpoint", "updated_at", "secrets_configured"}
	mock.ExpectQuery("FROM sms_channels AS c WHERE c.id = ?").
		WithArgs(uint64(900)).
		WillReturnRows(sqlmock.NewRows(cols).
			AddRow(uint64(900), "aliyun-main", "阿里云主通道", "aliyun", 1, 10,
				"https://sms.aliyuncs.com", time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC), true))

	rec, err := repo.GetChannelForWrite(context.Background(), 900)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if !rec.Enabled || rec.Priority != 10 || !rec.SecretsConfigured {
		t.Fatalf("映射错误：%+v", rec)
	}
	if rec.Endpoint == nil || *rec.Endpoint != "https://sms.aliyuncs.com" {
		t.Fatalf("endpoint 映射错误：%v", rec.Endpoint)
	}
	mustMet(t, mock)
}

// TestSQLInsertChannelNeverWritesCredentials 通道插入只写六列。
func TestSQLInsertChannelNeverWritesCredentials(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	mock.ExpectExec("INSERT INTO sms_channels (code, name, provider_key, status, priority, endpoint)").
		WithArgs("aliyun-main", "阿里云主通道", "aliyun", 1, 10, nil).
		WillReturnResult(sqlmock.NewResult(900, 1))

	enabled := true
	priority := 10
	id, err := repo.InsertChannel(context.Background(), sms.ChannelInput{
		Code: "aliyun-main", Name: "阿里云主通道", Driver: "aliyun",
		Enabled: &enabled, Priority: &priority,
	})
	if err != nil {
		t.Fatalf("新建失败: %v", err)
	}
	if id != 900 {
		t.Fatalf("新建 ID 应为 900，实际 %d", id)
	}
	mustMet(t, mock)
}

// TestSQLCountRoutesByChannel 删除前的引用检查。
func TestSQLCountRoutesByChannel(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	mock.ExpectQuery("SELECT COUNT(*) FROM sms_channel_routes WHERE channel_id = ?").
		WithArgs(uint64(900)).
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(int64(3)))

	n, err := repo.CountRoutesByChannel(context.Background(), 900)
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if n != 3 {
		t.Fatalf("应为 3，实际 %d", n)
	}
	mustMet(t, mock)
}

// TestSQLInsertRouteNormalizesLegacyMatchColumns 新建路由把历史维度归一到 all/”。
func TestSQLInsertRouteNormalizesLegacyMatchColumns(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	mock.ExpectExec("VALUES (?, ?, ?, ?, ?, ?, 'all', '', ?)").
		WithArgs(nil, uint64(904), 10, nil, nil, "verification", 1).
		WillReturnResult(sqlmock.NewResult(700, 1))

	category := "verification"
	id, err := repo.InsertRoute(context.Background(), sms.RouteInput{
		Scope: "global", ChannelID: 904, Priority: 10, Category: &category,
	})
	if err != nil {
		t.Fatalf("新建失败: %v", err)
	}
	if id != 700 {
		t.Fatalf("新建 ID 应为 700，实际 %d", id)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 发放（事务）
// ─────────────────────────────────────────────────────────────

// TestSQLGrantWritesPackAndTransactionAtomically 事务内三段 SQL 的顺序与参数。
//
// 顺序必须是：锁 sku（FOR UPDATE）→ 插包 → 插流水 → 回读 → COMMIT。
// 任何一步失败都会回滚：包与流水不能只写一半。
func TestSQLGrantWritesPackAndTransactionAtomically(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM sms_package_skus WHERE id = ? FOR UPDATE").
		WithArgs(uint64(77)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "code", "name", "count", "valid_days", "price_cents", "status",
		}).AddRow(uint64(77), "trial", "体验包", int64(500), int64(30), int64(0), 1))

	// 份数 2 × 每份 500 = 1000 条。
	mock.ExpectExec("INSERT INTO sms_resource_packs").
		WithArgs(
			uint64(508), sqlmock.AnyArg() /* package_no */, uint64(77), "体验包",
			int64(1000), int64(1000), now, now.AddDate(0, 0, 30), "新客户赠送",
		).
		WillReturnResult(sqlmock.NewResult(42, 1))
	mock.ExpectExec("INSERT INTO sms_pack_transactions").
		WithArgs(uint64(42), uint64(508), int64(1000), int64(1000), "新客户赠送").
		WillReturnResult(sqlmock.NewResult(1, 1))

	mock.ExpectQuery("FROM sms_resource_packs WHERE id = ?").
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "package_no", "sku_id", "name_snapshot", "source",
			"total_count", "used_count", "remaining_count", "status",
			"effective_at", "expires_at", "created_at",
		}).AddRow(
			uint64(42), uint64(508), "SP20261121120000ABCD1234", uint64(77), "体验包", "admin_grant",
			int64(1000), int64(0), int64(1000), "active",
			now, now.AddDate(0, 0, 30), now,
		))
	mock.ExpectCommit()

	pack, err := repo.Grant(context.Background(), 508,
		sms.GrantInput{SKUID: "77", Count: 2, Reason: "新客户赠送"}, now)
	if err != nil {
		t.Fatalf("发放失败: %v", err)
	}
	if pack.TotalCount != 1000 || pack.RemainingCount != 1000 {
		t.Fatalf("条数错误：total=%d remaining=%d", pack.TotalCount, pack.RemainingCount)
	}
	if pack.PackageNo == "" {
		t.Fatal("package_no 不应为空")
	}
	mustMet(t, mock)
}

// TestSQLGrantRollsBackOnInsertFailure 插包失败必须回滚（不提交半条发放）。
func TestSQLGrantRollsBackOnInsertFailure(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM sms_package_skus WHERE id = ? FOR UPDATE").
		WithArgs(uint64(77)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "code", "name", "count", "valid_days", "price_cents", "status",
		}).AddRow(uint64(77), "trial", "体验包", int64(500), int64(30), int64(0), 1))
	mock.ExpectExec("INSERT INTO sms_resource_packs").
		WillReturnError(errors.New("disk full"))
	mock.ExpectRollback()

	_, err := repo.Grant(context.Background(), 508,
		sms.GrantInput{SKUID: "77", Count: 1, Reason: "补偿发放"}, now)
	if err == nil {
		t.Fatal("插包失败必须返回错误")
	}
	mustMet(t, mock)
}

// TestSQLGrantSKUNotFound sku 无行 → ErrWriteSKUNotFound（回滚）。
func TestSQLGrantSKUNotFound(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM sms_package_skus WHERE id = ? FOR UPDATE").
		WithArgs(uint64(77)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "code", "name", "count", "valid_days", "price_cents", "status",
		}))
	mock.ExpectRollback()

	_, err := repo.Grant(context.Background(), 508,
		sms.GrantInput{SKUID: "77", Count: 1, Reason: "补偿发放"}, now)
	if !errors.Is(err, sms.ErrWriteSKUNotFound) {
		t.Fatalf("sku 无行应 ErrWriteSKUNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 账户与设置
// ─────────────────────────────────────────────────────────────

// TestSQLAccountExists 存在性检查不返回错误而是 bool。
func TestSQLAccountExists(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	mock.ExpectQuery("SELECT id FROM sms_accounts WHERE user_id = ?").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(3)))

	ok, err := repo.AccountExists(context.Background(), 508)
	if err != nil || !ok {
		t.Fatalf("应存在：ok=%v err=%v", ok, err)
	}
	mustMet(t, mock)
}

// TestSQLAccountSettingsDoesNotReadNotifyEmail 设置查询不选 PII 列。
func TestSQLAccountSettingsDoesNotReadNotifyEmail(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	cols := []string{
		"user_id", "anti_abuse_enabled", "anti_abuse_interval_seconds",
		"anti_abuse_phone_hour_limit", "anti_abuse_phone_day_limit",
		"anti_abuse_account_day_limit", "smart_check_enabled",
		"smart_check_overrides_json", "observation_until",
	}
	mock.ExpectQuery("FROM sms_accounts WHERE user_id = ?").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows(cols).AddRow(
			uint64(508), true, int64(30), int64(5), int64(10), int64(0),
			true, `{"daily_failure_rate_percent":30}`, nil))

	row, err := repo.AccountSettings(context.Background(), 508)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if !row.SmartCheckEnabled || row.AntiAbusePhoneDayLimit != 10 {
		t.Fatalf("映射错误：%+v", row)
	}
	if !strings.Contains(row.SmartCheckOverridesJSON, "30") {
		t.Fatalf("overrides 未带出：%q", row.SmartCheckOverridesJSON)
	}
	mustMet(t, mock)
}

// TestSQLEffectiveSettingPrefersTenant 生效值查询按「租户优先」排序。
func TestSQLEffectiveSettingPrefersTenant(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	mock.ExpectQuery("ORDER BY CASE WHEN user_id IS NULL THEN 1 ELSE 0 END").
		WithArgs(uint64(508), "blocklist").
		WillReturnRows(sqlmock.NewRows([]string{"setting_key", "value_json", "user_id"}).
			AddRow("blocklist", []byte(`["13800000000"]`), uint64(508)))

	raw, ok, err := repo.GetEffectiveSetting(context.Background(), 508, "blocklist")
	if err != nil || !ok {
		t.Fatalf("应读到值：ok=%v err=%v", ok, err)
	}
	if raw != `["13800000000"]` {
		t.Fatalf("值错误：%q", raw)
	}
	mustMet(t, mock)
}

// TestSQLUpsertTenantSettingUsesOnDuplicate 唯一键冲突时更新而不是插入。
func TestSQLUpsertTenantSettingUsesOnDuplicate(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	mock.ExpectExec("ON DUPLICATE KEY UPDATE value_json = VALUES(value_json)").
		WithArgs(uint64(508), "blocklist", `[]`).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.UpsertTenantSetting(context.Background(), 508, "blocklist", `[]`); err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLSetTenantPriceInsertsWhenNoRow 无现行规则时插入一条租户 0 档。
func TestSQLSetTenantPriceInsertsWhenNoRow(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	mock.ExpectExec("WHERE scope = 'tenant' AND user_id = ? AND min_count = 0").
		WithArgs(int64(5), uint64(508)).
		WillReturnResult(sqlmock.NewResult(0, 0)) // 0 行 → 走插入
	mock.ExpectExec("VALUES ('tenant', ?, 0, ?, 'CNY', 1)").
		WithArgs(uint64(508), int64(5)).
		WillReturnResult(sqlmock.NewResult(9, 1))

	if err := repo.SetTenantPriceCents(context.Background(), 508, 5); err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLSetGlobalPriceInsertsWhenNoRow 同理：全局 0 档。
func TestSQLSetGlobalPriceInsertsWhenNoRow(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	mock.ExpectExec("WHERE scope = 'global' AND user_id IS NULL AND min_count = 0").
		WithArgs(int64(5)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("VALUES ('global', NULL, 0, ?, 'CNY', 1)").
		WithArgs(int64(5)).
		WillReturnResult(sqlmock.NewResult(9, 1))

	if err := repo.SetGlobalPriceCents(context.Background(), 5); err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLSetObservationDaysWritesPlatformSetting 观察期写平台默认行（user_id IS NULL）。
func TestSQLSetObservationDaysWritesPlatformSetting(t *testing.T) {
	repo, mock := newSmsWriteRepoMock(t)
	// 注意：fragmentMatcher 先做**空白归一**再按子串匹配，因此断言里
	// 不能写 `\\?` —— 归一后的文本里是字面量 `?`，正则转义只会造成不匹配。
	mock.ExpectExec("VALUES (NULL, 'observation_days', ?)").WithArgs(int64(7)).
		WillReturnResult(sqlmock.NewResult(1, 1))

	if err := repo.SetObservationDays(context.Background(), 7); err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 错误翻译与纯函数
// ─────────────────────────────────────────────────────────────

// TestTranslateWriteErr 三档翻译。
func TestTranslateWriteErr(t *testing.T) {
	if got := translateWriteErr(nil, nil, "op"); got != nil {
		t.Fatalf("nil 应返回 nil，实际 %v", got)
	}
	if got := translateWriteErr(sql.ErrNoRows, sms.ErrWriteNotFound, "op"); !errors.Is(got, sms.ErrWriteNotFound) {
		t.Fatalf("ErrNoRows 应翻译成哨兵，实际 %v", got)
	}
	dup := translateWriteErr(&mysql.MySQLError{Number: 1062}, sms.ErrWriteNotFound, "op")
	if !errors.Is(dup, sms.ErrWriteDuplicate) {
		t.Fatalf("1062 应翻译成 ErrWriteDuplicate，实际 %v", dup)
	}
	other := translateWriteErr(errors.New("boom"), sms.ErrWriteNotFound, "op")
	if errors.Is(other, sms.ErrWriteNotFound) || !strings.Contains(other.Error(), "boom") {
		t.Fatalf("其它错误应原样包装，实际 %v", other)
	}
}

// TestIsMySQLDuplicate 只有 1062 算唯一键冲突。
func TestIsMySQLDuplicate(t *testing.T) {
	if !isMySQLDuplicate(&mysql.MySQLError{Number: 1062}) {
		t.Fatal("1062 应识别为唯一键冲突")
	}
	if isMySQLDuplicate(&mysql.MySQLError{Number: 1451}) {
		t.Fatal("1451（外键约束）不是唯一键冲突")
	}
}

// TestRequireAffected 0 行 → ErrWriteConflict。
func TestRequireAffected(t *testing.T) {
	if err := requireAffected(sqlmock.NewResult(0, 1), "op"); err != nil {
		t.Fatalf("1 行应成功，实际 %v", err)
	}
	err := requireAffected(sqlmock.NewResult(0, 0), "op")
	if !errors.Is(err, sms.ErrWriteConflict) {
		t.Fatalf("0 行应 ErrWriteConflict，实际 %v", err)
	}
}

// TestMultiplyCountsGuardsOverflow 条数乘法必须防溢出。
//
// 溢出会让 total_count 变成负数（或极小值），那是一条永远扣不完的资源包。
func TestMultiplyCountsGuardsOverflow(t *testing.T) {
	if v, err := multiplyCounts(2, 500); err != nil || v != 1000 {
		t.Fatalf("2×500 应为 1000，实际 %d err=%v", v, err)
	}
	if _, err := multiplyCounts(0, 500); err == nil {
		t.Fatal("份数 0 必须拒绝")
	}
	if _, err := multiplyCounts(2, 0); err == nil {
		t.Fatal("每份 0 必须拒绝")
	}
	// 超大值必须被拦（而不是静默回绕）。
	if _, err := multiplyCounts(1<<30, 1<<30); err == nil {
		t.Fatal("溢出必须拒绝")
	}
}

// TestSmsNullableHelpers 可空参数转换。
func TestSmsNullableHelpers(t *testing.T) {
	if v := smsNullableString(nil); v != nil {
		t.Fatalf("nil 应转 nil，实际 %v", v)
	}
	blank := "   "
	if v := smsNullableString(&blank); v != nil {
		t.Fatalf("空白串应转 nil，实际 %v", v)
	}
	ok := "x"
	if v := smsNullableString(&ok); v != "x" {
		t.Fatalf("非空串应原样，实际 %v", v)
	}
	if v := smsNullUint64(0); v != nil {
		t.Fatalf("0 审核员应转 nil，实际 %v", v)
	}
	if v := smsNullUint64(7); v != uint64(7) {
		t.Fatalf("非 0 应原样，实际 %v", v)
	}
}

// TestNewSmsWriteRepoRejectsNilDB 构造器 fail-closed。
func TestNewSmsWriteRepoRejectsNilDB(t *testing.T) {
	if _, err := NewSmsWriteRepo(nil); err == nil {
		t.Fatal("nil DB 必须拒绝构造")
	}
}

// ─────────────────────────────────────────────────────────────
// 会员端事件查询
// ─────────────────────────────────────────────────────────────

// TestSQLListGuardEventsScopesByUserAndRange 两条语句（列表/计数）都按租户收敛。
//
// `user_id = ?` 必须在 WHERE 里：少了它就能读到全站租户的防刷命中，
// 而命中详情（号码掩码 + 计数）足以推断他人的发送行为。
func TestSQLListGuardEventsScopesByUserAndRange(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsClientEventRepo(db)
	if err != nil {
		t.Fatalf("构造仓储失败: %v", err)
	}
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	from := now.Add(-24 * time.Hour)

	mock.ExpectQuery("FROM sms_guard_events WHERE user_id = ? AND hit_at >= ? AND hit_at <= ?").
		WithArgs(uint64(508), from, smsTimeCeil, int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "scope", "rule_code", "recipient_masked",
			"limit_value", "current_value", "hit_at",
		}).AddRow(uint64(1), uint64(508), "phone", "abuse_interval", "138****5678",
			int64(30), int64(5), now))

	items, err := repo.ListGuardEvents(context.Background(), sms.ClientEventQuery{
		UserID: 508, From: &from, Limit: 20,
	})
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(items) != 1 || items[0].RuleCode != "abuse_interval" {
		t.Fatalf("扫描错误：%+v", items)
	}
	if items[0].RecipientMasked != "138****5678" {
		t.Fatalf("掩码列错位：%q", items[0].RecipientMasked)
	}
	mustMet(t, mock)
}

// TestSQLCountGuardEventsSameWhere 计数与列表逐字同 WHERE。
func TestSQLCountGuardEventsSameWhere(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsClientEventRepo(db)
	if err != nil {
		t.Fatalf("构造仓储失败: %v", err)
	}
	mock.ExpectQuery("FROM sms_guard_events WHERE user_id = ? AND hit_at >= ? AND hit_at <= ?").
		WithArgs(uint64(508), smsTimeFloor, smsTimeCeil).
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(int64(7)))

	n, err := repo.CountGuardEvents(context.Background(), sms.ClientEventQuery{UserID: 508})
	if err != nil || n != 7 {
		t.Fatalf("统计失败：n=%d err=%v", n, err)
	}
	mustMet(t, mock)
}

// TestSQLListAnomalyEventsScopesByUser 智能检查事件同样按租户收敛。
func TestSQLListAnomalyEventsScopesByUser(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsClientEventRepo(db)
	if err != nil {
		t.Fatalf("构造仓储失败: %v", err)
	}
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	mock.ExpectQuery("FROM sms_anomaly_events WHERE user_id = ?").
		WithArgs(uint64(508), int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "rule_code", "metric_value", "threshold",
			"status", "email_sent_at", "created_at",
		}).AddRow(uint64(2), uint64(508), "hourly_surge", int64(500), int64(200),
			"alerted", now, now))

	items, err := repo.ListAnomalyEvents(context.Background(), sms.ClientEventQuery{
		UserID: 508, Limit: 20,
	})
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if len(items) != 1 || items[0].RuleCode != "hourly_surge" {
		t.Fatalf("扫描错误：%+v", items)
	}
	if items[0].EmailSentAt == nil {
		t.Fatal("email_sent_at 应被解析出来")
	}
	mustMet(t, mock)
}

// TestSQLClientEventRejectsZeroUserID 0 是「系统」身份，必须拒绝而不是查询。
func TestSQLClientEventRejectsZeroUserID(t *testing.T) {
	db, _ := newMockDB(t)
	repo, err := NewSmsClientEventRepo(db)
	if err != nil {
		t.Fatalf("构造仓储失败: %v", err)
	}
	if _, err := repo.ListGuardEvents(context.Background(), sms.ClientEventQuery{}); err == nil {
		t.Fatal("userID=0 必须拒绝")
	}
	if _, err := repo.CountGuardEvents(context.Background(), sms.ClientEventQuery{}); err == nil {
		t.Fatal("userID=0 必须拒绝")
	}
	if _, err := repo.ListAnomalyEvents(context.Background(), sms.ClientEventQuery{}); err == nil {
		t.Fatal("userID=0 必须拒绝")
	}
	if _, err := repo.CountAnomalyEvents(context.Background(), sms.ClientEventQuery{}); err == nil {
		t.Fatal("userID=0 必须拒绝")
	}
}

// TestBoundTimesUsesSentinels 缺省时用哨兵值（而不是零值时间）。
func TestBoundTimesUsesSentinels(t *testing.T) {
	lo, hi := boundTimes(nil, nil)
	if !lo.Equal(smsTimeFloor) || !hi.Equal(smsTimeCeil) {
		t.Fatalf("缺省应返回哨兵：lo=%v hi=%v", lo, hi)
	}
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	lo, _ = boundTimes(&from, nil)
	if !lo.Equal(from) {
		t.Fatalf("给定 from 应原样使用，实际 %v", lo)
	}
}

// TestNewSmsClientEventRepoRejectsNilDB 构造器 fail-closed。
func TestNewSmsClientEventRepoRejectsNilDB(t *testing.T) {
	if _, err := NewSmsClientEventRepo(nil); err == nil {
		t.Fatal("nil DB 必须拒绝构造")
	}
}
