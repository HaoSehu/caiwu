// Package main 是 ETL 与数据运维工具（非守护进程，按需执行）。
//
// 为什么独立二进制（P0 R-11）：
//
//	迁移工具必须绕过业务「唯一写口」（如 finance:rebuild 直接 delete/insert），
//	这种能力**不能**与业务代码共用同一入口，否则会破坏写口的排他性。
//
// 子命令（P5 实现）：
//
//	etl migrate     数据迁移（幂等、可重跑、带校验和）
//	etl archive     归档（导出 → 校验 → 清除 → 演练）
//	etl reconcile   对账（复用 finance hot-standby-drift 三方比对）
//
// P2 阶段：仅搭骨架。
package main

import (
	"fmt"
	"log/slog"
	"os"
	_ "time/tzdata" // 把时区数据库编进二进制（无 Docker 部署时宿主可能缺 tzdata）
)

var (
	version   = "dev"
	commit    = "unknown"
	buildTime = "unknown"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	slog.Info("etl",
		slog.String("cmd", os.Args[1]),
		slog.String("version", version),
		slog.String("commit", commit),
		slog.String("build_time", buildTime),
	)

	switch os.Args[1] {
	case "migrate", "archive", "reconcile":
		fmt.Fprintf(os.Stderr, "subcommand %q 尚未实现（P5 落地）\n", os.Args[1])
		os.Exit(1)
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "未知子命令: %s\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `caiwu-etl — 数据迁移与运维工具

用法:
  caiwu-etl <subcommand> [flags]

子命令:
  migrate     数据迁移（幂等、可重跑、带校验和）
  archive     归档（导出 → 校验 → 清除 → 演练）
  reconcile   对账（复用 finance hot-standby-drift 三方比对）
`)
}
