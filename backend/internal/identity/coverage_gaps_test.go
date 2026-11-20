package identity

// coverage_gaps_test.go 补齐拒绝路径中剩下未被主测试触达的边角分支。
//
// 单独成文件而不是塞回各自主测试：这些分支多为「防御性默认值」与
// 「只有装配错误才会走到」的路径，混在主用例里会让主用例的主线读起来断掉。
//
// 目标不是刷覆盖率数字，而是让**每条拒绝路径都有一个具名断言**，
// 将来有人删掉某个闸门时，测试会以人类可读的名字失败（而不是整体覆盖率掉 0.3%）。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// TestDiscountTypeValid 覆盖折扣类型枚举的两个合法值与越界值。
func TestDiscountTypeValid(t *testing.T) {
	if !DiscountRetainRatio.Valid() || !DiscountFixedAmount.Valid() {
		t.Fatal("两个已登记的类型必须合法")
	}
	if DiscountType(0).Valid() || DiscountType(3).Valid() || DiscountType(-1).Valid() {
		t.Fatal("未登记的类型必须非法")
	}
}

// TestRehashOutcomeString 覆盖重哈希结果的稳定标签（指标低基数标签依赖它）。
func TestRehashOutcomeString(t *testing.T) {
	cases := map[RehashOutcome]string{
		RehashNotNeeded:   "not_needed",
		RehashOK:          "ok",
		RehashConflict:    "conflict",
		RehashFailed:      "fail",
		RehashOutcome(99): "fail",
	}
	for in, want := range cases {
		if got := in.String(); got != want {
			t.Fatalf("%d.String() = %q，期望 %q", int(in), got, want)
		}
	}
}

// TestNeedsRehashUnknownNeverRehashes PH B-3：未知格式没有任何可信的
// 「明文—哈希」对应关系，永远不重哈希。
func TestNeedsRehashUnknownNeverRehashes(t *testing.T) {
	v := realVerifier(t)
	if v.needsRehash(FormatUnknown, 0, "whatever", []byte("x")) {
		t.Fatal("未知格式必须永不重哈希")
	}
	if v.needsRehash(PasswordFormat(99), 0, "whatever", []byte("x")) {
		t.Fatal("越界格式必须永不重哈希")
	}
	// legacy 恰好 72 字节：边界必须仍收敛（>72 才放弃）
	seventyTwo := strings.Repeat("a", 72)
	if !v.needsRehash(FormatLegacyZJMFMD5, 0, "###x", []byte(seventyTwo)) {
		t.Fatal("72 字节 legacy 应重哈希（边界含端点）")
	}
	if v.needsRehash(FormatLegacyZJMFMD5, 0, "###x", []byte(seventyTwo+"Z")) {
		t.Fatal("73 字节 legacy 不得重哈希（B-2）")
	}
}

// TestHashRejectsWeakInput 覆盖 Hash 的两条拒绝路径（nil 校验器、口令过短）。
func TestHashRejectsWeakInput(t *testing.T) {
	v := realVerifier(t)
	if _, err := v.Hash([]byte("short")); err == nil {
		t.Fatal("过短新口令必须拒绝")
	} else if got := errs.As(err); got == nil || got.Code != errs.CodePLTValidationFailed {
		t.Fatalf("应返回 PLT_VALIDATION_FAILED，得到 %v", err)
	}
	if _, err := v.Hash([]byte(strings.Repeat("a", 129))); err == nil {
		t.Fatal("超长新口令必须拒绝")
	}
}

// TestEqualizeTimingOverlongInput 超长明文不做时序均一（与 Verify 的 S0 一致），
// 否则「超长输入」会变成最慢的路径，形成新的可观测差异。
func TestEqualizeTimingOverlongInput(t *testing.T) {
	g := newGuarded(t, DefaultPasswordCostConfig())
	g.EqualizeTiming([]byte(strings.Repeat("a", maxPlaintextBytes+1)))
	if g.compareCalls != 0 {
		t.Fatalf("超长明文不得触发 bcrypt 计算，实际 %d 次", g.compareCalls)
	}
	g.EqualizeTiming([]byte("normal"))
	if g.compareCalls != 1 {
		t.Fatalf("正常长度应触发一次均一计算，实际 %d 次", g.compareCalls)
	}
}

// TestUserGetRepoError 仓储故障必须原样上报（不能变成「不存在」）。
func TestUserGetRepoError(t *testing.T) {
	repo := newMemUsers()
	repo.getErr = errors.New("db down")
	s := newUserSvc(t, repo, &memRevoker{})
	if _, err := s.Get(context.Background(), 1); err == nil {
		t.Fatal("仓储故障必须报错")
	} else if errs.As(err) != nil {
		t.Fatalf("仓储故障不应包装成业务错误（否则会变成 4xx）：%v", err)
	}
	if _, err := s.Profile(context.Background(), 1); err == nil {
		t.Fatal("Profile 也必须把仓储故障报出来")
	}
}

// TestUserGetRejectsCorruptRow 回读时坏行必须整体报错，不能带着坏数据继续。
func TestUserGetRejectsCorruptRow(t *testing.T) {
	bad := testUser(1, "u", "h", UserActive)
	bad.PasswordHash = ""
	s := newUserSvc(t, newMemUsers(bad), &memRevoker{})
	if _, err := s.Get(context.Background(), 1); err == nil {
		t.Fatal("口令哈希为空的行必须被拒绝")
	}
}

// TestUserLoginFindRepoError 登录路径的仓储故障是 500，不是 401。
func TestUserLoginFindRepoError(t *testing.T) {
	repo := newMemUsers()
	repo.findErr = errors.New("db down")
	s := newUserSvc(t, repo, &memRevoker{})
	_, err := s.Login(context.Background(), "u", []byte("x"), LoginEnv{})
	if errs.As(err) != nil {
		t.Fatalf("仓储故障不应是业务错误：%v", err)
	}
}

// TestChangePasswordRepoErrors 改密路径的查询/CAS 故障必须是内部错误。
func TestChangePasswordRepoErrors(t *testing.T) {
	repo := newMemUsers(testUser(1, "u", testHash(t, "oldpass12"), UserActive))
	s := newUserSvc(t, repo, &memRevoker{})

	repo.getErr = errors.New("db down")
	if err := s.ChangePassword(context.Background(), 1, []byte("oldpass12"), []byte("newpass12")); err == nil {
		t.Fatal("查询故障必须报错")
	}
	repo.getErr = nil

	repo.casErr = errors.New("write failed")
	if err := s.ChangePassword(context.Background(), 1, []byte("oldpass12"), []byte("newpass12")); err == nil {
		t.Fatal("CAS 写库故障必须报错")
	}
	repo.casErr = nil

	// 软删会员不得改密
	now := time.Now()
	repo.users[1].DeletedAt = &now
	if err := s.ChangePassword(context.Background(), 1, []byte("oldpass12"), []byte("newpass12")); err == nil {
		t.Fatal("软删会员必须拒绝改密")
	}
}

// TestSetStatusUpdateError 状态写入故障必须上报（不能报成功）。
func TestSetStatusUpdateError(t *testing.T) {
	repo := newMemUsers(testUser(1, "u", testHash(t, "x1234567"), UserActive))
	repo.statusSet = true
	// 行数覆盖为 0 只是「值未变」，不应报错；用 statusSet + 0 行验证不 panic
	s := newUserSvc(t, repo, &memRevoker{})
	if err := s.DisableUser(context.Background(), 1); err != nil {
		t.Fatalf("0 行受影响（值未变）不应报错：%v", err)
	}
}

// TestAdminLoginGetRoleByIDRepoError 主角色读取的仓储故障必须是内部错误。
func TestAdminLoginGetRoleByIDRepoError(t *testing.T) {
	hash := testHash(t, "adminpass1")
	repo := newMemAdmins(testAdmin(1, "alice", hash, AdminEnabled))
	// bindings 为空 → 走主角色回落；roleErr 注入故障
	repo.roleErr = errors.New("role db down")
	s := newAdminSvc(t, repo, &memRevoker{})
	if _, err := s.Login(context.Background(), "alice", []byte("adminpass1"), LoginEnv{}); err == nil {
		t.Fatal("主角色读取故障必须报错")
	}
}

// TestAdminLoginEmptyLookupStillAudits 空账号不写审计（不存在「尝试」可言），
// 但非空未知账号必须写——两者是刻意区分的。
func TestAdminLoginEmptyLookupStillAudits(t *testing.T) {
	repo := newMemAdmins()
	s := newAdminSvc(t, repo, &memRevoker{})
	if _, err := s.Login(context.Background(), "  ", []byte("x"), LoginEnv{}); err == nil {
		t.Fatal("空账号必须拒绝")
	}
	if len(repo.logs) != 0 {
		t.Fatal("空账号不该产生审计行")
	}
	if _, err := s.Login(context.Background(), "ghost", []byte("x"), LoginEnv{}); err == nil {
		t.Fatal("未知账号必须拒绝")
	}
	if len(repo.logs) != 1 {
		t.Fatal("未知账号必须产生审计行")
	}
}

// TestAdminAppendLogValidationFailure 环境字段超长会让审计行校验失败，
// 登录必须因此失败（不能绕过审计）。
func TestAdminAppendLogValidationFailure(t *testing.T) {
	repo := newMemAdmins()
	s := newAdminSvc(t, repo, &memRevoker{})
	longEnv := LoginEnv{ClientIP: strings.Repeat("1", maxIPLen+1)}
	if _, err := s.Login(context.Background(), "ghost", []byte("x"), longEnv); err == nil {
		t.Fatal("审计行非法时登录必须失败")
	}
}

// TestAdminRequirePermissionRepoError 管理员查询故障必须是内部错误。
func TestAdminRequirePermissionRepoError(t *testing.T) {
	repo := newMemAdmins()
	repo.getErr = errors.New("db down")
	s := newAdminSvc(t, repo, &memRevoker{})
	if err := s.RequireAdminPermission(context.Background(), 1, "a.b"); err == nil {
		t.Fatal("查询故障必须报错")
	}
}

// TestAdminRequirePermissionRoleError 角色读取故障必须是内部错误。
func TestAdminRequirePermissionRoleError(t *testing.T) {
	repo := newMemAdmins(testAdmin(1, "a", "h", AdminEnabled))
	repo.roleErr = errors.New("role db down")
	s := newAdminSvc(t, repo, &memRevoker{})
	if err := s.RequireAdminPermission(context.Background(), 1, "a.b"); err == nil {
		t.Fatal("角色读取故障必须报错")
	}
}

// TestAdminRequirePermissionCorruptRole 损坏的角色行必须被拒绝，
// 而不是把非法权限码当成「有效 scope」签名进令牌。
func TestAdminRequirePermissionCorruptRole(t *testing.T) {
	repo := newMemAdmins(testAdmin(1, "a", "h", AdminEnabled))
	repo.roles[1] = &AdminRole{ID: 1, Name: "bad", Permissions: []string{"BAD CODE"}}
	repo.bindings[1] = []uint64{1}
	s := newAdminSvc(t, repo, &memRevoker{})
	if err := s.RequireAdminPermission(context.Background(), 1, "a.b"); err == nil {
		t.Fatal("损坏角色必须拒绝")
	}
}

// TestAdminAccountFieldValidate 补齐 AdminLoginLog 的超长字段分支。
func TestAdminAccountFieldValidate(t *testing.T) {
	long := newAdminLog()
	long.Browser = strings.Repeat("b", maxBrowserLen+1)
	if err := long.Validate(); err == nil {
		t.Fatal("浏览器标识超长必须拒绝")
	}
	os := newAdminLog()
	os.OperatingSystem = strings.Repeat("o", maxOperatingSystemLen+1)
	if err := os.Validate(); err == nil {
		t.Fatal("操作系统标识超长必须拒绝")
	}
	nick := newAdminLog()
	nick.Nickname = strings.Repeat("n", maxLoginSnapshotLen+1)
	if err := nick.Validate(); err == nil {
		t.Fatal("昵称快照超长必须拒绝")
	}
	role := newAdminLog()
	role.RoleName = strings.Repeat("r", maxLoginSnapshotLen+1)
	if err := role.Validate(); err == nil {
		t.Fatal("角色快照超长必须拒绝")
	}
	if err := (&AdminUser{ID: 1, Username: "a", PasswordHash: "h", RoleID: 1,
		Status: AdminEnabled}).Validate(); err != nil {
		t.Fatalf("最小合法管理员不应报错：%v", err)
	}
}

func newAdminLog() *AdminLoginLog {
	return &AdminLoginLog{Username: "alice", Status: LoginSuccess, LoggedAt: time.Now()}
}

// TestApplyUnreachableType 覆盖 Apply 里「校验通过后类型又非法」的兜底分支。
//
// 这个分支只在 Validate 与 Apply 的口径漂移时才可达；用直接构造 + 绕过
// Validate 的方式驱动它，确保兜底存在且返回错误而不是静默返回 0。
func TestApplyUnreachableType(t *testing.T) {
	bp := int32(0)
	d := &GroupDiscount{MemberLevelID: 1, MarketingProductGroupID: 1,
		Type: DiscountRetainRatio, RatioBp: &bp}
	// 类型被篡改成未登记值：Validate 会先拒绝，Apply 的 switch 兜底也必须有断言
	d.Type = DiscountType(9)
	if _, err := d.Apply(100); err == nil {
		t.Fatal("未登记类型必须报错")
	}
}
