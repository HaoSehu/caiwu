package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestVersionOf 版本号从文件名解析：迁移目录里的编号是排序与「是否已应用」的唯一依据。
func TestVersionOf(t *testing.T) {
	cases := map[string]int{
		"000001_init_finance.up.sql":          1,
		"000002_finance_idempotency.down.sql": 2,
		"000010_billing.up.sql":               10,
		"no_number_prefix.up.sql":             -1,
		"bad_0001_x.up.sql":                   -1,
		"_leading_underscore.up.sql":          -1,
	}
	for name, want := range cases {
		if got := versionOf(name); got != want {
			t.Errorf("versionOf(%q) = %d, want %d", name, got, want)
		}
	}
}

// writeMigrations 在临时目录里造一批迁移文件名（内容无关，只要文件名）。
func writeMigrations(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("-- noop\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", n, err)
		}
	}
	return dir
}

// TestPendingUpCount 只数「编号大于当前版本」的 up 文件。
func TestPendingUpCount(t *testing.T) {
	dir := writeMigrations(t,
		"000001_a.up.sql", "000001_a.down.sql",
		"000002_b.up.sql", "000002_b.down.sql",
		"000010_c.up.sql", "000010_c.down.sql",
	)
	if got := pendingUpCount(dir, -1); got != 3 {
		t.Errorf("当前无迁移时应待执行 3 个，实际 %d", got)
	}
	if got := pendingUpCount(dir, 2); got != 1 {
		t.Errorf("当前版本 2 时应待执行 1 个，实际 %d", got)
	}
	if got := pendingUpCount(dir, 10); got != 0 {
		t.Errorf("已是最新时应待执行 0 个，实际 %d", got)
	}
}

// TestFinanceFilesInRange 财务域迁移必须被识别（down 的红线闸）。
//
// 只拦「已应用」的（编号 <= 当前版本）：未应用的财务迁移根本不会被回滚，
// 报出来只会制造噪音。
func TestFinanceFilesInRange(t *testing.T) {
	dir := writeMigrations(t,
		"000001_init_finance.up.sql", "000001_init_finance.down.sql",
		"000002_finance_idempotency.up.sql",
		"000010_billing.up.sql",
	)
	hit := financeFilesInRange(dir, 2)
	if len(hit) != 2 {
		t.Fatalf("应识别 2 个财务迁移，实际 %v", hit)
	}
	if got := financeFilesInRange(dir, 1); len(got) != 1 {
		t.Errorf("当前版本 1 时只应命中 000001，实际 %v", got)
	}
	if got := financeFilesInRange(dir, -1); len(got) != 0 {
		t.Errorf("无已应用迁移时不应命中，实际 %v", got)
	}
}

// TestFinanceFilesInRangeIgnoresNonFinance billing 等其它域不触发红线。
func TestFinanceFilesInRangeIgnoresNonFinance(t *testing.T) {
	dir := writeMigrations(t, "000010_billing.up.sql", "000019_sms.up.sql")
	if got := financeFilesInRange(dir, 20); len(got) != 0 {
		t.Fatalf("非财务域不应命中，实际 %v", got)
	}
}

// TestFlagParsing 支持 --key value 与 --key=value 两种写法。
func TestFlagParsing(t *testing.T) {
	args := []string{"--dir", "db/migrations", "--steps=3"}
	if got := flagValue(args, "--dir", ""); got != "db/migrations" {
		t.Errorf("--dir 解析失败: %q", got)
	}
	if got := flagValue(args, "--steps", ""); got != "3" {
		t.Errorf("--steps= 解析失败: %q", got)
	}
	if got := flagValue(args, "--missing", "def"); got != "def" {
		t.Errorf("缺省值应保留: %q", got)
	}
	if !hasFlag(args, "--dir") || hasFlag(args, "--yes") {
		t.Error("hasFlag 判定错误")
	}
}
