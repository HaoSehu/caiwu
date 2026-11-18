package identity

// zero_guards_test.go —— 「零值/半装配服务」与「仓储故障」的拒绝路径。
//
// 这两类路径之所以单独成文件：它们**不是业务分支**，而是装配缺陷与基础设施
// 故障的护栏。混在主线用例里会让人误以为它们是正常流程的一部分。
//
// 零值服务（`var s *UserService`）在生产里不该出现，但一旦出现（构造被跳过、
// 结构体字面量初始化、测试替身漏填字段），必须返回内部错误而不是 panic——
// 一个请求的 500 可以定位，进程崩溃会把整批在线请求一起带走。

import (
	"context"
	"errors"
	"testing"
)

// TestZeroValueServicesReturnInternalError 覆盖所有服务的零值守卫。
func TestZeroValueServicesReturnInternalError(t *testing.T) {
	ctx := context.Background()
	var us *UserService
	var as *AdminService
	var ls *LevelService
	var vs *VerificationService

	if _, err := us.Get(ctx, 1); err == nil {
		t.Fatal("零值 UserService.Get 必须返回内部错误")
	}
	if _, err := us.Login(ctx, "u", []byte("x"), LoginEnv{}); err == nil {
		t.Fatal("零值 UserService.Login 必须返回内部错误")
	}
	if err := us.EnableUser(ctx, 1); err == nil {
		t.Fatal("零值 UserService.EnableUser 必须返回内部错误")
	}
	if err := us.ChangePassword(ctx, 1, []byte("a"), []byte("b")); err == nil {
		t.Fatal("零值 UserService.ChangePassword 必须返回内部错误")
	}
	if err := us.RevokeAllSessions(ctx, 1); err == nil {
		t.Fatal("零值 UserService.RevokeAllSessions 必须返回内部错误")
	}
	if _, err := us.Profile(ctx, 1); err == nil {
		t.Fatal("零值 UserService.Profile 必须返回内部错误")
	}

	if _, err := as.Login(ctx, "a", []byte("x"), LoginEnv{}); err == nil {
		t.Fatal("零值 AdminService.Login 必须返回内部错误")
	}
	if err := as.DisableAdmin(ctx, 1); err == nil {
		t.Fatal("零值 AdminService.DisableAdmin 必须返回内部错误")
	}
	if err := as.RevokeAllSessions(ctx, 1); err == nil {
		t.Fatal("零值 AdminService.RevokeAllSessions 必须返回内部错误")
	}

	if _, err := ls.ListEnabled(ctx); err == nil {
		t.Fatal("零值 LevelService 必须返回内部错误")
	}
	if err := vs.Transition(ctx, 1, VerificationPending, ""); err == nil {
		t.Fatal("零值 VerificationService 必须返回内部错误")
	}
}

// TestAdminServiceGuards 覆盖 AdminService 的拒绝路径。
func TestAdminServiceGuards(t *testing.T) {
	ctx := context.Background()
	repo := newMemAdmins()
	s := newAdminSvc(t, repo, &memRevoker{})

	// 账号查询的仓储故障是 500（不是 401）
	repo.findErr = errors.New("db down")
	if _, err := s.Login(ctx, "a", []byte("x"), LoginEnv{}); err == nil {
		t.Fatal("查询故障必须报错")
	}
	repo.findErr = nil

	// DisableAdmin：ID 为 0 是入参错误
	if err := s.DisableAdmin(ctx, 0); err == nil {
		t.Fatal("ID 为 0 必须拒绝")
	}
	// 不存在的管理员 → 404
	if err := s.DisableAdmin(ctx, 1); err == nil {
		t.Fatal("不存在的管理员必须拒绝")
	}

	// DisableAdmin 的构造缺失（只可能来自手工装配）同样要拒绝
	half := &AdminService{repo: repo, revoker: &memRevoker{}}
	if err := half.DisableAdmin(ctx, 1); err == nil {
		t.Fatal("半装配服务必须拒绝")
	}
}

// TestUserServiceRepoFaults 覆盖 UserService 里尚未触达的仓储故障分支。
func TestUserServiceRepoFaults(t *testing.T) {
	ctx := context.Background()
	repo := newMemUsers(testUser(1, "u", testHash(t, "x12345678"), UserActive))
	s := newUserSvc(t, repo, &memRevoker{})

	// setStatus：查询故障
	repo.getErr = errors.New("db down")
	if err := s.DisableUser(ctx, 1); err == nil {
		t.Fatal("setStatus 查询故障必须报错")
	}
	repo.getErr = nil

	// setStatus：非法状态（通过内部调用绕过公开 API 的常量约束）
	if err := s.setStatus(ctx, 1, UserStatus(9)); err == nil {
		t.Fatal("非法状态必须拒绝")
	}

	// ChangePassword：新口令哈希失败（口令 >72 字节但 <8 字符不可能，
	// 所以用「依赖被替换成失败」的方式驱动）
	repo.casErr = errors.New("write failed")
	if err := s.ChangePassword(ctx, 1, []byte("x12345678"), []byte("y12345678")); err == nil {
		t.Fatal("CAS 写库故障必须报错")
	}
	repo.casErr = nil

	// ChangePassword：会员不存在
	if err := s.ChangePassword(ctx, 999, []byte("x"), []byte("y12345678")); err == nil {
		t.Fatal("会员不存在必须拒绝")
	}

	// tryRehash：生成器故障时必须报告 fail（登录仍成功）
	repo.casErr = nil
	badGen := &UserService{repo: repo, passwords: failingGenerateVerifier(t), revoker: &memRevoker{}}
	u := testUser(2, "u2", "###fea34f098fbb41e435e2af2d263e06d9", UserActive)
	if got := badGen.tryRehash(ctx, u, []byte("legacy-old-pass")); got != RehashFailed {
		t.Fatalf("生成器故障应报告 fail，得到 %v", got)
	}
}

// TestUserLoginZeroPasswordVerifierDisabled 半装配服务（缺口令校验器）必须拒绝。
func TestUserLoginZeroPasswordVerifierDisabled(t *testing.T) {
	half := &UserService{repo: newMemUsers(), revoker: &memRevoker{}}
	if _, err := half.Login(context.Background(), "u", []byte("x"), LoginEnv{}); err == nil {
		t.Fatal("缺口令校验器时登录必须拒绝")
	}
	half2 := &UserService{repo: newMemUsers(), passwords: realVerifier(t)}
	if err := half2.ChangePassword(context.Background(), 1, []byte("a"), []byte("b")); err == nil {
		t.Fatal("缺吊销器时改密必须拒绝")
	}
}
