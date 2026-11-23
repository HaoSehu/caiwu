// Package main 是 ETL 与数据运维工具（非守护进程，按需执行）。
//
// 为什么独立二进制（P0 R-11）：
//
//	迁移工具必须绕过业务「唯一写口」（如 finance:rebuild 直接 delete/insert），
//	这种能力**不能**与业务代码共用同一入口，否则会破坏写口的排他性。
//
// 子命令：
//
//	etl migrate     数据库迁移（golang-migrate 库调用；status/up/down）
//	etl archive     归档（导出 → 校验 → 清除 → 演练）—— P5 落地
//	etl reconcile   对账（复用 finance hot-standby-drift 三方比对）—— P5 落地
//
// 《重构任务文档》第二节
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
	case "migrate":
		os.Exit(runMigrate(os.Args[2:]))
	case "data":
		os.Exit(runData(os.Args[2:]))
	case "archive", "reconcile":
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
  migrate     数据库迁移（golang-migrate 库调用）
                status            当前版本
                up [--dry-run]    执行全部迁移
                down --yes [--steps N]  回滚（财务域禁止）
  data        数据迁移（老库 → 新库，幂等 + 对账）
                --yes --dry-run --batch N
                需要 LEGACY_DB_HOST / LEGACY_DB_USER / LEGACY_DB_NAME
                （LEGACY_DB_PASSWORD / LEGACY_DB_PORT 可选）
  archive     归档（导出 → 校验 → 清除 → 演练，P5）
  reconcile   对账（复用 finance hot-standby-drift 三方比对，P5）

迁移目录默认 <可执行文件目录>/db/migrations，可用 --dir 覆盖。
`)
}
