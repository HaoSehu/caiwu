package adapter

// identity 域实名认证适配器的 SQL 执行测试。
//
// 断言重心与 sqlmock_test.go 一致：SQL 文本（列清单/占位符）、参数顺序、
// 扫描目标三者对齐。实名认证的适配器最容易「静默算错」的地方是：
//
//  1. 列清单顺序漂移：类型全部兼容，Scan 不报错，但 real_name_masked 可能
//     被读进 id_number_masked —— 响应里两个掩码互换，而类型检查全绿。
//  2. 越权条件丢失：`WHERE id = ? AND user_id = ?` 少写 user_id 后，
//     任何用户都能读他人会话。
//  3. 金额换算：元 → 分的浮点误差。
//  4. 幂等键冲突：1062 必须翻译成域哨兵，否则服务层无法回放。

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/identity"
)

// verificationRowCols 是会话表的列清单（与适配器 SELECT 逐字一致）。
var verificationRowCols = []string{
	"id", "user_id", "customer_type", "real_name_masked", "id_number_masked",
	"company_name", "contact_phone", "status", "provider", "provider_ref",
	"redirect_url", "fee_cents", "invoice_id", "reject_reason", "idempotency_key",
	"created_at", "updated_at", "finished_at",
}

// addVerificationRow 造一行会话（可选字段用传入的 Null 值）。
func addVerificationRow(rows *sqlmock.Rows, s *identity.VerificationSession) *sqlmock.Rows {
	return rows.AddRow(
		s.ID, s.UserID, string(s.CustomerType), s.RealNameMasked, s.IDNumberMasked,
		s.CompanyName, s.ContactPhone, string(s.Status), s.Provider,
		nullStringFromPtr(s.ProviderRef), nullStringFromPtr(s.RedirectURL),
		s.FeeCents, nullUint64FromPtr(s.InvoiceID), nullStringFromPtr(s.RejectReason),
		nullStringFromPtr(s.IdempotencyKey), s.CreatedAt, s.UpdatedAt,
		nullTimeFromPtr(s.FinishedAt),
	)
}

// ── 读路径 ──────────────────────────────────────────────────────────────

// TestSQLVerificationGetByUserAndID 列顺序与映射，且 SQL 必须带 user_id 条件。
func TestSQLVerificationGetByUserAndID(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityVerificationSessionRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	ref := "certify-abc"
	redirect := "https://verify.example/redirect"
	invoice := uint64(9001)

	mock.ExpectQuery("SELECT id, user_id, customer_type, real_name_masked, id_number_masked, company_name, contact_phone, status, provider, provider_ref, redirect_url, fee_cents, invoice_id, reject_reason, idempotency_key, created_at, updated_at, finished_at FROM identity_verification_sessions WHERE id = ? AND user_id = ?").
		WithArgs(uint64(77), uint64(508)).
		WillReturnRows(addVerificationRow(sqlmock.NewRows(verificationRowCols), &identity.VerificationSession{
			ID: 77, UserID: 508, CustomerType: identity.CustomerEnterprise,
			RealNameMasked: "张*丰", IDNumberMasked: "1101**********1234",
			CompanyName: "示例科技", ContactPhone: "13800000000",
			Status: identity.SessionPending, Provider: "baidu",
			ProviderRef: &ref, RedirectURL: &redirect,
			FeeCents: 1250, InvoiceID: &invoice,
			CreatedAt: testTime, UpdatedAt: testTime,
		}))

	got, err := repo.GetByUserAndID(context.Background(), 508, 77)
	if err != nil {
		t.Fatalf("GetByUserAndID: %v", err)
	}
	// 逐字段断言：列顺序漂移会让掩码互换而类型检查全绿。
	if got.ID != 77 || got.UserID != 508 {
		t.Fatalf("ID/UserID 映射错误: %+v", got)
	}
	if got.CustomerType != identity.CustomerEnterprise {
		t.Errorf("customer_type=%q", got.CustomerType)
	}
	if got.RealNameMasked != "张*丰" {
		t.Errorf("real_name_masked 串列: %q", got.RealNameMasked)
	}
	if got.IDNumberMasked != "1101**********1234" {
		t.Errorf("id_number_masked 串列: %q", got.IDNumberMasked)
	}
	if got.Status != identity.SessionPending {
		t.Errorf("status=%q", got.Status)
	}
	if got.ProviderRef == nil || *got.ProviderRef != ref {
		t.Errorf("provider_ref=%v", got.ProviderRef)
	}
	if got.RedirectURL == nil || *got.RedirectURL != redirect {
		t.Errorf("redirect_url=%v", got.RedirectURL)
	}
	if got.FeeCents != 1250 {
		t.Errorf("fee_cents=%d，want 1250", got.FeeCents)
	}
	if got.InvoiceID == nil || *got.InvoiceID != 9001 {
		t.Errorf("invoice_id=%v", got.InvoiceID)
	}
	if got.FinishedAt != nil {
		t.Errorf("进行中会话不应有 finished_at: %v", got.FinishedAt)
	}
	mustMet(t, mock)
}

// TestSQLVerificationGetByUserAndIDNotFound 0 行 → 域哨兵（不是 sql.ErrNoRows）。
func TestSQLVerificationGetByUserAndIDNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityVerificationSessionRepo(db)

	mock.ExpectQuery("FROM identity_verification_sessions WHERE id = ? AND user_id = ?").
		WithArgs(uint64(77), uint64(508)).
		WillReturnError(sql.ErrNoRows)

	_, err := repo.GetByUserAndID(context.Background(), 508, 77)
	if !errors.Is(err, identity.ErrVerificationSessionNotFound) {
		t.Fatalf("err=%v，want ErrVerificationSessionNotFound", err)
	}
	mustMet(t, mock)
}

// TestSQLVerificationLatestByUser 排序与 LIMIT 必须存在；无行返回 (nil, nil)。
func TestSQLVerificationLatestByUser(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityVerificationSessionRepo(db)

	mock.ExpectQuery("FROM identity_verification_sessions WHERE user_id = ? ORDER BY created_at DESC, id DESC LIMIT 1").
		WithArgs(uint64(508)).
		WillReturnRows(addVerificationRow(sqlmock.NewRows(verificationRowCols), &identity.VerificationSession{
			ID: 88, UserID: 508, CustomerType: identity.CustomerPersonal,
			Status: identity.SessionApproved, CreatedAt: testTime, UpdatedAt: testTime,
		}))
	got, err := repo.LatestByUser(context.Background(), 508)
	if err != nil {
		t.Fatalf("LatestByUser: %v", err)
	}
	if got == nil || got.ID != 88 {
		t.Fatalf("LatestByUser=%+v", got)
	}

	mock.ExpectQuery("FROM identity_verification_sessions WHERE user_id = ? ORDER BY created_at DESC, id DESC LIMIT 1").
		WithArgs(uint64(509)).
		WillReturnError(sql.ErrNoRows)
	none, err := repo.LatestByUser(context.Background(), 509)
	if err != nil {
		t.Fatalf("空结果不应报错：%v", err)
	}
	if none != nil {
		t.Errorf("空结果应返回 nil，got=%+v", none)
	}
	mustMet(t, mock)
}

// TestSQLVerificationFindActiveByUser 状态闭集必须出现在 WHERE 中。
func TestSQLVerificationFindActiveByUser(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityVerificationSessionRepo(db)

	mock.ExpectQuery("WHERE user_id = ? AND status IN ('created', 'redirecting', 'pending') ORDER BY created_at DESC, id DESC LIMIT 1").
		WithArgs(uint64(508)).
		WillReturnRows(addVerificationRow(sqlmock.NewRows(verificationRowCols), &identity.VerificationSession{
			ID: 99, UserID: 508, CustomerType: identity.CustomerPersonal,
			Status: identity.SessionCreated, CreatedAt: testTime, UpdatedAt: testTime,
		}))
	got, err := repo.FindActiveByUser(context.Background(), 508)
	if err != nil {
		t.Fatalf("FindActiveByUser: %v", err)
	}
	if got == nil || got.ID != 99 {
		t.Fatalf("FindActiveByUser=%+v", got)
	}
	mustMet(t, mock)
}

// TestSQLVerificationFindByIdempotencyKey 参数顺序 (user_id, key)。
func TestSQLVerificationFindByIdempotencyKey(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityVerificationSessionRepo(db)

	key := "verification-test-key-0001"
	mock.ExpectQuery("FROM identity_verification_sessions WHERE user_id = ? AND idempotency_key = ?").
		WithArgs(uint64(508), key).
		WillReturnError(sql.ErrNoRows)
	got, err := repo.FindByIdempotencyKey(context.Background(), 508, key)
	if err != nil {
		t.Fatalf("FindByIdempotencyKey: %v", err)
	}
	if got != nil {
		t.Errorf("无行应返回 nil，got=%+v", got)
	}
	mustMet(t, mock)
}

// TestSQLVerificationCountSubmitted COUNT 口径：排除 closed。
func TestSQLVerificationCountSubmitted(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityVerificationSessionRepo(db)

	mock.ExpectQuery("SELECT COUNT(*) FROM identity_verification_sessions WHERE user_id = ? AND status <> 'closed'").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(3)))
	n, err := repo.CountSubmitted(context.Background(), 508)
	if err != nil {
		t.Fatalf("CountSubmitted: %v", err)
	}
	if n != 3 {
		t.Errorf("count=%d，want 3", n)
	}
	mustMet(t, mock)
}

// ── 写路径 ──────────────────────────────────────────────────────────────

// TestSQLVerificationCreate 17 个参数的顺序必须与 17 列对齐，且回填 ID。
func TestSQLVerificationCreate(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityVerificationSessionRepo(db)

	key := "verification-test-key-0001"
	s := &identity.VerificationSession{
		UserID: 508, CustomerType: identity.CustomerPersonal,
		RealNameMasked: "张*丰", IDNumberMasked: "1101**********1234",
		CompanyName: "示例科技", ContactPhone: "13800000000",
		Status: identity.SessionCreated, Provider: "baidu",
		FeeCents: 0, IdempotencyKey: &key,
		CreatedAt: testTime, UpdatedAt: testTime,
	}
	mock.ExpectExec("INSERT INTO identity_verification_sessions ( user_id, customer_type, real_name_masked, id_number_masked, company_name, contact_phone, status, provider, provider_ref, redirect_url, fee_cents, invoice_id, reject_reason, idempotency_key, created_at, updated_at, finished_at ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)").
		WithArgs(
			uint64(508), "personal", "张*丰", "1101**********1234",
			"示例科技", "13800000000", "created", "baidu",
			sql.NullString{}, sql.NullString{},
			int64(0), sql.NullInt64{}, sql.NullString{},
			sql.NullString{String: key, Valid: true},
			testTime, testTime, sql.NullTime{},
		).
		WillReturnResult(sqlmock.NewResult(123, 1))

	if err := repo.Create(context.Background(), s); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if s.ID != 123 {
		t.Errorf("Create 应回填 ID，got=%d", s.ID)
	}
	mustMet(t, mock)
}

// TestSQLVerificationCreateDuplicateKey 1062 → 域幂等冲突哨兵。
func TestSQLVerificationCreateDuplicateKey(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityVerificationSessionRepo(db)

	mock.ExpectExec("INSERT INTO identity_verification_sessions").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry"})

	err := repo.Create(context.Background(), &identity.VerificationSession{
		UserID: 508, CustomerType: identity.CustomerPersonal,
		Status: identity.SessionCreated, CreatedAt: testTime, UpdatedAt: testTime,
	})
	if !errors.Is(err, identity.ErrVerificationSessionDuplicateKey) {
		t.Fatalf("err=%v，want ErrVerificationSessionDuplicateKey", err)
	}
	mustMet(t, mock)
}

// TestSQLVerificationCreateOtherError 非 1062 的写失败必须冒泡为普通错误（不误判成幂等）。
func TestSQLVerificationCreateOtherError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityVerificationSessionRepo(db)

	mock.ExpectExec("INSERT INTO identity_verification_sessions").
		WillReturnError(&mysql.MySQLError{Number: 1452, Message: "FK constraint"})

	err := repo.Create(context.Background(), &identity.VerificationSession{
		UserID: 508, CustomerType: identity.CustomerPersonal,
		Status: identity.SessionCreated, CreatedAt: testTime, UpdatedAt: testTime,
	})
	if err == nil {
		t.Fatal("必须返回错误")
	}
	if errors.Is(err, identity.ErrVerificationSessionDuplicateKey) {
		t.Fatal("非 1062 不得翻译成幂等冲突")
	}
	mustMet(t, mock)
}

// TestSQLVerificationUpdateStatus CAS 条件与 COALESCE 保留字段。
func TestSQLVerificationUpdateStatus(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityVerificationSessionRepo(db)

	mock.ExpectExec("UPDATE identity_verification_sessions SET status = ?, provider = COALESCE(?, provider), provider_ref = COALESCE(?, provider_ref), redirect_url = COALESCE(?, redirect_url), fee_cents = COALESCE(?, fee_cents), invoice_id = COALESCE(?, invoice_id), reject_reason = COALESCE(?, reject_reason), finished_at = COALESCE(?, finished_at), updated_at = ? WHERE id = ? AND user_id = ? AND status = ?").
		WithArgs(
			"closed",
			sql.NullString{}, sql.NullString{}, sql.NullString{},
			sql.NullInt64{}, sql.NullInt64{}, sql.NullString{},
			sqlmock.AnyArg(), // finished_at：终态由适配器取当前时间
			sqlmock.AnyArg(), // updated_at
			uint64(77), uint64(508), "pending",
		).
		WillReturnResult(sqlmock.NewResult(0, 1))

	rows, err := repo.UpdateStatus(context.Background(), 508, 77,
		identity.SessionPending, identity.SessionClosed, identity.VerificationSessionPatch{})
	if err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	if rows != 1 {
		t.Errorf("rows=%d，want 1", rows)
	}
	mustMet(t, mock)
}

// TestSQLVerificationUpdateStatusNonTerminal finished_at 对非终态必须为 NULL
// （COALESCE 保留原值，不会抹掉已完成会话的时间）。
func TestSQLVerificationUpdateStatusNonTerminal(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityVerificationSessionRepo(db)

	mock.ExpectExec("UPDATE identity_verification_sessions").
		WithArgs(
			"redirecting",
			sql.NullString{}, sql.NullString{}, sql.NullString{},
			sql.NullInt64{}, sql.NullInt64{}, sql.NullString{},
			sql.NullTime{}, // 非终态：finished_at 保持 NULL
			sqlmock.AnyArg(),
			uint64(77), uint64(508), "created",
		).
		WillReturnResult(sqlmock.NewResult(0, 0))

	rows, err := repo.UpdateStatus(context.Background(), 508, 77,
		identity.SessionCreated, identity.SessionRedirecting, identity.VerificationSessionPatch{})
	if err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	if rows != 0 {
		t.Errorf("rows=%d，want 0（CAS 未命中）", rows)
	}
	mustMet(t, mock)
}

// ── 收费配置 ────────────────────────────────────────────────────────────

// TestSQLVerificationFeeConfig 读启用中的认证插件。
func TestSQLVerificationFeeConfig(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityVerificationFeeRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("FROM plugin_integration_plugins p LEFT JOIN plugin_integration_plugin_configs c ON c.plugin_id = p.id WHERE p.domain = 'verification' AND p.status = 1 ORDER BY p.id DESC LIMIT 1").
		WillReturnRows(sqlmock.NewRows([]string{"plugin_key", "config_json"}).
			AddRow("baidu-verification", []byte(`{"free_attempts":2,"charge_enabled":true,"retry_fee":"12.34"}`)))

	cfg, err := repo.FeeConfig(context.Background())
	if err != nil {
		t.Fatalf("FeeConfig: %v", err)
	}
	if cfg.FeeCents != 1234 {
		t.Errorf("fee_cents=%d，want 1234（12.34 元）", cfg.FeeCents)
	}
	if cfg.FreeQuota != 2 {
		t.Errorf("free_quota=%d，want 2", cfg.FreeQuota)
	}
	if cfg.Provider != "baidu-verification" {
		t.Errorf("provider=%q", cfg.Provider)
	}
	if cfg.Currency != "CNY" {
		t.Errorf("currency=%q", cfg.Currency)
	}
	mustMet(t, mock)
}

// TestSQLVerificationFeeConfigNoPlugin 未启用插件 → 全零免费配置（不是错误）。
func TestSQLVerificationFeeConfigNoPlugin(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityVerificationFeeRepo(db)

	mock.ExpectQuery("FROM plugin_integration_plugins p").
		WillReturnError(sql.ErrNoRows)

	cfg, err := repo.FeeConfig(context.Background())
	if err != nil {
		t.Fatalf("未启用插件不应报错：%v", err)
	}
	if cfg.FeeCents != 0 || cfg.FreeQuota != 0 || cfg.Provider != "" {
		t.Errorf("应为免费空配置：%+v", cfg)
	}
	mustMet(t, mock)
}

// TestSQLVerificationFeeConfigDBError 查询失败必须冒泡（不得静默免费）。
func TestSQLVerificationFeeConfigDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityVerificationFeeRepo(db)

	mock.ExpectQuery("FROM plugin_integration_plugins p").
		WillReturnError(errors.New("db down"))
	if _, err := repo.FeeConfig(context.Background()); err == nil {
		t.Fatal("查询失败必须冒泡")
	}
	mustMet(t, mock)
}

// TestSQLVerificationFeeConfigBadJSON 配置写坏必须报错（不得静默免费）。
func TestSQLVerificationFeeConfigBadJSON(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityVerificationFeeRepo(db)

	mock.ExpectQuery("FROM plugin_integration_plugins p").
		WillReturnRows(sqlmock.NewRows([]string{"plugin_key", "config_json"}).
			AddRow("baidu", []byte(`{not-json`)))
	if _, err := repo.FeeConfig(context.Background()); err == nil {
		t.Fatal("坏配置必须报错")
	}
	mustMet(t, mock)
}

// ── 纯函数 ──────────────────────────────────────────────────────────────

// TestParseVerificationFeeConfig 配置解析的兼容键与失败口径。
func TestParseVerificationFeeConfig(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantFee int64
		wantQ   int
		wantErr bool
	}{
		{"空配置", ``, 0, 0, false},
		{"NULL 配置", `null`, 0, 0, false},
		{"未开启收费时忽略金额", `{"amount":"99.00","free_times":3}`, 0, 3, false},
		{"开启收费-新键", `{"charge_enabled":true,"retry_fee":"12.34"}`, 1234, 0, false},
		{"开启收费-旧键", `{"charge_enabled":true,"amount":"9.9"}`, 990, 0, false},
		{"整数元", `{"charge_enabled":true,"retry_fee":10}`, 1000, 0, false},
		{"free_attempts 优先于 free_times", `{"free_attempts":5,"free_times":9}`, 0, 5, false},
		{"三位小数拒绝", `{"charge_enabled":true,"retry_fee":"1.234"}`, 0, 0, true},
		{"负金额拒绝", `{"charge_enabled":true,"retry_fee":"-1"}`, 0, 0, true},
		{"负免费次数拒绝", `{"free_attempts":-1}`, 0, 0, true},
		{"非 JSON 对象拒绝", `[1,2]`, 0, 0, true},
		{"坏 JSON 拒绝", `{oops`, 0, 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := parseVerificationFeeConfig([]byte(c.raw))
			if c.wantErr {
				if err == nil {
					t.Fatalf("必须报错，got=%+v", cfg)
				}
				return
			}
			if err != nil {
				t.Fatalf("意外错误：%v", err)
			}
			if cfg.FeeCents != c.wantFee || cfg.FreeQuota != c.wantQ {
				t.Errorf("cfg=%+v，want fee=%d free=%d", cfg, c.wantFee, c.wantQ)
			}
		})
	}
}

// TestYuanToCents 元 → 分的精确换算（禁 float64）。
func TestYuanToCents(t *testing.T) {
	cases := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{"0", 0, false},
		{"12", 1200, false},
		{"12.3", 1230, false},
		{"12.34", 1234, false},
		{"0.01", 1, false},
		{"-1.50", -150, false},
		{"12.345", 0, true},
		{"abc", 0, true},
		{"", 0, false},
		{"99999999999999999999", 0, true},
	}
	for _, c := range cases {
		got, err := yuanToCents(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("yuanToCents(%q) 应报错，got=%d", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("yuanToCents(%q): %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("yuanToCents(%q)=%d，want %d", c.in, got, c.want)
		}
	}
}

// TestNullFromPtr 指针 ↔ NULL 的往返。
func TestNullFromPtr(t *testing.T) {
	if v := nullStringFromPtr(nil); v.Valid {
		t.Error("nil 应映射为 NULL")
	}
	s := "x"
	if v := nullStringFromPtr(&s); !v.Valid || v.String != "x" {
		t.Errorf("非 nil 映射错误：%+v", v)
	}
	if v := nullUint64FromPtr(nil); v.Valid {
		t.Error("nil 应映射为 NULL")
	}
	n := uint64(9)
	if v := nullUint64FromPtr(&n); !v.Valid || v.Int64 != 9 {
		t.Errorf("非 nil 映射错误：%+v", v)
	}
	if v := nullInt64FromPtr(nil); v.Valid {
		t.Error("nil 应映射为 NULL")
	}
	neg := int64(-5)
	if v := nullInt64FromPtr(&neg); !v.Valid || v.Int64 != -5 {
		t.Errorf("负值映射错误：%+v", v)
	}
	if v := nullTimeFromPtr(nil); v.Valid {
		t.Error("nil 应映射为 NULL")
	}
	now := time.Now().UTC()
	if v := nullTimeFromPtr(&now); !v.Valid || !v.Time.Equal(now) {
		t.Errorf("时间映射错误：%+v", v)
	}
}

// TestVerificationSessionRepoZeroIDs 0 ID 不触库（防御性短路）。
func TestVerificationSessionRepoZeroIDs(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityVerificationSessionRepo(db)
	ctx := context.Background()

	if _, err := repo.GetByUserAndID(ctx, 0, 1); !errors.Is(err, identity.ErrVerificationSessionNotFound) {
		t.Errorf("userID=0 应返回不存在，got=%v", err)
	}
	if _, err := repo.GetByUserAndID(ctx, 1, 0); !errors.Is(err, identity.ErrVerificationSessionNotFound) {
		t.Errorf("sessionID=0 应返回不存在，got=%v", err)
	}
	if got, err := repo.LatestByUser(ctx, 0); err != nil || got != nil {
		t.Errorf("LatestByUser(0)=(%+v, %v)，want (nil, nil)", got, err)
	}
	if got, err := repo.FindActiveByUser(ctx, 0); err != nil || got != nil {
		t.Errorf("FindActiveByUser(0)=(%+v, %v)，want (nil, nil)", got, err)
	}
	if got, err := repo.FindByIdempotencyKey(ctx, 508, ""); err != nil || got != nil {
		t.Errorf("空幂等键应返回 (nil, nil)，got=(%+v, %v)", got, err)
	}
	if n, err := repo.CountSubmitted(ctx, 0); err != nil || n != 0 {
		t.Errorf("CountSubmitted(0)=(%d, %v)，want (0, nil)", n, err)
	}
	if rows, err := repo.UpdateStatus(ctx, 0, 1, "", "", identity.VerificationSessionPatch{}); err != nil || rows != 0 {
		t.Errorf("UpdateStatus(0)=(%d, %v)，want (0, nil)", rows, err)
	}
	mustMet(t, mock) // 没有任何 SQL 被执行
}

// TestSQLVerificationIdentityColumnDrift 列清单必须是 18 列且与 INSERT 的 17 列区分。
func TestSQLVerificationIdentityColumnDrift(t *testing.T) {
	if n := len(strings.Split(verificationSessionColumns, ",")); n != 18 {
		t.Errorf("SELECT 列数=%d，want 18", n)
	}
	// UPDATE 的 SET 字段数必须与 COALESCE 语义一致：9 个 SET + 3 个 WHERE 条件。
	placeholders := strings.Count(verificationUpdateSessionStatusSQL, "?")
	if placeholders != 12 {
		t.Errorf("UPDATE 占位符=%d，want 12（8 SET + updated_at + 3 WHERE）", placeholders)
	}
	insertPlaceholders := strings.Count(verificationInsertSessionSQL, "?")
	if insertPlaceholders != 17 {
		t.Errorf("INSERT 占位符=%d，want 17", insertPlaceholders)
	}
}
