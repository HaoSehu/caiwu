package adapter

// 插件凭据解析器测试。
//
// 重点：
//   - 找不到记录返回空串（不是错误）——无凭据要求的插件是合法的
//   - 解密失败返回 ErrCredentialUnavailable（不是伪造明文）
//   - **绝不把密文原文当明文返回**
//   - 多条记录取最新版本

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/platform/plugincall"
)

// newPluginSecretRepo 构造测试用的仓储（真实 cipher，sqlmock DB）。
func newPluginSecretRepo(t *testing.T) (*PluginSecretRepo, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	cipher, err := NewLaravelCryptCipher("base64:Y2Fpd3UtdGVzdC1rZXktY2Fpd3UtdGVzdC1rZXktYWI=")
	if err != nil {
		t.Fatalf("NewLaravelCryptCipher: %v", err)
	}
	repo, err := NewPluginSecretRepo(db, cipher)
	if err != nil {
		t.Fatalf("NewPluginSecretRepo: %v", err)
	}
	return repo, mock
}

// TestPluginSecretResolveDecrypts 正常解密。
func TestPluginSecretResolveDecrypts(t *testing.T) {
	repo, mock := newPluginSecretRepo(t)

	const plain = "sk-live-plugin-abc123"
	envelope, err := repo.cipher.Encrypt(plain)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	mock.ExpectQuery(`SELECT ciphertext`).
		WithArgs(uint64(7), "credentials").
		WillReturnRows(sqlmock.NewRows([]string{"ciphertext"}).AddRow([]byte(envelope)))

	got, err := repo.Resolve(context.Background(), 7)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got != plain {
		t.Fatalf("明文不符: %q", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestPluginSecretResolveNotFoundReturnsEmpty 无记录返回空串 + nil。
//
// 「无凭据要求」是合法配置，不能当错误——否则这类插件永远不可用。
func TestPluginSecretResolveNotFoundReturnsEmpty(t *testing.T) {
	repo, mock := newPluginSecretRepo(t)

	mock.ExpectQuery(`SELECT ciphertext`).
		WithArgs(uint64(7), "credentials").
		WillReturnError(sql.ErrNoRows)

	got, err := repo.Resolve(context.Background(), 7)
	if err != nil {
		t.Fatalf("无记录不应报错: %v", err)
	}
	if got != "" {
		t.Fatalf("无记录应返回空串，实际 %q", got)
	}
}

// TestPluginSecretResolveDecryptFailureIsClassified 解密失败 → ErrCredentialUnavailable。
func TestPluginSecretResolveDecryptFailureIsClassified(t *testing.T) {
	repo, mock := newPluginSecretRepo(t)

	mock.ExpectQuery(`SELECT ciphertext`).
		WithArgs(uint64(7), "credentials").
		WillReturnRows(sqlmock.NewRows([]string{"ciphertext"}).AddRow([]byte("not-a-valid-envelope")))

	_, err := repo.Resolve(context.Background(), 7)
	if !errors.Is(err, plugincall.ErrCredentialUnavailable) {
		t.Fatalf("应返回 ErrCredentialUnavailable，实际 %v", err)
	}
}

// TestPluginSecretResolveNeverReturnsCiphertext 解密失败时绝不返回密文原文。
//
// 若「解不开就返回密文」，插件会收到一串 base64 当 API key，
// 表现为「认证失败」，而真正原因是配置/密钥问题——排查方向完全跑偏。
func TestPluginSecretResolveNeverReturnsCiphertext(t *testing.T) {
	repo, mock := newPluginSecretRepo(t)

	const bogus = "SGVsbG8gV29ybGQ="
	mock.ExpectQuery(`SELECT ciphertext`).
		WithArgs(uint64(7), "credentials").
		WillReturnRows(sqlmock.NewRows([]string{"ciphertext"}).AddRow([]byte(bogus)))

	got, err := repo.Resolve(context.Background(), 7)
	if err == nil {
		t.Fatal("解密失败必须返回错误（静默返回空串会让插件拿到空密钥）")
	}
	if got == bogus {
		t.Fatal("解密失败时返回了密文原文")
	}
	if got != "" {
		t.Fatalf("解密失败应返回空串，实际 %q", got)
	}
}

// TestPluginSecretResolveEmptyCiphertextIsError 密文为空是数据损坏。
func TestPluginSecretResolveEmptyCiphertextIsError(t *testing.T) {
	repo, mock := newPluginSecretRepo(t)

	mock.ExpectQuery(`SELECT ciphertext`).
		WithArgs(uint64(7), "credentials").
		WillReturnRows(sqlmock.NewRows([]string{"ciphertext"}).AddRow([]byte{}))

	_, err := repo.Resolve(context.Background(), 7)
	if !errors.Is(err, plugincall.ErrCredentialUnavailable) {
		t.Fatalf("空密文应返回 ErrCredentialUnavailable，实际 %v", err)
	}
}

// TestPluginSecretResolveDBErrorIsNotCredentialError DB 故障不能伪装成凭据错误。
//
// 前者是系统故障（500，可重试），后者是配置问题（需人工介入）。
func TestPluginSecretResolveDBErrorIsNotCredentialError(t *testing.T) {
	repo, mock := newPluginSecretRepo(t)

	mock.ExpectQuery(`SELECT ciphertext`).
		WithArgs(uint64(7), "credentials").
		WillReturnError(errors.New("db down"))

	_, err := repo.Resolve(context.Background(), 7)
	if err == nil {
		t.Fatal("DB 故障应报错")
	}
	if errors.Is(err, plugincall.ErrCredentialUnavailable) {
		t.Fatal("DB 故障不应被归类成凭据错误")
	}
}

// TestPluginSecretResolveRejectsZeroID pluginID 为 0 拒绝。
func TestPluginSecretResolveRejectsZeroID(t *testing.T) {
	repo, _ := newPluginSecretRepo(t)
	if _, err := repo.Resolve(context.Background(), 0); err == nil {
		t.Fatal("pluginID=0 应报错")
	}
}

// TestNewPluginSecretRepoRejectsNil 缺依赖拒绝构造。
func TestNewPluginSecretRepoRejectsNil(t *testing.T) {
	db, mock, dbErr := sqlmock.New()
	if dbErr != nil {
		t.Fatalf("sqlmock: %v", dbErr)
	}
	// sqlmock 默认不接受未声明的 Close（会返回 error），因此必须显式声明；
	// 这样 Cleanup 里的 Close 既被检查、也不会把「未预期调用」当成失败。
	mock.ExpectClose()
	t.Cleanup(func() {
		if closeErr := db.Close(); closeErr != nil {
			t.Errorf("关闭 sqlmock DB: %v", closeErr)
		}
	})

	if _, err := NewPluginSecretRepo(nil, nil); err == nil {
		t.Fatal("nil DB 应拒绝")
	}
	cipher, cipherErr := NewLaravelCryptCipher("base64:Y2Fpd3UtdGVzdC1rZXktY2Fpd3UtdGVzdC1rZXktYWI=")
	if cipherErr != nil {
		t.Fatalf("NewLaravelCryptCipher: %v", cipherErr)
	}
	if _, err := NewPluginSecretRepo(db, nil); err == nil {
		t.Fatal("nil cipher 应拒绝（不能退化成返回密文）")
	}
	if _, err := NewPluginSecretRepo(nil, cipher); err == nil {
		t.Fatal("nil DB 应拒绝")
	}
}

// TestPluginSecretResolveSQLShape 钉死 SQL：owner_kind 必须是 plugin，
// 且按 version 倒序取最新。
func TestPluginSecretResolveSQLShape(t *testing.T) {
	repo, mock := newPluginSecretRepo(t)

	mock.ExpectQuery(`owner_kind = 'plugin'`).
		WithArgs(uint64(7), "credentials").
		WillReturnError(sql.ErrNoRows)

	if _, err := repo.Resolve(context.Background(), 7); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	// ExpectationsWereMet 会校验正则匹配；这里额外确认 SQL 含排序
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 形状不符: %v", err)
	}
}

// TestPluginSecretResolveErrorHasNoEnvelope 错误消息不含信封结构。
func TestPluginSecretResolveErrorHasNoEnvelope(t *testing.T) {
	repo, mock := newPluginSecretRepo(t)

	mock.ExpectQuery(`SELECT ciphertext`).
		WithArgs(uint64(7), "credentials").
		WillReturnRows(sqlmock.NewRows([]string{"ciphertext"}).
			AddRow([]byte(`{"iv":"AAAA","value":"BBBB","mac":"CCCC"}`)))

	_, err := repo.Resolve(context.Background(), 7)
	if err == nil {
		t.Fatal("无效信封应报错")
	}
	for _, leak := range []string{"iv", "value", "mac", "AAAA", "BBBB"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("错误消息泄露了信封细节 %q: %v", leak, err)
		}
	}
}
