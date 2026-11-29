// Package main 是 HTTP 服务入口。
//
// 职责边界：只做装配与生命周期管理，不含业务逻辑。
// 业务 handler 由 internal/<domain> 提供，通过 api.go 导出，此处注入。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // 把时区数据库编进二进制（无 Docker 部署时宿主可能缺 tzdata）

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/cache"
	"caiwu/reconstruction/internal/platform/config"
	"caiwu/reconstruction/internal/platform/db"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/obs"
	hostenv "caiwu/reconstruction/internal/platform/runtime"
)

// version 由构建时注入：-ldflags "-X main.version=... -X main.commit=... -X main.buildTime=..."
var (
	version   = "dev"
	commit    = "unknown"
	buildTime = "unknown"
)

func main() {
	if err := run(); err != nil {
		slog.Error("server exited with error", slog.String("error", err.Error()))
		os.Exit(1)
	}
}

func run() error {
	// 1. 宿主环境：无 Docker 直接跑二进制时，时区/CA/临时目录都需显式检查
	//    （否则会在第一个 HTTPS 请求或第一次时区转换时才炸）
	hostChecks := hostenv.CheckAll()
	for _, h := range hostChecks {
		if h.OK {
			slog.Debug("hostenv ok", slog.String("check", h.Name), slog.String("detail", h.Detail))
			continue
		}
		// **区分致命与告警**：CA 池为空在开发机（尤其 Windows）是常态，
		// 但它不阻止本机启动——本地不发 HTTPS 出站请求。
		// 生产由部署检查单保证 CA 存在（ops/PRODUCTION.md）。
		level := slog.LevelWarn
		if h.Fatal {
			level = slog.LevelError
		}
		slog.Log(context.Background(), level, "hostenv check failed",
			slog.String("check", h.Name),
			slog.String("detail", h.Detail),
			slog.Bool("fatal", h.Fatal),
		)
	}
	if msg := hostenv.Fatal(hostChecks); msg != "" {
		return fmt.Errorf("宿主环境不满足要求: %s", msg)
	}
	for _, w := range hostenv.Warnings(hostChecks) {
		slog.Warn("宿主环境非致命问题（生产需处理）", slog.String("warning", w))
	}

	// 2. 配置：缺项即失败退出（不允许运行在降级配置上）
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	setupLogger(cfg.LogLevel)

	slog.Info("starting caiwu api",
		slog.String("version", version),
		slog.String("commit", commit),
		slog.String("build_time", buildTime),
		slog.String("config", cfg.String()),
	)

	// 3. 鉴权装配：启动期校验 JWT 配置并构造 Manager（配置错在启动期暴露）。
	//
	// prod 的吊销列表必须落在 Redis（多实例共享），因此这里先取连接再装配：
	// 连不上要报「连不上 Redis」，而不是让 newAuthManager 报「Revoker 为 nil」
	// ——后者会让人以为只是少传了一个参数。连接池生命周期随进程结束。
	revoker, redisClient, rerr := newRevoker(context.Background(), cfg)
	if rerr != nil {
		return fmt.Errorf("Redis 连接失败（prod 的令牌吊销依赖 Redis）: %w", rerr)
	}
	if redisClient != nil {
		defer func() {
			if cerr := redisClient.Close(); cerr != nil {
				slog.Warn("关闭 Redis 连接失败", slog.String("error", cerr.Error()))
			}
		}()
	}
	authMgr, authRevoker, aerr := newAuthManager(cfg, revoker)
	if aerr != nil {
		return fmt.Errorf("鉴权装配失败: %w", aerr)
	}
	slog.Info("auth manager ready", slog.String("access_ttl", authMgr.AccessTTL().String()))

	// 4. 数据库连接池：业务 handler 的仓储适配器需要 *sql.DB。
	//
	// 打不开就启动失败，而不是「起来后每条业务路由 503」——后者会让运维误以为
	// 是装配缺口（本文件 routes.go 的 503 语义）而反复排查错方向。
	// 连接池的生命周期随进程结束，由 db.Open 的 Ping 保证配置可用。
	pool, err := db.Open(context.Background(), &cfg.DB)
	if err != nil {
		return fmt.Errorf("数据库连接失败: %w", err)
	}
	defer func() {
		// 关闭失败不掩盖主流程的错误：进程即将退出，连接池由内核回收。
		if cerr := pool.Close(); cerr != nil {
			slog.Warn("关闭数据库连接池失败", slog.String("error", cerr.Error()))
		}
	}()

	// 5. 路由与中间件（鉴权管理器 + 数据库注入路由，供 /client、/admin 套 requireAuth）
	trustedNets, err := cfg.Proxy.TrustedNets()
	if err != nil {
		return fmt.Errorf("可信代理配置失败: %w", err)
	}
	// prod 且没配可信代理：RealIP 是 no-op，所有客户端 IP 都会退化成代理
	// 地址（127.0.0.1）。后果不是「少记一个 IP」——
	//   - 按 IP 的限流（登录、实名回调、开放 API）全站共享一个桶，
	//     一个攻击者即可耗尽所有人的配额；
	//   - 审计日志与服务商回调日志里的 IP 全部失真，事后无法追责。
	//
	// **不阻断启动**：排查期间「服务能起来」比「IP 精确」更紧急。
	// 但必须显著告警，否则这条配置会永远没人配（本仓部署文档此前也没写）。
	if cfg.Env == "prod" && len(trustedNets) == 0 {
		slog.Warn("prod 环境未配置 TRUSTED_PROXIES：真实客户端 IP 不会被采信，" +
			"审计 IP 将全部是代理地址、按 IP 的限流退化为全站共享一个桶。" +
			"请设置为反向代理所在网段（如 127.0.0.1/32）")
	}
	router, err := newRouterWithDeps(obs.New(), authMgr, apiDeps{
		DB:             pool,
		Redis:          redisClient,
		TrustedProxies: trustedNets,
		ClientIPHeader: cfg.Proxy.ClientIPHeader,
		JWT:            cfg.JWT,
		Crypto:         cfg.Crypto,
		FrontendURL:    cfg.Site.FrontendURL,
		Media:          cfg.Media,
		Payment:        cfg.Payment,
		Revoker:        authRevoker,
	})
	if err != nil {
		return fmt.Errorf("路由装配失败: %w", err)
	}

	// 6. HTTP 服务
	//
	// 四个超时各有分工，缺一个都会留下资源耗尽的口子：
	//   ReadHeaderTimeout — 慢速攻击（slowloris）卡在读头上，不设则连接被无限占；
	//   ReadTimeout       — 读完整请求（含 body）的总时长；
	//   WriteTimeout      — 从读完请求头开始到写完响应的总时长；
	//   IdleTimeout       — keep-alive 空闲连接存活期，不设时沿用 ReadTimeout，
	//                       长于业务所需会让空闲连接长期占着 fd 与 goroutine。
	srv := &http.Server{
		Addr:              cfg.HTTP.Addr,
		Handler:           router,
		ReadHeaderTimeout: cfg.HTTP.ReadHeaderTimeout,
		ReadTimeout:       cfg.HTTP.ReadTimeout,
		WriteTimeout:      cfg.HTTP.WriteTimeout,
		IdleTimeout:       cfg.HTTP.IdleTimeout,
		// 请求头上限：默认 1MB 偏宽，API 不接收超大 header
		MaxHeaderBytes: 1 << 20,
	}

	// 7. 优雅关闭
	errCh := make(chan error, 1)
	go func() {
		slog.Info("listening", slog.String("addr", cfg.HTTP.Addr))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	// 平台差异：Windows 不支持 SIGTERM 投递（只支持 Ctrl-C / Ctrl-Break），
	// 本地开发用 Ctrl-C 验证；生产（Linux）由 systemd / 容器发 SIGTERM。
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		return err
	case sig := <-stop:
		slog.Info("shutdown signal received", slog.String("signal", sig.String()))
	}

	// 关闭时给在途请求留出时间
	ctx, cancel := context.WithTimeout(context.Background(), cfg.HTTP.ShutdownTimeout)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		return err
	}
	slog.Info("server stopped gracefully")
	return nil
}

// newRouter 装配路由与中间件。
//
// 中间件顺序（外层 → 内层）：
//
//	RequestID → Recover → AccessLog → 业务路由
//
// 这样 panic 也会带上 request_id，且访问日志能记录到 500。
//
// **鉴权管理器与 DB 在此为 nil**：仅供不涉及业务数据面的测试使用；
// `/site/*` 是公开端，不需要验签能力。生产路径走 newRouterWithDeps。
func newRouter() http.Handler {
	return newRouterWithMetrics(obs.New())
}

// readinessCheckers 是 /readyz 的依赖检查项。
//
// **默认空列表 = 未就绪**：宁可明确报「未配置检查项」，也不能硬编码 ok 假装健康。
// `readinessFor` 在注入了 DB 时改用真实连通性检查；测试按需构造自己的列表。
var readinessCheckers []ReadinessChecker

// readinessFor 按装配依赖返回 /readyz 的检查项。
//
// 有 DB 连接池时用 `db.Check`（带超时）；没有时退回包级列表（默认空 → 503）。
// 不把 DB 检查放进包级变量：那需要读到 `run()` 里的连接池，而包级变量在测试
// 之间会互相污染。
//
// Redis 同理：注入了客户端（prod）才检查。local 用进程内吊销列表，
// 此时把 Redis 报成 fail 会让本地开发永远「未就绪」。
func readinessFor(deps apiDeps) []ReadinessChecker {
	// 先复制包级列表再追加：append 可能复用底层数组，多个调用方（测试）会互相污染。
	checkers := make([]ReadinessChecker, 0, len(readinessCheckers)+2)
	checkers = append(checkers, readinessCheckers...)
	if deps.DB != nil {
		checkers = append(checkers, ReadinessChecker{
			Name: "db",
			Check: func(ctx context.Context) error {
				return db.Check(ctx, deps.DB, 2*time.Second)
			},
		})
	}
	if deps.Redis != nil {
		checkers = append(checkers, ReadinessChecker{
			Name: "redis",
			Check: func(ctx context.Context) error {
				return cache.Check(ctx, deps.Redis, 2*time.Second)
			},
		})
	}
	return checkers
}

// newRouterWithMetrics 是 newRouter 的可注入版本（鉴权管理器与 DB 均为 nil）。
//
// 传入独立的 *obs.Metrics 便于测试隔离（每次 New 出独立 registry，
// 避免「同一个测试进程里重复注册 panic」）。
// 传 nil 时退化为不挂 /metrics 与指标中间件——**仅用于测试**，
// 生产路径永远走 newRouterWithDeps。
func newRouterWithMetrics(metrics *obs.Metrics) http.Handler {
	return newRouterWithAuth(metrics, nil)
}

// newRouterWithAuth 装配完整路由（含 /client、/admin 的鉴权中间件）。
//
// authMgr 为 nil 时 `/client/*` 与 `/admin/*` 不挂载（见 mountAPIRoutes）：
// 没有验签能力却把受保护路由暴露出去，比 404 更危险。
// DB 为 nil 时业务路由一律 503（装配缺口），鉴权边界仍可验证。
func newRouterWithAuth(metrics *obs.Metrics, authMgr *authz.Manager) http.Handler {
	h, err := newRouterWithDeps(metrics, authMgr, apiDeps{})
	if err != nil {
		// 只有 nil 依赖 + 静态路由表，构造不可能失败（路由自检会 panic 而非报错）。
		panic("路由装配失败: " + err.Error())
	}
	return h
}

// newRouterWithDeps 是生产装配入口：注入鉴权管理器与数据库。
//
// 返回 error 而不是 panic：装配失败（handler 构造被 fail-closed 拒绝）必须在
// `run()` 里变成一个清晰的启动错误，而不是带栈的崩溃日志。
func newRouterWithDeps(metrics *obs.Metrics, authMgr *authz.Manager, deps apiDeps) (http.Handler, error) {
	r := chi.NewRouter()

	r.Use(httpx.RequestID)
	r.Use(httpx.Recover)
	// RealIP 必须在 AccessLog 之前：访问日志与业务审计都读 RemoteAddr，
	// 放在之后会让日志里仍是代理的回环地址。
	r.Use(httpx.RealIP(deps.TrustedProxies, deps.ClientIPHeader))
	r.Use(httpx.AccessLog)
	if metrics != nil {
		// 路由模板标签：chi 的 RoutePattern 在「路由匹配后」才有值，
		// 而中间件在匹配前执行——因此这里回读 RouteContext（chi 会回填）。
		r.Use(metrics.Middleware(func(req *http.Request) string {
			if rp := chi.RouteContext(req.Context()).RoutePattern(); rp != "" {
				return rp
			}
			return ""
		}))
	}

	// 健康检查（无版本前缀，见 API-DESIGN.md §2.5）
	r.Get("/healthz", handleHealthz)
	// 就绪探针：DB 已注入时检查连通性；否则沿用包级列表（默认空 = 明确未就绪）。
	r.Get("/readyz", readinessHandler(readinessFor(deps), 2*time.Second))

	// 版本信息（便于排障与灰度确认）
	r.Get("/version", handleVersion)

	// Prometheus 指标（API-DESIGN.md §2.5：内网限定，由部署层限制来源 IP）
	if metrics != nil {
		r.Method(http.MethodGet, "/metrics", metrics.Handler())
	}

	// 业务路由挂载点：/api/v1/{admin,client,site,open}
	// 各域按路径前缀挂载，鉴权边界见 routes.go（P3 逐域接入）。
	var mountErr error
	r.Route("/api/v1", func(r chi.Router) {
		mountErr = mountAPIRoutes(r, authMgr, deps)
	})
	if mountErr != nil {
		return nil, mountErr
	}

	// 未匹配路由 → 404 problem+json
	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		errs.WriteProblem(w, req, errs.New(errs.CodePLTNotFound, "请求的资源不存在"))
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, req *http.Request) {
		errs.WriteProblem(w, req, errs.New(errs.CodePLTMethodNotAllowed, "该资源不支持此 HTTP 方法"))
	})

	return r, nil
}

// handleHealthz 是存活探针：进程活着即 200，**不查依赖**。
//
// 与 /readyz 的区别很重要：依赖故障时 Pod 不应被重启（否则故障扩散），
// 只应从负载均衡摘除。
func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleVersion 返回构建信息。
func handleVersion(w http.ResponseWriter, _ *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, map[string]string{
		"version":    version,
		"commit":     commit,
		"build_time": buildTime,
	})
}

// setupLogger 配置 slog（结构化 JSON，request_id 全链路贯穿）。
func setupLogger(level string) {
	var lv slog.Level
	switch level {
	case "debug":
		lv = slog.LevelDebug
	case "warn":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		lv = slog.LevelInfo
	}

	h := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: lv,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			// 时间统一 RFC3339 毫秒，便于日志系统解析
			if a.Key == slog.TimeKey {
				if t, ok := a.Value.Any().(time.Time); ok {
					return slog.String(slog.TimeKey, t.UTC().Format("2006-01-02T15:04:05.000Z07:00"))
				}
			}
			return a
		},
	})
	slog.SetDefault(slog.New(h))
}
