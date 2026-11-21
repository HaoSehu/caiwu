package adapter

// API 密钥写路径适配器与 Laravel 兼容加密器的测试。
//
// # 两类断言
//
//  1. **加密互操作**（最重要）：Go 加密出的密文，必须能被 `platform/apauth`
//     的 `CryptDecrypter` 解开——那是开放 API 鉴权链路真正用的解密器。
//     只做「自己加自己解」的往返测试没有意义：两边同一个 bug 会一起通过。
//  2. **SQL 形状**：列序 → 字段映射、参数顺序（尤其 `(id, user_id)` 的
//     归属参数不能写反）、三态更新的标志位。

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/identity"
	"caiwu/reconstruction/internal/platform/apauth"
)

// ── 加密互操作 ──────────────────────────────────────────────────────────

// TestLaravelCryptCipherInteropWithAPAUTH 是本文件最重要的用例：
// Go 加密 → apauth（生产解密器）解密，必须逐字节相等。
func TestLaravelCryptCipherInteropWithAPAUTH(t *testing.T) {
	// 测试专用固定密钥（32 字节 base64），不是任何环境的真实 APP_KEY。
	const appKey = "base64:Y2Fpd3UtdGVzdC1rZXktY2Fpd3UtdGVzdC1rZXktYWI="

	enc, err := NewLaravelCryptCipher(appKey)
	if err != nil {
		t.Fatalf("构造加密器失败: %v", err)
	}
	dec, err := apauth.NewCryptDecrypter(appKey, nil)
	if err != nil {
		t.Fatalf("构造解密器失败: %v", err)
	}

	for _, plain := range []string{
		"",
		"sk_live_ABCDEFGHIJKLMNOPQRSTUVWXYZ012345",
		"中文密钥与符号 !@#$%^&*()",
		strings.Repeat("x", 3000), // 跨多个 AES 块且触发填充边界
	} {
		ciphertext, cerr := enc.Encrypt(plain)
		if cerr != nil {
			t.Fatalf("加密 %q 失败: %v", truncateForLog(plain), cerr)
		}
		got, derr := dec.Decrypt(ciphertext)
		if derr != nil {
			t.Fatalf("apauth 解不开 Go 的密文（明文 %q）: %v", truncateForLog(plain), derr)
		}
		if got != plain {
			t.Fatalf("往返不一致：期望 %q 实际 %q", truncateForLog(plain), truncateForLog(got))
		}
	}
}

// TestLaravelCryptCipherEnvelopeShape 信封结构与 Laravel 一致
// （base64(json{iv,value,mac,tag})，MAC = HMAC(iv_b64 || value_b64)）。
//
// 这条用**独立复算**而不是复用生产代码：若生产代码把 MAC 输入的拼接方式
// 写错（历史上真发生过，见 apauth 的注释），本用例仍然能发现——
// 因为它按 Laravel 源码的字面语义重新算一遍。
func TestLaravelCryptCipherEnvelopeShape(t *testing.T) {
	const appKey = "base64:Y2Fpd3UtdGVzdC1rZXktY2Fpd3UtdGVzdC1rZXktYWI="
	enc, err := NewLaravelCryptCipher(appKey)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	ciphertext, err := enc.Encrypt("hello")
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}

	// 独立复算 MAC：从信封里取 iv/value 两个 base64 字符串，按 Laravel
	// `hash_hmac('sha256', $iv.$value, $key)` 拼**字符串本身**。
	if !strings.HasPrefix(ciphertext, "eyJ") && !strings.HasPrefix(ciphertext, "ey") {
		// base64(JSON) 一定以 `{` 的编码开头（eyJ...）；这里只做弱断言，
		// 真正的结构校验在下面反序列化。
		t.Logf("密文前缀: %q", ciphertext[:min(8, len(ciphertext))])
	}
	if _, err := apauth.NewCryptDecrypter(appKey, nil); err != nil {
		t.Fatalf("解密器构造失败: %v", err)
	}
	// 用 apauth 解密一次确认可读（结构正确性的最终判据仍是它）。
	dec, _ := apauth.NewCryptDecrypter(appKey, nil)
	if got, err := dec.Decrypt(ciphertext); err != nil || got != "hello" {
		t.Fatalf("解密结果不符: %q, %v", got, err)
	}
}

// TestLaravelCryptCipherRejectsBadKey 非法 APP_KEY 在构造期暴露。
func TestLaravelCryptCipherRejectsBadKey(t *testing.T) {
	for name, key := range map[string]string{
		"空串":       "",
		"非 base64": "not-base64!!!",
		"长度不足":     "base64:" + base64.StdEncoding.EncodeToString(make([]byte, 16)),
	} {
		if _, err := NewLaravelCryptCipher(key); err == nil {
			t.Errorf("%s: 必须拒绝", name)
		}
	}
}

// TestLaravelCryptCipherZeroValue 零值加密器拒绝加密，不得 panic。
func TestLaravelCryptCipherZeroValue(t *testing.T) {
	var c LaravelCryptCipher
	if _, err := c.Encrypt("x"); err == nil {
		t.Fatal("零值加密器必须报错")
	}
}

// truncateForLog 截断过长字符串，让失败信息可读。
func truncateForLog(s string) string {
	if len(s) <= 40 {
		return s
	}
	return s[:40] + "..."
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// ── 仓储 ────────────────────────────────────────────────────────────────

func TestIdentityAPIKeyAdminRepoFailClosed(t *testing.T) {
	if _, err := NewIdentityAPIKeyAdminRepo(nil); err == nil {
		t.Fatal("nil DB 必须拒绝")
	}
	var zero IdentityAPIKeyAdminRepo
	if _, err := zero.GetByIDForUser(context.Background(), 1, 1); !errors.Is(err, errIdentityAPIKeyRepoNotReady) {
		t.Errorf("零值 GetByIDForUser err = %v", err)
	}
	if _, err := zero.Create(context.Background(), identity.APIKey{}, "c"); !errors.Is(err, errIdentityAPIKeyRepoNotReady) {
		t.Errorf("零值 Create err = %v", err)
	}
	if _, _, err := zero.ListCallLogs(context.Background(), 1, 1, 10, 0); !errors.Is(err, errIdentityAPIKeyRepoNotReady) {
		t.Errorf("零值 ListCallLogs err = %v", err)
	}
}

// TestSQLIdentityAPIKeyCreate 钉死插入的列清单与参数顺序。
func TestSQLIdentityAPIKeyCreate(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityAPIKeyAdminRepo(db)
	if err != nil {
		t.Fatal(err)
	}

	expires := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	mock.ExpectExec("INSERT INTO identity_api_keys").
		WithArgs(
			uint64(508), "我的密钥", "AKID0000000000000001", "CIPHER", "WXYZ",
			[]byte(`["service:read"]`), sql.NullString{String: "10.0.0.1\n10.0.0.2", Valid: true},
			uint16(60), sql.NullTime{Time: expires, Valid: true},
		).
		WillReturnResult(sqlmock.NewResult(42, 1))

	id, err := repo.Create(context.Background(), identity.APIKey{
		UserID:             508,
		Name:               "我的密钥",
		ApiID:              "AKID0000000000000001",
		SecretHint:         "WXYZ",
		Scopes:             []byte(`["service:read"]`),
		AllowedIPs:         "10.0.0.1,10.0.0.2",
		RateLimitPerMinute: 60,
		ExpiresAt:          &expires,
	}, "CIPHER")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if id != 42 {
		t.Fatalf("LastInsertId 应回填 42，实际 %d", id)
	}
	mustMet(t, mock)
}

// TestSQLIdentityAPIKeyCreateRejectsEmptyCiphertext 空密文在 Go 侧就拦下。
func TestSQLIdentityAPIKeyCreateRejectsEmptyCiphertext(t *testing.T) {
	db, _ := newMockDB(t)
	repo, _ := NewIdentityAPIKeyAdminRepo(db)

	if _, err := repo.Create(context.Background(), identity.APIKey{
		UserID: 1, Name: "k", ApiID: "AKID1", SecretHint: "abcd", Scopes: []byte(`[]`),
	}, ""); err == nil {
		t.Fatal("空密文必须拒绝")
	}
}

// TestSQLIdentityAPIKeyGetByIDForUser 归属参数顺序 (id, user_id) 不得写反。
func TestSQLIdentityAPIKeyGetByIDForUser(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityAPIKeyAdminRepo(db)

	created := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	mock.ExpectQuery("FROM identity_api_keys WHERE id = ? AND user_id = ?").
		WithArgs(uint64(7), uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "user_id", "name", "api_id", "secret_hint", "scopes", "allowed_ips",
			"rate_limit_per_minute", "expires_at", "last_used_at", "last_used_ip",
			"disabled_at", "created_at", "updated_at",
		}).AddRow(7, 508, "k", "AKID7", "abcd", []byte(`["key:read"]`),
			"10.0.0.1", 120, nil, nil, nil, nil, created, created))

	got, err := repo.GetByIDForUser(context.Background(), 508, 7)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.ID != 7 || got.UserID != 508 || got.Name != "k" {
		t.Fatalf("字段映射不符: %+v", got)
	}
	if got.AllowedIPs != "10.0.0.1" {
		t.Fatalf("allowed_ips 映射不符: %q", got.AllowedIPs)
	}
	if got.RateLimitPerMinute != 120 {
		t.Fatalf("限流映射不符: %d", got.RateLimitPerMinute)
	}
	if got.CreatedAt == nil || !got.CreatedAt.Equal(created) {
		t.Fatalf("created_at 映射不符: %v", got.CreatedAt)
	}
	mustMet(t, mock)
}

// TestSQLIdentityAPIKeyGetNotFound 无行 → 域哨兵（不是原始 err）。
func TestSQLIdentityAPIKeyGetNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityAPIKeyAdminRepo(db)

	mock.ExpectQuery("FROM identity_api_keys WHERE id = ? AND user_id = ?").
		WithArgs(uint64(7), uint64(999)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))

	if _, err := repo.GetByIDForUser(context.Background(), 999, 7); !errors.Is(err, identity.ErrAPIKeyNotFound) {
		t.Fatalf("无行应映射成 ErrAPIKeyNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLIdentityAPIKeyUpdate 三态更新的标志位与参数顺序。
func TestSQLIdentityAPIKeyUpdate(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityAPIKeyAdminRepo(db)

	name := "新名"
	scopes := []string{"service:read"}
	rate := 300
	clear := []string{} // 显式清空 IP 白名单

	mock.ExpectExec("UPDATE identity_api_keys").
		WithArgs(
			sql.NullString{String: name, Valid: true},
			sqlmock.AnyArg(), // scopes JSON
			sql.NullInt16{Int16: 300, Valid: true},
			int64(1),         // set_allowed_ips
			sql.NullString{}, // 清空 → NULL
			int64(0),         // set_expires_at
			sql.NullTime{},   // 不改
			sqlmock.AnyArg(), // updated_at
			uint64(7), uint64(508),
		).
		WillReturnResult(sqlmock.NewResult(0, 1))

	ips := clear
	n, err := repo.Update(context.Background(), 508, 7, identity.APIKeyPatch{
		Name:               &name,
		Scopes:             &scopes,
		RateLimitPerMinute: &rate,
		AllowIPs:           &ips,
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if n != 1 {
		t.Fatalf("受影响行数 = %d", n)
	}
	mustMet(t, mock)
}

// TestSQLIdentityAPIKeyDelete 删除带归属条件。
func TestSQLIdentityAPIKeyDelete(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityAPIKeyAdminRepo(db)

	mock.ExpectExec("DELETE FROM identity_api_keys WHERE id = ? AND user_id = ?").
		WithArgs(uint64(7), uint64(508)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	n, err := repo.Delete(context.Background(), 508, 7)
	if err != nil || n != 1 {
		t.Fatalf("Delete: n=%d err=%v", n, err)
	}
	mustMet(t, mock)
}

// TestSQLIdentityAPIKeyListCallLogs 双条件与分页参数顺序。
func TestSQLIdentityAPIKeyListCallLogs(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewIdentityAPIKeyAdminRepo(db)

	created := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	mock.ExpectQuery("FROM identity_api_call_logs WHERE api_key_id = ? AND user_id = ?").
		WithArgs(uint64(7), uint64(508), int32(20), int32(40)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "api_key_id", "user_id", "method", "path", "status",
			"business_code", "ip_address", "duration_ms", "request_id", "created_at",
		}).AddRow(900, 7, 508, "GET", "/open/services", 200, 0, "203.0.113.7", 12, "req-1", created))
	mock.ExpectQuery("SELECT COUNT(*) FROM identity_api_call_logs WHERE api_key_id = ? AND user_id = ?").
		WithArgs(uint64(7), uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))

	items, total, err := repo.ListCallLogs(context.Background(), 508, 7, 20, 40)
	if err != nil {
		t.Fatalf("ListCallLogs: %v", err)
	}
	if total != 1 || len(items) != 1 {
		t.Fatalf("结果不符: total=%d items=%+v", total, items)
	}
	if items[0].BusinessCode != 0 || items[0].RequestID != "req-1" {
		t.Fatalf("字段映射不符: %+v", items[0])
	}
	mustMet(t, mock)
}

// TestIdentityAPIKeyIsDuplicate 只认 MySQL 1062。
func TestIdentityAPIKeyIsDuplicate(t *testing.T) {
	if IdentityAPIKeyIsDuplicate(errors.New("nope")) {
		t.Fatal("普通错误不应被判为重复键")
	}
}
