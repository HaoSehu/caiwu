// Package main 的鉴权装配。
//
// 职责边界：只做「把 platform/authz 接到 HTTP 层」这一件事，不含业务逻辑。
//
// 三条硬约束（来自审查）：
//  1. **prod 不得使用 MemoryRevoker**：多实例部署下吊销状态不一致，
//     「禁用用户」会在部分实例不生效（ASSUMPTIONS.md A-11 的 L-5）。
//  2. **未认证请求不得静默降级**：没有 Revoker 就不要启动。
//  3. **认证失败与吊销故障必须可区分**：前者 401，后者 500（fail-closed）。
package main

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/redis/go-redis/v9"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/cache"
	"caiwu/reconstruction/internal/platform/config"
	"caiwu/reconstruction/internal/platform/errs"
)

// newRevoker 按环境构造吊销列表的实现，并返回其底层 Redis 连接（供 /readyz）。
//
// **prod 在这里真正连 Redis**：吊销状态是多实例共享的运行时依赖，
// 连不上就必须启动失败——「起来后用内存吊销列表」等于禁用用户只在个别实例生效。
// 启动失败的错误来自 cache.Open（连接/认证），而不是 newAuthManager 的
// 「RedisRevoker 为 nil」分支：后者是装配漏接的信号，前者才是运维该修的配置。
//
// local / staging **不连也照样返回 nil revoker**（由 newAuthManager 落到进程内
// 实现）：本地开发不该被一个后台 Redis 拖住。但**若显式配了 REDIS_ADDR 就连接**，
// 把 client 交出去——MFA 绑定草稿、登录挑战、开放 API 的 nonce 去重、
// 分布式限流都只能落在 Redis 上，缺了它们对应路由会整体降级为不挂载/503。
// 曾经这里在非 prod 无条件返回 nil，于是「本地配了 Redis 却仍然是"未连接 Redis"」
// 成为一个无法从日志判断的谜题。
func newRevoker(ctx context.Context, cfg *config.Config) (authz.Revoker, *redis.Client, error) {
	needRedis := cfg.Env == "prod" || strings.TrimSpace(cfg.Redis.Addr) != ""
	if !needRedis {
		return nil, nil, nil
	}
	client, err := cache.Open(ctx, &cfg.Redis)
	if err != nil {
		return nil, nil, err
	}
	if cfg.Env != "prod" {
		// 非 prod：连接成功即返回 client，revoker 仍留给进程内实现。
		return nil, client, nil
	}
	adapter, err := cache.NewRevokerAdapter(client)
	if err != nil {
		// 连接已建立，失败时也要释放，否则进程退出前的连接泄漏会掩盖真实原因
		closeErr := client.Close()
		return nil, nil, errors.Join(err, closeErr)
	}
	rev, err := authz.NewRedisRevoker(adapter)
	if err != nil {
		closeErr := client.Close()
		return nil, nil, errors.Join(err, closeErr)
	}
	return rev, client, nil
}

// newAuthManager 按环境选择吊销实现并构造 Manager。
//
// local / staging 允许进程内实现（便于本地跑通，无需 Redis）；
// prod **强制**要求 Redis 实现注入——传 nil 直接返回错误，不静默放行。
//
// 返回的第二个值是**该 Manager 实际使用的 revoker**。
// 刷新令牌服务需要它（按 jti 吊销、按主体查水位），而这套能力
// 在 Manager 上是未导出的——不复用同一个 revoker 实例的话，
// 「登录时吊销的 jti」与「刷新时查询的 jti」会落在两个互不相通的存储里，
// 表现为「改完密码后，刷新令牌仍能换出新 access token」。
func newAuthManager(cfg *config.Config, redisRevoker authz.Revoker) (*authz.Manager, authz.Revoker, error) {
	used := authz.Revoker(redisRevoker)
	if cfg.Env == "prod" {
		if redisRevoker == nil {
			return nil, nil, errors.New("authz: prod 必须先注入 RedisRevoker；进程内吊销列表在多实例下不一致，禁止用于生产")
		}
		// **类型检查而不只是 nil 检查**（第一道 N-1）：
		// 只拒 nil 时，装配方误传 MemoryRevoker 仍会启动成功，
		// 生产带着「各实例吊销状态互不相通」跑起来——禁用用户在某些实例不生效。
		if _, isMem := redisRevoker.(*authz.MemoryRevoker); isMem {
			return nil, nil, errors.New("authz: prod 禁止使用 MemoryRevoker（各实例吊销状态互不相通）；请注入 Redis 实现")
		}
		m, err := authz.New(cfg.JWT, redisRevoker, authz.WithCredentialTTL(cfg.JWT.RefreshTTL))
		return m, redisRevoker, err
	}
	if redisRevoker != nil {
		m, err := authz.New(cfg.JWT, redisRevoker, authz.WithCredentialTTL(cfg.JWT.RefreshTTL))
		return m, used, err
	}
	// 非 prod 且未注入 Redis：用进程内实现，并在启动日志里明确提示
	mem := authz.NewMemoryRevoker(nil)
	m, err := authz.New(cfg.JWT, mem, authz.WithCredentialTTL(cfg.JWT.RefreshTTL))
	return m, mem, err
}

// bearerToken 从 Authorization 头提取 Bearer 令牌。
//
// 只接受 `Bearer <token>`（大小写不敏感的 scheme），其余一律返回空串。
func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	const prefix = "bearer "
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(h[len(prefix):])
}

// requireAuth 构造一个「必须已认证」的中间件。
//
// wantType 限定令牌端（admin / client），防止两端令牌互用。
//
// 失败语义（对齐 API-DESIGN.md §1.3）：
//   - 缺令牌 / 令牌非法 → 401 IDN_UNAUTHENTICATED
//   - 令牌端不匹配     → 403 IDN_FORBIDDEN（已认证但无权访问该端）
//   - 吊销列表不可用   → 500 PLT_INTERNAL（fail-closed，绝不放行）
func requireAuth(m *authz.Manager, wantType string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tok := bearerToken(r)
			if tok == "" {
				errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, "缺少访问令牌"))
				return
			}
			claims, err := m.Verify(r.Context(), tok)
			if err != nil {
				// Manager 已把吊销故障映射为 PLT_INTERNAL，其余为 401；
				// 这里不再改写，保持「可区分」。
				errs.WriteProblem(w, r, err)
				return
			}
			if cerr := authz.RequireType(claims, wantType); cerr != nil {
				errs.WriteProblem(w, r, cerr)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// 编译期断言：cache 的 Redis 适配器必须满足 authz 的 RedisClient 契约。
//
// 放在装配层而不是 cache 包内：`cache` 不依赖 `authz`（两者可独立部署与回滚），
// 而装配层本来就同时 import 两者，天然是「契约是否被满足」的检查点。
var _ authz.RedisClient = (*cache.RevokerAdapter)(nil)
