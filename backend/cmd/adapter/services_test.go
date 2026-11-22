package adapter

// services 域适配器单测。
//
// 覆盖三类：
//
//  1. **纯函数**（行映射、快照投影、白名单取值、单号格式）——无需 DB；
//  2. **fail-closed**（nil DB / nil 依赖必须构造失败，零值适配器报错而非 panic）；
//  3. **sqlmock**（每个仓储写方法一条，断言 SQL 文本 + 参数顺序）。
//
// 密文相关的用例是本文件最重要的部分：`secret_encrypted` **只能**换算成布尔，
// 任何形式的密文都不得出现在返回值里。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/services"
)

// ── 构造 fail-closed ───────────────────────────────────────────────────

// mustServicesRepo 构造 ServicesRepo（构造失败即结束测试）。
//
// 不用 `repo, _ :=`：构造器 fail-closed 是设计的一部分，测试忽略它的错误
// 会在第一次方法调用时 nil 解引用，错误位置指向调用点而不是装配点。
func mustServicesRepo(t *testing.T, db *sql.DB) *ServicesRepo {
	t.Helper()
	repo, err := NewServicesRepo(db)
	if err != nil {
		t.Fatalf("构造 ServicesRepo 失败: %v", err)
	}
	return repo
}

// mustAuditRepo 同 mustServicesRepo。
func mustAuditRepo(t *testing.T, db *sql.DB) *ServicesAuditRepo {
	t.Helper()
	repo, err := NewServicesAuditRepo(db)
	if err != nil {
		t.Fatalf("构造 ServicesAuditRepo 失败: %v", err)
	}
	return repo
}

// mustPricingRepo 同 mustServicesRepo。
func mustPricingRepo(t *testing.T, db *sql.DB) *ServicesPricingRepo {
	t.Helper()
	repo, err := NewServicesPricingRepo(db)
	if err != nil {
		t.Fatalf("构造 ServicesPricingRepo 失败: %v", err)
	}
	return repo
}

// mustCouponBridge 同 mustServicesRepo。
func mustCouponBridge(t *testing.T, db *sql.DB) *ServicesCouponBridge {
	t.Helper()
	b, err := NewServicesCouponBridge(db)
	if err != nil {
		t.Fatalf("构造 ServicesCouponBridge 失败: %v", err)
	}
	return b
}

// mustRuntimeBridge 构造运行态桥接（构造失败即结束测试）。
func mustRuntimeBridge(t *testing.T, db *sql.DB) (*ServicesRuntimeRepo, *ProvisioningRepo) {
	t.Helper()
	prov, err := NewProvisioningRepo(db)
	if err != nil {
		t.Fatalf("构造 ProvisioningRepo 失败: %v", err)
	}
	b, err := NewServicesRuntimeRepo(prov)
	if err != nil {
		t.Fatalf("构造 ServicesRuntimeRepo 失败: %v", err)
	}
	return b, prov
}

func TestServicesRepoRejectsNilDB(t *testing.T) {
	if _, err := NewServicesRepo(nil); err == nil {
		t.Fatal("nil DB 应构造失败")
	}
	if _, err := NewServicesAuditRepo(nil); err == nil {
		t.Fatal("nil DB 应构造失败")
	}
	if _, err := NewServicesPricingRepo(nil); err == nil {
		t.Fatal("nil DB 应构造失败")
	}
	if _, err := NewServicesCouponBridge(nil); err == nil {
		t.Fatal("nil DB 应构造失败")
	}
}

func TestServicesRuntimeRepoRejectsNil(t *testing.T) {
	if _, err := NewServicesRuntimeRepo(nil); err == nil {
		t.Fatal("nil ProvisioningRepo 应构造失败")
	}
}

func TestServicesOrderPlacerRejectsNil(t *testing.T) {
	if _, err := NewServicesOrderPlacer(nil, nil, nil, nil, nil); err == nil {
		t.Fatal("全 nil 应构造失败")
	}
}

// TestServicesRepoZeroValueFailsLoudly 零值适配器必须报错，不能 nil 解引用 panic。
func TestServicesRepoZeroValueFailsLoudly(t *testing.T) {
	r := &ServicesRepo{}
	_, err := r.Get(context.Background(), 1)
	if err == nil {
		t.Fatal("零值适配器应报错")
	}
	if !strings.Contains(err.Error(), "未初始化") {
		t.Errorf("错误应说明未初始化，实际 %v", err)
	}
}

// ── 行映射 ─────────────────────────────────────────────────────────────

// TestServicesFromCatalogRowMapsFields 正常行映射。
func TestServicesFromCatalogRowMapsFields(t *testing.T) {
	expires := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	remark := "note"
	row := &dbgen.CatalogService{
		ID:              42,
		UserID:          7,
		ProductID:       3,
		OrderID:         sql.NullInt64{Int64: 100, Valid: true},
		InvoiceID:       sql.NullInt64{},
		Name:            "web",
		Domain:          "web.example.com",
		BillingCycle:    "monthly",
		AmountCents:     9900,
		Status:          1,
		AutoRenew:       1,
		ExpiresAt:       sql.NullTime{Time: expires, Valid: true},
		SuspendedReason: sql.NullString{},
		ProvisionData:   rawPtr(`{"custom_hostname":"web-01"}`),
		Remark:          sql.NullString{String: remark, Valid: true},
	}
	got, err := servicesFromCatalogRow(row)
	if err != nil {
		t.Fatalf("映射失败: %v", err)
	}
	if got.ID != 42 || got.UserID != 7 || got.ProductID != 3 {
		t.Errorf("ID 字段错误: %+v", got)
	}
	if got.Status != services.StatusActive {
		t.Errorf("状态应为 active，实际 %q", got.Status)
	}
	if !got.AutoRenew {
		t.Error("auto_renew 应为 true")
	}
	if got.OrderID == nil || *got.OrderID != 100 {
		t.Errorf("order_id 错误: %v", got.OrderID)
	}
	if got.InvoiceID != nil {
		t.Errorf("NULL invoice_id 应映射为 nil，实际 %v", *got.InvoiceID)
	}
	if got.ExpiresAt == nil || !got.ExpiresAt.Equal(expires) {
		t.Errorf("expires_at 错误: %v", got.ExpiresAt)
	}
	if got.Remark == nil || *got.Remark != remark {
		t.Errorf("remark 错误: %v", got.Remark)
	}
	if got.CustomHostname() != "web-01" {
		t.Errorf("provision_data 未搬运: %s", string(got.ProvisionData))
	}
}

// TestServicesFromCatalogRowRejectsBadStatus 非法状态必须报错。
func TestServicesFromCatalogRowRejectsBadStatus(t *testing.T) {
	row := &dbgen.CatalogService{ID: 1, UserID: 7, ProductID: 3, Status: 9}
	if _, err := servicesFromCatalogRow(row); err == nil {
		t.Fatal("非法状态应报错")
	}
}

// TestServicesFromCatalogRowKeepsNilProvisionData NULL 保持 nil（不是 "null" 字面量）。
func TestServicesFromCatalogRowKeepsNilProvisionData(t *testing.T) {
	row := &dbgen.CatalogService{ID: 1, UserID: 7, ProductID: 3, Status: 1, ProvisionData: nil}
	got, err := servicesFromCatalogRow(row)
	if err != nil {
		t.Fatalf("映射失败: %v", err)
	}
	if got.ProvisionData != nil {
		t.Errorf("NULL provision_data 应保持 nil，实际 %q", string(got.ProvisionData))
	}
	if got.CustomHostname() != "" {
		t.Error("无 provision_data 时自定义主机名应为空")
	}
}

// ── 运行态桥接 ─────────────────────────────────────────────────────────

// TestApplyConnectionJSONWhitelist 只读白名单键。
func TestApplyConnectionJSONWhitelist(t *testing.T) {
	info := &services.ConnectionInfo{}
	raw := json.RawMessage(`{
		"public_ip":"203.0.113.7",
		"internal_ip":"10.0.0.5",
		"username":"root",
		"ssh_port":2222,
		"password":"must-not-leak",
		"connection_secret":"must-not-leak"
	}`)
	applyConnectionJSON(info, raw)

	if info.PublicIP == nil || *info.PublicIP != "203.0.113.7" {
		t.Errorf("public_ip 错误: %v", info.PublicIP)
	}
	if info.PrivateIP == nil || *info.PrivateIP != "10.0.0.5" {
		t.Errorf("internal_ip 应映射到 private_ip，实际 %v", info.PrivateIP)
	}
	if info.Username == nil || *info.Username != "root" {
		t.Errorf("username 错误: %v", info.Username)
	}
	if info.SSHPort == nil || *info.SSHPort != 2222 {
		t.Errorf("ssh_port 错误: %v", info.SSHPort)
	}
	// 凭据类键不在结构体里，无法被搬出来——这是白名单的形状保证。
	rendered := renderConnectionInfo(info)
	for _, forbidden := range []string{"must-not-leak", "secret"} {
		if strings.Contains(rendered, forbidden) {
			t.Errorf("连接信息不得含 %q：%s", forbidden, rendered)
		}
	}
}

// renderConnectionInfo 把连接信息渲染成字符串（测试用，检视泄密）。
func renderConnectionInfo(c *services.ConnectionInfo) string {
	var b strings.Builder
	if c.PublicIP != nil {
		b.WriteString(*c.PublicIP)
	}
	if c.PrivateIP != nil {
		b.WriteString(*c.PrivateIP)
	}
	if c.Username != nil {
		b.WriteString(*c.Username)
	}
	return b.String()
}

// TestApplyConnectionJSONPrefersPublicIP public_ip 优先于 ip。
func TestApplyConnectionJSONPrefersPublicIP(t *testing.T) {
	info := &services.ConnectionInfo{}
	applyConnectionJSON(info, json.RawMessage(`{"public_ip":"1.1.1.1","ip":"2.2.2.2"}`))
	if info.PublicIP == nil || *info.PublicIP != "1.1.1.1" {
		t.Errorf("应优先 public_ip，实际 %v", info.PublicIP)
	}
}

// TestApplyConnectionJSONFallsBackToIP 缺 public_ip 时用 ip。
func TestApplyConnectionJSONFallsBackToIP(t *testing.T) {
	info := &services.ConnectionInfo{}
	applyConnectionJSON(info, json.RawMessage(`{"ip":"2.2.2.2"}`))
	if info.PublicIP == nil || *info.PublicIP != "2.2.2.2" {
		t.Errorf("应回落到 ip，实际 %v", info.PublicIP)
	}
}

// TestApplyConnectionJSONBadJSONIsTolerated 坏 JSON 按「无额外信息」处理。
func TestApplyConnectionJSONBadJSONIsTolerated(t *testing.T) {
	info := &services.ConnectionInfo{}
	applyConnectionJSON(info, json.RawMessage(`{broken`))
	if info.PublicIP != nil || info.Username != nil {
		t.Errorf("坏 JSON 应不填任何字段，实际 %+v", info)
	}
}

// TestApplyConnectionJSONRejectsOutOfRangePort 超范围端口视为未知。
func TestApplyConnectionJSONRejectsOutOfRangePort(t *testing.T) {
	info := &services.ConnectionInfo{}
	applyConnectionJSON(info, json.RawMessage(`{"ssh_port":70000}`))
	if info.SSHPort != nil {
		t.Errorf("端口 70000 应被拒绝，实际 %d", *info.SSHPort)
	}
}

// TestApplyConnectionJSONKeepsSnapshotPort 快照列端口优先于 JSON。
func TestApplyConnectionJSONKeepsSnapshotPort(t *testing.T) {
	port := uint32(22)
	info := &services.ConnectionInfo{SSHPort: &port}
	applyConnectionJSON(info, json.RawMessage(`{"ssh_port":2222}`))
	if *info.SSHPort != 22 {
		t.Errorf("快照列端口应优先，实际 %d", *info.SSHPort)
	}
}

// TestReadConnectionProjectsSecretToBoolean 密文只换算成布尔。
//
// 经由真实的 `ReadConnection`（sqlmock 喂一行快照）而不是复刻算法：
// 复刻会测到测试自己的实现，而不是生产路径。
func TestReadConnectionProjectsSecretToBoolean(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	bridge, _ := mustRuntimeBridge(t, db)

	//nolint:gosec // G101 误报：这是测试用的假密文样本，不是真实凭据
	secret := "cw1:AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gISIjJCUmJygpKiss"
	connectionJSON := []byte(`{"public_ip":"203.0.113.7","username":"root","password":"must-not-leak"}`)
	mock.ExpectQuery(`SELECT .+ FROM provisioning_service_connection_snapshots`).
		WithArgs(uint64(1), connectionTypeDefault).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "service_id", "service_upstream_binding_id", "plugin_id",
			"provider_key", "connection_type", "hostname", "ip_address", "port",
			"connection_json", "secret_encrypted", "has_secret_json",
			"checked_at", "created_at", "updated_at",
		}).AddRow(
			uint64(10), uint64(1), nil, nil,
			"mcloud", connectionTypeDefault, "web-01", "203.0.113.7", int32(22),
			connectionJSON, secret, []byte(`{"password":true}`),
			nil, nil, nil,
		))

	info, err := bridge.ReadConnection(context.Background(), 1)
	if err != nil {
		t.Fatalf("读取连接失败: %v", err)
	}
	if info == nil {
		t.Fatal("有快照时不应返回 nil")
	}
	if !info.HasPassword {
		t.Error("密文非空时 has_password 应为 true")
	}
	if info.Username == nil || *info.Username != "root" {
		t.Errorf("username 应从 connection_json 读出，实际 %v", info.Username)
	}
	if info.SSHPort == nil || *info.SSHPort != 22 {
		t.Errorf("端口应取自快照列，实际 %v", info.SSHPort)
	}

	// 断言密文与明文口令都**没有**出现在返回值的任何可读字段里。
	rendered := renderConnectionInfo(info)
	for _, forbidden := range []string{secret, "must-not-leak", "cw1"} {
		if strings.Contains(rendered, forbidden) {
			t.Errorf("连接信息不得泄露 %q：%s", forbidden, rendered)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// TestReadConnectionNoSnapshotReadsNil 无快照返回 (nil, nil)。
func TestReadConnectionNoSnapshotReadsNil(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	bridge, _ := mustRuntimeBridge(t, db)
	mock.ExpectQuery(`FROM provisioning_service_connection_snapshots`).
		WithArgs(uint64(1), connectionTypeDefault).
		WillReturnError(sql.ErrNoRows)

	info, err := bridge.ReadConnection(context.Background(), 1)
	if err != nil {
		t.Fatalf("无快照不应报错: %v", err)
	}
	if info != nil {
		t.Errorf("无快照应返回 nil，实际 %+v", info)
	}
}

// ── 商品快照 ───────────────────────────────────────────────────────────

// TestBuildRenewalProductSnapshot 快照含定价且金额是整数分。
func TestBuildRenewalProductSnapshot(t *testing.T) {
	row := &dbgen.GetProductByIDRow{
		ID: 3, Name: "云服务器", ProductType: "cloud_server", ConsoleTemplate: "compute",
	}
	pricing := map[string]int64{"monthly": 9900, "annually": 99000}
	buf, err := buildRenewalProductSnapshot(row, pricing)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(buf, &decoded); err != nil {
		t.Fatalf("快照不是合法 JSON: %v", err)
	}
	if decoded["purpose"] != "renewal" {
		t.Errorf("purpose 应为 renewal，实际 %v", decoded["purpose"])
	}
	prices, ok := decoded["pricing_cents"].(map[string]any)
	if !ok {
		t.Fatalf("pricing_cents 缺失或类型错误: %v", decoded["pricing_cents"])
	}
	if prices["monthly"] != float64(9900) {
		t.Errorf("monthly 定价错误: %v", prices["monthly"])
	}
	if _, exists := decoded["unit_price_cents"]; exists {
		t.Error("续费快照不应含 unit_price_cents（那是新购快照的字段）")
	}
}

// ── 定价读取 ───────────────────────────────────────────────────────────

// TestServicesPricingRepoReadPricing 读全部周期单价 + 快照。
func TestServicesPricingRepoReadPricing(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	repo := mustPricingRepo(t, db)
	cols := []string{
		"id", "name", "product_group_id", "service_type_code", "product_type",
		"console_template", "purchase_template_key", "active_release_id",
		"custom_display_name", "remark", "pricing", "setup_fee_cents",
		"config_options", "purchase_requires", "stock", "status", "sort_order",
		"auto_setup", "created_at", "updated_at",
	}
	mock.ExpectQuery(`FROM catalog_products\s+WHERE id = \? AND deleted_at IS NULL`).
		WithArgs(uint64(3)).
		WillReturnRows(sqlmock.NewRows(cols).AddRow(
			uint64(3), "云服务器", nil, nil, "cloud_server",
			"compute", nil, nil,
			nil, nil, []byte(`{"monthly":9900,"annually":99000}`), int64(0),
			nil, nil, int32(-1), int8(1), int32(0),
			int8(1), nil, nil,
		))

	got, err := repo.ReadPricing(context.Background(), 3)
	if err != nil {
		t.Fatalf("读取定价失败: %v", err)
	}
	if got == nil {
		t.Fatal("应返回定价")
	}
	if got.PricingCents["monthly"] != 9900 || got.PricingCents["annually"] != 99000 {
		t.Errorf("定价错误: %+v", got.PricingCents)
	}
	if len(got.Snapshot) == 0 {
		t.Error("快照必须非空（下单要冻结它）")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// TestServicesPricingRepoNotFound 商品不存在返回 (nil, nil)。
func TestServicesPricingRepoNotFound(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	repo := mustPricingRepo(t, db)
	mock.ExpectQuery(`FROM catalog_products`).WithArgs(uint64(404)).WillReturnError(sql.ErrNoRows)

	got, err := repo.ReadPricing(context.Background(), 404)
	if err != nil {
		t.Fatalf("不存在不应报错: %v", err)
	}
	if got != nil {
		t.Errorf("应返回 nil，实际 %+v", got)
	}
}

// ── 单号 ───────────────────────────────────────────────────────────────

// TestBuildRenewNoFormat 单号格式与前缀。
func TestBuildRenewNoFormat(t *testing.T) {
	at := time.Date(2026, 11, 21, 12, 34, 56, 0, time.UTC)
	no := buildRenewNo("OD", at, 7)
	if !strings.HasPrefix(no, "OD20261121123456") {
		t.Errorf("前缀/时间错误: %q", no)
	}
	if len(no) != 2+14+8 {
		t.Errorf("长度应为 24，实际 %d: %q", len(no), no)
	}
}

// ── sqlmock：写方法 ────────────────────────────────────────────────────

// TestServicesRepoUpdateBasicSQL 断言 SQL 文本与参数顺序。
func TestServicesRepoUpdateBasicSQL(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	repo := mustServicesRepo(t, db)
	at := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	remark := "note"

	mock.ExpectExec(`UPDATE catalog_services\s+SET name\s+= \?,\s+remark\s+= \?,\s+updated_at = \?\s+WHERE id = \?`).
		WithArgs("newname", remark, at, uint64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.UpdateBasic(context.Background(), 1, "newname", &remark, at); err != nil {
		t.Fatalf("更新失败: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// TestServicesRepoUpdateAutoRenewSQL 布尔转 0/1 且参数顺序正确。
func TestServicesRepoUpdateAutoRenewSQL(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	repo := mustServicesRepo(t, db)
	at := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

	mock.ExpectExec(`UPDATE catalog_services\s+SET auto_renew = \?,\s+updated_at = \?\s+WHERE id = \?`).
		WithArgs(int8(1), at, uint64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.UpdateAutoRenew(context.Background(), 1, true, at); err != nil {
		t.Fatalf("更新失败: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// TestServicesRepoSetCustomHostnameSQL 断言 JSON_SET 与参数顺序。
func TestServicesRepoSetCustomHostnameSQL(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	repo := mustServicesRepo(t, db)
	at := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

	mock.ExpectExec(`JSON_SET`).
		WithArgs("web-01", "2026-11-21 12:00:00", int64(9), "admin:9", at, uint64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.SetCustomHostname(context.Background(), 1, "web-01", 9, "admin:9", at); err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// TestServicesRepoSetCustomHostnameRejectsEmpty 空主机名直接拒绝（不发 SQL）。
func TestServicesRepoSetCustomHostnameRejectsEmpty(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	repo := mustServicesRepo(t, db)
	if err := repo.SetCustomHostname(context.Background(), 1, "", 9, "a", time.Now()); err == nil {
		t.Fatal("空主机名应报错")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("不应发 SQL: %v", err)
	}
}

// TestServicesRepoClearCustomHostnameSQL 断言 JSON_REMOVE。
func TestServicesRepoClearCustomHostnameSQL(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	repo := mustServicesRepo(t, db)
	at := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

	mock.ExpectExec(`JSON_REMOVE`).
		WithArgs(at, uint64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.ClearCustomHostname(context.Background(), 1, at); err != nil {
		t.Fatalf("清空失败: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// TestServicesRepoGetNotFound 查不到返回哨兵错误（不是 nil, nil）。
func TestServicesRepoGetNotFound(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	repo := mustServicesRepo(t, db)
	mock.ExpectQuery(`SELECT .+ FROM catalog_services\s+WHERE id = \?`).
		WithArgs(uint64(404)).
		WillReturnError(sql.ErrNoRows)

	_, err = repo.Get(context.Background(), 404)
	if !errors.Is(err, services.ErrServiceNotFound) {
		t.Fatalf("应返回 ErrServiceNotFound，实际 %v", err)
	}
}

// TestServicesRepoGetManyEmptySkipsSQL 空输入不发 SQL。
func TestServicesRepoGetManyEmptySkipsSQL(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	repo := mustServicesRepo(t, db)
	got, err := repo.GetMany(context.Background(), nil)
	if err != nil {
		t.Fatalf("空输入不应报错: %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Errorf("应返回空切片，实际 %+v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("不应发 SQL: %v", err)
	}
}

// TestServicesRepoGetManyMapsRows IN 查询结果映射。
func TestServicesRepoGetManyMapsRows(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	repo := mustServicesRepo(t, db)
	cols := []string{
		"id", "user_id", "product_id", "order_id", "invoice_id", "name", "domain",
		"billing_cycle", "amount_cents", "locked_pricing", "renew_coupon_id",
		"renew_coupon_snapshot", "status", "provision_data", "expires_at",
		"auto_renew", "suspended_reason", "created_at", "updated_at", "remark",
		"operator", "trace_id", "provision_lease_token", "provision_lease_until",
		"provision_attempts",
	}
	rows := sqlmock.NewRows(cols).
		AddRow(uint64(1), uint64(7), uint64(3), nil, nil, "web", "web.example.com",
			"monthly", int64(9900), nil, nil,
			nil, int8(1), []byte(`{"custom_hostname":"web-01"}`), nil,
			int8(0), nil, nil, nil, nil,
			nil, nil, nil, nil,
			uint32(0))

	mock.ExpectQuery(`WHERE id IN \(\?\)`).
		WithArgs(uint64(1)).
		WillReturnRows(rows)

	got, err := repo.GetMany(context.Background(), []uint64{1})
	if err != nil {
		t.Fatalf("批量读失败: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("应返回 1 条，实际 %d", len(got))
	}
	if got[0].CustomHostname() != "web-01" {
		t.Errorf("provision_data 未映射: %+v", got[0])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// ── sqlmock：审计 ──────────────────────────────────────────────────────

// TestServicesAuditRepoWritesActivityLog 审计写入 platform_activity_logs。
func TestServicesAuditRepoWritesActivityLog(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	repo := mustAuditRepo(t, db)
	mock.ExpectExec(`INSERT INTO platform_activity_logs`).
		WithArgs(
			"admin", int64(9), "admin:9", "services",
			"service.custom_hostname.batch_update",
			sqlmock.AnyArg(), // description
			"catalog_service", int64(2),
			sqlmock.AnyArg(), // context JSON
			sqlmock.AnyArg(), // created_at
		).
		WillReturnResult(sqlmock.NewResult(1, 1))

	if err := repo.RecordBatchHostnameChange(context.Background(), 9, "admin:9", 2, 0, []uint64{2, 3}); err != nil {
		t.Fatalf("写审计失败: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// TestServicesAuditRepoSkipsWhenNoChanges 无变更不发 SQL。
func TestServicesAuditRepoSkipsWhenNoChanges(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	repo := mustAuditRepo(t, db)
	if err := repo.RecordBatchHostnameChange(context.Background(), 9, "admin:9", 1, 0, nil); err != nil {
		t.Fatalf("无变更不应报错: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("不应发 SQL: %v", err)
	}
}

// ── 首单 / 券 ──────────────────────────────────────────────────────────

// TestServicesFirstOrderChecker 已付订单数为 0 时是首单。
func TestServicesFirstOrderChecker(t *testing.T) {
	c := &stubPaidCounter{n: 0}
	checker, err := NewServicesFirstOrderChecker(c)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	first, err := checker.IsFirstOrder(context.Background(), 7)
	if err != nil {
		t.Fatalf("判定失败: %v", err)
	}
	if !first {
		t.Error("无已付订单应为首单")
	}

	c.n = 1
	first, err = checker.IsFirstOrder(context.Background(), 7)
	if err != nil {
		t.Fatalf("判定失败: %v", err)
	}
	if first {
		t.Error("有已付订单不应为首单")
	}
}

// stubPaidCounter 是首单查询替身。
type stubPaidCounter struct {
	n   int64
	err error
}

func (s *stubPaidCounter) CountPaidOrdersByUser(context.Context, uint64) (int64, error) {
	if s.err != nil {
		return 0, s.err
	}
	return s.n, nil
}

// TestServicesFirstOrderCheckerFailure 查询失败上抛。
func TestServicesFirstOrderCheckerFailure(t *testing.T) {
	checker, err := NewServicesFirstOrderChecker(&stubPaidCounter{err: errors.New("db down")})
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	if _, err := checker.IsFirstOrder(context.Background(), 7); err == nil {
		t.Fatal("应上抛查询错误")
	}
}

// TestServicesCouponBridgeDiscountClamps 委托 billing 的唯一实现（含最低应收 1 分）。
func TestServicesCouponBridgeDiscountClamps(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	bridge := mustCouponBridge(t, db)
	// fixed 券试图减 20000 分，但金额只有 9900 → billing 压到 9899（留 1 分）
	got, err := bridge.Discount(&services.Coupon{
		ID: 1, DiscountType: "fixed", DiscountValueCents: 20000,
	}, 9900, true)
	if err != nil {
		t.Fatalf("计算失败: %v", err)
	}
	if got != 9899 {
		t.Errorf("应压到 9899（留 1 分），实际 %d", got)
	}
}

// TestServicesCouponBridgeDiscountRejectsNil 券为 nil 时拒绝。
func TestServicesCouponBridgeDiscountRejectsNil(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	bridge := mustCouponBridge(t, db)
	if _, err := bridge.Discount(nil, 100, true); err == nil {
		t.Fatal("nil 券应报错")
	}
}

// ── 下单适配器 ─────────────────────────────────────────────────────────

// TestValidatePlaceInput 金额恒等式与必填校验。
func TestValidatePlaceInput(t *testing.T) {
	ok := &services.PlaceOrderInput{
		UserID: 7, ServiceID: 1, ProductID: 3, Type: "renew",
		AmountCents: 9900, MemberDiscountCents: 1000, DiscountCents: 500,
		ProductSnapshot: []byte(`{}`),
	}
	if err := validatePlaceInput(ok); err != nil {
		t.Fatalf("合法入参应通过: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*services.PlaceOrderInput)
	}{
		{"userID 为 0", func(in *services.PlaceOrderInput) { in.UserID = 0 }},
		{"serviceID 为 0", func(in *services.PlaceOrderInput) { in.ServiceID = 0 }},
		{"金额为 0", func(in *services.PlaceOrderInput) { in.AmountCents = 0 }},
		{"减免为负", func(in *services.PlaceOrderInput) { in.DiscountCents = -1 }},
		{"应付为 0", func(in *services.PlaceOrderInput) {
			in.AmountCents = 1000
			in.MemberDiscountCents = 600
			in.DiscountCents = 400
		}},
		{"类型不是 renew", func(in *services.PlaceOrderInput) { in.Type = "new" }},
	}
	for _, c := range cases {
		in := *ok
		c.mutate(&in)
		if err := validatePlaceInput(&in); err == nil {
			t.Errorf("%s：应报错", c.name)
		}
	}
}

// TestServicesUint64ToInt64Overflow 超 int64 上限必须报错（不能截断）。
func TestServicesUint64ToInt64Overflow(t *testing.T) {
	if _, err := servicesUint64ToInt64(1 << 63); err == nil {
		t.Fatal("超上限应报错")
	}
	got, err := servicesUint64ToInt64(42)
	if err != nil || got != 42 {
		t.Fatalf("正常值转换失败: (%d, %v)", got, err)
	}
}

// TestServicesCouponBridgeDiscountRejectsInapplicable 券不适用必须报错，不静默返回 0。
//
// 门槛未达标 / 首单券非首单 / 覆盖价高于原价时，CalculateDiscount 用 Reason 表达
// 「不适用」。桥接旧实现丢掉 Reason 返回 (0,nil)，导致 services 路径按原价下单、
// 用户以为用了券（SVC-MONEY-01）。此处断言返回错误。
func TestServicesCouponBridgeDiscountRejectsInapplicable(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	bridge := mustCouponBridge(t, db)

	// 满 10000 减 500 的券，订单只有 9900 → 未达门槛。
	if _, derr := bridge.Discount(&services.Coupon{
		ID: 2, DiscountType: "fixed", DiscountValueCents: 500, MinAmountCents: 10000,
	}, 9900, true); derr == nil {
		t.Fatal("未达门槛的券必须报错（不能静默按原价下单）")
	}
	// 首单券用在非首单。
	if _, derr := bridge.Discount(&services.Coupon{
		ID: 3, DiscountType: "fixed", DiscountValueCents: 500, FirstOrderOnly: true,
	}, 10000, false); derr == nil {
		t.Fatal("首单券用于非首单必须报错")
	}
}
