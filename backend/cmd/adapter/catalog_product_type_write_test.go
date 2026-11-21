package adapter

// 产品类型写适配器的 sqlmock 单测（覆盖 catalog_product_type_write.go）。
//
// # 为什么必须执行 SQL 而不是比对字符串
//
// 新建产品类型有三类靠字符串断言抓不到的静默错乱：
//
//  1. **列序漂移**：`label` 与 `icon` 相邻且同为字符串，INSERT 参数错位会把
//     图标键写成展示名——列表里「名称」一列显示成 `Platform`，而没有任何报错；
//  2. **回读扫描漂移**：`billing_mode` 与 `fulfillment_mode` 相邻且同型，
//     扫描错位会让计费形态与交付形态静默互换，直接影响开通与计费行为；
//  3. **默认值漏补**：`billing_mode` / `fulfillment_mode` 是 `NOT NULL` 且无
//     列默认参数化写法，未提交时必须在应用层补默认值；漏补会让 INSERT 撞
//     「不合法值」或写出空串（CHECK 允许空串吗？不允许——CHECK 是闭集，
//     空串会撞 3819 变成 500）。
//
// 用 sqlmock 的 ExpectExec/ExpectQuery + WithArgs 把语句形状、参数顺序、
// 回读列序一起钉死。SQL 文本用 `fragmentMatcher`（见 sqlmock_test.go）
// 做空白归一后的子串匹配。

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/catalog"
)

// newProductTypeWriteRepo 用 sqlmock 连接池构造产品类型写适配器。
func newProductTypeWriteRepo(t *testing.T, db *sql.DB) *CatalogProductTypeWriteRepo {
	t.Helper()
	r, err := NewCatalogProductTypeWriteRepo(db)
	if err != nil {
		t.Fatalf("NewCatalogProductTypeWriteRepo: %v", err)
	}
	return r
}

// productTypeRowColumns 是回读列集（与 catalogProductTypeColumns 同序）。
func productTypeRowColumns() []string {
	return []string{
		"id", "code", "label", "icon", "purchase_template_key", "console_template_key",
		"capabilities_json", "billing_mode", "fulfillment_mode", "plugin_driven",
		"sort_order", "is_enabled", "created_at", "updated_at",
	}
}

// productTypeRowValues 返回一行产品类型值（云服务器）。
func productTypeRowValues() []driverValue {
	return []driverValue{
		uint64(3), "cloud_server", "云服务器", "Platform", "compute", nil,
		[]byte(`["provisioning","entitlement_grant"]`), "recurring", "provisioning",
		int8(0), uint16(10), int8(1), testTime, testTime,
	}
}

// ── 构造器与零值 ────────────────────────────────────────────────────────

// TestCatalogProductTypeWriteRepoRejectsNilDB 构造器拒绝 nil DB。
func TestCatalogProductTypeWriteRepoRejectsNilDB(t *testing.T) {
	if _, err := NewCatalogProductTypeWriteRepo(nil); err == nil {
		t.Fatal("nil DB 应被拒")
	}
}

// TestCatalogProductTypeWriteRepoZeroValue 零值适配器返回具名错误而不是 panic。
func TestCatalogProductTypeWriteRepoZeroValue(t *testing.T) {
	var r *CatalogProductTypeWriteRepo
	if err := r.ready(); !errors.Is(err, errProductTypeWriteNotReady) {
		t.Fatalf("应返回 errProductTypeWriteNotReady，实际 %v", err)
	}
	if _, err := r.CreateProductType(context.Background(), catalog.ProductTypeCreateInput{
		Code: "x", Name: "X",
	}); !errors.Is(err, errProductTypeWriteNotReady) {
		t.Fatalf("CreateProductType 应返回 NotReady，实际 %v", err)
	}
}

// TestCatalogProductTypeWriteRepoRejectsUnnormalized 未归一化的输入直接拒绝。
//
// 空 code 会撞 uk_code（空串唯一）或写出一个无法识别的类型，属于不可逆的
// 数据污染；适配器不能依赖调用方一定归一化过。
func TestCatalogProductTypeWriteRepoRejectsUnnormalized(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newProductTypeWriteRepo(t, db)

	if _, err := repo.CreateProductType(context.Background(),
		catalog.ProductTypeCreateInput{Name: "X"}); err == nil {
		t.Fatal("空 code 应被拒")
	}
	if _, err := repo.CreateProductType(context.Background(),
		catalog.ProductTypeCreateInput{Code: "x"}); err == nil {
		t.Fatal("空 name 应被拒")
	}
}

// ── Create ─────────────────────────────────────────────────────────────

// TestProductTypeWriteCreateDefaults 只提交 code/name：其余列必须补默认值。
//
// 断言的重点是**参数顺序**（code, label, icon, 模板键 ×2, 能力, 计费, 交付,
// 插件驱动, 排序, 启用）与「未提交走默认」的三个值。
func TestProductTypeWriteCreateDefaults(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newProductTypeWriteRepo(t, db)

	mock.ExpectExec("INSERT INTO catalog_product_types").
		WithArgs(
			"cloud_server", "云服务器", "",
			nil, nil, nil,
			"recurring", "provisioning", int8(0), uint16(0), int8(1),
		).
		WillReturnResult(sqlmock.NewResult(3, 1))
	row := productTypeRowValues()
	mock.ExpectQuery("FROM catalog_product_types WHERE id = ?").
		WithArgs(uint64(3)).
		WillReturnRows(sqlmock.NewRows(productTypeRowColumns()).AddRow(row...))

	got, err := repo.CreateProductType(context.Background(), catalog.ProductTypeCreateInput{
		Code: "cloud_server", Name: "云服务器",
	})
	if err != nil {
		t.Fatalf("CreateProductType: %v", err)
	}
	// 逐字段核对映射：列序漂移会在这里立刻变红。
	if got.ID != 3 || got.Code != "cloud_server" || got.Label != "云服务器" ||
		got.Icon != "Platform" || got.PurchaseTemplateKey == nil ||
		*got.PurchaseTemplateKey != "compute" || got.ConsoleTemplateKey != nil {
		t.Fatalf("回读字段映射错误（扫描顺序漂移？）: %+v", got)
	}
	if len(got.Capabilities) != 2 || got.Capabilities[0] != "provisioning" {
		t.Fatalf("能力清单解析错误: %+v", got.Capabilities)
	}
	if got.BillingMode != catalog.BillingRecurring ||
		got.FulfillmentMode != catalog.FulfillProvisioning || !got.Enabled {
		t.Fatalf("计费/交付形态映射错误: %+v", got)
	}
	mustMet(t, mock)
}

// TestProductTypeWriteCreateAllFields 提交全部附加字段：逐参数核对。
func TestProductTypeWriteCreateAllFields(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newProductTypeWriteRepo(t, db)

	purchase := "compute"
	console := "compute_console"
	enabled := false
	mock.ExpectExec("INSERT INTO catalog_product_types").
		WithArgs(
			"game_cloud", "游戏云", "Gamepad",
			purchase, console, []byte(`["provisioning"]`),
			"usage", "manual", int8(1), uint16(20), int8(0),
		).
		WillReturnResult(sqlmock.NewResult(9, 1))
	row := productTypeRowValues()
	row[0] = uint64(9)
	row[1] = "game_cloud"
	row[2] = "游戏云"
	row[3] = "Gamepad"
	row[4] = "compute"
	row[5] = "compute_console"
	row[7] = "usage"
	row[8] = "manual"
	row[9] = int8(1)
	row[10] = uint16(20)
	row[11] = int8(0)
	mock.ExpectQuery("FROM catalog_product_types WHERE id = ?").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(productTypeRowColumns()).AddRow(row...))

	_, err := repo.CreateProductType(context.Background(), catalog.ProductTypeCreateInput{
		Code: "game_cloud", Name: "游戏云", Icon: "Gamepad",
		PurchaseTemplateKey: &purchase, ConsoleTemplateKey: &console,
		Capabilities:    []string{"provisioning"},
		BillingMode:     catalog.BillingUsage,
		FulfillmentMode: catalog.FulfillManual,
		PluginDriven:    true,
		SortOrder:       20,
		Enabled:         &enabled,
	})
	if err != nil {
		t.Fatalf("CreateProductType: %v", err)
	}
	mustMet(t, mock)
}

// TestProductTypeWriteCreateDuplicateCode 1062 翻成域哨兵，且回滚。
func TestProductTypeWriteCreateDuplicateCode(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newProductTypeWriteRepo(t, db)

	mock.ExpectExec("INSERT INTO catalog_product_types").
		WillReturnError(&mysql.MySQLError{
			Number:  1062,
			Message: "Duplicate entry 'cloud_server' for key 'uk_code'",
		})

	_, err := repo.CreateProductType(context.Background(), catalog.ProductTypeCreateInput{
		Code: "cloud_server", Name: "云服务器",
	})
	if !errors.Is(err, catalog.ErrProductTypeCodeConflict) {
		t.Fatalf("1062 应翻译成 ErrProductTypeCodeConflict，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestProductTypeWriteCreateDBFailure 其余故障原样包装，由 HTTP 层归一成 500。
func TestProductTypeWriteCreateDBFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newProductTypeWriteRepo(t, db)

	boom := errors.New("connection lost")
	mock.ExpectExec("INSERT INTO catalog_product_types").WillReturnError(boom)

	_, err := repo.CreateProductType(context.Background(), catalog.ProductTypeCreateInput{
		Code: "cloud_server", Name: "云服务器",
	})
	if err == nil || !errors.Is(err, boom) {
		t.Fatalf("应包装底层错误，实际 %v", err)
	}
	if errors.Is(err, catalog.ErrProductTypeCodeConflict) {
		t.Fatal("非 1062 不得翻成 code 冲突")
	}
	mustMet(t, mock)
}

// TestProductTypeWriteCreateReadbackMissing 回读不到行 → 内部错误（不是零值）。
//
// 返回零值类型会让响应看起来像「一条空类型」（code 为空），而它已经被写进库；
// 必须显式失败，让调用方重试或核查。
func TestProductTypeWriteCreateReadbackMissing(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newProductTypeWriteRepo(t, db)

	mock.ExpectExec("INSERT INTO catalog_product_types").
		WillReturnResult(sqlmock.NewResult(3, 1))
	mock.ExpectQuery("FROM catalog_product_types WHERE id = ?").
		WithArgs(uint64(3)).
		WillReturnError(sql.ErrNoRows)

	got, err := repo.CreateProductType(context.Background(), catalog.ProductTypeCreateInput{
		Code: "cloud_server", Name: "云服务器",
	})
	if err == nil {
		t.Fatal("回读不到行应报错")
	}
	if got != nil {
		t.Fatalf("失败时不得返回半成品，实际 %+v", got)
	}
	mustMet(t, mock)
}

// TestProductTypeWriteCreateLastInsertIDFailure 驱动不返回主键 → 内部错误。
func TestProductTypeWriteCreateLastInsertIDFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newProductTypeWriteRepo(t, db)

	mock.ExpectExec("INSERT INTO catalog_product_types").
		WillReturnResult(sqlmock.NewResult(0, 1))

	if _, err := repo.CreateProductType(context.Background(), catalog.ProductTypeCreateInput{
		Code: "cloud_server", Name: "云服务器",
	}); err == nil {
		t.Fatal("无有效主键应报错")
	}
	mustMet(t, mock)
}

// ── 扫描映射 ───────────────────────────────────────────────────────────

// TestProductTypeWriteScanMapsAllColumns 列序与字段一一对应（计费/交付不得互换）。
func TestProductTypeWriteScanMapsAllColumns(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newProductTypeWriteRepo(t, db)

	row := productTypeRowValues()
	row[7] = "one_time"
	row[8] = "entitlement_grant"
	mock.ExpectExec("INSERT INTO catalog_product_types").
		WillReturnResult(sqlmock.NewResult(3, 1))
	mock.ExpectQuery("FROM catalog_product_types WHERE id = ?").
		WithArgs(uint64(3)).
		WillReturnRows(sqlmock.NewRows(productTypeRowColumns()).AddRow(row...))

	got, err := repo.CreateProductType(context.Background(), catalog.ProductTypeCreateInput{
		Code: "cloud_server", Name: "云服务器",
	})
	if err != nil {
		t.Fatalf("CreateProductType: %v", err)
	}
	if got.BillingMode != catalog.BillingOneTime {
		t.Fatalf("billing_mode 应读成 one_time，实际 %q（扫描错位？）", string(got.BillingMode))
	}
	if got.FulfillmentMode != catalog.FulfillEntitlementGrant {
		t.Fatalf("fulfillment_mode 应读成 entitlement_grant，实际 %q（扫描错位？）",
			string(got.FulfillmentMode))
	}
	if got.SortOrder != 10 || !got.Enabled || got.PluginDriven {
		t.Fatalf("排序/启用/插件驱动映射错误: %+v", got)
	}
	if got.CreatedAt == nil || got.UpdatedAt == nil {
		t.Fatal("时间戳应被读出")
	}
	mustMet(t, mock)
}
