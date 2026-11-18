// Command init-test-db 初始化测试库：建库 + 跑迁移 + 校验关键约束。
//
// 与 ops/scripts/init-test-db.sh 等价，但**不依赖 mysql 客户端**——
// 本机没有 mysql.exe，用 Go 直连是唯一可靠方式。
//
// 安全闸（与 shell 版一致）：
//   - 库名必须以 _test 结尾
//   - 只允许本机 host
//   - 系统库黑名单
//
// 用法：
//
//	DB_HOST=127.0.0.1 DB_USER=idc DB_PASSWORD=xxx \
//	  go run ./ops/scripts/cmd/init-test-db -db idc_test [-drop-first]
package main

import (
	"database/sql"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	_ "github.com/go-sql-driver/mysql"
)

func main() {
	dbName := flag.String("db", "idc_test", "测试库名（必须以 _test 结尾）")
	dropFirst := flag.Bool("drop-first", false, "先 DROP 再建（仅测试库）")
	migrationsDir := flag.String("migrations", "db/migrations", "迁移目录")
	flag.Parse()

	if err := run(*dbName, *dropFirst, *migrationsDir); err != nil {
		fmt.Fprintln(os.Stderr, "失败:", err)
		os.Exit(1)
	}
}

func run(dbName string, dropFirst bool, migrationsDir string) error {
	// ── 安全闸 1：库名后缀 ──────────────────────────────────────
	if !strings.Contains(dbName, "_test") {
		return fmt.Errorf("拒绝：库名 %q 不含 _test。本工具只用于测试库", dbName)
	}
	// ── 安全闸 2：系统库黑名单 ──────────────────────────────────
	switch dbName {
	case "mysql", "information_schema", "performance_schema", "sys":
		return fmt.Errorf("拒绝：%s 是系统库", dbName)
	}

	host := os.Getenv("DB_HOST")
	if host == "" {
		host = "127.0.0.1"
	}
	// ── 安全闸 3：只允许本机 ────────────────────────────────────
	switch host {
	case "127.0.0.1", "localhost", "::1":
	default:
		return fmt.Errorf("拒绝：DB_HOST=%q 不是本机", host)
	}

	user := os.Getenv("DB_USER")
	if user == "" {
		return fmt.Errorf("缺少 DB_USER")
	}
	pass := os.Getenv("DB_PASSWORD")
	port := os.Getenv("DB_PORT")
	if port == "" {
		port = "3306"
	}

	dsn := fmt.Sprintf("%s:%s@tcp(%s:%s)/?parseTime=true&multiStatements=false",
		user, pass, host, port)
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return fmt.Errorf("打开连接: %w", err)
	}
	defer db.Close()
	if perr := db.Ping(); perr != nil {
		return fmt.Errorf("连接失败: %w", perr)
	}

	// ── 建库 ────────────────────────────────────────────────────
	if dropFirst {
		fmt.Printf("==> DROP DATABASE %s\n", dbName)
		if _, derr := db.Exec("DROP DATABASE IF EXISTS `" + dbName + "`"); derr != nil {
			return fmt.Errorf("drop: %w", derr)
		}
	}
	fmt.Printf("==> CREATE DATABASE %s\n", dbName)
	if _, cerr := db.Exec("CREATE DATABASE IF NOT EXISTS `" + dbName +
		"` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); cerr != nil {
		return fmt.Errorf("create: %w", cerr)
	}

	// ── 执行迁移 ────────────────────────────────────────────────
	files, err := filepath.Glob(filepath.Join(migrationsDir, "*.up.sql"))
	if err != nil {
		return err
	}
	sort.Strings(files)
	if len(files) == 0 {
		return fmt.Errorf("%s 下没有 *.up.sql", migrationsDir)
	}

	// 切到目标库
	scoped, err := sql.Open("mysql", fmt.Sprintf(
		"%s:%s@tcp(%s:%s)/%s?parseTime=true&multiStatements=false",
		user, pass, host, port, dbName))
	if err != nil {
		return err
	}
	defer scoped.Close()

	fmt.Printf("==> 执行迁移（%d 个文件）\n", len(files))
	for _, f := range files {
		body, rerr := os.ReadFile(f)
		if rerr != nil {
			return rerr
		}
		stmts := splitSQL(string(body))
		for _, s := range stmts {
			if _, eerr := scoped.Exec(s); eerr != nil {
				return fmt.Errorf("%s: %w", filepath.Base(f), eerr)
			}
		}
		fmt.Printf("  ✓ %s（%d 条语句）\n", filepath.Base(f), len(stmts))
	}

	// ── 校验关键约束 ────────────────────────────────────────────
	type req struct{ table, index string }
	required := []req{
		{"finance_refunds", "uk_user_idem"},  // 退款幂等
		{"finance_funding_lots", "uk_entry"}, // 批次来源唯一
	}
	fmt.Println("==> 校验关键唯一索引")
	for _, r := range required {
		var n int
		qerr := scoped.QueryRow(
			`SELECT COUNT(*) FROM information_schema.statistics
			 WHERE table_schema=? AND table_name=? AND index_name=?`,
			dbName, r.table, r.index).Scan(&n)
		if qerr != nil {
			return fmt.Errorf("校验 %s.%s: %w", r.table, r.index, qerr)
		}
		if n == 0 {
			return fmt.Errorf("缺失关键约束 %s.%s —— 迁移不完整", r.table, r.index)
		}
		fmt.Printf("  ✓ %s.%s\n", r.table, r.index)
	}

	var total int
	if err := scoped.QueryRow(
		"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=?",
		dbName).Scan(&total); err != nil {
		return err
	}
	fmt.Printf("==> 完成：%s 共 %d 张表\n", dbName, total)
	return nil
}

// splitSQL 按分号切分（本项目迁移无存储过程，简单切分安全），并剔除纯注释行。
func splitSQL(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ";") {
		var keep []string
		for _, ln := range strings.Split(part, "\n") {
			t := strings.TrimSpace(ln)
			if t == "" || strings.HasPrefix(t, "--") {
				continue
			}
			keep = append(keep, ln)
		}
		if j := strings.TrimSpace(strings.Join(keep, "\n")); j != "" {
			out = append(out, j)
		}
	}
	return out
}
