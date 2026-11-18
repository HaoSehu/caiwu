// Package main 是 Scheduler 入口（robfig/cron 常驻）。
//
// 为什么必须常驻：
//
//	长周期 entry 依赖进程记住 next-run；调度账本的槽位序号与当日序号
//	依赖单一时钟源；withoutOverlapping 互斥依赖进程内状态。
//
// 注意：cron 解决「何时触发」，守护解决「进程是否活着」——二者不是替代关系。
//
// P2 阶段：仅搭骨架；任务在 P3 与 internal/automation 接入。
package main

import (
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	_ "time/tzdata" // 把时区数据库编进二进制（无 Docker 部署时宿主可能缺 tzdata）

	"caiwu/reconstruction/internal/platform/config"
)

var (
	version   = "dev"
	commit    = "unknown"
	buildTime = "unknown"
)

func main() {
	cfg, err := config.LoadFor(config.RoleScheduler)
	if err != nil {
		slog.Error("config invalid", slog.String("error", err.Error()))
		os.Exit(1)
	}

	slog.Info("starting scheduler",
		slog.String("version", version),
		slog.String("commit", commit),
		slog.String("build_time", buildTime),
		slog.String("env", cfg.Env),
	)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	sig := <-stop

	slog.Info("scheduler shutting down", slog.String("signal", sig.String()))
}
