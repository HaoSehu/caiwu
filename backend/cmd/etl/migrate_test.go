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
	// 当前 2，回滚 2 步 → 范围 [1,2]，两步都是 finance。
	if hit := financeFilesInRange(dir, 2, 2); len(hit) != 2 {
		t.Fatalf("回滚 2 步应识别 2 个财务迁移，实际 %v", hit)
	}
	// 当前 2，回滚 1 步 → 只回 000002。
	if got := financeFilesInRange(dir, 2, 1); len(got) != 1 {
		t.Errorf("回滚 1 步只应命中 000002，实际 %v", got)
	}
	if got := financeFilesInRange(dir, -1, 1); len(got) != 0 {
		t.Errorf("无已应用迁移时不应命中，实际 %v", got)
	}
}

// TestFinanceFilesInRangeIgnoresAlreadyAppliedFinance **核心回归**。
//
// 历史上执行过 000001_init_finance，但本次只回滚 000042（非财务）——
// 不得因为「库里有过财务迁移」而拒绝。旧语义会把任何回滚都拒掉。
func TestFinanceFilesInRangeIgnoresAlreadyAppliedFinance(t *testing.T) {
	dir := writeMigrations(t,
		"000001_init_finance.up.sql",
		"000010_billing.up.sql",
		"000042_sms_write_path.up.sql",
	)
	// 当前 42，回滚 1 步 → 只回 000042，必须放行。
	if got := financeFilesInRange(dir, 42, 1); len(got) != 0 {
		t.Fatalf("回滚 000042 不应触发财务红线，实际 %v", got)
	}
	// 回滚 3 步 → 含 000001，必须拦截。
	if got := financeFilesInRange(dir, 42, 3); len(got) != 1 {
		t.Fatalf("回滚到 000001 必须拦截，实际 %v", got)
	}
}

// TestFinanceFilesInRangeIgnoresNonFinance billing 等其它域不触发红线。
func TestFinanceFilesInRangeIgnoresNonFinance(t *testing.T) {
	dir := writeMigrations(t, "000010_billing.up.sql", "000019_sms.up.sql")
	if got := financeFilesInRange(dir, 20, 2); len(got) != 0 {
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

// TestRunMigrateForceRequiresConfirmAndVersion：force 必须双确认。
//
// dirty 时它是唯一恢复路径——但它直接改写 schema_migrations 而不执行 SQL，
// 所以在 schema 中间态下误用会把库停在「既非旧版也非新版」。缺 --yes 或
// 缺 --version 都必须拒绝（**不给默认版本**：猜一个比拒绝更危险）。
func TestRunMigrateForceRequiresConfirmAndVersion(t *testing.T) {
	cases := []struct {
		name string
		args []string
		conf bool
	}{
		{"缺 --yes", []string{"--version", "46"}, false},
		{"缺 --version", []string{"--yes"}, true},
		{"都为缺", []string{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// connector 为 nil：参数校验必须先于任何 mg 调用发生，
			// 否则这里会 panic —— panic 本身就是回归信号。
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("参数校验不应触碰迁移器: %v", r)
				}
			}()
			if code := runMigrateForce(nil, tc.args, 10, true, tc.conf); code == exitOK {
				t.Fatalf("%s 仍返回成功", tc.name)
			}
		})
	}
}

// TestMigrateAcceptsForceAction：force 必须在动作白名单里。
//
// **这条是回归用例**：force 子命令的实现早已写好，但白名单漏了它，
// 导致 `etl migrate force` 恒报「未知动作」。静态检查看不出来（分支存在），
// 只有真正跑一遍才会暴露——正是第一次真库执行踩到的。
//
// 断言方式：传入一个**必然失败于后续步骤**的参数组合，若动作被接受，
// 返回的错误应是「配置/连接」类（exitConfig/exitConnect），而不是
// 「未知动作」（exitUsage）。
func TestMigrateAcceptsForceAction(t *testing.T) {
	for _, action := range []string{"status", "up", "down", "force"} {
		// 清空 DB_* 让它在配置阶段就失败，避免真的连库。
		for _, k := range []string{"DB_HOST", "DB_USER", "DB_PASSWORD", "DB_NAME"} {
			t.Setenv(k, "")
		}
		t.Setenv("APP_ENV", "local")
		code := runMigrate([]string{action})
		if code == exitUsage {
			t.Errorf("动作 %q 被判为未知动作（应通过白名单）", action)
		}
	}
}
