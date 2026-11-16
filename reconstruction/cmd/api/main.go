// Package main 是 HTTP 服务入口。
//
// 职责边界：只做装配与生命周期管理，不含业务逻辑。
// 业务 handler 由 internal/<domain> 提供，通过 api.go 导出，此处注入。
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/config"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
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
	// 1. 配置：缺项即失败退出（不允许运行在降级配置上）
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

	// 2. 路由与中间件
	r := newRouter()

	// 3. HTTP 服务
	srv := &http.Server{
		Addr:         cfg.HTTP.Addr,
		Handler:      r,
		ReadTimeout:  cfg.HTTP.ReadTimeout,
		WriteTimeout: cfg.HTTP.WriteTimeout,
	}

	// 4. 优雅关闭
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
func newRouter() http.Handler {
	r := chi.NewRouter()

	r.Use(httpx.RequestID)
	r.Use(httpx.Recover)
	r.Use(httpx.AccessLog)

	// 健康检查（无版本前缀，见 API-DESIGN.md §2.5）
	r.Get("/healthz", handleHealthz)
	r.Get("/readyz", handleReadyz)

	// 版本信息（便于排障与灰度确认）
	r.Get("/version", handleVersion)

	// 业务路由挂载点：/api/v1/{admin,client,site,open}
	// 由 internal/gen 生成的 chi 路由在此处装配（P3 逐域接入）
	r.Route("/api/v1", func(r chi.Router) { //nolint:revive // chi.Route 要求此签名
		// hooks for generated handlers — 见 internal/gen/api.gen.go
		// mountGeneratedRoutes(r)
	})

	// 未匹配路由 → 404 problem+json
	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		errs.WriteProblem(w, req, errs.New(errs.CodePLTNotFound, "请求的资源不存在"))
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, req *http.Request) {
		errs.WriteProblem(w, req, errs.New(errs.CodePLTMethodNotAllowed, "该资源不支持此 HTTP 方法"))
	})

	return r
}

// handleHealthz 是存活探针：进程活着即 200，**不查依赖**。
//
// 与 /readyz 的区别很重要：依赖故障时 Pod 不应被重启（否则故障扩散），
// 只应从负载均衡摘除。
func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleReadyz 是就绪探针：依赖可用才 200。
//
// P2 阶段 DB/Redis 尚未接入，先返回 ok；接入后在 platform/db 与 cache 中补检查。
func handleReadyz(w http.ResponseWriter, _ *http.Request) {
	checks := map[string]string{
		"db":    "ok",
		"redis": "ok",
	}
	for _, v := range checks {
		if v != "ok" {
			httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
				"status": "fail",
				"checks": checks,
			})
			return
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok", "checks": checks})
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
