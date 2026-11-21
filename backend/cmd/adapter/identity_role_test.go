package adapter

// identity_role_test.go —— 角色仓储的 sqlmock 用例。
//
// 覆盖点（`.claude/rules/repository.md:34`：每个仓储方法至少一条）：
//
//   - SQL 文本 + 参数顺序 + 扫描目标（sqlmock 的 EXPECT 三者一起钉）；
//   - 1062 → identity.ErrRoleNameTaken（InsertRole 与 UpdateRole 两条路径）；
//   - 1451 → identity.ErrRoleInUse（DeleteRole 的并发兜底）；
//   - sql.ErrNoRows → identity.ErrRoleNotFound（Get / Update / Delete）；
//   - 权限 JSON 非法必须报错（fail-closed），不得当成空数组；
//   - 事务作用域存在但 tx 为 nil 时必须报错（不得回落 *sql.DB 丢锁）；
//   - 零值适配器必须返回装配错误而不是 panic。
//
// 与 sqlmock_test.go 共用 fragmentMatcher（去空白后的子串匹配）。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/identity"
)

// newRoleRepoMock 构造一个接在 sqlmock 上的角色仓储。
func newRoleRepoMock(t *testing.T) (*IdentityRoleRepo, sqlmock.Sqlmock, func()) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	repo, err := NewIdentityRoleRepo(db)
	if err != nil {
		t.Fatalf("NewIdentityRoleRepo: %v", err)
	}
	return repo, mock, func() { _ = db.Close() }
}

// roleRowColumns 是 ListRoles / GetRoleByID 的列清单（与 SQL 逐字一致）。
var roleRowColumns = []string{
	"id", "name", "label", "permissions", "created_at", "updated_at", "staff_count",
}

// TestNewIdentityRoleRepoRejectsNilDB nil DB 必须在构造期拒绝。
func TestNewIdentityRoleRepoRejectsNilDB(t *testing.T) {
	if _, err := NewIdentityRoleRepo(nil); err == nil {
		t.Fatal("NewIdentityRoleRepo(nil) 应报错")
	}
}

// TestIdentityRoleRepoZeroValueFailsClosed 零值适配器必须返回装配错误而不是 panic。
func TestIdentityRoleRepoZeroValueFailsClosed(t *testing.T) {
	ctx := t.Context()
	repo := &IdentityRoleRepo{}
	if _, _, err := repo.List(ctx, identity.RoleListQuery{}); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("List err = %v，期望 errIdentityRepoNil", err)
	}
	if _, err := repo.Get(ctx, 1); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("Get err = %v", err)
	}
	if err := repo.Create(ctx, &identity.Role{Name: "x"}); !errors.Is(err, errRoleAdapterNotReady) {
		t.Fatalf("Create err = %v，期望 errRoleAdapterNotReady", err)
	}
	if err := repo.Update(ctx, &identity.Role{ID: 1}); !errors.Is(err, errRoleAdapterNotReady) {
		t.Fatalf("Update err = %v", err)
	}
	if err := repo.Delete(ctx, 1); !errors.Is(err, errRoleAdapterNotReady) {
		t.Fatalf("Delete err = %v", err)
	}
	if _, err := repo.CountUsers(ctx, 1); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("CountUsers err = %v", err)
	}
	if _, err := repo.NameExists(ctx, "x", 0); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("NameExists err = %v", err)
	}
}

// TestIdentityRoleRepoList 列表：两段查询的顺序、参数与扫描目标。
func TestIdentityRoleRepoList(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`SELECT r.id, r.name, r.label, r.permissions, r.created_at, r.updated_at`).
		WithArgs(int32(20), int32(40)).
		WillReturnRows(sqlmock.NewRows(roleRowColumns).
			AddRow(1, "ops", "运维", []byte(`["user.list","ticket.reply"]`), now, now, 3).
			AddRow(2, "fin", nil, []byte(`[]`), now, now, 0))
	mock.ExpectQuery(`SELECT COUNT(*) FROM identity_roles`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))

	rows, total, err := repo.List(t.Context(), identity.RoleListQuery{Limit: 20, Offset: 40})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if total != 2 {
		t.Fatalf("total = %d", total)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d", len(rows))
	}
	if rows[0].Name != "ops" || rows[0].Description != "运维" || rows[0].StaffCount != 3 {
		t.Fatalf("第 0 行映射错误：%+v", rows[0])
	}
	if len(rows[0].Permissions) != 2 || rows[0].Permissions[1] != "ticket.reply" {
		t.Fatalf("权限未原序读出：%v", rows[0].Permissions)
	}
	if rows[1].Description != "" {
		t.Fatalf("NULL label 应归一成空串，实际 %q", rows[1].Description)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestIdentityRoleRepoListCountFailure 计数失败必须上抛（不得返回部分结果）。
func TestIdentityRoleRepoListCountFailure(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	mock.ExpectQuery(`FROM identity_roles r`).
		WillReturnRows(sqlmock.NewRows(roleRowColumns))
	mock.ExpectQuery(`SELECT COUNT`).WillReturnError(errors.New("db down"))

	if _, _, err := repo.List(t.Context(), identity.RoleListQuery{}); err == nil {
		t.Fatal("计数失败必须上抛")
	}
}

// TestIdentityRoleRepoGetNotFound 不存在返回 ErrRoleNotFound（不是 500）。
func TestIdentityRoleRepoGetNotFound(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	mock.ExpectQuery(`FROM identity_roles r`).WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(roleRowColumns))

	if _, err := repo.Get(t.Context(), 9); !errors.Is(err, identity.ErrRoleNotFound) {
		t.Fatalf("err = %v，期望 ErrRoleNotFound", err)
	}
}

// TestIdentityRoleRepoGetCorruptPermissions 权限 JSON 损坏必须报错（fail-closed）。
func TestIdentityRoleRepoGetCorruptPermissions(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	now := time.Now()
	mock.ExpectQuery(`FROM identity_roles r`).WithArgs(uint64(1)).
		WillReturnRows(sqlmock.NewRows(roleRowColumns).
			AddRow(1, "ops", nil, []byte(`{"not":"an array"}`), now, now, 0))

	if _, err := repo.Get(t.Context(), 1); err == nil {
		t.Fatal("非数组的权限 JSON 必须报错，不得当成空数组放行")
	}
}

// TestIdentityRoleRepoGetEmptyStringPermission 含空串的权限码必须报错。
func TestIdentityRoleRepoGetEmptyStringPermission(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	now := time.Now()
	mock.ExpectQuery(`FROM identity_roles r`).WithArgs(uint64(1)).
		WillReturnRows(sqlmock.NewRows(roleRowColumns).
			AddRow(1, "ops", nil, []byte(`["user.list",""]`), now, now, 0))

	if _, err := repo.Get(t.Context(), 1); err == nil {
		t.Fatal("空串权限码必须报错")
	}
}

// TestIdentityRoleRepoGetEmptyPermissions 空数组权限列归一成空数组。
//
// 不用 NULL 驱动：`identity_roles.permissions` 是 **NOT NULL** 列，sqlc 把
// 它映射成非指针 `json.RawMessage`，NULL 在扫描阶段就会报错（实测：
// `unsupported Scan, storing driver.Value type <nil> into type *json.RawMessage`）。
// 也就是说「NULL 权限」在真实库里不可能出现——把它写成测试用例只会钉死一个
// 不可达分支。这里用库里的真实形态：空 JSON 数组。
func TestIdentityRoleRepoGetEmptyPermissions(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	now := time.Now()
	mock.ExpectQuery(`FROM identity_roles r`).WithArgs(uint64(1)).
		WillReturnRows(sqlmock.NewRows(roleRowColumns).
			AddRow(1, "ops", nil, []byte(`[]`), now, now, 0))

	role, err := repo.Get(t.Context(), 1)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if role.Permissions == nil || len(role.Permissions) != 0 {
		t.Fatalf("空数组应保留为空数组，实际 %v", role.Permissions)
	}
}

// TestIdentityRoleRepoCreate 创建：INSERT 参数顺序 + 回读。
func TestIdentityRoleRepoCreate(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	mock.ExpectBegin()
	mock.ExpectExec(`INSERT INTO identity_roles (name, label, permissions) VALUES (?, ?, ?)`).
		WithArgs("ops", "运维", []byte(`["user.list"]`)).
		WillReturnResult(sqlmock.NewResult(7, 1))
	mock.ExpectQuery(`FROM identity_roles r`).WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(roleRowColumns).
			AddRow(7, "ops", "运维", []byte(`["user.list"]`), now, now, 0))
	mock.ExpectCommit()

	role := &identity.Role{Name: "ops", Description: "运维", Permissions: []string{"user.list"}}
	if err := repo.Create(t.Context(), role); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if role.ID != 7 {
		t.Fatalf("ID 未回填：%d", role.ID)
	}
	if !role.CreatedAt.Equal(now) {
		t.Fatalf("created_at 未回读：%v", role.CreatedAt)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestIdentityRoleRepoCreateEmptyDescriptionIsNull 空 description 必须写成 NULL。
func TestIdentityRoleRepoCreateEmptyDescriptionIsNull(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	now := time.Now()
	mock.ExpectBegin()
	mock.ExpectExec(`INSERT INTO identity_roles`).
		WithArgs("ops", nil, []byte(`[]`)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery(`FROM identity_roles r`).WithArgs(uint64(1)).
		WillReturnRows(sqlmock.NewRows(roleRowColumns).
			AddRow(1, "ops", nil, []byte(`[]`), now, now, 0))
	mock.ExpectCommit()

	role := &identity.Role{Name: "ops"}
	if err := repo.Create(t.Context(), role); err != nil {
		t.Fatalf("Create: %v", err)
	}
}

// TestIdentityRoleRepoCreateDuplicate 1062 → ErrRoleNameTaken 且事务回滚。
func TestIdentityRoleRepoCreateDuplicate(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	mock.ExpectBegin()
	mock.ExpectExec(`INSERT INTO identity_roles`).
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'ops' for key 'uk_name'"})
	mock.ExpectRollback()

	err := repo.Create(t.Context(), &identity.Role{Name: "ops"})
	if !errors.Is(err, identity.ErrRoleNameTaken) {
		t.Fatalf("err = %v，期望 ErrRoleNameTaken", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestIdentityRoleRepoCreateOtherErrorIs500 非 1062 的插入故障必须原样上抛。
func TestIdentityRoleRepoCreateOtherErrorIs500(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	mock.ExpectBegin()
	mock.ExpectExec(`INSERT INTO identity_roles`).
		WillReturnError(errors.New("connection reset"))
	mock.ExpectRollback()

	err := repo.Create(t.Context(), &identity.Role{Name: "ops"})
	if err == nil || errors.Is(err, identity.ErrRoleNameTaken) {
		t.Fatalf("非 1062 不得翻译成标识冲突：%v", err)
	}
}

// TestIdentityRoleRepoCreateNilRole nil 角色必须拒绝（不得 panic）。
func TestIdentityRoleRepoCreateNilRole(t *testing.T) {
	repo, _, done := newRoleRepoMock(t)
	defer done()
	if err := repo.Create(t.Context(), nil); err == nil {
		t.Fatal("nil 角色必须拒绝")
	}
}

// TestIdentityRoleRepoUpdate 更新：先锁行、再 UPDATE、再回读。
func TestIdentityRoleRepoUpdate(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	mock.ExpectBegin()
	mock.ExpectQuery(`FROM identity_roles WHERE id = ? FOR UPDATE`).WithArgs(uint64(1)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "label", "permissions", "created_at", "updated_at"}).
			AddRow(1, "ops", "运维", []byte(`["user.list"]`), now, now))
	mock.ExpectExec(`UPDATE identity_roles SET name = ?, label = ?, permissions = ? WHERE id = ?`).
		WithArgs("ops2", "运维2", []byte(`["ticket.reply"]`), uint64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`FROM identity_roles r`).WithArgs(uint64(1)).
		WillReturnRows(sqlmock.NewRows(roleRowColumns).
			AddRow(1, "ops2", "运维2", []byte(`["ticket.reply"]`), now, now, 0))
	mock.ExpectCommit()

	role := &identity.Role{ID: 1, Name: "ops2", Description: "运维2", Permissions: []string{"ticket.reply"}}
	if err := repo.Update(t.Context(), role); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestIdentityRoleRepoUpdateNotFound 锁行时无行 → ErrRoleNotFound 且回滚。
func TestIdentityRoleRepoUpdateNotFound(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "label", "permissions", "created_at", "updated_at"}))
	mock.ExpectRollback()

	err := repo.Update(t.Context(), &identity.Role{ID: 9, Name: "x"})
	if !errors.Is(err, identity.ErrRoleNotFound) {
		t.Fatalf("err = %v，期望 ErrRoleNotFound", err)
	}
}

// TestIdentityRoleRepoUpdateDuplicate UPDATE 撞 1062 同样翻译成 ErrRoleNameTaken。
func TestIdentityRoleRepoUpdateDuplicate(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	now := time.Now()
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).WithArgs(uint64(1)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "label", "permissions", "created_at", "updated_at"}).
			AddRow(1, "ops", nil, []byte(`[]`), now, now))
	mock.ExpectExec(`UPDATE identity_roles`).
		WillReturnError(&mysql.MySQLError{Number: 1062})
	mock.ExpectRollback()

	err := repo.Update(t.Context(), &identity.Role{ID: 1, Name: "fin"})
	if !errors.Is(err, identity.ErrRoleNameTaken) {
		t.Fatalf("err = %v，期望 ErrRoleNameTaken", err)
	}
}

// TestIdentityRoleRepoDeleteOK 删除：锁行 → 数人 → 删。
func TestIdentityRoleRepoDeleteOK(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	now := time.Now()
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).WithArgs(uint64(1)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "label", "permissions", "created_at", "updated_at"}).
			AddRow(1, "ops", nil, []byte(`[]`), now, now))
	mock.ExpectQuery(`SELECT COUNT(DISTINCT u.id)`).WithArgs(uint64(1), uint64(1)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectExec(`DELETE FROM identity_roles WHERE id = ?`).WithArgs(uint64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	if err := repo.Delete(t.Context(), 1); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestIdentityRoleRepoDeleteInUse 事务内数人 > 0 → ErrRoleInUse 且回滚。
func TestIdentityRoleRepoDeleteInUse(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	now := time.Now()
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).WithArgs(uint64(1)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "label", "permissions", "created_at", "updated_at"}).
			AddRow(1, "ops", nil, []byte(`[]`), now, now))
	mock.ExpectQuery(`SELECT COUNT(DISTINCT u.id)`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
	mock.ExpectRollback()

	if err := repo.Delete(t.Context(), 1); !errors.Is(err, identity.ErrRoleInUse) {
		t.Fatalf("err = %v，期望 ErrRoleInUse", err)
	}
}

// TestIdentityRoleRepoDeleteForeignKeyRestrict 1451 → ErrRoleInUse（并发兜底）。
func TestIdentityRoleRepoDeleteForeignKeyRestrict(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	now := time.Now()
	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).WithArgs(uint64(1)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "label", "permissions", "created_at", "updated_at"}).
			AddRow(1, "ops", nil, []byte(`[]`), now, now))
	mock.ExpectQuery(`SELECT COUNT(DISTINCT u.id)`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectExec(`DELETE FROM identity_roles`).
		WillReturnError(&mysql.MySQLError{Number: 1451, Message: "Cannot delete or update a parent row"})
	mock.ExpectRollback()

	if err := repo.Delete(t.Context(), 1); !errors.Is(err, identity.ErrRoleInUse) {
		t.Fatalf("1451 必须翻译成 ErrRoleInUse，实际 %v", err)
	}
}

// TestIdentityRoleRepoDeleteNotFound 锁行时无行 → ErrRoleNotFound。
func TestIdentityRoleRepoDeleteNotFound(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	mock.ExpectBegin()
	mock.ExpectQuery(`FOR UPDATE`).WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "label", "permissions", "created_at", "updated_at"}))
	mock.ExpectRollback()

	if err := repo.Delete(t.Context(), 9); !errors.Is(err, identity.ErrRoleNotFound) {
		t.Fatalf("err = %v，期望 ErrRoleNotFound", err)
	}
}

// TestIdentityRoleRepoCountUsers 参数必须出现两次（主角色与关联表各一次）。
func TestIdentityRoleRepoCountUsers(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	mock.ExpectQuery(`SELECT COUNT(DISTINCT u.id)`).WithArgs(uint64(5), uint64(5)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(4))

	n, err := repo.CountUsers(t.Context(), 5)
	if err != nil {
		t.Fatalf("CountUsers: %v", err)
	}
	if n != 4 {
		t.Fatalf("n = %d", n)
	}
}

// TestIdentityRoleRepoNameExists 三种情形：命中他人 / 命中自己 / 未命中。
func TestIdentityRoleRepoNameExists(t *testing.T) {
	t.Run("命中他人", func(t *testing.T) {
		repo, mock, done := newRoleRepoMock(t)
		defer done()
		mock.ExpectQuery(`SELECT id FROM identity_roles WHERE name = ?`).WithArgs("ops").
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(3))
		ok, err := repo.NameExists(t.Context(), "ops", 1)
		if err != nil || !ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
	})
	t.Run("命中自己", func(t *testing.T) {
		repo, mock, done := newRoleRepoMock(t)
		defer done()
		mock.ExpectQuery(`SELECT id FROM identity_roles`).WithArgs("ops").
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(3))
		ok, err := repo.NameExists(t.Context(), "ops", 3)
		if err != nil || ok {
			t.Fatalf("ok=%v err=%v（自己不算冲突）", ok, err)
		}
	})
	t.Run("未命中", func(t *testing.T) {
		repo, mock, done := newRoleRepoMock(t)
		defer done()
		mock.ExpectQuery(`SELECT id FROM identity_roles`).WithArgs("new").
			WillReturnRows(sqlmock.NewRows([]string{"id"}))
		ok, err := repo.NameExists(t.Context(), "new", 0)
		if err != nil || ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
	})
}

// TestIdentityRoleScopeWithoutTxFailsClosed 作用域存在但 tx 为 nil 必须报错。
//
// 回落 *sql.DB 会让行锁当场释放，而调用方以为它在事务里——这正是
// 「行锁 + CAS」被架空的方式。这里也顺带断言「不另开事务」：期望里没有任何
// ExpectBegin，若实现回落到 BeginTx 会立刻失败。
func TestIdentityRoleScopeWithoutTxFailsClosed(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	// 作用域里只有 Queries、没有 *sql.Tx：事务路径必须拒绝。
	ctx := withTxScope(t.Context(), &txScope{q: repo.q})
	err := repo.Create(ctx, &identity.Role{Name: "ops"})
	if !errors.Is(err, errIdentityScopeTxNil) {
		t.Fatalf("err = %v，期望 errIdentityScopeTxNil", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal("不得向 DB 发出任何语句：", err)
	}
}

// TestIdentityRoleRunTxJoinsExistingScope 已在事务里时**不得**再开一个事务。
//
// database/sql 没有嵌套事务：再开一个会落到另一条连接，行锁与写入从此不在
// 同一事务里，外层回滚也不会撤销内层提交。
func TestIdentityRoleRunTxJoinsExistingScope(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	// 只允许**一次** Begin（下面手工开的那次）；若 runRoleTx 又开一个，
	// sqlmock 会以「Begin 不在期望里」失败，正是本用例要拦的形态。
	mock.ExpectBegin()
	outer, err := repo.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("开外层事务：%v", err)
	}
	defer func() { _ = outer.Rollback() }()

	scope := &txScope{tx: outer, q: repo.q}
	var called bool
	if err := repo.runRoleTx(withTxScope(t.Context(), scope), func(ctx context.Context) error {
		called = true
		if scopeFrom(ctx) != scope {
			t.Fatal("回调必须拿到同一个作用域")
		}
		return nil
	}); err != nil {
		t.Fatalf("嵌套调用应成功：%v", err)
	}
	if !called {
		t.Fatal("回调未执行")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal("不得开启第二个事务：", err)
	}
}

// TestIdentityRoleScopeQueriesNil 作用域里 Queries 为 nil 必须报错。
func TestIdentityRoleScopeQueriesNil(t *testing.T) {
	repo, _, done := newRoleRepoMock(t)
	defer done()

	ctx := withTxScope(t.Context(), &txScope{tx: nil, q: nil})
	if _, err := repo.Get(ctx, 1); !errors.Is(err, errIdentityScopeQueriesNil) &&
		!errors.Is(err, errIdentityScopeTxNil) {
		t.Fatalf("err = %v，期望作用域错误", err)
	}
}

// TestIdentityRolePermissionEncoding 权限编码保持原序且空集编码成 []。
func TestIdentityRolePermissionEncoding(t *testing.T) {
	raw, err := encodeRolePermissions(nil)
	if err != nil {
		t.Fatalf("编码空集: %v", err)
	}
	if string(raw) != "[]" {
		t.Fatalf("空集应编码成 []，实际 %s", raw)
	}

	raw, err = encodeRolePermissions([]string{"b.b", "a.a"})
	if err != nil {
		t.Fatalf("编码: %v", err)
	}
	var got []string
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("反解: %v", err)
	}
	if len(got) != 2 || got[0] != "b.b" || got[1] != "a.a" {
		t.Fatalf("顺序被改动：%v", got)
	}
}

// TestIdentityRoleRepoErrorPaths 覆盖每个仓储方法的「DB 故障不得返回零值」。
//
// repository.md 要求每个仓储方法的错误路径都有用例：只测 success 会让
// 「查询失败 → 返回空列表/0/0/false」这类吞错在 review 时不可见，
// 而它在生产上表现成「系统里没有角色」「名字没被占用」。
func TestIdentityRoleRepoErrorPaths(t *testing.T) {
	boom := errors.New("db down")

	t.Run("List主查询失败", func(t *testing.T) {
		repo, mock, done := newRoleRepoMock(t)
		defer done()
		mock.ExpectQuery(`FROM identity_roles r`).WillReturnError(boom)
		rows, total, err := repo.List(t.Context(), identity.RoleListQuery{Limit: 5})
		if err == nil {
			t.Fatal("主查询失败必须上抛")
		}
		if rows != nil || total != 0 {
			t.Fatalf("故障时不得返回部分结果：rows=%v total=%d", rows, total)
		}
	})

	t.Run("Get故障", func(t *testing.T) {
		repo, mock, done := newRoleRepoMock(t)
		defer done()
		mock.ExpectQuery(`FROM identity_roles r`).WithArgs(uint64(1)).WillReturnError(boom)
		role, err := repo.Get(t.Context(), 1)
		if err == nil {
			t.Fatal("故障必须上抛")
		}
		if role != nil {
			t.Fatalf("故障时不得返回半成品角色：%+v", role)
		}
	})

	t.Run("Update锁行故障", func(t *testing.T) {
		repo, mock, done := newRoleRepoMock(t)
		defer done()
		mock.ExpectBegin()
		mock.ExpectQuery(`FOR UPDATE`).WithArgs(uint64(1)).WillReturnError(boom)
		mock.ExpectRollback()
		err := repo.Update(t.Context(), &identity.Role{ID: 1, Name: "ops"})
		if err == nil || errors.Is(err, identity.ErrRoleNotFound) {
			t.Fatalf("非 NoRows 的锁行故障不得被翻译成 404：%v", err)
		}
	})

	t.Run("Update写入故障", func(t *testing.T) {
		repo, mock, done := newRoleRepoMock(t)
		defer done()
		now := time.Now()
		mock.ExpectBegin()
		mock.ExpectQuery(`FOR UPDATE`).WithArgs(uint64(1)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "name", "label", "permissions", "created_at", "updated_at"}).
				AddRow(1, "ops", nil, []byte(`[]`), now, now))
		mock.ExpectExec(`UPDATE identity_roles`).WillReturnError(boom)
		mock.ExpectRollback()
		if err := repo.Update(t.Context(), &identity.Role{ID: 1, Name: "ops2"}); err == nil {
			t.Fatal("写入故障必须上抛")
		}
	})

	t.Run("Update回读故障", func(t *testing.T) {
		repo, mock, done := newRoleRepoMock(t)
		defer done()
		now := time.Now()
		mock.ExpectBegin()
		mock.ExpectQuery(`FOR UPDATE`).WithArgs(uint64(1)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "name", "label", "permissions", "created_at", "updated_at"}).
				AddRow(1, "ops", nil, []byte(`[]`), now, now))
		mock.ExpectExec(`UPDATE identity_roles`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery(`FROM identity_roles r`).WithArgs(uint64(1)).WillReturnError(boom)
		mock.ExpectRollback()
		if err := repo.Update(t.Context(), &identity.Role{ID: 1, Name: "ops2"}); err == nil {
			t.Fatal("回读故障必须上抛（否则响应里的 updated_at 是零值）")
		}
	})

	t.Run("Delete数人故障", func(t *testing.T) {
		repo, mock, done := newRoleRepoMock(t)
		defer done()
		now := time.Now()
		mock.ExpectBegin()
		mock.ExpectQuery(`FOR UPDATE`).WithArgs(uint64(1)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "name", "label", "permissions", "created_at", "updated_at"}).
				AddRow(1, "ops", nil, []byte(`[]`), now, now))
		mock.ExpectQuery(`SELECT COUNT(DISTINCT u.id)`).WillReturnError(boom)
		mock.ExpectRollback()
		err := repo.Delete(t.Context(), 1)
		if err == nil {
			t.Fatal("数人故障必须上抛")
		}
		if errors.Is(err, identity.ErrRoleInUse) {
			t.Fatalf("DB 故障不得被翻译成「仍有人使用」：%v", err)
		}
	})

	t.Run("Delete执行故障", func(t *testing.T) {
		repo, mock, done := newRoleRepoMock(t)
		defer done()
		now := time.Now()
		mock.ExpectBegin()
		mock.ExpectQuery(`FOR UPDATE`).WithArgs(uint64(1)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "name", "label", "permissions", "created_at", "updated_at"}).
				AddRow(1, "ops", nil, []byte(`[]`), now, now))
		mock.ExpectQuery(`SELECT COUNT(DISTINCT u.id)`).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		mock.ExpectExec(`DELETE FROM identity_roles`).WillReturnError(boom)
		mock.ExpectRollback()
		if err := repo.Delete(t.Context(), 1); err == nil {
			t.Fatal("删除执行故障必须上抛")
		}
	})

	t.Run("CountUsers故障", func(t *testing.T) {
		repo, mock, done := newRoleRepoMock(t)
		defer done()
		mock.ExpectQuery(`SELECT COUNT(DISTINCT u.id)`).WillReturnError(boom)
		n, err := repo.CountUsers(t.Context(), 1)
		if err == nil {
			t.Fatal("故障必须上抛")
		}
		if n != 0 {
			t.Fatalf("故障时人数必须是零值而不是猜测值：%d", n)
		}
	})

	t.Run("NameExists故障", func(t *testing.T) {
		repo, mock, done := newRoleRepoMock(t)
		defer done()
		mock.ExpectQuery(`SELECT id FROM identity_roles`).WithArgs("ops").WillReturnError(boom)
		ok, err := repo.NameExists(t.Context(), "ops", 0)
		if err == nil {
			t.Fatal("故障必须上抛")
		}
		if ok {
			t.Fatal("故障不得被当成「已被占用」以外的任何结论")
		}
	})
}

// TestIdentityRoleRepoCreateReadbackFailure 插入成功但回读失败必须回滚。
//
// 回读失败时若提交，调用方拿到的是没填 created_at 的角色；回滚则保证
// 「响应里有的行，库里一定有」。
func TestIdentityRoleRepoCreateReadbackFailure(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	mock.ExpectBegin()
	mock.ExpectExec(`INSERT INTO identity_roles`).
		WillReturnResult(sqlmock.NewResult(7, 1))
	mock.ExpectQuery(`FROM identity_roles r`).WithArgs(uint64(7)).
		WillReturnError(errors.New("db down"))
	mock.ExpectRollback()

	if err := repo.Create(t.Context(), &identity.Role{Name: "ops"}); err == nil {
		t.Fatal("回读失败必须上抛并回滚")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestRoleLabelMapping 空 description → NULL；非空 → 有效字符串。
func TestRoleLabelMapping(t *testing.T) {
	if v := roleLabel(""); v.Valid {
		t.Fatal("空 description 必须映射为 NULL")
	}
	if v := roleLabel("运维"); !v.Valid || v.String != "运维" {
		t.Fatalf("roleLabel = %+v", v)
	}
}

// TestIsForeignKeyRestrict 只认 1451，不把 1452 混进来。
func TestIsForeignKeyRestrict(t *testing.T) {
	if !isForeignKeyRestrict(&mysql.MySQLError{Number: 1451}) {
		t.Fatal("1451 应被识别")
	}
	if isForeignKeyRestrict(&mysql.MySQLError{Number: 1452}) {
		t.Fatal("1452（子行引用不存在的父行）不是删除角色会遇到的形态")
	}
	if isForeignKeyRestrict(errors.New("plain")) {
		t.Fatal("非 MySQL 错误不得被识别")
	}
}

// TestIdentityRoleRepoRunTxNilCallback 回调为 nil 必须拒绝。
func TestIdentityRoleRepoRunTxNilCallback(t *testing.T) {
	repo, _, done := newRoleRepoMock(t)
	defer done()
	if err := repo.runRoleTx(t.Context(), nil); err == nil {
		t.Fatal("nil 回调必须拒绝")
	}
}

// TestIdentityRoleRepoRunTxRollbackJoined 回调失败且回滚失败时两个错误都要保留。
func TestIdentityRoleRepoRunTxRollbackJoined(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	cbErr := errors.New("业务失败")
	mock.ExpectBegin()
	mock.ExpectRollback().WillReturnError(errors.New("rollback failed"))

	err := repo.runRoleTx(t.Context(), func(context.Context) error { return cbErr })
	if err == nil {
		t.Fatal("必须返回错误")
	}
	if !errors.Is(err, cbErr) {
		t.Fatal("主错误必须保留在错误链里")
	}
	if !strings.Contains(err.Error(), "回滚角色事务失败") {
		t.Fatalf("回滚失败必须并入：%v", err)
	}
}

// TestIdentityRoleRepoListSQLShape 用**逐字列清单**钉死手写 SQL 与生成物一致。
//
// sqlc 已生成 ListRoles（本文件走生成物而不是手写 SQL），这条用例的价值在于
// 拦住「有人把生成物里的 ORDER BY / LIMIT 改掉」——那会让分页静默失效。
func TestIdentityRoleRepoListSQLShape(t *testing.T) {
	repo, mock, done := newRoleRepoMock(t)
	defer done()

	// 期望里包含 ORDER BY / LIMIT：任一缺失都会匹配失败。
	mock.ExpectQuery(`ORDER BY r.id ASC LIMIT ? OFFSET ?`).
		WithArgs(int32(5), int32(0)).
		WillReturnRows(sqlmock.NewRows(roleRowColumns))
	mock.ExpectQuery(`SELECT COUNT(*) FROM identity_roles`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))

	if _, _, err := repo.List(t.Context(), identity.RoleListQuery{Limit: 5, Offset: 0}); err != nil {
		t.Fatalf("List: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
