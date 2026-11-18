// Package main 是 VNC WebSocket 中继（常驻进程）。
//
// 为什么必须常驻：
//
//	TCP 双向长连接中继，分钟级重启会掐断所有在线用户会话。
//
// 守护要求（P2 门禁第 10 条）：
//
//	必须由 systemd / 容器 restart policy 守护，且提供 liveness 探针。
//	**不得**依赖「心跳里调 ensure-relay」这种假自愈（旧系统的坑，见 P0 R-09）。
//
// P2 阶段：仅搭骨架；中继逻辑在 P4/P6 实现。
package main

import (
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"caiwu/reconstruction/internal/platform/config"
)

var (
	version   = "dev"
	commit    = "unknown"
	buildTime = "unknown"
)

func main() {
	cfg, err := config.LoadFor(config.RoleVNCRelay)
	if err != nil {
		slog.Error("config invalid", slog.String("error", err.Error()))
		os.Exit(1)
	}

	slog.Info("starting vnc-relay",
		slog.String("version", version),
		slog.String("commit", commit),
		slog.String("build_time", buildTime),
		slog.String("env", cfg.Env),
	)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	sig := <-stop

	slog.Info("vnc-relay shutting down", slog.String("signal", sig.String()))
}
