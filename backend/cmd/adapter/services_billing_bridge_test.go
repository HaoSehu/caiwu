package adapter

// 流量包设置与升级目标的适配器测试（sqlmock）。
//
// 三条要钉死的性质：
//
//  1. **金额换算**：`traffic_package_catalog.price` 是「元」字符串，
//     换算成分走严格路径（>2 位小数拒绝、不静默截断）；
//  2. **分类继承**：三级分组与它的二级分组都算命中，`category_id=0` 不限；
//  3. **升级目标的失败语义**：商品不存在/下架 → ErrUpgradeTargetNotFound；
//     没有启用绑定 → ErrUpstreamNotConfigured（两者对外状态码不同）。

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/services"
)

// ── 配置读取 ───────────────────────────────────────────────────────────

// TestTrafficSettingsReadConfigDefaults 无配置行时返回与旧系统一致的默认值。
func TestTrafficSettingsReadConfigDefaults(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery("SELECT id, group_key, item_key, item_value, updated_at FROM platform_settings WHERE group_key = ?").
		WithArgs("traffic_package").
		WillReturnRows(sqlmock.NewRows([]string{"id", "group_key", "item_key", "item_value", "updated_at"}))

	repo, err := NewTrafficPackageSettingsRepo(db)
	if err != nil {
		t.Fatalf("构造: %v", err)
	}
	cfg, err := repo.ReadConfig(context.Background())
	if err != nil {
		t.Fatalf("读取: %v", err)
	}
	def := services.DefaultTrafficPackageConfig()
	if cfg.Enabled != def.Enabled || cfg.OptionField != def.OptionField ||
		cfg.OptionKeyword != def.OptionKeyword || cfg.AllowChoiceMode != def.AllowChoiceMode ||
		cfg.AllowQuantityMode != def.AllowQuantityMode {
		t.Fatalf("默认值应与 DefaultTrafficPackageConfig 一致: %+v", cfg)
	}
	mustMet(t, mock)
}

// TestTrafficSettingsReadConfigOverrides 配置行覆盖默认值（含开关解析）。
func TestTrafficSettingsReadConfigOverrides(t *testing.T) {
	db, mock := newMockDB(t)
	rows := sqlmock.NewRows([]string{"id", "group_key", "item_key", "item_value", "updated_at"}).
		AddRow(1, "traffic_package", "traffic_package_enabled", "0", time.Now()).
		AddRow(2, "traffic_package", "traffic_package_option_field", "flow", time.Now()).
		AddRow(3, "traffic_package", "traffic_package_allow_quantity_mode", "false", time.Now())
	mock.ExpectQuery("FROM platform_settings WHERE group_key = ?").WithArgs("traffic_package").WillReturnRows(rows)

	repo, _ := NewTrafficPackageSettingsRepo(db)
	cfg, err := repo.ReadConfig(context.Background())
	if err != nil {
		t.Fatalf("读取: %v", err)
	}
	if cfg.Enabled {
		t.Error("enabled=0 应解析为 false")
	}
	if cfg.OptionField != "flow" {
		t.Errorf("option_field 应被覆盖，实际 %q", cfg.OptionField)
	}
	if cfg.AllowQuantityMode {
		t.Error("allow_quantity_mode=false 应解析为 false")
	}
	mustMet(t, mock)
}

// TestTrafficSettingsReadConfigFailsClosedOnDBError SQL 故障必须上抛。
func TestTrafficSettingsReadConfigFailsClosedOnDBError(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery("FROM platform_settings WHERE group_key = ?").
		WillReturnError(errors.New("db down"))

	repo, _ := NewTrafficPackageSettingsRepo(db)
	if _, err := repo.ReadConfig(context.Background()); err == nil {
		t.Fatal("SQL 故障不应按默认值继续（会让关闭的功能重新开放）")
	}
	mustMet(t, mock)
}

// TestTrafficSettingsRejectsNilDB fail-closed。
func TestTrafficSettingsRejectsNilDB(t *testing.T) {
	if _, err := NewTrafficPackageSettingsRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝")
	}
}

// ── 目录读取 ───────────────────────────────────────────────────────────

// TestTrafficSettingsReadCatalogFiltersByCategory 分类继承 + 商品白名单 + 价格换算。
func TestTrafficSettingsReadCatalogFiltersByCategory(t *testing.T) {
	db, mock := newMockDB(t)
	items := `[
	  {"category_id": 7, "target_value": 500, "price": "50.00", "sort_order": 2},
	  {"category_id": 8, "target_value": 1024, "price": "90.00", "sort_order": 1},
	  {"category_id": 99, "target_value": 200, "price": "20.00"},
	  {"category_id": 0, "target_value": 100, "price": "10.00", "product_ids": [3]},
	  {"category_id": 0, "target_value": 300, "price": "30.00", "product_ids": [999]},
	  {"category_id": 0, "target_value": 400, "price": "40.000", "enabled": false}
	]`
	mock.ExpectQuery("FROM platform_settings WHERE group_key = ?").
		WithArgs("traffic_package_catalog").
		WillReturnRows(sqlmock.NewRows([]string{"id", "group_key", "item_key", "item_value", "updated_at"}).
			AddRow(1, "traffic_package_catalog", "items", items, time.Now()))
	// 商品 3 挂在三级分组 7，而 7 属于二级分组 8。
	mock.ExpectQuery("FROM catalog_products WHERE id = ? AND deleted_at IS NULL").
		WithArgs(uint64(3)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "name", "product_group_id", "service_type_code", "product_type",
			"console_template", "purchase_template_key", "active_release_id",
			"custom_display_name", "remark", "pricing", "setup_fee_cents",
			"config_options", "purchase_requires", "stock", "status", "sort_order",
			"auto_setup", "created_at", "updated_at",
		}).AddRow(3, "云服务器", 7, nil, "cloud_server", "compute", nil, nil,
			nil, nil, []byte(`{"monthly":9900}`), 0, nil, nil, -1, 1, 0, 1, nil, nil))
	mock.ExpectQuery("FROM catalog_third_product_groups WHERE id = ?").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "second_product_group_id", "name", "slug", "description",
			"sort_order", "is_visible", "created_at", "updated_at",
		}).AddRow(7, 8, "分组", nil, nil, 0, 1, nil, nil))

	repo, _ := NewTrafficPackageSettingsRepo(db)
	entries, err := repo.ReadCatalog(context.Background(), &services.Service{ID: 1, ProductID: 3})
	if err != nil {
		t.Fatalf("读取目录: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("应剩 3 个档位（500/1024/100），实际 %d：%+v", len(entries), entries)
	}
	// 排序：(sort_order ASC, TargetGB ASC)；未配 sort_order 的档位默认 0，排最前。
	if entries[0].TargetGB != 100 || entries[1].TargetGB != 1024 || entries[2].TargetGB != 500 {
		t.Fatalf("排序错误: %d, %d, %d", entries[0].TargetGB, entries[1].TargetGB, entries[2].TargetGB)
	}
	if entries[2].PriceCents != 5000 {
		t.Errorf("50.00 元应为 5000 分，实际 %d", entries[2].PriceCents)
	}
	mustMet(t, mock)
}

// TestTrafficSettingsReadCatalogSkipsBadPrice 单个档位价格坏掉不拖垮整个列表。
func TestTrafficSettingsReadCatalogSkipsBadPrice(t *testing.T) {
	db, mock := newMockDB(t)
	// 400 的价格 "40.000" 超过 2 位小数 → 跳过该档位（严格路径：不截断）。
	items := `[
	  {"category_id": 0, "target_value": 200, "price": "20.00"},
	  {"category_id": 0, "target_value": 400, "price": "40.000"}
	]`
	mock.ExpectQuery("FROM platform_settings WHERE group_key = ?").
		WithArgs("traffic_package_catalog").
		WillReturnRows(sqlmock.NewRows([]string{"id", "group_key", "item_key", "item_value", "updated_at"}).
			AddRow(1, "traffic_package_catalog", "items", items, time.Now()))
	mock.ExpectQuery("FROM catalog_products WHERE id = ?").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "name", "product_group_id", "service_type_code", "product_type",
			"console_template", "purchase_template_key", "active_release_id",
			"custom_display_name", "remark", "pricing", "setup_fee_cents",
			"config_options", "purchase_requires", "stock", "status", "sort_order",
			"auto_setup", "created_at", "updated_at",
		}).AddRow(3, "云服务器", nil, nil, "cloud_server", "compute", nil, nil,
			nil, nil, []byte(`{}`), 0, nil, nil, -1, 1, 0, 1, nil, nil))

	repo, _ := NewTrafficPackageSettingsRepo(db)
	entries, err := repo.ReadCatalog(context.Background(), &services.Service{ID: 1, ProductID: 3})
	if err != nil {
		t.Fatalf("读取目录: %v", err)
	}
	if len(entries) != 1 || entries[0].TargetGB != 200 {
		t.Fatalf("坏档位应被跳过、其余保留，实际 %+v", entries)
	}
	mustMet(t, mock)
}

// TestTrafficSettingsReadCatalogBadJSON 整组 JSON 坏掉必须报错（不能静默空目录）。
func TestTrafficSettingsReadCatalogBadJSON(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery("FROM platform_settings WHERE group_key = ?").
		WithArgs("traffic_package_catalog").
		WillReturnRows(sqlmock.NewRows([]string{"id", "group_key", "item_key", "item_value", "updated_at"}).
			AddRow(1, "traffic_package_catalog", "items", "not-json", time.Now()))

	repo, _ := NewTrafficPackageSettingsRepo(db)
	if _, err := repo.ReadCatalog(context.Background(), &services.Service{ID: 1, ProductID: 3}); err == nil {
		t.Fatal("坏 JSON 应报错（否则运营会以为档位没配）")
	}
	mustMet(t, mock)
}

// ── 升级目标 ───────────────────────────────────────────────────────────

// upgradeProductRow 是 catalog_products 的完整列集（与 GetProductByID 对齐）。
func upgradeProductRow(id uint64, name, productType string, status int8) *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"id", "name", "product_group_id", "service_type_code", "product_type",
		"console_template", "purchase_template_key", "active_release_id",
		"custom_display_name", "remark", "pricing", "setup_fee_cents",
		"config_options", "purchase_requires", "stock", "status", "sort_order",
		"auto_setup", "created_at", "updated_at",
	}).AddRow(id, name, nil, nil, productType, "compute", nil, nil,
		nil, nil, []byte(`{"monthly":19900}`), 0, nil, nil, -1, status, 0, 1, nil, nil)
}

// TestUpgradeSpecResolveSuccess 读到目标商品与上游商品 ID。
func TestUpgradeSpecResolveSuccess(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery("FROM catalog_products WHERE id = ? AND deleted_at IS NULL").
		WithArgs(uint64(9)).
		WillReturnRows(upgradeProductRow(9, "2C4G", "cloud_server", 1))
	mock.ExpectQuery("FROM catalog_product_upstream_bindings").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "product_id", "supplier_plugin_binding_id", "plugin_id", "provider_key",
			"upstream_product_id", "upstream_product_snapshot_json", "option_schema_json",
			"provision_policy_json", "auto_setup", "status", "last_synced_at",
			"last_sync_error", "created_at", "updated_at",
		}).AddRow(5, 9, 2, 11, "zjmf", "up-9", nil, nil, nil, 1, 1, nil, nil, nil, nil))

	repo, err := NewServicesUpgradeSpecRepo(db)
	if err != nil {
		t.Fatalf("构造: %v", err)
	}
	spec, err := repo.ResolveUpgradeTarget(context.Background(), 9)
	if err != nil {
		t.Fatalf("解析: %v", err)
	}
	if spec.ProductID != 9 || spec.UpstreamProductID != "up-9" || spec.Name != "2C4G" {
		t.Fatalf("解析结果错误: %+v", spec)
	}
	mustMet(t, mock)
}

// TestUpgradeSpecNotFound 商品不存在 → ErrUpgradeTargetNotFound（对外 422）。
func TestUpgradeSpecNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery("FROM catalog_products WHERE id = ?").
		WithArgs(uint64(404)).
		WillReturnError(sql.ErrNoRows)

	repo, _ := NewServicesUpgradeSpecRepo(db)
	_, err := repo.ResolveUpgradeTarget(context.Background(), 404)
	if !errors.Is(err, services.ErrUpgradeTargetNotFound) {
		t.Fatalf("应 ErrUpgradeTargetNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestUpgradeSpecOffSale 下架商品 → ErrUpgradeTargetNotFound。
func TestUpgradeSpecOffSale(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery("FROM catalog_products WHERE id = ?").
		WithArgs(uint64(9)).
		WillReturnRows(upgradeProductRow(9, "2C4G", "cloud_server", 0))

	repo, _ := NewServicesUpgradeSpecRepo(db)
	_, err := repo.ResolveUpgradeTarget(context.Background(), 9)
	if !errors.Is(err, services.ErrUpgradeTargetNotFound) {
		t.Fatalf("下架商品应 ErrUpgradeTargetNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestUpgradeSpecNoBinding 没有启用的上游绑定 → ErrUpstreamNotConfigured（对外 503）。
func TestUpgradeSpecNoBinding(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery("FROM catalog_products WHERE id = ?").
		WithArgs(uint64(9)).
		WillReturnRows(upgradeProductRow(9, "2C4G", "cloud_server", 1))
	mock.ExpectQuery("FROM catalog_product_upstream_bindings").
		WithArgs(uint64(9)).
		WillReturnError(sql.ErrNoRows)

	repo, _ := NewServicesUpgradeSpecRepo(db)
	_, err := repo.ResolveUpgradeTarget(context.Background(), 9)
	if !errors.Is(err, services.ErrUpstreamNotConfigured) {
		t.Fatalf("无绑定应 ErrUpstreamNotConfigured，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestUpgradeSpecRejectsNilDB fail-closed。
func TestUpgradeSpecRejectsNilDB(t *testing.T) {
	if _, err := NewServicesUpgradeSpecRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝")
	}
}
