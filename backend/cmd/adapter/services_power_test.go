package adapter

// services 域电源/改密桥接的 sqlmock 单测。
//
// 断言三件事（与 sqlmock_test.go 的口径一致）：
//
//  1. **参数顺序**：`ResolveTarget` 的第一个参数必须是 service_id；
//  2. **扫描目标**：上行 SELECT 的列顺序与 Scan 参数一一对应；
//  3. **错误翻译**：无行 → `services.ErrUpstreamNotConfigured`（503 语义），
//     而不是 `(nil, nil)` 或裸 `sql.ErrNoRows`——后者会被归一成 500，
//     让「配置缺失」看起来像我方 bug。

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/services"
)

// ── ResolveTarget ──────────────────────────────────────────────────────

// TestResolveTargetNoBindingIsNotConfigured 没有上游绑定 → ErrUpstreamNotConfigured。
func TestResolveTargetNoBindingIsNotConfigured(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewServicesUpstreamTargetRepo(db)
	if err != nil {
		t.Fatalf("构造: %v", err)
	}

	mock.ExpectQuery("FROM catalog_service_upstream_bindings").
		WithArgs(uint64(42)).
		WillReturnError(sql.ErrNoRows)

	_, err = repo.ResolveTarget(context.Background(), 42)
	if !errors.Is(err, services.ErrUpstreamNotConfigured) {
		t.Fatalf("应为 ErrUpstreamNotConfigured，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestResolveTargetEmptyHostIDIsNotConfigured upstream_service_id 为空 → 未配置。
func TestResolveTargetEmptyHostIDIsNotConfigured(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewServicesUpstreamTargetRepo(db)

	mock.ExpectQuery("FROM catalog_service_upstream_bindings").
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{
			"supplier_plugin_binding_id", "plugin_id", "provider_key", "upstream_service_id",
		}).AddRow(nil, 11, "zjmf", "   "))

	_, err := repo.ResolveTarget(context.Background(), 42)
	if !errors.Is(err, services.ErrUpstreamNotConfigured) {
		t.Fatalf("应为 ErrUpstreamNotConfigured，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestResolveTargetUsesExactBinding 有 supplier_plugin_binding_id 时用它的 base_url。
func TestResolveTargetUsesExactBinding(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewServicesUpstreamTargetRepo(db)

	mock.ExpectQuery("FROM catalog_service_upstream_bindings").
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{
			"supplier_plugin_binding_id", "plugin_id", "provider_key", "upstream_service_id",
		}).AddRow(77, 11, "zjmf", "9001"))

	// GetBindingByID 的列清单（与 sqlc 生成的一致，不含 secret_json）。
	mock.ExpectQuery("FROM upstream_supplier_plugin_bindings").
		WithArgs(uint64(77)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "supplier_id", "plugin_id", "provider_key", "environment", "status", "priority",
			"base_url", "account_name", "config_json", "has_secret_json",
			"last_checked_at", "last_check_status", "last_check_error",
			"created_by", "updated_by", "created_at", "updated_at",
		}).AddRow(77, 3, 11, "zjmf", "production", 1, 10,
			"https://up.example.com/", nil, nil, nil,
			nil, nil, nil, nil, nil, nil, nil))

	target, err := repo.ResolveTarget(context.Background(), 42)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if target.HostID != "9001" {
		t.Fatalf("HostID 不符: %s", target.HostID)
	}
	if target.Config == nil || target.Config.BaseURL != "https://up.example.com/" {
		t.Fatalf("BaseURL 不符: %+v", target.Config)
	}
	if target.Config.ID != 11 || target.Config.Key != "zjmf" {
		t.Fatalf("插件配置不符: %+v", target.Config)
	}
	if target.BindingID == nil || *target.BindingID != 77 {
		t.Fatalf("BindingID 不符: %v", target.BindingID)
	}
	mustMet(t, mock)
}

// TestResolveTargetFallsBackToEnabledBinding 精确绑定已停用时回落到启用绑定。
func TestResolveTargetFallsBackToEnabledBinding(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewServicesUpstreamTargetRepo(db)

	mock.ExpectQuery("FROM catalog_service_upstream_bindings").
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{
			"supplier_plugin_binding_id", "plugin_id", "provider_key", "upstream_service_id",
		}).AddRow(77, 11, "zjmf", "9001"))

	// 精确绑定存在但已停用（status=0）。
	mock.ExpectQuery("FROM upstream_supplier_plugin_bindings").
		WithArgs(uint64(77)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "supplier_id", "plugin_id", "provider_key", "environment", "status", "priority",
			"base_url", "account_name", "config_json", "has_secret_json",
			"last_checked_at", "last_check_status", "last_check_error",
			"created_by", "updated_by", "created_at", "updated_at",
		}).AddRow(77, 3, 11, "zjmf", "production", 0, 10,
			"https://old.example.com", nil, nil, nil,
			nil, nil, nil, nil, nil, nil, nil))

	// 回落查询：按 plugin_id 找启用绑定。
	mock.ExpectQuery("WHERE plugin_id = ? AND status = 1").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "base_url", "provider_key"}).
			AddRow(88, "https://new.example.com", "zjmf"))

	target, err := repo.ResolveTarget(context.Background(), 42)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if target.Config.BaseURL != "https://new.example.com" {
		t.Fatalf("应回落到启用绑定的 base_url，实际 %s", target.Config.BaseURL)
	}
	if target.BindingID == nil || *target.BindingID != 88 {
		t.Fatalf("BindingID 应指向回落行 88，实际 %v", target.BindingID)
	}
	mustMet(t, mock)
}

// TestResolveTargetMissingBaseURLIsNotConfigured 找到绑定但 base_url 为空 → 未配置。
func TestResolveTargetMissingBaseURLIsNotConfigured(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewServicesUpstreamTargetRepo(db)

	mock.ExpectQuery("FROM catalog_service_upstream_bindings").
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{
			"supplier_plugin_binding_id", "plugin_id", "provider_key", "upstream_service_id",
		}).AddRow(nil, 11, "zjmf", "9001"))

	mock.ExpectQuery("WHERE plugin_id = ? AND status = 1").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "base_url", "provider_key"}).
			AddRow(88, nil, "zjmf"))

	_, err := repo.ResolveTarget(context.Background(), 42)
	if !errors.Is(err, services.ErrUpstreamNotConfigured) {
		t.Fatalf("应为 ErrUpstreamNotConfigured，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestResolveTargetQueryErrorIsWrapped 查询故障不得被翻译成「未配置」。
func TestResolveTargetQueryErrorIsWrapped(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewServicesUpstreamTargetRepo(db)

	mock.ExpectQuery("FROM catalog_service_upstream_bindings").
		WithArgs(uint64(42)).
		WillReturnError(errors.New("connection refused"))

	_, err := repo.ResolveTarget(context.Background(), 42)
	if err == nil {
		t.Fatalf("应返回错误")
	}
	if errors.Is(err, services.ErrUpstreamNotConfigured) {
		t.Fatalf("数据库故障不能被归一成「未配置」（那会误导运维去查配置）")
	}
	if !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("应保留底层原因: %v", err)
	}
	mustMet(t, mock)
}

// TestResolveTargetRejectsZeroID 0 是装配/入参错误，不查库。
func TestResolveTargetRejectsZeroID(t *testing.T) {
	db, _ := newMockDB(t)
	repo, _ := NewServicesUpstreamTargetRepo(db)
	if _, err := repo.ResolveTarget(context.Background(), 0); err == nil {
		t.Fatalf("serviceID=0 必须拒绝")
	}
}

// TestNewServicesUpstreamTargetRepoRejectsNilDB fail-closed。
func TestNewServicesUpstreamTargetRepoRejectsNilDB(t *testing.T) {
	if _, err := NewServicesUpstreamTargetRepo(nil); err == nil {
		t.Fatalf("nil DB 必须拒绝")
	}
}

// ── OperationRecorder ──────────────────────────────────────────────────

// TestRecorderStartInsertsRecordedRow 证据链插入的列与参数顺序。
func TestRecorderStartInsertsRecordedRow(t *testing.T) {
	db, mock := newMockDB(t)
	rec, err := NewServicesOperationRecorder(db)
	if err != nil {
		t.Fatalf("构造: %v", err)
	}

	at := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	bindingID := uint64(77)

	// 参数顺序与 sqlc InsertAttempt 一致（11 个占位符）。
	mock.ExpectExec("INSERT INTO provisioning_service_provision_attempts").
		WithArgs(
			sqlmock.AnyArg(), // service_id
			sqlmock.AnyArg(), // service_upstream_binding_id
			sqlmock.AnyArg(), // plugin_id
			"zjmf",           // provider_key
			"power.start",    // action
			"recorded",       // attempt_status
			nil,              // trace_id
			sqlmock.AnyArg(), // request_meta_json
			nil,              // response_meta_json
			nil,              // error_code
			nil,              // error_message
			at,               // attempted_at
		).
		WillReturnResult(sqlmock.NewResult(501, 1))

	id, err := rec.Start(context.Background(), &services.OperationRecord{
		ServiceID:   42,
		BindingID:   &bindingID,
		PluginID:    11,
		ProviderKey: "zjmf",
		Action:      "power.start",
		AttemptedAt: at,
		RequestMeta: []byte(`{"host_id":"9001","action":"start"}`),
	})
	if err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	if id != 501 {
		t.Fatalf("应返回 LastInsertId=501，实际 %d", id)
	}
	mustMet(t, mock)
}

// TestRecorderFinishUsesCAS 落定必须带 from_status 断言（防覆盖写）。
func TestRecorderFinishUsesCAS(t *testing.T) {
	db, mock := newMockDB(t)
	rec, _ := NewServicesOperationRecorder(db)

	at := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	code := "upstream_unavailable"

	mock.ExpectExec("UPDATE provisioning_service_provision_attempts").
		WithArgs("failed", nil, code, sqlmock.AnyArg(), at, uint64(501), "recorded").
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := rec.Finish(context.Background(), 501, "failed", &code, strPtr("上游失败"), at); err != nil {
		t.Fatalf("落定失败: %v", err)
	}
	mustMet(t, mock)
}

// TestRecorderFinishZeroRowsIsNotError 0 行（已被别人落定）不算错误。
func TestRecorderFinishZeroRowsIsNotError(t *testing.T) {
	db, mock := newMockDB(t)
	rec, _ := NewServicesOperationRecorder(db)
	at := time.Now().UTC()

	mock.ExpectExec("UPDATE provisioning_service_provision_attempts").
		WithArgs("success", nil, nil, nil, at, uint64(501), "recorded").
		WillReturnResult(sqlmock.NewResult(0, 0))

	if err := rec.Finish(context.Background(), 501, "success", nil, nil, at); err != nil {
		t.Fatalf("0 行不应视为错误: %v", err)
	}
	mustMet(t, mock)
}

// TestRecorderFinishRejectsZeroID 0 是编程错误。
func TestRecorderFinishRejectsZeroID(t *testing.T) {
	db, _ := newMockDB(t)
	rec, _ := NewServicesOperationRecorder(db)
	if err := rec.Finish(context.Background(), 0, "success", nil, nil, time.Now()); err == nil {
		t.Fatalf("id=0 必须拒绝")
	}
}

// TestNewServicesOperationRecorderRejectsNilDB fail-closed。
func TestNewServicesOperationRecorderRejectsNilDB(t *testing.T) {
	if _, err := NewServicesOperationRecorder(nil); err == nil {
		t.Fatalf("nil DB 必须拒绝")
	}
}

// strPtr 是字符串取址助手。
func strPtr(s string) *string { return &s }
