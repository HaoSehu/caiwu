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
		// API 角色现在要求显式 APP_ENV（缺省会静默跳过 prod 相关的安全校验）。
		"APP_ENV":     "local",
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
	// 默认只监听回环：部署架构是 nginx → 127.0.0.1:8080。
	// 默认 0.0.0.0 会让 env 漏写时把 /metrics 与 API 直接暴露到公网网卡。
	if cfg.HTTP.Addr != "127.0.0.1:8080" {
		t.Errorf("默认 http addr = %q, want 127.0.0.1:8080（fail-closed 回环）", cfg.HTTP.Addr)
	}
	if cfg.HTTP.ReadHeaderTimeout <= 0 || cfg.HTTP.IdleTimeout <= 0 {
		t.Errorf("必须给 ReadHeaderTimeout/IdleTimeout 默认值，当前 %v/%v",
			cfg.HTTP.ReadHeaderTimeout, cfg.HTTP.IdleTimeout)
	}
	if cfg.JWT.AccessTTL != 15*time.Minute {
		t.Errorf("默认 access ttl = %v", cfg.JWT.AccessTTL)
	}
}

// TestLoadReportsAllMissing 验证一次性报告所有缺失项（不是只报第一个）。
//
// api 在 local 不要求 REDIS_ADDR（用进程内吊销列表），
// 恒定要求的只有 DB_* 与 JWT_SECRET；prod 的 Redis 强校验由
// TestProdRequiresValidRedisAddr 覆盖。
func TestLoadReportsAllMissing(t *testing.T) {
	for _, k := range []string{"DB_HOST", "DB_USER", "DB_PASSWORD", "DB_NAME", "REDIS_ADDR", "JWT_SECRET"} {
		t.Setenv(k, "")
	}

	_, err := Load()
	if err == nil {
		t.Fatal("缺必填项应报错")
	}
	msg := err.Error()
	for _, k := range []string{"DB_HOST", "DB_USER", "DB_PASSWORD", "DB_NAME", "JWT_SECRET"} {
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

// TestProdRequiresValidRedisAddr 锁定「prod 的 Redis 地址必须是 host:port」。
//
// prod 的令牌吊销落在 Redis：地址不可解析时必须在配置阶段失败，
// 否则错误会推迟到鉴权装配，看起来像「代码漏接 Revoker」。
func TestProdRequiresValidRedisAddr(t *testing.T) {
	base := func() map[string]string {
		env := minimalEnv()
		env["APP_ENV"] = "prod"
		return env
	}

	t.Run("合法地址通过", func(t *testing.T) {
		env := base()
		env["REDIS_ADDR"] = "redis.internal:6379"
		setEnv(t, env)
		if _, err := Load(); err != nil {
			t.Fatalf("合法 REDIS_ADDR 不应报错: %v", err)
		}
	})

	for _, tc := range []struct{ name, addr, want string }{
		{"缺端口", "redis.internal", "host:port"},
		{"缺主机", ":6379", "host:port"},
		{"端口非数字", "redis.internal:abc", "端口非法"},
		{"端口越界", "redis.internal:70000", "端口非法"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := base()
			env["REDIS_ADDR"] = tc.addr
			setEnv(t, env)
			_, err := Load()
			if err == nil {
				t.Fatalf("prod 下 REDIS_ADDR=%q 应被拒绝", tc.addr)
			}
			if !strings.Contains(err.Error(), "REDIS_ADDR") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("错误信息应指明 REDIS_ADDR 与 %q: %v", tc.want, err)
			}
		})
	}
}

// TestNonProdToleratesLooseRedisAddr 非 prod 不校验 Redis 地址格式：
// 本地用进程内吊销列表，不该被一个不规范的地址拖住启动。
func TestNonProdToleratesLooseRedisAddr(t *testing.T) {
	env := minimalEnv()
	env["REDIS_ADDR"] = "not-a-host-port"
	setEnv(t, env)
	if _, err := Load(); err != nil {
		t.Fatalf("local 不应校验 REDIS_ADDR 格式: %v", err)
	}
}

// TestDSNEnablesMultiStatements 迁移 DSN 必须带 multiStatements=true。
//
// 业务连接池（db.buildDSN）必须保持 false（缩小注入面），
// 而 migrate 的多语句迁移文件需要 true。两个 DSN 来源不能混用。
func TestDSNEnablesMultiStatements(t *testing.T) {
	cfg := DBConfig{Host: "db", Port: 3306, User: "u", Password: "p", Name: "n"}
	if !strings.Contains(cfg.DSN(), "multiStatements=true") {
		t.Errorf("迁移 DSN 必须带 multiStatements=true（否则多语句迁移失败）：%s", cfg.DSN())
	}
}

// TestRoleRequiredMatrix 锁定「必填项按角色区分」。
//
// 这是 OPS-REDIS-1 / OPS-ENV-DOCS 的修法：worker/scheduler/vnc-relay 过去
// 继承 api 的全部必填项，被迫复制 DB/JWT 密钥；现在按角色只要求它真正会用的。
func TestRoleRequiredMatrix(t *testing.T) {
	full := minimalEnv()

	cases := []struct {
		role    Role
		env     map[string]string
		wantErr bool
		desc    string
	}{
		{
			role: RoleWorker,
			env:  map[string]string{"REDIS_ADDR": "127.0.0.1:6379"},
			desc: "worker 只需 REDIS_ADDR，不该要求 DB_*/JWT_SECRET",
		},
		{
			role:    RoleWorker,
			env:     map[string]string{},
			wantErr: true,
			desc:    "worker 缺 REDIS_ADDR 必须失败（Asynq 硬依赖）",
		},
		{
			role: RoleScheduler,
			env:  map[string]string{},
			desc: "scheduler 当前既不用 DB 也不验令牌，空 env 应可启动",
		},
		{
			role: RoleVNCRelay,
			env:  map[string]string{},
			desc: "vnc-relay 空 env 应可启动",
		},
		{
			role: RoleAPI,
			env:  full,
			desc: "api 完整必填集应通过",
		},
		{
			role:    RoleAPI,
			env:     map[string]string{},
			wantErr: true,
			desc:    "api 缺必填项必须失败",
		},
	}
	for _, tc := range cases {
		t.Run(string(tc.role)+"/"+tc.desc, func(t *testing.T) {
			// 先把全部相关键清空，避免宿主机环境串味
			for _, k := range []string{"DB_HOST", "DB_USER", "DB_PASSWORD", "DB_NAME", "REDIS_ADDR", "JWT_SECRET"} {
				t.Setenv(k, "")
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			_, err := LoadFor(tc.role)
			if tc.wantErr && err == nil {
				t.Fatalf("期望失败，实际通过（%s）", tc.desc)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("期望通过，实际失败: %v（%s）", err, tc.desc)
			}
		})
	}
}

// TestTrustedProxiesMustBeCIDR 非法 CIDR 必须在启动期报错。
//
// 写错一个字符若被静默忽略，RealIP 会退化成「不信任任何代理」，
// 审计 IP 悄悄变回 127.0.0.1 且没有任何提示。
func TestTrustedProxiesMustBeCIDR(t *testing.T) {
	env := minimalEnv()
	env["TRUSTED_PROXIES"] = "127.0.0.1/32,not-a-cidr"
	setEnv(t, env)
	if _, err := Load(); err == nil {
		t.Fatal("非法 TRUSTED_PROXIES 应导致启动失败")
	}
}

// TestAPIRequiresExplicitAppEnv：API 角色缺 APP_ENV 必须拒绝启动。
//
// 缺省为 local 会让生产漏配时静默跳过 JWT 强度与 Redis 强制校验，
// 吊销列表退回进程内 —— 多实例下「禁用账号即下线」整体失效且无报错。
func TestAPIRequiresExplicitAppEnv(t *testing.T) {
	env := minimalEnv()
	delete(env, "APP_ENV")
	setEnv(t, env)

	_, err := Load()
	if err == nil {
		t.Fatal("API 角色缺 APP_ENV 必须拒绝启动")
	}
	if !strings.Contains(err.Error(), "APP_ENV") {
		t.Fatalf("错误信息应指明 APP_ENV: %v", err)
	}
}

// TestNonAuthRoleToleratesMissingAppEnv：不参与鉴权的角色不受此约束。
//
// 对 scheduler / vnc-relay 强制声明 APP_ENV 是无意义的必填项——
// env 分支对它们没有安全语义。
func TestNonAuthRoleToleratesMissingAppEnv(t *testing.T) {
	for _, k := range []string{"APP_ENV", "DB_HOST", "DB_USER", "DB_PASSWORD",
		"DB_NAME", "REDIS_ADDR", "JWT_SECRET"} {
		t.Setenv(k, "")
	}
	if _, err := LoadFor(RoleVNCRelay); err != nil {
		t.Fatalf("vnc-relay 缺 APP_ENV 应可启动: %v", err)
	}
}

// TestProdAlipayRequiresSigningPrivateKey 钉死「要下单就必须配齐私钥」。
//
// 反例是这次的既定风险：只配 APP_ID + 公钥时进程能启动、回调也能验签，
// 但每一笔下单都会在签名处失败——上线后才暴露，且错误点离配置很远。
// 因此 prod 下只要出现了支付宝配置，私钥就必须在。
func TestProdAlipayRequiresSigningPrivateKey(t *testing.T) {
	base := map[string]string{
		"APP_ENV":                   "prod",
		"DB_HOST":                   "127.0.0.1",
		"DB_USER":                   "caiwu",
		"DB_PASSWORD":               "secret",
		"DB_NAME":                   "caiwu",
		"REDIS_ADDR":                "127.0.0.1:6379",
		"JWT_SECRET":                "0123456789012345678901234567890123",
		"PAYMENT_ALIPAY_APP_ID":     "2021000000000000",
		"PAYMENT_ALIPAY_PUBLIC_KEY": "-----BEGIN PUBLIC KEY-----\nMIIB\n-----END PUBLIC KEY-----",
	}

	t.Run("缺私钥拒启", func(t *testing.T) {
		setEnv(t, base)
		t.Setenv("PAYMENT_ALIPAY_PRIVATE_KEY", "")
		_, err := Load()
		if err == nil {
			t.Fatal("prod 下只配公钥不配私钥必须拒绝启动（否则下单全失败）")
		}
		if !strings.Contains(err.Error(), "PAYMENT_ALIPAY_PRIVATE_KEY") {
			t.Fatalf("错误信息应指明 PAYMENT_ALIPAY_PRIVATE_KEY: %v", err)
		}
	})

	t.Run("配齐私钥可启动", func(t *testing.T) {
		setEnv(t, base)
		t.Setenv("PAYMENT_ALIPAY_PRIVATE_KEY", "-----BEGIN PRIVATE KEY-----\nMIIE\n-----END PRIVATE KEY-----")
		if _, err := Load(); err != nil {
			t.Fatalf("私钥已配置应可启动: %v", err)
		}
	})
}
