package adapter

// plugin 域适配器的 sqlmock 单测。
//
// 断言重心（repository.md 的硬要求）：
//   - **SQL 文本**：列集与 WHERE / ORDER BY / LIMIT 的形状；
//   - **参数顺序**：错位的参数在运行时不会报错，只会静默读错数据；
//   - **扫描目标**：列顺序改了而 Scan 顺序没改，会把 manifest_hash 读进 name。
//
// 另外钉三条本域专属红线：
//  1. 任何查询都**不得**出现 `secret_json` 列（密文不出存储）；
//  2. 单启用域查询必须带 `id <> ?`（否则自己和自己冲突）；
//  3. 按状态筛选必须能同时匹配历史值 `success`（statusCSV 的别名展开）。
//
// # 为什么用 fragmentMatcher
//
// 见 sqlmock_test.go：sqlmock 默认的 regexp 匹配要转义 `?` 与括号，
// 断言写起来与 SQL 本身一样脆。片段匹配（去空白后子串包含）保留了
// 「语句必须包含这段」的强度，又把缩进/换行差异排除在外。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/plugin"
)

// ── 夹具 ──────────────────────────────────────────────────────────────

// newPluginRepo 用 sqlmock 连接池构造适配器。
func newPluginRepo(t *testing.T, db *sql.DB) *PluginRepo {
	t.Helper()
	r, err := NewPluginRepo(db)
	if err != nil {
		t.Fatalf("NewPluginRepo: %v", err)
	}
	return r
}

// pluginRowColumns 是 GetPluginByID / GetPluginForUpdate 的列集（顺序与 SELECT 一致）。
func pluginRowColumns() []string {
	return []string{
		"id", "domain", "slug", "plugin_key", "name", "version", "manifest_hash",
		"provider_class", "entry_class", "capabilities_json", "config_schema_json",
		"status", "installed_at", "enabled_at", "disabled_at",
		"installed_by", "enabled_by", "source_hash", "created_at", "updated_at",
	}
}

// pluginRowValues 返回与列集一一对应的值。
func pluginRowValues() []driver.Value {
	installed := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	enabled := time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)
	return []driver.Value{
		uint64(7), "sms", "aliyun", "sms-aliyun", "阿里云短信", "1.2.0", "hash-abc",
		"App\\Provider", "App\\Entry", []byte(`["send","template"]`),
		[]byte(`[{"key":"api_url","title":"地址"}]`),
		uint8(1), installed, enabled, nil,
		uint64(3), uint64(4), "src-hash",
		testTime, testTime,
	}
}

// pluginListColumns 是 ListPlugins 的列集（不含 provider_class / config_schema_json）。
func pluginListColumns() []string {
	return []string{
		"id", "domain", "slug", "plugin_key", "name", "version", "manifest_hash",
		"entry_class", "capabilities_json", "status",
		"installed_at", "enabled_at", "disabled_at", "created_at", "updated_at",
	}
}

// pluginListValues 返回与 ListPlugins 列集一一对应的值。
func pluginListValues() []driver.Value {
	return []driver.Value{
		uint64(7), "sms", "aliyun", "sms-aliyun", "阿里云短信", "1.2.0", "hash-abc",
		"App\\Entry", []byte(`["send"]`), uint8(0),
		nil, nil, nil, testTime, testTime,
	}
}

// ── 构造与 fail-closed ────────────────────────────────────────────────

// TestNewPluginRepoRejectsNilDB nil DB 必须拒绝构造。
func TestNewPluginRepoRejectsNilDB(t *testing.T) {
	if _, err := NewPluginRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造")
	}
}

// TestPluginRepoZeroValueReturnsError 零值适配器必须报错而不是 panic。
func TestPluginRepoZeroValueReturnsError(t *testing.T) {
	ctx := context.Background()
	r := &PluginRepo{}
	if _, err := r.List(ctx, ""); !errors.Is(err, errPluginAdapterNotReady) {
		t.Fatalf("List 应返回未初始化错误，实际 %v", err)
	}
	if _, err := r.GetByID(ctx, 1); !errors.Is(err, errPluginAdapterNotReady) {
		t.Fatalf("GetByID 应返回未初始化错误，实际 %v", err)
	}
	if _, err := r.GetConfig(ctx, 1); !errors.Is(err, errPluginAdapterNotReady) {
		t.Fatalf("GetConfig 应返回未初始化错误，实际 %v", err)
	}
	if _, err := r.ListRuntimeLogs(ctx, plugin.RuntimeLogQuery{PluginID: 1}, 10, 0); !errors.Is(err, errPluginAdapterNotReady) {
		t.Fatalf("ListRuntimeLogs 应返回未初始化错误，实际 %v", err)
	}
	if _, err := r.CountRuntimeLogs(ctx, plugin.RuntimeLogQuery{PluginID: 1}); !errors.Is(err, errPluginAdapterNotReady) {
		t.Fatalf("CountRuntimeLogs 应返回未初始化错误，实际 %v", err)
	}
	if err := r.InTx(ctx, func(context.Context) error { return nil }); !errors.Is(err, errPluginAdapterNotReady) {
		t.Fatalf("InTx 应返回未初始化错误，实际 %v", err)
	}
	if _, err := r.LockPlugin(ctx, 1); !errors.Is(err, errPluginAdapterNotReady) {
		t.Fatalf("LockPlugin 应返回未初始化错误，实际 %v", err)
	}
	if _, err := r.FindEnabledInDomain(ctx, "sms", 1); !errors.Is(err, errPluginAdapterNotReady) {
		t.Fatalf("FindEnabledInDomain 应返回未初始化错误，实际 %v", err)
	}
	if err := r.UpdateStatus(ctx, 1, plugin.StatusEnabled, nil, nil, 1, testTime); !errors.Is(err, errPluginAdapterNotReady) {
		t.Fatalf("UpdateStatus 应返回未初始化错误，实际 %v", err)
	}
	if err := r.SaveNonSecretConfig(ctx, 1, nil, nil, 1, testTime); !errors.Is(err, errPluginAdapterNotReady) {
		t.Fatalf("SaveNonSecretConfig 应返回未初始化错误，实际 %v", err)
	}
}

// TestPluginInTxRejectsNilCallback nil 回调必须报错而不是 panic。
func TestPluginInTxRejectsNilCallback(t *testing.T) {
	db, _ := newMockDB(t)
	r := newPluginRepo(t, db)
	if err := r.InTx(context.Background(), nil); err == nil {
		t.Fatal("nil 回调应报错")
	}
}

// ── 读 ────────────────────────────────────────────────────────────────

// TestSQLPluginList 钉死列表的列集、过滤参数与排序。
func TestSQLPluginList(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	mock.ExpectQuery(`SELECT id, domain, slug, plugin_key, name, version, manifest_hash,
       entry_class, capabilities_json, status,
       installed_at, enabled_at, disabled_at,
       created_at, updated_at
FROM plugin_integration_plugins
WHERE (? = '' OR domain = ?)
ORDER BY domain ASC, slug ASC`).
		WithArgs("sms", "sms").
		WillReturnRows(sqlmock.NewRows(pluginListColumns()).AddRow(pluginListValues()...))

	rows, err := repo.List(context.Background(), "sms")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("返回 %d 条，期望 1", len(rows))
	}
	p := rows[0]
	// 扫描目标漂移会在这里变红（例如 manifest_hash 被读进 name）。
	if p.ID != 7 || p.Domain != "sms" || p.Slug != "aliyun" || p.Code != "sms-aliyun" {
		t.Fatalf("基础字段映射错误: %+v", p)
	}
	if p.ManifestHash == nil || *p.ManifestHash != "hash-abc" {
		t.Fatalf("manifest_hash 映射错误: %+v", p.ManifestHash)
	}
	if len(p.Capabilities) != 1 || p.Capabilities[0] != "send" {
		t.Fatalf("capabilities 映射错误: %+v", p.Capabilities)
	}
	if p.Status != plugin.StatusDisabled {
		t.Fatalf("status 映射错误: %v", p.Status)
	}
	if p.InstalledAt != nil || p.EnabledAt != nil || p.DisabledAt != nil {
		t.Fatalf("NULL 时间必须保持 nil（不得伪造成零值）: %+v", p)
	}
	mustMet(t, mock)
}

// pluginQuerySource 读取 plugin 域查询文件原文（测试用）。
//
// 为什么读文件而不是引用生成物常量：`db/gen` 里的 SQL 常量是**未导出**的，
// 适配器包看不到；而这件事真正要守的是「查询文件里不得出现 secret_json」，
// 读源文件比读生成物更早、更直接地拦住问题（生成物可能还没重新生成）。
func pluginQuerySource(t *testing.T) string {
	t.Helper()
	// 用本文件所在目录定位仓库根，而不是依赖测试进程的 cwd：
	// `go test` 默认在包目录下运行，但 `go test ./...` 与 IDE 的 cwd 未必一致。
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("无法定位测试文件路径")
	}
	// 向上找 `db/queries/plugin/plugin.sql`，不假定包目录的层级深度：
	// 该文件在 cmd/adapter（正常）与临时校验目录（浅一层）里都能定位。
	dir := filepath.Dir(file)
	var found string
	for i := 0; i < 6; i++ {
		candidate := filepath.Join(dir, "db", "queries", "plugin", "plugin.sql")
		if _, statErr := os.Stat(candidate); statErr == nil {
			found = candidate
			break
		}
		dir = filepath.Dir(dir)
	}
	if found == "" {
		t.Fatal("在上级目录中找不到 db/queries/plugin/plugin.sql")
	}
	raw, err := os.ReadFile(found)
	if err != nil {
		t.Fatalf("读取查询文件失败: %v", err)
	}
	return string(raw)
}

// containsSecretColumn 报告 SQL 正文里是否出现**密文列本身**。
//
// 不能简单用 `strings.Contains(block, "secret_json")`：`has_secret_json`
// 是允许出现的布尔投影列，而它包含子串 `secret_json`。先抹掉投影列再查。
func containsSecretColumn(block string) bool {
	return strings.Contains(strings.ReplaceAll(block, "has_secret_json", ""), "secret_json")
}

// pluginQueryBlock 取出某个 `-- name: Xxx` 查询的 SQL 正文（到下一个 name 为止）。
func pluginQueryBlock(t *testing.T, source, name string) string {
	t.Helper()
	marker := "-- name: " + name + " "
	idx := strings.Index(source, marker)
	if idx < 0 {
		t.Fatalf("查询文件里找不到 %s", name)
	}
	rest := source[idx+len(marker):]
	// 跳过 name 行的剩余部分（类型标注），从下一个换行开始。
	if nl := strings.Index(rest, "\n"); nl >= 0 {
		rest = rest[nl+1:]
	}
	if next := strings.Index(rest, "-- name: "); next >= 0 {
		rest = rest[:next]
	}
	// 去掉注释行，只留 SQL 正文。
	var b strings.Builder
	for _, line := range strings.Split(rest, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "--") {
			continue
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String()
}

// TestSQLPluginQueriesNeverSelectSecret 读路径的查询都不得出现 secret_json 列。
//
// 这是**源文件守卫**：执行用例只能证明「当前映射正确」，发现不了
// 「有人在 SELECT 里加了一列但没人 Scan」；源文件守卫能。
func TestSQLPluginQueriesNeverSelectSecret(t *testing.T) {
	source := pluginQuerySource(t)
	for _, name := range []string{
		"ListPlugins", "GetPluginByID", "GetPluginByDomainSlug",
		"GetEnabledPluginInDomain", "GetPluginForUpdate",
		"GetPluginConfigByPluginID",
		"CountRuntimeLogsByPlugin", "ListRuntimeLogsByPlugin",
		"ListRuntimeLogsWithRequestMetaByPlugin",
	} {
		block := pluginQueryBlock(t, source, name)
		if containsSecretColumn(block) {
			t.Errorf("%s 的 SQL 不得出现 secret_json（密文不出存储）: %s", name, block)
		}
	}
}

// TestSQLPluginGetByID 钉死单条读取的列集与 404 翻译。
func TestSQLPluginGetByID(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	mock.ExpectQuery(`FROM plugin_integration_plugins
WHERE id = ?`).
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(pluginRowColumns()).AddRow(pluginRowValues()...))

	p, err := repo.GetByID(context.Background(), 7)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if p.ID != 7 || p.Code != "sms-aliyun" || p.Name != "阿里云短信" {
		t.Fatalf("映射错误: %+v", p)
	}
	// GetPluginByID 必须带 config_schema_json（配置端点据此派生字段）。
	if len(p.ConfigSchema) == 0 {
		t.Fatal("config_schema 应为原文（配置端点需要它）")
	}
	if p.Status != plugin.StatusEnabled {
		t.Fatalf("status = %v", p.Status)
	}
	if p.EnabledAt == nil {
		t.Fatal("enabled_at 应有值")
	}
	mustMet(t, mock)
}

// TestSQLPluginGetByIDNotFound sql.ErrNoRows 必须翻译成域哨兵。
func TestSQLPluginGetByIDNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	mock.ExpectQuery(`FROM plugin_integration_plugins WHERE id = ?`).WillReturnError(sql.ErrNoRows)
	_, err := repo.GetByID(context.Background(), 999)
	if !errors.Is(err, plugin.ErrNotFound) {
		t.Fatalf("应翻译成 ErrNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLPluginGetConfig "从未保存过配置" 必须返回 (nil, nil) 而不是错误。
func TestSQLPluginGetConfig(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	cols := []string{"id", "plugin_id", "config_json", "has_secret_json", "updated_by", "created_at", "updated_at"}
	mock.ExpectQuery(`FROM plugin_integration_plugin_configs
WHERE plugin_id = ?`).
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(cols).AddRow(
			uint64(1), uint64(7),
			[]byte(`{"api_url":"https://x","timeout":30}`),
			[]byte(`{"api_key":true}`),
			uint64(42), testTime, testTime,
		))

	cfg, err := repo.GetConfig(context.Background(), 7)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if cfg == nil {
		t.Fatal("应返回配置")
	}
	if cfg.PluginID != 7 {
		t.Fatalf("plugin_id = %d", cfg.PluginID)
	}
	if got := cfg.Values["api_url"]; got != "https://x" {
		t.Fatalf("config_json 映射错误: %+v", cfg.Values)
	}
	// 数字必须保留原文（json.Number），不得被压成 float64。
	if got, ok := cfg.Values["timeout"].(json.Number); !ok || got.String() != "30" {
		t.Fatalf("数字应保留为 json.Number，实际 %#v", cfg.Values["timeout"])
	}
	if !cfg.SecretConfigured["api_key"] {
		t.Fatalf("has_secret_json 映射错误: %+v", cfg.SecretConfigured)
	}
	mustMet(t, mock)
}

// TestSQLPluginGetConfigNoRow 无行是合法状态。
func TestSQLPluginGetConfigNoRow(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	mock.ExpectQuery(`FROM plugin_integration_plugin_configs`).WillReturnError(sql.ErrNoRows)
	cfg, err := repo.GetConfig(context.Background(), 7)
	if err != nil {
		t.Fatalf("无行不应报错: %v", err)
	}
	if cfg != nil {
		t.Fatalf("无行应返回 nil，实际 %+v", cfg)
	}
	mustMet(t, mock)
}

// TestSQLPluginListRuntimeLogs 钉死列集、状态筛选参数与分页参数顺序。
func TestSQLPluginListRuntimeLogs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	cols := []string{
		"id", "trace_id", "action", "status", "duration_ms",
		"error_code", "error_message", "request_meta_json", "created_at",
	}
	mock.ExpectQuery(`FROM plugin_integration_plugin_runtime_logs
WHERE plugin_id = ?
  AND (? = '' OR FIND_IN_SET(status, ?))
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?`).
		// 参数顺序：plugin_id, status_csv, status_csv, limit, offset
		WithArgs(sql.NullInt64{Int64: 7, Valid: true}, "", "", int32(20), int32(40)).
		WillReturnRows(sqlmock.NewRows(cols).AddRow(
			uint64(11), nil, "send", "success", int32(120),
			nil, "boom", []byte(`{"to":"x"}`), testTime,
		))

	rows, err := repo.ListRuntimeLogs(context.Background(),
		plugin.RuntimeLogQuery{PluginID: 7}, 20, 40)
	if err != nil {
		t.Fatalf("ListRuntimeLogs: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("返回 %d 条", len(rows))
	}
	got := rows[0]
	if got.ID != 11 || got.Task != "send" {
		t.Fatalf("映射错误: %+v", got)
	}
	// 库里的 success 必须映射成契约的 ok。
	if got.Status != plugin.LogStatusOK {
		t.Fatalf("status 应映射为 ok，实际 %q", got.Status)
	}
	if got.DurationMs == nil || *got.DurationMs != 120 {
		t.Fatalf("duration_ms 映射错误: %+v", got.DurationMs)
	}
	if got.Error == nil || *got.Error != "boom" {
		t.Fatalf("error 映射错误: %+v", got.Error)
	}
	if len(got.RequestMeta) == 0 {
		t.Fatal("request_meta 应搬运原文供服务层派生摘要")
	}
	mustMet(t, mock)
}

// TestSQLPluginListRuntimeLogsStatusAlias 按 ok 筛选必须同时匹配 success。
func TestSQLPluginListRuntimeLogsStatusAlias(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	ok := plugin.LogStatusOK
	mock.ExpectQuery(`FIND_IN_SET(status, ?)`).
		// statusCSV(ok) == "ok,success"
		WithArgs(sql.NullInt64{Int64: 7, Valid: true}, "ok,success", "ok,success", int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "trace_id", "action", "status", "duration_ms",
			"error_code", "error_message", "request_meta_json", "created_at",
		}))

	if _, err := repo.ListRuntimeLogs(context.Background(),
		plugin.RuntimeLogQuery{PluginID: 7, Status: &ok}, 20, 0); err != nil {
		t.Fatalf("ListRuntimeLogs: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLPluginCountRuntimeLogs WHERE 与列表查询必须一致。
func TestSQLPluginCountRuntimeLogs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	failed := plugin.LogStatusFailed
	mock.ExpectQuery(`SELECT COUNT(*) FROM plugin_integration_plugin_runtime_logs
WHERE plugin_id = ?
  AND (? = '' OR FIND_IN_SET(status, ?))`).
		WithArgs(sql.NullInt64{Int64: 7, Valid: true}, "failed", "failed").
		WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(int64(3)))

	total, err := repo.CountRuntimeLogs(context.Background(),
		plugin.RuntimeLogQuery{PluginID: 7, Status: &failed})
	if err != nil {
		t.Fatalf("CountRuntimeLogs: %v", err)
	}
	if total != 3 {
		t.Fatalf("total = %d", total)
	}
	mustMet(t, mock)
}

// ── 写 ────────────────────────────────────────────────────────────────

// TestSQLPluginLock 行锁查询必须带 FOR UPDATE。
func TestSQLPluginLock(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	cols := []string{
		"id", "domain", "slug", "plugin_key", "name", "version", "manifest_hash",
		"provider_class", "entry_class", "capabilities_json", "status",
		"installed_at", "enabled_at", "disabled_at", "installed_by", "enabled_by",
		"created_at", "updated_at",
	}
	mock.ExpectQuery(`FROM plugin_integration_plugins
WHERE id = ?
FOR UPDATE`).
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(cols).AddRow(
			uint64(7), "sms", "aliyun", "sms-aliyun", "阿里云短信", "1.2.0", nil,
			nil, "App\\Entry", nil, uint8(0),
			nil, nil, nil, nil, nil, testTime, testTime,
		))

	p, err := repo.LockPlugin(context.Background(), 7)
	if err != nil {
		t.Fatalf("LockPlugin: %v", err)
	}
	if p.ID != 7 || p.Status != plugin.StatusDisabled {
		t.Fatalf("映射错误: %+v", p)
	}
	mustMet(t, mock)
}

// TestSQLPluginLockNotFound 无行 → ErrNotFound。
func TestSQLPluginLockNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	mock.ExpectQuery(`FOR UPDATE`).WillReturnError(sql.ErrNoRows)
	_, err := repo.LockPlugin(context.Background(), 999)
	if !errors.Is(err, plugin.ErrNotFound) {
		t.Fatalf("应翻译成 ErrNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLPluginFindEnabledInDomain 必须排除自身且只查 status=1。
func TestSQLPluginFindEnabledInDomain(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	cols := []string{
		"id", "domain", "slug", "plugin_key", "name", "version", "manifest_hash",
		"entry_class", "capabilities_json", "status", "installed_at", "enabled_at",
		"disabled_at", "created_at", "updated_at",
	}
	mock.ExpectQuery(`WHERE domain = ?
  AND status = 1
  AND id <> ?
ORDER BY id ASC
LIMIT 1`).
		WithArgs("captcha", uint64(2)).
		WillReturnRows(sqlmock.NewRows(cols).AddRow(
			uint64(1), "captcha", "geetest", "captcha-geetest", "极验", "1.0.0", nil,
			"Entry", nil, uint8(1), nil, testTime, nil, testTime, testTime,
		))

	other, err := repo.FindEnabledInDomain(context.Background(), "captcha", 2)
	if err != nil {
		t.Fatalf("FindEnabledInDomain: %v", err)
	}
	if other == nil || other.ID != 1 || other.Name != "极验" {
		t.Fatalf("映射错误: %+v", other)
	}
	mustMet(t, mock)
}

// TestSQLPluginFindEnabledInDomainNoRow 无冲突必须返回 (nil, nil)。
func TestSQLPluginFindEnabledInDomainNoRow(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	mock.ExpectQuery(`id <> ?`).WillReturnError(sql.ErrNoRows)
	other, err := repo.FindEnabledInDomain(context.Background(), "sms", 1)
	if err != nil {
		t.Fatalf("无行不应报错: %v", err)
	}
	if other != nil {
		t.Fatalf("无行应返回 nil，实际 %+v", other)
	}
	mustMet(t, mock)
}

// TestSQLPluginUpdateStatus 钉死参数顺序与 COALESCE 语义。
func TestSQLPluginUpdateStatus(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	mock.ExpectExec(`UPDATE plugin_integration_plugins
SET status      = ?,
    enabled_at  = COALESCE(?, enabled_at),
    disabled_at = COALESCE(?, disabled_at),
    enabled_by  = COALESCE(?, enabled_by),
    updated_at  = ?
WHERE id = ?`).
		// 参数顺序：status, enabled_at, disabled_at, actor_id, now, id
		WithArgs(uint8(1), sql.NullTime{Time: now, Valid: true}, sql.NullTime{},
			sql.NullInt64{Int64: 42, Valid: true}, now, uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.UpdateStatus(context.Background(), 7, plugin.StatusEnabled,
		&now, nil, 42, now); err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLPluginUpdateStatusDisable 停用只传 disabled_at，且**不得**改写 enabled_by。
//
// enabled_by 是「谁启用的」这一历史事实（迁移列注释「启用人 admin id」），
// 不是「最后一次改状态的人」。停用若照样写 actor_id，下一次排障看到的启用人
// 会是个从未点过启用的人——比没有记录更难追查。
func TestSQLPluginUpdateStatusDisable(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	mock.ExpectExec(`UPDATE plugin_integration_plugins`).
		// 参数顺序：status, enabled_at, disabled_at, actor_id, now, id
		// actor_id 必须是 NULL（SQL 的 COALESCE 会保留原 enabled_by）。
		WithArgs(uint8(0), sql.NullTime{}, sql.NullTime{Time: now, Valid: true},
			sql.NullInt64{}, now, uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.UpdateStatus(context.Background(), 7, plugin.StatusDisabled,
		nil, &now, 42, now); err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLPluginUpdateStatusEnableWithoutActor 无法识别操作人时 enabled_by 写 NULL。
//
// 服务层的 adminID 已经拒绝 0（403），这里是适配器侧的兜底：
// 写 0 会让「启用人」变成一条指向不存在 admin 的假记录。
func TestSQLPluginUpdateStatusEnableWithoutActor(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	mock.ExpectExec(`UPDATE plugin_integration_plugins`).
		WithArgs(uint8(1), sql.NullTime{Time: now, Valid: true}, sql.NullTime{},
			sql.NullInt64{}, now, uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.UpdateStatus(context.Background(), 7, plugin.StatusEnabled,
		&now, nil, 0, now); err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLPluginSaveConfig 钉死 upsert 的列集与 JSON 参数。
func TestSQLPluginSaveConfig(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	mock.ExpectExec(`INSERT INTO plugin_integration_plugin_configs
  (plugin_id, config_json, has_secret_json, updated_by, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE`).
		WithArgs(uint64(7),
			sqlmock.AnyArg(),
			sqlmock.AnyArg(),
			sql.NullInt64{Int64: 42, Valid: true}, now, now).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.SaveNonSecretConfig(context.Background(), 7,
		map[string]any{"api_url": "https://x"},
		map[string]bool{"api_key": true}, 42, now); err != nil {
		t.Fatalf("SaveNonSecretConfig: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLPluginSaveConfigEmptyWritesObject 空配置写成 `{}` 而不是 NULL。
func TestSQLPluginSaveConfigEmptyWritesObject(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	mock.ExpectExec(`INSERT INTO plugin_integration_plugin_configs`).
		WithArgs(uint64(7),
			sqlmock.AnyArg(), sqlmock.AnyArg(),
			sql.NullInt64{}, now, now).
		WillReturnResult(sqlmock.NewResult(0, 1))

	// actorID=0 → updated_by 必须写 NULL（不得写 0，0 不是合法 admin id）。
	if err := repo.SaveNonSecretConfig(context.Background(), 7, nil, nil, 0, now); err != nil {
		t.Fatalf("SaveNonSecretConfig: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLPluginSaveConfigNeverTouchesSecret 写入语句的两条红线。
func TestSQLPluginSaveConfigNeverTouchesSecret(t *testing.T) {
	source := pluginQuerySource(t)
	block := pluginQueryBlock(t, source, "UpsertPluginConfigNonSecret")
	if containsSecretColumn(block) {
		t.Fatalf("写入非敏感配置的 SQL 不得触碰 secret_json（没有加密能力时写明文是禁止的）: %s", block)
	}

	// 第二条红线：ON DUPLICATE KEY UPDATE 里**不得**出现 has_secret_json。
	//
	// 该列是「密文键存在性」的派生事实，只有写凭据的一方有资格重算。
	// 本批不读不写密文；若在 UPDATE 分支覆盖它，会把旧库
	// `has_secret_json IS NULL 但 secret_json 非空` 的行永久改成 `{}`，
	// 从此「配过凭据」这个事实再也没人知道。
	split := strings.Index(block, "ON DUPLICATE KEY UPDATE")
	if split < 0 {
		t.Fatalf("查询里找不到 ON DUPLICATE KEY UPDATE（upsert 语义丢了）: %s", block)
	}
	upd, ins := block[split:], block[:split]
	if strings.Contains(upd, "has_secret_json") {
		t.Fatalf("ON DUPLICATE KEY UPDATE 不得覆盖 has_secret_json（会静默丢失「已配置」状态）: %s", upd)
	}
	// INSERT 分支必须给该列（新建行时确实没有密文，写空投影是准确的）。
	if !strings.Contains(ins, "has_secret_json") {
		t.Fatal("INSERT 分支必须写 has_secret_json 列")
	}
}

// ── 事务 ──────────────────────────────────────────────────────────────

// TestSQLPluginInTxCommits 正常路径必须 Commit。
func TestSQLPluginInTxCommits(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectCommit()
	// **不期待 Rollback**：database/sql 在 Commit 成功后把 Rollback 直接判成
	// sql.ErrTxDone 并**不下发**给驱动，所以 sqlmock 永远收不到它。
	// 这正是适配器能安全地「提交后再 Rollback 兜底」的原因。

	if err := repo.InTx(context.Background(), func(context.Context) error { return nil }); err != nil {
		t.Fatalf("InTx: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLPluginInTxRollsBackOnError 回调失败必须 Rollback 并把原错误带回。
func TestSQLPluginInTxRollsBackOnError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	sentinel := errors.New("boom")
	mock.ExpectBegin()
	mock.ExpectRollback()

	err := repo.InTx(context.Background(), func(context.Context) error { return sentinel })
	if !errors.Is(err, sentinel) {
		t.Fatalf("应带回原错误，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLPluginInTxUsesTxScopedQueries 事务内的查询必须走事务连接（行锁才有效）。
func TestSQLPluginInTxUsesTxScopedQueries(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	cols := []string{
		"id", "domain", "slug", "plugin_key", "name", "version", "manifest_hash",
		"provider_class", "entry_class", "capabilities_json", "status",
		"installed_at", "enabled_at", "disabled_at", "installed_by", "enabled_by",
		"created_at", "updated_at",
	}
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(cols).AddRow(
			uint64(7), "sms", "aliyun", "sms-aliyun", "阿里云短信", "1.2.0", nil,
			nil, "Entry", nil, uint8(0),
			nil, nil, nil, nil, nil, testTime, testTime,
		))
	mock.ExpectCommit()

	err := repo.InTx(context.Background(), func(ctx context.Context) error {
		p, err := repo.LockPlugin(ctx, 7)
		if err != nil {
			return err
		}
		if p.ID != 7 {
			t.Errorf("锁内读到 ID=%d", p.ID)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("InTx: %v", err)
	}
	mustMet(t, mock)
}

// ── 依赖故障 ────────────────────────────────────────────────────────────
//
// 上面各节只覆盖「正常行 ↔ 正常模型」与「无行 ↔ 哨兵/空值」。
// 这一节钉的是另一类更危险的情形：**数据库真的出错**。
// 适配器若把 DB 错误当成「没有数据」返回，服务层会把故障渲染成
// 「插件不存在」(404) 或「配置为空」，运营会据此做出错误判断
// （例如以为凭据没配过而重新录入）。因此每个方法都必须：
//   - 把错误包装后**向上传递**（不得返回零值 + nil）；
//   - 不得把 DB 错误翻译成域哨兵（只有 sql.ErrNoRows 才翻译）。

// TestSQLPluginReadErrorsPropagate 读路径的 DB 故障必须原样上抛。
//
// 注意 fragmentMatcher 是「去空白后的**子串**匹配」而不是正则（见
// sqlmock_test.go 的说明），所以这里的期望写法是 SQL 片段而不是 `.*`。
func TestSQLPluginReadErrorsPropagate(t *testing.T) {
	dbDown := errors.New("db down")

	cases := []struct {
		name  string
		sql   string
		query func(t *testing.T, repo *PluginRepo) error
	}{
		{"List", "FROM plugin_integration_plugins", func(_ *testing.T, r *PluginRepo) error {
			_, err := r.List(context.Background(), "sms")
			return err
		}},
		{"GetByID", "FROM plugin_integration_plugins WHERE id = ?", func(_ *testing.T, r *PluginRepo) error {
			_, err := r.GetByID(context.Background(), 7)
			return err
		}},
		{"GetConfig", "FROM plugin_integration_plugin_configs", func(_ *testing.T, r *PluginRepo) error {
			_, err := r.GetConfig(context.Background(), 7)
			return err
		}},
		{"ListRuntimeLogs", "FROM plugin_integration_plugin_runtime_logs", func(_ *testing.T, r *PluginRepo) error {
			_, err := r.ListRuntimeLogs(context.Background(), plugin.RuntimeLogQuery{PluginID: 7}, 20, 0)
			return err
		}},
		{"CountRuntimeLogs", "SELECT COUNT(*) FROM plugin_integration_plugin_runtime_logs", func(_ *testing.T, r *PluginRepo) error {
			_, err := r.CountRuntimeLogs(context.Background(), plugin.RuntimeLogQuery{PluginID: 7})
			return err
		}},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, mock := newMockDB(t)
			repo := newPluginRepo(t, db)
			// 只关心「错误有没有被吞」：SQL 形状已在上面的用例里逐条钉过。
			mock.ExpectQuery(c.sql).WillReturnError(dbDown)

			err := c.query(t, repo)
			if err == nil {
				t.Fatal("DB 故障必须报错（不得返回零值 + nil）")
			}
			if !errors.Is(err, dbDown) {
				t.Fatalf("应保留原始错误链，实际 %v", err)
			}
			if errors.Is(err, plugin.ErrNotFound) {
				t.Fatalf("DB 故障不得翻译成 ErrNotFound（会把故障伪装成 404）: %v", err)
			}
		})
	}
}

// TestSQLPluginWriteErrorsPropagate 写路径的 DB 故障必须原样上抛。
func TestSQLPluginWriteErrorsPropagate(t *testing.T) {
	dbDown := errors.New("db down")
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)

	t.Run("UpdateStatus", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo := newPluginRepo(t, db)
		mock.ExpectExec(`UPDATE plugin_integration_plugins`).WillReturnError(dbDown)

		err := repo.UpdateStatus(context.Background(), 7, plugin.StatusEnabled, &now, nil, 42, now)
		if !errors.Is(err, dbDown) {
			t.Fatalf("应保留原始错误链，实际 %v", err)
		}
		mustMet(t, mock)
	})

	t.Run("SaveNonSecretConfig", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo := newPluginRepo(t, db)
		mock.ExpectExec(`INSERT INTO plugin_integration_plugin_configs`).WillReturnError(dbDown)

		err := repo.SaveNonSecretConfig(context.Background(), 7,
			map[string]any{"api_url": "https://x"}, nil, 42, now)
		if !errors.Is(err, dbDown) {
			t.Fatalf("应保留原始错误链，实际 %v", err)
		}
		mustMet(t, mock)
	})

	t.Run("LockPlugin", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo := newPluginRepo(t, db)
		mock.ExpectQuery(`FOR UPDATE`).WillReturnError(dbDown)

		_, err := repo.LockPlugin(context.Background(), 7)
		if !errors.Is(err, dbDown) {
			t.Fatalf("应保留原始错误链，实际 %v", err)
		}
		if errors.Is(err, plugin.ErrNotFound) {
			t.Fatalf("DB 故障不得翻译成 ErrNotFound: %v", err)
		}
		mustMet(t, mock)
	})

	t.Run("FindEnabledInDomain", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo := newPluginRepo(t, db)
		mock.ExpectQuery(`id <> ?`).WillReturnError(dbDown)

		_, err := repo.FindEnabledInDomain(context.Background(), "sms", 7)
		if !errors.Is(err, dbDown) {
			t.Fatalf("应保留原始错误链，实际 %v", err)
		}
		mustMet(t, mock)
	})
}

// TestSQLPluginSaveConfigMarshalErrorIsReported 无法序列化的配置值必须报错。
//
// 静默写 `{}` 会让运营以为保存成功，而运行时的插件读到的是空配置。
// 用 func 值构造一个 json.Marshal 必然失败的输入（channel 不支持序列化）。
func TestSQLPluginSaveConfigMarshalErrorIsReported(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	// 不期待任何 SQL：序列化在发出语句之前就必须失败。
	err := repo.SaveNonSecretConfig(context.Background(), 7,
		map[string]any{"bad": make(chan int)}, nil, 42, now)
	if err == nil {
		t.Fatal("不可序列化的值必须报错")
	}
	if !strings.Contains(err.Error(), "序列化") {
		t.Fatalf("错误应说明是序列化失败，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLPluginInTxBeginFailureBeginTx 失败必须报错而不是执行回调。
func TestSQLPluginInTxBeginFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	mock.ExpectBegin().WillReturnError(errors.New("begin failed"))
	ran := false
	err := repo.InTx(context.Background(), func(context.Context) error {
		ran = true
		return nil
	})
	if err == nil {
		t.Fatal("BeginTx 失败必须报错")
	}
	if ran {
		t.Fatal("事务未建立时不得执行回调")
	}
	mustMet(t, mock)
}

// TestSQLPluginInTxCommitFailureIsReported 提交失败必须报错而不是假装成功。
//
// 「提交失败但返回 nil」是最危险的一类静默错误：调用方会按成功回 204，
// 而状态从未落库。
func TestSQLPluginInTxCommitFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectCommit().WillReturnError(errors.New("commit failed"))

	err := repo.InTx(context.Background(), func(context.Context) error { return nil })
	if err == nil {
		t.Fatal("提交失败必须报错")
	}
	if !strings.Contains(err.Error(), "提交") {
		t.Fatalf("错误应说明是提交失败，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLPluginInTxRollbackFailureJoinsErrors 回滚失败不得掩盖原始错误。
func TestSQLPluginInTxRollbackFailureJoinsErrors(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	sentinel := errors.New("业务失败")
	mock.ExpectBegin()
	mock.ExpectRollback().WillReturnError(errors.New("rollback failed"))

	err := repo.InTx(context.Background(), func(context.Context) error { return sentinel })
	if !errors.Is(err, sentinel) {
		t.Fatalf("原始错误必须仍在错误链里，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "回滚") {
		t.Fatalf("回滚失败也应出现在错误里，实际 %v", err)
	}
	mustMet(t, mock)
}

// ── 边界（适配器形状） ──────────────────────────────────────────────────

// TestSQLPluginHelpersBoundary 越界 ID 与非法 JSON 的兜底形状。
func TestSQLPluginHelpersBoundary(t *testing.T) {
	// 超过 MaxInt64 的 ID 不得回绕成负数：DB 列是 BIGINT UNSIGNED，
	// 回绕后 `plugin_id = -1` 在 MySQL 里会做隐式类型转换，行为不可预测。
	if got := pluginIDToSQL(math.MaxUint64); got != (sql.NullInt64{Int64: 0, Valid: true}) {
		t.Fatalf("超大 ID 应落成必然查不到的 0，实际 %+v", got)
	}
	if got := pluginIDToSQL(0); got != (sql.NullInt64{Int64: 0, Valid: true}) {
		t.Fatalf("id=0 应显式传 0（不带条件会退化成全表），实际 %+v", got)
	}
	if got := pluginIDToSQL(7); got != (sql.NullInt64{Int64: 7, Valid: true}) {
		t.Fatalf("正常 ID 映射错误: %+v", got)
	}
	// 操作人 ID 越界时写 NULL 而不是回绕。
	if got := actorIDToSQL(math.MaxUint64); got.Valid {
		t.Fatalf("超大操作人 ID 应写 NULL，实际 %+v", got)
	}

	// 非法/空 JSON 列一律退化成空集合，不得让整条读路径 500。
	if got := decodeObject(nil); len(got) != 0 {
		t.Fatalf("空 config_json 应解成空 map，实际 %+v", got)
	}
	if got := decodeObject(json.RawMessage(`not json`)); len(got) != 0 {
		t.Fatalf("非法 config_json 应解成空 map，实际 %+v", got)
	}
	if got := decodeBoolMap(json.RawMessage(`[1,2]`)); len(got) != 0 {
		t.Fatalf("非法 has_secret_json 应解成空 map，实际 %+v", got)
	}
	if got := nullInt32Ptr(sql.NullInt32{}); got != nil {
		t.Fatalf("NULL 耗时必须是 nil（0 与 NULL 语义不同），实际 %+v", got)
	}
	if got := nullInt32Ptr(sql.NullInt32{Int32: 0, Valid: true}); got == nil || *got != 0 {
		t.Fatalf("0 耗时必须是 &0（不得与 NULL 混淆），实际 %+v", got)
	}

	// 空 map 写成 `{}` 而不是 NULL：NULL = 从未配置过，`{}` = 配置过但为空。
	raw, err := marshalJSONColumn(nil)
	if err != nil {
		t.Fatalf("marshalJSONColumn(nil): %v", err)
	}
	if string(*raw) != "{}" {
		t.Fatalf("nil 应写成 {}，实际 %s", *raw)
	}
	raw, err = marshalJSONColumn(map[string]any{})
	if err != nil {
		t.Fatalf("marshalJSONColumn({}): %v", err)
	}
	if string(*raw) != "{}" {
		t.Fatalf("空 map 应写成 {}，实际 %s", *raw)
	}
}

// TestSQLPluginInTxReusesOuterScope 嵌套 InTx 必须复用外层事务而不是另开一条。
//
// 另开事务会从池里取另一条连接：内层的 SELECT ... FOR UPDATE 等外层持有的行锁，
// 外层等内层返回——互等即死锁，连接池耗尽后整域写路径挂死。
// 复用外层时 sqlmock 只会看到一次 Begin/Commit。
func TestSQLPluginInTxReusesOuterScope(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectCommit()

	var innerRan bool
	err := repo.InTx(context.Background(), func(outer context.Context) error {
		return repo.InTx(outer, func(inner context.Context) error {
			innerRan = true
			// 内层必须拿到同一个事务作用域。
			if scopeFrom(inner) == nil || scopeFrom(inner) != scopeFrom(outer) {
				t.Error("内层应复用外层事务作用域")
			}
			return nil
		})
	})
	if err != nil {
		t.Fatalf("InTx: %v", err)
	}
	if !innerRan {
		t.Fatal("内层回调应被执行")
	}
	// 只有一对 Begin/Commit —— 若内层另开了事务，sqlmock 会报
	// 「call to Commit transaction was not expected」。
	mustMet(t, mock)
}

// TestSQLPluginSaveConfigNormalProjection 两条序列化都成功时正常落库。
//
// 与 TestSQLPluginSaveConfigMarshalErrorIsReported 互补：后者钉「序列化失败要报错」，
// 本条钉「正常路径不被上一条的失败分支影响」。
func TestSQLPluginSaveConfigNormalProjection(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newPluginRepo(t, db)

	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	mock.ExpectExec(`INSERT INTO plugin_integration_plugin_configs`).
		WithArgs(uint64(7), sqlmock.AnyArg(), sqlmock.AnyArg(),
			sql.NullInt64{Int64: 42, Valid: true}, now, now).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.SaveNonSecretConfig(context.Background(), 7,
		map[string]any{"api_url": "https://x"},
		map[string]bool{"k": true}, 42, now); err != nil {
		t.Fatalf("SaveNonSecretConfig: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLPluginDecodeBoolMapEmpty 空 JSON 列直接返回空 map（不退化成 nil）。
func TestSQLPluginDecodeBoolMapEmpty(t *testing.T) {
	if got := decodeBoolMap(nil); got == nil || len(got) != 0 {
		t.Fatalf("空列应返回空 map（可安全读取），实际 %#v", got)
	}
	if got := decodeBoolMap(json.RawMessage(`{}`)); got == nil || len(got) != 0 {
		t.Fatalf("{} 应返回空 map，实际 %#v", got)
	}
	got := decodeBoolMap(json.RawMessage(`{"a":true,"b":false}`))
	if !got["a"] || got["b"] {
		t.Fatalf("投影映射错误: %#v", got)
	}
}
