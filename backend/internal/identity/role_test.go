package identity

// role_test.go —— 角色写路径的域层用例。
//
// 覆盖六类不变量（每类都必须有一条**反向**用例，否则「防护存在」只是注释）：
//
//  1. 内置角色不可改 / 不可删（super_admin / admin / visitor）；
//  2. 通配符 `*` 只能由持有它的操作者授予，且已有 `*` 的角色不能失去它；
//  3. 非超管只能授予自身已持有的权限子集；
//  4. 权限码语法（格式 / 重复 / 数量 / 通配符收敛）；
//  5. description 与 name 的长度上限（按 DDL 收窄）；
//  6. 删除前的「仍有人使用」判定（不依赖外键兜底）。

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// memRoles 是 RoleRepository 的内存替身。
//
// 语义尽量贴近适配器：
//   - NameExists 排除 exceptID（对齐 SQL 的 `id != ?`）；
//   - Create 撞名返回 ErrRoleNameTaken（对齐 1062 翻译）；
//   - Delete 前检查 StaffCount（对齐适配器在事务内的 CountRoleUsers 判定）。
//
// 不模拟行锁：并发语义由适配器的 integration 用例覆盖，这里只测「判定逻辑」。
type memRoles struct {
	roles   map[uint64]*Role
	nextID  uint64
	listErr error
	getErr  error
	saveErr error
	delErr  error
	nameErr error
	// lastQuery 记录最近一次 List 收到的分页条件（断言 transport → service 的
	// offset 换算是否成立；不记录的话「第二页拿到的还是第一页」无法被发现）。
	lastQuery RoleListQuery
}

func newMemRoles(roles ...*Role) *memRoles {
	m := &memRoles{roles: map[uint64]*Role{}, nextID: 1}
	for _, r := range roles {
		c := *r
		m.roles[r.ID] = &c
		if r.ID >= m.nextID {
			m.nextID = r.ID + 1
		}
	}
	return m
}

func (m *memRoles) List(_ context.Context, q RoleListQuery) ([]Role, int64, error) {
	m.lastQuery = q
	if m.listErr != nil {
		return nil, 0, m.listErr
	}
	all := make([]Role, 0, len(m.roles))
	for _, r := range m.roles {
		all = append(all, *r)
	}
	// 按 ID 升序（对齐 SQL 的 ORDER BY id ASC）。
	for i := 1; i < len(all); i++ {
		for j := i; j > 0 && all[j-1].ID > all[j].ID; j-- {
			all[j-1], all[j] = all[j], all[j-1]
		}
	}
	total := int64(len(all))
	start := int(q.Offset)
	if start > len(all) {
		start = len(all)
	}
	end := start + int(q.Limit)
	if end > len(all) {
		end = len(all)
	}
	return all[start:end], total, nil
}

func (m *memRoles) Get(_ context.Context, id uint64) (*Role, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	r, ok := m.roles[id]
	if !ok {
		return nil, ErrRoleNotFound
	}
	c := *r
	c.Permissions = append([]string(nil), r.Permissions...)
	return &c, nil
}

func (m *memRoles) Create(_ context.Context, role *Role) error {
	if m.saveErr != nil {
		return m.saveErr
	}
	for _, r := range m.roles {
		if r.Name == role.Name {
			return ErrRoleNameTaken
		}
	}
	role.ID = m.nextID
	m.nextID++
	if role.CreatedAt.IsZero() {
		role.CreatedAt = nowTime()
	}
	role.UpdatedAt = role.CreatedAt
	c := *role
	c.Permissions = append([]string(nil), role.Permissions...)
	m.roles[role.ID] = &c
	return nil
}

func (m *memRoles) Update(_ context.Context, role *Role) error {
	if m.saveErr != nil {
		return m.saveErr
	}
	if _, ok := m.roles[role.ID]; !ok {
		return ErrRoleNotFound
	}
	for id, r := range m.roles {
		if id != role.ID && r.Name == role.Name {
			return ErrRoleNameTaken
		}
	}
	c := *role
	c.Permissions = append([]string(nil), role.Permissions...)
	m.roles[role.ID] = &c
	return nil
}

func (m *memRoles) Delete(_ context.Context, id uint64) error {
	if m.delErr != nil {
		return m.delErr
	}
	r, ok := m.roles[id]
	if !ok {
		return ErrRoleNotFound
	}
	if r.StaffCount > 0 {
		return ErrRoleInUse
	}
	delete(m.roles, id)
	return nil
}

func (m *memRoles) CountUsers(_ context.Context, id uint64) (int64, error) {
	r, ok := m.roles[id]
	if !ok {
		return 0, ErrRoleNotFound
	}
	return r.StaffCount, nil
}

func (m *memRoles) NameExists(_ context.Context, name string, exceptID uint64) (bool, error) {
	if m.nameErr != nil {
		return false, m.nameErr
	}
	for id, r := range m.roles {
		if r.Name == name && (exceptID == 0 || id != exceptID) {
			return true, nil
		}
	}
	return false, nil
}

func newRoleSvc(t *testing.T, repo RoleRepository, opts ...RoleOption) *RoleService {
	t.Helper()
	s, err := NewRoleService(repo, opts...)
	if err != nil {
		t.Fatalf("NewRoleService: %v", err)
	}
	return s
}

// superOp 是持有通配符的操作者。
func superOp() OperatorScopes { return OperatorScopes{AdminID: 1, Scopes: []string{"*"}} }

// limitedOp 是持有指定权限码的普通操作者。
func limitedOp(codes ...string) OperatorScopes {
	return OperatorScopes{AdminID: 2, Scopes: codes}
}

// TestNewRoleServiceFailClosed nil 仓储必须拒绝构造。
func TestNewRoleServiceFailClosed(t *testing.T) {
	if _, err := NewRoleService(nil); err == nil {
		t.Fatal("nil 仓储必须拒绝构造")
	}
	s := &RoleService{}
	if _, _, err := s.List(context.Background(), RoleListQuery{}); err == nil {
		t.Fatal("零值服务调用 List 必须报错（不得 panic）")
	}
	if _, err := s.Create(context.Background(), RoleInput{Name: "x"}, superOp()); err == nil {
		t.Fatal("零值服务调用 Create 必须报错")
	}
	if err := s.Delete(context.Background(), 1); err == nil {
		t.Fatal("零值服务调用 Delete 必须报错")
	}
	if _, err := s.Copy(context.Background(), 1, "x", superOp()); err == nil {
		t.Fatal("零值服务调用 Copy 必须报错")
	}
}

// TestRoleListPassesThrough 列表原样透传仓储结果与总数。
func TestRoleListPassesThrough(t *testing.T) {
	repo := newMemRoles(
		&Role{ID: 1, Name: "ops", Permissions: []string{"user.list"}},
		&Role{ID: 2, Name: "fin", Permissions: []string{"finance.report"}},
	)
	s := newRoleSvc(t, repo)
	rows, total, err := s.List(context.Background(), RoleListQuery{Limit: 10})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if total != 2 || len(rows) != 2 {
		t.Fatalf("total=%d len=%d，期望 2/2", total, len(rows))
	}
	if rows[0].ID != 1 || rows[1].ID != 2 {
		t.Fatalf("必须按 ID 升序：%+v", rows)
	}
}

// TestRoleListRepoFailureWrapped 仓储故障必须带上下文上抛（不得返回零值）。
func TestRoleListRepoFailureWrapped(t *testing.T) {
	repo := newMemRoles()
	repo.listErr = errors.New("db down")
	s := newRoleSvc(t, repo)
	if _, _, err := s.List(context.Background(), RoleListQuery{}); err == nil {
		t.Fatal("仓储故障必须上抛")
	}
}

// roleInput 构造一个最小的合法输入（table 驱动时逐行仍可覆写其它字段）。
func roleInput(name string, perms ...string) RoleInput {
	return RoleInput{Name: name, Permissions: perms}
}

// TestRoleCreateBuiltinNameRejected 内置角色名不可用于自定义角色。
func TestRoleCreateBuiltinNameRejected(t *testing.T) {
	cases := []string{"super_admin", "admin", "visitor", " super_admin "}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			repo := newMemRoles()
			s := newRoleSvc(t, repo)
			_, err := s.Create(context.Background(), roleInput(name, "user.list"), superOp())
			if err == nil {
				t.Fatalf("%q 是内置角色名，必须拒绝", name)
			}
			if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
				t.Fatalf("错误码不符：%v", err)
			}
			if len(repo.roles) != 0 {
				t.Fatal("拒绝时不得落库")
			}
		})
	}
}

// TestRoleCreateValidation 覆盖输入语法校验的所有分支。
func TestRoleCreateValidation(t *testing.T) {
	cases := []struct {
		name  string
		in    RoleInput
		field string
	}{
		{"空标识", roleInput("  ", "user.list"), "name"},
		{"标识超长", roleInput(strings.Repeat("a", maxRoleNameLen+1), "user.list"), "name"},
		{"说明超长", RoleInput{Name: "ops", Description: strings.Repeat("d", maxRoleDescriptionRunes+1),
			Permissions: []string{"user.list"}}, "description"},
		{"权限码非法", roleInput("ops", "Bad Code"), "permission_codes"},
		{"权限码重复", roleInput("ops", "user.list", "user.list"), "permission_codes"},
		{"权限码过多", roleInput("ops", manyCodes(maxRolePermissions+1)...), "permission_codes"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := newMemRoles()
			s := newRoleSvc(t, repo)
			_, err := s.Create(context.Background(), c.in, superOp())
			if err == nil {
				t.Fatal("必须拒绝")
			}
			e := errs.As(err)
			if e == nil {
				t.Fatalf("应为业务错误，实际 %v", err)
			}
			found := false
			for _, fe := range e.Fields {
				if fe.Field == c.field {
					found = true
				}
			}
			if !found {
				t.Fatalf("422 应定位到字段 %q，实际 %+v", c.field, e.Fields)
			}
			if len(repo.roles) != 0 {
				t.Fatal("拒绝时不得落库")
			}
		})
	}
}

// manyCodes 生成 n 个合法且互不相同的权限码。
func manyCodes(n int) []string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, "g"+itoa(i)+".a")
	}
	return out
}

// itoa 是 strconv.Itoa 的极简替代（避免为本文件多引一个 import）。
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

// TestRoleCreateWildcardConverged 通配符与其它权限码混写时收敛为单元素。
func TestRoleCreateWildcardConverged(t *testing.T) {
	repo := newMemRoles()
	s := newRoleSvc(t, repo)
	role, err := s.Create(context.Background(), roleInput("ops", "*", "user.list"), superOp())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !reflect.DeepEqual(role.Permissions, []string{"*"}) {
		t.Fatalf("通配符必须收敛为单元素，实际 %v", role.Permissions)
	}
}

// TestRoleCreateWildcardRequiresSuper 非超管不得授予 `*`。
func TestRoleCreateWildcardRequiresSuper(t *testing.T) {
	repo := newMemRoles()
	s := newRoleSvc(t, repo)
	_, err := s.Create(context.Background(), roleInput("ops", "*"),
		limitedOp("role.manage", "user.manage"))
	if err == nil {
		t.Fatal("非超管授予 * 必须拒绝")
	}
	if !errors.Is(err, ErrRolePermissionDenied) {
		t.Fatalf("应为 ErrRolePermissionDenied，实际 %v", err)
	}
	if len(repo.roles) != 0 {
		t.Fatal("拒绝时不得落库")
	}
}

// TestRoleCreateSubsetOnly 非超管只能授予自身已持有的权限子集。
func TestRoleCreateSubsetOnly(t *testing.T) {
	repo := newMemRoles()
	s := newRoleSvc(t, repo)
	_, err := s.Create(context.Background(),
		roleInput("ops", "user.list", "finance.withdraw"),
		limitedOp("user.list", "user.detail"))
	if err == nil {
		t.Fatal("授予自身未持有的权限必须拒绝")
	}
	if !errors.Is(err, ErrRolePermissionDenied) {
		t.Fatalf("应为 ErrRolePermissionDenied，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "finance.withdraw") {
		t.Fatalf("错误信息应点明越权的权限码，实际 %v", err)
	}

	// 子集必须放行。
	role, err := s.Create(context.Background(),
		roleInput("ok", "user.list"), limitedOp("user.list", "user.detail"))
	if err != nil {
		t.Fatalf("子集应放行：%v", err)
	}
	if role.Name != "ok" {
		t.Fatalf("name=%q", role.Name)
	}
}

// TestRoleCreateNameTaken 标识冲突必须返回哨兵（而非裸 500）。
func TestRoleCreateNameTaken(t *testing.T) {
	repo := newMemRoles(&Role{ID: 1, Name: "ops"})
	s := newRoleSvc(t, repo)
	_, err := s.Create(context.Background(), roleInput("ops", "user.list"), superOp())
	if !errors.Is(err, ErrRoleNameTaken) {
		t.Fatalf("应为 ErrRoleNameTaken，实际 %v", err)
	}
}

// TestRoleCreateNameExistsFailure 预检故障必须上抛，不得当成「不存在」放行。
func TestRoleCreateNameExistsFailure(t *testing.T) {
	repo := newMemRoles()
	repo.nameErr = errors.New("db down")
	s := newRoleSvc(t, repo)
	if _, err := s.Create(context.Background(), roleInput("ops"), superOp()); err == nil {
		t.Fatal("预检故障必须上抛")
	}
}

// TestRoleCreatePreservesPermissionOrder 权限码必须原序保存（契约要求原序返回）。
func TestRoleCreatePreservesPermissionOrder(t *testing.T) {
	repo := newMemRoles()
	s := newRoleSvc(t, repo)
	perms := []string{"ticket.manage", "user.list", "finance.report"}
	role, err := s.Create(context.Background(), roleInput("ops", perms...), superOp())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !reflect.DeepEqual(role.Permissions, perms) {
		t.Fatalf("顺序被改动：%v → %v", perms, role.Permissions)
	}
}

// TestRoleUpdateLockedBuiltin 内置角色不可编辑。
func TestRoleUpdateLockedBuiltin(t *testing.T) {
	for _, name := range []string{"super_admin", "admin", "visitor"} {
		repo := newMemRoles(&Role{ID: 1, Name: name, Permissions: []string{"x.y"}})
		s := newRoleSvc(t, repo)
		_, err := s.Update(context.Background(), 1, roleInput("changed"), superOp())
		if !errors.Is(err, ErrRoleLocked) {
			t.Fatalf("%s 必须返回 ErrRoleLocked，实际 %v", name, err)
		}
	}
}

// TestRoleUpdateNotFound 不存在的角色返回 ErrRoleNotFound。
func TestRoleUpdateNotFound(t *testing.T) {
	s := newRoleSvc(t, newMemRoles())
	if _, err := s.Update(context.Background(), 99, roleInput("x"), superOp()); !errors.Is(err, ErrRoleNotFound) {
		t.Fatalf("应为 ErrRoleNotFound，实际 %v", err)
	}
}

// TestRoleUpdateCannotRenameToBuiltin 自定义角色不得改名为内置名。
func TestRoleUpdateCannotRenameToBuiltin(t *testing.T) {
	repo := newMemRoles(&Role{ID: 1, Name: "ops", Permissions: []string{"user.list"}})
	s := newRoleSvc(t, repo)
	_, err := s.Update(context.Background(), 1, roleInput("admin"), superOp())
	if err == nil {
		t.Fatal("改名为内置名必须拒绝")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("应为 422 业务错误，实际 %v", err)
	}
}

// TestRoleUpdateCannotDropWildcard 已有 `*` 的角色不能失去它。
func TestRoleUpdateCannotDropWildcard(t *testing.T) {
	repo := newMemRoles(&Role{ID: 1, Name: "rootops", Permissions: []string{"*"}})
	s := newRoleSvc(t, repo)
	_, err := s.Update(context.Background(), 1, roleInput("rootops", "user.list"), superOp())
	if err == nil {
		t.Fatal("移除 * 必须拒绝")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("应为 422，实际 %v", err)
	}

	// 保留 * 是允许的（同时会被收敛成单元素）。
	role, err := s.Update(context.Background(), 1, roleInput("rootops", "*", "user.list"), superOp())
	if err != nil {
		t.Fatalf("保留 * 应放行：%v", err)
	}
	if !reflect.DeepEqual(role.Permissions, []string{"*"}) {
		t.Fatalf("通配符应被收敛：%v", role.Permissions)
	}
}

// TestRoleUpdateNameTaken 改名撞名返回 ErrRoleNameTaken。
func TestRoleUpdateNameTaken(t *testing.T) {
	repo := newMemRoles(
		&Role{ID: 1, Name: "ops", Permissions: []string{"user.list"}},
		&Role{ID: 2, Name: "fin", Permissions: []string{"finance.report"}},
	)
	s := newRoleSvc(t, repo)
	_, err := s.Update(context.Background(), 1, roleInput("fin", "user.list"), superOp())
	if !errors.Is(err, ErrRoleNameTaken) {
		t.Fatalf("应为 ErrRoleNameTaken，实际 %v", err)
	}
}

// TestRoleUpdateSameNameAllowed 不改名时不应触发唯一性预检（否则必然自撞）。
func TestRoleUpdateSameNameAllowed(t *testing.T) {
	repo := newMemRoles(&Role{ID: 1, Name: "ops", Permissions: []string{"user.list"}})
	s := newRoleSvc(t, repo)
	role, err := s.Update(context.Background(), 1, roleInput("ops", "user.list", "user.detail"), superOp())
	if err != nil {
		t.Fatalf("同名更新应放行：%v", err)
	}
	if len(role.Permissions) != 2 {
		t.Fatalf("权限应更新：%v", role.Permissions)
	}
}

// TestRoleUpdateSubsetOnly 非超管改角色同样受「只能授予自身已持有权限」约束。
func TestRoleUpdateSubsetOnly(t *testing.T) {
	repo := newMemRoles(&Role{ID: 1, Name: "ops", Permissions: []string{"user.list"}})
	s := newRoleSvc(t, repo)
	_, err := s.Update(context.Background(), 1,
		roleInput("ops", "user.list", "database.manage"), limitedOp("user.list"))
	if !errors.Is(err, ErrRolePermissionDenied) {
		t.Fatalf("应为 ErrRolePermissionDenied，实际 %v", err)
	}
}

// TestRoleDeleteLockedBuiltin 内置角色不可删除。
func TestRoleDeleteLockedBuiltin(t *testing.T) {
	for _, name := range []string{"super_admin", "admin", "visitor"} {
		repo := newMemRoles(&Role{ID: 1, Name: name})
		s := newRoleSvc(t, repo)
		if err := s.Delete(context.Background(), 1); !errors.Is(err, ErrRoleLocked) {
			t.Fatalf("%s 必须返回 ErrRoleLocked，实际 %v", name, err)
		}
		if len(repo.roles) != 1 {
			t.Fatal("拒绝时不得删除")
		}
	}
}

// TestRoleDeleteInUse 仍有人使用的角色不可删除（409 语义）。
func TestRoleDeleteInUse(t *testing.T) {
	repo := newMemRoles(&Role{ID: 1, Name: "ops", StaffCount: 2})
	s := newRoleSvc(t, repo)
	if err := s.Delete(context.Background(), 1); !errors.Is(err, ErrRoleInUse) {
		t.Fatalf("应为 ErrRoleInUse，实际 %v", err)
	}
	if len(repo.roles) != 1 {
		t.Fatal("拒绝时不得删除")
	}
}

// TestRoleDeleteSuccess 空角色可以删除（域层语义；HTTP 层的 204 见 role_http_test.go）。
func TestRoleDeleteSuccess(t *testing.T) {
	repo := newMemRoles(&Role{ID: 1, Name: "ops"})
	s := newRoleSvc(t, repo)
	if err := s.Delete(context.Background(), 1); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(repo.roles) != 0 {
		t.Fatal("应已删除")
	}
}

// TestRoleDeleteNotFound 不存在的角色返回 ErrRoleNotFound。
func TestRoleDeleteNotFound(t *testing.T) {
	s := newRoleSvc(t, newMemRoles())
	if err := s.Delete(context.Background(), 42); !errors.Is(err, ErrRoleNotFound) {
		t.Fatalf("应为 ErrRoleNotFound，实际 %v", err)
	}
}

// TestRoleDeleteZeroID 0 号 ID 在入口处 422（不落到仓储）。
func TestRoleDeleteZeroID(t *testing.T) {
	s := newRoleSvc(t, newMemRoles())
	if err := s.Delete(context.Background(), 0); err == nil {
		t.Fatal("ID 为 0 必须 422")
	}
}

// TestRoleCopy 复制角色：权限原样搬、名字用调用方给的。
func TestRoleCopy(t *testing.T) {
	repo := newMemRoles(&Role{ID: 1, Name: "ops", Description: "运维",
		Permissions: []string{"user.list", "ticket.reply"}})
	s := newRoleSvc(t, repo)
	role, err := s.Copy(context.Background(), 1, "ops_copy", superOp())
	if err != nil {
		t.Fatalf("Copy: %v", err)
	}
	if role.Name != "ops_copy" {
		t.Fatalf("name=%q", role.Name)
	}
	if !reflect.DeepEqual(role.Permissions, []string{"user.list", "ticket.reply"}) {
		t.Fatalf("权限未原样复制：%v", role.Permissions)
	}
	if role.Description != "运维" {
		t.Fatalf("description 应继承源角色：%q", role.Description)
	}
	if role.ID == 1 {
		t.Fatal("副本必须是新行")
	}
}

// TestRoleCopyFromBuiltin 可以从内置角色复制（正规定制路径）。
func TestRoleCopyFromBuiltin(t *testing.T) {
	repo := newMemRoles(&Role{ID: 1, Name: "admin", Permissions: []string{"user.manage"}})
	s := newRoleSvc(t, repo)
	role, err := s.Copy(context.Background(), 1, "admin_lite", superOp())
	if err != nil {
		t.Fatalf("从内置角色复制应放行：%v", err)
	}
	if role.IsSystem() {
		t.Fatal("副本不得被当成内置角色")
	}
	if role.Description != "admin 副本" {
		t.Fatalf("源无 description 时应生成默认说明，实际 %q", role.Description)
	}
}

// TestRoleCopyToBuiltinNameRejected 副本名不能是内置名。
func TestRoleCopyToBuiltinNameRejected(t *testing.T) {
	repo := newMemRoles(&Role{ID: 1, Name: "ops", Permissions: []string{"user.list"}})
	s := newRoleSvc(t, repo)
	if _, err := s.Copy(context.Background(), 1, "admin", superOp()); err == nil {
		t.Fatal("副本名为内置名必须拒绝")
	}
}

// TestRoleCopyRequiresGrantable 复制高权限角色同样受「只能授予自身已持有权限」约束。
func TestRoleCopyRequiresGrantable(t *testing.T) {
	repo := newMemRoles(&Role{ID: 1, Name: "rootops", Permissions: []string{"*"}})
	s := newRoleSvc(t, repo)
	_, err := s.Copy(context.Background(), 1, "rootops_copy", limitedOp("role.manage"))
	if !errors.Is(err, ErrRolePermissionDenied) {
		t.Fatalf("非超管复制超管角色必须拒绝，实际 %v", err)
	}
}

// TestRoleCopyNameTaken 副本名冲突返回 ErrRoleNameTaken（不自动加后缀）。
func TestRoleCopyNameTaken(t *testing.T) {
	repo := newMemRoles(
		&Role{ID: 1, Name: "ops"},
		&Role{ID: 2, Name: "ops_copy"},
	)
	s := newRoleSvc(t, repo)
	_, err := s.Copy(context.Background(), 1, "ops_copy", superOp())
	if !errors.Is(err, ErrRoleNameTaken) {
		t.Fatalf("应为 ErrRoleNameTaken，实际 %v", err)
	}
}

// TestRoleCopySourceNotFound 源角色不存在返回 ErrRoleNotFound。
func TestRoleCopySourceNotFound(t *testing.T) {
	s := newRoleSvc(t, newMemRoles())
	if _, err := s.Copy(context.Background(), 9, "x", superOp()); !errors.Is(err, ErrRoleNotFound) {
		t.Fatalf("应为 ErrRoleNotFound，实际 %v", err)
	}
}

// TestRoleZeroIDGuards Update / Copy 的 0 号 ID 必须在入口处 422（不落到仓储）。
//
// Delete 的同类用例见 TestRoleDeleteZeroID；三条路径共用同一个「ID 必须为正」
// 的口径，缺一条就会让 0 号 ID 以「仓储查不到」的形式变成 404——
// 那是把一个明显的调用方错误伪装成资源不存在。
func TestRoleZeroIDGuards(t *testing.T) {
	s := newRoleSvc(t, newMemRoles())
	if _, err := s.Update(context.Background(), 0, roleInput("x"), superOp()); err == nil {
		t.Fatal("Update 的 0 号 ID 必须 422")
	} else if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("Update 0 号 ID 应为 422 业务错误，实际 %v", err)
	}
	if _, err := s.Copy(context.Background(), 0, "x", superOp()); err == nil {
		t.Fatal("Copy 的 0 号 ID 必须 422")
	} else if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("Copy 0 号 ID 应为 422 业务错误，实际 %v", err)
	}
}

// TestRoleGetRepoFailureWrapped Get 的仓储故障必须带上下文上抛（不得返回 nil, nil）。
//
// 返回 `nil, nil` 会让 handler 在解引用 DTO 时 panic——那是「数据库故障」
// 伪装成「服务端崩溃」，排查方向完全相反。
func TestRoleGetRepoFailureWrapped(t *testing.T) {
	repo := newMemRoles(&Role{ID: 1, Name: "ops"})
	repo.getErr = errors.New("db down")
	s := newRoleSvc(t, repo)
	role, err := s.Get(context.Background(), 1)
	if err == nil {
		t.Fatal("仓储故障必须上抛")
	}
	if role != nil {
		t.Fatalf("故障时不得返回半成品角色：%+v", role)
	}
}

// TestRoleWriteRepoFailures Create / Update / Delete / Copy 的写库故障必须上抛。
//
// 四条写路径都必须让故障穿透到 HTTP 层的 500：任何一条把错误吞掉，
// 都会表现成「接口返回成功但数据没变」——这类缺陷在客户端完全不可观测。
func TestRoleWriteRepoFailures(t *testing.T) {
	boom := errors.New("db down")

	t.Run("Create", func(t *testing.T) {
		repo := newMemRoles()
		repo.saveErr = boom
		s := newRoleSvc(t, repo)
		if _, err := s.Create(context.Background(), roleInput("ops", "user.list"), superOp()); !errors.Is(err, boom) {
			t.Fatalf("err = %v，期望原始故障", err)
		}
	})
	t.Run("Update", func(t *testing.T) {
		repo := newMemRoles(&Role{ID: 1, Name: "ops", Permissions: []string{"user.list"}})
		repo.saveErr = boom
		s := newRoleSvc(t, repo)
		if _, err := s.Update(context.Background(), 1, roleInput("ops", "user.list"), superOp()); !errors.Is(err, boom) {
			t.Fatalf("err = %v，期望原始故障", err)
		}
	})
	t.Run("Delete", func(t *testing.T) {
		repo := newMemRoles(&Role{ID: 1, Name: "ops"})
		repo.delErr = boom
		s := newRoleSvc(t, repo)
		if err := s.Delete(context.Background(), 1); !errors.Is(err, boom) {
			t.Fatalf("err = %v，期望原始故障", err)
		}
		if len(repo.roles) != 1 {
			t.Fatal("写库失败后内存替身也不应删除（对齐真实库回滚语义）")
		}
	})
	t.Run("Copy", func(t *testing.T) {
		repo := newMemRoles(&Role{ID: 1, Name: "ops", Permissions: []string{"user.list"}})
		repo.saveErr = boom
		s := newRoleSvc(t, repo)
		if _, err := s.Copy(context.Background(), 1, "ops_copy", superOp()); !errors.Is(err, boom) {
			t.Fatalf("err = %v，期望原始故障", err)
		}
	})
}

// TestRoleCopyNameExistsFailure 副本名预检故障必须上抛（不得当成「未被占用」）。
func TestRoleCopyNameExistsFailure(t *testing.T) {
	repo := newMemRoles(&Role{ID: 1, Name: "ops"})
	repo.nameErr = errors.New("db down")
	s := newRoleSvc(t, repo)
	if _, err := s.Copy(context.Background(), 1, "ops_copy", superOp()); err == nil {
		t.Fatal("预检故障必须上抛")
	}
}

// TestRoleCreateEmptyPermissions 空权限集是合法角色（`[]` 不是错误）。
//
// 把「没有权限」判成非法会逼着运营给每个新角色先塞一个占位权限，
// 而那些占位权限会真的进令牌。
func TestRoleCreateEmptyPermissions(t *testing.T) {
	repo := newMemRoles()
	s := newRoleSvc(t, repo)
	role, err := s.Create(context.Background(), RoleInput{Name: "ops", Permissions: []string{}}, superOp())
	if err != nil {
		t.Fatalf("空权限集应放行：%v", err)
	}
	if role.Permissions == nil || len(role.Permissions) != 0 {
		t.Fatalf("空权限集应保存为空数组，实际 %v", role.Permissions)
	}
}

// TestRoleIsSystem 内置名判定（trim 后比较）。
func TestRoleIsSystem(t *testing.T) {
	cases := map[string]bool{
		"super_admin":      true,
		"admin":            true,
		"visitor":          true,
		" admin ":          true,
		"super_admin_copy": false,
		"custom":           false,
		"":                 false,
	}
	for name, want := range cases {
		if got := (&Role{Name: name}).IsSystem(); got != want {
			t.Errorf("IsSystem(%q) = %v，期望 %v", name, got, want)
		}
	}
}

// TestBuiltinRoleLabel 内置名 → 展示名；非内置名回空串。
func TestBuiltinRoleLabel(t *testing.T) {
	if got := BuiltinRoleLabel("admin"); got != "普通管理员" {
		t.Fatalf("admin 的展示名 = %q", got)
	}
	if got := BuiltinRoleLabel("custom"); got != "" {
		t.Fatalf("非内置名应回空串，实际 %q", got)
	}
}

// TestRoleGetPassthrough 补充端点用的 Get 透传（含 0 号 ID 拒绝）。
func TestRoleGetPassthrough(t *testing.T) {
	repo := newMemRoles(&Role{ID: 1, Name: "ops"})
	s := newRoleSvc(t, repo)
	role, err := s.Get(context.Background(), 1)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if role.Name != "ops" {
		t.Fatalf("name=%q", role.Name)
	}
	if _, err := s.Get(context.Background(), 0); err == nil {
		t.Fatal("ID 为 0 必须 422")
	}
}

// TestRoleClockOption 时钟选项必须真的生效（否则「创建时间」不可测）。
func TestRoleClockOption(t *testing.T) {
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	s := newRoleSvc(t, newMemRoles(), WithRoleClock(func() time.Time { return fixed }))
	if s.clock().UTC() != fixed {
		t.Fatalf("时钟选项未生效：%v", s.clock())
	}
	if _, err := NewRoleService(newMemRoles(), WithRoleClock(nil)); err == nil {
		t.Fatal("nil 时钟必须拒绝")
	}
}

// TestOperatorScopes 覆盖 Has / IsSuper。
func TestOperatorScopes(t *testing.T) {
	if (OperatorScopes{}).IsSuper() {
		t.Fatal("空快照不得是超管（fail-closed）")
	}
	if !superOp().Has("*") || !superOp().IsSuper() {
		t.Fatal("superOp 应持有 *")
	}
	if limitedOp("a.b").Has("c.d") {
		t.Fatal("不应持有未授予的码")
	}
}
