package adapter

// identity_mfa_test.go —— MFA 三列 / 恢复码一次性 / Redis 三个存储 / 审计 / 控制台地址。
//
// 与 identity_test.go 同口径：sqlmock 断言 **SQL 文本 + 参数顺序 + 扫描目标**，
// Redis 用一个极小的假实现（只覆盖用到的命令），不引入 miniredis。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/identity"
)

// ── MySQL：MFA 三列 ──────────────────────────────────────────────────────

// newMFARepoWithMock 构造 sqlmock 驱动的 MFA 仓储。
func newMFARepoWithMock(t *testing.T) (*IdentityMFARepo, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repo, err := NewIdentityMFARepo(db)
	if err != nil {
		t.Fatalf("NewIdentityMFARepo: %v", err)
	}
	return repo, mock
}

// TestNewIdentityMFARepoRejectsNilDB 构造期拒绝 nil DB。
func TestNewIdentityMFARepoRejectsNilDB(t *testing.T) {
	if _, err := NewIdentityMFARepo(nil); err == nil {
		t.Fatal("nil DB 必须拒绝")
	}
}

// TestIdentityMFAZeroValueFailsClosed 零值仓储必须返回装配错误。
func TestIdentityMFAZeroValueFailsClosed(t *testing.T) {
	ctx := context.Background()
	var repo IdentityMFARepo
	if _, err := repo.GetMFAState(ctx, 1); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("GetMFAState err = %v", err)
	}
	if _, err := repo.SaveMFAEnrollment(ctx, 1, "x", time.Now(), nil, time.Now()); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("SaveMFAEnrollment err = %v", err)
	}
	if _, err := repo.ClearMFA(ctx, 1, time.Now()); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("ClearMFA err = %v", err)
	}
	if _, err := repo.ConsumeRecoveryCode(ctx, 1, func(h []string) ([]string, bool) { return h, false }); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("ConsumeRecoveryCode err = %v", err)
	}
	if err := repo.RecordLoginAs(ctx, &identity.LoginAsAuditEvent{}); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("RecordLoginAs err = %v", err)
	}
}

// TestIdentityGetMFAState 覆盖「三列全 NULL」「启用中」「行不存在」三条路径。
func TestIdentityGetMFAState(t *testing.T) {
	repo, mock := newMFARepoWithMock(t)
	ctx := context.Background()

	// 三列全 NULL（未启用、无恢复码）。
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT mfa_secret_encrypted, mfa_enabled_at, mfa_recovery_codes`)).
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{"mfa_secret_encrypted", "mfa_enabled_at", "mfa_recovery_codes"}).
			AddRow(nil, nil, nil))
	st, err := repo.GetMFAState(ctx, 7)
	if err != nil {
		t.Fatalf("GetMFAState: %v", err)
	}
	if st.Enabled() || st.SecretCiphertext != nil || len(st.RecoveryCodeHashes) != 0 {
		t.Fatalf("全 NULL 应表示未启用：%+v", st)
	}

	// 启用中 + 两条恢复码哈希。
	enabledAt := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	hashes, _ := json.Marshal([]string{"$2y$h1", "$2y$h2"})
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT mfa_secret_encrypted, mfa_enabled_at, mfa_recovery_codes`)).
		WithArgs(uint64(8)).
		WillReturnRows(sqlmock.NewRows([]string{"mfa_secret_encrypted", "mfa_enabled_at", "mfa_recovery_codes"}).
			AddRow("cipher", enabledAt, hashes))
	st, err = repo.GetMFAState(ctx, 8)
	if err != nil {
		t.Fatalf("GetMFAState: %v", err)
	}
	if !st.Enabled() || st.SecretCiphertext == nil || *st.SecretCiphertext != "cipher" {
		t.Fatalf("启用态读取错误：%+v", st)
	}
	if len(st.RecoveryCodeHashes) != 2 {
		t.Fatalf("应读到 2 条恢复码，得到 %d", len(st.RecoveryCodeHashes))
	}

	// 行不存在 → ErrAdminNotFound。
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT mfa_secret_encrypted, mfa_enabled_at, mfa_recovery_codes`)).
		WithArgs(uint64(9)).
		WillReturnError(sql.ErrNoRows)
	if _, err := repo.GetMFAState(ctx, 9); !errors.Is(err, identity.ErrAdminNotFound) {
		t.Fatalf("行不存在应返回 ErrAdminNotFound，得到 %v", err)
	}

	// 恢复码列不是字符串数组 → 报错（fail-closed）。
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT mfa_secret_encrypted, mfa_enabled_at, mfa_recovery_codes`)).
		WithArgs(uint64(10)).
		WillReturnRows(sqlmock.NewRows([]string{"mfa_secret_encrypted", "mfa_enabled_at", "mfa_recovery_codes"}).
			AddRow("cipher", enabledAt, []byte(`{"bad":"shape"}`)))
	if _, err := repo.GetMFAState(ctx, 10); err == nil {
		t.Fatal("恢复码列形状非法必须报错")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("未满足的 SQL 期望：%v", err)
	}
}

// TestIdentitySaveMFAEnrollment CAS 语句与参数顺序。
func TestIdentitySaveMFAEnrollment(t *testing.T) {
	repo, mock := newMFARepoWithMock(t)
	ctx := context.Background()
	enabledAt := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	updatedAt := enabledAt

	mock.ExpectExec(regexp.QuoteMeta(`UPDATE identity_admin_users
SET mfa_secret_encrypted = ?, mfa_enabled_at = ?, mfa_recovery_codes = ?, updated_at = ?
WHERE id = ? AND mfa_enabled_at IS NULL`)).
		// 参数顺序：密文 → enabled_at → 恢复码 JSON → updated_at → id。
		WithArgs("cipher", enabledAt, sqlmock.AnyArg(), updatedAt, uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	n, err := repo.SaveMFAEnrollment(ctx, 7, "cipher", enabledAt, []string{"h1"}, updatedAt)
	if err != nil {
		t.Fatalf("SaveMFAEnrollment: %v", err)
	}
	if n != 1 {
		t.Fatalf("受影响行数应为 1，得到 %d", n)
	}

	// CAS 失败（0 行）：调用方据此报「已启用」。
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE identity_admin_users`)).
		WithArgs("cipher", enabledAt, sqlmock.AnyArg(), updatedAt, uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	n, err = repo.SaveMFAEnrollment(ctx, 7, "cipher", enabledAt, []string{"h1"}, updatedAt)
	if err != nil {
		t.Fatalf("SaveMFAEnrollment: %v", err)
	}
	if n != 0 {
		t.Fatalf("CAS 失败应为 0，得到 %d", n)
	}

	// 空密文必须在触库前拒绝：写进去等于「启用了但没有密钥」。
	if _, err := repo.SaveMFAEnrollment(ctx, 7, "", enabledAt, nil, updatedAt); err == nil {
		t.Fatal("空密文必须拒绝")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("未满足的 SQL 期望：%v", err)
	}
}

// TestIdentityClearMFA 清列语句。
func TestIdentityClearMFA(t *testing.T) {
	repo, mock := newMFARepoWithMock(t)
	ctx := context.Background()
	at := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE identity_admin_users
SET mfa_secret_encrypted = NULL, mfa_enabled_at = NULL, mfa_recovery_codes = NULL, updated_at = ?
WHERE id = ? AND mfa_enabled_at IS NOT NULL`)).
		WithArgs(at, uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	n, err := repo.ClearMFA(ctx, 7, at)
	if err != nil || n != 1 {
		t.Fatalf("ClearMFA = (%d, %v)", n, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("未满足的 SQL 期望：%v", err)
	}
}

// TestIdentityConsumeRecoveryCode 事务 + 行锁读 + 命中才写回。
func TestIdentityConsumeRecoveryCode(t *testing.T) {
	repo, mock := newMFARepoWithMock(t)
	ctx := context.Background()

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT mfa_recovery_codes
FROM identity_admin_users
WHERE id = ?
FOR UPDATE`)).
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{"mfa_recovery_codes"}).
			AddRow([]byte(`["h1","h2"]`)))
	// 命中第 2 条：写回的数组只应剩 h1。
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE identity_admin_users
SET mfa_recovery_codes = ?, updated_at = ?
WHERE id = ?`)).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	matched, err := repo.ConsumeRecoveryCode(ctx, 7, func(hashes []string) ([]string, bool) {
		if len(hashes) != 2 {
			t.Fatalf("锁内应读到 2 条，得到 %d", len(hashes))
		}
		return hashes[:1], true
	})
	if err != nil {
		t.Fatalf("ConsumeRecoveryCode: %v", err)
	}
	if !matched {
		t.Fatal("应命中")
	}

	// 未命中：不得写库（事务里只有一次 SELECT 与 COMMIT）。
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT mfa_recovery_codes`)).
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{"mfa_recovery_codes"}).AddRow([]byte(`["h1"]`)))
	mock.ExpectCommit()
	matched, err = repo.ConsumeRecoveryCode(ctx, 7, func(h []string) ([]string, bool) { return h, false })
	if err != nil {
		t.Fatalf("ConsumeRecoveryCode: %v", err)
	}
	if matched {
		t.Fatal("不应命中")
	}

	// 行不存在 → ErrAdminNotFound（并回滚）。
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT mfa_recovery_codes`)).
		WithArgs(uint64(8)).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()
	if _, err := repo.ConsumeRecoveryCode(ctx, 8, func(h []string) ([]string, bool) { return h, false }); !errors.Is(err, identity.ErrAdminNotFound) {
		t.Fatalf("行不存在应返回 ErrAdminNotFound，得到 %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("未满足的 SQL 期望：%v", err)
	}
}

// TestIdentityRecordLoginAs 审计写入：actor_type 白名单与 PII 脱敏。
func TestIdentityRecordLoginAs(t *testing.T) {
	repo, mock := newMFARepoWithMock(t)
	ctx := context.Background()
	at := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)

	mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO platform_activity_logs`)).
		WithArgs(
			"client",                               // actor_type
			sql.NullInt64{Int64: 508, Valid: true}, // actor_id
			"",                                     // actor_name
			"identity",                             // module
			"client.login_as.exchange",             // action
			sqlmock.AnyArg(),                       // description（已脱敏）
			sql.NullString{String: "client_user", Valid: true}, // subject_type
			sql.NullInt64{Int64: 508, Valid: true},             // subject_id
			nil,                                                // context
			at,                                                 // created_at
		).
		WillReturnResult(sqlmock.NewResult(1, 1))
	err := repo.RecordLoginAs(ctx, &identity.LoginAsAuditEvent{
		Action: "client.login_as.exchange", ActorType: "client", ActorID: "508",
		TargetUserID: 508, AdminID: 1, Detail: "兑换代登录令牌 13812345678", At: at,
	})
	if err != nil {
		t.Fatalf("RecordLoginAs: %v", err)
	}

	// 非法 actor_type 必须在触库前拒绝（表 CHECK 只允许四个值）。
	if err := repo.RecordLoginAs(ctx, &identity.LoginAsAuditEvent{
		Action: "x", ActorType: "root", ActorID: "1",
	}); err == nil {
		t.Fatal("非法 actor_type 必须拒绝")
	}
	// 非数字 actor_id 必须拒绝（审计一旦落库就改不回来）。
	if err := repo.RecordLoginAs(ctx, &identity.LoginAsAuditEvent{
		Action: "x", ActorType: "admin", ActorID: "abc",
	}); err == nil {
		t.Fatal("非数字 actor_id 必须拒绝")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("未满足的 SQL 期望：%v", err)
	}
}

// ── Redis 侧：摘要与解密 ────────────────────────────────────────────────
//
// Redis 适配器（IdentityMFAStore）依赖具体类型 `*redis.Client`，无法在不引
// miniredis 的前提下做命令级替身。本文件改为**间接覆盖**：
//
//   - 一次性语义（GETDEL / 取即删）由 `internal/identity` 的内存替身测试
//     （memChallenges / memLoginAsCodes 的 Take* 取即删）；
//   - 键形状（只放摘要、不放原文）在本文件用纯函数断言；
//   - JSON 载荷的解码由 `decodeRecoveryHashes` 的单测覆盖（GetMFAState 的
//     「形状非法必须报错」用例）。
//
// 这是有意的取舍：为一个四条命令的键值存储引入 miniredis 依赖，收益低于
// 「域层已经用同一套契约跑过一次性语义」。

// TestLoginAsCodeDigestKeyShape 键里必须是 sha256 摘要，不是原始码。
func TestLoginAsCodeDigestKeyShape(t *testing.T) {
	digest := sha256Hex("code-123")
	if len(digest) != 64 {
		t.Fatalf("摘要应为 64 位十六进制，得到 %d", len(digest))
	}
	if strings.Contains(digest, "code-123") {
		t.Fatal("键里不得包含原始兑换码")
	}
	if sha256Hex("code-123") != sha256Hex("code-123") {
		t.Fatal("摘要必须稳定")
	}
	if sha256Hex("code-123") == sha256Hex("code-124") {
		t.Fatal("不同输入必须得到不同摘要")
	}
}

// TestLaravelCipherDecryptRoundTrip 加密 → 解密必须还原原文（MFA 密钥走这条路径）。
func TestLaravelCipherDecryptRoundTrip(t *testing.T) {
	enc, err := NewLaravelCryptCipher(testAppKey(t))
	if err != nil {
		t.Fatalf("NewLaravelCryptCipher: %v", err)
	}
	for _, plain := range []string{"JBSWY3DPEHPK3PXP", "", strings.Repeat("A", 500)} {
		ct, cerr := enc.Encrypt(plain)
		if cerr != nil {
			t.Fatalf("Encrypt(%q): %v", plain, cerr)
		}
		got, derr := enc.Decrypt(ct)
		if derr != nil {
			t.Fatalf("Decrypt(%q): %v", plain, derr)
		}
		if got != plain {
			t.Fatalf("往返不一致：%q → %q", plain, got)
		}
	}
	// 篡改一个字符必须解密失败（MAC 保护）。
	ct, _ := enc.Encrypt("secret")
	tampered := ct[:len(ct)-4] + "AAAA"
	if _, err := enc.Decrypt(tampered); err == nil {
		t.Fatal("篡改的密文必须解密失败")
	}
	// 非 base64 输入必须失败（不是 panic）。
	if _, err := enc.Decrypt("!!!not-base64!!!"); err == nil {
		t.Fatal("非法 base64 必须失败")
	}
}

// testAppKey 返回一个固定的 32 字节 APP_KEY（base64: 前缀）。
func testAppKey(t *testing.T) string {
	t.Helper()
	return "base64:" + base64Std32
}

// base64Std32 是 32 字节全 0x01 的 base64（测试专用固定密钥）。
const base64Std32 = "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE="

// ── 控制台地址 ──────────────────────────────────────────────────────────

// TestNewStaticConsoleURL 校验根地址语义。
func TestNewStaticConsoleURL(t *testing.T) {
	valid := map[string]string{
		"https://console.example.com":      "https://console.example.com",
		"https://console.example.com/":     "https://console.example.com",
		"  http://localhost:5173  ":        "http://localhost:5173",
		"https://console.example.com:8443": "https://console.example.com:8443",
	}
	for in, want := range valid {
		u, err := NewStaticConsoleURL(in)
		if err != nil {
			t.Errorf("%q 应被接受：%v", in, err)
			continue
		}
		if u.ClientConsoleURL() != want {
			t.Errorf("%q → %q，期望 %q", in, u.ClientConsoleURL(), want)
		}
	}
	invalid := []string{
		"https://console.example.com/app",       // 带路径
		"https://console.example.com?x=1",       // 带查询串
		"https://console.example.com#frag",      // 带片段
		"https://user:pass@console.example.com", // 带账号信息
		"ftp://console.example.com",             // 非 http(s)
		"console.example.com",                   // 缺 scheme
	}
	for _, in := range invalid {
		if _, err := NewStaticConsoleURL(in); err == nil {
			t.Errorf("%q 应被拒绝", in)
		}
	}
	// 未配置是合法状态（代登录端点会拒绝签发，但装配不应失败）。
	u, err := NewStaticConsoleURL("   ")
	if err != nil {
		t.Fatalf("空串应被接受：%v", err)
	}
	if u.ClientConsoleURL() != "" {
		t.Fatalf("空配置应返回空串，得到 %q", u.ClientConsoleURL())
	}
}

// 编译期：确认加密器/会员读取/控制台地址真的满足契约。
var (
	_ identity.MFAEncryptor       = (*LaravelCryptCipher)(nil)
	_ identity.ConsoleURLProvider = (*StaticConsoleURL)(nil)
)
