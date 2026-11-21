package adapter

// content 域「站点 + 管理端写」适配器的 sqlmock 单测（覆盖 site.go）。
//
// # 覆盖重点
//
//  1. **SQL 形状与参数顺序**：软删只有「updated_by, id」两个参数，且 WHERE 里
//     必须同时有 `id = ?` 与 `deleted_at IS NULL`——漏掉后者就是「重复删除
//     也能成功」，软删语义失效。
//  2. **0 行受影响的两条分支**：先重读主键，有行 → ErrArticleAlreadyDeleted
//     （409），无行 → ErrArticleNotFound（404）。两者对客户端含义不同。
//  3. **1062 按键名区分**：uk_type_name → ErrCategoryNameTaken，
//     uk_type_slug → ErrCategorySlugTaken（后者由 handler 换候选重试）。
//  4. **缺失表的降级**：读设置/分组在 1146 时返回哨兵或空集；写设置**不降级**。
//  5. **定价 JSON 的非法形状**：未知周期键 / 负价必须报错而不是静默跳过。
//
// 复用 sqlmock_test.go 的 newMockDB / mustMet / fragmentMatcher。

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/content"
)

// ── 构造 ────────────────────────────────────────────────────────────────

func TestContentSiteAdaptersRejectNilDB(t *testing.T) {
	if _, err := NewContentSiteRepo(nil); err == nil {
		t.Fatal("NewContentSiteRepo(nil) 必须拒绝")
	}
	if _, err := NewContentWriteRepo(nil); err == nil {
		t.Fatal("NewContentWriteRepo(nil) 必须拒绝")
	}
}

// ── 软删文章 ────────────────────────────────────────────────────────────

func TestDeleteArticleSuccess(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewContentWriteRepo(db)
	if err != nil {
		t.Fatalf("NewContentWriteRepo: %v", err)
	}

	mock.ExpectExec("UPDATE content_articles SET deleted_at = CURRENT_TIMESTAMP(3), updated_by = ?, updated_at = CURRENT_TIMESTAMP(3) WHERE id = ? AND deleted_at IS NULL").
		WithArgs(uint64(42), uint64(9)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if derr := repo.DeleteArticle(context.Background(), 9, 42); derr != nil {
		t.Fatalf("DeleteArticle: %v", derr)
	}
	mustMet(t, mock)
}

func TestDeleteArticleDoesNotTouchSlug(t *testing.T) {
	// 断言 SQL **不含** slug：与旧实现（改名释放唯一键）的有意差异。
	if strings.Contains(strings.ToLower(softDeleteArticleSQL), "slug") {
		t.Fatalf("软删不得改写 slug（旧实现的 deleting 钩子已废弃）：%s", softDeleteArticleSQL)
	}
}

func TestDeleteArticleAlreadyDeleted(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentWriteRepo(db)

	mock.ExpectExec("UPDATE content_articles SET deleted_at").
		WithArgs(uint64(42), uint64(9)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	// 0 行后重读：行还在 → 已被删。
	mock.ExpectQuery("SELECT id FROM content_articles WHERE id = ?").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(9)))

	err := repo.DeleteArticle(context.Background(), 9, 42)
	if !errors.Is(err, content.ErrArticleAlreadyDeleted) {
		t.Fatalf("应返回 ErrArticleAlreadyDeleted，实际 %v", err)
	}
	mustMet(t, mock)
}

func TestDeleteArticleNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentWriteRepo(db)

	mock.ExpectExec("UPDATE content_articles SET deleted_at").
		WithArgs(uint64(42), uint64(9)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT id FROM content_articles WHERE id = ?").
		WithArgs(uint64(9)).
		WillReturnError(sql.ErrNoRows)

	err := repo.DeleteArticle(context.Background(), 9, 42)
	if !errors.Is(err, content.ErrArticleNotFound) {
		t.Fatalf("应返回 ErrArticleNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

func TestDeleteArticleExecFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentWriteRepo(db)

	mock.ExpectExec("UPDATE content_articles SET deleted_at").
		WillReturnError(errors.New("boom"))

	err := repo.DeleteArticle(context.Background(), 9, 42)
	if err == nil || errors.Is(err, content.ErrArticleNotFound) || errors.Is(err, content.ErrArticleAlreadyDeleted) {
		t.Fatalf("驱动故障必须原样向上返回（不得伪装成 404/409），实际 %v", err)
	}
	mustMet(t, mock)
}

func TestDeleteArticleRejectsZeroActor(t *testing.T) {
	db, _ := newMockDB(t)
	repo, _ := NewContentWriteRepo(db)

	if err := repo.DeleteArticle(context.Background(), 9, 0); err == nil {
		t.Fatal("审计主体为 0 必须拒绝")
	}
}

// ── 新建分类 ────────────────────────────────────────────────────────────

func TestInsertCategorySuccess(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentWriteRepo(db)

	mock.ExpectExec("INSERT INTO content_categories (content_type, name, slug, description, status, sort_order, created_by, updated_by) VALUES").
		WithArgs("help", "支付问题", "payment-faq", nil, int8(1), int32(3), uint64(42), uint64(42)).
		WillReturnResult(sqlmock.NewResult(31, 1))
	mock.ExpectQuery("FROM content_categories WHERE id = ?").
		WithArgs(uint64(31)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "content_type", "name", "slug", "description", "status",
			"sort_order", "created_by", "updated_by", "created_at", "updated_at",
		}).AddRow(uint64(31), "help", "支付问题", "payment-faq", nil, int8(1), int32(3),
			sql.NullInt64{Int64: 42, Valid: true}, sql.NullInt64{Int64: 42, Valid: true},
			time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)))

	created, err := repo.InsertCategory(context.Background(), &content.CategoryInput{
		Type: content.TypeHelp, Name: "支付问题", Slug: "payment-faq",
		Status: content.CategoryEnabled, SortOrder: 3, ActorID: 42,
	})
	if err != nil {
		t.Fatalf("InsertCategory: %v", err)
	}
	if created.ID != 31 || created.Slug != "payment-faq" {
		t.Fatalf("回读结果不正确: %+v", created)
	}
	mustMet(t, mock)
}

func TestInsertCategoryNameDuplicate(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentWriteRepo(db)

	mock.ExpectExec("INSERT INTO content_categories").
		WillReturnError(&mysql.MySQLError{Number: 1062,
			Message: "Duplicate entry 'help-支付问题' for key 'content_categories.uk_type_name'"})

	_, err := repo.InsertCategory(context.Background(), &content.CategoryInput{
		Type: content.TypeHelp, Name: "支付问题", Slug: "payment",
		Status: content.CategoryEnabled, ActorID: 42,
	})
	if !errors.Is(err, content.ErrCategoryNameTaken) {
		t.Fatalf("uk_type_name 冲突应翻译成 ErrCategoryNameTaken，实际 %v", err)
	}
	if strings.Contains(err.Error(), "支付问题") {
		t.Fatal("错误文本不得包含冲突键值（分类名是未公开的运营文案）")
	}
	mustMet(t, mock)
}

func TestInsertCategorySlugDuplicate(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentWriteRepo(db)

	mock.ExpectExec("INSERT INTO content_categories").
		WillReturnError(&mysql.MySQLError{Number: 1062,
			Message: "Duplicate entry 'help-payment' for key 'content_categories.uk_type_slug'"})

	_, err := repo.InsertCategory(context.Background(), &content.CategoryInput{
		Type: content.TypeHelp, Name: "Payment", Slug: "payment",
		Status: content.CategoryEnabled, ActorID: 42,
	})
	if !errors.Is(err, content.ErrCategorySlugTaken) {
		t.Fatalf("uk_type_slug 冲突应翻译成 ErrCategorySlugTaken，实际 %v", err)
	}
	mustMet(t, mock)
}

func TestInsertCategoryOtherFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentWriteRepo(db)

	mock.ExpectExec("INSERT INTO content_categories").
		WillReturnError(errors.New("boom"))

	_, err := repo.InsertCategory(context.Background(), &content.CategoryInput{
		Type: content.TypeHelp, Name: "Payment", Slug: "payment",
		Status: content.CategoryEnabled, ActorID: 42,
	})
	if err == nil || errors.Is(err, content.ErrCategoryNameTaken) || errors.Is(err, content.ErrCategorySlugTaken) {
		t.Fatalf("非唯一键故障必须原样返回，实际 %v", err)
	}
	mustMet(t, mock)
}

// ── 设置分组 ────────────────────────────────────────────────────────────

func TestListGroupSuccess(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	updatedAt := time.Date(2026, 11, 21, 1, 2, 3, 0, time.UTC)
	mock.ExpectQuery("SELECT id, group_key, item_key, item_value, updated_at FROM platform_settings WHERE group_key = ? ORDER BY item_key ASC").
		WithArgs("basic").
		WillReturnRows(sqlmock.NewRows([]string{"id", "group_key", "item_key", "item_value", "updated_at"}).
			AddRow(uint64(1), "basic", "site_name", sql.NullString{String: "创欧云", Valid: true},
				sql.NullTime{Time: updatedAt, Valid: true}))

	values, err := repo.ListGroup(context.Background(), "basic")
	if err != nil {
		t.Fatalf("ListGroup: %v", err)
	}
	got, ok := values["site_name"]
	if !ok || got.Value != "创欧云" {
		t.Fatalf("读取结果不正确: %+v", values)
	}
	if got.UpdatedAt == nil || !got.UpdatedAt.Equal(updatedAt) {
		t.Fatalf("updated_at 未带回: %+v", got.UpdatedAt)
	}
	mustMet(t, mock)
}

func TestListGroupMissingTableDegrades(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	mock.ExpectQuery("FROM platform_settings").
		WillReturnError(&mysql.MySQLError{Number: 1146,
			Message: "Table 'caiwu.platform_settings' doesn't exist"})

	_, err := repo.ListGroup(context.Background(), "basic")
	if !errors.Is(err, content.ErrSiteSettingsUnavailable) {
		t.Fatalf("1146 应翻译成 ErrSiteSettingsUnavailable，实际 %v", err)
	}
	mustMet(t, mock)
}

func TestListGroupRejectsEmptyGroup(t *testing.T) {
	db, _ := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)
	if _, err := repo.ListGroup(context.Background(), "  "); err == nil {
		t.Fatal("空分组必须拒绝（读全表会让一次调用拉走所有密钥）")
	}
}

func TestUpsertGroupUsesTransaction(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO platform_settings (group_key, item_key, item_value) VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE item_value = VALUES(item_value)").
		WithArgs("home_hero", "hero", sql.NullString{String: `{"title":"t"}`, Valid: true}).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	if err := repo.UpsertGroup(context.Background(), "home_hero", map[string]string{
		"hero": `{"title":"t"}`,
	}); err != nil {
		t.Fatalf("UpsertGroup: %v", err)
	}
	mustMet(t, mock)
}

func TestUpsertGroupMissingTableIsError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO platform_settings").
		WillReturnError(&mysql.MySQLError{Number: 1146,
			Message: "Table 'caiwu.platform_settings' doesn't exist"})
	mock.ExpectRollback()

	err := repo.UpsertGroup(context.Background(), "home_hero", map[string]string{"hero": "{}"})
	if err == nil {
		t.Fatal("写路径不得降级为「假装成功」")
	}
	if errors.Is(err, content.ErrSiteSettingsUnavailable) {
		t.Fatal("写路径不得返回读路径的降级哨兵（上层会误以为可以忽略）")
	}
	mustMet(t, mock)
}

func TestUpsertGroupEmptyValuesIsNoop(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	if err := repo.UpsertGroup(context.Background(), "home_hero", map[string]string{}); err != nil {
		t.Fatalf("空集合应直接返回，实际 %v", err)
	}
	mustMet(t, mock)
}

// ── 站点商品投影 ────────────────────────────────────────────────────────

func TestGetSiteProductSuccess(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	mock.ExpectQuery("FROM catalog_products p LEFT JOIN catalog_product_types t ON t.code = p.product_type WHERE p.id = ? AND p.deleted_at IS NULL").
		WithArgs(uint64(5)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "product_group_id", "product_type", "pricing", "setup_fee_cents",
			"stock", "status", "billing_mode",
		}).AddRow(uint64(5), sql.NullInt64{Int64: 3, Valid: true}, "cloud_server",
			[]byte(`{"monthly":9900}`), int64(1000), int32(-1), int8(1), "recurring"))

	product, err := repo.GetSiteProduct(context.Background(), 5)
	if err != nil {
		t.Fatalf("GetSiteProduct: %v", err)
	}
	if product.ID != 5 || product.Status != "on_sale" || product.PricingCents["monthly"] != 9900 {
		t.Fatalf("投影不正确: %+v", product)
	}
	if product.GroupID == nil || *product.GroupID != 3 {
		t.Fatalf("分组 ID 未带回: %+v", product.GroupID)
	}
	mustMet(t, mock)
}

func TestGetSiteProductSoldOutDerivation(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	mock.ExpectQuery("FROM catalog_products p").
		WithArgs(uint64(5)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "product_group_id", "product_type", "pricing", "setup_fee_cents",
			"stock", "status", "billing_mode",
		}).AddRow(uint64(5), nil, "cloud_server", []byte(`{"monthly":9900}`),
			int64(0), int32(0), int8(1), "recurring"))

	product, err := repo.GetSiteProduct(context.Background(), 5)
	if err != nil {
		t.Fatalf("GetSiteProduct: %v", err)
	}
	if product.Status != "sold_out" {
		t.Fatalf("库存 0 应派生为 sold_out，实际 %q", product.Status)
	}
	mustMet(t, mock)
}

func TestGetSiteProductNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	mock.ExpectQuery("FROM catalog_products p").
		WithArgs(uint64(5)).
		WillReturnError(sql.ErrNoRows)

	_, err := repo.GetSiteProduct(context.Background(), 5)
	if !errors.Is(err, content.ErrSiteProductNotFound) {
		t.Fatalf("无行应返回 ErrSiteProductNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

func TestGetSiteProductBadPricingIsError(t *testing.T) {
	cases := map[string]string{
		"负价":   `{"monthly":-1}`,
		"非整数分": `{"monthly":99.5}`,
		"不是对象": `[1,2,3]`,
		"空周期键": `{"":100}`,
	}
	for name, pricing := range cases {
		db, mock := newMockDB(t)
		repo, _ := NewContentSiteRepo(db)
		mock.ExpectQuery("FROM catalog_products p").
			WithArgs(uint64(5)).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "product_group_id", "product_type", "pricing", "setup_fee_cents",
				"stock", "status", "billing_mode",
			}).AddRow(uint64(5), nil, "cloud_server", []byte(pricing), int64(0), int32(-1), int8(1), "recurring"))

		if _, err := repo.GetSiteProduct(context.Background(), 5); err == nil {
			t.Fatalf("%s：非法定价必须报错（不能静默跳过）", name)
		}
		mustMet(t, mock)
	}
}

func TestListVisibleRootGroupsSuccess(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	mock.ExpectQuery("SELECT id, name, slug, product_type FROM catalog_first_product_groups WHERE is_visible = 1 ORDER BY sort_order ASC, id ASC").
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "slug", "product_type"}).
			AddRow(uint64(7), "云服务器", sql.NullString{String: "cloud", Valid: true},
				sql.NullString{String: "cloud_server", Valid: true}))

	groups, err := repo.ListVisibleRootGroups(context.Background())
	if err != nil {
		t.Fatalf("ListVisibleRootGroups: %v", err)
	}
	if len(groups) != 1 || groups[0].ID != 7 || groups[0].Slug != "cloud" {
		t.Fatalf("结果不正确: %+v", groups)
	}
	mustMet(t, mock)
}

func TestListVisibleRootGroupsMissingTableDegrades(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	mock.ExpectQuery("FROM catalog_first_product_groups").
		WillReturnError(&mysql.MySQLError{Number: 1146, Message: "Table doesn't exist"})

	groups, err := repo.ListVisibleRootGroups(context.Background())
	if err != nil {
		t.Fatalf("缺表应降级为空列表，实际 %v", err)
	}
	if len(groups) != 0 {
		t.Fatalf("降级结果应为空切片，实际 %+v", groups)
	}
	mustMet(t, mock)
}

func TestGetActiveAttributeSchema(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	mock.ExpectQuery("SELECT schema_json FROM catalog_attribute_schemas WHERE product_type_code = ? AND is_active = 1 ORDER BY version DESC LIMIT 1").
		WithArgs("cloud_server").
		WillReturnRows(sqlmock.NewRows([]string{"schema_json"}).AddRow([]byte(`[{"key":"cpu"}]`)))

	raw, err := repo.GetActiveAttributeSchema(context.Background(), "cloud_server")
	if err != nil {
		t.Fatalf("GetActiveAttributeSchema: %v", err)
	}
	if !strings.Contains(string(raw), "cpu") {
		t.Fatalf("schema 原文未返回: %s", raw)
	}
	mustMet(t, mock)
}

func TestGetActiveAttributeSchemaNoRowsIsNil(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	mock.ExpectQuery("FROM catalog_attribute_schemas").
		WithArgs("cloud_server").
		WillReturnError(sql.ErrNoRows)

	raw, err := repo.GetActiveAttributeSchema(context.Background(), "cloud_server")
	if err != nil || raw != nil {
		t.Fatalf("无版本应返回 (nil, nil)，实际 (%s, %v)", raw, err)
	}
	mustMet(t, mock)
}

func TestGetActiveAttributeSchemaEmptyCode(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	raw, err := repo.GetActiveAttributeSchema(context.Background(), "  ")
	if err != nil || raw != nil {
		t.Fatalf("空类型码应直接返回 (nil, nil)，实际 (%s, %v)", raw, err)
	}
	mustMet(t, mock)
}

// ── 站点货架：短信资源包 ──────────────────────────────────────────────────

// TestSiteProductStatusRejectsInvalidStatus 非法 status 必须报错而不是返回空串。
//
// 迁移前它返回 ""，而 "" 既不是 on_sale 也不是 off_sale：`Sellable()` 判 false、
// 报价端点报 409「商品已下架」——「库里的 status 脏了」被伪装成「商品下架」，
// 运营查不到任何线索。这条用例钉住「必须显式失败」。
func TestSiteProductStatusRejectsInvalidStatus(t *testing.T) {
	if _, err := siteProductStatus(2, 10); err == nil {
		t.Fatal("status=2 必须报错（库约束 ck_products_status 只允许 0/1）")
	}
	if _, err := siteProductStatus(-1, 10); err == nil {
		t.Fatal("status=-1 必须报错")
	}
}

// TestSiteProductStatusDerivation 0/1 与库存的三态派生。
func TestSiteProductStatusDerivation(t *testing.T) {
	cases := []struct {
		name   string
		status int8
		stock  int32
		want   string
	}{
		{"下架 + 有货", 0, 10, "off_sale"},
		{"下架 + 库存 0", 0, 0, "off_sale"},
		{"上架不限库存", 1, -1, "on_sale"},
		{"上架有货", 1, 5, "on_sale"},
		{"上架售罄", 1, 0, "sold_out"},
	}
	for _, tc := range cases {
		got, err := siteProductStatus(tc.status, tc.stock)
		if err != nil {
			t.Fatalf("%s：不应报错，得到 %v", tc.name, err)
		}
		if got != tc.want {
			t.Fatalf("%s：期望 %q，实际 %q", tc.name, tc.want, got)
		}
	}
}

// TestGetSiteProductInvalidStatusIsError 脏 status 在适配器层就必须失败，
// 不能带着空状态继续走到 handler。
func TestGetSiteProductInvalidStatusIsError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	mock.ExpectQuery("FROM catalog_products p").
		WithArgs(uint64(5)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "product_group_id", "product_type", "pricing", "setup_fee_cents",
			"stock", "status", "billing_mode",
		}).AddRow(uint64(5), nil, "cloud_server", []byte(`{"monthly":9900}`),
			int64(0), int32(-1), int8(7), "recurring"))

	if _, err := repo.GetSiteProduct(context.Background(), 5); err == nil {
		t.Fatal("非法 status 必须报错（不得返回空状态）")
	}
	mustMet(t, mock)
}

// TestListOnSaleSuccess 钉住列集与参数（无参数）、以及条数/金额分别搬运。
func TestListOnSaleSuccess(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	mock.ExpectQuery("SELECT id, name, `count`, price_cents, valid_days, status FROM sms_package_skus WHERE status = 1 ORDER BY sort_order ASC, id ASC").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "name", "count", "price_cents", "valid_days", "status",
		}).
			AddRow(uint64(31), "1000 条包", uint32(1000), int64(9900), uint32(365), true).
			AddRow(uint64(32), "5000 条包", uint32(5000), int64(45000), uint32(365), true))

	skus, err := repo.ListOnSale(context.Background())
	if err != nil {
		t.Fatalf("ListOnSale: %v", err)
	}
	if len(skus) != 2 {
		t.Fatalf("应返回 2 个规格，实际 %d", len(skus))
	}
	first := skus[0]
	if first.ID != 31 || first.Name != "1000 条包" || first.Messages != 1000 ||
		first.PriceCents != 9900 || first.ValidityDays != 365 || !first.Enabled {
		t.Fatalf("投影不正确: %+v", first)
	}
	mustMet(t, mock)
}

// TestListOnSaleEmptyIsNonNilSlice 空货架必须是空切片：nil 会被编码成 null，
// 前端对 null 与 [] 的处理不同（null 常见于「接口出错」分支）。
func TestListOnSaleEmptyIsNonNilSlice(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	mock.ExpectQuery("FROM sms_package_skus").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "name", "count", "price_cents", "valid_days", "status",
		}))

	skus, err := repo.ListOnSale(context.Background())
	if err != nil {
		t.Fatalf("ListOnSale: %v", err)
	}
	if skus == nil {
		t.Fatal("空货架必须返回非 nil 空切片")
	}
	if len(skus) != 0 {
		t.Fatalf("应返回空切片，实际 %+v", skus)
	}
	mustMet(t, mock)
}

// TestListOnSaleMissingTableDegrades 表未迁移时降级为空货架（官网可渲染）。
func TestListOnSaleMissingTableDegrades(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	mock.ExpectQuery("FROM sms_package_skus").
		WillReturnError(&mysql.MySQLError{Number: 1146, Message: "Table doesn't exist"})

	skus, err := repo.ListOnSale(context.Background())
	if err != nil {
		t.Fatalf("缺表应降级为空货架，实际 %v", err)
	}
	if len(skus) != 0 {
		t.Fatalf("降级结果应为空切片，实际 %+v", skus)
	}
	mustMet(t, mock)
}

// TestListOnSaleOtherFailureIsError 非缺表的故障必须上抛（不能伪装成「没货」）。
func TestListOnSaleOtherFailureIsError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	mock.ExpectQuery("FROM sms_package_skus").
		WillReturnError(errors.New("db down"))

	if _, err := repo.ListOnSale(context.Background()); err == nil {
		t.Fatal("数据库故障必须报错，不能返回空货架")
	}
	mustMet(t, mock)
}

// TestListOnSaleScanFailureIsError 列类型漂移必须报错（越界或 NULL 不得静默归零）。
func TestListOnSaleScanFailureIsError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, _ := NewContentSiteRepo(db)

	mock.ExpectQuery("FROM sms_package_skus").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "name", "count", "price_cents", "valid_days", "status",
		}).AddRow("not-a-number", "包", uint32(1), int64(1), uint32(1), true))

	if _, err := repo.ListOnSale(context.Background()); err == nil {
		t.Fatal("扫描失败必须报错")
	}
	mustMet(t, mock)
}

// TestListOnSaleRejectsNilDB 零值适配器不得 panic，必须返回装配错误。
func TestListOnSaleRejectsNilDB(t *testing.T) {
	var repo *ContentSiteRepo
	if _, err := repo.ListOnSale(context.Background()); err == nil {
		t.Fatal("零值适配器必须报错")
	}
}
