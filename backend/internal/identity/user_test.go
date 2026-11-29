package identity

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"caiwu/reconstruction/internal/platform/errs"
)

// memUsers 是 UserRepository 的内存实现，刻意模拟真实 CAS 语义：
// `UpdatePasswordCAS` 只在「库中哈希 == 调用方给出的旧哈希」时才写入。
type memUsers struct {
	users map[uint64]*User
	// getErr / findErr 注入仓储故障
	getErr  error
	findErr error
	// casRows 覆盖 CAS 返回行数（默认按真实语义计算）
	casRows int64
	casSet  bool
	// casErr 注入写库故障
	casErr error
	// statusRows 覆盖状态写入行数
	statusRows int64
	statusSet  bool
	statusErr  error
	recordErr  error
	recorded   []string
	statuses   map[uint64]UserStatus
	// findDeleted 让 FindByAccount 返回已软删的行，模拟「仓储实现漏了过滤」
	findDeleted bool
	// getDeleted 让 Get 返回已软删的行（同上，用于覆盖服务层的二次防护）
	getDeleted bool
}

// nowTime 是测试统一取时刻的入口（避免各文件各写一遍 time.Now）。
func nowTime() time.Time { return time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC) }

func newMemUsers(users ...*User) *memUsers {
	m := &memUsers{
		users:    map[uint64]*User{},
		statuses: map[uint64]UserStatus{},
	}
	for _, u := range users {
		c := *u
		m.users[u.ID] = &c
		m.statuses[u.ID] = u.Status
	}
	return m
}

func (m *memUsers) FindByAccount(_ context.Context, account string) (*User, error) {
	if m.findErr != nil {
		return nil, m.findErr
	}
	for _, u := range m.users {
		if u.Account == account && (m.findDeleted || !u.IsDeleted()) {
			c := *u
			return &c, nil
		}
	}
	return nil, ErrUserNotFound
}

func (m *memUsers) Get(_ context.Context, id uint64) (*User, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	u, ok := m.users[id]
	if !ok || (u.IsDeleted() && !m.getDeleted) {
		return nil, ErrUserNotFound
	}
	c := *u
	return &c, nil
}

func (m *memUsers) UpdatePasswordCAS(_ context.Context, id uint64, oldHash, newHash string,
	algo PasswordAlgo, _ time.Time) (int64, error) {
	if m.casErr != nil {
		return 0, m.casErr
	}
	if m.casSet {
		return m.casRows, nil
	}
	u, ok := m.users[id]
	if !ok || u.IsDeleted() || u.PasswordHash != oldHash {
		return 0, nil
	}
	u.PasswordHash = newHash
	u.PasswordAlgo = algo
	return 1, nil
}

func (m *memUsers) UpdateStatus(_ context.Context, id uint64, status UserStatus) (int64, error) {
	if m.statusErr != nil {
		return 0, m.statusErr
	}
	if m.statusSet {
		return m.statusRows, nil
	}
	u, ok := m.users[id]
	if !ok {
		return 0, nil
	}
	u.Status = status
	m.statuses[id] = status
	return 1, nil
}

func (m *memUsers) RecordLogin(_ context.Context, id uint64, clientIP string, _ time.Time) error {
	if m.recordErr != nil {
		return m.recordErr
	}
	m.recorded = append(m.recorded, clientIP)
	if u, ok := m.users[id]; ok {
		u.LastLoginIP = &clientIP
	}
	return nil
}

// memRevoker 记录吊销调用，可注入失败。
type memRevoker struct {
	calls []string // "principal/sub"
	err   error
}

func (r *memRevoker) RevokeAllSessions(_ context.Context, principal, subject string) error {
	r.calls = append(r.calls, principal+"/"+subject)
	return r.err
}

func testUser(id uint64, account, hash string, status UserStatus) *User {
	return &User{
		ID: id, Account: account, PasswordHash: hash,
		PasswordAlgo: PasswordAlgoBcrypt, CustomerType: CustomerPersonal,
		VerificationStatus: VerificationNone, Status: status,
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
}

func testHash(t *testing.T, plain string) string {
	t.Helper()
	v, err := NewPasswordVerifier(PasswordCostConfig{TargetCost: bcrypt.MinCost, MaxCost: defaultMaxCost})
	if err != nil {
		t.Fatalf("NewPasswordVerifier: %v", err)
	}
	h, err := v.Hash([]byte(plain))
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	return h
}

func newUserSvc(t *testing.T, repo UserRepository, rev SessionRevoker) *UserService {
	t.Helper()
	v := realVerifier(t)
	s, err := NewUserService(repo, v, rev)
	if err != nil {
		t.Fatalf("NewUserService: %v", err)
	}
	return s
}

// TestNewUserServiceFailClosed 覆盖构造器的三个 nil 依赖。
func TestNewUserServiceFailClosed(t *testing.T) {
	v := realVerifier(t)
	rev := &memRevoker{}
	repo := newMemUsers()
	if _, err := NewUserService(nil, v, rev); err == nil {
		t.Fatal("nil repo 必须拒绝构造")
	}
	if _, err := NewUserService(repo, nil, rev); err == nil {
		t.Fatal("nil 口令校验器必须拒绝构造")
	}
	if _, err := NewUserService(repo, v, nil); err == nil {
		t.Fatal("nil 吊销器必须拒绝构造（禁用用户时必须能吊销全部会话）")
	}
	if _, err := NewUserService(repo, v, rev, WithUserClock(nil)); err == nil {
		t.Fatal("nil 时钟必须拒绝构造")
	}
}

// TestLoginSuccessAndRehash 登录成功且 legacy 哈希被惰性收敛为 $2y$。
func TestLoginSuccessAndRehash(t *testing.T) {
	legacyHash := "###fea34f098fbb41e435e2af2d263e06d9" // legacy-old-pass
	repo := newMemUsers(testUser(501, "legacy@example.com", legacyHash, UserActive))
	rev := &memRevoker{}
	s := newUserSvc(t, repo, rev)

	res, err := s.Login(context.Background(), "legacy@example.com", []byte("legacy-old-pass"), LoginEnv{ClientIP: "1.2.3.4"})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if res.Rehash != RehashOK {
		t.Fatalf("legacy 登录应触发重哈希，得到 %v", res.Rehash)
	}
	if !strings.HasPrefix(repo.users[501].PasswordHash, "$2y$") {
		t.Fatalf("重哈希后必须是 $2y$，得到 %q", repo.users[501].PasswordHash[:4])
	}
	if repo.users[501].PasswordAlgo != PasswordAlgoBcrypt {
		t.Fatalf("重哈希后 password_algo 应为 bcrypt，得到 %q", repo.users[501].PasswordAlgo)
	}
	if !res.LoginRecorded {
		t.Fatal("最近登录应写入")
	}
	if len(rev.calls) != 0 {
		t.Fatal("登录成功不得吊销会话")
	}
}

// TestLoginBcrypt12NoRehash 已是最新形态时不写库。
func TestLoginBcrypt12NoRehash(t *testing.T) {
	hash := testHash(t, "secret123")
	repo := newMemUsers(testUser(502, "u2", hash, UserActive))
	s := newUserSvc(t, repo, &memRevoker{})
	res, err := s.Login(context.Background(), "u2", []byte("secret123"), LoginEnv{})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if res.Rehash != RehashNotNeeded {
		t.Fatalf("$2y$12 不应重哈希，得到 %v", res.Rehash)
	}
}

// TestLoginRejections 覆盖登录的拒绝路径，且断言**对外同形**。
func TestLoginRejections(t *testing.T) {
	hash := testHash(t, "secret123")
	rehash2a := "$2a$12$5Mvw/Sm0zNpmze/87M2tJOiWTnhYqRdlcQoPkEKJOGXnxVHrf9YLy" // secret123
	repo := newMemUsers(
		testUser(510, "wrong-pass", hash, UserActive),
		testUser(511, "disabled", hash, UserDisabled),
		testUser(512, "bad-storage", "$argon2id$v=19$m=1$abc", UserActive),
		testUser(513, "legacy2a", rehash2a, UserActive),
	)
	deleted := testUser(514, "deleted", hash, UserActive)
	now := time.Now()
	deleted.DeletedAt = &now
	repo.users[514] = deleted

	s := newUserSvc(t, repo, &memRevoker{})
	cases := []struct {
		name     string
		account  string
		plain    string
		wantCode errs.Code
	}{
		{"口令错", "wrong-pass", "wrong", errs.CodeIDNUnauthenticated},
		{"账号不存在", "ghost", "secret123", errs.CodeIDNUnauthenticated},
		{"已软删", "deleted", "secret123", errs.CodeIDNUnauthenticated},
		{"存储值损坏", "bad-storage", "secret123", errs.CodeIDNUnauthenticated},
		{"账号禁用（口令正确）", "disabled", "secret123", errs.CodeIDNAccountDisabled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.Login(context.Background(), tc.account, []byte(tc.plain), LoginEnv{})
			got := errs.As(err)
			if got == nil || got.Code != tc.wantCode {
				t.Fatalf("期望错误码 %s，得到 %v", tc.wantCode, err)
			}
		})
	}

	// 细节不得泄露：三种 401 的 Detail 必须完全一致（空）
	_, e1 := s.Login(context.Background(), "ghost", []byte("x"), LoginEnv{})
	_, e2 := s.Login(context.Background(), "wrong-pass", []byte("x"), LoginEnv{})
	if errs.As(e1).Detail != errs.As(e2).Detail {
		t.Fatalf("账号不存在与口令错的 detail 必须同形：%q vs %q",
			errs.As(e1).Detail, errs.As(e2).Detail)
	}

	// 2a 前缀在口令正确时收敛
	res, err := s.Login(context.Background(), "legacy2a", []byte("secret123"), LoginEnv{})
	if err != nil {
		t.Fatalf("Login(2a): %v", err)
	}
	if res.Rehash != RehashOK {
		t.Fatalf("2a 前缀应重哈希为 2y，得到 %v", res.Rehash)
	}
}

// TestLoginEmptyAccountAndBadEnv 入参拒绝。
func TestLoginEmptyAccountAndBadEnv(t *testing.T) {
	s := newUserSvc(t, newMemUsers(), &memRevoker{})
	if _, err := s.Login(context.Background(), "   ", []byte("x"), LoginEnv{}); err == nil {
		t.Fatal("空账号必须拒绝")
	} else if got := errs.As(err); got == nil || got.Code != errs.CodeIDNUnauthenticated {
		t.Fatalf("空账号应返回 IDN_UNAUTHENTICATED，得到 %v", err)
	}
	long := LoginEnv{ClientIP: strings.Repeat("1", maxIPLen+1)}
	if _, err := s.Login(context.Background(), "u", []byte("x"), long); err == nil {
		t.Fatal("超长 IP 必须拒绝")
	} else if got := errs.As(err); got == nil || got.Code != errs.CodePLTValidationFailed {
		t.Fatalf("超长 IP 应返回 PLT_VALIDATION_FAILED，得到 %v", err)
	}
}

// TestLoginRepoErrorIs500 仓储故障不能伪装成「口令错」。
func TestLoginRepoErrorIs500(t *testing.T) {
	repo := newMemUsers()
	repo.findErr = errors.New("db down")
	s := newUserSvc(t, repo, &memRevoker{})
	_, err := s.Login(context.Background(), "u", []byte("x"), LoginEnv{})
	if errs.As(err) != nil {
		t.Fatalf("仓储故障不应是业务错误：%v", err)
	}
	if !strings.Contains(err.Error(), "db down") {
		t.Fatalf("应保留内部原因供日志排查：%v", err)
	}
}

// TestLoginRehashConflict 与 TestLoginRehashWriteFailure：重哈希失败不影响登录（D-4）。
func TestLoginRehashConflict(t *testing.T) {
	legacyHash := "###fea34f098fbb41e435e2af2d263e06d9"
	repo := newMemUsers(testUser(520, "legacy-conflict", legacyHash, UserActive))
	repo.casSet, repo.casRows = true, 0
	s := newUserSvc(t, repo, &memRevoker{})
	res, err := s.Login(context.Background(), "legacy-conflict", []byte("legacy-old-pass"), LoginEnv{})
	if err != nil {
		t.Fatalf("CAS 冲突不得让登录失败：%v", err)
	}
	if res.Rehash != RehashConflict {
		t.Fatalf("应报告 conflict，得到 %v", res.Rehash)
	}

	repo2 := newMemUsers(testUser(521, "legacy-werr", legacyHash, UserActive))
	repo2.casErr = errors.New("write failed")
	s2 := newUserSvc(t, repo2, &memRevoker{})
	res2, err := s2.Login(context.Background(), "legacy-werr", []byte("legacy-old-pass"), LoginEnv{})
	if err != nil {
		t.Fatalf("写库失败不得让登录失败：%v", err)
	}
	if res2.Rehash != RehashFailed {
		t.Fatalf("应报告 fail，得到 %v", res2.Rehash)
	}
	if repo2.users[521].PasswordHash != legacyHash {
		t.Fatal("写失败时库中哈希不得改变")
	}
}

// TestLoginRecordFailureKeepsLogin 最近登录写失败不影响登录结论。
func TestLoginRecordFailureKeepsLogin(t *testing.T) {
	hash := testHash(t, "secret123")
	repo := newMemUsers(testUser(522, "rec-fail", hash, UserActive))
	repo.recordErr = errors.New("record failed")
	s := newUserSvc(t, repo, &memRevoker{})
	res, err := s.Login(context.Background(), "rec-fail", []byte("secret123"), LoginEnv{})
	if err != nil {
		t.Fatalf("最近登录写失败不得让登录失败：%v", err)
	}
	if res.LoginRecorded {
		t.Fatal("应报告「未记录」")
	}
}

// TestDisableUserRevokesAllSessions 禁用必须吊销**全部**会话（C-IDN-025）。
func TestDisableUserRevokesAllSessions(t *testing.T) {
	hash := testHash(t, "secret123")
	repo := newMemUsers(testUser(530, "u530", hash, UserActive))
	rev := &memRevoker{}
	s := newUserSvc(t, repo, rev)
	if err := s.DisableUser(context.Background(), 530); err != nil {
		t.Fatalf("DisableUser: %v", err)
	}
	if repo.statuses[530] != UserDisabled {
		t.Fatal("状态应已落库为禁用")
	}
	if len(rev.calls) != 1 || rev.calls[0] != "client/530" {
		t.Fatalf("必须吊销 client/530 的全部会话，实际 %v", rev.calls)
	}
}

// TestDisableUserRevokeFailureSurfaces 吊销失败必须报错，不能假装成功。
func TestDisableUserRevokeFailureSurfaces(t *testing.T) {
	hash := testHash(t, "secret123")
	repo := newMemUsers(testUser(531, "u531", hash, UserActive))
	rev := &memRevoker{err: errors.New("redis down")}
	s := newUserSvc(t, repo, rev)
	err := s.DisableUser(context.Background(), 531)
	if err == nil {
		t.Fatal("吊销失败必须返回错误")
	}
	if got := errs.As(err); got == nil || got.Code != errs.CodePLTInternal {
		t.Fatalf("应返回 PLT_INTERNAL，得到 %v", err)
	}
	if repo.statuses[531] != UserDisabled {
		t.Fatal("状态仍需已落库（先禁用再吊销，不留「已吊销未禁用」窗口）")
	}
}

// TestEnableUserDoesNotRevoke 启用不吊销。
func TestEnableUserDoesNotRevoke(t *testing.T) {
	hash := testHash(t, "secret123")
	repo := newMemUsers(testUser(532, "u532", hash, UserDisabled))
	rev := &memRevoker{}
	s := newUserSvc(t, repo, rev)
	if err := s.EnableUser(context.Background(), 532); err != nil {
		t.Fatalf("EnableUser: %v", err)
	}
	if repo.statuses[532] != UserActive {
		t.Fatal("状态应已启用")
	}
	if len(rev.calls) != 0 {
		t.Fatalf("启用不得吊销会话，实际 %v", rev.calls)
	}
}

// TestSetStatusRejections 覆盖状态变更的拒绝路径。
func TestSetStatusRejections(t *testing.T) {
	repo := newMemUsers(testUser(540, "u540", testHash(t, "secret123"), UserActive))
	rev := &memRevoker{}
	s := newUserSvc(t, repo, rev)

	if err := s.DisableUser(context.Background(), 0); err == nil {
		t.Fatal("ID 为 0 必须拒绝")
	} else if errs.As(err).Code != errs.CodePLTValidationFailed {
		t.Fatalf("应返回 PLT_VALIDATION_FAILED，得到 %v", err)
	}
	err := s.DisableUser(context.Background(), 999)
	if err == nil {
		t.Fatal("不存在的会员必须拒绝")
	}
	if errs.As(err).Code != errs.CodePLTNotFound {
		t.Fatalf("应返回 PLT_NOT_FOUND，得到 %v", err)
	}
	if len(rev.calls) != 0 {
		t.Fatal("不存在的会员不得触发吊销")
	}
	var zero *UserService
	if err := zero.DisableUser(context.Background(), 1); err == nil {
		t.Fatal("零值服务必须返回内部错误")
	}
}

// TestChangePassword 覆盖改密成功与拒绝路径。
func TestChangePassword(t *testing.T) {
	oldHash := testHash(t, "oldpass12")
	repo := newMemUsers(testUser(550, "u550", oldHash, UserActive))
	rev := &memRevoker{}
	s := newUserSvc(t, repo, rev)

	if err := s.ChangePassword(context.Background(), 550, []byte("oldpass12"), []byte("newpass12")); err != nil {
		t.Fatalf("ChangePassword: %v", err)
	}
	if !strings.HasPrefix(repo.users[550].PasswordHash, "$2y$") {
		t.Fatal("新口令必须是 $2y$")
	}
	if len(rev.calls) != 1 || rev.calls[0] != "client/550" {
		t.Fatalf("改密必须吊销全部会话，实际 %v", rev.calls)
	}
	// 新口令可登录
	if _, err := s.Login(context.Background(), "u550", []byte("newpass12"), LoginEnv{}); err != nil {
		t.Fatalf("新口令应可登录：%v", err)
	}

	// 当前口令错 → 422（不是 403）
	err := s.ChangePassword(context.Background(), 550, []byte("wrongpass1"), []byte("another12"))
	if got := errs.As(err); got == nil || got.Code != errs.CodePLTValidationFailed {
		t.Fatalf("当前口令错应返回 PLT_VALIDATION_FAILED，得到 %v", err)
	}
	// 新口令过短
	if shortErr := s.ChangePassword(context.Background(), 550, []byte("newpass12"), []byte("short")); shortErr == nil {
		t.Fatal("过短新口令必须拒绝")
	}
	// 禁用账号不能改密
	repo.users[550].Status = UserDisabled
	err = s.ChangePassword(context.Background(), 550, []byte("newpass12"), []byte("another12"))
	if got := errs.As(err); got == nil || got.Code != errs.CodeIDNAccountDisabled {
		t.Fatalf("禁用账号改密应返回 IDN_ACCOUNT_DISABLED，得到 %v", err)
	}
}

// TestChangePasswordCASConflict 并发改密不得覆盖。
func TestChangePasswordCASConflict(t *testing.T) {
	repo := newMemUsers(testUser(551, "u551", testHash(t, "oldpass12"), UserActive))
	repo.casSet, repo.casRows = true, 0
	s := newUserSvc(t, repo, &memRevoker{})
	err := s.ChangePassword(context.Background(), 551, []byte("oldpass12"), []byte("newpass12"))
	if err == nil {
		t.Fatal("CAS 冲突必须报错")
	}
	if got := errs.As(err); got == nil || got.Code != errs.CodePLTValidationFailed {
		t.Fatalf("CAS 冲突应返回 PLT_VALIDATION_FAILED，得到 %v", err)
	}
}

// TestChangePasswordRevokeFailureSurfaces 改密成功但吊销失败必须报错。
func TestChangePasswordRevokeFailureSurfaces(t *testing.T) {
	repo := newMemUsers(testUser(552, "u552", testHash(t, "oldpass12"), UserActive))
	rev := &memRevoker{err: errors.New("redis down")}
	s := newUserSvc(t, repo, rev)
	err := s.ChangePassword(context.Background(), 552, []byte("oldpass12"), []byte("newpass12"))
	if got := errs.As(err); got == nil || got.Code != errs.CodePLTInternal {
		t.Fatalf("吊销失败应返回 PLT_INTERNAL，得到 %v", err)
	}
}

// TestRevokeAllSessionsStandalone 只做吊销的补偿入口。
func TestRevokeAllSessionsStandalone(t *testing.T) {
	repo := newMemUsers()
	rev := &memRevoker{}
	s := newUserSvc(t, repo, rev)
	if err := s.RevokeAllSessions(context.Background(), 560); err != nil {
		t.Fatalf("RevokeAllSessions: %v", err)
	}
	if len(rev.calls) != 1 || rev.calls[0] != "client/560" {
		t.Fatalf("应吊销 client/560，实际 %v", rev.calls)
	}
	if err := s.RevokeAllSessions(context.Background(), 0); err == nil {
		t.Fatal("ID 为 0 必须拒绝")
	}
	rev.err = errors.New("redis down")
	if err := s.RevokeAllSessions(context.Background(), 560); err == nil {
		t.Fatal("吊销失败必须报错")
	}
}

// TestGetAndProfile 覆盖查询与脱敏视图。
func TestGetAndProfile(t *testing.T) {
	phone := "13800001111"
	masked := "138****1111"
	email := "a@b.c"
	u := testUser(570, "u570", testHash(t, "secret123"), UserActive)
	u.Phone = &phone
	u.PhoneMasked = &masked
	u.Email = &email
	repo := newMemUsers(u)
	s := newUserSvc(t, repo, &memRevoker{})

	got, err := s.Get(context.Background(), 570)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Account != "u570" || got.PasswordHash == "" {
		t.Fatal("Get 应返回完整视图")
	}
	prof, err := s.Profile(context.Background(), 570)
	if err != nil {
		t.Fatalf("Profile: %v", err)
	}
	if prof.PhoneMasked == nil || *prof.PhoneMasked != masked {
		t.Fatal("Profile 必须只回脱敏手机号")
	}
	if _, err := s.Get(context.Background(), 0); err == nil {
		t.Fatal("ID 为 0 必须拒绝")
	}
	if _, err := s.Get(context.Background(), 999); err == nil {
		t.Fatal("不存在必须拒绝")
	} else if errs.As(err).Code != errs.CodePLTNotFound {
		t.Fatalf("应返回 PLT_NOT_FOUND，得到 %v", err)
	}
}

// TestUserModelValidate 覆盖会员行校验的拒绝路径。
func TestUserModelValidate(t *testing.T) {
	good := testUser(1, "acc", "hash", UserActive)
	if err := good.Validate(); err != nil {
		t.Fatalf("合法行不应报错：%v", err)
	}
	cases := []struct {
		name   string
		mutate func(*User)
	}{
		{"nil", nil},
		{"ID 为 0", func(u *User) { u.ID = 0 }},
		{"账号为空", func(u *User) { u.Account = "  " }},
		{"账号超长", func(u *User) { u.Account = strings.Repeat("a", maxAccountLen+1) }},
		{"哈希为空", func(u *User) { u.PasswordHash = "" }},
		{"algo 非法", func(u *User) { u.PasswordAlgo = "md5" }},
		{"客户类型非法", func(u *User) { u.CustomerType = "vip" }},
		{"实名状态非法", func(u *User) { u.VerificationStatus = 9 }},
		{"状态非法", func(u *User) { u.Status = 9 }},
		{"负消费", func(u *User) { u.TotalSalesCents = -1 }},
		{"手机号超长", func(u *User) { s := strings.Repeat("1", maxPhoneLen+1); u.Phone = &s }},
		{"实名姓名超长", func(u *User) { u.RealName = strings.Repeat("名", maxRealNameLen+1) }},
		{"认证说明超长", func(u *User) { u.VerificationMessage = strings.Repeat("x", maxVerificationMessage+1) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var u *User
			if tc.mutate == nil {
				if err := u.Validate(); err == nil {
					t.Fatal("nil 必须拒绝")
				}
				return
			}
			c := *good
			tc.mutate(&c)
			if err := c.Validate(); err == nil {
				t.Fatal("应拒绝")
			}
		})
	}
}

// TestUserLoginAllowed 覆盖登录前的状态判定。
func TestUserLoginAllowed(t *testing.T) {
	var nilUser *User
	if err := nilUser.LoginAllowed(); err == nil {
		t.Fatal("nil 必须拒绝")
	}
	now := time.Now()
	deleted := testUser(1, "a", "h", UserActive)
	deleted.DeletedAt = &now
	if err := deleted.LoginAllowed(); err == nil {
		t.Fatal("软删必须拒绝")
	}
	if err := testUser(2, "b", "h", UserDisabled).LoginAllowed(); err == nil {
		t.Fatal("禁用必须拒绝")
	} else if errs.As(err).Code != errs.CodeIDNAccountDisabled {
		t.Fatalf("禁用应返回 IDN_ACCOUNT_DISABLED，得到 %v", err)
	}
	if err := testUser(3, "c", "h", UserActive).LoginAllowed(); err != nil {
		t.Fatalf("正常账号应放行：%v", err)
	}
}

// TestUserStatusAndCustomerTypeValid 覆盖枚举 Valid。
func TestUserStatusAndCustomerTypeValid(t *testing.T) {
	if UserDisabled.Valid() != true || UserActive.Valid() != true || UserStatus(9).Valid() {
		t.Fatal("UserStatus.Valid 错误")
	}
	if !CustomerPersonal.Valid() || !CustomerEnterprise.Valid() || !CustomerChannel.Valid() ||
		CustomerType("vip").Valid() {
		t.Fatal("CustomerType.Valid 错误")
	}
	if !VerificationNone.Valid() || VerificationStatus(4).Valid() {
		t.Fatal("VerificationStatus.Valid 错误")
	}
}
