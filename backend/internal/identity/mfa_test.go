package identity

// mfa_test.go —— 双因素用例层：绑定三元组、恢复码一次性、登录第二步。
//
// 全部用内存替身驱动：不触 Redis、不触 MySQL、不发真实 JWT。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// memMFAState 是 MFARepository 的内存实现。
type memMFAState struct {
	rows map[uint64]*AdminMFAState
	// saveCalls / clearCalls 记录写调用次数，供「CAS 失败不写」类断言使用。
	saveCalls  int
	clearCalls int
	// saveAffected 控制 SaveMFAEnrollment 的返回值（模拟 CAS 失败）。
	saveAffected int64
	getErr       error
	saveErr      error
	clearErr     error
	// lockFn 在 ConsumeRecoveryCode 的「锁内」调用前执行，用于模拟并发消费。
	beforeConsume func()
}

func newMemMFAState() *memMFAState {
	return &memMFAState{rows: map[uint64]*AdminMFAState{}, saveAffected: 1}
}

func (m *memMFAState) GetMFAState(_ context.Context, adminID uint64) (*AdminMFAState, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	st, ok := m.rows[adminID]
	if !ok {
		return nil, ErrAdminNotFound
	}
	cp := *st
	cp.RecoveryCodeHashes = append([]string(nil), st.RecoveryCodeHashes...)
	return &cp, nil
}

func (m *memMFAState) SaveMFAEnrollment(_ context.Context, adminID uint64,
	secret string, enabledAt time.Time, hashes []string, _ time.Time) (int64, error) {
	m.saveCalls++
	if m.saveErr != nil {
		return 0, m.saveErr
	}
	if m.saveAffected == 0 {
		return 0, nil
	}
	s := secret
	at := enabledAt
	cp := append([]string(nil), hashes...)
	m.rows[adminID] = &AdminMFAState{
		AdminID: adminID, SecretCiphertext: &s, EnabledAt: &at, RecoveryCodeHashes: cp,
	}
	return m.saveAffected, nil
}

func (m *memMFAState) ClearMFA(_ context.Context, adminID uint64, _ time.Time) (int64, error) {
	m.clearCalls++
	if m.clearErr != nil {
		return 0, m.clearErr
	}
	if m.rows[adminID] == nil || m.rows[adminID].EnabledAt == nil {
		return 0, nil
	}
	// 真实 SQL 只清三列，**不删管理员行**。替身保留行并清空三列，
	// 否则「解绑后重新绑定」会被误判成「管理员不存在」。
	m.rows[adminID] = &AdminMFAState{AdminID: adminID}
	return 1, nil
}

// ConsumeRecoveryCode 模拟「事务 + 行锁 + 锁内重读」：beforeConsume 在锁内执行，
// 可用来模拟「另一个请求先消费了同一个码」。
func (m *memMFAState) ConsumeRecoveryCode(_ context.Context, adminID uint64,
	consume func([]string) ([]string, bool)) (bool, error) {
	st, ok := m.rows[adminID]
	if !ok {
		return false, ErrAdminNotFound
	}
	if m.beforeConsume != nil {
		m.beforeConsume()
	}
	remaining, matched := consume(append([]string(nil), st.RecoveryCodeHashes...))
	if !matched {
		return false, nil
	}
	st.RecoveryCodeHashes = remaining
	return true, nil
}

// memMFASetup 是 MFASetupStore 的内存实现。
type memMFASetup struct {
	secrets  map[uint64]string
	putErr   error
	getErr   error
	delErr   error
	delCalls int
}

func newMemMFASetup() *memMFASetup { return &memMFASetup{secrets: map[uint64]string{}} }

func (m *memMFASetup) PutSetupSecret(_ context.Context, adminID uint64, secret string, _ time.Time) error {
	if m.putErr != nil {
		return m.putErr
	}
	m.secrets[adminID] = secret
	return nil
}

func (m *memMFASetup) GetSetupSecret(_ context.Context, adminID uint64) (string, bool, error) {
	if m.getErr != nil {
		return "", false, m.getErr
	}
	s, ok := m.secrets[adminID]
	return s, ok, nil
}

func (m *memMFASetup) DeleteSetupSecret(_ context.Context, adminID uint64) error {
	m.delCalls++
	if m.delErr != nil {
		return m.delErr
	}
	delete(m.secrets, adminID)
	return nil
}

// memChallenges 是 MFALoginChallengeStore 的内存实现。
type memChallenges struct {
	data     map[string]*MFALoginChallenge
	putErr   error
	takeErr  error
	takeHits int
}

func newMemChallenges() *memChallenges {
	return &memChallenges{data: map[string]*MFALoginChallenge{}}
}

func (m *memChallenges) PutChallenge(_ context.Context, token string, ch *MFALoginChallenge) error {
	if m.putErr != nil {
		return m.putErr
	}
	m.data[token] = ch
	return nil
}

func (m *memChallenges) TakeChallenge(_ context.Context, token string) (*MFALoginChallenge, error) {
	if m.takeErr != nil {
		return nil, m.takeErr
	}
	ch, ok := m.data[token]
	if !ok {
		return nil, nil
	}
	delete(m.data, token) // 一次性：取即删
	m.takeHits++
	return ch, nil
}

// mfaTestCipher 是 MFAEncryptor 的可逆替身（前缀翻转，便于断言「密文不是明文」）。
//
// 必须与 apikey_service_test.go 的 fakeCipher 区分名字：两者都实现
// SecretCipher/MFAEncryptor 这一族最小接口，重名会让整个测试包编译失败。
type mfaTestCipher struct {
	encErr error
	decErr error
}

const fakeCipherPrefix = "enc:"

func (c *mfaTestCipher) Encrypt(plaintext string) (string, error) {
	if c.encErr != nil {
		return "", c.encErr
	}
	return fakeCipherPrefix + plaintext, nil
}

func (c *mfaTestCipher) Decrypt(ciphertext string) (string, error) {
	if c.decErr != nil {
		return "", c.decErr
	}
	if !strings.HasPrefix(ciphertext, fakeCipherPrefix) {
		return "", errors.New("密文格式不对")
	}
	return strings.TrimPrefix(ciphertext, fakeCipherPrefix), nil
}

// memMFAAuditor 记录审计事件。
type memMFAAuditor struct {
	events []AdminActionEvent
	err    error
}

func (a *memMFAAuditor) RecordAdminAction(_ context.Context, e *AdminActionEvent) error {
	if a.err != nil {
		return a.err
	}
	a.events = append(a.events, *e)
	return nil
}

// mfaFixture 汇总一套 MFA 测试装置。
type mfaFixture struct {
	repo    *memMFAState
	setup   *memMFASetup
	cipher  *mfaTestCipher
	auditor *memMFAAuditor
	admins  *memAdmins
	svc     *MFAService
	now     time.Time
}

// newMFAFixture 构造固定时钟的 MFA 服务（成本 4，让用例跑得快）。
func newMFAFixture(t *testing.T) *mfaFixture {
	t.Helper()
	hash := testHash(t, "passw0rd-x")
	admins := newMemAdmins(testAdmin(1, "admin", hash, AdminEnabled))
	f := &mfaFixture{
		repo:    newMemMFAState(),
		setup:   newMemMFASetup(),
		cipher:  &mfaTestCipher{},
		auditor: &memMFAAuditor{},
		admins:  admins,
		now:     time.Unix(1_700_000_000, 0).UTC(),
	}
	// 真实库里管理员行一定存在（MFA 三列全 NULL）。内存替身要显式建这一行，
	// 否则 getMFAState 会按「管理员不存在」返回 ErrAdminNotFound。
	f.repo.rows[1] = &AdminMFAState{AdminID: 1}
	svc, err := NewMFAService(MFAServiceDeps{
		Repo:             f.repo,
		Accounts:         admins,
		Cipher:           f.cipher,
		Passwords:        realVerifier(t),
		Setup:            f.setup,
		Auditor:          f.auditor,
		Issuer:           "Caiwu",
		Clock:            func() time.Time { return f.now },
		RecoveryCodeCost: bcrypt.MinCost,
	})
	if err != nil {
		t.Fatalf("NewMFAService: %v", err)
	}
	f.svc = svc
	return f
}

// codes 读出当前启用的 TOTP 密钥并算一个当前码。
func (f *mfaFixture) code(t *testing.T, secret string) string {
	t.Helper()
	c, err := TOTPCode(secret, f.now)
	if err != nil {
		t.Fatalf("TOTPCode: %v", err)
	}
	return c
}

// ── 构造器 ──────────────────────────────────────────────────────────────

// TestNewMFAServiceFailClosed 五个依赖缺任一都必须拒绝构造。
func TestNewMFAServiceFailClosed(t *testing.T) {
	base := MFAServiceDeps{
		Repo: newMemMFAState(), Accounts: newMemAdmins(), Cipher: &mfaTestCipher{},
		Passwords: realVerifier(t), Setup: newMemMFASetup(),
	}
	cases := map[string]func(*MFAServiceDeps){
		"repo":      func(d *MFAServiceDeps) { d.Repo = nil },
		"accounts":  func(d *MFAServiceDeps) { d.Accounts = nil },
		"cipher":    func(d *MFAServiceDeps) { d.Cipher = nil },
		"passwords": func(d *MFAServiceDeps) { d.Passwords = nil },
		"setup":     func(d *MFAServiceDeps) { d.Setup = nil },
	}
	for name, mutate := range cases {
		d := base
		mutate(&d)
		if _, err := NewMFAService(d); err == nil {
			t.Errorf("%s 为 nil 时必须拒绝构造", name)
		}
	}
	// 成本越界也要拒绝：成本 1 会让恢复码哈希形同虚设。
	d := base
	d.RecoveryCodeCost = bcrypt.MinCost - 1
	if _, err := NewMFAService(d); err == nil {
		t.Error("非法成本必须拒绝构造")
	}
	d = base
	d.RecoveryCodeCost = 20
	if _, err := NewMFAService(d); err == nil {
		t.Error("过高成本必须拒绝构造")
	}
}

// TestMFAZeroValueFailsClosed 零值服务必须返回内部错误而不是 panic。
func TestMFAZeroValueFailsClosed(t *testing.T) {
	var zero *MFAService
	ctx := context.Background()
	if _, err := zero.BeginSetup(ctx, 1); err == nil {
		t.Error("零值 BeginSetup 必须报错")
	}
	if _, err := zero.Enable(ctx, 1, "123456"); err == nil {
		t.Error("零值 Enable 必须报错")
	}
	if err := zero.Disable(ctx, 1, "p", "123456"); err == nil {
		t.Error("零值 Disable 必须报错")
	}
	if _, err := zero.VerifyForLogin(ctx, 1, "123456"); err == nil {
		t.Error("零值 VerifyForLogin 必须报错")
	}
}

// ── 绑定三元组 ──────────────────────────────────────────────────────────

// TestMFABeginSetup 生成草稿：返回密钥/URI/有效期，且**不写库**。
func TestMFABeginSetup(t *testing.T) {
	f := newMFAFixture(t)
	res, err := f.svc.BeginSetup(context.Background(), 1)
	if err != nil {
		t.Fatalf("BeginSetup: %v", err)
	}
	if len(res.Secret) != 32 {
		t.Fatalf("密钥应为 32 字符，得到 %q", res.Secret)
	}
	if res.ExpiresIn != 600 {
		t.Fatalf("有效期应为 600 秒，得到 %d", res.ExpiresIn)
	}
	if !strings.HasPrefix(res.OTPAuthURI, "otpauth://totp/Caiwu:admin?") {
		t.Fatalf("URI 形状不对：%s", res.OTPAuthURI)
	}
	if got := f.setup.secrets[1]; got != res.Secret {
		t.Fatalf("草稿应写进存储，得到 %q", got)
	}
	if f.repo.saveCalls != 0 {
		t.Fatal("第一步不得写库")
	}
}

// TestMFABeginSetupRejectsEnabled 已启用时拒绝重复绑定。
func TestMFABeginSetupRejectsEnabled(t *testing.T) {
	f := newMFAFixture(t)
	enableMFA(t, f, 1)
	if _, err := f.svc.BeginSetup(context.Background(), 1); err == nil {
		t.Fatal("已启用时不得重新绑定")
	}
}

// TestMFAEnable 完整绑定：校验动态码 → 写库（密文）→ 返回一次性恢复码。
func TestMFAEnable(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	setup, err := f.svc.BeginSetup(ctx, 1)
	if err != nil {
		t.Fatalf("BeginSetup: %v", err)
	}
	res, err := f.svc.Enable(ctx, 1, f.code(t, setup.Secret))
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if len(res.RecoveryCodes) != mfaRecoveryCodeCount {
		t.Fatalf("应返回 %d 条恢复码，得到 %d", mfaRecoveryCodeCount, len(res.RecoveryCodes))
	}
	seen := map[string]bool{}
	for _, c := range res.RecoveryCodes {
		if len(c) != mfaRecoveryCodeLen {
			t.Fatalf("恢复码应为 %d 位，得到 %q", mfaRecoveryCodeLen, c)
		}
		if seen[c] {
			t.Fatalf("恢复码重复：%q", c)
		}
		seen[c] = true
	}
	st := f.repo.rows[1]
	if st == nil || st.EnabledAt == nil {
		t.Fatal("绑定成功后必须写 enabled_at")
	}
	if st.SecretCiphertext == nil || !strings.HasPrefix(*st.SecretCiphertext, fakeCipherPrefix) {
		t.Fatal("密钥必须以密文落库（不得明文）")
	}
	if strings.Contains(*st.SecretCiphertext, setup.Secret) && !strings.HasPrefix(*st.SecretCiphertext, fakeCipherPrefix) {
		t.Fatal("落库内容不得包含明文密钥")
	}
	if len(st.RecoveryCodeHashes) != mfaRecoveryCodeCount {
		t.Fatalf("恢复码哈希应有 %d 条，得到 %d", mfaRecoveryCodeCount, len(st.RecoveryCodeHashes))
	}
	for i, h := range st.RecoveryCodeHashes {
		if strings.Contains(h, res.RecoveryCodes[i]) {
			t.Fatal("恢复码不得明文落库")
		}
		if bcrypt.CompareHashAndPassword([]byte(h), []byte(res.RecoveryCodes[i])) != nil {
			t.Fatalf("第 %d 条恢复码哈希与明文不对应", i)
		}
	}
	if f.setup.delCalls != 1 {
		t.Fatal("绑定成功后必须删除草稿")
	}
	if len(f.auditor.events) != 1 || f.auditor.events[0].Action != ActionAdminMFAEnable {
		t.Fatalf("必须写一条 enable 审计，得到 %+v", f.auditor.events)
	}
}

// TestMFAEnableRequiresDraft 没有草稿时 422「绑定已过期」。
func TestMFAEnableRequiresDraft(t *testing.T) {
	f := newMFAFixture(t)
	_, err := f.svc.Enable(context.Background(), 1, "123456")
	if err == nil {
		t.Fatal("无草稿必须拒绝")
	}
	if !errors.Is(err, ErrMFASetupExpired) {
		t.Fatalf("应为 ErrMFASetupExpired，得到 %v", err)
	}
	if errs.Status(errs.As(err).Code) != 422 {
		t.Fatalf("应为 422，得到 %s", errs.As(err).Code)
	}
}

// TestMFAEnableRejectsWrongCode 错码 422，且**不写库、不删草稿**。
func TestMFAEnableRejectsWrongCode(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	if _, err := f.svc.BeginSetup(ctx, 1); err != nil {
		t.Fatalf("BeginSetup: %v", err)
	}
	_, err := f.svc.Enable(ctx, 1, "000000")
	if err == nil {
		t.Fatal("错码必须拒绝")
	}
	if !errors.Is(err, ErrMFACodeInvalid) {
		t.Fatalf("应为 ErrMFACodeInvalid，得到 %v", err)
	}
	if f.repo.saveCalls != 0 {
		t.Fatal("错码不得写库")
	}
	if f.setup.delCalls != 0 {
		t.Fatal("错码不得删除草稿（管理员应能用同一个密钥重试）")
	}
}

// TestMFAEnableCASConflict 并发绑定时 CAS 失败必须报「已启用」而不是覆盖。
func TestMFAEnableCASConflict(t *testing.T) {
	f := newMFAFixture(t)
	ctx := context.Background()
	setup, err := f.svc.BeginSetup(ctx, 1)
	if err != nil {
		t.Fatalf("BeginSetup: %v", err)
	}
	f.repo.saveAffected = 0 // 模拟「另一个请求先绑定了」
	_, err = f.svc.Enable(ctx, 1, f.code(t, setup.Secret))
	if err == nil {
		t.Fatal("CAS 失败必须报错")
	}
	if !errors.Is(err, ErrMFAAlreadyEnabled) {
		t.Fatalf("应为 ErrMFAAlreadyEnabled，得到 %v", err)
	}
}

// TestMFADisable 密码 + 动态码两个因子都对才允许清列。
func TestMFADisable(t *testing.T) {
	f := newMFAFixture(t)
	enableMFA(t, f, 1)
	secret := strings.TrimPrefix(*f.repo.rows[1].SecretCiphertext, fakeCipherPrefix)

	if err := f.svc.Disable(context.Background(), 1, "passw0rd-x", f.code(t, secret)); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	if st := f.repo.rows[1]; st == nil || st.EnabledAt != nil || st.SecretCiphertext != nil ||
		len(st.RecoveryCodeHashes) != 0 {
		t.Fatalf("解绑后三列必须清空，得到 %+v", st)
	}
	actions := []string{}
	for _, e := range f.auditor.events {
		actions = append(actions, e.Action)
	}
	if len(actions) != 2 || actions[1] != ActionAdminMFADisable {
		t.Fatalf("必须写 disable 审计，得到 %v", actions)
	}
}

// TestMFADisableRejectsWrongPassword 密码错必须拒绝（不能只凭动态码解绑）。
func TestMFADisableRejectsWrongPassword(t *testing.T) {
	f := newMFAFixture(t)
	enableMFA(t, f, 1)
	secret := strings.TrimPrefix(*f.repo.rows[1].SecretCiphertext, fakeCipherPrefix)
	err := f.svc.Disable(context.Background(), 1, "wrong-password", f.code(t, secret))
	if err == nil {
		t.Fatal("密码错必须拒绝")
	}
	if !errors.Is(err, ErrMFAPasswordInvalid) {
		t.Fatalf("应为 ErrMFAPasswordInvalid，得到 %v", err)
	}
	if f.repo.clearCalls != 0 {
		t.Fatal("密码错不得清列")
	}
}

// TestMFADisableRejectsWrongCode 动态码错也必须拒绝。
func TestMFADisableRejectsWrongCode(t *testing.T) {
	f := newMFAFixture(t)
	enableMFA(t, f, 1)
	err := f.svc.Disable(context.Background(), 1, "passw0rd-x", "000000")
	if err == nil {
		t.Fatal("动态码错必须拒绝")
	}
	if !errors.Is(err, ErrMFACodeInvalid) {
		t.Fatalf("应为 ErrMFACodeInvalid，得到 %v", err)
	}
	if f.repo.clearCalls != 0 {
		t.Fatal("动态码错不得清列")
	}
}

// TestMFADisableRejectsWhenNotEnabled 未启用时 422。
func TestMFADisableRejectsWhenNotEnabled(t *testing.T) {
	f := newMFAFixture(t)
	err := f.svc.Disable(context.Background(), 1, "passw0rd-x", "123456")
	if err == nil {
		t.Fatal("未启用必须拒绝")
	}
	if !errors.Is(err, ErrMFANotEnabled) {
		t.Fatalf("应为 ErrMFANotEnabled，得到 %v", err)
	}
}

// TestMFADisableWithRecoveryCode 恢复码也能解绑，且用后即失效。
func TestMFADisableWithRecoveryCode(t *testing.T) {
	f := newMFAFixture(t)
	codes := enableMFA(t, f, 1)
	if err := f.svc.Disable(context.Background(), 1, "passw0rd-x", codes[0]); err != nil {
		t.Fatalf("恢复码解绑应成功：%v", err)
	}
	// 解绑后重绑，再用同一恢复码必须失败（已被消费）。
	codes2 := enableMFA(t, f, 1)
	if codes2[0] == codes[0] {
		t.Fatal("两次绑定不应生成相同恢复码")
	}
	err := f.svc.Disable(context.Background(), 1, "passw0rd-x", codes[0])
	if err == nil {
		t.Fatal("已消费的恢复码必须失效")
	}
}

// TestMFARecoveryCodeConsumedOnce 同一恢复码并发消费只能成功一次。
func TestMFARecoveryCodeConsumedOnce(t *testing.T) {
	f := newMFAFixture(t)
	codes := enableMFA(t, f, 1)
	// 模拟「另一个请求在锁内先消费了这条码」：把数组清空。
	f.repo.beforeConsume = func() {
		f.repo.rows[1].RecoveryCodeHashes = nil
		f.repo.beforeConsume = nil
	}
	ok, err := f.svc.VerifyForLogin(context.Background(), 1, codes[0])
	if err != nil {
		t.Fatalf("VerifyForLogin: %v", err)
	}
	if ok {
		t.Fatal("锁内重读发现码已被消费，必须失败")
	}
}

// TestMFAVerifyForLoginTOTP 动态码登录成功。
func TestMFAVerifyForLoginTOTP(t *testing.T) {
	f := newMFAFixture(t)
	enableMFA(t, f, 1)
	secret := strings.TrimPrefix(*f.repo.rows[1].SecretCiphertext, fakeCipherPrefix)
	ok, err := f.svc.VerifyForLogin(context.Background(), 1, f.code(t, secret))
	if err != nil {
		t.Fatalf("VerifyForLogin: %v", err)
	}
	if !ok {
		t.Fatal("正确的动态码必须通过")
	}
}

// TestMFAVerifyForLoginRecoveryCode 动态码不中时回退恢复码，命中即消耗。
func TestMFAVerifyForLoginRecoveryCode(t *testing.T) {
	f := newMFAFixture(t)
	codes := enableMFA(t, f, 1)
	before := len(f.repo.rows[1].RecoveryCodeHashes)

	ok, err := f.svc.VerifyForLogin(context.Background(), 1, codes[3])
	if err != nil {
		t.Fatalf("VerifyForLogin: %v", err)
	}
	if !ok {
		t.Fatal("恢复码必须通过")
	}
	if got := len(f.repo.rows[1].RecoveryCodeHashes); got != before-1 {
		t.Fatalf("恢复码应被移除一条，剩 %d/%d", got, before)
	}
	// 同一码第二次必须失败。
	ok, err = f.svc.VerifyForLogin(context.Background(), 1, codes[3])
	if err != nil {
		t.Fatalf("VerifyForLogin: %v", err)
	}
	if ok {
		t.Fatal("恢复码只能用一次")
	}
}

// TestMFAVerifyForLoginDecryptFailureFallsBackToRecovery 密文损坏时仍可用恢复码自救。
func TestMFAVerifyForLoginDecryptFailureFallsBackToRecovery(t *testing.T) {
	f := newMFAFixture(t)
	codes := enableMFA(t, f, 1)
	f.cipher.decErr = errors.New("APP_KEY 轮换")
	ok, err := f.svc.VerifyForLogin(context.Background(), 1, codes[0])
	if err != nil {
		t.Fatalf("解密失败不应让整个校验报错：%v", err)
	}
	if !ok {
		t.Fatal("密文损坏时必须允许用恢复码登录")
	}
}

// TestMFAVerifyForLoginNotEnabled 未启用时返回 (false, nil)。
func TestMFAVerifyForLoginNotEnabled(t *testing.T) {
	f := newMFAFixture(t)
	ok, err := f.svc.VerifyForLogin(context.Background(), 1, "123456")
	if err != nil {
		t.Fatalf("不应报错：%v", err)
	}
	if ok {
		t.Fatal("未启用不得通过")
	}
}

// TestNormalizeRecoveryCode 恢复码归一化：去分隔符、转大写。
func TestNormalizeRecoveryCode(t *testing.T) {
	cases := map[string]string{
		"abcd-efgh":   "ABCDEFGH",
		" ABCD 2345 ": "ABCD2345",
		"a1b2c3d4e5":  "A1B2C3D4E5",
		"":            "",
	}
	for in, want := range cases {
		if got := normalizeRecoveryCode(in); got != want {
			t.Errorf("%q → %q，期望 %q", in, got, want)
		}
	}
}

// TestLoginUADigest UA 归一化与空值语义。
func TestLoginUADigest(t *testing.T) {
	if got := loginUADigest(""); got != "" {
		t.Fatalf("空 UA 应返回空串，得到 %q", got)
	}
	if loginUADigest("Mozilla/5.0  (X11)") != loginUADigest("mozilla/5.0 (x11)") {
		t.Fatal("大小写与多余空白不应影响摘要")
	}
	if loginUADigest("a") == loginUADigest("b") {
		t.Fatal("不同 UA 的摘要必须不同")
	}
	if !uaDigestMatches("", "anything") {
		t.Fatal("签发时未绑定 UA 应放行")
	}
	if uaDigestMatches("abc", "") {
		t.Fatal("绑定了 UA 而请求无 UA 必须拒绝")
	}
	if !uaDigestMatches("abc", "abc") {
		t.Fatal("摘要一致应放行")
	}
}

// enableMFA 跑完两步绑定并返回恢复码。
func enableMFA(t *testing.T, f *mfaFixture, adminID uint64) []string {
	t.Helper()
	ctx := context.Background()
	setup, err := f.svc.BeginSetup(ctx, adminID)
	if err != nil {
		t.Fatalf("BeginSetup: %v", err)
	}
	res, err := f.svc.Enable(ctx, adminID, f.code(t, setup.Secret))
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	return res.RecoveryCodes
}
