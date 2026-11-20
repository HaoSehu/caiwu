package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCheckAllReturnsEveryItem 必须返回全部检查项（不只第一个失败）。
//
// 与 config.Load 同一设计：一次报全部问题，避免反复重启试错。
func TestCheckAllReturnsEveryItem(t *testing.T) {
	results := CheckAll()
	if len(results) != 3 {
		t.Fatalf("应检查 3 项，实际 %d", len(results))
	}
	names := map[string]bool{}
	for _, r := range results {
		names[r.Name] = true
		if r.Detail == "" {
			t.Errorf("%s 的 Detail 不应为空（成功也要给确认信息）", r.Name)
		}
	}
	for _, want := range []string{"时区数据库", "CA 根证书", "临时目录"} {
		if !names[want] {
			t.Errorf("缺少检查项 %q", want)
		}
	}
}

// TestFatalReturnsEmptyWhenAllOK 全部通过时应返回空串。
func TestFatalReturnsEmptyWhenAllOK(t *testing.T) {
	allOK := []CheckResult{
		{Name: "a", OK: true, Detail: "ok"},
		{Name: "b", OK: true, Detail: "ok"},
	}
	if got := Fatal(allOK); got != "" {
		t.Errorf("全部通过时应返回空串，实际 %q", got)
	}
}

// TestFatalReportsFirstFatalFailure **只报告致命项**，忽略非致命失败。
//
// 这是 2026-11-18 的重要修正：CA 证书在开发机（尤其 Windows）常为空池，
// 但本地不发 HTTPS 出站请求，不该阻止启动。若把所有失败都当致命，
// 本机就永远起不来。
func TestFatalReportsFirstFatalFailure(t *testing.T) {
	mixed := []CheckResult{
		{Name: "a", OK: true, Detail: "ok", Fatal: true},
		{Name: "b", OK: false, Detail: "缺 tzdata", Fatal: true},
		{Name: "c", OK: false, Detail: "缺证书", Fatal: false},
	}
	got := Fatal(mixed)
	if !strings.Contains(got, "b") || !strings.Contains(got, "缺 tzdata") {
		t.Errorf("应报告第一个**致命**失败项，实际 %q", got)
	}

	// 只有非致命失败时，Fatal 应返回空（可启动）
	onlyWarn := []CheckResult{
		{Name: "c", OK: false, Detail: "缺证书", Fatal: false},
	}
	if got := Fatal(onlyWarn); got != "" {
		t.Errorf("只有非致命失败时应可启动，实际 %q", got)
	}
	if ws := Warnings(onlyWarn); len(ws) != 1 || !strings.Contains(ws[0], "缺证书") {
		t.Errorf("应把非致命失败列入警告，实际 %v", ws)
	}
}

// TestTimezoneAvailable 当前环境应能加载 UTC 与 Asia/Shanghai。
//
// 若这条失败，说明**本机缺 tzdata**——正是本包要提前发现的问题。
func TestTimezoneAvailable(t *testing.T) {
	r := checkTimezone()
	if !r.OK {
		t.Skipf("本机缺时区数据库（这本身是有效发现）: %s", r.Detail)
	}
}

// TestCACertsAvailable 当前环境应有系统根证书。
func TestCACertsAvailable(t *testing.T) {
	r := checkCACerts()
	if !r.OK {
		t.Skipf("本机缺 CA 根证书（这本身是有效发现）: %s", r.Detail)
	}
}

// TestTempDirWritable 临时目录必须可写（备份/归档依赖）。
func TestTempDirWritable(t *testing.T) {
	r := checkTempDir()
	if !r.OK {
		t.Fatalf("临时目录不可写: %s", r.Detail)
	}
}

// TestTempDirUnwritableReportsError 临时目录不可写时必须报错。
//
// 跨平台注意：`os.TempDir()` 在 Unix 读 `TMPDIR`，在 Windows 读 `TEMP`/`TMP`。
// 只设 `TMPDIR` 在 Windows 上不会生效——这是本测试第一版失败的原因。
func TestTempDirUnwritableReportsError(t *testing.T) {
	keys := []string{"TMPDIR", "TEMP", "TMP"}
	orig := map[string]string{}
	for _, k := range keys {
		orig[k] = os.Getenv(k)
	}
	defer func() {
		for _, k := range keys {
			if orig[k] == "" {
				_ = os.Unsetenv(k)
			} else {
				_ = os.Setenv(k, orig[k])
			}
		}
	}()
	bad := filepath.Join(os.TempDir(), "caiwu-nonexistent", "nested")
	for _, k := range keys {
		_ = os.Setenv(k, bad)
	}

	r := checkTempDir()
	if r.OK {
		t.Fatal("TMPDIR 不可写时应报告失败")
	}
	if !strings.Contains(r.Detail, "不可写") && !strings.Contains(r.Detail, "写入失败") {
		t.Errorf("错误描述应说明不可写: %s", r.Detail)
	}
}
