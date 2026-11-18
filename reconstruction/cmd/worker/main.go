// Package main 是 Asynq Worker 入口（常驻进程）。
//
// 为什么必须常驻（《重构任务文档》第五节）：
//
//	Asynq 持有 Redis 连接池、prefetch、concurrency 信号量、in-flight 租约、heartbeat。
//	频繁重启会造成：任务 lease 失效被重复执行、retry 计数被白白消耗、
//	长任务被腰斩、吞吐受 60 秒窗口限制。
//
// P2 阶段：仅搭骨架与生命周期；队列处理器在 P3 按域接入。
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
	cfg, err := config.LoadFor(config.RoleWorker)
	if err != nil {
		slog.Error("config invalid", slog.String("error", err.Error()))
		os.Exit(1)
	}

	slog.Info("starting worker",
		slog.String("version", version),
		slog.String("commit", commit),
		slog.String("build_time", buildTime),
		slog.String("env", cfg.Env),
	)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	sig := <-stop

	slog.Info("worker shutting down", slog.String("signal", sig.String()))
}
