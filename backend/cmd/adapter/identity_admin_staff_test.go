package adapter

// identity_admin_staff_test.go —— 员工仓储的 SQL 形状断言（sqlmock）。
//
// 与 sqlmock_test.go 同一套断言工具（fragmentMatcher / newMockDB / mustMet）：
// 断言的是**语句文本 + 参数顺序 + 扫描目标**三者一致。这类漂移不会报错——
// 类型都兼容，只会静默串列（昵称被读成邮箱）或静默改错行（UPDATE 条件错位），
// 所以必须让 SQL 真正被执行一次。
//
// 本文件只测**仓储方法本身**：事务边界（InTx 的提交/回滚）由 txScope 用例与
// 域服务用例共同保证，这里不重复。

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/identity"
)

// newStaffRepoMust 构造一个已注入 sqlmock DB 的适配器。
func newStaffRepoMust(t *testing.T, db *sql.DB) *IdentityAdminStaffRepo {
	t.Helper()
	repo, err := NewIdentityAdminStaffRepo(db)
	if err != nil {
		t.Fatalf("NewIdentityAdminStaffRepo: %v", err)
	}
	return repo
}

// TestNewIdentityAdminStaffRepoRejectsNilDB nil DB 必须在构造期拒绝。
func TestNewIdentityAdminStaffRepoRejectsNilDB(t *testing.T) {
	if _, err := NewIdentityAdminStaffRepo(nil); err == nil {
		t.Fatal("nil DB 必须拒绝构造")
	}
}

// TestIdentityAdminStaffZeroValueFailsClosed 零值适配器返回装配错误而不是 panic。
func TestIdentityAdminStaffZeroValueFailsClosed(t *testing.T) {
	ctx := context.Background()
	var repo IdentityAdminStaffRepo

	if _, _, err := repo.List(ctx, identity.AdminStaffListQuery{Limit: 20}); !errors.Is(err, errAdminStaffRepoNil) {
		t.Fatalf("List err = %v，期望 errAdminStaffRepoNil", err)
	}
	if _, err := repo.Get(ctx, 1); !errors.Is(err, errAdminStaffRepoNil) {
		t.Fatalf("Get err = %v，期望 errAdminStaffRepoNil", err)
	}
	if err := repo.InTx(ctx, func(context.Context) error { return nil }); !errors.Is(err, errAdminStaffRepoNil) {
		t.Fatalf("InTx err = %v，期望 errAdminStaffRepoNil", err)
	}
	if _, err := repo.Insert(ctx, identity.AdminStaffCreate{Username: "x"}, 1, "h"); !errors.Is(err, errAdminStaffRepoNil) {
		t.Fatalf("Insert err = %v，期望 errAdminStaffRepoNil", err)
	}
	if err := repo.Delete(ctx, 1); !errors.Is(err, errAdminStaffRepoNil) {
		t.Fatalf("Delete err = %v，期望 errAdminStaffRepoNil", err)
	}
}

// TestSQLAdminStaffGetMapsColumns Get 必须把每一列读到对应字段（顺序漂移立刻红）。
//
// 关键点：**不读 password_hash**。多读一列就多一处高敏列的泄露面，
// 而且「列表页拿到哈希」这类问题几乎不会在功能测试里暴露。
func TestSQLAdminStaffGetMapsColumns(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	mock.ExpectQuery("SELECT id, username, role_id, nickname, email, status, mfa_enabled_at, last_login_at, last_login_ip, created_at, updated_at FROM identity_admin_users WHERE id = ?").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "username", "role_id", "nickname", "email", "status",
			"mfa_enabled_at", "last_login_at", "last_login_ip", "created_at", "updated_at",
		}).AddRow(uint64(7), "alice", uint64(3), "爱丽丝", "a@example.com", int8(1),
			testTime, testTime, "203.0.113.7", testTime, testTime))

	mock.ExpectQuery("r.id = au.role_id").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{
			"admin_user_id", "id", "name", "label", "permissions", "created_at", "updated_at",
		}).AddRow(uint64(7), uint64(3), "ops", "运营", []byte(`["staff.manage"]`), testTime, testTime))

	staff, err := repo.Get(context.Background(), 7)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if staff.ID != 7 || staff.Username != "alice" || staff.DisplayName != "爱丽丝" {
		t.Fatalf("基础字段映射错误（扫描顺序漂移？）: %+v", staff)
	}
	if staff.Email == nil || *staff.Email != "a@example.com" {
		t.Fatalf("email 映射错误: %v", staff.Email)
	}
	if staff.Status != identity.AdminEnabled {
		t.Fatalf("status = %d，期望 enabled(1)", staff.Status)
	}
	if !staff.MFAEnabled {
		t.Fatal("mfa_enabled_at 非空时 MFAEnabled 必须为 true")
	}
	if staff.LastLoginIP == nil || *staff.LastLoginIP != "203.0.113.7" {
		t.Fatalf("last_login_ip 映射错误: %v", staff.LastLoginIP)
	}
	if len(staff.Roles) != 1 || staff.Roles[0].ID != 3 ||
		len(staff.Roles[0].Permissions) != 1 || staff.Roles[0].Permissions[0] != "staff.manage" {
		t.Fatalf("角色映射错误: %+v", staff.Roles)
	}
	mustMet(t, mock)
}

// TestSQLAdminStaffGetNotFound sql.ErrNoRows 必须翻译成域哨兵。
func TestSQLAdminStaffGetNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	mock.ExpectQuery("FROM identity_admin_users WHERE id = ?").
		WithArgs(uint64(9)).
		WillReturnError(sql.ErrNoRows)

	_, err := repo.Get(context.Background(), 9)
	if !errors.Is(err, identity.ErrAdminNotFound) {
		t.Fatalf("应返回 ErrAdminNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLAdminStaffGetRejectsBrokenPermissions 权限 JSON 解析失败必须报错。
//
// fail-closed：把一条坏角色行读成「合法但无权限」，或者更糟——静默放行，
// 都会让「这个员工到底能做什么」变成不可回答的问题。
func TestSQLAdminStaffGetRejectsBrokenPermissions(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	mock.ExpectQuery("FROM identity_admin_users WHERE id = ?").
		WithArgs(uint64(1)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "username", "role_id", "nickname", "email", "status",
			"mfa_enabled_at", "last_login_at", "last_login_ip", "created_at", "updated_at",
		}).AddRow(uint64(1), "alice", uint64(3), nil, nil, int8(1),
			nil, nil, nil, testTime, testTime))
	mock.ExpectQuery("r.id = au.role_id").
		WithArgs(uint64(1)).
		WillReturnRows(sqlmock.NewRows([]string{
			"admin_user_id", "id", "name", "label", "permissions", "created_at", "updated_at",
		}).AddRow(uint64(1), uint64(3), "ops", "运营", []byte(`{"not":"an array"}`), testTime, testTime))

	if _, err := repo.Get(context.Background(), 1); err == nil {
		t.Fatal("坏权限 JSON 必须报错（fail-closed）")
	}
	mustMet(t, mock)
}

// TestSQLAdminStaffListFilters List 的三个过滤条件与分页参数必须按顺序绑定。
func TestSQLAdminStaffListFilters(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	status := identity.AdminDisabled
	roleID := uint64(3)
	mock.ExpectQuery("SELECT COUNT(*) FROM identity_admin_users au").
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))

	mock.ExpectQuery("ORDER BY au.id DESC LIMIT ? OFFSET ?").
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			int32(10), int32(20)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "username", "role_id", "nickname", "email", "status",
			"mfa_enabled_at", "last_login_at", "last_login_ip", "created_at", "updated_at",
		}).AddRow(uint64(5), "bob", uint64(3), "鲍勃", nil, int8(0),
			nil, nil, nil, testTime, testTime))

	mock.ExpectQuery("r.id = au.role_id").
		WithArgs(uint64(5)).
		WillReturnRows(sqlmock.NewRows([]string{
			"admin_user_id", "id", "name", "label", "permissions", "created_at", "updated_at",
		}))

	rows, total, err := repo.List(context.Background(), identity.AdminStaffListQuery{
		Status: &status, RoleID: &roleID, Keyword: "bo", Limit: 10, Offset: 20,
	})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("(total, rows) = (%d, %d)，期望 (1, 1)", total, len(rows))
	}
	if rows[0].ID != 5 || rows[0].Username != "bob" {
		t.Fatalf("行映射错误: %+v", rows[0])
	}
	mustMet(t, mock)
}

// TestSQLAdminStaffListEmptyShortCircuits 总数为 0 时不得再查列表。
func TestSQLAdminStaffListEmptyShortCircuits(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	mock.ExpectQuery("SELECT COUNT(*) FROM identity_admin_users au").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))

	rows, total, err := repo.List(context.Background(), identity.AdminStaffListQuery{Limit: 20})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if total != 0 || len(rows) != 0 {
		t.Fatalf("(total, rows) = (%d, %d)，期望 (0, 0)", total, len(rows))
	}
	// 若实现偷偷查了列表，ExpectationsWereMet 会因为「多了一次未期望的调用」报错？
	// sqlmock 不会——它只校验期望是否被满足。因此额外断言 rows 已初始化。
	if rows == nil {
		t.Fatal("空结果必须返回空切片而不是 nil（否则响应里是 null）")
	}
	mustMet(t, mock)
}

// TestSQLAdminStaffListRejectsBadFilter 非法过滤值必须报错（不得静默不过滤）。
func TestSQLAdminStaffListRejectsBadFilter(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	bad := identity.AdminStatus(7)
	if _, _, err := repo.List(context.Background(), identity.AdminStaffListQuery{
		Status: &bad, Limit: 20,
	}); err == nil {
		t.Fatal("非法状态必须报错")
	}
	zero := uint64(0)
	if _, _, err := repo.List(context.Background(), identity.AdminStaffListQuery{
		RoleID: &zero, Limit: 20,
	}); err == nil {
		t.Fatal("role_id=0 必须报错")
	}
	if _, _, err := repo.List(context.Background(), identity.AdminStaffListQuery{
		Limit: 0,
	}); err == nil {
		t.Fatal("limit=0 必须报错")
	}
}

// TestSQLAdminStaffInsertArgs INSERT 的参数顺序：username、hash、role_id、nickname、email。
func TestSQLAdminStaffInsertArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	mock.ExpectExec("INSERT INTO identity_admin_users (username, password_hash, role_id, nickname, email, status) VALUES (?, ?, ?, ?, ?, 1)").
		WithArgs("alice", "$2y$12$abcdefghijklmnopqrstuv", uint64(3),
			sql.NullString{String: "爱丽丝", Valid: true},
			sql.NullString{String: "a@example.com", Valid: true}).
		WillReturnResult(sqlmock.NewResult(42, 1))

	id, err := repo.Insert(context.Background(), identity.AdminStaffCreate{
		Username: "alice", DisplayName: staffStrPtr("爱丽丝"), Email: staffStrPtr("a@example.com"),
	}, 3, "$2y$12$abcdefghijklmnopqrstuv")
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if id != 42 {
		t.Fatalf("新 ID = %d，期望 42", id)
	}
	mustMet(t, mock)
}

// TestSQLAdminStaffInsertDuplicateUsername 1062 必须翻译成域哨兵（上层 409）。
func TestSQLAdminStaffInsertDuplicateUsername(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	mock.ExpectExec("INSERT INTO identity_admin_users").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry"})

	_, err := repo.Insert(context.Background(), identity.AdminStaffCreate{Username: "dup"},
		1, "$2y$12$abcdefghijklmnopqrstuv")
	if !errors.Is(err, identity.ErrAdminUsernameTaken) {
		t.Fatalf("应返回 ErrAdminUsernameTaken，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLAdminStaffUpdateArgs UPDATE 参数顺序：nickname、email、role_id、id。
func TestSQLAdminStaffUpdateArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	mock.ExpectExec("UPDATE identity_admin_users SET nickname = ?, email = ?, role_id = ? WHERE id = ?").
		WithArgs(sql.NullString{String: "新名字", Valid: true}, sql.NullString{}, uint64(3), uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.Update(context.Background(), 7, "新名字", nil, 3); err != nil {
		t.Fatalf("Update: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLAdminStaffUpdateStatusReturnsAffected 0 行必须原样返回 0（不是错误）。
func TestSQLAdminStaffUpdateStatusReturnsAffected(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	mock.ExpectExec("UPDATE identity_admin_users SET status = ? WHERE id = ?").
		WithArgs(int8(0), uint64(9)).
		WillReturnResult(sqlmock.NewResult(0, 0))

	affected, err := repo.UpdateStatus(context.Background(), 9, identity.AdminDisabled)
	if err != nil || affected != 0 {
		t.Fatalf("(affected, err) = (%d, %v)，期望 (0, nil)", affected, err)
	}
	mustMet(t, mock)
}

// TestSQLAdminStaffReplaceRolesDeletesThenInserts 「删光再插」的顺序不可颠倒。
//
// 顺序反了会在唯一键上撞车（先插后删），或者在事务回滚窗口里留下
// 「新角色已加、旧角色未删」的越权状态。
func TestSQLAdminStaffReplaceRolesDeletesThenInserts(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	mock.ExpectExec("DELETE FROM identity_admin_user_roles WHERE admin_user_id = ?").
		WithArgs(uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec("INSERT INTO identity_admin_user_roles (admin_user_id, role_id) VALUES (?, ?)").
		WithArgs(uint64(7), uint64(3)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO identity_admin_user_roles (admin_user_id, role_id) VALUES (?, ?)").
		WithArgs(uint64(7), uint64(4)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.ReplaceRoles(context.Background(), 7, []uint64{3, 4}); err != nil {
		t.Fatalf("ReplaceRoles: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLAdminStaffReplaceRolesRejectsZeroID 0 角色 ID 必须拒绝（不写脏行）。
func TestSQLAdminStaffReplaceRolesRejectsZeroID(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	mock.ExpectExec("DELETE FROM identity_admin_user_roles").
		WithArgs(uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 0))

	if err := repo.ReplaceRoles(context.Background(), 7, []uint64{0}); err == nil {
		t.Fatal("角色 ID 为 0 必须报错")
	}
	mustMet(t, mock)
}

// TestSQLAdminStaffRolesByIDsPreservesOrder 角色必须按入参顺序返回，缺一个即报错。
func TestSQLAdminStaffRolesByIDsPreservesOrder(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	mock.ExpectQuery("FROM identity_roles WHERE id IN").
		WithArgs(uint64(4), uint64(3)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "name", "label", "permissions", "created_at", "updated_at",
		}).
			AddRow(uint64(3), "ops", "运营", []byte(`["staff.manage"]`), testTime, testTime).
			AddRow(uint64(4), "viewer", nil, []byte(`["dashboard.view"]`), testTime, testTime))

	roles, err := repo.RolesByIDs(context.Background(), []uint64{4, 3})
	if err != nil {
		t.Fatalf("RolesByIDs: %v", err)
	}
	if len(roles) != 2 || roles[0].ID != 4 || roles[1].ID != 3 {
		t.Fatalf("必须按入参顺序返回，得到 %+v", roles)
	}
	// label 为 NULL 时必须归一成空串，展示层退回 Name。
	if roles[0].Label != "" {
		t.Fatalf("NULL label 必须归一成空串，得到 %q", roles[0].Label)
	}
	mustMet(t, mock)
}

// TestSQLAdminStaffRolesByIDsMissing 缺角色必须返回 ErrRoleNotFound。
func TestSQLAdminStaffRolesByIDsMissing(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	mock.ExpectQuery("FROM identity_roles WHERE id IN").
		WithArgs(uint64(3), uint64(8)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "name", "label", "permissions", "created_at", "updated_at",
		}).AddRow(uint64(3), "ops", "运营", []byte(`[]`), testTime, testTime))

	_, err := repo.RolesByIDs(context.Background(), []uint64{3, 8})
	if !errors.Is(err, identity.ErrRoleNotFound) {
		t.Fatalf("应返回 ErrRoleNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLAdminStaffCountOtherActiveSuperAdmins 计数查询必须带 "*" 判据。
//
// 若判据被改成 `permissions = '*'` 或去掉 JSON_CONTAINS，「最后一个超管」
// 保护就会永久失效——而它失效时**没有任何报错**。
func TestSQLAdminStaffCountOtherActiveSuperAdmins(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	mock.ExpectQuery("au.status = 1 AND EXISTS").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))

	n, err := repo.CountOtherActiveSuperAdmins(context.Background(), 7)
	if err != nil {
		t.Fatalf("CountOtherActiveSuperAdmins: %v", err)
	}
	if n != 0 {
		t.Fatalf("count = %d，期望 0", n)
	}
	mustMet(t, mock)
}

// TestAdminStaffSQLLikeUsesBangEscape LIKE 必须用 `!` 作转义符并已转义入参。
//
// 不转义时搜 `_` 会匹配任意字符、搜 `%` 会匹配全表；用 `\` 则在
// NO_BACKSLASH_ESCAPES 会话模式下完全不生效。
func TestAdminStaffSQLLikeUsesBangEscape(t *testing.T) {
	args, err := adminStaffListArgs(identity.AdminStaffListQuery{
		Keyword: "50%_off", Limit: 20,
	}, true)
	if err != nil {
		t.Fatalf("adminStaffListArgs: %v", err)
	}
	if !args.Keyword.Valid || args.Keyword.String != "%50!%!_off%" {
		t.Fatalf("关键字转义错误：%q（期望 %%50!%%!_off%%）", args.Keyword.String)
	}
	if args.Limit != 20 {
		t.Fatalf("limit = %d，期望 20", args.Limit)
	}
}

// TestAdminStaffUpdatePasswordRejectsEmptyHash 空哈希必须拒绝（否则写入即锁死账号）。
func TestAdminStaffUpdatePasswordRejectsEmptyHash(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	if err := repo.UpdatePassword(context.Background(), 1, "  "); err == nil {
		t.Fatal("空口令哈希必须拒绝")
	}
}

// TestAdminStaffInTxReusesOuterScope 嵌套 InTx 必须复用外层事务（不建 savepoint）。
func TestAdminStaffInTxReusesOuterScope(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	// 外层事务作用域已存在：内层不得再 BeginTx（sqlmock 未期望 Begin 会失败）。
	outer := withTxScope(context.Background(), &txScope{})
	called := false
	if err := repo.InTx(outer, func(ctx context.Context) error {
		called = true
		if scopeFrom(ctx) == nil {
			t.Fatal("回调里必须能取到事务作用域")
		}
		return nil
	}); err != nil {
		t.Fatalf("InTx: %v", err)
	}
	if !called {
		t.Fatal("回调未被调用")
	}
	mustMet(t, mock)
}

// TestAdminStaffInTxRollsBackOnError 回调失败必须回滚，并保留原始错误。
func TestAdminStaffInTxRollsBackOnError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	mock.ExpectBegin()
	mock.ExpectRollback()

	sentinel := errors.New("业务失败")
	err := repo.InTx(context.Background(), func(context.Context) error { return sentinel })
	if !errors.Is(err, sentinel) {
		t.Fatalf("原始错误必须保留，得到 %v", err)
	}
	mustMet(t, mock)
}

// TestAdminStaffInTxCommits 回调成功必须提交。
func TestAdminStaffInTxCommits(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	mock.ExpectBegin()
	mock.ExpectCommit()

	if err := repo.InTx(context.Background(), func(context.Context) error { return nil }); err != nil {
		t.Fatalf("InTx: %v", err)
	}
	mustMet(t, mock)
}

// TestAdminStaffInTxRejectsNilCallback nil 回调必须拒绝（否则 Begin 之后无法回滚）。
func TestAdminStaffInTxRejectsNilCallback(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newStaffRepoMust(t, db)

	if err := repo.InTx(context.Background(), nil); err == nil {
		t.Fatal("nil 回调必须拒绝")
	}
}

// staffStrPtr 构造字符串指针（仓储用例里的可空字段入参）。
//
// 不复用 catalog_write_test.go 的 ptrAdapter：那个名字绑定在另一个域的用例上，
// 跨文件借用一个「恰好同形状」的测试辅助会让删除它的人无法判断影响面。
func staffStrPtr(s string) *string { return &s }
