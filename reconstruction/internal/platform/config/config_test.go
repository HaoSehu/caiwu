package config

import (
	"strings"
	"testing"
	"time"
)

// setEnv 用 t.Setenv 设置一批环境变量（自动在测试结束恢复）。
func setEnv(t *testing.T, kv map[string]string) {
	t.Helper()
	for k, v := range kv {
		t.Setenv(k, v)
	}
}

// minimalEnv 是「刚好够用」的必填项集合。
func minimalEnv() map[string]string {
	return map[string]string{
		"DB_HOST":     "127.0.0.1",
		"DB_USER":     "caiwu",
		"DB_PASSWORD": "secret",
		"DB_NAME":     "caiwu",
		"REDIS_ADDR":  "127.0.0.1:6379",
		"JWT_SECRET":  "0123456789012345678901234567890123",
	}
}

func TestLoadMinimal(t *testing.T) {
	setEnv(t, minimalEnv())

	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Env != "local" {
		t.Errorf("默认 env = %q, want local", cfg.Env)
	}
	if cfg.HTTP.Addr != ":8080" {
		t.Errorf("默认 http addr = %q", cfg.HTTP.Addr)
	}
	if cfg.JWT.AccessTTL != 15*time.Minute {
		t.Errorf("默认 access ttl = %v", cfg.JWT.AccessTTL)
	}
}

// TestLoadReportsAllMissing 验证一次性报告所有缺失项（不是只报第一个）。
func TestLoadReportsAllMissing(t *testing.T) {
	// 清空必填项
	for _, k := range []string{"DB_HOST", "DB_USER", "DB_PASSWORD", "DB_NAME", "REDIS_ADDR", "JWT_SECRET"} {
		t.Setenv(k, "")
	}

	_, err := Load()
	if err == nil {
		t.Fatal("缺必填项应报错")
	}
	msg := err.Error()
	for _, k := range []string{"DB_HOST", "DB_USER", "DB_PASSWORD", "DB_NAME", "REDIS_ADDR", "JWT_SECRET"} {
		if !strings.Contains(msg, k) {
			t.Errorf("错误信息缺少 %s: %s", k, msg)
		}
	}
}

func TestLoadRejectsBadEnv(t *testing.T) {
	env := minimalEnv()
	env["APP_ENV"] = "production-ish"
	setEnv(t, env)

	if _, err := Load(); err == nil {
		t.Error("非法 APP_ENV 应被拒绝")
	}
}

func TestLoadRejectsBadLogLevel(t *testing.T) {
	env := minimalEnv()
	env["LOG_LEVEL"] = "verbose"
	setEnv(t, env)

	if _, err := Load(); err == nil {
		t.Error("非法 LOG_LEVEL 应被拒绝")
	}
}

// TestProdRequiresStrongSecret 验证 prod 下密钥强度。
func TestProdRequiresStrongSecret(t *testing.T) {
	env := minimalEnv()
	env["APP_ENV"] = "prod"
	env["JWT_SECRET"] = "short"
	setEnv(t, env)

	if _, err := Load(); err == nil {
		t.Error("prod 下过短的 JWT_SECRET 应被拒绝")
	}
}

// TestAccessTTLMustBeShorterThanRefresh 验证两个 TTL 的语义关系。
func TestAccessTTLMustBeShorterThanRefresh(t *testing.T) {
	env := minimalEnv()
	env["JWT_ACCESS_TTL"] = "10h"
	env["JWT_REFRESH_TTL"] = "1h"
	setEnv(t, env)

	if _, err := Load(); err == nil {
		t.Error("access TTL >= refresh TTL 应被拒绝")
	}
}

func TestBadDurationReported(t *testing.T) {
	env := minimalEnv()
	env["HTTP_READ_TIMEOUT"] = "15" // 缺单位
	setEnv(t, env)

	_, err := Load()
	if err == nil {
		t.Fatal("非法时长应报错")
	}
	if !strings.Contains(err.Error(), "HTTP_READ_TIMEOUT") {
		t.Errorf("错误信息应指明字段: %s", err)
	}
}

// TestStringRedactsSecrets 验证脱敏输出。
// 这是硬要求：密钥不得进日志。
func TestStringRedactsSecrets(t *testing.T) {
	env := minimalEnv()
	env["DB_PASSWORD"] = "super-secret-db-pass"
	env["JWT_SECRET"] = "super-secret-jwt-key-0123456789abcdef"
	env["REDIS_PASSWORD"] = "super-secret-redis-pass"
	setEnv(t, env)

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	s := cfg.String()

	for _, secret := range []string{"super-secret-db-pass", "super-secret-jwt-key", "super-secret-redis-pass"} {
		if strings.Contains(s, secret) {
			t.Errorf("String() 泄露了密钥 %q: %s", secret, s)
		}
	}
}

// TestDSN 验证 DSN 的关键参数。
func TestDSN(t *testing.T) {
	cfg := DBConfig{Host: "db", Port: 3306, User: "u", Password: "p", Name: "n"}
	dsn := cfg.DSN()

	if !strings.Contains(dsn, "parseTime=true") {
		t.Error("DSN 必须含 parseTime=true（否则时间变字节串）")
	}
	if !strings.Contains(dsn, "loc=UTC") {
		t.Error("DSN 必须含 loc=UTC")
	}
	if !strings.Contains(dsn, "charset=utf8mb4") {
		t.Error("DSN 必须含 utf8mb4")
	}
}
