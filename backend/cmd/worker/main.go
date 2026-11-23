// Package main 是后台任务 worker 进程。
//
// # 它解决什么
//
// `platform_background_tasks` 表、认领查询（含 `FOR UPDATE SKIP LOCKED`）、
// 状态机服务全都在，但此前**没有任何进程消费 pending 任务**：插件扫描/升级、
// 媒体迁移、日志清理创建后永远停在 pending。
//
// # 为什么独立进程
//
//   - 任务是长操作（备份、扫描、批量迁移），放进 API 会与请求争 CPU 与连接池；
//   - 重启 API 不该中断正在执行的任务；
//   - 部署规模要能解耦：3 个 API 实例配 1 个 worker 是常态。
//
// # 部署
//
// 同一份二进制镜像，以 `worker` 角色启动即可（`APP_ROLE` 不需要额外配置：
// 本进程固定 RoleWorker）。它只需要 `REDIS_ADDR`（Asynq 队列，若将来启用）
// 与 `DB_*`；不签令牌、不监听 HTTP 端口。
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	_ "time/tzdata" // 把时区数据库编进二进制（无 Docker 部署时宿主可能缺 tzdata）

	"caiwu/reconstruction/cmd/adapter"
	"caiwu/reconstruction/internal/platform/background"
	"caiwu/reconstruction/internal/platform/config"
	"caiwu/reconstruction/internal/platform/database"
	dbpkg "caiwu/reconstruction/internal/platform/db"
	"caiwu/reconstruction/internal/platform/logcleanup"
	"caiwu/reconstruction/internal/platform/worker"
)

var (
	version   = "dev"
	commit    = "unknown"
	buildTime = "unknown"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})))
	slog.Info("worker 启动",
		slog.String("version", version),
		slog.String("commit", commit),
		slog.String("build_time", buildTime))

	if err := run(); err != nil {
		slog.Error("worker 退出", slog.String("error", err.Error()))
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.LoadFor(config.RoleWorker)
	if err != nil {
		return fmt.Errorf("配置无效: %w", err)
	}

	pool, err := dbpkg.Open(context.Background(), &cfg.DB)
	if err != nil {
		return fmt.Errorf("连接数据库失败: %w", err)
	}
	defer func() {
		if cerr := pool.Close(); cerr != nil {
			slog.Warn("关闭数据库连接池失败", slog.String("error", cerr.Error()))
		}
	}()

	queue, registry, err := buildQueueAndRegistry(pool)
	if err != nil {
		return err
	}

	runner, err := worker.NewRunner(worker.RunnerDeps{
		Queue:    queue,
		Registry: registry,
	})
	if err != nil {
		return err
	}

	// 收到 SIGTERM / SIGINT 时取消 context：Runner 会等当前任务结束后返回。
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	runner.Run(ctx)
	return nil
}

// buildQueueAndRegistry 装配任务队列与处理器。
//
// 只注册**真有执行实现**的类型。没有处理器的类型会在 Runner 里被判为
// 「无处理器」并标失败——这比让它停在 running 直到超时更好：
// 运维在任务列表里直接看到原因。
func buildQueueAndRegistry(db *sql.DB) (*adapter.BackgroundTaskQueue, *worker.Registry, error) {
	bgRepo, err := adapter.NewBackgroundTaskRepo(db)
	if err != nil {
		return nil, nil, err
	}
	bgSvc, err := background.NewService(bgRepo, nil)
	if err != nil {
		return nil, nil, err
	}
	queue, err := adapter.NewBackgroundTaskQueue(db, bgSvc)
	if err != nil {
		return nil, nil, err
	}

	registry := worker.NewRegistry()

	cleanupRepo, err := adapter.NewLogCleanupRepo(db)
	if err != nil {
		return nil, nil, err
	}
	// LogCleanupHandler 需要 concrete 仓储的实现（DeleteRowsBefore 不在
	// logcleanup.Repository 接口里——那是生产执行专用的能力）。
	if err := registry.Register(logcleanup.NewTaskHandler(cleanupRepo)); err != nil {
		return nil, nil, err
	}

	// 数据库备份/优化：执行器仍需要 mysqldump 与对象存储，当前注册为
	// 「明确失败」的处理器，让运维在任务列表里看到原因而不是永久 pending。
	if err := registry.Register(database.NewNotWiredHandler()); err != nil {
		return nil, nil, err
	}

	if len(registry.Kinds()) == 0 {
		return nil, nil, errors.New("worker: 没有任何可执行的任务类型（装配缺口）")
	}
	slog.Info("已注册任务处理器", slog.Any("kinds", registry.Kinds()))
	return queue, registry, nil
}
