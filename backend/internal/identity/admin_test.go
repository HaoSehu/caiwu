package identity

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// memAdmins 是 AdminRepository 的内存实现。
type memAdmins struct {
	admins map[uint64]*AdminUser
	byName map[string]*AdminUser
	roles  map[uint64]*AdminRole
	// bindings 是「管理员 → 关联表角色 ID 列表」
	bindings map[uint64][]uint64
	logs     []AdminLoginLog
	getErr   error
	findErr  error
	roleErr  error
	// roleByIDErr 只影响 RoleByID，用于驱动「主角色读取失败」这一条分支
	// （RolesByAdmin 成功返回空、随后回落读主角色时才可达）
	roleByIDErr error
	logErr      error
	statusErr   error
	recorded    bool
}

func newMemAdmins(admins ...*AdminUser) *memAdmins {
	m := &memAdmins{
		admins:   map[uint64]*AdminUser{},
		byName:   map[string]*AdminUser{},
		roles:    map[uint64]*AdminRole{},
		bindings: map[uint64][]uint64{},
	}
	for _, a := range admins {
		c := *a
		m.admins[a.ID] = &c
		m.byName[a.Username] = &c
	}
	return m
}

func (m *memAdmins) FindByUsername(_ context.Context, username string) (*AdminUser, error) {
	if m.findErr != nil {
		return nil, m.findErr
	}
	a, ok := m.byName[username]
	if !ok {
		return nil, ErrAdminNotFound
	}
	c := *a
	return &c, nil
}

func (m *memAdmins) Get(_ context.Context, id uint64) (*AdminUser, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	a, ok := m.admins[id]
	if !ok {
		return nil, ErrAdminNotFound
	}
	c := *a
	return &c, nil
}

func (m *memAdmins) RoleByID(_ context.Context, roleID uint64) (*AdminRole, error) {
	if m.roleByIDErr != nil {
		return nil, m.roleByIDErr
	}
	if m.roleErr != nil {
		return nil, m.roleErr
	}
	r, ok := m.roles[roleID]
	if !ok {
		return nil, ErrRoleNotFound
	}
	c := *r
	c.Permissions = append([]string(nil), r.Permissions...)
	return &c, nil
}

func (m *memAdmins) RolesByAdmin(_ context.Context, adminUserID uint64) ([]AdminRole, error) {
	if m.roleErr != nil {
		return nil, m.roleErr
	}
	out := make([]AdminRole, 0)
	for _, id := range m.bindings[adminUserID] {
		if r, ok := m.roles[id]; ok {
			c := *r
			c.Permissions = append([]string(nil), r.Permissions...)
			out = append(out, c)
		}
	}
	return out, nil
}

func (m *memAdmins) AppendLoginLog(_ context.Context, log *AdminLoginLog) error {
	if m.logErr != nil {
		return m.logErr
	}
	m.logs = append(m.logs, *log)
	return nil
}

func (m *memAdmins) UpdateStatus(_ context.Context, id uint64, status AdminStatus) (int64, error) {
	if m.statusErr != nil {
		return 0, m.statusErr
	}
	a, ok := m.admins[id]
	if !ok {
		return 0, nil
	}
	a.Status = status
	return 1, nil
}

func (m *memAdmins) RecordLogin(_ context.Context, _ uint64, _ string, _ time.Time) error {
	m.recorded = true
	return nil
}

func testAdmin(id uint64, username, hash string, status AdminStatus) *AdminUser {
	return &AdminUser{
		ID: id, Username: username, PasswordHash: hash, RoleID: 1,
		Nickname: "nick", Status: status, CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
}

func testRole(id uint64, name string, perms ...string) *AdminRole {
	return &AdminRole{ID: id, Name: name, Label: "显示 " + name, Permissions: perms}
}

func newAdminSvc(t *testing.T, repo AdminRepository, rev SessionRevoker) *AdminService {
	t.Helper()
	s, err := NewAdminService(repo, realVerifier(t), rev)
	if err != nil {
		t.Fatalf("NewAdminService: %v", err)
	}
	return s
}

// TestNewAdminServiceFailClosed 覆盖 nil 依赖。
func TestNewAdminServiceFailClosed(t *testing.T) {
	v := realVerifier(t)
	rev := &memRevoker{}
	repo := newMemAdmins()
	if _, err := NewAdminService(nil, v, rev); err == nil {
		t.Fatal("nil repo 必须拒绝")
	}
	if _, err := NewAdminService(repo, nil, rev); err == nil {
		t.Fatal("nil 口令校验器必须拒绝")
	}
	if _, err := NewAdminService(repo, v, nil); err == nil {
		t.Fatal("nil 吊销器必须拒绝")
	}
	if _, err := NewAdminService(repo, v, rev, WithAdminClock(nil)); err == nil {
		t.Fatal("nil 时钟必须拒绝")
	}
}

// TestAdminLoginSuccess 成功登录汇总多角色权限并写审计。
func TestAdminLoginSuccess(t *testing.T) {
	hash := testHash(t, "adminpass1")
	repo := newMemAdmins(testAdmin(1, "alice", hash, AdminEnabled))
	repo.roles[1] = testRole(1, "ops", "invoice:read", "user.manage")
	repo.roles[2] = testRole(2, "fin", "invoice:read", "finance.withdraw.review")
	repo.bindings[1] = []uint64{1, 2}
	s := newAdminSvc(t, repo, &memRevoker{})

	res, err := s.Login(context.Background(), "alice", []byte("adminpass1"), LoginEnv{ClientIP: "10.0.0.1"})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	want := []string{"invoice:read", "user.manage", "finance.withdraw.review"}
	if len(res.Scopes) != len(want) {
		t.Fatalf("scope 并集去重错误：%v", res.Scopes)
	}
	for i := range want {
		if res.Scopes[i] != want[i] {
			t.Fatalf("scope 顺序必须稳定（首次出现序）：%v", res.Scopes)
		}
	}
	if !res.HasPermission("user.manage") || res.HasPermission("user.login_as") || res.HasPermission("") {
		t.Fatal("HasPermission 判定错误")
	}
	if len(repo.logs) != 1 || repo.logs[0].Status != LoginSuccess || repo.logs[0].FailureReason != FailureNone {
		t.Fatalf("成功登录必须写一条成功审计：%+v", repo.logs)
	}
	if repo.logs[0].RoleName != "显示 ops" {
		t.Fatalf("审计应记录角色显示名快照，得到 %q", repo.logs[0].RoleName)
	}
	if !repo.recorded {
		t.Fatal("应写最近登录")
	}
}

// TestAdminLoginFallbackToPrimaryRole 关联表为空时回落到主角色。
func TestAdminLoginFallbackToPrimaryRole(t *testing.T) {
	hash := testHash(t, "adminpass1")
	repo := newMemAdmins(testAdmin(2, "bob", hash, AdminEnabled))
	repo.roles[1] = testRole(1, "ops", "user.manage")
	// 不设置 bindings：模拟存量管理员只有 role_id
	s := newAdminSvc(t, repo, &memRevoker{})
	res, err := s.Login(context.Background(), "bob", []byte("adminpass1"), LoginEnv{})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if len(res.Roles) != 1 || res.Roles[0].ID != 1 {
		t.Fatalf("应回落到主角色 1，得到 %+v", res.Roles)
	}
	if !res.HasPermission("user.manage") {
		t.Fatal("主角色权限应生效")
	}
}

// TestAdminLoginPrimaryRoleMissingReportsInternal 主角色不存在属于数据缺陷。
func TestAdminLoginPrimaryRoleMissingReportsInternal(t *testing.T) {
	hash := testHash(t, "adminpass1")
	repo := newMemAdmins(testAdmin(3, "carol", hash, AdminEnabled))
	s := newAdminSvc(t, repo, &memRevoker{})
	_, err := s.Login(context.Background(), "carol", []byte("adminpass1"), LoginEnv{})
	if got := errs.As(err); got == nil || got.Code != errs.CodePLTInternal {
		t.Fatalf("主角色不存在应报 PLT_INTERNAL，得到 %v", err)
	}
}

// TestAdminLoginPrimaryRoleGenericReadError 主角色读取的**非 NotFound** 故障
// 必须原样上报（NotFound 走「数据完整性缺陷」另一条分支，两者不可混）。
func TestAdminLoginPrimaryRoleGenericReadError(t *testing.T) {
	hash := testHash(t, "adminpass1")
	repo := newMemAdmins(testAdmin(4, "dora", hash, AdminEnabled))
	repo.roleByIDErr = errors.New("role db down")
	s := newAdminSvc(t, repo, &memRevoker{})
	_, err := s.Login(context.Background(), "dora", []byte("adminpass1"), LoginEnv{})
	if err == nil {
		t.Fatal("主角色读取故障必须报错")
	}
	if !strings.Contains(err.Error(), "role db down") {
		t.Fatalf("应保留内部原因：%v", err)
	}
}

// TestAdminLoginRejections 覆盖拒绝路径，并断言审计必写。
func TestAdminLoginRejections(t *testing.T) {
	hash := testHash(t, "adminpass1")
	repo := newMemAdmins(
		testAdmin(10, "right-name", hash, AdminEnabled),
		testAdmin(11, "disabled", hash, AdminDisabled),
	)
	repo.roles[1] = testRole(1, "ops", "user.manage")
	s := newAdminSvc(t, repo, &memRevoker{})

	tests := []struct {
		name       string
		username   string
		plain      string
		wantCode   errs.Code
		wantReason FailureReason
	}{
		{"口令错", "right-name", "wrong", errs.CodeIDNUnauthenticated, FailureInvalidCredentials},
		{"账号不存在", "ghost", "adminpass1", errs.CodeIDNUnauthenticated, FailureInvalidCredentials},
		{"禁用且口令正确", "disabled", "adminpass1", errs.CodeIDNAccountDisabled, FailureAccountDisabled},
		// 禁用但口令错：必须仍归为 invalid_credentials，否则审计表本身
		// 就成了「这个账号存在」的答案表
		{"禁用且口令错", "disabled", "wrong", errs.CodeIDNUnauthenticated, FailureInvalidCredentials},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			before := len(repo.logs)
			_, err := s.Login(context.Background(), tc.username, []byte(tc.plain), LoginEnv{})
			got := errs.As(err)
			if got == nil || got.Code != tc.wantCode {
				t.Fatalf("期望 %s，得到 %v", tc.wantCode, err)
			}
			if len(repo.logs) != before+1 {
				t.Fatalf("每次登录尝试必须写一条审计，现有 %d 条", len(repo.logs)-before)
			}
			last := repo.logs[len(repo.logs)-1]
			if last.FailureReason != tc.wantReason {
				t.Fatalf("审计失败原因应为 %q，得到 %q", tc.wantReason, last.FailureReason)
			}
			if tc.username == "ghost" && last.AdminUserID != nil {
				t.Fatal("未知账号的审计行 admin_user_id 必须为 NULL")
			}
			if tc.username != "ghost" && (last.AdminUserID == nil || *last.AdminUserID != 10 && *last.AdminUserID != 11) {
				t.Fatalf("已知账号的审计行必须带 ID：%+v", last)
			}
		})
	}
}

// TestAdminLoginEmptyUsername 空账号拒绝且不写审计（不存在「尝试」可言）。
func TestAdminLoginEmptyUsername(t *testing.T) {
	s := newAdminSvc(t, newMemAdmins(), &memRevoker{})
	if _, err := s.Login(context.Background(), "   ", []byte("x"), LoginEnv{}); err == nil {
		t.Fatal("空账号必须拒绝")
	}
}

// TestAdminLoginAuditFailureBlocksLogin 审计写失败必须阻断登录。
func TestAdminLoginAuditFailureBlocksLogin(t *testing.T) {
	hash := testHash(t, "adminpass1")
	repo := newMemAdmins(testAdmin(20, "dave", hash, AdminEnabled))
	repo.roles[1] = testRole(1, "ops", "user.manage")
	repo.bindings[20] = []uint64{1}
	repo.logErr = errors.New("audit table down")
	s := newAdminSvc(t, repo, &memRevoker{})
	_, err := s.Login(context.Background(), "dave", []byte("adminpass1"), LoginEnv{})
	if err == nil {
		t.Fatal("无法留痕的管理员登录必须失败")
	}
	if !strings.Contains(err.Error(), "audit table down") {
		t.Fatalf("应保留内部原因：%v", err)
	}
}

// TestAdminLoginRoleReadError 角色读取故障 → 内部错误。
func TestAdminLoginRoleReadError(t *testing.T) {
	hash := testHash(t, "adminpass1")
	repo := newMemAdmins(testAdmin(21, "erin", hash, AdminEnabled))
	repo.roleErr = errors.New("role read failed")
	s := newAdminSvc(t, repo, &memRevoker{})
	if _, err := s.Login(context.Background(), "erin", []byte("adminpass1"), LoginEnv{}); err == nil {
		t.Fatal("角色读取失败必须报错")
	}
}

// TestMergeScopesRejectsCorruptRole 损坏的角色行不得悄悄贡献权限。
func TestMergeScopesRejectsCorruptRole(t *testing.T) {
	bad := AdminRole{ID: 1, Name: "x", Permissions: []string{"Bad Code"}}
	if _, err := mergeScopes([]AdminRole{bad}); err == nil {
		t.Fatal("非法权限码必须拒绝")
	}
	if _, err := PromoteScopes([]AdminRole{*testRole(1, "ok", "a.b")}); err != nil {
		t.Fatalf("PromoteScopes 应成功：%v", err)
	}
	empty, err := mergeScopes(nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("空角色集合应返回空切片：%v %v", empty, err)
	}
}

// TestMergeScopesAcceptsSuperAdminWildcard 锁定超管 `*` 能通过角色校验。
//
// 旧库超管角色权限是 ["*"]；若 AdminRole.Validate 用格式正则拒绝 `*`，
// mergeScopes 会在登录时失败，导致超管无法登录。这是 C-7 的关键回归点。
func TestMergeScopesAcceptsSuperAdminWildcard(t *testing.T) {
	super := AdminRole{ID: 1, Name: "super_admin", Permissions: []string{superAdminPermissionCode}}
	scopes, err := mergeScopes([]AdminRole{super})
	if err != nil {
		t.Fatalf("超管 * 角色应通过校验：%v", err)
	}
	if len(scopes) != 1 || scopes[0] != superAdminPermissionCode {
		t.Fatalf("超管 scopes 应为 [*]，实际 %v", scopes)
	}
	// ValidatePermissionCode 本身仍拒绝 `*`（格式校验的职责），只有角色校验放行。
	if err := ValidatePermissionCode(superAdminPermissionCode); err == nil {
		t.Fatal("ValidatePermissionCode 应拒绝 *（仅 AdminRole.Validate 放行）")
	}
}

// TestRequireAdminPermission 覆盖权限判定的全部拒绝路径。
func TestRequireAdminPermission(t *testing.T) {
	repo := newMemAdmins(
		testAdmin(30, "frank", "h", AdminEnabled),
		testAdmin(31, "grant", "h", AdminDisabled),
	)
	repo.roles[1] = testRole(1, "ops", "user.manage")
	repo.bindings[30] = []uint64{1}
	s := newAdminSvc(t, repo, &memRevoker{})

	if err := s.RequireAdminPermission(context.Background(), 30, "user.manage"); err != nil {
		t.Fatalf("有权限时应放行：%v", err)
	}
	cases := []struct {
		name string
		id   uint64
		code string
		want errs.Code
	}{
		{"无该权限", 30, "finance.withdraw.review", errs.CodeIDNForbidden},
		{"管理员不存在", 99, "user.manage", errs.CodeIDNForbidden},
		{"管理员禁用", 31, "user.manage", errs.CodeIDNAccountDisabled},
		{"空权限码", 30, "", errs.CodePLTValidationFailed},
		{"权限码格式非法", 30, "BAD CODE", errs.CodePLTValidationFailed},
		{"未认证", 0, "user.manage", errs.CodeIDNUnauthenticated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := s.RequireAdminPermission(context.Background(), tc.id, tc.code)
			got := errs.As(err)
			if got == nil || got.Code != tc.want {
				t.Fatalf("期望 %s，得到 %v", tc.want, err)
			}
		})
	}
	var zero *AdminService
	if err := zero.RequireAdminPermission(context.Background(), 1, "a.b"); err == nil {
		t.Fatal("零值服务必须返回内部错误")
	}
}

// TestRequireAdminPermissionNoRoles 无角色绑定 = 拒绝（不是默认放行）。
func TestRequireAdminPermissionNoRoles(t *testing.T) {
	repo := newMemAdmins(testAdmin(32, "holly", "h", AdminEnabled))
	s := newAdminSvc(t, repo, &memRevoker{})
	err := s.RequireAdminPermission(context.Background(), 32, "user.manage")
	if got := errs.As(err); got == nil || got.Code != errs.CodeIDNForbidden {
		t.Fatalf("无角色必须拒绝，得到 %v", err)
	}
}

// TestAdminDisableAndRevoke 覆盖禁用原语与吊销入口。
func TestAdminDisableAndRevoke(t *testing.T) {
	repo := newMemAdmins(testAdmin(1, "alice", "h", AdminEnabled), testAdmin(2, "bob", "h", AdminEnabled))
	rev := &memRevoker{}
	s := newAdminSvc(t, repo, rev)

	if err := s.DisableAdmin(context.Background(), 1); err != nil {
		t.Fatalf("DisableAdmin: %v", err)
	}
	if repo.admins[1].Status != AdminDisabled {
		t.Fatal("状态应已落库为禁用")
	}
	if len(rev.calls) != 1 || rev.calls[0] != "admin/1" {
		t.Fatalf("禁用必须吊销 admin/1 的全部会话，实际 %v", rev.calls)
	}

	// 禁用后登录：口令正确 → 403 + 审计 account_disabled
	repo.admins[2].Status = AdminEnabled
	repo.roles[1] = testRole(1, "ops", "user.manage")
	hash := testHash(t, "adminpass1")
	repo.admins[1].PasswordHash = hash
	repo.admins[1].RoleID = 1
	repo.bindings[1] = []uint64{1}
	if _, err := s.Login(context.Background(), "alice", []byte("adminpass1"), LoginEnv{}); err == nil {
		t.Fatal("已禁用管理员必须拒绝登录")
	} else if errs.As(err).Code != errs.CodeIDNAccountDisabled {
		t.Fatalf("应返回 IDN_ACCOUNT_DISABLED，得到 %v", err)
	}

	if err := s.RevokeAllSessions(context.Background(), 1); err != nil {
		t.Fatalf("RevokeAllSessions: %v", err)
	}
	if len(rev.calls) != 2 {
		t.Fatalf("应再吊销一次，实际 %v", rev.calls)
	}
	if err := s.RevokeAllSessions(context.Background(), 0); err == nil {
		t.Fatal("ID 为 0 必须拒绝")
	}
	rev.err = errors.New("redis down")
	if err := s.RevokeAllSessions(context.Background(), 1); err == nil {
		t.Fatal("吊销失败必须报错")
	}
}

// TestAdminDisableRejections 覆盖禁用管理员的拒绝路径。
func TestAdminDisableRejections(t *testing.T) {
	repo := newMemAdmins(testAdmin(1, "alice", "h", AdminEnabled))
	rev := &memRevoker{}
	s := newAdminSvc(t, repo, rev)
	ctx := context.Background()

	if err := s.DisableAdmin(ctx, 0); err == nil {
		t.Fatal("ID 为 0 必须拒绝")
	} else if errs.As(err).Code != errs.CodePLTValidationFailed {
		t.Fatalf("应返回 PLT_VALIDATION_FAILED，得到 %v", err)
	}
	if err := s.DisableAdmin(ctx, 999); err == nil {
		t.Fatal("不存在的管理员必须拒绝")
	} else if errs.As(err).Code != errs.CodePLTNotFound {
		t.Fatalf("应返回 PLT_NOT_FOUND，得到 %v", err)
	}
	if len(rev.calls) != 0 {
		t.Fatal("不存在的管理员不得触发吊销")
	}

	// 状态写入失败
	repo.statusErr = errors.New("write failed")
	if err := s.DisableAdmin(ctx, 1); err == nil {
		t.Fatal("状态写入失败必须报错")
	}
	repo.statusErr = nil

	// 查询故障（非 NotFound）必须原样上报
	repo.getErr = errors.New("db down")
	if err := s.DisableAdmin(ctx, 1); err == nil {
		t.Fatal("查询故障必须报错")
	}
	repo.getErr = nil

	// 吊销失败：状态已落库，但必须把错误报出来（不能假装成功）
	rev.err = errors.New("redis down")
	err := s.DisableAdmin(ctx, 1)
	if got := errs.As(err); got == nil || got.Code != errs.CodePLTInternal {
		t.Fatalf("吊销失败应返回 PLT_INTERNAL，得到 %v", err)
	}
	if repo.admins[1].Status != AdminDisabled {
		t.Fatal("状态仍需已落库（先禁用再吊销）")
	}
}

// TestAdminDisableZeroService 零值服务的守卫。
func TestAdminDisableZeroService(t *testing.T) {
	var zero *AdminService
	if err := zero.DisableAdmin(context.Background(), 1); err == nil {
		t.Fatal("零值服务必须返回内部错误")
	}
	half := &AdminService{repo: newMemAdmins(testAdmin(1, "a", "h", AdminEnabled))}
	if err := half.DisableAdmin(context.Background(), 1); err == nil {
		t.Fatal("缺吊销器必须拒绝")
	}
}

// TestAdminModelValidate 覆盖管理员行校验。
func TestAdminModelValidate(t *testing.T) {
	good := testAdmin(1, "alice", "hash", AdminEnabled)
	if err := good.Validate(); err != nil {
		t.Fatalf("合法行不应报错：%v", err)
	}
	cases := []struct {
		name   string
		mutate func(*AdminUser)
	}{
		{"ID 为 0", func(a *AdminUser) { a.ID = 0 }},
		{"账号为空", func(a *AdminUser) { a.Username = " " }},
		{"账号超长", func(a *AdminUser) { a.Username = strings.Repeat("a", maxAdminUsernameLen+1) }},
		{"哈希为空", func(a *AdminUser) { a.PasswordHash = "" }},
		{"无角色", func(a *AdminUser) { a.RoleID = 0 }},
		{"状态非法", func(a *AdminUser) { a.Status = 5 }},
		{"昵称超长", func(a *AdminUser) { a.Nickname = strings.Repeat("n", maxAdminNicknameLen+1) }},
		{"邮箱超长", func(a *AdminUser) { s := strings.Repeat("e", maxAdminEmailLen+1); a.Email = &s }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := *good
			tc.mutate(&c)
			if err := c.Validate(); err == nil {
				t.Fatal("应拒绝")
			}
		})
	}
	var nilAdmin *AdminUser
	if err := nilAdmin.Validate(); err == nil {
		t.Fatal("nil 必须拒绝")
	}
	if AdminDisabled.Valid() != true || AdminEnabled.Valid() != true || AdminStatus(3).Valid() {
		t.Fatal("AdminStatus.Valid 错误")
	}
}

// TestRoleValidateAndHelpers 覆盖角色校验与展示/权限查询。
func TestRoleValidateAndHelpers(t *testing.T) {
	r := testRole(1, "ops", "user.manage", "invoice:read")
	if err := r.Validate(); err != nil {
		t.Fatalf("合法角色不应报错：%v", err)
	}
	if r.DisplayName() != "显示 ops" {
		t.Fatalf("DisplayName 错误：%q", r.DisplayName())
	}
	noLabel := &AdminRole{ID: 2, Name: "nameless"}
	if noLabel.DisplayName() != "nameless" {
		t.Fatal("Label 为空应退回 Name")
	}
	var nilRole *AdminRole
	if nilRole.DisplayName() != "" || nilRole.HasPermission("a.b") {
		t.Fatal("nil 角色必须安全返回零值")
	}
	if !r.HasPermission("user.manage") || r.HasPermission("nope") {
		t.Fatal("HasPermission 判定错误")
	}

	cases := []struct {
		name string
		role *AdminRole
	}{
		{"nil", nil},
		{"ID 为 0", &AdminRole{Name: "x"}},
		{"名称为空", &AdminRole{ID: 1}},
		{"名称超长", &AdminRole{ID: 1, Name: strings.Repeat("a", maxRoleNameLen+1)}},
		{"显示名超长", &AdminRole{ID: 1, Name: "x", Label: strings.Repeat("l", maxRoleLabelLen+1)}},
		{"权限码重复", &AdminRole{ID: 1, Name: "x", Permissions: []string{"a.b", "a.b"}}},
		{"权限码非法", &AdminRole{ID: 1, Name: "x", Permissions: []string{"nodot"}}},
		{"权限码为空", &AdminRole{ID: 1, Name: "x", Permissions: []string{""}}},
		{"权限过多", func() *AdminRole {
			perms := make([]string, maxRolePermissions+1)
			for i := range perms {
				perms[i] = "g.p"
			}
			return &AdminRole{ID: 1, Name: "x", Permissions: perms}
		}()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.role.Validate(); err == nil {
				t.Fatal("应拒绝")
			}
		})
	}
}

// TestValidatePermissionCode 覆盖权限码格式边界。
func TestValidatePermissionCode(t *testing.T) {
	valid := []string{"user.manage", "finance.withdraw.review", "sms.signature.approve", "a1.b2"}
	for _, c := range valid {
		if err := ValidatePermissionCode(c); err != nil {
			t.Fatalf("%q 应合法：%v", c, err)
		}
	}
	invalid := []string{"", "nodot", "User.manage", "user .manage", ".leading", "trailing.", "user..x",
		// 混用两种分隔符：两侧约定都不匹配，必须拒绝
		"user:manage.read", "user.manage:read",
		strings.Repeat("a.", 40)}
	for _, c := range invalid {
		if err := ValidatePermissionCode(c); err == nil {
			t.Fatalf("%q 应非法", c)
		}
	}
}

// TestLoginEnvValidate 覆盖客户端环境字段校验。
func TestLoginEnvValidate(t *testing.T) {
	if err := (LoginEnv{}).Validate(); err != nil {
		t.Fatalf("空环境应合法：%v", err)
	}
	bad := []LoginEnv{
		{ClientIP: strings.Repeat("1", maxIPLen+1)},
		{Browser: strings.Repeat("b", maxBrowserLen+1)},
		{OperatingSystem: strings.Repeat("o", maxOperatingSystemLen+1)},
	}
	for _, e := range bad {
		if err := e.Validate(); err == nil {
			t.Fatalf("%+v 应非法", e)
		}
	}
}

// TestAdminLoginLogValidate 覆盖审计行校验（含成功/失败原因一致性）。
func TestAdminLoginLogValidate(t *testing.T) {
	good := &AdminLoginLog{Username: "alice", Status: LoginSuccess, LoggedAt: time.Now()}
	if err := good.Validate(); err != nil {
		t.Fatalf("合法审计不应报错：%v", err)
	}
	cases := []struct {
		name string
		log  *AdminLoginLog
	}{
		{"nil", nil},
		{"账号快照为空", &AdminLoginLog{Status: LoginSuccess, LoggedAt: time.Now()}},
		{"结果非法", &AdminLoginLog{Username: "a", Status: 9, LoggedAt: time.Now()}},
		{"原因非法", &AdminLoginLog{Username: "a", FailureReason: "hacked", LoggedAt: time.Now()}},
		{"成功却带原因", &AdminLoginLog{Username: "a", Status: LoginSuccess,
			FailureReason: FailureInvalidCredentials, LoggedAt: time.Now()}},
		{"失败却没有原因", &AdminLoginLog{Username: "a", Status: LoginFailed, LoggedAt: time.Now()}},
		{"缺少时刻", &AdminLoginLog{Username: "a", Status: LoginSuccess}},
		{"账号超长", &AdminLoginLog{Username: strings.Repeat("a", maxLoginSnapshotLen+1),
			Status: LoginSuccess, LoggedAt: time.Now()}},
		{"IP 超长", &AdminLoginLog{Username: "a", Status: LoginSuccess, LoggedAt: time.Now(),
			ClientIP: strings.Repeat("1", maxIPLen+1)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.log.Validate(); err == nil {
				t.Fatal("应拒绝")
			}
		})
	}
	if LoginFailed.Valid() != true || LoginSuccess.Valid() != true || LoginStatus(2).Valid() {
		t.Fatal("LoginStatus.Valid 错误")
	}
	if !FailureNone.Valid() || !FailureInvalidCredentials.Valid() ||
		!FailureAccountDisabled.Valid() || FailureReason("x").Valid() {
		t.Fatal("FailureReason.Valid 错误")
	}
}

// TestTruncRunes 覆盖审计快照截断（按 rune，不切断多字节字符）。
func TestTruncRunes(t *testing.T) {
	if got := truncRunes("abc", 5); got != "abc" {
		t.Fatalf("短串不应改动：%q", got)
	}
	got := truncRunes("中文中文中文", 2)
	if got != "中文" {
		t.Fatalf("应按 rune 截断：%q", got)
	}
}
