package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/config"
)

func testJWTConfig() config.JWTConfig {
	return config.JWTConfig{
		Secret:    "test-signing-key-0123456789abcdef0123456789abcdef",
		Issuer:    "caiwu-test",
		AccessTTL: 15 * time.Minute,
		// RefreshTTL 必须设置：刷新令牌服务会校验它在 1h..2160h 区间内，
		// 零值会被判为非法配置而拒绝构造（这是有意的 fail-closed——
		// TTL 为 0 意味着「刷新令牌立即过期」，等于把刷新功能静默关掉）。
		RefreshTTL: 7 * 24 * time.Hour,
	}
}

// TestNewAuthManagerRejectsMemoryInProd 锁定「prod 不得用进程内吊销列表」。
//
// 多实例部署下 MemoryRevoker 的吊销状态各实例独立，
// 「禁用用户」在部分实例不生效（ASSUMPTIONS.md A-11 的 L-5）。
// 这必须是**启动期硬失败**，而不是运行期日志警告。
func TestNewAuthManagerRejectsMemoryInProd(t *testing.T) {
	cfg := &config.Config{Env: "prod", JWT: testJWTConfig()}
	if _, _, err := newAuthManager(cfg, nil); err == nil {
		t.Fatal("prod 且未注入 RedisRevoker 时必须报错，不能静默回退到内存实现")
	}
}

// TestNewAuthManagerAllowsMemoryOutsideProd 非 prod 允许内存实现（本地开发）。
func TestNewAuthManagerAllowsMemoryOutsideProd(t *testing.T) {
	for _, env := range []string{"local", "staging"} {
		t.Run(env, func(t *testing.T) {
			cfg := &config.Config{Env: env, JWT: testJWTConfig()}
			m, _, err := newAuthManager(cfg, nil)
			if err != nil {
				t.Fatalf("%s 应允许内存实现: %v", env, err)
			}
			if m == nil {
				t.Fatal("Manager 不应为 nil")
			}
		})
	}
}

// TestNewAuthManagerRejectsMemoryRevokerInProd 锁定第一道 N-1：
// prod 必须拒绝 **MemoryRevoker 类型**，而不只是拒绝 nil。
//
// 只拒 nil 时，装配方误传 MemoryRevoker 仍会启动，
// 生产带着「各实例吊销状态互不相通」跑起来——禁用用户在某些实例不生效。
func TestNewAuthManagerRejectsMemoryRevokerInProd(t *testing.T) {
	cfg := &config.Config{Env: "prod", JWT: testJWTConfig()}
	rev := authz.NewMemoryRevoker(nil)
	if _, _, err := newAuthManager(cfg, rev); err == nil {
		t.Fatal("prod 传入 MemoryRevoker 必须报错（不只是拒绝 nil）")
	}
}

// TestNewAuthManagerAcceptsRedisRevokerInProd 注入 Redis 实现后 prod 可启动。
func TestNewAuthManagerAcceptsRedisRevokerInProd(t *testing.T) {
	cfg := &config.Config{Env: "prod", JWT: testJWTConfig()}
	// 用 RedisRevoker 的空壳（不建连接）——类型检查通过即可
	rev, err := authz.NewRedisRevoker(&stubRedisClient{})
	if err != nil {
		t.Fatalf("NewRedisRevoker: %v", err)
	}
	if _, _, err := newAuthManager(cfg, rev); err != nil {
		t.Fatalf("注入 RedisRevoker 后应可启动: %v", err)
	}
}

// stubRedisClient 满足 authz.RedisClient，仅用于类型检查（不会被调用）。
type stubRedisClient struct{}

func (*stubRedisClient) SetNXAt(context.Context, string, string, time.Time) (bool, error) {
	return false, nil
}
func (*stubRedisClient) MGet(context.Context, []string) (values []string, found []bool, err error) {
	return nil, nil, nil
}
func (*stubRedisClient) SetMaxIntAt(context.Context, string, int64, time.Time, time.Duration) (int64, error) {
	return 0, nil
}

// TestBearerToken 覆盖 Authorization 头解析的边界。
func TestBearerToken(t *testing.T) {
	cases := []struct{ header, want string }{
		{"Bearer abc.def.ghi", "abc.def.ghi"},
		{"bearer abc", "abc"}, // scheme 大小写不敏感
		{"BEARER abc", "abc"},
		{"Bearer   abc  ", "abc"}, // 前后空白被裁剪
		{"", ""},
		{"Bearer", ""}, // 只有 scheme
		{"Bearer ", ""},
		{"Basic abc", ""}, // 其它 scheme 一律拒绝
		{"abc", ""},       // 无 scheme
	}
	for _, tc := range cases {
		r := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
		if tc.header != "" {
			r.Header.Set("Authorization", tc.header)
		}
		if got := bearerToken(r); got != tc.want {
			t.Errorf("bearerToken(%q) = %q，期望 %q", tc.header, got, tc.want)
		}
	}
}

// TestRequireAuth 覆盖三种失败语义与成功路径。
func TestRequireAuth(t *testing.T) {
	cfg := &config.Config{Env: "local", JWT: testJWTConfig()}
	m, _, err := newAuthManager(cfg, nil)
	if err != nil {
		t.Fatalf("newAuthManager: %v", err)
	}

	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	guarded := requireAuth(m, authz.TypClient)(ok)

	do := func(authHeader string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/client/ping", http.NoBody)
		if authHeader != "" {
			r.Header.Set("Authorization", authHeader)
		}
		rec := httptest.NewRecorder()
		guarded.ServeHTTP(rec, r)
		return rec
	}

	t.Run("缺令牌 → 401", func(t *testing.T) {
		rec := do("")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d，期望 401", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
			t.Errorf("Content-Type = %q", ct)
		}
	})

	t.Run("非法令牌 → 401", func(t *testing.T) {
		rec := do("Bearer not-a-token")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d，期望 401", rec.Code)
		}
	})

	t.Run("有效 client 令牌 → 放行", func(t *testing.T) {
		tok, ierr := m.Issue("508", authz.TypClient, []string{"invoice:read"})
		if ierr != nil {
			t.Fatalf("Issue: %v", ierr)
		}
		rec := do("Bearer " + tok.Value)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d，期望 204", rec.Code)
		}
	})

	t.Run("admin 令牌访问 client 端 → 403", func(t *testing.T) {
		tok, ierr := m.Issue("1", authz.TypAdmin, nil)
		if ierr != nil {
			t.Fatalf("Issue: %v", ierr)
		}
		rec := do("Bearer " + tok.Value)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d，期望 403（已认证但端不匹配）", rec.Code)
		}
	})

	t.Run("已吊销令牌 → 401", func(t *testing.T) {
		tok, ierr := m.Issue("508", authz.TypClient, nil)
		if ierr != nil {
			t.Fatalf("Issue: %v", ierr)
		}
		if rerr := m.Revoke(context.Background(), tok.Claims); rerr != nil {
			t.Fatalf("Revoke: %v", rerr)
		}
		rec := do("Bearer " + tok.Value)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d，期望 401", rec.Code)
		}
	})
}

// TestRequireAuthFailsClosedOnRevokerFailure 吊销存储故障必须 500，不得放行。
func TestRequireAuthFailsClosedOnRevokerFailure(t *testing.T) {
	cfg := &config.Config{Env: "local", JWT: testJWTConfig()}
	m, _, err := newAuthManager(cfg, failingRevoker{})
	if err != nil {
		t.Fatalf("newAuthManager: %v", err)
	}
	// 用一个合法令牌触发「验签通过 → 查吊销 → 存储报错」
	rev := authz.NewMemoryRevoker(nil)
	issuer, ierr := authz.New(testJWTConfig(), rev)
	if ierr != nil {
		t.Fatalf("authz.New: %v", ierr)
	}
	tok, terr := issuer.Issue("508", authz.TypClient, nil)
	if terr != nil {
		t.Fatalf("Issue: %v", terr)
	}

	guarded := requireAuth(m, authz.TypClient)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	r := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	r.Header.Set("Authorization", "Bearer "+tok.Value)
	rec := httptest.NewRecorder()
	guarded.ServeHTTP(rec, r)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("吊销存储故障时 status = %d，期望 500（fail-closed）", rec.Code)
	}
}

// failingRevoker 的每次查询都报错，用于验证 fail-closed。
type failingRevoker struct{}

func (failingRevoker) Revoke(context.Context, string, time.Time) (bool, error) {
	return false, errStore
}
func (failingRevoker) Revoked(context.Context, authz.TokenRef) (bool, error) {
	return false, errStore
}
func (failingRevoker) RevokeSubject(context.Context, string, string, int64, time.Time) error {
	return errStore
}

var errStore = &storeError{}

type storeError struct{}

func (*storeError) Error() string { return "redis down" }

// TestRequireAuthDoesNotLeakToken 认证失败的错误响应不得包含 token 原文。
func TestRequireAuthDoesNotLeakToken(t *testing.T) {
	cfg := &config.Config{Env: "local", JWT: testJWTConfig()}
	m, _, merr := newAuthManager(cfg, nil)
	if merr != nil {
		t.Fatalf("newAuthManager: %v", merr)
	}
	guarded := requireAuth(m, authz.TypClient)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	bad := "Bearer " + strings.Repeat("x", 40)
	r := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	r.Header.Set("Authorization", bad)
	rec := httptest.NewRecorder()
	guarded.ServeHTTP(rec, r)

	if body := rec.Body.String(); strings.Contains(body, strings.Repeat("x", 40)) {
		t.Fatal("错误响应体泄露了 token 原文")
	}
}

// TestSetupLoggerLevels setupLogger 必须正确处理全部日志级别。
//
// 它不是纯函数（会改 slog 默认 logger），但级别映射错了会导致
// 「配置 warn 却输出 debug」这类难以察觉的问题。
func TestSetupLoggerLevels(t *testing.T) {
	orig := slog.Default()
	defer slog.SetDefault(orig)

	for _, level := range []string{"debug", "info", "warn", "error", "unknown", ""} {
		t.Run(level, func(t *testing.T) {
			setupLogger(level) // 不应 panic
			if slog.Default() == nil {
				t.Fatal("默认 logger 不应为 nil")
			}
		})
	}
}

// TestNewRevokerLocalReturnsNilOnlyWhenRedisNotConfigured 非 prod **未配置**
// REDIS_ADDR 时不建连接：返回 nil revoker，由 newAuthManager 落到 MemoryRevoker
// （本地开发不依赖 Redis 就能跑）。
func TestNewRevokerLocalReturnsNilOnlyWhenRedisNotConfigured(t *testing.T) {
	for _, env := range []string{"local", "staging"} {
		t.Run(env, func(t *testing.T) {
			cfg := &config.Config{Env: env}
			rev, client, err := newRevoker(context.Background(), cfg)
			if err != nil {
				t.Fatalf("未配置 REDIS_ADDR 不应尝试连 Redis: %v", err)
			}
			if rev != nil || client != nil {
				t.Fatalf("未配置时应返回 nil revoker/client，实际 rev=%v client=%v", rev, client)
			}
		})
	}
}

// TestNewRevokerLocalConnectsWhenRedisConfigured 非 prod **配了** REDIS_ADDR
// 就必须真的连上并把 client 交出去。
//
// 这条曾经是反的：无条件返回 nil 让本地即便启动了 Redis，MFA、开放 API 的
// nonce 去重、分布式限流仍全部降级，而日志只说「未连接 Redis」——配置写了却
// 不生效，且没有任何线索指向 newRevoker。revoker 仍留给进程内实现（本地不要求
// 多实例一致），client 供其余能力使用。
//
// 需要真实 Redis：设 CAIWU_TEST_REDIS_ADDR 才会运行（不引入 miniredis 依赖）。
func TestNewRevokerLocalConnectsWhenRedisConfigured(t *testing.T) {
	addr := strings.TrimSpace(os.Getenv("CAIWU_TEST_REDIS_ADDR"))
	if addr == "" {
		t.Skip("未设置 CAIWU_TEST_REDIS_ADDR，跳过（本用例需要真实 Redis）")
	}

	for _, env := range []string{"local", "staging"} {
		t.Run(env, func(t *testing.T) {
			cfg := &config.Config{Env: env, Redis: config.RedisConfig{Addr: addr}}
			rev, client, err := newRevoker(context.Background(), cfg)
			if err != nil {
				t.Fatalf("配置了可达 Redis 应连接成功: %v", err)
			}
			if client == nil {
				t.Fatal("应返回 client（MFA/开放 API/分布式限流依赖它）")
			}
			t.Cleanup(func() { _ = client.Close() })
			if rev != nil {
				t.Fatalf("非 prod 的吊销实现应是进程内，revoker 应为 nil，实际 %v", rev)
			}
			if perr := client.Ping(context.Background()).Err(); perr != nil {
				t.Fatalf("返回的 client 不可用: %v", perr)
			}
		})
	}
}

// TestNewRevokerLocalFailsOnUnreachableRedis 非 prod 配置了**不可达**的
// REDIS_ADDR 必须报错而不是静默降级：写了配置却假装没配，是最难排查的一类故障。
func TestNewRevokerLocalFailsOnUnreachableRedis(t *testing.T) {
	// 127.0.0.1:1 没有监听：连接会立刻被拒，不需要等 3s 拨号超时
	cfg := &config.Config{Env: "local", Redis: config.RedisConfig{Addr: "127.0.0.1:1"}}
	rev, client, err := newRevoker(context.Background(), cfg)
	if err == nil {
		t.Fatal("配置了不可达 Redis 时必须报错，不得静默降级为进程内实现")
	}
	if rev != nil || client != nil {
		t.Fatalf("失败时不得返回半成品: rev=%v client=%v", rev, client)
	}
}

// TestNewRevokerProdFailsOnUnreachableRedis 锁定 BE-START-1 的核心语义：
// prod 连不上 Redis 时，错误必须来自**连接**，而不是「Revoker 为 nil」。
//
// 后者是装配漏接的信号（运维会去翻代码），前者才是配置问题（去修 Redis）。
func TestNewRevokerProdFailsOnUnreachableRedis(t *testing.T) {
	// 127.0.0.1:1 没有监听：连接会立刻被拒，不需要等 3s 拨号超时
	cfg := &config.Config{Env: "prod", Redis: config.RedisConfig{Addr: "127.0.0.1:1"}}
	rev, client, err := newRevoker(context.Background(), cfg)
	if err == nil {
		t.Fatal("prod 下 Redis 不可达时必须返回错误（否则会退化成各实例独立吊销）")
	}
	if rev != nil || client != nil {
		t.Fatalf("失败时不得返回半成品: rev=%v client=%v", rev, client)
	}
	if strings.Contains(err.Error(), "nil") {
		t.Fatalf("错误不得是「Revoker 为 nil」这类装配提示: %v", err)
	}
	if !strings.Contains(err.Error(), "cache") && !strings.Contains(err.Error(), "Redis") {
		t.Errorf("错误应点明是 Redis 连接失败: %v", err)
	}
}

// TestReadinessIncludesRedisWhenInjected /readyz 必须覆盖 Redis（API-DESIGN.md §2.5）。
//
// prod 的令牌吊销依赖它：Redis 挂了进程仍能应答，但所有受保护请求会 fail-closed 500，
// 因此必须让负载均衡把它摘掉。
func TestReadinessIncludesRedisWhenInjected(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	t.Cleanup(func() { _ = client.Close() })

	names := make(map[string]bool)
	for _, c := range readinessFor(apiDeps{Redis: client}) {
		names[c.Name] = true
	}
	if !names["redis"] {
		t.Fatalf("注入 Redis 客户端后 /readyz 必须检查 redis，实际检查项: %v", names)
	}

	// 未注入时不得硬塞一个假 redis 检查（local 没有 Redis 也要能就绪）
	for _, c := range readinessFor(apiDeps{}) {
		if c.Name == "redis" {
			t.Fatal("未注入 Redis 时不应把 redis 列为检查项")
		}
	}
}
