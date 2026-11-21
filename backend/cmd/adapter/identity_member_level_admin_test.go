package adapter

// 管理端会员等级适配器的 SQL 执行测试。
//
// 断言对象是**接缝**（适配器 ↔ database/sql），与 sqlmock_test.go 的裁决一致：
// SQL 文本片段 + 参数顺序 + 扫描目标三者对齐。等级这块最容易「静默出错」的地方：
//
//  1. **会员数统计漏掉软删条件**：把已删账号算进 member_count，运营会以为
//     「这个等级还有人」而不敢删，也看不出统计口径；
//  2. **折扣聚合把多组配置折成单值**：用 MIN/MAX 取一条会让列表显示 9000，
//     但实际有三个组各配了不同折扣——运营照着列表判断会算错价；
//  3. **名称查重的 exclude_id 语义写反**：`? = 0` 判错会让「新建」变成
//     「排除 ID 0」（等于不排除任何行，看似正确）或让「更新保留原名」永远 409；
//  4. **折扣 UPSERT 清空互斥列**：不写 `discount_amount_cents = NULL`，
//     一行从 type=2 改成 type=1 后会同时有比例与减免，违反 ck_mlgd_shape；
//  5. **默认组解析读错表**：读 `marketing_product_groups`（000037 的同义表）
//     而不是 `catalog_product_groups`，会和 catalog 域看到的组数不一致。
//
// 真实 MySQL 语义（CHECK 约束、UNIQUE 冲突行为）由实库用例覆盖；
// 本文件只钉死语句形状与参数。

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/identity"
)

// 固定时钟：断言「回读的 created_at 来自数据库行」而不是应用层时钟。
var levelAt = time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)

// listLevelsSQLFragment 是等级本体查询必须包含的片段。
const listLevelsSQLFragment = `SELECT id, name, status, remark, created_at, updated_at
FROM identity_member_levels
ORDER BY id`

// countMembersSQLFragment 是会员数聚合必须包含的片段（含软删条件）。
const countMembersSQLFragment = `SELECT member_level_id, COUNT(*)
FROM identity_users
WHERE deleted_at IS NULL AND member_level_id IS NOT NULL
GROUP BY member_level_id`

// discountsByLevelSQLFragment 是折扣聚合必须包含的片段（含单值归一条件）。
const discountsByLevelSQLFragment = `SELECT member_level_id,
       CASE WHEN COUNT(*) = 1 AND MAX(discount_type) = 1
            THEN MAX(discount_ratio_bp) ELSE NULL END
FROM identity_member_level_group_discounts
GROUP BY member_level_id`

// TestSQLListLevelsWithCounts 成功路径：三次查询、会员数与折扣按等级归集。
func TestSQLListLevelsWithCounts(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityMemberLevelAdminRepo(db)
	if err != nil {
		t.Fatal(err)
	}

	mock.ExpectQuery(listLevelsSQLFragment).WillReturnRows(
		sqlmock.NewRows([]string{"id", "name", "status", "remark", "created_at", "updated_at"}).
			AddRow(uint64(1), "黄金", int8(1), nil, levelAt, levelAt).
			AddRow(uint64(2), "白银", int8(0), "旧档位", levelAt, levelAt),
	)
	mock.ExpectQuery(countMembersSQLFragment).WillReturnRows(
		sqlmock.NewRows([]string{"member_level_id", "count"}).
			AddRow(uint64(1), int64(42)),
	)
	mock.ExpectQuery(discountsByLevelSQLFragment).WillReturnRows(
		sqlmock.NewRows([]string{"member_level_id", "ratio_bp"}).
			AddRow(uint64(1), int64(9000)).
			// 多组配置 → SQL 返回 NULL，适配器不得写进映射。
			AddRow(uint64(2), nil),
	)

	rows, err := repo.ListLevelsWithCounts(context.Background())
	if err != nil {
		t.Fatalf("ListLevelsWithCounts: %v", err)
	}
	mustMet(t, mock)
	if len(rows) != 2 {
		t.Fatalf("期望 2 行，实际 %d", len(rows))
	}
	if rows[0].ID != 1 || rows[0].MemberCount != 42 || rows[0].DiscountBP != 9000 {
		t.Errorf("首行不符：%+v", rows[0])
	}
	if rows[0].Remark != nil {
		t.Errorf("NULL remark 应转成 nil，实际 %v", rows[0].Remark)
	}
	// 第 2 行：无会员 → 0；折扣为 NULL（多组配置）→ 0。
	if rows[1].MemberCount != 0 {
		t.Errorf("无会员的等级 member_count 应为 0，实际 %d", rows[1].MemberCount)
	}
	if rows[1].DiscountBP != 0 {
		t.Errorf("折扣为 NULL（多组配置）时应为 0，实际 %d", rows[1].DiscountBP)
	}
	if rows[1].Remark == nil || *rows[1].Remark != "旧档位" {
		t.Errorf("非空 remark 应保留，实际 %v", rows[1].Remark)
	}
}

// TestSQLListLevelsEmpty 无等级时不得再查会员数与折扣（省两次往返）。
func TestSQLListLevelsEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityMemberLevelAdminRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(listLevelsSQLFragment).WillReturnRows(
		sqlmock.NewRows([]string{"id", "name", "status", "remark", "created_at", "updated_at"}),
	)
	rows, err := repo.ListLevelsWithCounts(context.Background())
	if err != nil {
		t.Fatalf("ListLevelsWithCounts: %v", err)
	}
	mustMet(t, mock)
	if rows == nil {
		t.Error("空结果应返回非 nil 空切片（否则 JSON 序列化成 null）")
	}
	if len(rows) != 0 {
		t.Errorf("期望 0 行，实际 %d", len(rows))
	}
}

// TestSQLListLevelsRejectsOutOfRangeRatio 越界的折扣比例必须报错而不是回绕。
func TestSQLListLevelsRejectsOutOfRangeRatio(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityMemberLevelAdminRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(listLevelsSQLFragment).WillReturnRows(
		sqlmock.NewRows([]string{"id", "name", "status", "remark", "created_at", "updated_at"}).
			AddRow(uint64(1), "黄金", int8(1), nil, levelAt, levelAt),
	)
	mock.ExpectQuery(countMembersSQLFragment).WillReturnRows(
		sqlmock.NewRows([]string{"member_level_id", "count"}),
	)
	mock.ExpectQuery(discountsByLevelSQLFragment).WillReturnRows(
		sqlmock.NewRows([]string{"member_level_id", "ratio_bp"}).
			AddRow(uint64(1), int64(99999)),
	)
	if _, err := repo.ListLevelsWithCounts(context.Background()); err == nil {
		t.Fatal("越界的折扣比例应报错")
	}
}

// TestSQLListLevelsDBError 任一次查询故障都必须冒泡。
func TestSQLListLevelsDBError(t *testing.T) {
	cases := []struct {
		name string
		set  func(sqlmock.Sqlmock)
	}{
		{"本体查询失败", func(m sqlmock.Sqlmock) {
			m.ExpectQuery(listLevelsSQLFragment).WillReturnError(errors.New("boom"))
		}},
		{"会员数查询失败", func(m sqlmock.Sqlmock) {
			m.ExpectQuery(listLevelsSQLFragment).WillReturnRows(
				sqlmock.NewRows([]string{"id", "name", "status", "remark", "created_at", "updated_at"}).
					AddRow(uint64(1), "黄金", int8(1), nil, levelAt, levelAt))
			m.ExpectQuery(countMembersSQLFragment).WillReturnError(errors.New("boom"))
		}},
		{"折扣查询失败", func(m sqlmock.Sqlmock) {
			m.ExpectQuery(listLevelsSQLFragment).WillReturnRows(
				sqlmock.NewRows([]string{"id", "name", "status", "remark", "created_at", "updated_at"}).
					AddRow(uint64(1), "黄金", int8(1), nil, levelAt, levelAt))
			m.ExpectQuery(countMembersSQLFragment).WillReturnRows(
				sqlmock.NewRows([]string{"member_level_id", "count"}))
			m.ExpectQuery(discountsByLevelSQLFragment).WillReturnError(errors.New("boom"))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := newMockDB(t)
			repo, err := NewIdentityMemberLevelAdminRepo(db)
			if err != nil {
				t.Fatal(err)
			}
			tc.set(mock)
			if _, err := repo.ListLevelsWithCounts(context.Background()); err == nil {
				t.Fatal("DB 故障应冒泡")
			}
		})
	}
}

// TestSQLCountByName 查重：exclude_id 的两个占位符都必须收到同一个值。
func TestSQLCountByName(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityMemberLevelAdminRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(`SELECT COUNT(*) FROM identity_member_levels WHERE name = ?`).
		WithArgs("黄金", int64(0), int64(0)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	n, err := repo.CountByName(context.Background(), "黄金", 0)
	if err != nil {
		t.Fatalf("CountByName: %v", err)
	}
	mustMet(t, mock)
	if n != 0 {
		t.Errorf("期望 0，实际 %d", n)
	}

	// 更新语义：exclude_id 非 0 时两个占位符同样收到它。
	mock.ExpectQuery(`SELECT COUNT(*) FROM identity_member_levels WHERE name = ?`).
		WithArgs("黄金", int64(7), int64(7)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
	n, err = repo.CountByName(context.Background(), "黄金", 7)
	if err != nil {
		t.Fatalf("CountByName(exclude): %v", err)
	}
	mustMet(t, mock)
	if n != 1 {
		t.Errorf("期望 1，实际 %d", n)
	}
}

// TestSQLCountByNameDBError 查询故障必须冒泡。
func TestSQLCountByNameDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityMemberLevelAdminRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(`SELECT COUNT(*) FROM identity_member_levels`).
		WillReturnError(errors.New("boom"))
	if _, err := repo.CountByName(context.Background(), "黄金", 0); err == nil {
		t.Fatal("DB 故障应冒泡")
	}
}

// TestSQLCreateLevel 新建：INSERT 参数顺序 + 回读。
func TestSQLCreateLevel(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityMemberLevelAdminRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	remark := "运营备注"
	mock.ExpectExec(`INSERT INTO identity_member_levels (name, status, remark) VALUES (?, ?, ?)`).
		WithArgs("黄金", int8(identity.MemberLevelEnabled), sql.NullString{String: "运营备注", Valid: true}).
		WillReturnResult(sqlmock.NewResult(9, 1))
	mock.ExpectQuery(`SELECT id, name, status, remark, created_at, updated_at FROM identity_member_levels WHERE id = ?`).
		WithArgs(int64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "status", "remark", "created_at", "updated_at"}).
			AddRow(uint64(9), "黄金", int8(1), "运营备注", levelAt, levelAt))

	level, err := repo.CreateLevel(context.Background(), identity.MemberLevelCreateInput{
		Name: "黄金", Status: identity.MemberLevelEnabled, Remark: &remark,
	})
	if err != nil {
		t.Fatalf("CreateLevel: %v", err)
	}
	mustMet(t, mock)
	if level.ID != 9 || level.Name != "黄金" {
		t.Errorf("回读行不符：%+v", level)
	}
	if !level.CreatedAt.Equal(levelAt) {
		t.Errorf("created_at 应来自数据库，实际 %v", level.CreatedAt)
	}
}

// TestSQLCreateLevelNilRemark nil remark 必须写成 SQL NULL，不是空串。
func TestSQLCreateLevelNilRemark(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityMemberLevelAdminRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec(`INSERT INTO identity_member_levels`).
		WithArgs("白银", int8(identity.MemberLevelDisabled), sql.NullString{}).
		WillReturnResult(sqlmock.NewResult(10, 1))
	mock.ExpectQuery(`FROM identity_member_levels WHERE id = ?`).
		WithArgs(int64(10)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "status", "remark", "created_at", "updated_at"}).
			AddRow(uint64(10), "白银", int8(0), nil, levelAt, levelAt))

	if _, err := repo.CreateLevel(context.Background(), identity.MemberLevelCreateInput{
		Name: "白银", Status: identity.MemberLevelDisabled,
	}); err != nil {
		t.Fatalf("CreateLevel: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLCreateLevelDuplicateIsSentinel 唯一键冲突必须翻译成域哨兵（不是 500）。
func TestSQLCreateLevelDuplicateIsSentinel(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityMemberLevelAdminRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec(`INSERT INTO identity_member_levels`).
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry"})
	_, err = repo.CreateLevel(context.Background(), identity.MemberLevelCreateInput{
		Name: "黄金", Status: identity.MemberLevelEnabled,
	})
	if err == nil {
		t.Fatal("重复键应报错")
	}
	if !errors.Is(err, identity.ErrMemberLevelNameConflict) {
		t.Errorf("应翻译成 ErrMemberLevelNameConflict，实际 %v", err)
	}
}

// TestSQLCreateLevelBadLastInsertID 非法主键必须报错（不能回绕成假 ID）。
func TestSQLCreateLevelBadLastInsertID(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityMemberLevelAdminRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec(`INSERT INTO identity_member_levels`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := repo.CreateLevel(context.Background(), identity.MemberLevelCreateInput{
		Name: "黄金", Status: identity.MemberLevelEnabled,
	}); err == nil {
		t.Fatal("主键为 0 应报错")
	}
}

// upsertDiscountSQLFragment 是折扣 UPSERT 必须包含的片段。
//
// 三个要点：写 type=1、把互斥列清成 NULL、冲突时更新比例。
const upsertDiscountSQLFragment = `INSERT INTO identity_member_level_group_discounts
  (member_level_id, marketing_product_group_id, discount_type, discount_ratio_bp, discount_amount_cents)
VALUES (?, ?, 1, ?, NULL)
ON DUPLICATE KEY UPDATE`

// TestSQLUpsertDefaultDiscount 参数顺序：等级、组、比例。
func TestSQLUpsertDefaultDiscount(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityMemberLevelAdminRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec(upsertDiscountSQLFragment).
		WithArgs(uint64(9), uint64(3), int64(9000)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	if err := repo.UpsertDefaultDiscount(context.Background(), 9, 3, 9000); err != nil {
		t.Fatalf("UpsertDefaultDiscount: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLUpsertDefaultDiscountRejectsBadInput 入口校验：0 ID / 负比例。
func TestSQLUpsertDefaultDiscountRejectsBadInput(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityMemberLevelAdminRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.UpsertDefaultDiscount(context.Background(), 0, 3, 9000); err == nil {
		t.Error("等级 ID 0 应被拒绝")
	}
	if err := repo.UpsertDefaultDiscount(context.Background(), 9, 0, 9000); err == nil {
		t.Error("营销组 ID 0 应被拒绝")
	}
	if err := repo.UpsertDefaultDiscount(context.Background(), 9, 3, -1); err == nil {
		t.Error("负比例应被拒绝")
	}
	mustMet(t, mock)
}

// TestSQLUpsertDefaultDiscountError 写库故障必须冒泡。
func TestSQLUpsertDefaultDiscountError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityMemberLevelAdminRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec(upsertDiscountSQLFragment).WillReturnError(errors.New("boom"))
	if err := repo.UpsertDefaultDiscount(context.Background(), 9, 3, 9000); err == nil {
		t.Fatal("写库故障应冒泡")
	}
}

// TestSQLDefaultMarketingGroupID 三种情形：无组 / 恰好一个 / 多个。
func TestSQLDefaultMarketingGroupID(t *testing.T) {
	t.Run("无营销组", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo, err := NewIdentityMemberLevelAdminRepo(db)
		if err != nil {
			t.Fatal(err)
		}
		mock.ExpectQuery(`SELECT id FROM catalog_product_groups ORDER BY id LIMIT 2`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}))
		id, err := repo.DefaultMarketingGroupID(context.Background())
		if err != nil {
			t.Fatalf("DefaultMarketingGroupID: %v", err)
		}
		mustMet(t, mock)
		if id != 0 {
			t.Errorf("无组应返回 0，实际 %d", id)
		}
	})
	t.Run("恰好一个", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo, err := NewIdentityMemberLevelAdminRepo(db)
		if err != nil {
			t.Fatal(err)
		}
		mock.ExpectQuery(`SELECT id FROM catalog_product_groups ORDER BY id LIMIT 2`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(5)))
		id, err := repo.DefaultMarketingGroupID(context.Background())
		if err != nil {
			t.Fatalf("DefaultMarketingGroupID: %v", err)
		}
		mustMet(t, mock)
		if id != 5 {
			t.Errorf("应返回 5，实际 %d", id)
		}
	})
	t.Run("多个营销组", func(t *testing.T) {
		db, mock := newMockDB(t)
		repo, err := NewIdentityMemberLevelAdminRepo(db)
		if err != nil {
			t.Fatal(err)
		}
		mock.ExpectQuery(`SELECT id FROM catalog_product_groups ORDER BY id LIMIT 2`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(5)).AddRow(uint64(6)))
		_, err = repo.DefaultMarketingGroupID(context.Background())
		if !errors.Is(err, identity.ErrMemberLevelDefaultGroupUnresolved) {
			t.Errorf("多组应返回 ErrMemberLevelDefaultGroupUnresolved，实际 %v", err)
		}
		mustMet(t, mock)
	})
}

// TestSQLDefaultMarketingGroupIDError 查询故障必须冒泡。
func TestSQLDefaultMarketingGroupIDError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityMemberLevelAdminRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(`FROM catalog_product_groups`).WillReturnError(errors.New("boom"))
	if _, err := repo.DefaultMarketingGroupID(context.Background()); err == nil {
		t.Fatal("DB 故障应冒泡")
	}
}

// TestMemberLevelAdminRepoNilDB 未注入 DB 的适配器必须报装配错误。
func TestMemberLevelAdminRepoNilDB(t *testing.T) {
	if _, err := NewIdentityMemberLevelAdminRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造")
	}
	var repo *IdentityMemberLevelAdminRepo
	if _, err := repo.ListLevelsWithCounts(context.Background()); err == nil {
		t.Error("零值适配器应报错")
	}
}

// TestSqlFragmentsMatchImplementation 把关键片段与实现常量对齐。
//
// 单独立一条：上面每个用例用的是**手抄**片段（测试与实现各一份文本），
// 这条用实现里的常量做一次反向包含检查，防止「两边一起写错」。
func TestSqlFragmentsMatchImplementation(t *testing.T) {
	checks := []struct{ name, impl, frag string }{
		{"等级本体", identityListMemberLevelsWithMetaSQL, listLevelsSQLFragment},
		{"会员数聚合", identityCountMembersByLevelSQL, countMembersSQLFragment},
		{"折扣聚合", identityDiscountsByLevelSQL, discountsByLevelSQLFragment},
		{"折扣 UPSERT", identityUpsertLevelDiscountSQL, upsertDiscountSQLFragment},
	}
	for _, c := range checks {
		if !strings.Contains(normalizeSQL(c.impl), normalizeSQL(c.frag)) {
			t.Errorf("%s：实现 SQL 未包含测试片段\n实现: %s\n片段: %s",
				c.name, normalizeSQL(c.impl), normalizeSQL(c.frag))
		}
	}
}
