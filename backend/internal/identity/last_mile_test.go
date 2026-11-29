package identity

// last_mile_test.go —— 收尾覆盖少数「只在特定装配/故障下可达」的分支。
//
// 收录原则：每个用例对应一个**具体的缺陷场景**（审计写不进、哈希生成器故障、
// 状态写入失败……），而不是为了凑覆盖率而构造无意义的输入。

import (
	"context"
	"crypto/md5" //nolint:gosec // G401: 生成 legacy 测试向量，与生产 L2 校验同源
	"encoding/hex"
	"errors"
	"golang.org/x/crypto/bcrypt"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
)

// failingGenerateVerifier 让 Hash 的底层生成器失败，用于驱动「生成失败」分支。
func failingGenerateVerifier(t *testing.T) *PasswordVerifier {
	t.Helper()
	v, err := NewPasswordVerifier(PasswordCostConfig{TargetCost: bcrypt.MinCost, MaxCost: defaultMaxCost},
		WithPasswordDeps(PasswordDeps{
			Compare:  func(_, _ []byte) error { return nil },
			Generate: func(_ []byte, _ int) ([]byte, error) { return nil, errors.New("entropy exhausted") },
		}))
	if err != nil {
		t.Fatalf("NewPasswordVerifier: %v", err)
	}
	return v
}

// TestHashGenerateFailure 生成器故障必须是内部错误，且透出 cause 供排查。
func TestHashGenerateFailure(t *testing.T) {
	v := failingGenerateVerifier(t)
	_, err := v.Hash([]byte("Passw0rd!x"))
	if err == nil {
		t.Fatal("生成器故障必须报错")
	}
	if !strings.Contains(err.Error(), "生成口令哈希失败") {
		t.Fatalf("应给出明确的内部错误文案：%v", err)
	}
}

// TestAdminLoginAuditFailureOnEveryBranch 三个失败分支里的审计写失败
// 都必须阻断登录——「无法留痕的尝试」也是安全信息。
func TestAdminLoginAuditFailureOnEveryBranch(t *testing.T) {
	hash := testHash(t, "adminpass1")
	ctx := context.Background()

	t.Run("未知账号分支", func(t *testing.T) {
		repo := newMemAdmins()
		repo.logErr = errors.New("audit down")
		s := newAdminSvc(t, repo, &memRevoker{})
		if _, err := s.Login(ctx, "ghost", []byte("x"), LoginEnv{}); err == nil {
			t.Fatal("审计写失败必须阻断")
		}
	})
	t.Run("口令错误分支", func(t *testing.T) {
		repo := newMemAdmins(testAdmin(1, "alice", hash, AdminEnabled))
		repo.logErr = errors.New("audit down")
		s := newAdminSvc(t, repo, &memRevoker{})
		if _, err := s.Login(ctx, "alice", []byte("wrong"), LoginEnv{}); err == nil {
			t.Fatal("审计写失败必须阻断")
		}
	})
	t.Run("禁用分支", func(t *testing.T) {
		repo := newMemAdmins(testAdmin(2, "bob", hash, AdminDisabled))
		repo.logErr = errors.New("audit down")
		s := newAdminSvc(t, repo, &memRevoker{})
		if _, err := s.Login(ctx, "bob", []byte("adminpass1"), LoginEnv{}); err == nil {
			t.Fatal("审计写失败必须阻断")
		}
	})
}

// TestAdminLoginCorruptRoleBlocksLogin 损坏的角色行必须阻断登录：
// 把非法权限码签进令牌等于把一个畸形 scope 带入整个会话生命周期。
func TestAdminLoginCorruptRoleBlocksLogin(t *testing.T) {
	hash := testHash(t, "adminpass1")
	repo := newMemAdmins(testAdmin(1, "alice", hash, AdminEnabled))
	repo.roles[1] = &AdminRole{ID: 1, Name: "bad", Permissions: []string{"BAD CODE"}}
	repo.bindings[1] = []uint64{1}
	s := newAdminSvc(t, repo, &memRevoker{})
	if _, err := s.Login(context.Background(), "alice", []byte("adminpass1"), LoginEnv{}); err == nil {
		t.Fatal("损坏角色必须阻断登录")
	}
}

// TestAdminLoginSuccessfulAuditAppendError 成功分支的审计写失败同样阻断。
func TestAdminLoginSuccessfulAuditAppendError(t *testing.T) {
	hash := testHash(t, "adminpass1")
	repo := newMemAdmins(testAdmin(1, "alice", hash, AdminEnabled))
	repo.roles[1] = testRole(1, "ops", "user.manage")
	repo.bindings[1] = []uint64{1}
	repo.logErr = errors.New("audit down")
	s := newAdminSvc(t, repo, &memRevoker{})
	if _, err := s.Login(context.Background(), "alice", []byte("adminpass1"), LoginEnv{}); err == nil {
		t.Fatal("审计写失败必须阻断成功分支")
	}
}

// TestUserLoginDeletedRowReturnedByRepo 仓储返回已软删行时登录仍必须失败
// （不能依赖仓储层过滤——那是「契约」而非「保证」）。
func TestUserLoginDeletedRowReturnedByRepo(t *testing.T) {
	hash := testHash(t, "secret123")
	now := nowTime()
	u := testUser(1, "u", hash, UserActive)
	u.DeletedAt = &now
	repo := newMemUsers(u)
	// 绕过 memUsers 的软删过滤，模拟「仓储实现漏了过滤」的输入
	repo.findDeleted = true
	s := newUserSvc(t, repo, &memRevoker{})
	if _, err := s.Login(context.Background(), "u", []byte("secret123"), LoginEnv{}); err == nil {
		t.Fatal("已软删会员必须拒绝登录")
	}
}

// TestUserSetStatusUpdateFailure 状态写入失败必须上报。
func TestUserSetStatusUpdateFailure(t *testing.T) {
	repo := newMemUsers(testUser(1, "u", testHash(t, "x12345678"), UserActive))
	repo.statusErr = errors.New("write failed")
	s := newUserSvc(t, repo, &memRevoker{})
	if err := s.DisableUser(context.Background(), 1); err == nil {
		t.Fatal("状态写入失败必须报错")
	}
}

// TestChangePasswordGuardClauses 补齐改密的三个入口守卫。
func TestChangePasswordGuardClauses(t *testing.T) {
	repo := newMemUsers(testUser(1, "u", testHash(t, "oldpass12"), UserActive))
	s := newUserSvc(t, repo, &memRevoker{})
	ctx := context.Background()

	if err := s.ChangePassword(ctx, 0, []byte("oldpass12"), []byte("newpass12")); err == nil {
		t.Fatal("ID 为 0 必须拒绝")
	}
	// 会员不存在
	if err := s.ChangePassword(ctx, 999, []byte("x"), []byte("newpass12")); err == nil {
		t.Fatal("会员不存在必须拒绝")
	}
	// 已软删
	now := nowTime()
	repo.users[1].DeletedAt = &now
	if err := s.ChangePassword(ctx, 1, []byte("oldpass12"), []byte("newpass12")); err == nil {
		t.Fatal("已软删必须拒绝")
	}
	repo.users[1].DeletedAt = nil
	// 新口令哈希生成失败
	repo.casErr = nil
	svc := &UserService{repo: repo, passwords: failingGenerateVerifier(t), revoker: &memRevoker{}}
	if err := svc.ChangePassword(ctx, 1, []byte("oldpass12"), []byte("newpass12")); err == nil {
		t.Fatal("哈希生成失败必须报错")
	}
}

// TestUserModelEmailOverlong 覆盖邮箱超长（此前只测了手机号）。
func TestUserModelEmailOverlong(t *testing.T) {
	u := testUser(1, "u", "h", UserActive)
	s := strings.Repeat("e", maxAccountLen+1)
	u.Email = &s
	if err := u.Validate(); err == nil {
		t.Fatal("邮箱超长必须拒绝")
	}
}

// TestApplyFallbackBranch 驱动 computePrice 的最终兜底（类型在工作期间被改坏）。
//
// 正常情况下 Validate 会先拒绝未登记类型，所以兜底分支只能直接调用
// computePrice 驱动——这也正是它的用途：Validate 与 computePrice 的
// 口径一旦漂移（例如 Validate 被放宽），这里必须报**内部错误**，
// 而不是静默返回 0（静默 0 意味着所有商品对这些用户免费）。
func TestApplyFallbackBranch(t *testing.T) {
	bp := int32(1)
	d := &GroupDiscount{MemberLevelID: 1, MarketingProductGroupID: 1,
		Type: DiscountRetainRatio, RatioBp: &bp}
	if err := d.Validate(); err != nil {
		t.Fatalf("先构造合法折扣：%v", err)
	}
	d.Type = DiscountType(7)
	if err := d.Validate(); err == nil {
		t.Fatal("未登记类型必须被 Validate 拒绝")
	}
	// 绕过 Validate 直接驱动计价：兜底必须报内部错误而非返回 0
	price, err := d.computePrice(10000)
	if err == nil {
		t.Fatalf("口径漂移必须报错，却返回了价格 %d", price)
	}
	if got := errs.As(err); got == nil || got.Code != errs.CodePLTInternal {
		t.Fatalf("应返回 PLT_INTERNAL（口径漂移是缺陷而非入参错误）：%v", err)
	}
}

// TestRehashBypassesNewPasswordPolicy 是「短旧口令也能收敛」的回归护栏。
//
// 这是本域最容易被「顺手统一策略」改坏的一条：把 Rehash 换成 Hash，短口令
// legacy 用户会在每次登录时收敛失败，弱哈希永久留存，而所有现有测试仍绿
// （因为测试向量的口令都够长）。本用例用 6 位口令固定这一点。
func TestRehashBypassesNewPasswordPolicy(t *testing.T) {
	v := realVerifier(t)
	short := "abc123" // 6 位：低于新口令下限 8，但合法存在于存量数据
	hash, err := v.Rehash([]byte(short))
	if err != nil {
		t.Fatalf("存量短口令必须可重哈希（否则永远停在 md5）：%v", err)
	}
	if !strings.HasPrefix(hash, "$2y$") {
		t.Fatalf("重哈希结果必须是 $2y$，得到 %q", hash)
	}
	verdict, verifyErr := v.Verify(hash, []byte(short))
	if verifyErr != nil || !verdict.OK {
		t.Fatalf("重哈希结果必须能用原口令校验通过：ok=%v err=%v", verdict.OK, verifyErr)
	}
	// 对照：Hash 对同一输入必须拒绝（新口令策略）
	if _, err := v.Hash([]byte(short)); err == nil {
		t.Fatal("Hash 必须拒绝过短的新口令")
	}
	// Rehash 仍然拒绝空口令（调用方跳过 Verify 的防线）
	if _, err := v.Rehash(nil); err == nil {
		t.Fatal("Rehash 必须拒绝空口令")
	}
	var nilV *PasswordVerifier
	if _, err := nilV.Rehash([]byte("x")); err == nil {
		t.Fatal("nil 校验器必须返回内部错误")
	}
}

// TestTryRehashUsesRehashPath 服务层确实走的是 Rehash（短口令 legacy 能收敛）。
func TestTryRehashUsesRehashPath(t *testing.T) {
	shortLegacy := legacyHashOf("abc123")
	repo := newMemUsers(testUser(700, "short-legacy", shortLegacy, UserActive))
	s := newUserSvc(t, repo, &memRevoker{})
	res, err := s.Login(context.Background(), "short-legacy", []byte("abc123"), LoginEnv{})
	if err != nil {
		t.Fatalf("短口令 legacy 用户必须能登录：%v", err)
	}
	if res.Rehash != RehashOK {
		t.Fatalf("短口令 legacy 用户必须能收敛为 bcrypt，得到 %v", res.Rehash)
	}
	if !strings.HasPrefix(repo.users[700].PasswordHash, "$2y$") {
		t.Fatal("库中哈希应已收敛为 $2y$")
	}
}

// legacyHashOf 生成 ZJMF 形态的测试哈希。
func legacyHashOf(plain string) string {
	sum := md5.Sum([]byte(plain)) //nolint:gosec // G401: 测试向量生成，与生产 L2 校验同源
	return "###" + hex.EncodeToString(sum[:])
}

// TestAdminAppendLogValidationError 审计行字段非法（校验失败）必须在写库前拦住。
//
// 直接调用 appendLog 而不是经 Login：Login 会先做 env.Validate，
// 环境非法在更早的一层就被拒绝，永远走不到审计行校验。而 appendLog 是
// 「最后一次把关」——将来若新增调用方漏了前置校验，这里必须仍然拦住。
func TestAdminAppendLogValidationError(t *testing.T) {
	repo := newMemAdmins()
	s := newAdminSvc(t, repo, &memRevoker{})
	env := LoginEnv{Browser: strings.Repeat("b", maxBrowserLen+1)}
	err := s.appendLog(context.Background(), nil, "ghost", "", "", LoginFailed,
		FailureInvalidCredentials, env, nowTime())
	if err == nil {
		t.Fatal("审计行校验失败必须报错")
	}
	if len(repo.logs) != 0 {
		t.Fatal("校验失败时不得写库")
	}
}

// TestChangePasswordDeletedRowFromRepo 仓储漏过滤时服务层仍必须拒绝改密。
func TestChangePasswordDeletedRowFromRepo(t *testing.T) {
	repo := newMemUsers(testUser(1, "u", testHash(t, "oldpass12"), UserActive))
	now := nowTime()
	repo.users[1].DeletedAt = &now
	repo.getDeleted = true
	s := newUserSvc(t, repo, &memRevoker{})
	if err := s.ChangePassword(context.Background(), 1, []byte("oldpass12"), []byte("newpass12")); err == nil {
		t.Fatal("服务层必须二次校验软删（不能依赖仓储契约）")
	}
}

// TestAdminLogBrowserOverlongOnSuccess 覆盖审计行成功分支的字段校验。
func TestAdminLogBrowserOverlongOnSuccess(t *testing.T) {
	l := newAdminLog()
	l.ClientIP = strings.Repeat("1", maxIPLen+1)
	if err := l.Validate(); err == nil {
		t.Fatal("IP 超长必须拒绝")
	}
}
