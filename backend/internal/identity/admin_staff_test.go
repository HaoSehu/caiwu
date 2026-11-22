package identity

// admin_staff_test.go —— 员工管理用例层的不变量。
//
// 这里逐条钉住从旧库 AdminStaffService.php 继承来的六条不变量。每条用例的
// 命名都直接写「拒绝什么」，因为这类用例失败时的第一反应是「谁把保护删了」，
// 而不是「哪个字段算错了」。
//
// 不测 HTTP 形状（那是 admin_staff_http_test.go 的职责），也不测 SQL
// （那是 cmd/adapter 的 sqlmock 用例）。本文件只回答一个问题：
// **给定这组输入与仓储状态，服务的结论是放行还是拒绝。**

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 测试替身 ────────────────────────────────────────────────────────────

// memAdminStaff 是 AdminStaffRepository 的内存实现。
//
// **不模拟事务**：InTx 直接执行回调。事务语义属于适配器（cmd/adapter 的
// txScope 用例），在域层模拟事务只会得到一份「看起来测了原子性」的假证据。
type memAdminStaff struct {
	staff map[uint64]*AdminStaff
	roles map[uint64]*AdminRole
	// nextID 是下一个新建 ID（从 100 起，避免与 fixture 的 ID 1 撞）。
	nextID uint64
	// otherSuperAdmins 是 CountOtherActiveSuperAdmins 的返回值。
	// 用显式字段而不是从 staff 里算：让「最后一个超管」用例能独立于
	// memAdminStaff 的角色聚合逻辑构造现场。
	otherSuperAdmins int64
	// 故障注入
	getErr    error
	listErr   error
	countErr  error
	insertErr error
	updateErr error
	deleteErr error
	rolesErr  error
	// 记录调用，供「是否真的写了库 / 是否真的吊销了会话」断言
	inserted  int
	updated   int
	deleted   int
	replaced  int
	statusSet []AdminStatus
	hashSet   []string
	// lastPrimaryRole 是最近一次 Update/Insert 写入的主角色列值，
	// 供 ReplaceRoles 断言「主表 role_id 与关联表首个角色一致」。
	lastPrimaryRole uint64
}

func newMemAdminStaff(staff ...*AdminStaff) *memAdminStaff {
	m := &memAdminStaff{
		staff:  map[uint64]*AdminStaff{},
		roles:  map[uint64]*AdminRole{},
		nextID: 100,
	}
	for _, s := range staff {
		m.staff[s.ID] = cloneAdminStaff(s)
	}
	return m
}

// cloneAdminStaff 深拷贝（角色切片与指针字段都要独立）。
//
// 不深拷贝会让「用例修改返回值」悄悄改掉仓储里的行，导致「第二次调用
// 得到不同结果」这类无法解释的失败。
func cloneAdminStaff(s *AdminStaff) *AdminStaff {
	c := *s
	if s.Email != nil {
		v := *s.Email
		c.Email = &v
	}
	if s.LastLoginAt != nil {
		v := *s.LastLoginAt
		c.LastLoginAt = &v
	}
	if s.LastLoginIP != nil {
		v := *s.LastLoginIP
		c.LastLoginIP = &v
	}
	c.Roles = append([]AdminRole(nil), s.Roles...)
	return &c
}

func (m *memAdminStaff) List(_ context.Context, q AdminStaffListQuery) ([]AdminStaff, int64, error) {
	if m.listErr != nil {
		return nil, 0, m.listErr
	}
	out := make([]AdminStaff, 0, len(m.staff))
	for _, s := range m.staff {
		if q.Status != nil && s.Status != *q.Status {
			continue
		}
		if q.RoleID != nil && !adminStaffHasRole(s, *q.RoleID) {
			continue
		}
		if q.Keyword != "" && !strings.Contains(s.Username, q.Keyword) &&
			!strings.Contains(s.DisplayName, q.Keyword) {
			continue
		}
		out = append(out, *cloneAdminStaff(s))
	}
	return out, int64(len(out)), nil
}

// adminStaffHasRole 报告员工是否绑定了指定角色（主角色或任一角色）。
func adminStaffHasRole(s *AdminStaff, roleID uint64) bool {
	for i := range s.Roles {
		if s.Roles[i].ID == roleID {
			return true
		}
	}
	return false
}

func (m *memAdminStaff) Get(_ context.Context, id uint64) (*AdminStaff, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	s, ok := m.staff[id]
	if !ok {
		return nil, ErrAdminNotFound
	}
	return cloneAdminStaff(s), nil
}

func (m *memAdminStaff) InTx(ctx context.Context, fn func(context.Context) error) error {
	return fn(ctx)
}

func (m *memAdminStaff) Insert(_ context.Context, in AdminStaffCreate, roleID uint64,
	passwordHash string) (uint64, error) {
	if m.insertErr != nil {
		return 0, m.insertErr
	}
	id := m.nextID
	m.nextID++
	m.inserted++
	m.staff[id] = &AdminStaff{
		ID: id, Username: in.Username, Status: AdminEnabled,
		DisplayName: derefStringOrEmpty(in.DisplayName), Email: in.Email,
		Roles: nil, CreatedAt: time.Now(),
	}
	m.hashSet = append(m.hashSet, passwordHash)
	// 主角色列必须等于首个角色（双轨一致性的存储侧断言）。
	if roleID != 0 && len(in.RoleIDs) > 0 && roleID != in.RoleIDs[0] {
		return 0, errors.New("测试替身：主角色 ID 与首个 role_ids 不一致")
	}
	return id, nil
}

func (m *memAdminStaff) Update(_ context.Context, id uint64, displayName string,
	email *string, roleID uint64) error {
	if m.updateErr != nil {
		return m.updateErr
	}
	s, ok := m.staff[id]
	if !ok {
		return ErrAdminNotFound
	}
	m.updated++
	s.DisplayName = displayName
	s.Email = email
	// 只记下主角色列的值：**不在这一步**断言「与首个角色一致」——
	// 与旧库一样，主表更新先于关联表替换（ReplaceRoles），两者在同一事务内
	// 先后执行。在这里断言会误伤「改角色」这条合法路径。真正的双轨一致性
	// 由 ReplaceRoles 里对照 m.lastPrimaryRole 校验。
	m.lastPrimaryRole = roleID
	return nil
}

func (m *memAdminStaff) Delete(_ context.Context, id uint64) error {
	if m.deleteErr != nil {
		return m.deleteErr
	}
	if _, ok := m.staff[id]; !ok {
		return ErrAdminNotFound
	}
	m.deleted++
	delete(m.staff, id)
	return nil
}

func (m *memAdminStaff) ReplaceRoles(_ context.Context, id uint64, roleIDs []uint64) error {
	if m.rolesErr != nil {
		return m.rolesErr
	}
	s, ok := m.staff[id]
	if !ok {
		return ErrAdminNotFound
	}
	m.replaced++
	// 双轨一致性：主表 role_id 必须等于关联表的首个角色。
	// 只在「本次调用前刚写过主表」时校验（lastPrimaryRole != 0），
	// 否则「只换角色不改主表」的路径会被误判。
	if m.lastPrimaryRole != 0 && len(roleIDs) > 0 && roleIDs[0] != m.lastPrimaryRole {
		return errors.New("测试替身：主角色列与首个 role_ids 不一致（双轨漂移）")
	}
	roles := make([]AdminRole, 0, len(roleIDs))
	for _, rid := range roleIDs {
		r, ok := m.roles[rid]
		if !ok {
			return ErrRoleNotFound
		}
		roles = append(roles, *r)
	}
	s.Roles = roles
	return nil
}

func (m *memAdminStaff) UpdateStatus(_ context.Context, id uint64,
	status AdminStatus) (int64, error) {
	s, ok := m.staff[id]
	if !ok {
		return 0, nil
	}
	m.statusSet = append(m.statusSet, status)
	s.Status = status
	return 1, nil
}

func (m *memAdminStaff) UpdatePassword(_ context.Context, id uint64, passwordHash string) error {
	if _, ok := m.staff[id]; !ok {
		return ErrAdminNotFound
	}
	m.hashSet = append(m.hashSet, passwordHash)
	return nil
}

func (m *memAdminStaff) CountOtherActiveSuperAdmins(_ context.Context, _ uint64) (int64, error) {
	if m.countErr != nil {
		return 0, m.countErr
	}
	return m.otherSuperAdmins, nil
}

// LockOtherActiveSuperAdminIDs 返回 otherSuperAdmins 个占位 ID（内存实现不加锁）。
func (m *memAdminStaff) LockOtherActiveSuperAdminIDs(_ context.Context, _ uint64) ([]uint64, error) {
	if m.countErr != nil {
		return nil, m.countErr
	}
	ids := make([]uint64, m.otherSuperAdmins)
	for i := range ids {
		ids[i] = uint64(i + 1)
	}
	return ids, nil
}

func (m *memAdminStaff) RolesByIDs(_ context.Context, roleIDs []uint64) ([]AdminRole, error) {
	if m.rolesErr != nil {
		return nil, m.rolesErr
	}
	out := make([]AdminRole, 0, len(roleIDs))
	for _, id := range roleIDs {
		r, ok := m.roles[id]
		if !ok {
			return nil, ErrRoleNotFound
		}
		out = append(out, *r)
	}
	return out, nil
}

// derefStringOrEmpty 解引用可空字符串（nil → 空串）。
//
// 不复用 client_auth_extra.go 的 derefString：那个函数属于认证流程，
// 测试替身与生产代码共用一个转换函数会让「替身行为不同」的故障无法定位。
func derefStringOrEmpty(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ── fixture ─────────────────────────────────────────────────────────────

// staffRole 构造一个角色；codes 为空时视为无权限角色。
func staffRole(id uint64, name string, codes ...string) *AdminRole {
	if codes == nil {
		codes = []string{}
	}
	return &AdminRole{
		ID: id, Name: name, Label: name, Permissions: codes,
		CreatedAt: nowTime(), UpdatedAt: nowTime(),
	}
}

// superRole 是超管角色（权限码只有 "*"，与旧库 AdminPermissions::ALL 一致）。
func superRole(id uint64) *AdminRole {
	return staffRole(id, "super_admin", superAdminPermissionCode)
}

// staffAccount 构造一个员工。
func staffAccount(id uint64, username string, status AdminStatus, roles ...AdminRole) *AdminStaff {
	return &AdminStaff{
		ID: id, Username: username, DisplayName: username,
		Status: status, Roles: roles, CreatedAt: nowTime(), UpdatedAt: nowTime(),
	}
}

// newStaffSvc 构造一个员工服务（口令校验器用真实 bcrypt，成本由默认配置决定）。
func newStaffSvc(t *testing.T, repo AdminStaffRepository, rev SessionRevoker) *AdminStaffService {
	t.Helper()
	s, err := NewAdminStaffService(repo, realVerifier(t), rev)
	if err != nil {
		t.Fatalf("NewAdminStaffService: %v", err)
	}
	return s
}

// ── 构造器 ──────────────────────────────────────────────────────────────

// TestNewAdminStaffServiceFailClosed 三个依赖缺任一都必须拒绝构造。
func TestNewAdminStaffServiceFailClosed(t *testing.T) {
	repo := newMemAdminStaff()
	rev := &memRevoker{}
	v := realVerifier(t)

	if _, err := NewAdminStaffService(nil, v, rev); err == nil {
		t.Fatal("nil 仓储必须拒绝构造")
	}
	if _, err := NewAdminStaffService(repo, nil, rev); err == nil {
		t.Fatal("nil 口令校验器必须拒绝构造")
	}
	if _, err := NewAdminStaffService(repo, v, nil); err == nil {
		t.Fatal("nil 吊销器必须拒绝构造（停用/重置口令时必须吊销全部会话）")
	}
	if _, err := NewAdminStaffService(repo, v, rev, WithAdminStaffClock(nil)); err == nil {
		t.Fatal("nil 时钟必须拒绝构造")
	}
}

// TestAdminStaffServiceZeroValueFailsClosed 零值服务必须返回装配错误而不是 panic。
func TestAdminStaffServiceZeroValueFailsClosed(t *testing.T) {
	var s *AdminStaffService
	if _, _, err := s.List(t.Context(), AdminStaffListQuery{Limit: 20}); err == nil {
		t.Fatal("零值服务 List 必须报错")
	}
	if _, err := s.Get(t.Context(), 1); err == nil {
		t.Fatal("零值服务 Get 必须报错")
	}
	if _, err := s.Create(t.Context(), 1, AdminStaffCreate{}); err == nil {
		t.Fatal("零值服务 Create 必须报错")
	}
	if err := s.SetStatus(t.Context(), 1, 2, AdminDisabled); err == nil {
		t.Fatal("零值服务 SetStatus 必须报错")
	}
}

// ── 口令策略 ────────────────────────────────────────────────────────────

// TestValidateAdminStaffPassword 管理端下限是 12（契约），**不是**会员侧的 8。
func TestValidateAdminStaffPassword(t *testing.T) {
	ok := []string{
		"123456789012",           // 恰好 12
		"abcdefghijklmnop",       // 16
		strings.Repeat("x", 128), // 上限
		strings.Repeat("密", 12),  // 12 个汉字（36 字节）
	}
	for _, in := range ok {
		if err := validateAdminStaffPassword(in); err != nil {
			t.Fatalf("%q 应通过，得到 %v", in, err)
		}
	}
	bad := map[string]string{
		"":                       "空口令",
		"12345678":               "8 位（会员侧下限，管理端不够）",
		"12345678901":            "11 位",
		strings.Repeat("x", 129): "超过 128",
	}
	for in, why := range bad {
		if err := validateAdminStaffPassword(in); err == nil {
			t.Fatalf("%s 必须被拒绝（输入长度 %d）", why, len([]rune(in)))
		}
	}
	// 会员侧下限不能被本批改动：存量短口令仍要走它自己的规则。
	if err := ValidateNewPassword("12345678"); err != nil {
		t.Fatalf("共用校验器仍应接受 8 位（存量约束），得到 %v", err)
	}
}

// TestValidateAdminStaffUsername 账号的空白与超长必须拒绝，前后空白被裁掉。
func TestValidateAdminStaffUsername(t *testing.T) {
	got, err := validateAdminStaffUsername("  alice  ")
	if err != nil || got != "alice" {
		t.Fatalf("应裁剪前后空白，得到 (%q, %v)", got, err)
	}
	if _, err := validateAdminStaffUsername("   "); err == nil {
		t.Fatal("全空白必须拒绝")
	}
	if _, err := validateAdminStaffUsername("a b"); err == nil {
		t.Fatal("含空格必须拒绝")
	}
	if _, err := validateAdminStaffUsername(strings.Repeat("a", maxAdminUsernameLen+1)); err == nil {
		t.Fatal("超长必须拒绝")
	}
}

// ── 创建 ────────────────────────────────────────────────────────────────

// TestAdminStaffCreateNonSuperCannotAssignSuperRole 非超管不得指派超管角色。
//
// 这是最危险的一条：持 staff.manage 的普通管理员若能指派超管角色，
// 一步就能拿到全部权限（旧库注释原话）。
func TestAdminStaffCreateNonSuperCannotAssignSuperRole(t *testing.T) {
	repo := newMemAdminStaff(staffAccount(1, "ops", AdminEnabled, AdminRole{
		ID: 2, Name: "ops", Permissions: []string{"staff.manage"},
	}))
	repo.roles[2] = staffRole(2, "ops", "staff.manage")
	repo.roles[9] = superRole(9)
	svc := newStaffSvc(t, repo, &memRevoker{})

	_, err := svc.Create(t.Context(), 1, AdminStaffCreate{
		Username: "mallory", Password: "123456789012", RoleIDs: []uint64{9},
	})
	if err == nil {
		t.Fatal("非超管指派超管角色必须被拒绝")
	}
	if code := errs.As(err); code == nil || code.Code != errs.CodeIDNForbidden {
		t.Fatalf("期望 IDN_FORBIDDEN，得到 %v", err)
	}
	if repo.inserted != 0 {
		t.Fatal("被拒绝的创建不得写库")
	}
}

// TestAdminStaffCreateRejectsEscalatingRole 非超管不得指派含自身未持有权限的角色。
func TestAdminStaffCreateRejectsEscalatingRole(t *testing.T) {
	repo := newMemAdminStaff(staffAccount(1, "ops", AdminEnabled, AdminRole{
		ID: 2, Name: "ops", Permissions: []string{"staff.manage"},
	}))
	repo.roles[3] = staffRole(3, "finance", "staff.manage", "finance.payout")
	svc := newStaffSvc(t, repo, &memRevoker{})

	_, err := svc.Create(t.Context(), 1, AdminStaffCreate{
		Username: "bob", Password: "123456789012", RoleIDs: []uint64{3},
	})
	if err == nil {
		t.Fatal("指派含未持有权限的角色必须被拒绝")
	}
	if repo.inserted != 0 {
		t.Fatal("被拒绝的创建不得写库")
	}
}

// TestAdminStaffCreateWritesBothRoleTracks 创建必须同时写主角色列与关联表。
//
// 双轨不一致是老系统的经典缺陷：只看 role_id 的查询会漏掉多角色，
// 只看关联表的会漏掉主角色。
func TestAdminStaffCreateWritesBothRoleTracks(t *testing.T) {
	repo := newMemAdminStaff(staffAccount(1, "root", AdminEnabled, *superRole(1)))
	repo.roles[1] = superRole(1)
	repo.roles[5] = staffRole(5, "ops", "staff.manage")
	repo.roles[6] = staffRole(6, "viewer", "dashboard.view")
	svc := newStaffSvc(t, repo, &memRevoker{})

	created, err := svc.Create(t.Context(), 1, AdminStaffCreate{
		Username: "newbie", Password: "123456789012",
		DisplayName: ptr("小新"), Email: ptr("newbie@example.com"),
		RoleIDs: []uint64{5, 6},
	})
	if err != nil {
		t.Fatalf("超管创建员工应成功：%v", err)
	}
	if created.ID != 100 {
		t.Fatalf("新 ID = %d，期望 100", created.ID)
	}
	if len(created.Roles) != 2 || created.Roles[0].ID != 5 || created.Roles[1].ID != 6 {
		t.Fatalf("角色顺序必须保持入参顺序（主角色 = 首个），得到 %+v", created.Roles)
	}
	if created.PrimaryRoleID() != 5 {
		t.Fatalf("主角色 = %d，期望 5", created.PrimaryRoleID())
	}
	if repo.replaced != 1 {
		t.Fatalf("关联表必须被写一次，实际 %d", repo.replaced)
	}
	// 落库的必须是 bcrypt 哈希，而不是明文。
	if len(repo.hashSet) == 0 || !strings.HasPrefix(repo.hashSet[0], "$2") {
		t.Fatalf("口令必须以 bcrypt 哈希落库，得到 %q", repo.hashSet)
	}
	if strings.Contains(repo.hashSet[0], "123456789012") {
		t.Fatal("落库值不得包含明文口令")
	}
}

// TestAdminStaffCreateDuplicateUsername 唯一键冲突必须翻译成 409。
func TestAdminStaffCreateDuplicateUsername(t *testing.T) {
	repo := newMemAdminStaff(staffAccount(1, "root", AdminEnabled, *superRole(1)))
	repo.roles[1] = superRole(1)
	repo.insertErr = ErrAdminUsernameTaken
	svc := newStaffSvc(t, repo, &memRevoker{})

	_, err := svc.Create(t.Context(), 1, AdminStaffCreate{
		Username: "dup", Password: "123456789012", RoleIDs: []uint64{1},
	})
	e := errs.As(err)
	if e == nil || e.Code != errs.CodeIDNConflict {
		t.Fatalf("期望 IDN_CONFLICT（409），得到 %v", err)
	}
}

// TestNormalizeRoleIDs 角色 ID 列表的重复 / 零 / 空值都必须拒绝。
func TestNormalizeRoleIDs(t *testing.T) {
	if _, err := normalizeRoleIDs(nil); err == nil {
		t.Fatal("空列表必须拒绝（账号至少要有一个角色）")
	}
	if _, err := normalizeRoleIDs([]uint64{0}); err == nil {
		t.Fatal("0 必须拒绝")
	}
	if _, err := normalizeRoleIDs([]uint64{3, 3}); err == nil {
		t.Fatal("重复必须拒绝（不静默去重）")
	}
	got, err := normalizeRoleIDs([]uint64{3, 4})
	if err != nil || len(got) != 2 {
		t.Fatalf("合法输入应原样返回，得到 (%v, %v)", got, err)
	}
}

// ── 停用 ────────────────────────────────────────────────────────────────

// TestAdminStaffSetStatusCannotDisableSelf 不能停用当前登录管理员。
func TestAdminStaffSetStatusCannotDisableSelf(t *testing.T) {
	repo := newMemAdminStaff(staffAccount(1, "root", AdminEnabled, *superRole(1)))
	repo.roles[1] = superRole(1)
	rev := &memRevoker{}
	svc := newStaffSvc(t, repo, rev)

	err := svc.SetStatus(t.Context(), 1, 1, AdminDisabled)
	e := errs.As(err)
	if e == nil || e.Code != errs.CodeIDNConflict {
		t.Fatalf("期望 IDN_CONFLICT，得到 %v", err)
	}
	if len(repo.statusSet) != 0 || len(rev.calls) != 0 {
		t.Fatal("被拒绝的停用不得写库、不得吊销会话")
	}
}

// TestAdminStaffSetStatusLastSuperAdmin 最后一个启用超管不能停用。
func TestAdminStaffSetStatusLastSuperAdmin(t *testing.T) {
	repo := newMemAdminStaff(
		staffAccount(1, "root", AdminEnabled, *superRole(1)),
		staffAccount(2, "root2", AdminEnabled, *superRole(1)),
	)
	repo.roles[1] = superRole(1)
	repo.otherSuperAdmins = 0 // 除目标外没有其他启用超管
	rev := &memRevoker{}
	svc := newStaffSvc(t, repo, rev)

	err := svc.SetStatus(t.Context(), 1, 2, AdminDisabled)
	e := errs.As(err)
	if e == nil || e.Code != errs.CodeIDNConflict {
		t.Fatalf("期望 IDN_CONFLICT，得到 %v", err)
	}
	if len(repo.statusSet) != 0 || len(rev.calls) != 0 {
		t.Fatal("被拒绝的停用不得写库、不得吊销会话")
	}
}

// TestAdminStaffSetStatusDisableRevokesAllSessions 停用必须先落库、再吊销全部会话。
func TestAdminStaffSetStatusDisableRevokesAllSessions(t *testing.T) {
	repo := newMemAdminStaff(
		staffAccount(1, "root", AdminEnabled, *superRole(1)),
		staffAccount(2, "ops", AdminEnabled, *staffRole(3, "ops", "staff.manage")),
	)
	repo.roles[1] = superRole(1)
	repo.otherSuperAdmins = 1
	rev := &memRevoker{}
	svc := newStaffSvc(t, repo, rev)

	if err := svc.SetStatus(t.Context(), 1, 2, AdminDisabled); err != nil {
		t.Fatalf("停用应成功：%v", err)
	}
	if len(repo.statusSet) != 1 || repo.statusSet[0] != AdminDisabled {
		t.Fatalf("状态必须落库为 disabled，得到 %v", repo.statusSet)
	}
	if len(rev.calls) != 1 || rev.calls[0] != "admin/2" {
		t.Fatalf("必须吊销该管理员全部会话，得到 %v", rev.calls)
	}
}

// TestAdminStaffSetStatusEnableDoesNotRevoke 启用不吊销（禁用期间的会话已被吊销）。
func TestAdminStaffSetStatusEnableDoesNotRevoke(t *testing.T) {
	repo := newMemAdminStaff(
		staffAccount(1, "root", AdminEnabled, *superRole(1)),
		staffAccount(2, "ops", AdminDisabled, *staffRole(3, "ops", "staff.manage")),
	)
	repo.roles[1] = superRole(1)
	rev := &memRevoker{}
	svc := newStaffSvc(t, repo, rev)

	if err := svc.SetStatus(t.Context(), 1, 2, AdminEnabled); err != nil {
		t.Fatalf("启用应成功：%v", err)
	}
	if len(rev.calls) != 0 {
		t.Fatalf("启用不得吊销会话，得到 %v", rev.calls)
	}
}

// TestAdminStaffSetStatusIdempotent 值未变时不写库、不吊销。
func TestAdminStaffSetStatusIdempotent(t *testing.T) {
	repo := newMemAdminStaff(
		staffAccount(1, "root", AdminEnabled, *superRole(1)),
		staffAccount(2, "ops", AdminDisabled, *staffRole(3, "ops")),
	)
	repo.roles[1] = superRole(1)
	rev := &memRevoker{}
	svc := newStaffSvc(t, repo, rev)

	if err := svc.SetStatus(t.Context(), 1, 2, AdminDisabled); err != nil {
		t.Fatalf("重复停用应幂等成功：%v", err)
	}
	if len(repo.statusSet) != 0 || len(rev.calls) != 0 {
		t.Fatal("值未变时不得写库、不得吊销（否则会把刚登录的会话踢掉）")
	}
}

// TestAdminStaffSetStatusRejectsUnknownEnum 未知状态必须 422。
func TestAdminStaffSetStatusRejectsUnknownEnum(t *testing.T) {
	repo := newMemAdminStaff(staffAccount(1, "root", AdminEnabled, *superRole(1)))
	repo.roles[1] = superRole(1)
	svc := newStaffSvc(t, repo, &memRevoker{})

	if err := svc.SetStatus(t.Context(), 1, 1, AdminStatus(9)); err == nil {
		t.Fatal("非法状态必须拒绝")
	}
}

// ── 删除 ────────────────────────────────────────────────────────────────

// TestAdminStaffDeleteOnlyDisabled 只能删除已停用的员工（契约 409）。
func TestAdminStaffDeleteOnlyDisabled(t *testing.T) {
	repo := newMemAdminStaff(
		staffAccount(1, "root", AdminEnabled, *superRole(1)),
		staffAccount(2, "ops", AdminEnabled, *staffRole(3, "ops")),
	)
	repo.roles[1] = superRole(1)
	svc := newStaffSvc(t, repo, &memRevoker{})

	err := svc.Delete(t.Context(), 1, 2)
	e := errs.As(err)
	if e == nil || e.Code != errs.CodeIDNConflict {
		t.Fatalf("期望 IDN_CONFLICT，得到 %v", err)
	}
	if repo.deleted != 0 {
		t.Fatal("被拒绝的删除不得写库")
	}
}

// TestAdminStaffDeleteCannotDeleteSelf 不能删除自己。
func TestAdminStaffDeleteCannotDeleteSelf(t *testing.T) {
	repo := newMemAdminStaff(staffAccount(1, "root", AdminDisabled, *superRole(1)))
	repo.roles[1] = superRole(1)
	svc := newStaffSvc(t, repo, &memRevoker{})

	err := svc.Delete(t.Context(), 1, 1)
	if e := errs.As(err); e == nil || e.Code != errs.CodeIDNConflict {
		t.Fatalf("期望 IDN_CONFLICT，得到 %v", err)
	}
}

// TestAdminStaffDeleteRequiresSuperAdmin 非超管不能删员工。
func TestAdminStaffDeleteRequiresSuperAdmin(t *testing.T) {
	repo := newMemAdminStaff(
		staffAccount(1, "ops", AdminEnabled, *staffRole(3, "ops", "staff.manage")),
		staffAccount(2, "victim", AdminDisabled, *staffRole(3, "ops")),
	)
	repo.roles[3] = staffRole(3, "ops", "staff.manage")
	svc := newStaffSvc(t, repo, &memRevoker{})

	err := svc.Delete(t.Context(), 1, 2)
	if e := errs.As(err); e == nil || e.Code != errs.CodeIDNForbidden {
		t.Fatalf("期望 IDN_FORBIDDEN，得到 %v", err)
	}
}

// TestAdminStaffDeleteRevokesSessions 删除成功后必须吊销会话。
func TestAdminStaffDeleteRevokesSessions(t *testing.T) {
	repo := newMemAdminStaff(
		staffAccount(1, "root", AdminEnabled, *superRole(1)),
		staffAccount(2, "gone", AdminDisabled, *staffRole(3, "ops")),
	)
	repo.roles[1] = superRole(1)
	rev := &memRevoker{}
	svc := newStaffSvc(t, repo, rev)

	if err := svc.Delete(t.Context(), 1, 2); err != nil {
		t.Fatalf("删除应成功：%v", err)
	}
	if repo.deleted != 1 {
		t.Fatalf("必须删一行，实际 %d", repo.deleted)
	}
	if len(rev.calls) != 1 || rev.calls[0] != "admin/2" {
		t.Fatalf("必须吊销会话，得到 %v", rev.calls)
	}
}

// TestAdminStaffDeleteLastSuperAdmin 最后一个超管（即使已停用）不能删除。
func TestAdminStaffDeleteLastSuperAdmin(t *testing.T) {
	repo := newMemAdminStaff(
		staffAccount(1, "root", AdminEnabled, *superRole(1)),
		staffAccount(2, "root2", AdminDisabled, *superRole(1)),
	)
	repo.roles[1] = superRole(1)
	repo.otherSuperAdmins = 0
	svc := newStaffSvc(t, repo, &memRevoker{})

	err := svc.Delete(t.Context(), 1, 2)
	if e := errs.As(err); e == nil || e.Code != errs.CodeIDNConflict {
		t.Fatalf("期望 IDN_CONFLICT，得到 %v", err)
	}
	if repo.deleted != 0 {
		t.Fatal("被拒绝的删除不得写库")
	}
}

// ── 重置口令 ────────────────────────────────────────────────────────────

// TestAdminStaffResetPasswordRequiresSuperAdmin 重置他人口令必须是超管。
func TestAdminStaffResetPasswordRequiresSuperAdmin(t *testing.T) {
	repo := newMemAdminStaff(
		staffAccount(1, "ops", AdminEnabled, *staffRole(3, "ops", "staff.manage")),
		staffAccount(2, "target", AdminEnabled, *staffRole(3, "ops")),
	)
	repo.roles[3] = staffRole(3, "ops", "staff.manage")
	rev := &memRevoker{}
	svc := newStaffSvc(t, repo, rev)

	err := svc.ResetPassword(t.Context(), 1, 2, "123456789012")
	if e := errs.As(err); e == nil || e.Code != errs.CodeIDNForbidden {
		t.Fatalf("期望 IDN_FORBIDDEN，得到 %v", err)
	}
	if len(rev.calls) != 0 {
		t.Fatal("被拒绝的重置不得吊销会话")
	}
}

// TestAdminStaffResetPasswordRevokesSessions 重置成功后必须吊销全部会话。
func TestAdminStaffResetPasswordRevokesSessions(t *testing.T) {
	repo := newMemAdminStaff(
		staffAccount(1, "root", AdminEnabled, *superRole(1)),
		staffAccount(2, "target", AdminEnabled, *staffRole(3, "ops")),
	)
	repo.roles[1] = superRole(1)
	rev := &memRevoker{}
	svc := newStaffSvc(t, repo, rev)

	if err := svc.ResetPassword(t.Context(), 1, 2, "123456789012"); err != nil {
		t.Fatalf("重置应成功：%v", err)
	}
	if len(rev.calls) != 1 || rev.calls[0] != "admin/2" {
		t.Fatalf("必须吊销目标会话（不是操作者的），得到 %v", rev.calls)
	}
	var found bool
	for _, h := range repo.hashSet {
		if strings.HasPrefix(h, "$2") {
			found = true
		}
	}
	if !found {
		t.Fatalf("必须写入 bcrypt 哈希，得到 %v", repo.hashSet)
	}
}

// TestAdminStaffResetPasswordPolicy 管理端下限 12 生效（不是会员侧的 8）。
func TestAdminStaffResetPasswordPolicy(t *testing.T) {
	repo := newMemAdminStaff(
		staffAccount(1, "root", AdminEnabled, *superRole(1)),
		staffAccount(2, "target", AdminEnabled, *staffRole(3, "ops")),
	)
	repo.roles[1] = superRole(1)
	rev := &memRevoker{}
	svc := newStaffSvc(t, repo, rev)

	if err := svc.ResetPassword(t.Context(), 1, 2, "12345678"); err == nil {
		t.Fatal("8 位口令必须被拒绝（管理端下限 12）")
	}
	if len(rev.calls) != 0 || len(repo.hashSet) != 0 {
		t.Fatal("被拒绝的重置不得写库、不得吊销")
	}
}

// ── 更新 ────────────────────────────────────────────────────────────────

// TestAdminStaffUpdateEmailRequiresSuperAdmin 邮箱只能由超管改（旧库规则）。
func TestAdminStaffUpdateEmailRequiresSuperAdmin(t *testing.T) {
	repo := newMemAdminStaff(
		staffAccount(1, "ops", AdminEnabled, *staffRole(3, "ops", "staff.manage")),
		staffAccount(2, "target", AdminEnabled, *staffRole(3, "ops")),
	)
	repo.roles[3] = staffRole(3, "ops", "staff.manage")
	svc := newStaffSvc(t, repo, &memRevoker{})

	_, err := svc.Update(t.Context(), 1, 2, AdminStaffPatch{
		Email: ptr("x@example.com"), EmailSet: true,
	})
	if e := errs.As(err); e == nil || e.Code != errs.CodeIDNForbidden {
		t.Fatalf("期望 IDN_FORBIDDEN，得到 %v", err)
	}
}

// TestAdminStaffUpdateLastSuperCannotLoseSuperRole 最后一个启用超管不能被降权。
func TestAdminStaffUpdateLastSuperCannotLoseSuperRole(t *testing.T) {
	repo := newMemAdminStaff(
		staffAccount(1, "root", AdminEnabled, *superRole(1)),
		staffAccount(2, "root2", AdminEnabled, *superRole(1)),
	)
	repo.roles[1] = superRole(1)
	repo.roles[4] = staffRole(4, "ops", "staff.manage")
	repo.otherSuperAdmins = 0
	svc := newStaffSvc(t, repo, &memRevoker{})

	_, err := svc.Update(t.Context(), 1, 2, AdminStaffPatch{RoleIDs: []uint64{4}})
	e := errs.As(err)
	if e == nil || e.Code != errs.CodeIDNConflict {
		t.Fatalf("期望 IDN_CONFLICT，得到 %v", err)
	}
	if repo.updated != 0 || repo.replaced != 0 {
		t.Fatal("被拒绝的更新不得写库")
	}
}

// TestAdminStaffUpdateAllowsRoleChangeWhenAnotherSuperExists 有其他超管时可以降权。
func TestAdminStaffUpdateAllowsRoleChangeWhenAnotherSuperExists(t *testing.T) {
	repo := newMemAdminStaff(
		staffAccount(1, "root", AdminEnabled, *superRole(1)),
		staffAccount(2, "root2", AdminEnabled, *superRole(1)),
	)
	repo.roles[1] = superRole(1)
	repo.roles[4] = staffRole(4, "ops", "staff.manage")
	repo.otherSuperAdmins = 1
	svc := newStaffSvc(t, repo, &memRevoker{})

	updated, err := svc.Update(t.Context(), 1, 2, AdminStaffPatch{RoleIDs: []uint64{4}})
	if err != nil {
		t.Fatalf("应允许降权：%v", err)
	}
	if len(updated.Roles) != 1 || updated.Roles[0].ID != 4 {
		t.Fatalf("角色未更新：%+v", updated.Roles)
	}
}

// TestAdminStaffUpdatePartialKeepsOtherFields 未提供的字段必须保持原值。
func TestAdminStaffUpdatePartialKeepsOtherFields(t *testing.T) {
	repo := newMemAdminStaff(
		staffAccount(1, "root", AdminEnabled, *superRole(1)),
		staffAccount(2, "target", AdminEnabled, *staffRole(3, "ops", "staff.manage")),
	)
	repo.roles[1] = superRole(1)
	repo.roles[3] = staffRole(3, "ops", "staff.manage")
	repo.staff[2].Email = ptr("keep@example.com")
	svc := newStaffSvc(t, repo, &memRevoker{})

	updated, err := svc.Update(t.Context(), 1, 2, AdminStaffPatch{
		DisplayName: "新名字", DisplayNameSet: true,
	})
	if err != nil {
		t.Fatalf("更新应成功：%v", err)
	}
	if updated.DisplayName != "新名字" {
		t.Fatalf("display_name 未更新：%q", updated.DisplayName)
	}
	if updated.Email == nil || *updated.Email != "keep@example.com" {
		t.Fatalf("未提供的 email 必须保持原值，得到 %v", updated.Email)
	}
	if len(updated.Roles) != 1 || updated.Roles[0].ID != 3 {
		t.Fatalf("未提供 role_ids 时角色必须保持原值，得到 %+v", updated.Roles)
	}
}

// TestAdminStaffUpdateCanClearDisplayName 显式 null 必须能清空显示名。
func TestAdminStaffUpdateCanClearDisplayName(t *testing.T) {
	repo := newMemAdminStaff(
		staffAccount(1, "root", AdminEnabled, *superRole(1)),
		staffAccount(2, "target", AdminEnabled, *staffRole(3, "ops")),
	)
	repo.roles[1] = superRole(1)
	repo.roles[3] = staffRole(3, "ops")
	repo.staff[2].DisplayName = "有名字"
	svc := newStaffSvc(t, repo, &memRevoker{})

	updated, err := svc.Update(t.Context(), 1, 2, AdminStaffPatch{
		DisplayName: "", DisplayNameSet: true,
	})
	if err != nil {
		t.Fatalf("清空显示名应成功：%v", err)
	}
	if updated.DisplayName != "" {
		t.Fatalf("显示名应被清空，得到 %q", updated.DisplayName)
	}
}

// ── 操作者 ──────────────────────────────────────────────────────────────

// TestAdminStaffOperatorDisabledIsForbidden 已禁用的操作者一律 403。
func TestAdminStaffOperatorDisabledIsForbidden(t *testing.T) {
	repo := newMemAdminStaff(
		staffAccount(1, "root", AdminDisabled, *superRole(1)),
		staffAccount(2, "target", AdminDisabled, *staffRole(3, "ops")),
	)
	repo.roles[1] = superRole(1)
	svc := newStaffSvc(t, repo, &memRevoker{})

	_, err := svc.Update(t.Context(), 1, 2, AdminStaffPatch{})
	if e := errs.As(err); e == nil || e.Code != errs.CodeIDNAccountDisabled {
		t.Fatalf("期望 IDN_ACCOUNT_DISABLED，得到 %v", err)
	}
}

// TestAdminStaffOperatorNotFoundIsForbidden 操作者不存在按 403（不泄露「曾经存在」）。
func TestAdminStaffOperatorNotFoundIsForbidden(t *testing.T) {
	repo := newMemAdminStaff(staffAccount(2, "target", AdminEnabled, *staffRole(3, "ops")))
	repo.roles[3] = staffRole(3, "ops")
	svc := newStaffSvc(t, repo, &memRevoker{})

	_, err := svc.Update(t.Context(), 77, 2, AdminStaffPatch{})
	if e := errs.As(err); e == nil || e.Code != errs.CodeIDNForbidden {
		t.Fatalf("期望 IDN_FORBIDDEN，得到 %v", err)
	}
}

// ── 列表 ────────────────────────────────────────────────────────────────

// TestAdminStaffListRejectsBadPaging 分页参数非法必须拒绝（不静默当成 0）。
func TestAdminStaffListRejectsBadPaging(t *testing.T) {
	svc := newStaffSvc(t, newMemAdminStaff(), &memRevoker{})
	if _, _, err := svc.List(t.Context(), AdminStaffListQuery{Limit: 0}); err == nil {
		t.Fatal("limit=0 必须拒绝")
	}
	if _, _, err := svc.List(t.Context(), AdminStaffListQuery{Limit: 20, Offset: -1}); err == nil {
		t.Fatal("负 offset 必须拒绝")
	}
}

// TestAdminStaffGetNotFound 未知 ID 是 404（PLT_NOT_FOUND）。
func TestAdminStaffGetNotFound(t *testing.T) {
	svc := newStaffSvc(t, newMemAdminStaff(), &memRevoker{})
	_, err := svc.Get(t.Context(), 999)
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTNotFound {
		t.Fatalf("期望 PLT_NOT_FOUND，得到 %v", err)
	}
}

// TestAdminStaffGetRepositoryFailurePropagates 仓储故障必须上抛（不得返回零值）。
func TestAdminStaffGetRepositoryFailurePropagates(t *testing.T) {
	repo := newMemAdminStaff()
	repo.getErr = errors.New("db down")
	svc := newStaffSvc(t, repo, &memRevoker{})

	_, err := svc.Get(t.Context(), 1)
	if err == nil {
		t.Fatal("仓储故障必须上抛")
	}
	if e := errs.As(err); e != nil && e.Code == errs.CodePLTNotFound {
		t.Fatal("仓储故障不得伪装成 404")
	}
}

// TestAdminStaffHasPermissionSuperWildcard超管的 "*" 必须匹配任意权限码。
//
// 这条不做会出事：存量超管角色里只有 "*"，逐字比较会让全部超管在切换瞬间失权。
func TestAdminStaffHasPermissionSuperWildcard(t *testing.T) {
	s := staffAccount(1, "root", AdminEnabled, *superRole(1))
	if !s.HasPermission("staff.manage") {
		t.Fatal("超管的 * 必须匹配任意权限码")
	}
	if s.HasPermission("") {
		t.Fatal("空权限码必须返回 false")
	}
	plain := staffAccount(2, "ops", AdminEnabled, *staffRole(3, "ops", "staff.manage"))
	if plain.HasPermission("staff.manage") != true {
		t.Fatal("持有该权限码应返回 true")
	}
	if plain.HasPermission("finance.payout") {
		t.Fatal("未持有的权限码必须返回 false")
	}
}
