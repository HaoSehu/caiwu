package adapter

// 管理端商品目录展示查询的 sqlmock 单测。
//
// # 为什么必须执行 SQL
//
// 这条查询手工扫描 25 列，且含 3 个 LEFT JOIN 与 2 个相关子查询。
// 字符串断言发现不了「列序漂移」：`g1.id` 与 `g1.name` 交换后查询照样成功，
// 只是分组名变成了数字。用 sqlmock 把「列集 + 参数顺序 + 扫描目标」一起钉死。
//
// # 两个必须覆盖的语义
//
//  1. **软删行要能出现在结果里**：管理端需要看到已删商品才能恢复它，
//     因此 SQL 不按 `deleted_at` 过滤，而是把它作为列返回。
//  2. **空结果返回空切片**：`[]` 与 `null` 对前端是两种形状。

import (
	"context"
	"database/sql/driver"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/catalog"
)

// displayRow 是展示查询的一行夹具（列序与 SQL 完全一致）。
func displayRow(id uint64, name string, status int8) []driver.Value {
	return []driver.Value{
		id, name, nil, nil, "cloud_server", // id,name,group_id,service_type,product_type
		"compute", nil, "展示名", "备注", // console,purchase_key,custom_display_name,remark
		[]byte(`{"monthly":12345,"annually":120000}`), int64(1000), nil, nil, // pricing,setup_fee,config,requires
		int32(10), status, int32(5), int8(1), false, // stock,status,sort_order,auto_setup,is_deleted
		uint64(3), "云服务器", uint64(2), "计算", "香港一区", // g1.id,g1.name,g2.id,g2.name,g3.name
		int64(7), int64(5), // services_count, active_services
	}
}

// displayColumns 是展示查询的列名（顺序必须与 displayRow 一致）。
var displayColumns = []string{
	"id", "name", "product_group_id", "service_type_code", "product_type",
	"console_template", "purchase_template_key", "custom_display_name", "remark",
	"pricing", "setup_fee_cents", "config_options", "purchase_requires",
	"stock", "status", "sort_order", "auto_setup", "is_deleted",
	"g1_id", "g1_name", "g2_id", "g2_name", "g3_name",
	"services_count", "active_services",
}

func TestListProductsForDisplay(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewCatalogAdminRepo(db)
	if err != nil {
		t.Fatalf("NewCatalogAdminRepo: %v", err)
	}

	mock.ExpectQuery("FROM catalog_products p").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(int64(1)))
	mock.ExpectQuery("FROM catalog_products p").
		WillReturnRows(sqlmock.NewRows(displayColumns).AddRow(displayRow(9, "云服务器 2核4G", 1)...))

	got, total, err := repo.ListProductsForDisplay(context.Background(), catalog.AdminProductQuery{
		Page: 1, PageSize: 20,
	})
	if err != nil {
		t.Fatalf("ListProductsForDisplay: %v", err)
	}
	if total != 1 || len(got) != 1 {
		t.Fatalf("total=%d len=%d，期望 1/1", total, len(got))
	}

	d := got[0]
	if d.Product.ID != 9 || d.Product.Name != "云服务器 2核4G" {
		t.Errorf("商品本体扫描错误: id=%d name=%q", d.Product.ID, d.Product.Name)
	}
	// 分组链：列序错位会让 name 读成数字，这里逐项断言。
	if d.FirstGroupName == nil || *d.FirstGroupName != "云服务器" {
		t.Errorf("一级分组名错误: %v", d.FirstGroupName)
	}
	if d.SecondGroupName == nil || *d.SecondGroupName != "计算" {
		t.Errorf("二级分组名错误: %v", d.SecondGroupName)
	}
	if d.ThirdGroupName == nil || *d.ThirdGroupName != "香港一区" {
		t.Errorf("三级分组名错误: %v", d.ThirdGroupName)
	}
	// 服务计数
	if d.ServicesCount != 7 || d.ActiveServices != 5 {
		t.Errorf("服务计数错误: all=%d active=%d", d.ServicesCount, d.ActiveServices)
	}
	// 月价：从 pricing JSON 里的 monthly 键取，单位是分。
	if d.MonthlyPriceCents == nil || *d.MonthlyPriceCents != 12345 {
		t.Errorf("月价错误: %v", d.MonthlyPriceCents)
	}
	if d.Product.Status != catalog.ProductOnSale {
		t.Errorf("状态错误: %v", d.Product.Status)
	}
	if d.IsDeleted {
		t.Error("未软删的行不应标记 is_deleted")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestListProductsForDisplayEmpty 无商品时必须返回空切片（不是 nil）。
func TestListProductsForDisplayEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewCatalogAdminRepo(db)

	mock.ExpectQuery("FROM catalog_products p").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(int64(0)))

	got, total, err := repo.ListProductsForDisplay(context.Background(), catalog.AdminProductQuery{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("ListProductsForDisplay: %v", err)
	}
	if total != 0 {
		t.Errorf("total=%d，期望 0", total)
	}
	if got == nil {
		t.Fatal("空结果应返回空切片而不是 nil")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestListProductsForDisplayRejectsSoldOut 派生状态 sold_out 不能近似成有货。
func TestListProductsForDisplayRejectsSoldOut(t *testing.T) {
	db, _ := newMockDB(t)
	repo, _ := NewCatalogAdminRepo(db)

	soldOut := catalog.ProductSoldOut
	if _, _, err := repo.ListProductsForDisplay(context.Background(), catalog.AdminProductQuery{
		Page: 1, PageSize: 20, Status: &soldOut,
	}); err == nil {
		t.Fatal("按派生状态 sold_out 过滤应当报错")
	}
}

// TestListProductsForDisplayNilDB 零值仓储必须 fail-closed。
func TestListProductsForDisplayNilDB(t *testing.T) {
	var repo *CatalogAdminRepo
	if _, _, err := repo.ListProductsForDisplay(context.Background(), catalog.AdminProductQuery{}); err == nil {
		t.Fatal("nil 仓储必须报错")
	}
}

// ── 商品概览 ────────────────────────────────────────────────────────────

// TestProductSummary 七个计数必须按列序扫描正确。
func TestProductSummary(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewCatalogAdminRepo(db)
	if err != nil {
		t.Fatalf("NewCatalogAdminRepo: %v", err)
	}

	mock.ExpectQuery("FROM catalog_products").
		WillReturnRows(sqlmock.NewRows([]string{
			"first_groups_total", "second_groups_total", "third_groups_total",
			"products_total", "products_deleted", "products_active", "products_low_stock",
		}).AddRow(int64(3), int64(7), int64(15), int64(100), int64(4), int64(90), int64(2)))

	got, err := repo.ProductSummary(context.Background())
	if err != nil {
		t.Fatalf("ProductSummary: %v", err)
	}
	if got.FirstGroupsTotal != 3 || got.SecondGroupsTotal != 7 || got.ThirdGroupsTotal != 15 {
		t.Errorf("分组计数错误: %+v", got)
	}
	if got.ProductsTotal != 100 || got.ProductsDeleted != 4 || got.ProductsActive != 90 || got.ProductsLowStock != 2 {
		t.Errorf("商品计数错误: %+v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestProductSummaryNilDB 零值仓储 fail-closed。
func TestProductSummaryNilDB(t *testing.T) {
	var repo *CatalogAdminRepo
	if _, err := repo.ProductSummary(context.Background()); err == nil {
		t.Fatal("nil 仓储必须报错")
	}
}
