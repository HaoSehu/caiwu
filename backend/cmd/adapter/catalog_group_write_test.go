package adapter

// catalog 分组写适配器的 sqlmock 单测（覆盖 catalog_group_write.go）。
//
// # 为什么必须执行 SQL 而不是比对字符串
//
// 分组写路径有三类靠字符串断言抓不到的静默错乱：
//
//  1. **写错表**：三张分组表按 level 分支，level 判断错了一行数据就落进了
//     另一张表——「成功」但树里多/少一个节点，且没有任何日志异常；
//  2. **参数顺序漂移**：`INSERT … (first_product_group_id, name, sort_order,
//     is_visible) VALUES (?, ?, ?, ?)` 的父 ID 与 name 错位会把名字写进父列，
//     撞外键或在树上挂出一个名字为 NULL 的分组；
//  3. **删除前置漏检**：子分组/商品计数走错表会让删除直接撞外键（1451），
//     变成 500 而不是可读的 409。
//
// 用 sqlmock 的 ExpectQuery/ExpectExec + WithArgs 把语句形状、参数顺序、
// 事务内语句序列一起钉死。SQL 文本用 `fragmentMatcher`（见 sqlmock_test.go）
// 做空白归一后的子串匹配，钉的是列集与 WHERE 形状而不是缩进。
//
// # 覆盖重点
//
//   - ResolveGroupCandidates：三表探测顺序与结果聚合；
//   - Create：逐层级的 INSERT 列集/参数、父存在性前置、1452 翻译；
//   - Update：行锁读顺序、逐字段 SET 拼接、no-op 不发出 UPDATE；
//   - Delete：is_system 前置、子分组/商品计数、1451 翻译、0 行受影响；
//   - 零值适配器返回具名错误而不是 panic。

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/catalog"
)

// newGroupWriteRepo 用 sqlmock 连接池构造分组写适配器。
func newGroupWriteRepo(t *testing.T, db *sql.DB) *CatalogGroupWriteRepo {
	t.Helper()
	r, err := NewCatalogGroupWriteRepo(db)
	if err != nil {
		t.Fatalf("NewCatalogGroupWriteRepo: %v", err)
	}
	return r
}

// groupFirstRowColumns 是一级分组的回读列集（与 getFirstGroupSQL 同序）。
func groupFirstRowColumns() []string {
	return []string{
		"id", "code", "product_type", "name", "slug", "description", "icon", "banner_image",
		"sort_order", "is_visible", "is_system", "created_at", "updated_at",
	}
}

// groupFirstRowValues 返回一行一级分组值。
func groupFirstRowValues() []driverValue {
	return []driverValue{
		uint64(11), nil, nil, "云计算", nil, nil, nil, nil,
		int32(3), int8(1), int8(0), testTime, testTime,
	}
}

// groupSecondRowColumns 是二级分组的回读列集。
func groupSecondRowColumns() []string {
	return []string{
		"id", "first_product_group_id", "name", "slug", "description", "banner_image",
		"sort_order", "is_visible", "created_at", "updated_at",
	}
}

// groupSecondRowValues 返回一行二级分组值（父 id=11，与一级行一致）。
func groupSecondRowValues() []driverValue {
	return []driverValue{
		uint64(21), uint64(11), "云服务器", nil, nil, nil,
		int32(1), int8(1), testTime, testTime,
	}
}

// groupThirdRowColumns 是三级分组的回读列集。
func groupThirdRowColumns() []string {
	return []string{
		"id", "second_product_group_id", "name", "slug", "description",
		"sort_order", "is_visible", "created_at", "updated_at",
	}
}

// groupThirdRowValues 返回一行三级分组值（父 id=21）。
func groupThirdRowValues() []driverValue {
	return []driverValue{
		uint64(31), uint64(21), "轻量云", nil, nil,
		int32(0), int8(1), testTime, testTime,
	}
}

// ── 构造器与零值 ────────────────────────────────────────────────────────

// TestCatalogGroupWriteRepoRejectsNilDB 构造器拒绝 nil DB。
func TestCatalogGroupWriteRepoRejectsNilDB(t *testing.T) {
	if _, err := NewCatalogGroupWriteRepo(nil); err == nil {
		t.Fatal("nil DB 应被拒")
	}
}

// TestCatalogGroupWriteRepoZeroValueNotReady 零值适配器返回具名错误而不是 panic。
func TestCatalogGroupWriteRepoZeroValueNotReady(t *testing.T) {
	var r *CatalogGroupWriteRepo
	if err := r.ready(); !errors.Is(err, errGroupWriteNotReady) {
		t.Fatalf("应返回 errGroupWriteNotReady，实际 %v", err)
	}
	if _, err := r.CreateGroup(context.Background(), catalog.GroupCreateInput{Name: "x", Level: 1}); !errors.Is(err, errGroupWriteNotReady) {
		t.Fatalf("CreateGroup 应返回 NotReady，实际 %v", err)
	}
	if _, err := r.UpdateGroup(context.Background(), catalog.GroupRef{Level: 1, ID: 1}, catalog.GroupUpdateInput{}); !errors.Is(err, errGroupWriteNotReady) {
		t.Fatalf("UpdateGroup 应返回 NotReady，实际 %v", err)
	}
	if err := r.DeleteGroup(context.Background(), catalog.GroupRef{Level: 1, ID: 1}); !errors.Is(err, errGroupWriteNotReady) {
		t.Fatalf("DeleteGroup 应返回 NotReady，实际 %v", err)
	}
	if _, err := r.ResolveGroupCandidates(context.Background(), 1); !errors.Is(err, errGroupWriteNotReady) {
		t.Fatalf("ResolveGroupCandidates 应返回 NotReady，实际 %v", err)
	}
}

// ── ResolveGroupCandidates ─────────────────────────────────────────────

// TestResolveGroupCandidatesNoMatch 三表都无行 → 空切片（不是 nil 报错）。
func TestResolveGroupCandidatesNoMatch(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	for _, table := range []string{
		"catalog_first_product_groups", "catalog_second_product_groups", "catalog_third_product_groups",
	} {
		mock.ExpectQuery("SELECT EXISTS(SELECT 1 FROM " + table + " WHERE id = ?)").
			WithArgs(uint64(9)).
			WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	}

	got, err := repo.ResolveGroupCandidates(context.Background(), 9)
	if err != nil {
		t.Fatalf("ResolveGroupCandidates: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("应返回空切片，实际 %+v", got)
	}
	mustMet(t, mock)
}

// TestResolveGroupCandidatesCrossLevel 同号跨层共存 → 三条候选（按 level 升序）。
func TestResolveGroupCandidatesCrossLevel(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	mock.ExpectQuery("FROM catalog_first_product_groups WHERE id = ?").
		WithArgs(uint64(5)).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectQuery("FROM catalog_second_product_groups WHERE id = ?").
		WithArgs(uint64(5)).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectQuery("FROM catalog_third_product_groups WHERE id = ?").
		WithArgs(uint64(5)).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))

	got, err := repo.ResolveGroupCandidates(context.Background(), 5)
	if err != nil {
		t.Fatalf("ResolveGroupCandidates: %v", err)
	}
	want := []catalog.GroupRef{{Level: 1, ID: 5}, {Level: 2, ID: 5}}
	if len(got) != len(want) {
		t.Fatalf("候选数量不符：期望 %d，实际 %d（%+v）", len(want), len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("候选顺序不符：期望 %+v，实际 %+v", want, got)
		}
	}
	mustMet(t, mock)
}

// TestResolveGroupCandidatesZeroIDShortCircuits ID=0 不发任何查询。
func TestResolveGroupCandidatesZeroIDShortCircuits(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	got, err := repo.ResolveGroupCandidates(context.Background(), 0)
	if err != nil {
		t.Fatalf("ResolveGroupCandidates(0): %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("应返回空切片，实际 %+v", got)
	}
	mustMet(t, mock) // 没有期望 = 没有查询
}

// TestResolveGroupCandidatesDBError DB 故障向上传播（不是静默空集）。
func TestResolveGroupCandidatesDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	mock.ExpectQuery("FROM catalog_first_product_groups WHERE id = ?").
		WithArgs(uint64(5)).WillReturnError(errors.New("connection lost"))

	if _, err := repo.ResolveGroupCandidates(context.Background(), 5); err == nil {
		t.Fatal("DB 故障应返回错误")
	}
	mustMet(t, mock)
}

// ── CreateGroup ────────────────────────────────────────────────────────

// TestCreateFirstGroup 一级：INSERT 三列 + 回读。
func TestCreateFirstGroup(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO catalog_first_product_groups (name, sort_order, is_visible)").
		WithArgs("云计算", int32(3), int8(1)).
		WillReturnResult(sqlmock.NewResult(11, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("FROM catalog_first_product_groups").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows(groupFirstRowColumns()).AddRow(groupFirstRowValues()...))

	g, err := repo.CreateGroup(context.Background(), catalog.GroupCreateInput{
		Name: "云计算", Level: 1, SortOrder: 3,
	})
	if err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if g.ID != 11 || g.Level != 1 || g.Name != "云计算" {
		t.Fatalf("回读结果不正确: %+v", g)
	}
	mustMet(t, mock)
}

// TestCreateSecondGroupChecksParent 二级：先探测一级父，再 INSERT 四列。
func TestCreateSecondGroupChecksParent(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	parent := uint64(11)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT EXISTS(SELECT 1 FROM catalog_first_product_groups WHERE id = ?)").
		WithArgs(parent).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectExec("INSERT INTO catalog_second_product_groups").
		WithArgs(parent, "云服务器", int32(1), int8(1)).
		WillReturnResult(sqlmock.NewResult(21, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("FROM catalog_second_product_groups").
		WithArgs(uint64(21)).
		WillReturnRows(sqlmock.NewRows(groupSecondRowColumns()).AddRow(groupSecondRowValues()...))

	g, err := repo.CreateGroup(context.Background(), catalog.GroupCreateInput{
		Name: "云服务器", Level: 2, ParentID: &parent, SortOrder: 1,
	})
	if err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if g.Level != 2 || g.ParentID == nil || *g.ParentID != 11 {
		t.Fatalf("回读结果不正确: %+v", g)
	}
	mustMet(t, mock)
}

// TestCreateThirdGroupChecksParent 三级：父必须在二级。
func TestCreateThirdGroupChecksParent(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	parent := uint64(21)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT EXISTS(SELECT 1 FROM catalog_second_product_groups WHERE id = ?)").
		WithArgs(parent).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectExec("INSERT INTO catalog_third_product_groups").
		WithArgs(parent, "轻量云", int32(0), int8(1)).
		WillReturnResult(sqlmock.NewResult(31, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("FROM catalog_third_product_groups").
		WithArgs(uint64(31)).
		WillReturnRows(sqlmock.NewRows(groupThirdRowColumns()).AddRow(groupThirdRowValues()...))

	if _, err := repo.CreateGroup(context.Background(), catalog.GroupCreateInput{
		Name: "轻量云", Level: 3, ParentID: &parent,
	}); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	mustMet(t, mock)
}

// TestCreateGroupMissingParent 父不存在 → ErrGroupNotFound 且整体回滚（无 INSERT）。
func TestCreateGroupMissingParent(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	parent := uint64(999)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT EXISTS(SELECT 1 FROM catalog_first_product_groups WHERE id = ?)").
		WithArgs(parent).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	mock.ExpectRollback()

	_, err := repo.CreateGroup(context.Background(), catalog.GroupCreateInput{
		Name: "子分组", Level: 2, ParentID: &parent,
	})
	if !errors.Is(err, catalog.ErrGroupNotFound) {
		t.Fatalf("应返回 ErrGroupNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestCreateGroupDisabledEnabledFalse 未传 enabled 时默认可见；显式 false 落 0。
func TestCreateGroupDisabledEnabledFalse(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	hidden := false
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO catalog_first_product_groups").
		WithArgs("隐藏分组", int32(0), int8(0)).
		WillReturnResult(sqlmock.NewResult(12, 1))
	mock.ExpectCommit()
	rows := groupFirstRowValues()
	rows[9] = int8(0) // is_visible
	rows[3] = "隐藏分组"
	rows[0] = uint64(12)
	mock.ExpectQuery("FROM catalog_first_product_groups").
		WithArgs(uint64(12)).
		WillReturnRows(sqlmock.NewRows(groupFirstRowColumns()).AddRow(rows...))

	g, err := repo.CreateGroup(context.Background(), catalog.GroupCreateInput{
		Name: "隐藏分组", Level: 1, Enabled: &hidden,
	})
	if err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if g.Visible {
		t.Fatal("enabled=false 应落 is_visible=0")
	}
	mustMet(t, mock)
}

// TestCreateGroupTranslatesForeignKey 1452（并发删父）→ ErrGroupNotFound。
//
// 新建路径上的外键只有「指向父分组」一个，所以这里的 1452 一定是父没了，
// 不能报成「请先删除下级」（那是删除路径的语义，方向相反）。
func TestCreateGroupTranslatesForeignKey(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	parent := uint64(11)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT EXISTS(SELECT 1 FROM catalog_first_product_groups WHERE id = ?)").
		WithArgs(parent).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectExec("INSERT INTO catalog_second_product_groups").
		WillReturnError(&mysql.MySQLError{Number: 1452, Message: "FK constraint fails"})
	mock.ExpectRollback()

	_, err := repo.CreateGroup(context.Background(), catalog.GroupCreateInput{
		Name: "子分组", Level: 2, ParentID: &parent,
	})
	if !errors.Is(err, catalog.ErrGroupNotFound) {
		t.Fatalf("新建路径的 1452 应翻译成 ErrGroupNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestCreateGroupTranslatesDuplicateSlug 1062（撞唯一键）→ ErrGroupSlugConflict（409）。
func TestCreateGroupTranslatesDuplicateSlug(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	parent := uint64(11)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT EXISTS(SELECT 1 FROM catalog_first_product_groups WHERE id = ?)").
		WithArgs(parent).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectExec("INSERT INTO catalog_second_product_groups").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry '11-cloud' for key 'uk_first_slug'"})
	mock.ExpectRollback()

	_, err := repo.CreateGroup(context.Background(), catalog.GroupCreateInput{
		Name: "子分组", Level: 2, ParentID: &parent,
	})
	if !errors.Is(err, catalog.ErrGroupSlugConflict) {
		t.Fatalf("1062 应翻译成 ErrGroupSlugConflict，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestCreateGroupRejectsInvalidLevel 非法 level 在发任何 SQL 前就报错。
func TestCreateGroupRejectsInvalidLevel(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	_, err := repo.CreateGroup(context.Background(), catalog.GroupCreateInput{Name: "x", Level: 4})
	if err == nil {
		t.Fatal("level=4 应报错")
	}
	mustMet(t, mock) // 没有期望 = 没有 SQL
}

// ── UpdateGroup ────────────────────────────────────────────────────────

// TestUpdateGroupPartialFields 只提交 name：SET 只含 name，参数顺序 name, id。
func TestUpdateGroupPartialFields(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	name := "改名后"
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM catalog_first_product_groups WHERE id = ? FOR UPDATE").
		WithArgs(uint64(11)).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(11)))
	mock.ExpectExec("UPDATE catalog_first_product_groups SET name = ? WHERE id = ?").
		WithArgs("改名后", uint64(11)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	rows := groupFirstRowValues()
	rows[3] = "改名后"
	mock.ExpectQuery("FROM catalog_first_product_groups").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows(groupFirstRowColumns()).AddRow(rows...))

	g, err := repo.UpdateGroup(context.Background(), catalog.GroupRef{Level: 1, ID: 11},
		catalog.GroupUpdateInput{Name: &name})
	if err != nil {
		t.Fatalf("UpdateGroup: %v", err)
	}
	if g.Name != "改名后" {
		t.Fatalf("回读结果不正确: %+v", g)
	}
	mustMet(t, mock)
}

// TestUpdateGroupAllFields 四个字段全提交：SET 顺序 name, sort_order, is_visible。
func TestUpdateGroupAllFields(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	name := "改名"
	sort := int32(7)
	enabled := false
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM catalog_second_product_groups WHERE id = ? FOR UPDATE").
		WithArgs(uint64(21)).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(21)))
	mock.ExpectExec("UPDATE catalog_second_product_groups SET name = ?, sort_order = ?, is_visible = ? WHERE id = ?").
		WithArgs("改名", int32(7), int8(0), uint64(21)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("FROM catalog_second_product_groups").
		WithArgs(uint64(21)).
		WillReturnRows(sqlmock.NewRows(groupSecondRowColumns()).AddRow(groupSecondRowValues()...))

	if _, err := repo.UpdateGroup(context.Background(), catalog.GroupRef{Level: 2, ID: 21},
		catalog.GroupUpdateInput{Name: &name, SortOrder: &sort, Enabled: &enabled}); err != nil {
		t.Fatalf("UpdateGroup: %v", err)
	}
	mustMet(t, mock)
}

// TestUpdateGroupReparent 换父：SET 含父列。
func TestUpdateGroupReparent(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	newParent := uint64(12)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM catalog_third_product_groups WHERE id = ? FOR UPDATE").
		WithArgs(uint64(31)).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(31)))
	// 新父在二级
	mock.ExpectQuery("SELECT EXISTS(SELECT 1 FROM catalog_second_product_groups WHERE id = ?)").
		WithArgs(newParent).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectExec("UPDATE catalog_third_product_groups SET second_product_group_id = ? WHERE id = ?").
		WithArgs(newParent, uint64(31)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("FROM catalog_third_product_groups").
		WithArgs(uint64(31)).
		WillReturnRows(sqlmock.NewRows(groupThirdRowColumns()).AddRow(groupThirdRowValues()...))

	if _, err := repo.UpdateGroup(context.Background(), catalog.GroupRef{Level: 3, ID: 31},
		catalog.GroupUpdateInput{ParentID: &newParent}); err != nil {
		t.Fatalf("UpdateGroup: %v", err)
	}
	mustMet(t, mock)
}

// TestUpdateGroupEmptyIsNoop 一个字段都没提交：只行锁读 + 回读，不发 UPDATE。
func TestUpdateGroupEmptyIsNoop(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM catalog_first_product_groups WHERE id = ? FOR UPDATE").
		WithArgs(uint64(11)).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(11)))
	mock.ExpectCommit()
	mock.ExpectQuery("FROM catalog_first_product_groups").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows(groupFirstRowColumns()).AddRow(groupFirstRowValues()...))

	if _, err := repo.UpdateGroup(context.Background(), catalog.GroupRef{Level: 1, ID: 11},
		catalog.GroupUpdateInput{}); err != nil {
		t.Fatalf("UpdateGroup: %v", err)
	}
	mustMet(t, mock) // 没有 ExpectExec = 没有 UPDATE
}

// TestUpdateFirstGroupWithParentRejected 一级分组带父：拒绝且不发非法 SQL。
//
// 一级分组表没有父列；若不拦截，拼接出的 SQL 会变成 `SET  = ?`（语法错误）。
func TestUpdateFirstGroupWithParentRejected(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	parent := uint64(2)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM catalog_first_product_groups WHERE id = ? FOR UPDATE").
		WithArgs(uint64(11)).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(11)))
	mock.ExpectRollback()

	_, err := repo.UpdateGroup(context.Background(), catalog.GroupRef{Level: 1, ID: 11},
		catalog.GroupUpdateInput{ParentID: &parent})
	if err == nil {
		t.Fatal("一级分组带父应报错")
	}
	mustMet(t, mock) // 没有 ExpectExec = 没发出非法 UPDATE
}

// TestUpdateGroupMissingRow 行锁读无行 → ErrGroupNotFound，不发 UPDATE。
func TestUpdateGroupMissingRow(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FOR UPDATE").
		WithArgs(uint64(999)).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectRollback()

	name := "x"
	_, err := repo.UpdateGroup(context.Background(), catalog.GroupRef{Level: 1, ID: 999},
		catalog.GroupUpdateInput{Name: &name})
	if !errors.Is(err, catalog.ErrGroupNotFound) {
		t.Fatalf("应返回 ErrGroupNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestUpdateGroupMissingNewParent 新父不存在 → ErrGroupNotFound。
func TestUpdateGroupMissingNewParent(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	newParent := uint64(404)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM catalog_second_product_groups WHERE id = ? FOR UPDATE").
		WithArgs(uint64(21)).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(21)))
	mock.ExpectQuery("SELECT EXISTS(SELECT 1 FROM catalog_first_product_groups WHERE id = ?)").
		WithArgs(newParent).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	mock.ExpectRollback()

	_, err := repo.UpdateGroup(context.Background(), catalog.GroupRef{Level: 2, ID: 21},
		catalog.GroupUpdateInput{ParentID: &newParent})
	if !errors.Is(err, catalog.ErrGroupNotFound) {
		t.Fatalf("应返回 ErrGroupNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// ── DeleteGroup ────────────────────────────────────────────────────────

// TestDeleteThirdGroup 三级：无子分组 → 商品计数 → DELETE。
func TestDeleteThirdGroup(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM catalog_third_product_groups WHERE id = ? FOR UPDATE").
		WithArgs(uint64(31)).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(31)))
	// 三级没有下级分组：直接查商品
	mock.ExpectQuery("SELECT COUNT(*) FROM catalog_products WHERE product_group_id = ?").
		WithArgs(uint64(31)).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	mock.ExpectExec("DELETE FROM catalog_third_product_groups WHERE id = ?").
		WithArgs(uint64(31)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	if err := repo.DeleteGroup(context.Background(), catalog.GroupRef{Level: 3, ID: 31}); err != nil {
		t.Fatalf("DeleteGroup: %v", err)
	}
	mustMet(t, mock)
}

// TestDeleteFirstGroupChecksChildren 一级：先数二级子分组，有则拒绝且不查商品。
func TestDeleteFirstGroupChecksChildren(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT is_system FROM catalog_first_product_groups WHERE id = ? FOR UPDATE").
		WithArgs(uint64(11)).WillReturnRows(sqlmock.NewRows([]string{"is_system"}).AddRow(int8(0)))
	mock.ExpectQuery("SELECT COUNT(*) FROM catalog_second_product_groups WHERE first_product_group_id = ?").
		WithArgs(uint64(11)).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(2)))
	mock.ExpectRollback()

	err := repo.DeleteGroup(context.Background(), catalog.GroupRef{Level: 1, ID: 11})
	if !errors.Is(err, catalog.ErrGroupHasChildren) {
		t.Fatalf("应返回 ErrGroupHasChildren，实际 %v", err)
	}
	mustMet(t, mock) // 没有 ExpectExec = 没有 DELETE
}

// TestDeleteFirstGroupChecksProductsDeep 一级：无子分组时沿三级→二级→一级上溯数商品。
func TestDeleteFirstGroupChecksProductsDeep(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT is_system FROM catalog_first_product_groups").
		WithArgs(uint64(11)).WillReturnRows(sqlmock.NewRows([]string{"is_system"}).AddRow(int8(0)))
	mock.ExpectQuery("SELECT COUNT(*) FROM catalog_second_product_groups").
		WithArgs(uint64(11)).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	mock.ExpectQuery("JOIN catalog_second_product_groups s ON s.id = t.second_product_group_id").
		WithArgs(uint64(11)).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(3)))
	mock.ExpectRollback()

	err := repo.DeleteGroup(context.Background(), catalog.GroupRef{Level: 1, ID: 11})
	if !errors.Is(err, catalog.ErrGroupHasProducts) {
		t.Fatalf("应返回 ErrGroupHasProducts，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestDeleteSecondGroupChecksProducts Deep 二级同样上溯（只走一层 JOIN）。
func TestDeleteSecondGroupChecksProducts(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM catalog_second_product_groups WHERE id = ? FOR UPDATE").
		WithArgs(uint64(21)).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(21)))
	mock.ExpectQuery("SELECT COUNT(*) FROM catalog_third_product_groups WHERE second_product_group_id = ?").
		WithArgs(uint64(21)).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	mock.ExpectQuery("JOIN catalog_third_product_groups t ON t.id = p.product_group_id").
		WithArgs(uint64(21)).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
	mock.ExpectRollback()

	err := repo.DeleteGroup(context.Background(), catalog.GroupRef{Level: 2, ID: 21})
	if !errors.Is(err, catalog.ErrGroupHasProducts) {
		t.Fatalf("应返回 ErrGroupHasProducts，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestDeleteSystemGroup 系统内置分组拒绝删除（且不再数子分组/商品）。
func TestDeleteSystemGroup(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT is_system FROM catalog_first_product_groups").
		WithArgs(uint64(11)).WillReturnRows(sqlmock.NewRows([]string{"is_system"}).AddRow(int8(1)))
	mock.ExpectRollback()

	err := repo.DeleteGroup(context.Background(), catalog.GroupRef{Level: 1, ID: 11})
	if !errors.Is(err, catalog.ErrGroupSystem) {
		t.Fatalf("应返回 ErrGroupSystem，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestDeleteMissingGroup 目标不存在 → ErrGroupNotFound。
func TestDeleteMissingGroup(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT is_system FROM catalog_first_product_groups").
		WithArgs(uint64(999)).WillReturnRows(sqlmock.NewRows([]string{"is_system"}))
	mock.ExpectRollback()

	err := repo.DeleteGroup(context.Background(), catalog.GroupRef{Level: 1, ID: 999})
	if !errors.Is(err, catalog.ErrGroupNotFound) {
		t.Fatalf("应返回 ErrGroupNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestDeleteTranslatesForeignKey 并发插入的子分组撞 1451 → ErrGroupHasChildren。
func TestDeleteTranslatesForeignKey(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM catalog_third_product_groups").
		WithArgs(uint64(31)).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(31)))
	mock.ExpectQuery("SELECT COUNT(*) FROM catalog_products").
		WithArgs(uint64(31)).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	mock.ExpectExec("DELETE FROM catalog_third_product_groups").
		WillReturnError(&mysql.MySQLError{Number: 1451, Message: "Cannot delete or update a parent row"})
	mock.ExpectRollback()

	err := repo.DeleteGroup(context.Background(), catalog.GroupRef{Level: 3, ID: 31})
	if !errors.Is(err, catalog.ErrGroupHasChildren) {
		t.Fatalf("1451 应翻译成 ErrGroupHasChildren，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestDeleteZeroAffected 0 行受影响（并发已删）→ ErrGroupNotFound。
func TestDeleteZeroAffected(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM catalog_third_product_groups").
		WithArgs(uint64(31)).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(31)))
	mock.ExpectQuery("SELECT COUNT(*) FROM catalog_products").
		WithArgs(uint64(31)).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	mock.ExpectExec("DELETE FROM catalog_third_product_groups").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()

	err := repo.DeleteGroup(context.Background(), catalog.GroupRef{Level: 3, ID: 31})
	if !errors.Is(err, catalog.ErrGroupNotFound) {
		t.Fatalf("0 行受影响应返回 ErrGroupNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestDeleteRejectsInvalidLevel 非法 level 在发任何 SQL 前就报错。
func TestDeleteRejectsInvalidLevel(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	if err := repo.DeleteGroup(context.Background(), catalog.GroupRef{Level: 0, ID: 1}); err == nil {
		t.Fatal("level=0 应报错")
	}
	mustMet(t, mock)
}

// TestUpdateRejectsInvalidLevel 非法 level 在发任何 SQL 前就报错。
func TestUpdateRejectsInvalidLevel(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newGroupWriteRepo(t, db)

	name := "x"
	if _, err := repo.UpdateGroup(context.Background(), catalog.GroupRef{Level: 9, ID: 1},
		catalog.GroupUpdateInput{Name: &name}); err == nil {
		t.Fatal("level=9 应报错")
	}
	mustMet(t, mock)
}

// TestCreateGroupNilParentFailsClosed 二三级缺父必须返回错误，而不是 panic。
//
// `insertGroupStatement` 会解引用 ParentID。领域层已保证二三级必带父，
// 但仓储层不该把「上游漏校验」变成进程级 panic：handler 的 Recover 兜住后
// 只剩一条没有业务码的 500，排查成本极高。
func TestCreateGroupNilParentFailsClosed(t *testing.T) {
	for _, level := range []uint8{2, 3} {
		t.Run(levelNumberLabelForTest(level), func(t *testing.T) {
			db, mock := newMockDB(t)
			repo := newGroupWriteRepo(t, db)

			// 放行开事务与回滚：若门禁缺失，执行会走到 insertGroupStatement
			// 解引用 nil 而 panic——这正是本用例要抓的。门禁在位时事务根本
			// 不会开启，因此不调用 mustMet（剩余期望是预期内的）。
			mock.ExpectBegin()
			mock.ExpectRollback()

			var err error
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("%d 级缺父不得 panic，实际 panic: %v", level, r)
					}
				}()
				_, err = repo.CreateGroup(context.Background(), catalog.GroupCreateInput{
					Name: "x", Level: level, // ParentID 故意为 nil
				})
			}()
			if err == nil {
				t.Fatalf("%d 级缺父应报错", level)
			}
		})
	}
}

// levelNumberLabelForTest 给子测试起名（避免引入领域层的未导出函数）。
func levelNumberLabelForTest(level uint8) string {
	if level == 2 {
		return "2 级"
	}
	return "3 级"
}
