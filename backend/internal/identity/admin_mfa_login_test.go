package identity

// admin_mfa_login_test.go —— 管理员登录第二步（AdminService.Login 的 MFA 分支 +
// CompleteMFA + 共用收尾路径）。
//
// 三条必须钉住的行为：
//  1. 已启用 MFA 时**第一步不签令牌**（只发挑战），且**不写成功审计**；
//  2. 第二步成功走与第一步**同一条**收尾（RecordLogin + 成功审计 + 角色汇总）；
//  3. 挑战取即删：错一次码之后同一挑战不可再用。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// stubAdminMFA 是 AdminMFA 的替身（只回答「开没开」与「码对不对」）。
type stubAdminMFA struct {
	enabled     map[uint64]bool
	codes       map[uint64]string // 正确的动态码
	enabledErr  error
	verifyErr   error
	verifyCalls int
}

func (s *stubAdminMFA) Enabled(_ context.Context, adminID uint64) (bool, error) {
	if s.enabledErr != nil {
		return false, s.enabledErr
	}
	return s.enabled[adminID], nil
}

func (s *stubAdminMFA) VerifyForLogin(_ context.Context, adminID uint64, code string) (bool, error) {
	s.verifyCalls++
	if s.verifyErr != nil {
		return false, s.verifyErr
	}
	return s.codes[adminID] != "" && s.codes[adminID] == strings.TrimSpace(code), nil
}

// newAdminSvcWithMFA 构造带 MFA 的 AdminService（替身 + 内存挑战存储）。
func newAdminSvcWithMFA(t *testing.T, repo AdminRepository, rev SessionRevoker,
	mfa AdminMFA, ch MFALoginChallengeStore) *AdminService {
	t.Helper()
	s, err := NewAdminService(repo, realVerifier(t), rev, WithAdminMFA(mfa, ch))
	if err != nil {
		t.Fatalf("NewAdminService: %v", err)
	}
	return s
}

// TestWithAdminMFARequiresBoth 只给一半依赖必须拒绝构造。
func TestWithAdminMFARequiresBoth(t *testing.T) {
	repo := newMemAdmins(testAdmin(1, "admin", testHash(t, "passw0rd-x"), AdminEnabled))
	rev := &memRevoker{}
	v := realVerifier(t)
	if _, err := NewAdminService(repo, v, rev, WithAdminMFA(&stubAdminMFA{}, nil)); err == nil {
		t.Fatal("只给 mfa 不给挑战存储必须拒绝")
	}
	if _, err := NewAdminService(repo, v, rev, WithAdminMFA(nil, newMemChallenges())); err == nil {
		t.Fatal("只给挑战存储不给 mfa 必须拒绝")
	}
	if _, err := NewAdminService(repo, v, rev, WithAdminMFA(nil, nil)); err != nil {
		t.Fatalf("都不给应等价于未装配：%v", err)
	}
}

// TestAdminLoginMFARequired 已启用双因素时第一步只发挑战。
func TestAdminLoginMFARequired(t *testing.T) {
	f := newMFAFixture(t)
	enableMFA(t, f, 1)
	// 让 AdminService 与 MFA 服务读到同一个「已启用」状态。
	admins := newMemAdmins(testAdmin(1, "admin", testHash(t, "passw0rd-x"), AdminEnabled))
	admins.admins[1].MFAEnabled = true
	now := time.Unix(1_700_000_000, 0).UTC()
	admins.admins[1].MFAEnabledAt = &now
	admins.roles[1] = testRole(1, "ops", "user.manage")
	admins.bindings[1] = []uint64{1}

	ch := newMemChallenges()
	svc := newAdminSvcWithMFA(t, admins, &memRevoker{}, f.svc, ch)
	res, err := svc.Login(context.Background(), "admin", []byte("passw0rd-x"), LoginEnv{ClientIP: "1.2.3.4"})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if !res.MFARequired {
		t.Fatal("已启用双因素时必须要求第二步")
	}
	if res.ChallengeToken == "" {
		t.Fatal("必须返回挑战凭证")
	}
	if len(res.Scopes) != 0 || len(res.Roles) != 0 {
		t.Fatalf("第一步不得下发权限清单，得到 scopes=%v roles=%v", res.Scopes, res.Roles)
	}
	if admins.recorded {
		t.Fatal("第一步不得写最近登录（会话还没建立）")
	}
	for _, l := range admins.logs {
		if l.Status == LoginSuccess {
			t.Fatal("第一步不得写登录成功审计")
		}
	}
}

// TestAdminLoginMFAUnwiredRejects 已启用但 MFA 未装配时必须拒绝登录（不得降级）。
func TestAdminLoginMFAUnwiredRejects(t *testing.T) {
	hash := testHash(t, "passw0rd-x")
	admins := newMemAdmins(testAdmin(1, "admin", hash, AdminEnabled))
	now := time.Unix(1_700_000_000, 0).UTC()
	admins.admins[1].MFAEnabled = true
	admins.admins[1].MFAEnabledAt = &now
	svc := newAdminSvc(t, admins, &memRevoker{}) // 不装 MFA
	_, err := svc.Login(context.Background(), "admin", []byte("passw0rd-x"), LoginEnv{})
	if err == nil {
		t.Fatal("已启用双因素但未装配时必须拒绝登录（不得降级为单因子）")
	}
	if !errors.Is(err, ErrMFAUnwired) {
		t.Fatalf("应为 ErrMFAUnwired，得到 %v", err)
	}
}

// TestAdminLoginInconsistentMFARowRejected MFAEnabled 与 MFAEnabledAt 矛盾的行走不通。
func TestAdminLoginInconsistentMFARowRejected(t *testing.T) {
	hash := testHash(t, "passw0rd-x")
	admins := newMemAdmins(testAdmin(1, "admin", hash, AdminEnabled))
	admins.admins[1].MFAEnabled = true // EnabledAt 仍为 nil
	svc := newAdminSvc(t, admins, &memRevoker{})
	if _, err := svc.Login(context.Background(), "admin", []byte("passw0rd-x"), LoginEnv{}); err == nil {
		t.Fatal("自相矛盾的 MFA 行必须拒绝登录")
	}
}

// TestAdminCompleteMFAHappyPath 第二步成功走与第一步同一条收尾。
func TestAdminCompleteMFAHappyPath(t *testing.T) {
	hash := testHash(t, "passw0rd-x")
	admins := newMemAdmins(testAdmin(1, "admin", hash, AdminEnabled))
	now := time.Unix(1_700_000_000, 0).UTC()
	admins.admins[1].MFAEnabled = true
	admins.admins[1].MFAEnabledAt = &now
	admins.roles[1] = testRole(1, "ops", "user.manage")
	admins.bindings[1] = []uint64{1}

	mfa := &stubAdminMFA{
		enabled: map[uint64]bool{1: true},
		codes:   map[uint64]string{1: "123456"},
	}
	ch := newMemChallenges()
	svc := newAdminSvcWithMFA(t, admins, &memRevoker{}, mfa, ch)
	// 第一步：拿挑战。
	first, err := svc.Login(context.Background(), "admin", []byte("passw0rd-x"),
		LoginEnv{ClientIP: "1.2.3.4", Browser: "Mozilla/5.0"})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	// 第二步：换令牌。
	res, err := svc.CompleteMFA(context.Background(), first.ChallengeToken, "123456",
		LoginEnv{ClientIP: "1.2.3.4", Browser: "Mozilla/5.0"})
	if err != nil {
		t.Fatalf("CompleteMFA: %v", err)
	}
	if res.MFARequired {
		t.Fatal("第二步成功后不得再要求 MFA")
	}
	if len(res.Scopes) != 1 || res.Scopes[0] != "user.manage" {
		t.Fatalf("第二步必须汇总权限码，得到 %v", res.Scopes)
	}
	if !admins.recorded {
		t.Fatal("第二步成功必须写最近登录（与第一步共用收尾）")
	}
	var success int
	for _, l := range admins.logs {
		if l.Status == LoginSuccess {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("应恰好一条成功审计，得到 %d（%+v）", success, admins.logs)
	}
}

// TestAdminCompleteMFAConsumesChallenge 挑战取即删：同一凭证第二次必失败。
func TestAdminCompleteMFAConsumesChallenge(t *testing.T) {
	hash := testHash(t, "passw0rd-x")
	admins := newMemAdmins(testAdmin(1, "admin", hash, AdminEnabled))
	now := time.Unix(1_700_000_000, 0).UTC()
	admins.admins[1].MFAEnabled = true
	admins.admins[1].MFAEnabledAt = &now
	admins.roles[1] = testRole(1, "ops", "user.manage")
	admins.bindings[1] = []uint64{1}
	mfa := &stubAdminMFA{enabled: map[uint64]bool{1: true}, codes: map[uint64]string{1: "123456"}}
	ch := newMemChallenges()
	svc := newAdminSvcWithMFA(t, admins, &memRevoker{}, mfa, ch)
	first, err := svc.Login(context.Background(), "admin", []byte("passw0rd-x"), LoginEnv{})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if _, err := svc.CompleteMFA(context.Background(), first.ChallengeToken, "000000", LoginEnv{}); err == nil {
		t.Fatal("错码必须失败")
	}
	// 同一挑战已被消费：即使码对了也必须失败。
	if _, err := svc.CompleteMFA(context.Background(), first.ChallengeToken, "123456", LoginEnv{}); err == nil {
		t.Fatal("挑战已被消费，重试必须失败")
	}
}

// TestAdminCompleteMFAWrongUARejected 环境不符必须失败（同形 401）。
func TestAdminCompleteMFAWrongUARejected(t *testing.T) {
	hash := testHash(t, "passw0rd-x")
	admins := newMemAdmins(testAdmin(1, "admin", hash, AdminEnabled))
	now := time.Unix(1_700_000_000, 0).UTC()
	admins.admins[1].MFAEnabled = true
	admins.admins[1].MFAEnabledAt = &now
	mfa := &stubAdminMFA{enabled: map[uint64]bool{1: true}, codes: map[uint64]string{1: "123456"}}
	ch := newMemChallenges()
	svc := newAdminSvcWithMFA(t, admins, &memRevoker{}, mfa, ch)
	first, err := svc.Login(context.Background(), "admin", []byte("passw0rd-x"),
		LoginEnv{Browser: "Mozilla/5.0 Chrome"})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	_, err = svc.CompleteMFA(context.Background(), first.ChallengeToken, "123456",
		LoginEnv{Browser: "Mozilla/5.0 Firefox"})
	if err == nil {
		t.Fatal("UA 不符必须失败")
	}
	if mfa.verifyCalls != 0 {
		t.Fatal("UA 不符时不得去校验动态码（省一次昂贵比对）")
	}
}

// TestAdminCompleteMFAUnknownChallenge 未知/过期挑战必须同形失败。
func TestAdminCompleteMFAUnknownChallenge(t *testing.T) {
	hash := testHash(t, "passw0rd-x")
	admins := newMemAdmins(testAdmin(1, "admin", hash, AdminEnabled))
	mfa := &stubAdminMFA{enabled: map[uint64]bool{1: true}, codes: map[uint64]string{1: "123456"}}
	svc := newAdminSvcWithMFA(t, admins, &memRevoker{}, mfa, newMemChallenges())
	if _, err := svc.CompleteMFA(context.Background(), "nope", "123456", LoginEnv{}); err == nil {
		t.Fatal("未知挑战必须失败")
	}
	// 空挑战 / 超长挑战是入参错误（422），不是账号枚举信号。
	if _, err := svc.CompleteMFA(context.Background(), "  ", "123456", LoginEnv{}); err == nil {
		t.Fatal("空挑战必须失败")
	}
	if _, err := svc.CompleteMFA(context.Background(), strings.Repeat("a", 300), "123456", LoginEnv{}); err == nil {
		t.Fatal("超长挑战必须失败")
	}
}

// TestAdminCompleteMFADisabledMidChallenge 挑战有效期内账号被禁用必须 403。
func TestAdminCompleteMFADisabledMidChallenge(t *testing.T) {
	hash := testHash(t, "passw0rd-x")
	admins := newMemAdmins(testAdmin(1, "admin", hash, AdminEnabled))
	now := time.Unix(1_700_000_000, 0).UTC()
	admins.admins[1].MFAEnabled = true
	admins.admins[1].MFAEnabledAt = &now
	mfa := &stubAdminMFA{enabled: map[uint64]bool{1: true}, codes: map[uint64]string{1: "123456"}}
	ch := newMemChallenges()
	svc := newAdminSvcWithMFA(t, admins, &memRevoker{}, mfa, ch)
	first, err := svc.Login(context.Background(), "admin", []byte("passw0rd-x"), LoginEnv{})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	admins.admins[1].Status = AdminDisabled
	if _, err := svc.CompleteMFA(context.Background(), first.ChallengeToken, "123456", LoginEnv{}); err == nil {
		t.Fatal("已禁用账号必须拒绝")
	}
}

// 编译期：确认 memMFAState / memMFASetup 等替身真的满足领域契约。
var (
	_ MFARepository          = (*memMFAState)(nil)
	_ MFASetupStore          = (*memMFASetup)(nil)
	_ MFALoginChallengeStore = (*memChallenges)(nil)
	_ MFAEncryptor           = (*mfaTestCipher)(nil)
	_ AdminMFA               = (*stubAdminMFA)(nil)
	_                        = bcrypt.MinCost // 让 bcrypt 导入在只用常量时也成立
)
