package adapter

// CPU 型号目录适配器的 sqlmock 单测（覆盖 catalog_cpu_model.go）。
//
// # 为什么必须执行 SQL 而不是比对字符串
//
// 写路径有三类靠字符串断言抓不到的静默错乱：
//
//  1. **扫描列序漂移**：`cores` 与 `threads` 相邻且同型（uint16），列序改了
//     不会报错——一台 96 核 192 线程的机器会显示成 192 核 96 线程；
//  2. **UPDATE 参数错位**：全字段 UPDATE 有 11 个占位符，`is_enabled` 与
//     `sort_order` 错位会让「下架」变成「排序归零」；
//  3. **删除前置漏检**：引用计数用错了参数（只查 code 不查 id）会让
//     「按 id 引用的商品」被漏掉，删除后变成悬空引用。
//
// 用 sqlmock 的 ExpectQuery/ExpectExec + WithArgs 把语句形状、参数顺序、
// 事务内语句序列一起钉死。SQL 文本用 `fragmentMatcher`（见 sqlmock_test.go）
// 做空白归一后的子串匹配，钉的是列集与 WHERE 形状而不是缩进。

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/catalog"
)

// newCpuModelRepo 用 sqlmock 连接池构造适配器。
func newCpuModelRepo(t *testing.T, db *sql.DB) *CatalogCpuModelRepo {
	t.Helper()
	r, err := NewCatalogCpuModelRepo(db)
	if err != nil {
		t.Fatalf("NewCatalogCpuModelRepo: %v", err)
	}
	return r
}

// cpuModelRowColumns 是回读列集（与 cpuModelColumns 同序）。
func cpuModelRowColumns() []string {
	return []string{
		"id", "code", "vendor", "model_name", "cores", "threads",
		"base_clock_mhz", "boost_clock_mhz", "is_enabled", "sort_order", "remark",
		"created_at", "updated_at",
	}
}

// cpuModelRowValues 返回一行型号值（EPYC 9654）。
func cpuModelRowValues() []driverValue {
	return []driverValue{
		uint64(7), "epyc-9654", "AMD", "EPYC 9654", uint16(96), uint16(192),
		int16(2400), int16(3700), int8(1), int32(3), "2P only",
		testTime, testTime,
	}
}

// ── 构造器与零值 ────────────────────────────────────────────────────────

// TestCatalogCpuModelRepoRejectsNilDB 构造器拒绝 nil DB。
func TestCatalogCpuModelRepoRejectsNilDB(t *testing.T) {
	if _, err := NewCatalogCpuModelRepo(nil); err == nil {
		t.Fatal("nil DB 应被拒")
	}
}

// TestCatalogCpuModelRepoZeroValueNotReady 零值适配器返回具名错误而不是 panic。
func TestCatalogCpuModelRepoZeroValueNotReady(t *testing.T) {
	var r *CatalogCpuModelRepo
	if err := r.ready(); !errors.Is(err, errCpuModelRepoNotReady) {
		t.Fatalf("应返回 errCpuModelRepoNotReady，实际 %v", err)
	}
	if _, err := r.List(context.Background()); !errors.Is(err, errCpuModelRepoNotReady) {
		t.Fatalf("List 应返回 NotReady，实际 %v", err)
	}
	if _, err := r.Get(context.Background(), 1); !errors.Is(err, errCpuModelRepoNotReady) {
		t.Fatalf("Get 应返回 NotReady，实际 %v", err)
	}
	if _, err := r.Create(context.Background(), catalog.CpuModelCreateInput{}); !errors.Is(err, errCpuModelRepoNotReady) {
		t.Fatalf("Create 应返回 NotReady，实际 %v", err)
	}
	if _, err := r.Update(context.Background(), 1, catalog.CpuModelUpdateInput{}); !errors.Is(err, errCpuModelRepoNotReady) {
		t.Fatalf("Update 应返回 NotReady，实际 %v", err)
	}
	if err := r.Delete(context.Background(), 1); !errors.Is(err, errCpuModelRepoNotReady) {
		t.Fatalf("Delete 应返回 NotReady，实际 %v", err)
	}
}

// ── List ───────────────────────────────────────────────────────────────

// TestCpuModelRepoListMapsAllColumns 列序与映射逐一对应（cores/threads 不得错位）。
func TestCpuModelRepoListMapsAllColumns(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	mock.ExpectQuery("FROM catalog_cpu_models ORDER BY sort_order, id").
		WillReturnRows(sqlmock.NewRows(cpuModelRowColumns()).AddRow(cpuModelRowValues()...))

	items, err := repo.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("应返回 1 条，实际 %d", len(items))
	}
	m := items[0]
	if m.ID != 7 || m.Code != "epyc-9654" || m.Vendor != "AMD" || m.ModelName != "EPYC 9654" {
		t.Fatalf("基础字段映射错误（扫描顺序漂移？）: %+v", m)
	}
	if m.Cores != 96 || m.Threads != 192 {
		t.Fatalf("cores/threads 错位：cores=%d threads=%d（期望 96/192）", m.Cores, m.Threads)
	}
	if m.BaseClockMhz == nil || *m.BaseClockMhz != 2400 {
		t.Fatalf("base_clock_mhz 应为 2400，实际 %v", m.BaseClockMhz)
	}
	if m.BoostClockMhz == nil || *m.BoostClockMhz != 3700 {
		t.Fatalf("boost_clock_mhz 应为 3700，实际 %v", m.BoostClockMhz)
	}
	if !m.Enabled || m.SortOrder != 3 || m.Remark != "2P only" {
		t.Fatalf("enabled/sort_order/remark 映射错误: %+v", m)
	}
	mustMet(t, mock)
}

// TestCpuModelRepoListNullClocks 频率列为 NULL 时映射成 nil 而不是 0。
func TestCpuModelRepoListNullClocks(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	row := cpuModelRowValues()
	row[6] = nil // base_clock_mhz
	row[7] = nil // boost_clock_mhz
	mock.ExpectQuery("FROM catalog_cpu_models").
		WillReturnRows(sqlmock.NewRows(cpuModelRowColumns()).AddRow(row...))

	items, err := repo.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if items[0].BaseClockMhz != nil || items[0].BoostClockMhz != nil {
		t.Fatalf("NULL 频率应映射为 nil，实际 %+v", items[0])
	}
	mustMet(t, mock)
}

// TestCpuModelRepoListDBError DB 故障向上传播（不是静默空集）。
func TestCpuModelRepoListDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	mock.ExpectQuery("FROM catalog_cpu_models").
		WillReturnError(errors.New("connection lost"))

	_, err := repo.List(context.Background())
	if err == nil {
		t.Fatal("DB 故障应返回错误")
	}
	if !strings.Contains(err.Error(), "connection lost") {
		t.Fatalf("错误应保留原因: %v", err)
	}
	mustMet(t, mock)
}

// ── Get ────────────────────────────────────────────────────────────────

// TestCpuModelRepoGet sql.ErrNoRows → ErrCpuModelNotFound。
func TestCpuModelRepoGetNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	mock.ExpectQuery("FROM catalog_cpu_models WHERE id = ?").
		WithArgs(uint64(9)).
		WillReturnError(sql.ErrNoRows)

	if _, err := repo.Get(context.Background(), 9); !errors.Is(err, catalog.ErrCpuModelNotFound) {
		t.Fatalf("应返回 ErrCpuModelNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// ── Create ─────────────────────────────────────────────────────────────

// TestCpuModelRepoCreate 事务内 INSERT 十列 + 提交后回读。
func TestCpuModelRepoCreate(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	code := "epyc-9654"
	threads := uint16(192)
	base := int16(2400)
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO catalog_cpu_models").
		WithArgs(code, "AMD", "EPYC 9654", uint16(96), threads, base, nil, int8(1), int32(3), "2P only").
		WillReturnResult(sqlmock.NewResult(7, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("FROM catalog_cpu_models WHERE id = ?").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(cpuModelRowColumns()).AddRow(cpuModelRowValues()...))

	m, err := repo.Create(context.Background(), catalog.CpuModelCreateInput{
		Code: &code, Vendor: "AMD", ModelName: "EPYC 9654",
		Cores: 96, Threads: &threads, BaseClockMhz: &base,
		SortOrder: 3, Remark: "2P only",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if m.ID != 7 || m.Code != "epyc-9654" {
		t.Fatalf("回读结果不正确: %+v", m)
	}
	mustMet(t, mock)
}

// TestCpuModelRepoCreateDisabled 未传 enabled 默认落 1；显式 false 落 0。
func TestCpuModelRepoCreateDisabled(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	code := "epyc-9654"
	threads := uint16(96)
	disabled := false
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO catalog_cpu_models").
		WithArgs(code, "", "EPYC 9654", uint16(96), threads, nil, nil, int8(0), int32(0), "").
		WillReturnResult(sqlmock.NewResult(8, 1))
	mock.ExpectCommit()
	row := cpuModelRowValues()
	row[0] = uint64(8)
	row[8] = int8(0)
	mock.ExpectQuery("FROM catalog_cpu_models WHERE id = ?").
		WithArgs(uint64(8)).
		WillReturnRows(sqlmock.NewRows(cpuModelRowColumns()).AddRow(row...))

	m, err := repo.Create(context.Background(), catalog.CpuModelCreateInput{
		Code: &code, ModelName: "EPYC 9654", Cores: 96, Threads: &threads, Enabled: &disabled,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if m.Enabled {
		t.Fatal("enabled=false 应落 is_enabled=0")
	}
	mustMet(t, mock)
}

// TestCpuModelRepoCreateDuplicateCode 1062 → ErrCpuModelCodeConflict，且不透出驱动原文。
func TestCpuModelRepoCreateDuplicateCode(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	code := "epyc-9654"
	threads := uint16(96)
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO catalog_cpu_models").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'epyc-9654' for key 'uk_code'"})
	mock.ExpectRollback()

	_, err := repo.Create(context.Background(), catalog.CpuModelCreateInput{
		Code: &code, ModelName: "EPYC 9654", Cores: 96, Threads: &threads,
	})
	if !errors.Is(err, catalog.ErrCpuModelCodeConflict) {
		t.Fatalf("1062 应翻译成 ErrCpuModelCodeConflict，实际 %v", err)
	}
	if strings.Contains(err.Error(), "Duplicate entry") {
		t.Fatalf("错误不得透出驱动原文: %v", err)
	}
	mustMet(t, mock)
}

// TestCpuModelRepoCreateMissingNormalizedCode 未归一化的输入必须被拒（防零值落库）。
func TestCpuModelRepoCreateMissingNormalizedCode(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	if _, err := repo.Create(context.Background(), catalog.CpuModelCreateInput{ModelName: "x", Cores: 4}); err == nil {
		t.Fatal("code 未归一化应被拒")
	}
	// 不应有任何 SQL
	mustMet(t, mock)
}

// ── Update ─────────────────────────────────────────────────────────────

// TestCpuModelRepoUpdateMergesAndWrites 行锁读 → 全字段 UPDATE → 回读。
func TestCpuModelRepoUpdateMergesAndWrites(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_cpu_models WHERE id = ? FOR UPDATE").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(cpuModelRowColumns()).AddRow(cpuModelRowValues()...))
	// 只改 name 与 sort_order；其余列沿用行内现值（含两列频率）。
	mock.ExpectExec("UPDATE catalog_cpu_models SET").
		WithArgs("epyc-9654", "AMD", "EPYC 9654X", uint16(96), uint16(192),
			int16(2400), int16(3700), int8(1), int32(9), "2P only", uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	row := cpuModelRowValues()
	row[3] = "EPYC 9654X"
	row[9] = int32(9)
	mock.ExpectQuery("FROM catalog_cpu_models WHERE id = ?").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(cpuModelRowColumns()).AddRow(row...))

	name := "EPYC 9654X"
	sortOrder := int32(9)
	m, err := repo.Update(context.Background(), 7, catalog.CpuModelUpdateInput{
		ModelName: &name, SortOrder: &sortOrder,
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if m.ModelName != "EPYC 9654X" || m.SortOrder != 9 {
		t.Fatalf("回读结果不正确: %+v", m)
	}
	mustMet(t, mock)
}

// TestCpuModelRepoUpdateThreadsInvariantBeforeWrite 合并校验失败时不得发出 UPDATE。
func TestCpuModelRepoUpdateThreadsInvariantBeforeWrite(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_cpu_models WHERE id = ? FOR UPDATE").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(cpuModelRowColumns()).AddRow(cpuModelRowValues()...))
	mock.ExpectRollback()

	cores := uint16(256) // 行内 threads=192，256 > 192 违反 CHECK
	_, err := repo.Update(context.Background(), 7, catalog.CpuModelUpdateInput{Cores: &cores})
	if err == nil {
		t.Fatal("threads < cores 应报错")
	}
	// 只允许 begin / lock / rollback 三条，没有 UPDATE
	mustMet(t, mock)
}

// TestCpuModelRepoUpdateNotFound 行锁读无行 → ErrCpuModelNotFound。
func TestCpuModelRepoUpdateNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()

	if _, err := repo.Update(context.Background(), 9, catalog.CpuModelUpdateInput{}); !errors.Is(err, catalog.ErrCpuModelNotFound) {
		t.Fatalf("应返回 ErrCpuModelNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestCpuModelRepoUpdateDuplicateCode 改名撞 uk_code → ErrCpuModelCodeConflict。
func TestCpuModelRepoUpdateDuplicateCode(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FOR UPDATE").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(cpuModelRowColumns()).AddRow(cpuModelRowValues()...))
	mock.ExpectExec("UPDATE catalog_cpu_models").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'epyc-9654' for key 'uk_code'"})
	mock.ExpectRollback()

	newCode := "xeon-8468"
	_, err := repo.Update(context.Background(), 7, catalog.CpuModelUpdateInput{Code: &newCode})
	if !errors.Is(err, catalog.ErrCpuModelCodeConflict) {
		t.Fatalf("1062 应翻译成 ErrCpuModelCodeConflict，实际 %v", err)
	}
	mustMet(t, mock)
}

// ── Delete ─────────────────────────────────────────────────────────────

// TestCpuModelRepoDeleteChecksBothCodeAndID 引用检查必须同时匹配 code 与十进制 id。
func TestCpuModelRepoDeleteChecksBothCodeAndID(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_cpu_models WHERE id = ? FOR UPDATE").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(cpuModelRowColumns()).AddRow(cpuModelRowValues()...))
	// 两行商品配置：一行按 code 引用，一行按十进制 id 字符串引用；都算命中→不删。
	mock.ExpectQuery("SELECT id, config_options FROM catalog_products").
		WillReturnRows(sqlmock.NewRows([]string{"id", "config_options"}).
			AddRow(uint64(101), []byte(`{"cpu":{"value":"epyc-9654"}}`)).
			AddRow(uint64(102), []byte(`[{"field":"cpu","sub":[{"value":"7"}]}]`)))
	mock.ExpectRollback()

	err := repo.Delete(context.Background(), 7)
	if !errors.Is(err, catalog.ErrCpuModelInUse) {
		t.Fatalf("应返回 ErrCpuModelInUse，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestCpuModelRepoDeleteIgnoresNonMatchingConfigs 无引用时正常删除。
//
// 这一条同时钉死两个易错口径：
//   - `epyc-9654x` 是**不同**型号（子串匹配会误判成引用）；
//   - `epyc_9654` 与 `epycX9654` 不能互相命中（JSON_SEARCH 的 `_` 通配符会）。
func TestCpuModelRepoDeleteIgnoresNonMatchingConfigs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_cpu_models WHERE id = ? FOR UPDATE").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(cpuModelRowColumns()).AddRow(cpuModelRowValues()...))
	mock.ExpectQuery("SELECT id, config_options FROM catalog_products").
		WillReturnRows(sqlmock.NewRows([]string{"id", "config_options"}).
			AddRow(uint64(101), []byte(`{"cpu":{"value":"epyc-9654x"}}`)).
			AddRow(uint64(102), []byte(`{"cpu":{"value":"epyc_9654"}}`)).
			AddRow(uint64(103), []byte(`{"memory":{"value":7}}`)).
			AddRow(uint64(104), []byte(`null`)))
	mock.ExpectExec("DELETE FROM catalog_cpu_models WHERE id = ?").
		WithArgs(uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	if err := repo.Delete(context.Background(), 7); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	mustMet(t, mock)
}

// TestCpuModelRepoDeleteMatchesIDAsString 数字 id 不算引用，字符串 id 算引用。
//
// 数字匹配会让配置里随处可见的 `cpu_count: 7` / `sort_order: 7` 都被判成
// 引用，型号永远删不掉；口径见 countProductsReferencingCpuModel 的长注释。
func TestCpuModelRepoDeleteMatchesIDAsString(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FOR UPDATE").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(cpuModelRowColumns()).AddRow(cpuModelRowValues()...))
	mock.ExpectQuery("SELECT id, config_options FROM catalog_products").
		WillReturnRows(sqlmock.NewRows([]string{"id", "config_options"}).
			AddRow(uint64(101), []byte(`{"cpu_count":17,"mem":70,"ratio":7.5}`)).
			AddRow(uint64(102), []byte(`{"name":"7"}`))) // 字符串 "7" 算命中
	mock.ExpectRollback()

	err := repo.Delete(context.Background(), 7)
	if !errors.Is(err, catalog.ErrCpuModelInUse) {
		t.Fatalf("字符串 \"7\" 应算引用，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestCpuModelRepoDeleteCorruptJSONIsNotSilent 单行非法 JSON 必须中止（不得当成无引用）。
func TestCpuModelRepoDeleteCorruptJSONIsNotSilent(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FOR UPDATE").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(cpuModelRowColumns()).AddRow(cpuModelRowValues()...))
	mock.ExpectQuery("SELECT id, config_options FROM catalog_products").
		WillReturnRows(sqlmock.NewRows([]string{"id", "config_options"}).
			AddRow(uint64(101), []byte(`{not json`)))
	mock.ExpectRollback()

	err := repo.Delete(context.Background(), 7)
	if err == nil {
		t.Fatal("非法 JSON 应中止删除")
	}
	if errors.Is(err, catalog.ErrCpuModelInUse) {
		t.Fatal("非法 JSON 不是「被引用」，应是内部错误")
	}
	mustMet(t, mock)
}

// TestCpuModelRepoDeleteNotFound 行锁读无行 → ErrCpuModelNotFound。
func TestCpuModelRepoDeleteNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()

	if err := repo.Delete(context.Background(), 9); !errors.Is(err, catalog.ErrCpuModelNotFound) {
		t.Fatalf("应返回 ErrCpuModelNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestCpuModelRepoDeleteZeroAffected 行锁在但 DELETE 影响 0 行（并发删除）→ 404 语义。
func TestCpuModelRepoDeleteZeroAffected(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FOR UPDATE").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(cpuModelRowColumns()).AddRow(cpuModelRowValues()...))
	mock.ExpectQuery("SELECT id, config_options FROM catalog_products").
		WillReturnRows(sqlmock.NewRows([]string{"id", "config_options"}))
	mock.ExpectExec("DELETE FROM catalog_cpu_models").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()

	if err := repo.Delete(context.Background(), 7); !errors.Is(err, catalog.ErrCpuModelNotFound) {
		t.Fatalf("0 行受影响应返回 ErrCpuModelNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestCpuModelRepoDeleteDBError DB 故障向上传播（不得被当成「删除成功」）。
func TestCpuModelRepoDeleteDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCpuModelRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FOR UPDATE").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(cpuModelRowColumns()).AddRow(cpuModelRowValues()...))
	mock.ExpectQuery("SELECT id, config_options FROM catalog_products").
		WillReturnError(errors.New("lock wait timeout"))
	mock.ExpectRollback()

	if err := repo.Delete(context.Background(), 7); err == nil {
		t.Fatal("DB 故障应返回错误")
	}
	mustMet(t, mock)
}
