package adapter

// catalog 属性 Schema 与体验模板适配器的 sqlmock 单测。
//
// # 覆盖重点
//
//  1. **激活顺序**：CreateVersion(activate=true) 必须「先 INSERT 后归零」，
//     且归零语句带 `AND id <> ?`——把新行自己归零会让「保存成功但版本没生效」；
//  2. **版本号取自单语句 MAX(version)+1**：先查后加会让并发创建撞 uk_type_version；
//  3. **1062 → 域哨兵**：并发版本冲突必须可重试（422），不是 500；
//  4. **模板 is_builtin 固定 0**：INSERT 的参数里没有该值，管理端造不出内置模板；
//  5. 零值适配器返回具名错误。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/catalog"
)

// newCatalogAttributeRepo 用 sqlmock 连接池构造属性 Schema 适配器。
func newCatalogAttributeRepo(t *testing.T, db *sql.DB) *CatalogAttributeRepo {
	t.Helper()
	r, err := NewCatalogAttributeRepo(db)
	if err != nil {
		t.Fatalf("NewCatalogAttributeRepo: %v", err)
	}
	return r
}

// newCatalogTemplateRepo 用 sqlmock 连接池构造模板适配器。
func newCatalogTemplateRepo(t *testing.T, db *sql.DB) *CatalogTemplateRepo {
	t.Helper()
	r, err := NewCatalogTemplateRepo(db)
	if err != nil {
		t.Fatalf("NewCatalogTemplateRepo: %v", err)
	}
	return r
}

// testRawJSONPtr 把 JSON 字面量包成 *json.RawMessage。
//
// 不复用 doc_test.go 的 rawPtr（同名会冲突）；本文件独立一份，语义更明确。
func testRawJSONPtr(s string) *json.RawMessage {
	v := json.RawMessage(s)
	return &v
}

// attributeSchemaRowColumns 返回 Schema 查询列集。
func attributeSchemaRowColumns() []string {
	return []string{
		"id", "product_type_code", "version", "schema_json", "checksum",
		"is_active", "created_at", "updated_at",
	}
}

// attributeSchemaRowValues 返回一行 Schema 值（schema_json 是合法字段数组）。
func attributeSchemaRowValues() []driverValue {
	return []driverValue{
		uint64(1), "cloud_server", uint32(2),
		[]byte(`[{"key":"region","type":"text","required":true}]`),
		"deadbeef", int8(1), testTime, testTime,
	}
}

// ── 构造器 ──

// TestCatalogAttributeRepoNilDB 构造器拒绝 nil DB。
func TestCatalogAttributeRepoNilDB(t *testing.T) {
	if _, err := NewCatalogAttributeRepo(nil); err == nil {
		t.Fatal("nil DB 应被拒")
	}
	if _, err := NewCatalogTemplateRepo(nil); err == nil {
		t.Fatal("nil DB 应被拒")
	}
}

// TestCatalogAttributeRepoZeroValue 零值适配器返回具名错误。
func TestCatalogAttributeRepoZeroValue(t *testing.T) {
	var r *CatalogAttributeRepo
	if err := r.ready(); !errors.Is(err, errCatalogAttributeNotReady) {
		t.Fatalf("应返回 errCatalogAttributeNotReady，实际 %v", err)
	}
	var tr *CatalogTemplateRepo
	if err := tr.ready(); !errors.Is(err, errCatalogTemplateNotReady) {
		t.Fatalf("应返回 errCatalogTemplateNotReady，实际 %v", err)
	}
}

// ── ListByType / GetActive ──

// TestCatalogAttributeListByType 列出版本（version DESC 由 SQL 保证）。
func TestCatalogAttributeListByType(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogAttributeRepo(t, db)

	mock.ExpectQuery("FROM catalog_attribute_schemas WHERE product_type_code = ?").
		WithArgs("cloud_server").
		WillReturnRows(sqlmock.NewRows(attributeSchemaRowColumns()).AddRow(attributeSchemaRowValues()...))

	got, err := repo.ListByType(context.Background(), "cloud_server")
	if err != nil {
		t.Fatalf("ListByType: %v", err)
	}
	if len(got) != 1 || got[0].Version != 2 || !got[0].IsActive {
		t.Fatalf("结果不正确: %+v", got)
	}
	if len(got[0].Fields) != 1 || got[0].Fields[0].Key != "region" {
		t.Fatalf("字段解码不正确: %+v", got[0].Fields)
	}
	mustMet(t, mock)
}

// TestCatalogAttributeListByTypeRejectsBadSchema 坏 schema_json 必须报错（不跳过该行）。
//
// 跳过会让管理端看不到坏版本，运营无从删改，而该类型的每次下单都失败。
func TestCatalogAttributeListByTypeRejectsBadSchema(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogAttributeRepo(t, db)

	vals := attributeSchemaRowValues()
	vals[3] = []byte(`{"not":"an array"}`)
	mock.ExpectQuery("FROM catalog_attribute_schemas").
		WithArgs("cloud_server").
		WillReturnRows(sqlmock.NewRows(attributeSchemaRowColumns()).AddRow(vals...))

	if _, err := repo.ListByType(context.Background(), "cloud_server"); err == nil {
		t.Fatal("坏 schema 应报错")
	}
	mustMet(t, mock)
}

// TestCatalogAttributeGetActiveNoRows 无生效版本 → 域哨兵（不是 nil, nil）。
func TestCatalogAttributeGetActiveNoRows(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogAttributeRepo(t, db)

	mock.ExpectQuery("FROM catalog_attribute_schemas").
		WithArgs("cloud_server").
		WillReturnRows(sqlmock.NewRows(attributeSchemaRowColumns()))

	_, err := repo.GetActive(context.Background(), "cloud_server")
	if !errors.Is(err, catalog.ErrAttributeSchemaNotFound) {
		t.Fatalf("应返回 ErrAttributeSchemaNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// ── CreateVersion ──

// TestCatalogAttributeCreateVersionActivates 激活路径：先 INSERT 后归零，且排除新行。
func TestCatalogAttributeCreateVersionActivates(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogAttributeRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT CAST(COALESCE(MAX(version), 0) AS SIGNED) AS max_version FROM catalog_attribute_schemas").
		WithArgs("cloud_server").
		WillReturnRows(sqlmock.NewRows([]string{"max_version"}).AddRow(int64(2)))
	mock.ExpectExec("INSERT INTO catalog_attribute_schemas").
		WithArgs("cloud_server", uint32(3), sqlmock.AnyArg(), sqlmock.AnyArg(), int8(1)).
		WillReturnResult(sqlmock.NewResult(7, 1))
	mock.ExpectExec("UPDATE catalog_attribute_schemas SET is_active = 0 WHERE product_type_code = ? AND is_active = 1 AND id <> ?").
		WithArgs("cloud_server", uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()
	mock.ExpectQuery("FROM catalog_attribute_schemas").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(attributeSchemaRowColumns()).AddRow(
			uint64(7), "cloud_server", uint32(3),
			[]byte(`[{"key":"region","type":"text"}]`), "abc", int8(1), testTime, testTime))

	got, err := repo.CreateVersion(context.Background(), "cloud_server",
		[]catalog.AttributeSchema{{Key: "region", Type: catalog.AttributeTypeText}}, true)
	if err != nil {
		t.Fatalf("CreateVersion: %v", err)
	}
	if got.Version != 3 || !got.IsActive {
		t.Fatalf("结果不正确: %+v", got)
	}
	mustMet(t, mock)
}

// TestCatalogAttributeCreateVersionInactive 不激活时不得发出归零语句。
func TestCatalogAttributeCreateVersionInactive(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogAttributeRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT CAST(COALESCE(MAX(version), 0) AS SIGNED) AS max_version").
		WithArgs("cloud_server").
		WillReturnRows(sqlmock.NewRows([]string{"max_version"}).AddRow(int64(0)))
	mock.ExpectExec("INSERT INTO catalog_attribute_schemas").
		WithArgs("cloud_server", uint32(1), sqlmock.AnyArg(), sqlmock.AnyArg(), int8(0)).
		WillReturnResult(sqlmock.NewResult(8, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("FROM catalog_attribute_schemas").
		WithArgs(uint64(8)).
		WillReturnRows(sqlmock.NewRows(attributeSchemaRowColumns()).AddRow(
			uint64(8), "cloud_server", uint32(1),
			[]byte(`[]`), "abc", int8(0), testTime, testTime))

	got, err := repo.CreateVersion(context.Background(), "cloud_server", []catalog.AttributeSchema{}, false)
	if err != nil {
		t.Fatalf("CreateVersion: %v", err)
	}
	if got.IsActive {
		t.Fatal("activate=false 时不应生效")
	}
	mustMet(t, mock) // 没有归零期望 → 若发出该语句会失败
}

// TestCatalogAttributeCreateVersionConflict 1062 → ErrAttributeSchemaConflict。
func TestCatalogAttributeCreateVersionConflict(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogAttributeRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT CAST(COALESCE(MAX(version), 0) AS SIGNED) AS max_version").
		WithArgs("cloud_server").
		WillReturnRows(sqlmock.NewRows([]string{"max_version"}).AddRow(int64(2)))
	mock.ExpectExec("INSERT INTO catalog_attribute_schemas").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "uk_type_version"})
	mock.ExpectRollback()

	_, err := repo.CreateVersion(context.Background(), "cloud_server", []catalog.AttributeSchema{}, true)
	if !errors.Is(err, catalog.ErrAttributeSchemaConflict) {
		t.Fatalf("1062 应翻译成 ErrAttributeSchemaConflict，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestCatalogAttributeProductTypeExists 存在性查询。
func TestCatalogAttributeProductTypeExists(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogAttributeRepo(t, db)

	mock.ExpectQuery("SELECT EXISTS(SELECT 1 FROM catalog_product_types WHERE code = ?)").
		WithArgs("cloud_server").
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))

	ok, err := repo.ProductTypeExists(context.Background(), "cloud_server")
	if err != nil || !ok {
		t.Fatalf("ProductTypeExists: %v %v", ok, err)
	}
	mustMet(t, mock)
}

// ── 模板 ──

// experienceTemplateRowColumns 返回模板查询列集。
func experienceTemplateRowColumns() []string {
	return []string{
		"id", "kind", "template_key", "name", "version", "schema_json",
		"component_whitelist_json", "checksum", "is_builtin", "is_enabled",
		"created_at", "updated_at",
	}
}

// TestCatalogTemplateListByKind 列表按 kind 过滤。
func TestCatalogTemplateListByKind(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogTemplateRepo(t, db)

	mock.ExpectQuery("FROM catalog_experience_templates WHERE kind = ?").
		WithArgs("console").
		WillReturnRows(sqlmock.NewRows(experienceTemplateRowColumns()).AddRow(
			uint64(1), "console", "compute", "计算型", uint32(1),
			[]byte(`{"screens":["main"]}`), []byte(`["card"]`), "abc",
			false, true, testTime, testTime))

	got, err := repo.ListByKind(context.Background(), catalog.TemplateKindConsole)
	if err != nil {
		t.Fatalf("ListByKind: %v", err)
	}
	if len(got) != 1 || got[0].TemplateKey != "compute" || !got[0].IsEnabled {
		t.Fatalf("结果不正确: %+v", got)
	}
	if got[0].Schema == nil || string(*got[0].Schema) != `{"screens":["main"]}` {
		t.Fatalf("schema 未正确解码: %+v", got[0].Schema)
	}
	mustMet(t, mock)
}

// TestCatalogTemplateInsertNeverBuiltin INSERT 参数里没有 is_builtin（固定 0）。
func TestCatalogTemplateInsertNeverBuiltin(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogTemplateRepo(t, db)

	mock.ExpectExec("INSERT INTO catalog_experience_templates").
		WithArgs("console", "compute", "计算型", uint32(1),
			sqlmock.AnyArg(), sqlmock.AnyArg(), "abc", uint8(1)).
		WillReturnResult(sqlmock.NewResult(11, 1))
	mock.ExpectQuery("FROM catalog_experience_templates WHERE id = ?").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows(experienceTemplateRowColumns()).AddRow(
			uint64(11), "console", "compute", "计算型", uint32(1),
			[]byte(`{}`), nil, "abc", false, true, testTime, testTime))

	got, err := repo.Insert(context.Background(), catalog.ExperienceTemplate{
		Kind:        catalog.TemplateKindConsole,
		TemplateKey: "compute",
		Name:        "计算型",
		Version:     1,
		Schema:      testRawJSONPtr(`{}`),
		Checksum:    "abc",
		IsEnabled:   true,
	})
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if got.IsBuiltin {
		t.Fatal("管理端注册的模板不得是 builtin")
	}
	mustMet(t, mock)
}

// TestCatalogTemplateInsertConflict 1062 → ErrExperienceTemplateExists。
func TestCatalogTemplateInsertConflict(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogTemplateRepo(t, db)

	mock.ExpectExec("INSERT INTO catalog_experience_templates").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "uk_kind_key"})

	_, err := repo.Insert(context.Background(), catalog.ExperienceTemplate{
		Kind: catalog.TemplateKindConsole, TemplateKey: "compute", Name: "计算型", Version: 1,
	})
	if !errors.Is(err, catalog.ErrExperienceTemplateExists) {
		t.Fatalf("1062 应翻译成 ErrExperienceTemplateExists，实际 %v", err)
	}
	mustMet(t, mock)
}
