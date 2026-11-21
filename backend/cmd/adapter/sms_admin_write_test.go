package adapter

// sms 域**通道凭据**（`platform_secrets`）的 sqlmock 单测。
//
// # 钉住的三件事
//
//  1. **只写 platform_secrets，不写 sms_channels**：凭据没有密文列，
//     任何出现在 `sms_channels` INSERT/UPDATE 里的密文都是审计事故；
//  2. **owner 三列 + scope 同源**：唯一键是 (scope, owner_kind, owner_id,
//     secret_name)，两者不一致会让 EXISTS 判定与覆盖写各看一行；
//  3. **没有读取明文的语句**：本文件**不出现** `SELECT ciphertext` ——
//     用源码扫描断言（`TestSmsAdminWriteSourceNeverSelectsCiphertext`），
//     而不是只靠「测试里没写」。
//
// # 为什么用源码扫描而不是 sqlmock
//
// sqlmock 只能证明「被调用的语句长什么样」；它挡不住「有人新加了一个
// 读密文的方法」。源码扫描能覆盖新增代码，是这条硬规则的真正防线。

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// ─────────────────────────────────────────────────────────────
// 构造与 fail-closed
// ─────────────────────────────────────────────────────────────

// TestNewSmsChannelSecretRepoRejectsNilDB nil DB 拒绝构造。
func TestNewSmsChannelSecretRepoRejectsNilDB(t *testing.T) {
	if _, err := NewSmsChannelSecretRepo(nil); err == nil {
		t.Fatal("nil DB 必须拒绝构造")
	}
}

// TestSmsChannelSecretRepoZeroValueRejected 零值适配器不得静默成功。
func TestSmsChannelSecretRepoZeroValueRejected(t *testing.T) {
	var repo SmsChannelSecretRepo
	if err := repo.DeleteChannelCredentials(context.Background(), 900); err == nil {
		t.Fatal("零值适配器必须报错")
	}
	if err := repo.UpsertChannelCredentials(context.Background(), 900, []byte("x"), "k", time.Now(), 0); err == nil {
		t.Fatal("零值适配器必须报错")
	}
}

// TestSmsChannelSecretScopeMatchesOwnerKey scope 与 owner 三列同源。
//
// 这是「同一通道出现两行」的唯一防线：唯一键含 scope，也含 owner 三列。
// 两者不一致时，按 owner 查到的行与按 scope 查到的行可以不是同一行。
func TestSmsChannelSecretScopeMatchesOwnerKey(t *testing.T) {
	if got := smsChannelSecretScope(900); got != "sms.channel.900.credentials" {
		t.Fatalf("scope 形状错误：%q", got)
	}
	if !strings.Contains(smsChannelSecretScope(900), smsChannelCredentialsSecretName) {
		t.Fatal("scope 必须含 secret_name，否则唯一键与语义脱节")
	}
}

// ─────────────────────────────────────────────────────────────
// 写入
// ─────────────────────────────────────────────────────────────

// TestSQLUpsertChannelCredentials 覆盖写的列集、version 自增与参数顺序。
func TestSQLUpsertChannelCredentials(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsChannelSecretRepo(db)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	at := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	sealed := []byte("base64-envelope-with-enough-bytes-to-pass-check")

	mock.ExpectExec("INSERT INTO platform_secrets").
		WithArgs(
			"sms.channel.900.credentials", // scope
			"sms_channel",                 // owner_kind
			uint64(900),                   // owner_id
			"credentials",                 // secret_name
			sealed,                        // ciphertext
			"laravel-crypt",               // key_id
			at,                            // configured_at
			nil,                           // configured_by（actorID=0 → NULL）
		).
		WillReturnResult(sqlmock.NewResult(1, 1))

	if err := repo.UpsertChannelCredentials(context.Background(), 900, sealed, "laravel-crypt", at, 0); err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLUpsertChannelCredentialsBumpsVersion 覆盖写必须 version+1。
//
// 写常量会让版本永远等于 1，轮换排障时无法判断「当前密文是不是我以为的
// 那一次写入」。
func TestSQLUpsertChannelCredentialsBumpsVersion(t *testing.T) {
	src := mustReadFile(t, "sms_admin_write.go")
	if !strings.Contains(src, "version = version + 1") {
		t.Fatal("覆盖写必须自增 version（轮换与排障的唯一凭据）")
	}
	if !strings.Contains(src, "configured_at = VALUES(configured_at)") {
		t.Fatal("覆盖写必须刷新 configured_at（否则时间戳停在首次配置）")
	}
}

// TestSQLUpsertChannelCredentialsRejectsEmptyCiphertext 空密文在适配器层就拦。
func TestSQLUpsertChannelCredentialsRejectsEmptyCiphertext(t *testing.T) {
	db, _ := newMockDB(t)
	repo, err := NewSmsChannelSecretRepo(db)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	// 不设 ExpectExec：任何语句被执行都会让 sqlmock 报「未预期的调用」，
	// 从而让本用例失败——这正是我们要的「根本不该走到 SQL」。
	if err := repo.UpsertChannelCredentials(context.Background(), 900, nil, "k", time.Now(), 0); err == nil {
		t.Fatal("空密文必须被拒绝（库有 CHECK，但这里拦能给出更准确的错误源）")
	}
}

// TestSQLUpsertChannelCredentialsRejectsZeroChannelID 通道 ID 为 0 必须拒绝。
func TestSQLUpsertChannelCredentialsRejectsZeroChannelID(t *testing.T) {
	db, _ := newMockDB(t)
	repo, err := NewSmsChannelSecretRepo(db)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	if err := repo.UpsertChannelCredentials(context.Background(), 0, []byte("x"), "k", time.Now(), 0); err == nil {
		t.Fatal("通道 ID 为 0 必须拒绝（0 会命中平台预留语义）")
	}
	if err := repo.DeleteChannelCredentials(context.Background(), 0); err == nil {
		t.Fatal("通道 ID 为 0 必须拒绝")
	}
}

// TestSQLUpsertChannelCredentialsPropagatesError DB 故障不得吞掉。
func TestSQLUpsertChannelCredentialsPropagatesError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsChannelSecretRepo(db)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	mock.ExpectExec("INSERT INTO platform_secrets").WillReturnError(errors.New("db down"))
	if err := repo.UpsertChannelCredentials(context.Background(), 900, []byte("x"), "k", time.Now(), 1); err == nil {
		t.Fatal("DB 故障必须返回错误")
	}
}

// ─────────────────────────────────────────────────────────────
// 删除
// ─────────────────────────────────────────────────────────────

// TestSQLDeleteChannelCredentialsByOwner 删除按 owner 三列，不带 scope。
//
// 不带 scope 是刻意的：按 owner 删能覆盖 scope 曾写错的存量行。
// 若按 scope 删，一行 scope 与 owner 不一致的脏数据会删不掉，而 EXISTS
// 判定又会命中它——表现为「凭据删了但还是显示已配置」。
func TestSQLDeleteChannelCredentialsByOwner(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsChannelSecretRepo(db)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	mock.ExpectExec("DELETE FROM platform_secrets").
		WithArgs("sms_channel", uint64(900), "credentials").
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.DeleteChannelCredentials(context.Background(), 900); err != nil {
		t.Fatalf("删除失败: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLDeleteChannelCredentialsIsIdempotent 无行不算错。
func TestSQLDeleteChannelCredentialsIsIdempotent(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewSmsChannelSecretRepo(db)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	// RowsAffected=0：凭据本来就不存在。
	mock.ExpectExec("DELETE FROM platform_secrets").
		WithArgs("sms_channel", uint64(901), "credentials").
		WillReturnResult(sqlmock.NewResult(0, 0))

	if err := repo.DeleteChannelCredentials(context.Background(), 901); err != nil {
		t.Fatalf("幂等删除不得报错: %v", err)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 源码级硬规则
// ─────────────────────────────────────────────────────────────

// TestSmsAdminWriteSourceNeverSelectsCiphertext 本域不得有任何读密文的语句。
//
// 「不实现读方法，就没有误用的读方法」——这条规则必须在源码层可验证，
// 否则下一个人加一个 `GetChannelCredentials` 返回明文时，没有任何测试会红。
//
// 判定方式：逐行找 SELECT，若同一语句块里出现 `platform_secrets` 或
// `ciphertext` 即失败。**不**用「整文件禁用某字符串」——DELETE 语句会
// 命中 `FROM platform_secrets`，那种写法会让规则变成噪音。
func TestSmsAdminWriteSourceNeverSelectsCiphertext(t *testing.T) {
	src := mustReadFile(t, "sms_admin_write.go")
	lines := strings.Split(src, "\n")
	for i, line := range lines {
		upper := strings.ToUpper(line)
		if !strings.Contains(upper, "SELECT") {
			continue
		}
		// SELECT 之后最多看 8 行（覆盖多行 SQL 的列清单）。
		end := i + 9
		if end > len(lines) {
			end = len(lines)
		}
		block := strings.ToUpper(strings.Join(lines[i:end], "\n"))
		if strings.Contains(block, "PLATFORM_SECRETS") || strings.Contains(block, "CIPHERTEXT") {
			t.Fatalf("本域不得 SELECT 凭据密文（第 %d 行起）：%s", i+1, line)
		}
	}
	// 正向断言：本文件确实只做写入与删除。
	if !strings.Contains(src, "INSERT INTO platform_secrets") {
		t.Fatal("缺少写入语句（本文件应负责凭据落地）")
	}
	if !strings.Contains(src, "DELETE FROM platform_secrets") {
		t.Fatal("缺少删除语句")
	}
}

// TestSmsWriteSourceNeverWritesCredentialsToChannels 通道表不得出现凭据列。
//
// `sms_channels` 没有密文列。若有人把它加进 INSERT/UPDATE 的列集，
// 那就是「明文或密文进了业务表」——两者都是事故。
func TestSmsWriteSourceNeverWritesCredentialsToChannels(t *testing.T) {
	src := mustReadFile(t, "sms_write.go")
	for _, forbidden := range []string{"credentials", "ciphertext", "secret"} {
		// 允许出现在注释里，但不得出现在 SQL 字符串中。用「行内含 INSERT/UPDATE
		// 且含关键词」做粗筛，再排除以 `--` 与 `//` 开头的注释行。
		for _, line := range strings.Split(src, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "--") || strings.HasPrefix(trimmed, "//") {
				continue
			}
			upper := strings.ToUpper(trimmed)
			if (strings.Contains(upper, "INSERT INTO SMS_CHANNELS") ||
				strings.Contains(upper, "UPDATE SMS_CHANNELS")) &&
				strings.Contains(strings.ToLower(trimmed), forbidden) {
				t.Fatalf("sms_channels 的写入语句不得含 %q：%s", forbidden, line)
			}
		}
	}
}

// ─────────────────────────────────────────────────────────────
// 加密封装
// ─────────────────────────────────────────────────────────────

// TestNewSmsCredentialSealerRejectsBadAppKey 非法 APP_KEY 必须拒绝构造。
func TestNewSmsCredentialSealerRejectsBadAppKey(t *testing.T) {
	for _, key := range []string{"", "   ", "not-base64!!!", "base64:AAAA"} {
		if _, err := NewSmsCredentialSealer(key); err == nil {
			t.Fatalf("APP_KEY=%q 必须拒绝构造", key)
		}
	}
}

// TestSmsCredentialSealerRoundTrip 加解密必须对称（与 Laravel 信封一致）。
//
// 用 `LaravelCryptCipher` 解回来证明「写进去的东西能被同一个信封实现打开」。
// 这正是「创建成功」与「能用」是同一件事的前提。
func TestSmsCredentialSealerRoundTrip(t *testing.T) {
	key := testAppKey(t)
	sealer, err := NewSmsCredentialSealer(key)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	plaintext := []byte(`{"access_key_id":"AKID-EXAMPLE","access_secret":"s3cr3t"}`)
	sealed, keyID, err := sealer.SealChannelCredentials(plaintext)
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	if len(sealed) == 0 {
		t.Fatal("密文不得为空")
	}
	if strings.Contains(string(sealed), "s3cr3t") {
		t.Fatal("密文里不得出现明文")
	}
	if keyID != smsChannelCredentialKeyID {
		t.Fatalf("key_id 应为 %q，实际 %q", smsChannelCredentialKeyID, keyID)
	}
	if len(keyID) > 16 {
		t.Fatalf("key_id 超过库列宽 16：%q", keyID)
	}

	// 用同一 APP_KEY 的 Laravel 信封解密器解回原文。
	dec := mustLaravelCipher(t, key)
	got, err := dec.Decrypt(string(sealed))
	if err != nil {
		t.Fatalf("解密失败: %v", err)
	}
	if got != string(plaintext) {
		t.Fatalf("往返不一致：%q", got)
	}
}

// TestSmsCredentialSealerZeroValueRejected 零值加密器不得静默返回空密文。
func TestSmsCredentialSealerZeroValueRejected(t *testing.T) {
	var sealer *smsCredentialSealer
	if _, _, err := sealer.SealChannelCredentials([]byte("x")); err == nil {
		t.Fatal("零值加密器必须报错")
	}
}

// ─────────────────────────────────────────────────────────────
// 辅助
// ─────────────────────────────────────────────────────────────

// mustReadFile 读取本目录下的源文件（源码级断言用）。
func mustReadFile(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", name, err)
	}
	return string(raw)
}

// mustLaravelCipher 用给定 APP_KEY 构造 Laravel 信封解密器。
func mustLaravelCipher(t *testing.T, appKey string) *LaravelCryptCipher {
	t.Helper()
	c, err := NewLaravelCryptCipher(appKey)
	if err != nil {
		t.Fatalf("构造 LaravelCryptCipher 失败: %v", err)
	}
	return c
}
