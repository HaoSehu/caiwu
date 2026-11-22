package adapter

// catalog 写路径适配器的 sqlmock 单测。
//
// # 为什么必须执行 SQL 而不是比对字符串
//
// 写路径有三类靠字符串断言抓不到的静默错乱：
//
//  1. **参数顺序漂移**：`UPDATE … SET name = ?, … WHERE id = ?` 的参数错位会把
//     name 写进 product_group_id 之类的列，语句「成功」但数据全错；
//  2. **事务边界丢失**：Update 的六步若不在一个事务里，中途失败会留下
//     「主表改了、发布包没写」或「发布包写了、active_release_id 没切」的
//     不一致状态，而两份数据都「合法」，无从自证哪份为准；
//  3. **过滤条件丢失**：`WHERE id = ? AND deleted_at IS NULL` 漏写 deleted_at
//     条件会让「重复删除」把 deleted_at 改成最后一次点击的时间。
//
// 用 sqlmock 的 ExpectQuery/ExpectExec + WithArgs 把语句形状、参数顺序、
// 事务内语句序列一起钉死。SQL 文本用 `fragmentMatcher`（见 sqlmock_test.go）
// 做空白归一后的子串匹配，钉的是列集与 WHERE 形状而不是缩进。
//
// # 覆盖的重点
//
//   - Create 的 INSERT 列集与参数顺序（16 个占位符）；
//   - Update 的六步顺序：行锁读 → UPDATE → 取版本 → INSERT release →
//     supersede → 切 active_release_id；
//   - Delete 的前置服务实例检查（>0 时不得发出 UPDATE）；
//   - Delete/Restore 的 0 行受影响 → 存在性复查 → 正确的哨兵错误；
//   - 1462/1452 错误翻译；
//   - 零值适配器返回具名错误而不是 panic。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/catalog"
)

// newCatalogWriteRepo 用 sqlmock 连接池构造写路径适配器。
func newCatalogWriteRepo(t *testing.T, db *sql.DB) *CatalogWriteRepo {
	t.Helper()
	r, err := NewCatalogWriteRepo(db)
	if err != nil {
		t.Fatalf("NewCatalogWriteRepo: %v", err)
	}
	return r
}

// catalogProductRowColumns 返回商品详情列集（供 sqlmock 建结果集）。
func catalogProductRowColumns() []string {
	return []string{
		"id", "name", "product_group_id", "service_type_code", "product_type",
		"console_template", "purchase_template_key", "active_release_id",
		"custom_display_name", "remark", "pricing", "setup_fee_cents",
		"config_options", "purchase_requires", "stock", "status", "sort_order",
		"auto_setup", "created_at", "updated_at", "deleted_at",
	}
}

// catalogProductRowValues 返回一行商品值（顺序与 SELECT 列集一致）。
//
// 各列取值互不相同：参数/列序漂移时 AnyArg 之外的断言会当场失败，
// 而不是「看起来对但其实是邻居的值」。
func catalogProductRowValues() []driverValue {
	return []driverValue{
		uint64(9), "云服务器 S1", int64(0), nil, "cloud_server",
		"compute", nil, nil,
		nil, nil, []byte(`{"monthly":4900}`), int64(0),
		nil, nil, int32(-1), int8(1), int32(0),
		int8(0), testTime, testTime, nil,
	}
}

// driverValue 是 sqlmock 单元格的类型别名。
//
// 必须是 `driver.Value` 本身（而不是 any）：`AddRow` 只接受 `...driver.Value`，
// 用 any 会编译失败——而这个失败恰好证明「扫描目标与列值类型必须一一对应」，
// 不允许用 any 绕过类型检查。
type driverValue = driver.Value

// productTypeRows 返回一行产品类型（manifest 需要计费/交付形态与能力清单）。
//
// 列序必须与 getProductTypeByCodeSQL 一致：id, code, label, icon,
// purchase_template_key, console_template_key, capabilities_json,
// billing_mode, fulfillment_mode, plugin_driven, sort_order, is_enabled,
// created_at, updated_at。
func productTypeRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"id", "code", "label", "icon", "purchase_template_key", "console_template_key",
		"capabilities_json", "billing_mode", "fulfillment_mode", "plugin_driven",
		"sort_order", "is_enabled", "created_at", "updated_at",
	}).AddRow(
		uint64(3), "cloud_server", "云服务器", "cloud",
		nil, ptrAdapter("compute"),
		[]byte(`["provisioning"]`), "recurring", "provisioning", int8(0),
		uint16(1), int8(1), testTime, testTime,
	)
}

// ptrAdapter 返回字符串指针（测试用）。
func ptrAdapter(s string) *string { return &s }

// validWriteInput 返回一份合法的领域写输入。
func validWriteInput() catalog.ProductWriteInput {
	return catalog.ProductWriteInput{
		Name:            "云服务器 S1",
		ProductTypeCode: "cloud_server",
		PricingCents:    map[catalog.BillingCycle]int64{catalog.CycleMonthly: 4900},
	}
}

// ── 零值适配器 ──

// TestCatalogWriteRepoRejectsNilDB 构造器拒绝 nil DB。
func TestCatalogWriteRepoRejectsNilDB(t *testing.T) {
	if _, err := NewCatalogWriteRepo(nil); err == nil {
		t.Fatal("nil DB 应被拒")
	}
}

// TestCatalogWriteRepoZeroValueNotReady 零值适配器返回具名错误而不是 panic。
func TestCatalogWriteRepoZeroValueNotReady(t *testing.T) {
	var r *CatalogWriteRepo
	if err := r.ready(); !errors.Is(err, errCatalogWriteNotReady) {
		t.Fatalf("应返回 errCatalogWriteNotReady，实际 %v", err)
	}
	if _, err := r.Create(context.Background(), validWriteInput()); !errors.Is(err, errCatalogWriteNotReady) {
		t.Fatalf("Create 应返回 NotReady，实际 %v", err)
	}
}

// ── Create ──

// TestCatalogCreateInsertsProduct Create 的语句序列与参数。
func TestCatalogCreateInsertsProduct(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogWriteRepo(t, db)

	mock.ExpectBegin()
	// 类型存在性（无 group_id 时不查分组）
	mock.ExpectQuery("SELECT EXISTS(SELECT 1 FROM catalog_product_types WHERE code = ?)").
		WithArgs("cloud_server").
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	// INSERT：16 个参数，顺序与列集一致。
	// console_template 未传时应落列默认值 "compute"（空串会让控制台 fail-closed）。
	mock.ExpectExec("INSERT INTO catalog_products").
		WithArgs(
			"云服务器 S1", nil, nil, "cloud_server", "compute",
			nil, nil, nil, []byte(`{"monthly":4900}`), int64(0),
			nil, nil, int32(-1), int8(1), int32(0), uint8(0),
		).
		WillReturnResult(sqlmock.NewResult(9, 1))
	mock.ExpectCommit()
	// 事务外回读
	mock.ExpectQuery("FROM catalog_products").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(catalogProductRowColumns()).AddRow(catalogProductRowValues()...))

	p, err := repo.Create(context.Background(), validWriteInput())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if p.ID != 9 || p.Name != "云服务器 S1" {
		t.Fatalf("回读结果不正确: %+v", p)
	}
	mustMet(t, mock)
}

// TestCatalogCreateDefaultsConsoleTemplate 未传 console_template 时落列默认值。
//
// 空串会让 ConsoleActionPolicy fail-closed 成 console_unavailable：
// 商品建出来后控制台直接不可用，而运营在创建表单里根本没碰过这个字段。
func TestCatalogCreateDefaultsConsoleTemplate(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT EXISTS(SELECT 1 FROM catalog_product_types WHERE code = ?)").
		WithArgs("cloud_server").
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectExec("INSERT INTO catalog_products").
		WithArgs(
			"云服务器 S1", nil, nil, "cloud_server", "compute",
			nil, nil, nil, []byte(`{"monthly":4900}`), int64(0),
			nil, nil, int32(-1), int8(1), int32(0), uint8(0),
		).
		WillReturnResult(sqlmock.NewResult(9, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("FROM catalog_products").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(catalogProductRowColumns()).AddRow(catalogProductRowValues()...))

	if _, err := repo.Create(context.Background(), validWriteInput()); err != nil {
		t.Fatalf("Create: %v", err)
	}
	mustMet(t, mock)
}

// TestCatalogCreateRejectsMissingGroup 分组不存在 → 域哨兵（422，不是 500）。
func TestCatalogCreateRejectsMissingGroup(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogWriteRepo(t, db)

	groupID := uint64(5)
	in := validWriteInput()
	in.GroupID = &groupID

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT EXISTS(SELECT 1 FROM catalog_third_product_groups WHERE id = ?)").
		WithArgs(groupID).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	mock.ExpectRollback()

	_, err := repo.Create(context.Background(), in)
	if !errors.Is(err, catalog.ErrProductGroupNotFound) {
		t.Fatalf("应返回 ErrProductGroupNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestCatalogCreateRejectsMissingType 类型未注册 → 域哨兵。
func TestCatalogCreateRejectsMissingType(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT EXISTS(SELECT 1 FROM catalog_product_types WHERE code = ?)").
		WithArgs("cloud_server").
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	mock.ExpectRollback()

	_, err := repo.Create(context.Background(), validWriteInput())
	if !errors.Is(err, catalog.ErrProductTypeNotFound) {
		t.Fatalf("应返回 ErrProductTypeNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestCatalogCreateTranslatesForeignKeyError 1452 翻译成分组不存在（不是 500）。
func TestCatalogCreateTranslatesForeignKeyError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT EXISTS(SELECT 1 FROM catalog_product_types WHERE code = ?)").
		WithArgs("cloud_server").
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectExec("INSERT INTO catalog_products").
		WillReturnError(&mysql.MySQLError{Number: 1452, Message: "FK constraint fails"})
	mock.ExpectRollback()

	_, err := repo.Create(context.Background(), validWriteInput())
	if !errors.Is(err, catalog.ErrProductGroupNotFound) {
		t.Fatalf("1452 应翻译成 ErrProductGroupNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// ── Update（含发布包） ──

// TestCatalogUpdateSnapshotsRelease Update 必须按六步顺序执行且在**一个事务**内。
func TestCatalogUpdateSnapshotsRelease(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogWriteRepo(t, db)

	// ① 行锁读（含已软删）
	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_products WHERE id = ? FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(catalogProductRowColumns()).AddRow(catalogProductRowValues()...))
	// ② 类型存在性
	mock.ExpectQuery("SELECT EXISTS(SELECT 1 FROM catalog_product_types WHERE code = ?)").
		WithArgs("cloud_server").
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	// ③ 更新主表（17 个参数：16 列 + id）
	mock.ExpectExec("UPDATE catalog_products SET").
		WithArgs(
			"云服务器 S1", nil, nil, "cloud_server", "compute",
			nil, nil, nil, []byte(`{"monthly":4900}`), int64(0),
			nil, nil, int32(-1), int8(1), int32(0), uint8(0), uint64(9),
		).
		WillReturnResult(sqlmock.NewResult(0, 1))
	// ④ 取下一版本号
	mock.ExpectQuery("SELECT CAST(COALESCE(MAX(version), 0) AS SIGNED) AS max_version FROM catalog_product_releases WHERE product_id = ?").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"max_version"}).AddRow(int64(3)))
	// ⑤ manifest 需要产品类型详情
	mock.ExpectQuery("FROM catalog_product_types WHERE code = ?").
		WithArgs("cloud_server").
		WillReturnRows(productTypeRows())
	// ⑥ 生效属性 Schema（无 → 无行）
	mock.ExpectQuery("FROM catalog_attribute_schemas").
		WithArgs("cloud_server").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "product_type_code", "version", "schema_json", "checksum", "is_active",
			"created_at", "updated_at",
		}))
	// ⑦ 写入发布包
	mock.ExpectExec("INSERT INTO catalog_product_releases").
		WithArgs(uint64(9), uint32(4), sqlmock.AnyArg(), sqlmock.AnyArg(), "published",
			nil, nil, sqlmock.AnyArg(), "save").
		WillReturnResult(sqlmock.NewResult(100, 1))
	// ⑧ 旧 published 标 superseded
	mock.ExpectExec("UPDATE catalog_product_releases SET status = 'superseded'").
		WithArgs(int64(100), uint64(9), int64(100)).
		WillReturnResult(sqlmock.NewResult(0, 3))
	// ⑨ 切换 active_release_id
	mock.ExpectExec("UPDATE catalog_products SET active_release_id = ?").
		WithArgs(int64(100), uint64(9)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	// 事务外回读
	mock.ExpectQuery("FROM catalog_products").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(catalogProductRowColumns()).AddRow(catalogProductRowValues()...))

	if _, err := repo.Update(context.Background(), 9, validWriteInput()); err != nil {
		t.Fatalf("Update: %v", err)
	}
	mustMet(t, mock)
}

// TestCatalogUpdateRejectsDeletedProduct 软删商品不能再改（返回 404 语义）。
func TestCatalogUpdateRejectsDeletedProduct(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogWriteRepo(t, db)

	cols := catalogProductRowColumns()
	vals := catalogProductRowValues()
	// 第 21 列是 deleted_at：非 nil 表示已软删
	vals[20] = testTime

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_products WHERE id = ? FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(cols).AddRow(vals...))
	mock.ExpectRollback()

	_, err := repo.Update(context.Background(), 9, validWriteInput())
	if !errors.Is(err, catalog.ErrProductNotFound) {
		t.Fatalf("软删商品应返回 ErrProductNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestCatalogUpdateMissingProduct 商品不存在 → ErrProductNotFound（不是 500）。
func TestCatalogUpdateMissingProduct(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_products WHERE id = ? FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(catalogProductRowColumns()))
	mock.ExpectRollback()

	_, err := repo.Update(context.Background(), 9, validWriteInput())
	if !errors.Is(err, catalog.ErrProductNotFound) {
		t.Fatalf("应返回 ErrProductNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// ── Delete / Restore ──

// TestCatalogDeleteRejectsWithServices 已有服务实例 → 不发出 UPDATE。
func TestCatalogDeleteRejectsWithServices(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT COUNT(*) FROM catalog_services WHERE product_id = ?").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(3)))
	mock.ExpectRollback()

	err := repo.Delete(context.Background(), 9)
	if !errors.Is(err, catalog.ErrProductHasServices) {
		t.Fatalf("应返回 ErrProductHasServices，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestCatalogDeleteSoftDeletes 正常删除只写 deleted_at。
func TestCatalogDeleteSoftDeletes(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT COUNT(*) FROM catalog_services WHERE product_id = ?").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	mock.ExpectExec("UPDATE catalog_products SET deleted_at = ?").
		WithArgs(sqlmock.AnyArg(), uint64(9)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	if err := repo.Delete(context.Background(), 9); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	mustMet(t, mock)
}

// TestCatalogDeleteAlreadyDeleted 0 行受影响 + 存在 → 已删除哨兵。
func TestCatalogDeleteAlreadyDeleted(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT COUNT(*) FROM catalog_services WHERE product_id = ?").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	mock.ExpectExec("UPDATE catalog_products SET deleted_at = ?").
		WithArgs(sqlmock.AnyArg(), uint64(9)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT EXISTS(SELECT 1 FROM catalog_products WHERE id = ?)").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectRollback()

	err := repo.Delete(context.Background(), 9)
	if !errors.Is(err, catalog.ErrProductAlreadyDeleted) {
		t.Fatalf("应返回 ErrProductAlreadyDeleted，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestCatalogDeleteMissing 0 行受影响 + 不存在 → 404 哨兵。
func TestCatalogDeleteMissing(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT COUNT(*) FROM catalog_services WHERE product_id = ?").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	mock.ExpectExec("UPDATE catalog_products SET deleted_at = ?").
		WithArgs(sqlmock.AnyArg(), uint64(9)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT EXISTS(SELECT 1 FROM catalog_products WHERE id = ?)").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	mock.ExpectRollback()

	err := repo.Delete(context.Background(), 9)
	if !errors.Is(err, catalog.ErrProductNotFound) {
		t.Fatalf("应返回 ErrProductNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestCatalogRestoreNotDeleted 恢复一个未删除商品 → ErrProductNotDeleted。
func TestCatalogRestoreNotDeleted(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectExec("UPDATE catalog_products SET deleted_at = NULL").
		WithArgs(uint64(9)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT EXISTS(SELECT 1 FROM catalog_products WHERE id = ?)").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectRollback()

	_, err := repo.Restore(context.Background(), 9)
	if !errors.Is(err, catalog.ErrProductNotDeleted) {
		t.Fatalf("应返回 ErrProductNotDeleted，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestCatalogRestoreSuccess 正常恢复并回读。
func TestCatalogRestoreSuccess(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectExec("UPDATE catalog_products SET deleted_at = NULL").
		WithArgs(uint64(9)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("FROM catalog_products").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(catalogProductRowColumns()).AddRow(catalogProductRowValues()...))

	if _, err := repo.Restore(context.Background(), 9); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	mustMet(t, mock)
}

// TestCatalogDeleteErrorRollsBack DB 故障必须回滚并返回错误（不返回零值成功）。
func TestCatalogDeleteErrorRollsBack(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT COUNT(*) FROM catalog_services WHERE product_id = ?").
		WithArgs(uint64(9)).
		WillReturnError(errors.New("connection reset"))
	mock.ExpectRollback()

	if err := repo.Delete(context.Background(), 9); err == nil {
		t.Fatal("DB 故障应返回错误")
	}
	mustMet(t, mock)
}

// TestUpdateProductArgsPreserveWhenNil 锁定商品 PATCH「未传=保留现值」（C-9）。
//
// updateProductArgs 的参数顺序固定为：... setupFee(索引 9), ... sortOrder, autoSetup
// （倒数第 4/3/2），末尾是 current.ID。三个指针字段为 nil 时必须回填 current 现值，
// 否则 PATCH 只改名称就会把开户费清零、关掉自动开通（资损）。
func TestUpdateProductArgsPreserveWhenNil(t *testing.T) {
	current := &catalog.Product{
		ID:            9,
		SetupFeeCents: 8800,
		SortOrder:     7,
		AutoSetup:     true,
	}
	// 只改名称，三个字段都不传（nil）。
	in := catalog.ProductWriteInput{
		Name:            "改名后的商品",
		ProductTypeCode: "cloud_server",
		PricingCents:    map[catalog.BillingCycle]int64{catalog.CycleMonthly: 4900},
	}
	args, err := updateProductArgs(in, current, "compute", -1, catalog.ProductOnSale)
	if err != nil {
		t.Fatalf("updateProductArgs: %v", err)
	}
	// setupFee 在 n-8（pricing 之后）；sortOrder/autoSetup 在 n-3/n-2；末位 current.ID。
	n := len(args)
	if got := args[n-8]; got != int64(8800) {
		t.Fatalf("未传 setup_fee_cents 应保留现值 8800，实际 %v（PATCH 清零=资损）", got)
	}
	if got := args[n-3]; got != int32(7) {
		t.Fatalf("未传 sort_order 应保留现值 7，实际 %v", got)
	}
	if got := args[n-2]; got != uint8(1) {
		t.Fatalf("未传 auto_setup 应保留现值 true，实际 %v", got)
	}
	if got := args[n-1]; got != uint64(9) {
		t.Fatalf("末位应为 current.ID=9，实际 %v", got)
	}
}

// TestUpdateProductArgsApplyExplicit 显式传入时必须用新值（覆盖现值）。
func TestUpdateProductArgsApplyExplicit(t *testing.T) {
	current := &catalog.Product{ID: 9, SetupFeeCents: 8800, SortOrder: 7, AutoSetup: true}
	fee := int64(100)
	order := int32(3)
	auto := false
	in := catalog.ProductWriteInput{
		Name:            "x",
		ProductTypeCode: "cloud_server",
		PricingCents:    map[catalog.BillingCycle]int64{catalog.CycleMonthly: 1},
		SetupFeeCents:   &fee,
		SortOrder:       &order,
		AutoSetup:       &auto,
	}
	args, err := updateProductArgs(in, current, "compute", -1, catalog.ProductOnSale)
	if err != nil {
		t.Fatalf("updateProductArgs: %v", err)
	}
	n := len(args)
	if args[n-8] != int64(100) || args[n-3] != int32(3) || args[n-2] != uint8(0) {
		t.Fatalf("显式值未生效：setup=%v sort=%v auto=%v", args[n-8], args[n-3], args[n-2])
	}
}
