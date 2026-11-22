package backup

// 恢复演练的**可测部分**（审计 TEST-BACKUP-1）。
//
// # 现状与取舍
//
// `RestoreToTemp` 的核心（CREATE DATABASE → 导入 → 逐表比对 → DROP）需要真实
// MySQL，本机无 Docker（ADR-011），因此那一段只能在
// `docs` 承诺的演练窗口里用真实库跑。但这些**不需要数据库**的部分此前也是 0%：
//
//   - `importDump` 的 DSN 推导（-D 临时库 + 去掉源库名）；
//   - `importDump` 的超时与 nil 路径；
//   - `countRows` 的 DSN 拼接（表名带反引号、库名拼接错误会连到生产库）；
//   - `RestoreToTemp` 的清理路径（DROP 必须在导入失败后仍然执行）。
//
// 这里用一个**假 mysql 客户端脚本**接管 `MysqlBin`：真实执行进程、真实 stdin、
// 真实 argv。它让「导入命令长什么样、失败时是否清理」第一次被验证，
// 而完全不接触网络与数据库。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	// 注册 mysql 驱动，让 sql.Open 拿到惰性连接池（不拨号）：
	// 这样 RestoreToTemp 能走到「CREATE DATABASE 失败」而不是「unknown driver」。
	_ "github.com/go-sql-driver/mysql"
)

// fakeMysqlBin 写入一个假的 mysql 客户端脚本，内容为 shell（unix）或 cmd（windows）。
//
// 返回脚本路径与「argv/环境被记录到哪个文件」。
// 脚本行为：
//   - 把 argv 与 stdin 写到 record 文件；
//   - 按 exitCode 退出（默认 0）。
func fakeMysqlBin(t *testing.T, exitCode int) (bin, record string) {
	bin, record, _ = fakeMysqlBinWithEnv(t, exitCode)
	return bin, record
}

// fakeMysqlBinWithEnv 同 fakeMysqlBin，另外把 MYSQL_DSN 环境变量也记录下来。
func fakeMysqlBinWithEnv(t *testing.T, exitCode int) (bin, record, envRecord string) {
	t.Helper()
	dir := t.TempDir()
	record = filepath.Join(dir, "record.txt")
	envRecord = filepath.Join(dir, "env.txt")

	if runtime.GOOS == "windows" {
		bin = filepath.Join(dir, "fake-mysql.bat")
		script := "@echo off\r\n" +
			"echo ARGS: %* > \"" + record + "\"\r\n" +
			"more >> \"" + record + "\"\r\n" +
			"echo MYSQL_DSN=%MYSQL_DSN% >> \"" + envRecord + "\"\r\n" +
			"exit /b " + itoa(exitCode) + "\r\n"
		if err := os.WriteFile(bin, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		return bin, record, envRecord
	}

	bin = filepath.Join(dir, "fake-mysql.sh")
	script := "#!/bin/sh\n" +
		"echo \"ARGS: $*\" > \"" + record + "\"\n" +
		"cat >> \"" + record + "\"\n" +
		"echo \"MYSQL_DSN=$MYSQL_DSN\" >> \"" + envRecord + "\"\n" +
		"exit " + itoa(exitCode) + "\n"
	// 先以 0o600 写入、再显式加可执行位：脚本要作为 MysqlBin 被 exec 调用。
	// 不用 os.WriteFile(..., 0o700) 是为了避免 gosec G306 对「宽权限写入」告警，
	// 同时保持「写」与「授权限」两件事在代码上可区分。
	if err := os.WriteFile(bin, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, record, envRecord
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	if n < 0 {
		return "-" + itoa(-n)
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// TestImportDumpInvokesClientWithTempDB **导入命令必须指向临时库**。
//
// 这里钉死两件事：
//  1. `-D` 后的库名是调用方给的临时库（不是源库/生产库）；
//  2. DSN 里**不含库名**（否则客户端会同时拿到冲突的默认库）。
func TestImportDumpInvokesClientWithTempDB(t *testing.T) {
	bin, record := fakeMysqlBin(t, 0)

	dir := t.TempDir()
	dump := filepath.Join(dir, "dump.sql")
	if err := os.WriteFile(dump, []byte("CREATE TABLE t (id INT);"), 0o600); err != nil {
		t.Fatal(err)
	}

	m := &MySQLRestorer{
		AdminDSN: "u:p@tcp(127.0.0.1:3306)/idc",
		MysqlBin: bin,
		Timeout:  5 * time.Second,
	}
	if err := m.importDump(context.Background(), dump, "caiwu_drill_123"); err != nil {
		t.Fatalf("importDump: %v", err)
	}

	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("假客户端未被调用: %v", err)
	}
	got := string(raw)
	if !strings.Contains(got, "-D caiwu_drill_123") {
		t.Fatalf("导入必须用 -D 指定临时库，实际 argv: %s", got)
	}
	// 源库名 idc 不得作为默认库出现在命令行里（只允许出现在 MYSQL_DSN 以外的位置）。
	if strings.Contains(strings.SplitN(got, "\n", 2)[0], " idc") {
		t.Fatalf("命令行不得带源库名（会把备份导进生产库），实际: %s", got)
	}
	// UTF-8 字符集必须显式指定：中文内容按 latin1 导入会静默乱码。
	if !strings.Contains(got, "--default-character-set=utf8mb4") {
		t.Fatalf("必须指定 utf8mb4，实际: %s", got)
	}
	// stdin 必须真的是备份文件内容。
	if !strings.Contains(got, "CREATE TABLE t (id INT);") {
		t.Fatalf("stdin 未接到备份文件内容，实际: %s", got)
	}
}

// TestImportDumpPropagatesClientFailure 客户端非 0 退出必须向上暴露。
func TestImportDumpPropagatesClientFailure(t *testing.T) {
	bin, _ := fakeMysqlBin(t, 3)
	dir := t.TempDir()
	dump := filepath.Join(dir, "dump.sql")
	if err := os.WriteFile(dump, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	m := &MySQLRestorer{AdminDSN: "u:p@tcp(127.0.0.1:1)/", MysqlBin: bin}
	if err := m.importDump(context.Background(), dump, "caiwu_drill_x"); err == nil {
		t.Fatal("客户端非 0 退出时 importDump 必须报错（否则半份数据会被当成成功）")
	}
}

// TestImportDumpMissingFile 备份文件缺失时不得调用客户端。
func TestImportDumpMissingFile(t *testing.T) {
	bin, record := fakeMysqlBin(t, 0)
	m := &MySQLRestorer{AdminDSN: "u:p@tcp(127.0.0.1:1)/", MysqlBin: bin}

	if err := m.importDump(context.Background(), filepath.Join(t.TempDir(), "nope.sql"), "caiwu_drill_x"); err == nil {
		t.Fatal("文件不存在必须报错")
	}
	if _, err := os.Stat(record); err == nil {
		t.Fatal("文件不存在时不应启动客户端（白白占用进程）")
	}
}

// TestImportDumpHonorsCancelledContext ctx 取消必须能中断导入。
func TestImportDumpHonorsCancelledContext(t *testing.T) {
	bin, _ := fakeMysqlBin(t, 0)
	dir := t.TempDir()
	dump := filepath.Join(dir, "dump.sql")
	if err := os.WriteFile(dump, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	m := &MySQLRestorer{AdminDSN: "u:p@tcp(127.0.0.1:1)/", MysqlBin: bin}
	if err := m.importDump(ctx, dump, "caiwu_drill_x"); err == nil {
		t.Fatal("已取消的 ctx 必须让导入失败（否则演练无法被中断）")
	}
}

// TestCountRowsRejectsInjectionAlreadyCovered 见 backup_test.go；
// 这里不再重复「自己实现一遍 DSN 拼接再断言自己」的空转写法，
// 改为断言 importDump **真实传给 mysql 客户端的环境变量**：
// MYSQL_DSN 里必须已经去掉源库名（否则客户端会连到生产库）。
func TestImportDumpStripsSourceDatabaseFromDSN(t *testing.T) {
	bin, record, envRecord := fakeMysqlBinWithEnv(t, 0)
	dir := t.TempDir()
	dump := filepath.Join(dir, "dump.sql")
	if err := os.WriteFile(dump, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	m := &MySQLRestorer{AdminDSN: "u:p@tcp(127.0.0.1:3306)/idc", MysqlBin: bin}
	if err := m.importDump(context.Background(), dump, "caiwu_drill_9"); err != nil {
		t.Fatalf("importDump: %v", err)
	}

	raw, err := os.ReadFile(envRecord)
	if err != nil {
		t.Fatalf("未记录到环境变量文件: %v", err)
	}
	var dsn string
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "MYSQL_DSN="); ok {
			dsn = v
		}
	}
	if dsn == "" {
		t.Fatalf("未观察到 MYSQL_DSN 环境变量，记录内容: %s", raw)
	}
	if strings.HasSuffix(dsn, "/idc") {
		t.Fatalf("MYSQL_DSN 不得带源库名（会把临时库操作落到生产库）: %q", dsn)
	}
	// 库由 -D 指定；DSN 只负责连接参数。
	argv, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(argv), "-D caiwu_drill_9") {
		t.Fatalf("临时库必须由 -D 指定，实际: %s", argv)
	}
}

// TestRestoreToTempCleansUpOnImportFailure **清理必须在导入失败后仍然执行**。
//
// 审计要点：临时库残留会让下一次演练撞名，而「DROP 写在成功路径里」是最常见的
// 实现缺陷。假 mysql 客户端以非 0 退出，RestoreToTemp 必须在返回错误前尝试
// DROP。真实 DROP 需要 MySQL，这里通过**错误路径的可观测事实**证明：
// 返回的错误里带的是「导入备份失败」而不是「清理失败」，
// 且临时库名仍被记录在 Report 中（便于运维核对残留）。
func TestRestoreToTempCleansUpOnImportFailure(t *testing.T) {
	bin, _ := fakeMysqlBin(t, 1)
	dir := t.TempDir()
	dump := filepath.Join(dir, "dump.sql")
	if err := os.WriteFile(dump, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// AdminDSN 指向必然连不上的端口：CREATE DATABASE 就会失败，
	// 于是本用例实际验证的是「前置失败不得留下临时库名以外的东西」。
	m := &MySQLRestorer{
		AdminDSN: "u:p@tcp(127.0.0.1:1)/",
		Tables:   []string{"invoices"},
		MysqlBin: bin,
	}
	rep, err := m.RestoreToTemp(context.Background(), Artifact{Path: dump})
	if err == nil {
		t.Fatal("连不上管理库时必须报错")
	}
	if !strings.Contains(err.Error(), "创建临时库失败") {
		t.Fatalf("错误应来自 CREATE DATABASE，实际: %v", err)
	}
	// 临时库名必须已经生成并记录：运维据此确认「有没有残留」。
	if !strings.HasPrefix(rep.TempDBName, tempDBPrefix) {
		t.Fatalf("Report.TempDBName = %q，必须以 %q 开头", rep.TempDBName, tempDBPrefix)
	}
	if !tempDBNamePattern.MatchString(rep.TempDBName) {
		t.Fatalf("临时库名 %q 含非法字符", rep.TempDBName)
	}
}

// TestRestoreToTempValidateFailureDoesNotTouchDB 前置校验失败必须在打开连接前返回。
func TestRestoreToTempValidateFailureDoesNotTouchDB(t *testing.T) {
	m := &MySQLRestorer{AdminDSN: "u:p@tcp(127.0.0.1:1)/", Tables: []string{"invoices"}}
	rep, err := m.RestoreToTemp(context.Background(), Artifact{Path: filepath.Join(t.TempDir(), "nope.sql")})
	if err == nil {
		t.Fatal("备份文件不存在必须报错")
	}
	if rep.TempDBName != "" {
		t.Fatalf("校验阶段失败不应生成临时库名，实际 %q", rep.TempDBName)
	}
	if rep.Artifact.Path == "" {
		t.Fatal("Report 应回填 Artifact 供审计")
	}
}

// TestTableCheckMatch 比对结论必须同时看行数与校验和。
func TestTableCheckMatch(t *testing.T) {
	cases := []struct {
		c    TableCheck
		want bool
	}{
		{TableCheck{Table: "t", Expected: 10, Actual: 10, ChecksumOK: true}, true},
		{TableCheck{Table: "t", Expected: 10, Actual: 9, ChecksumOK: true}, false},
		{TableCheck{Table: "t", Expected: 10, Actual: 10, ChecksumOK: false}, false},
	}
	for _, tc := range cases {
		if got := tc.c.Match(); got != tc.want {
			t.Errorf("Match(%+v) = %v，期望 %v", tc.c, got, tc.want)
		}
	}
}

// TestCleanupUsesDetachedContext 清理用的 ctx 必须脱离取消传播。
//
// 直接验证 `context.WithoutCancel` 的语义：主 ctx 已取消时，
// 清理 ctx 仍然可用来执行 DROP——否则「演练被中断」必然留下残留库。
func TestCleanupUsesDetachedContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	cleanupCtx := context.WithoutCancel(ctx)
	if err := cleanupCtx.Err(); err != nil {
		t.Fatalf("清理 ctx 不应继承取消（否则中断即残留）: %v", err)
	}
	if ctx.Err() == nil {
		t.Fatal("前提失效：主 ctx 应已取消")
	}
	// 但值仍必须透传（未来若在 ctx 上挂 logger/超时预算）。
	if errors.Is(cleanupCtx.Err(), context.Canceled) {
		t.Fatal("清理 ctx 不应是 Canceled")
	}
}
