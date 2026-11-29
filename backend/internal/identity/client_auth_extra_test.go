package identity

// client_auth_extra_test.go —— 认证剩余端点的领域与传输层断言。
//
// 四类覆盖 + 安全专项（验收要求）：
//
//	1. 正常路径：刷新轮换 / 验证码登录 / 注册 / 重置 / 换绑 / 偏好 / 支付宝 / 验证码配置
//	2. 入参校验：渠道、验证码形态、手机号、邮箱、口令策略
//	3. 依赖缺失与装配错误：fail-closed 构造、零值、仓储故障
//	4. 拒绝路径：验证码无效、账号不存在、账号禁用、令牌无效、并发 CAS
//
// 安全专项（每一条都是具名用例，删掉闸门就变红）：
//
//	· 响应体不含口令哈希 / 完整手机号 / 完整邮箱（TestAuthExtraResponsesCarryNoSecrets）
//	· 错误验证码与不存在的验证码返回**逐字节相同**的响应
//	  （TestCodeFailuresAreIndistinguishable）
//	· 刷新令牌不能被当 access token 用，反之亦然（TestRefreshTokenDomainSeparation）
//	· 验证码摘要必须常量时间比对且依赖密钥（TestCodeDigestIsKeyed）

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/config"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// memCodes 是 VerificationCodeVerifier 的替身。
//
// 失败一律返回包装了 ErrVerificationCodeInvalid 的错误（与真实实现同契约）。
type memCodes struct {
	// expect 是「正确」的 (purpose, channel, target, code) 组合。
	accepted map[string]bool
	err      error
	// calls 记录每次校验的用途，用于断言「先验码、后查账号」的顺序。
	calls []string
}

func codeKey(purpose, channel, target, code string) string {
	return purpose + "|" + channel + "|" + target + "|" + code
}

func (m *memCodes) Verify(_ context.Context, purpose, channel, target, code string,
	_ time.Time) error {
	m.calls = append(m.calls, purpose)
	if m.err != nil {
		return m.err
	}
	if m.accepted[codeKey(purpose, channel, target, code)] {
		return nil
	}
	return fmt.Errorf("%w: 不匹配", ErrVerificationCodeInvalid)
}

// memAccounts 是 ClientAccountStore 的替身（内存实现，含真实 CAS 语义）。
type memAccounts struct {
	byPhone map[string]*User
	byEmail map[string]*User
	byID    map[uint64]*User
	nextID  uint64

	// 注入故障
	findPhoneErr   error
	findEmailErr   error
	countErr       error
	insertErr      error
	casErr         error
	referrerErr    error
	lockErr        error
	updatePhoneErr error
	updateEmailErr error
	inTxErr        error

	// 记录写入
	phoneWrites  []string
	emailWrites  []string
	maskedWrites []string
	touched      []uint64
	// inTxCalls 记录 InTx 次数（断言判重与写在同一事务里）
	inTxCalls int
	// inserted 是最后一次建号入参（断言渠道决定绑哪个 PII 列）
	inserted *CreateClientUserInput
	// casRowsSet / casRows 覆盖 CAS 返回行数（默认按真实语义计算）
	casRowsSet bool
	casRows    int64
}

func newMemAccounts(users ...*User) *memAccounts {
	m := &memAccounts{
		byPhone: map[string]*User{}, byEmail: map[string]*User{},
		byID: map[uint64]*User{}, nextID: 900,
	}
	for _, u := range users {
		// **共享指针而不是拷贝**：测试会直接改 fixture 或 store 里的会员
		// （禁用、并发改密），拷贝会让两条路径各看一份，断言不到真实行为。
		m.byID[u.ID] = u
		if u.Phone != nil && *u.Phone != "" {
			m.byPhone[*u.Phone] = u
		}
		if u.Email != nil && *u.Email != "" {
			m.byEmail[*u.Email] = u
		}
	}
	return m
}

func (m *memAccounts) FindUserByPhone(_ context.Context, phone string) (*User, error) {
	if m.findPhoneErr != nil {
		return nil, m.findPhoneErr
	}
	if u, ok := m.byPhone[phone]; ok {
		return u, nil
	}
	return nil, ErrUserNotFound
}

func (m *memAccounts) FindUserByEmail(_ context.Context, email string) (*User, error) {
	if m.findEmailErr != nil {
		return nil, m.findEmailErr
	}
	if u, ok := m.byEmail[email]; ok {
		return u, nil
	}
	return nil, ErrUserNotFound
}

func (m *memAccounts) CountUsersByPhone(_ context.Context, phone string, exclude uint64) (int64, error) {
	if m.countErr != nil {
		return 0, m.countErr
	}
	u, ok := m.byPhone[phone]
	if !ok || u.ID == exclude {
		return 0, nil
	}
	return 1, nil
}

func (m *memAccounts) CountUsersByEmail(_ context.Context, email string, exclude uint64) (int64, error) {
	if m.countErr != nil {
		return 0, m.countErr
	}
	u, ok := m.byEmail[email]
	if !ok || u.ID == exclude {
		return 0, nil
	}
	return 1, nil
}

func (m *memAccounts) LockUser(_ context.Context, userID uint64) error {
	if m.lockErr != nil {
		return m.lockErr
	}
	if _, ok := m.byID[userID]; !ok {
		return ErrUserNotFound
	}
	return nil
}

func (m *memAccounts) UpdatePhone(_ context.Context, userID uint64, phone, masked string,
	_ time.Time) error {
	if m.updatePhoneErr != nil {
		return m.updatePhoneErr
	}
	u, ok := m.byID[userID]
	if !ok {
		return ErrUserNotFound
	}
	u.Phone = &phone
	u.PhoneMasked = &masked
	m.phoneWrites = append(m.phoneWrites, phone)
	m.maskedWrites = append(m.maskedWrites, masked)
	return nil
}

func (m *memAccounts) UpdateEmail(_ context.Context, userID uint64, email string, _ time.Time) error {
	if m.updateEmailErr != nil {
		return m.updateEmailErr
	}
	u, ok := m.byID[userID]
	if !ok {
		return ErrUserNotFound
	}
	u.Email = &email
	m.emailWrites = append(m.emailWrites, email)
	return nil
}

func (m *memAccounts) InsertUser(_ context.Context, in CreateClientUserInput) (uint64, error) {
	if m.insertErr != nil {
		return 0, m.insertErr
	}
	cp := in
	m.inserted = &cp
	m.nextID++
	id := m.nextID
	u := &User{
		ID: id, Account: in.Account, PasswordHash: in.PasswordHash,
		PasswordAlgo: in.PasswordAlgo, CustomerType: in.CustomerType,
		Email: in.Email, Phone: in.Phone, PhoneMasked: in.PhoneMasked,
		Status: UserActive, VerificationStatus: VerificationNone,
		CreatedAt: in.CreatedAt, UpdatedAt: in.CreatedAt,
	}
	m.byID[id] = u
	if in.Phone != nil {
		m.byPhone[*in.Phone] = u
	}
	if in.Email != nil {
		m.byEmail[*in.Email] = u
	}
	return id, nil
}

func (m *memAccounts) ReferrerByCode(_ context.Context, code string) (uint64, error) {
	if m.referrerErr != nil {
		return 0, m.referrerErr
	}
	if code == "INVITE1" {
		return 42, nil
	}
	return 0, ErrInviteCodeNotFound
}

func (m *memAccounts) UpdatePasswordCAS(_ context.Context, userID uint64, oldHash, newHash string,
	algo PasswordAlgo, _ time.Time) (int64, error) {
	if m.casErr != nil {
		return 0, m.casErr
	}
	if m.casRowsSet {
		return m.casRows, nil
	}
	u, ok := m.byID[userID]
	if !ok || u.PasswordHash != oldHash {
		return 0, nil
	}
	u.PasswordHash = newHash
	u.PasswordAlgo = algo
	return 1, nil
}

func (m *memAccounts) TouchLogin(_ context.Context, userID uint64, _ string, _ time.Time) error {
	m.touched = append(m.touched, userID)
	return nil
}

func (m *memAccounts) InTx(ctx context.Context, fn func(context.Context) error) error {
	if m.inTxErr != nil {
		return m.inTxErr
	}
	m.inTxCalls++
	return fn(ctx)
}

// stubByID 是 UserByIDReader 的替身。
type stubByID struct {
	users map[uint64]*User
	err   error
}

func (s *stubByID) Get(_ context.Context, id uint64) (*User, error) {
	if s.err != nil {
		return nil, s.err
	}
	u, ok := s.users[id]
	if !ok {
		return nil, ErrUserNotFound
	}
	// 共享指针：测试会改状态/口令，拷贝会让断言看到旧值。
	return u, nil
}

// memPrefs 是 NotificationPreferenceStore 的替身。
type memPrefs struct {
	prefs   *NotificationPreferences
	missing bool
	getErr  error
	updErr  error
	written *NotificationPreferences
}

func (m *memPrefs) GetPreferences(_ context.Context, _ uint64) (*NotificationPreferences, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	if m.missing {
		return nil, ErrUserNotFound
	}
	if m.prefs == nil {
		m.prefs = defaultTestPrefs()
	}
	return m.prefs, nil
}

func (m *memPrefs) UpdatePreferences(_ context.Context, _ uint64, p NotificationPreferences,
	_ time.Time) error {
	if m.updErr != nil {
		return m.updErr
	}
	cp := p.Clone()
	m.written = &cp
	return nil
}

// defaultTestPrefs 返回「除营销外全开」的默认偏好（与迁移默认值一致）。
func defaultTestPrefs() *NotificationPreferences {
	toggles := map[string]bool{}
	for _, k := range NotificationToggleKeys() {
		toggles[k] = k != ToggleMarketing
	}
	return &NotificationPreferences{
		Channels:     DeriveNotificationChannels(true),
		EventToggles: toggles,
	}
}

// memAlipay 是 AlipayAccountStore 的替身。
type memAlipay struct {
	acct    *AlipayAccount
	missing bool
	getErr  error
	updErr  error
	written string
}

func (m *memAlipay) GetAlipayAccount(_ context.Context, _ uint64) (*AlipayAccount, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	if m.missing {
		return nil, ErrUserNotFound
	}
	if m.acct == nil {
		return &AlipayAccount{}, nil
	}
	return m.acct, nil
}

func (m *memAlipay) UpdateAlipayAccount(_ context.Context, _ uint64, account string,
	_ time.Time) error {
	if m.updErr != nil {
		return m.updErr
	}
	m.written = account
	if m.acct == nil {
		m.acct = &AlipayAccount{}
	}
	m.acct.Account = &account
	now := nowTime()
	m.acct.UpdatedAt = &now
	return nil
}

// memAuditor 是 AuthSecurityAuditor 的替身。
type memAuditor struct {
	events []AuthSecurityEvent
	err    error
}

func (m *memAuditor) RecordAuthSecurity(_ context.Context, e *AuthSecurityEvent) error {
	m.events = append(m.events, *e)
	return m.err
}

// stubRefreshCodec 是 RefreshTokenCodec 的替身（可控制解析结果）。
type stubRefreshCodec struct {
	parseErr error
	parseRes *RefreshToken
	issueRes *RefreshToken
	issueErr error
	issued   int
}

func (s *stubRefreshCodec) IssueRefreshToken(_ context.Context, subject string,
	at time.Time) (*RefreshToken, error) {
	s.issued++
	if s.issueErr != nil {
		return nil, s.issueErr
	}
	if s.issueRes != nil {
		return s.issueRes, nil
	}
	return &RefreshToken{
		Value: "refresh-" + subject, Subject: subject, JTI: "jti-new",
		IssuedAt: at, ExpiresAt: at.Add(720 * time.Hour),
	}, nil
}

func (s *stubRefreshCodec) ParseRefreshToken(_ context.Context, _ string,
	_ time.Time) (*RefreshToken, error) {
	if s.parseErr != nil {
		return nil, s.parseErr
	}
	if s.parseRes != nil {
		return s.parseRes, nil
	}
	return &RefreshToken{
		Value: "old", Subject: "508", JTI: "jti-old",
		IssuedAt: nowTime().Add(-time.Hour), ExpiresAt: nowTime().Add(time.Hour),
	}, nil
}

// memRevocation 是 RefreshRevocationChecker + RefreshRevoker 的替身。
type memRevocation struct {
	mu         sync.Mutex
	revoked    bool
	checkErr   error
	revokeErr  error
	revokedJTI []string
}

func (m *memRevocation) RevokedRefresh(_ context.Context, _, _ string, _ time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.checkErr != nil {
		return false, m.checkErr
	}
	return m.revoked, nil
}

// RevokeRefresh 模拟 SETNX 语义：同一 jti 第二次作废返回 first=false。
// 这让「并发轮换」的测试能真正验证原子消费，而不是只看调用次数。
func (m *memRevocation) RevokeRefresh(_ context.Context, jti, _ string, _ time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.revokeErr != nil {
		return false, m.revokeErr
	}
	for _, seen := range m.revokedJTI {
		if seen == jti {
			return false, nil
		}
	}
	m.revokedJTI = append(m.revokedJTI, jti)
	return true, nil
}

// stubCaptcha 是 CaptchaConfigProvider 的替身。
type stubCaptcha struct {
	cfg *CaptchaConfig
	err error
}

func (s *stubCaptcha) CaptchaConfig(_ context.Context) (*CaptchaConfig, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.cfg, nil
}

// stubSender 是 VerificationCodeSender 的替身。
type stubSender struct {
	err  error
	sent []string
}

func (s *stubSender) SendCode(_ context.Context, channel, target, purpose string) error {
	if s.err != nil {
		return s.err
	}
	s.sent = append(s.sent, channel+"|"+target+"|"+purpose)
	return nil
}

// ── 领域 fixture ────────────────────────────────────────────────────────

// authExtraFixture 是服务层测试的完整依赖。
type authExtraFixture struct {
	accounts *memAccounts
	codes    *memCodes
	revoker  *memRevoker
	byID     *stubByID
	svc      *ClientAuthService
	users    []*User
}

// newAuthExtraFixture 装配一个「508 号会员已绑手机与邮箱」的服务。
//
// 口令固定为 "old-password"（成本 12 的 bcrypt，真实校验器）。
func newAuthExtraFixture(t *testing.T) *authExtraFixture {
	t.Helper()
	hash := testHash(t, "old-password")
	phone := "13800005678"
	email := "user508@example.com"
	masked := "138****5678"
	user := testUser(508, "user508", hash, UserActive)
	user.Phone = &phone
	user.PhoneMasked = &masked
	user.Email = &email

	accounts := newMemAccounts(user)
	codes := &memCodes{accepted: map[string]bool{}}
	byID := &stubByID{users: map[uint64]*User{508: user}}
	svc, err := NewClientAuthServiceWith(accounts, byID, codes,
		realVerifier(t), &memRevoker{}, WithClientAuthClock(nowTime))
	if err != nil {
		t.Fatalf("NewClientAuthService: %v", err)
	}
	return &authExtraFixture{
		accounts: accounts, codes: codes, byID: byID,
		revoker: svc.revoker.(*memRevoker), svc: svc, users: []*User{user},
	}
}

// ── 1. 正常路径（服务层） ──────────────────────────────────────────────

// TestLoginByCodeSuccess：验证码正确 → 登录成功，且最近登录被写。
func TestLoginByCodeSuccess(t *testing.T) {
	f := newAuthExtraFixture(t)
	f.codes.accepted[codeKey(PurposeLogin, ChannelSMS, "13800005678", "123456")] = true

	got, err := f.svc.LoginByCode(context.Background(), "13800005678", ChannelSMS, "123456",
		LoginEnv{ClientIP: "203.0.113.9"})
	if err != nil {
		t.Fatalf("LoginByCode: %v", err)
	}
	if got.ID != 508 {
		t.Fatalf("登录到错误的会员：%d", got.ID)
	}
	if len(f.accounts.touched) != 1 || f.accounts.touched[0] != 508 {
		t.Fatalf("最近登录未写入：%v", f.accounts.touched)
	}
	// 顺序断言：先验码，再查账号。
	if len(f.codes.calls) != 1 || f.codes.calls[0] != PurposeLogin {
		t.Fatalf("验证用途不对：%v", f.codes.calls)
	}
}

// TestLoginByCodeEmail：邮箱渠道走 Email 用途 + 邮箱定位。
func TestLoginByCodeEmail(t *testing.T) {
	f := newAuthExtraFixture(t)
	f.codes.accepted[codeKey(PurposeLogin, ChannelEmail, "user508@example.com", "123456")] = true
	if _, err := f.svc.LoginByCode(context.Background(), "user508@example.com",
		ChannelEmail, "123456", LoginEnv{}); err != nil {
		t.Fatalf("LoginByCode(email): %v", err)
	}
}

// TestRegisterSuccessSMS：短信注册建号，account/phone/phone_masked 同源。
func TestRegisterSuccessSMS(t *testing.T) {
	f := newAuthExtraFixture(t)
	f.codes.accepted[codeKey(PurposeRegister, ChannelSMS, "13900001111", "654321")] = true

	user, err := f.svc.Register(context.Background(), RegisterInput{
		Account: "13900001111", Password: "brand-new-pass", Channel: ChannelSMS,
		Code: "654321", CustomerType: CustomerPersonal,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if user.ID == 0 || user.Account != "13900001111" {
		t.Fatalf("建号结果不对：%+v", user)
	}
	if f.accounts.inserted == nil || f.accounts.inserted.Phone == nil ||
		*f.accounts.inserted.Phone != "13900001111" {
		t.Fatal("短信注册必须把手机号写进 phone 列")
	}
	if f.accounts.inserted.Email != nil {
		t.Fatal("短信注册不得写 email 列")
	}
	if f.accounts.inserted.PhoneMasked == nil || *f.accounts.inserted.PhoneMasked != "139****1111" {
		t.Fatalf("phone_masked 口径不对：%v", f.accounts.inserted.PhoneMasked)
	}
	// 判重必须在事务内（phone 没有唯一索引）。
	if f.accounts.inTxCalls != 1 {
		t.Fatalf("注册必须走一次 InTx，实际 %d", f.accounts.inTxCalls)
	}
}

// TestRegisterSuccessEmailWithInvite：邮件注册 + 邀请码命中。
func TestRegisterSuccessEmailWithInvite(t *testing.T) {
	f := newAuthExtraFixture(t)
	f.codes.accepted[codeKey(PurposeRegister, ChannelEmail, "new@example.com", "123456")] = true

	user, err := f.svc.Register(context.Background(), RegisterInput{
		Account: "new@example.com", Password: "brand-new-pass", Channel: ChannelEmail,
		Code: "123456", CustomerType: CustomerEnterprise, InviteCode: "INVITE1",
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if user.CustomerType != CustomerEnterprise {
		t.Fatalf("customer_type 丢失：%q", user.CustomerType)
	}
	if f.accounts.inserted.ReferrerUserID == nil || *f.accounts.inserted.ReferrerUserID != 42 {
		t.Fatal("邀请码必须解析成 referrer_user_id")
	}
	if f.accounts.inserted.ReferrerUserID != nil && f.accounts.inserted.ReferredAt == nil {
		t.Fatal("有推荐人时必须写 referred_at")
	}
}

// TestResetPasswordSuccessRevokesAll：重置成功 → CAS 写入 + 吊销全部会话。
func TestResetPasswordSuccessRevokesAll(t *testing.T) {
	f := newAuthExtraFixture(t)
	f.codes.accepted[codeKey(PurposeResetPassword, ChannelSMS, "13800005678", "111111")] = true

	_, err := f.svc.ResetPassword(context.Background(), "13800005678", ChannelSMS, "111111",
		"new-strong-pass")
	if err != nil {
		t.Fatalf("ResetPassword: %v", err)
	}
	if len(f.revoker.calls) != 1 || f.revoker.calls[0] != "client/508" {
		t.Fatalf("重置后必须吊销全部会话：%v", f.revoker.calls)
	}
	// 新口令必须真的可用。
	verdict, _ := realVerifier(t).Verify(f.byID.users[508].PasswordHash, []byte("new-strong-pass"))
	if !verdict.OK {
		t.Fatal("新口令未写入")
	}
}

// TestChangePhoneSuccess：口令 + 验证码都对 → 写新号与脱敏列。
func TestChangePhoneSuccess(t *testing.T) {
	f := newAuthExtraFixture(t)
	f.codes.accepted[codeKey(PurposeBindPhone, ChannelSMS, "13900002222", "222222")] = true

	user, err := f.svc.ChangePhone(context.Background(), 508, "13900002222", "222222",
		[]byte("old-password"))
	if err != nil {
		t.Fatalf("ChangePhone: %v", err)
	}
	if len(f.accounts.phoneWrites) != 1 || f.accounts.phoneWrites[0] != "13900002222" {
		t.Fatalf("手机号未写入：%v", f.accounts.phoneWrites)
	}
	if len(f.accounts.maskedWrites) != 1 || f.accounts.maskedWrites[0] != "139****2222" {
		t.Fatalf("脱敏列口径不对：%v", f.accounts.maskedWrites)
	}
	if user.Phone == nil || *user.Phone != "13900002222" {
		t.Fatal("返回的会员视图未同步新号")
	}
}

// TestChangeEmailSuccess：邮箱换绑走 email 用途 + 邮箱占用检查。
func TestChangeEmailSuccess(t *testing.T) {
	f := newAuthExtraFixture(t)
	f.codes.accepted[codeKey(PurposeBindEmail, ChannelEmail, "next@example.com", "333333")] = true

	if _, err := f.svc.ChangeEmail(context.Background(), 508, "next@example.com", "333333",
		[]byte("old-password")); err != nil {
		t.Fatalf("ChangeEmail: %v", err)
	}
	if len(f.accounts.emailWrites) != 1 || f.accounts.emailWrites[0] != "next@example.com" {
		t.Fatalf("邮箱未写入：%v", f.accounts.emailWrites)
	}
}

// TestChangePhoneConcurrentTakeoverRejected：预检通过后，DB 唯一键拦下并发改绑同号。
//
// 这是「账号接管」缺陷的回归用例：应用层判重不是并发保证——两个用户同时
// 改绑同一号码时都能通过预检，真正的兜底是 uk_phone_unique（000047）触发的
// 1062。适配器把它翻译成 ErrPhoneTaken，服务层必须回 422 占用，
// **绝不能变成 500**（那会让「正常的业务竞争」看起来像系统故障）。
func TestChangePhoneConcurrentTakeoverRejected(t *testing.T) {
	f := newAuthExtraFixture(t)
	f.codes.accepted[codeKey(PurposeBindPhone, ChannelSMS, "13900002222", "222222")] = true
	// 预检看到「没人占用」，但写入时另一个事务已提交同号。
	f.accounts.updatePhoneErr = ErrPhoneTaken

	_, err := f.svc.ChangePhone(context.Background(), 508, "13900002222", "222222",
		[]byte("old-password"))
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("并发同号必须 422，实际 %v", err)
	}
	if len(e.Fields) != 1 || e.Fields[0].Field != "phone" {
		t.Fatalf("字段应定位到 phone，实际 %+v", e.Fields)
	}
	if len(f.accounts.phoneWrites) != 0 {
		t.Fatal("被唯一键拒绝时不得记录写入")
	}
}

// TestChangeEmailConcurrentTakeoverRejected：邮箱同口径（uk_email_unique）。
func TestChangeEmailConcurrentTakeoverRejected(t *testing.T) {
	f := newAuthExtraFixture(t)
	f.codes.accepted[codeKey(PurposeBindEmail, ChannelEmail, "next@example.com", "333333")] = true
	f.accounts.updateEmailErr = ErrEmailTaken

	_, err := f.svc.ChangeEmail(context.Background(), 508, "next@example.com", "333333",
		[]byte("old-password"))
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("并发同邮箱必须 422，实际 %v", err)
	}
	if len(e.Fields) != 1 || e.Fields[0].Field != "email" {
		t.Fatalf("字段应定位到 email，实际 %+v", e.Fields)
	}
}

// TestRegisterContactTakenFromUniqueIndex：并发注册同号被唯一键拦下 → 422（非 500）。
//
// 与 TestRegisterAccountTakenFromDB 的区别：那个是 uk_account，这个是 000047 新增的
// uk_phone_unique。两条路径的对外口径必须一致（422 + phone 字段）。
func TestRegisterContactTakenFromUniqueIndex(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		field string
	}{
		{"phone", ErrPhoneTaken, "phone"},
		{"email", ErrEmailTaken, "email"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuthExtraFixture(t)
			account := "13900004444"
			channel := ChannelSMS
			purpose := PurposeRegister
			if tc.field == "email" {
				account = "race@example.com"
				channel = ChannelEmail
			}
			f.codes.accepted[codeKey(purpose, channel, account, "123456")] = true
			f.accounts.insertErr = tc.cause

			_, err := f.svc.Register(context.Background(), RegisterInput{
				Account: account, Password: "brand-new-pass", Channel: channel,
				Code: "123456", CustomerType: CustomerPersonal,
			})
			e := errs.As(err)
			if e == nil || e.Code != errs.CodePLTValidationFailed {
				t.Fatalf("必须 422，实际 %v", err)
			}
			if len(e.Fields) != 1 || e.Fields[0].Field != tc.field {
				t.Fatalf("字段应定位到 %s，实际 %+v", tc.field, e.Fields)
			}
		})
	}
}

// ── 2. 拒绝路径（服务层） ──────────────────────────────────────────────

// TestCodeFailuresAreIndistinguishable：**安全专项**。
//
// 「码不对」与「账号不存在」必须产出逐字节相同的 422（含字段错误清单）。
// 任何差异都是账号枚举面。
func TestCodeFailuresAreIndistinguishable(t *testing.T) {
	f := newAuthExtraFixture(t)

	// 场景 A：验证码不存在（memCodes 里没登记）。
	_, errMissing := f.svc.LoginByCode(context.Background(), "13800005678", ChannelSMS,
		"999999", LoginEnv{})

	// 场景 B：验证码正确，但目标手机号没有账号。
	f.codes.accepted[codeKey(PurposeLogin, ChannelSMS, "13999999999", "123456")] = true
	_, errUnknown := f.svc.LoginByCode(context.Background(), "13999999999", ChannelSMS,
		"123456", LoginEnv{})

	a, b := errs.As(errMissing), errs.As(errUnknown)
	if a == nil || b == nil {
		t.Fatalf("两条路径都必须是业务错误：%v / %v", errMissing, errUnknown)
	}
	if a.Code != b.Code || a.Detail != b.Detail || errs.Status(a.Code) != errs.Status(b.Code) {
		t.Fatalf("防枚举被破坏：A=%s/%q/%d B=%s/%q/%d",
			a.Code, a.Detail, errs.Status(a.Code), b.Code, b.Detail, errs.Status(b.Code))
	}
	if len(a.Fields) != len(b.Fields) {
		t.Fatalf("字段错误清单长度不同：%d vs %d", len(a.Fields), len(b.Fields))
	}
	for i := range a.Fields {
		if a.Fields[i] != b.Fields[i] {
			t.Fatalf("字段错误清单不同：%+v vs %+v", a.Fields[i], b.Fields[i])
		}
	}
}

// TestLoginByCodeDisabledAccount：禁用账号在验证码通过后返回 403（不是 401）。
func TestLoginByCodeDisabledAccount(t *testing.T) {
	f := newAuthExtraFixture(t)
	f.byID.users[508].Status = UserDisabled
	f.codes.accepted[codeKey(PurposeLogin, ChannelSMS, "13800005678", "123456")] = true

	_, err := f.svc.LoginByCode(context.Background(), "13800005678", ChannelSMS, "123456", LoginEnv{})
	e := errs.As(err)
	if e == nil || e.Code != errs.CodeIDNAccountDisabled {
		t.Fatalf("禁用账号必须 403 IDN_ACCOUNT_DISABLED，实际 %v", err)
	}
}

// TestLoginByCodeValidation：渠道 / 码形态 / 目标形态四类入参错误。
func TestLoginByCodeValidation(t *testing.T) {
	f := newAuthExtraFixture(t)
	ctx := context.Background()
	cases := []struct {
		name, target, channel, code, field string
	}{
		{"空目标", "", ChannelSMS, "123456", "target"},
		{"未知渠道", "13800005678", "wechat", "123456", "channel"},
		{"码太短", "13800005678", ChannelSMS, "123", "code"},
		{"码非数字", "13800005678", ChannelSMS, "12a456", "code"},
		{"短信渠道填邮箱", "a@b.com", ChannelSMS, "123456", "phone"},
		{"邮件渠道填手机", "13800005678", ChannelEmail, "123456", "email"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := f.svc.LoginByCode(ctx, c.target, c.channel, c.code, LoginEnv{})
			e := errs.As(err)
			if e == nil || e.Code != errs.CodePLTValidationFailed {
				t.Fatalf("必须是 422，实际 %v", err)
			}
			if len(e.Fields) == 0 || e.Fields[0].Field != c.field {
				t.Fatalf("字段定位不对：期望 %q，实际 %+v", c.field, e.Fields)
			}
			// 校验失败不该触达验证码校验（省一次存储往返）。
			if len(f.codes.calls) != 0 {
				t.Fatalf("入参错误不得调用验证码校验：%v", f.codes.calls)
			}
		})
	}
}

// TestRegisterRejectsBadInput：注册的四类入参错误（含渠道与 account 形态不匹配）。
func TestRegisterRejectsBadInput(t *testing.T) {
	f := newAuthExtraFixture(t)
	ctx := context.Background()
	base := RegisterInput{
		Account: "13800005678", Password: "brand-new-pass", Channel: ChannelSMS,
		Code: "123456", CustomerType: CustomerPersonal,
	}
	cases := []struct {
		name  string
		mut   func(*RegisterInput)
		field string
	}{
		{"短口令", func(in *RegisterInput) { in.Password = "short" }, "password"},
		{"渠道不符", func(in *RegisterInput) { in.Account = "a@b.com" }, "account"},
		{"客户类型非法", func(in *RegisterInput) { in.CustomerType = CustomerChannel }, "customer_type"},
		{"码形态错", func(in *RegisterInput) { in.Code = "12" }, "code"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := base
			c.mut(&in)
			_, err := f.svc.Register(ctx, in)
			e := errs.As(err)
			if e == nil || e.Code != errs.CodePLTValidationFailed {
				t.Fatalf("必须是 422，实际 %v", err)
			}
			found := false
			for _, fe := range e.Fields {
				if fe.Field == c.field {
					found = true
				}
			}
			if !found {
				t.Fatalf("字段错误里没有 %q：%+v", c.field, e.Fields)
			}
		})
	}
}

// TestRegisterContactTaken：同号已有账号 → 422（且发生在事务内判重阶段）。
func TestRegisterContactTaken(t *testing.T) {
	f := newAuthExtraFixture(t)
	f.codes.accepted[codeKey(PurposeRegister, ChannelSMS, "13800005678", "123456")] = true

	_, err := f.svc.Register(context.Background(), RegisterInput{
		Account: "13800005678", Password: "brand-new-pass", Channel: ChannelSMS,
		Code: "123456", CustomerType: CustomerPersonal,
	})
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("必须 422，实际 %v", err)
	}
	if f.accounts.inserted != nil {
		t.Fatal("判重失败时不得建号")
	}
}

// TestRegisterAccountTakenFromDB：uk_account 1062 → ErrAccountTaken → 422。
func TestRegisterAccountTakenFromDB(t *testing.T) {
	f := newAuthExtraFixture(t)
	f.codes.accepted[codeKey(PurposeRegister, ChannelSMS, "13900003333", "123456")] = true
	f.accounts.insertErr = ErrAccountTaken

	_, err := f.svc.Register(context.Background(), RegisterInput{
		Account: "13900003333", Password: "brand-new-pass", Channel: ChannelSMS,
		Code: "123456", CustomerType: CustomerPersonal,
	})
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("必须 422，实际 %v", err)
	}
}

// TestRegisterInviteCodeMissing：邀请码不存在 → 422 定位到 invite_code（不静默忽略）。
func TestRegisterInviteCodeMissing(t *testing.T) {
	f := newAuthExtraFixture(t)
	f.codes.accepted[codeKey(PurposeRegister, ChannelSMS, "13900004444", "123456")] = true

	_, err := f.svc.Register(context.Background(), RegisterInput{
		Account: "13900004444", Password: "brand-new-pass", Channel: ChannelSMS,
		Code: "123456", CustomerType: CustomerPersonal, InviteCode: "NOPE",
	})
	e := errs.As(err)
	if e == nil || len(e.Fields) == 0 || e.Fields[0].Field != "invite_code" {
		t.Fatalf("邀请码错误必须定位到 invite_code：%+v", err)
	}
}

// TestResetPasswordCASConflict：并发改密 → 422，且**不**吊销会话（改密未生效）。
func TestResetPasswordCASConflict(t *testing.T) {
	f := newAuthExtraFixture(t)
	f.codes.accepted[codeKey(PurposeResetPassword, ChannelSMS, "13800005678", "111111")] = true
	// 模拟「读完会员之后、CAS 写入之前」并发方已先改密：
	// 用 store 的行数覆盖表达，而不是改用户对象（那会连读取值一起改掉，
	// 反而让 CAS 成功，测不到冲突路径）。
	f.accounts.casRowsSet = true
	f.accounts.casRows = 0

	_, err := f.svc.ResetPassword(context.Background(), "13800005678", ChannelSMS, "111111",
		"new-strong-pass")
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("CAS 冲突必须 422，实际 %v", err)
	}
	if len(f.revoker.calls) != 0 {
		t.Fatalf("改密未生效不得吊销会话：%v", f.revoker.calls)
	}
}

// TestResetPasswordRevokeFailureIs500：口令已改但吊销失败 → 500（不谎报成功）。
func TestResetPasswordRevokeFailureIs500(t *testing.T) {
	f := newAuthExtraFixture(t)
	f.codes.accepted[codeKey(PurposeResetPassword, ChannelSMS, "13800005678", "111111")] = true
	f.revoker.err = errors.New("redis down")

	_, err := f.svc.ResetPassword(context.Background(), "13800005678", ChannelSMS, "111111",
		"new-strong-pass")
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("吊销失败必须 500，实际 %v", err)
	}
}

// TestChangePhoneWrongPassword：口令错 → 422 password 字段，且不调用验证码校验。
func TestChangePhoneWrongPassword(t *testing.T) {
	f := newAuthExtraFixture(t)
	f.codes.accepted[codeKey(PurposeBindPhone, ChannelSMS, "13900002222", "222222")] = true

	_, err := f.svc.ChangePhone(context.Background(), 508, "13900002222", "222222",
		[]byte("wrong"))
	e := errs.As(err)
	if e == nil || len(e.Fields) == 0 || e.Fields[0].Field != "password" {
		t.Fatalf("口令错误必须定位到 password：%+v", err)
	}
	if len(f.codes.calls) != 0 {
		t.Fatal("口令错时不得消耗验证码")
	}
}

// TestChangePhoneEmptyPassword：空口令直接 422（不做 bcrypt）。
func TestChangePhoneEmptyPassword(t *testing.T) {
	f := newAuthExtraFixture(t)
	_, err := f.svc.ChangePhone(context.Background(), 508, "13900002222", "222222", nil)
	e := errs.As(err)
	if e == nil || len(e.Fields) == 0 || e.Fields[0].Field != "password" {
		t.Fatalf("空口令必须 422 password：%+v", err)
	}
}

// TestChangePhoneDisabledAccount：禁用账号换绑 → 403。
func TestChangePhoneDisabledAccount(t *testing.T) {
	f := newAuthExtraFixture(t)
	f.byID.users[508].Status = UserDisabled
	_, err := f.svc.ChangePhone(context.Background(), 508, "13900002222", "222222",
		[]byte("old-password"))
	e := errs.As(err)
	if e == nil || e.Code != errs.CodeIDNAccountDisabled {
		t.Fatalf("禁用账号必须 403，实际 %v", err)
	}
}

// TestChangePhoneTaken：新号码已被他人占用 → 422 phone 字段（在锁内判重）。
func TestChangePhoneTaken(t *testing.T) {
	f := newAuthExtraFixture(t)
	other := testUser(509, "other", testHash(t, "fixed-pass-1"), UserActive)
	phone := "13900009999"
	other.Phone = &phone
	f.accounts.byPhone[phone] = other
	f.codes.accepted[codeKey(PurposeBindPhone, ChannelSMS, phone, "222222")] = true

	_, err := f.svc.ChangePhone(context.Background(), 508, phone, "222222", []byte("old-password"))
	e := errs.As(err)
	if e == nil || len(e.Fields) == 0 || e.Fields[0].Field != "phone" {
		t.Fatalf("占用冲突必须定位到 phone：%+v", err)
	}
	if len(f.accounts.phoneWrites) != 0 {
		t.Fatal("冲突时不得写库")
	}
}

// TestChangePhoneUnknownUser：会员不存在 → 404（不是 500）。
func TestChangePhoneUnknownUser(t *testing.T) {
	f := newAuthExtraFixture(t)
	_, err := f.svc.ChangePhone(context.Background(), 999, "13900002222", "222222",
		[]byte("old-password"))
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTNotFound {
		t.Fatalf("不存在的会员必须 404，实际 %v", err)
	}
}

// TestCodeStorageFailureIsNotDisguised：验证码存储故障不得伪装成「码错」422。
func TestCodeStorageFailureIsNotDisguised(t *testing.T) {
	f := newAuthExtraFixture(t)
	boom := errors.New("db down")
	f.codes.err = boom

	_, err := f.svc.LoginByCode(context.Background(), "13800005678", ChannelSMS, "123456", LoginEnv{})
	if errs.As(err) != nil {
		t.Fatalf("仓储故障不得变成业务错误：%v", err)
	}
	if !errors.Is(err, boom) {
		t.Fatalf("原始故障必须可追溯：%v", err)
	}
}

// ── 3. 依赖缺失 / 装配错误 ─────────────────────────────────────────────

// TestNewClientAuthServiceFailClosed：五个必填依赖缺任一都拒绝。
func TestNewClientAuthServiceFailClosed(t *testing.T) {
	accounts := newMemAccounts()
	byID := &stubByID{users: map[uint64]*User{}}
	codes := &memCodes{accepted: map[string]bool{}}
	pass := realVerifier(t)
	rev := &memRevoker{}

	if _, err := NewClientAuthService(nil, byID, codes, pass, rev); err == nil {
		t.Fatal("nil accounts 必须拒绝")
	}
	if _, err := NewClientAuthService(accounts, nil, codes, pass, rev); err == nil {
		t.Fatal("nil byID 必须拒绝")
	}
	if _, err := NewClientAuthService(accounts, byID, nil, pass, rev); err == nil {
		t.Fatal("nil codes 必须拒绝")
	}
	if _, err := NewClientAuthService(accounts, byID, codes, nil, rev); err == nil {
		t.Fatal("nil passwords 必须拒绝")
	}
	if _, err := NewClientAuthService(accounts, byID, codes, pass, nil); err == nil {
		t.Fatal("nil revoker 必须拒绝（重置口令必须吊销会话）")
	}
}

// TestNewRefreshTokenServiceFailClosed：四个依赖缺任一都拒绝。
func TestNewRefreshTokenServiceFailClosed(t *testing.T) {
	codec := &stubRefreshCodec{}
	rev := &memRevocation{}
	users := &stubByID{users: map[uint64]*User{}}

	if _, err := NewRefreshTokenService(nil, rev, rev, users); err == nil {
		t.Fatal("nil codec 必须拒绝")
	}
	if _, err := NewRefreshTokenService(codec, nil, rev, users); err == nil {
		t.Fatal("nil checker 必须拒绝")
	}
	if _, err := NewRefreshTokenService(codec, rev, nil, users); err == nil {
		t.Fatal("nil revoker 必须拒绝")
	}
	if _, err := NewRefreshTokenService(codec, rev, rev, nil); err == nil {
		t.Fatal("nil users 必须拒绝")
	}
}

// TestClientAuthServiceZeroValue：零值调用必须报装配错误而不是 panic。
func TestClientAuthServiceZeroValue(t *testing.T) {
	var s ClientAuthService
	if _, err := s.LoginByCode(context.Background(), "13800005678", ChannelSMS, "123456",
		LoginEnv{}); err == nil {
		t.Fatal("零值必须报错")
	}
	if _, err := s.Register(context.Background(), RegisterInput{}); err == nil {
		t.Fatal("零值必须报错")
	}
	if _, err := s.ResetPassword(context.Background(), "x", ChannelSMS, "123456", "12345678"); err == nil {
		t.Fatal("零值必须报错")
	}
}

// TestNewAuthExtraHandlerRequiresBase：Base 为 nil 拒绝构造。
func TestNewAuthExtraHandlerRequiresBase(t *testing.T) {
	if _, err := NewAuthExtraHandler(AuthExtraDeps{}); err == nil {
		t.Fatal("Base 为 nil 必须拒绝构造")
	}
}

// ── 4. 刷新令牌轮换 ────────────────────────────────────────────────────

// TestRefreshRotateSuccess：有效令牌 → 作废旧 jti + 签发新令牌 + 返回会员。
func TestRefreshRotateSuccess(t *testing.T) {
	user := testUser(508, "user508", testHash(t, "fixed-pass-1"), UserActive)
	codec := &stubRefreshCodec{}
	rev := &memRevocation{}
	svc, err := NewRefreshTokenService(codec, rev, rev,
		&stubByID{users: map[uint64]*User{508: user}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.Rotate(context.Background(), "old-token")
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if res.User.ID != 508 || res.Token == nil {
		t.Fatalf("轮换结果不对：%+v", res)
	}
	if len(rev.revokedJTI) != 1 || rev.revokedJTI[0] != "jti-old" {
		t.Fatalf("旧 jti 必须先作废：%v", rev.revokedJTI)
	}
}

// TestRefreshRotateConcurrentSingleConsumer：同一刷新令牌并发轮换只能成功一路。
func TestRefreshRotateConcurrentSingleConsumer(t *testing.T) {
	user := testUser(508, "user508", testHash(t, "fixed-pass-1"), UserActive)
	codec := &stubRefreshCodec{}
	rev := &memRevocation{}
	svc, err := NewRefreshTokenService(codec, rev, rev,
		&stubByID{users: map[uint64]*User{508: user}})
	if err != nil {
		t.Fatal(err)
	}

	const racers = 2
	type outcome struct {
		res *RefreshRotation
		err error
	}
	results := make(chan outcome, racers)
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, rerr := svc.Rotate(context.Background(), "old-token")
			results <- outcome{res: res, err: rerr}
		}()
	}
	wg.Wait()
	close(results)

	success, rejected := 0, 0
	for got := range results {
		if got.err == nil {
			success++
			continue
		}
		e := errs.As(got.err)
		if e == nil || e.Code != errs.CodeIDNUnauthenticated || e.Detail != detailRefreshRejected {
			t.Fatalf("失败路必须 401 + 固定文案：%+v", e)
		}
		rejected++
	}
	if success != 1 || rejected != 1 {
		t.Fatalf("并发轮换必须恰好成功 1 路，得到 success=%d rejected=%d", success, rejected)
	}
	rev.mu.Lock()
	revoked := append([]string(nil), rev.revokedJTI...)
	rev.mu.Unlock()
	if len(revoked) != 1 || revoked[0] != "jti-old" {
		t.Fatalf("旧 jti 只能被消费一次：%v", revoked)
	}
}

// TestRefreshRotateRejectsRevoked：已撤销令牌 → 401 固定文案。
func TestRefreshRotateRejectsRevoked(t *testing.T) {
	user := testUser(508, "user508", testHash(t, "fixed-pass-1"), UserActive)
	codec := &stubRefreshCodec{}
	rev := &memRevocation{revoked: true}
	svc, _ := NewRefreshTokenService(codec, rev, rev, &stubByID{users: map[uint64]*User{508: user}})

	_, err := svc.Rotate(context.Background(), "old-token")
	e := errs.As(err)
	if e == nil || e.Code != errs.CodeIDNUnauthenticated || e.Detail != detailRefreshRejected {
		t.Fatalf("已撤销令牌必须 401 + 固定文案：%+v", e)
	}
	if len(rev.revokedJTI) != 0 {
		t.Fatal("已撤销令牌不得被再次作废或换发")
	}
}

// TestRefreshRotateParseFailure：解析失败 → 401 固定文案（不区分原因）。
func TestRefreshRotateParseFailure(t *testing.T) {
	user := testUser(508, "user508", testHash(t, "fixed-pass-1"), UserActive)
	codec := &stubRefreshCodec{parseErr: errors.New("bad signature")}
	rev := &memRevocation{}
	svc, _ := NewRefreshTokenService(codec, rev, rev, &stubByID{users: map[uint64]*User{508: user}})

	_, err := svc.Rotate(context.Background(), "garbage")
	e := errs.As(err)
	if e == nil || e.Code != errs.CodeIDNUnauthenticated || e.Detail != detailRefreshRejected {
		t.Fatalf("解析失败必须 401 + 固定文案：%+v", e)
	}
}

// TestRefreshRotateRevocationStoreDown：吊销列表不可用 → 500（fail-closed，不放行）。
func TestRefreshRotateRevocationStoreDown(t *testing.T) {
	user := testUser(508, "user508", testHash(t, "fixed-pass-1"), UserActive)
	codec := &stubRefreshCodec{}
	rev := &memRevocation{checkErr: errors.New("redis down")}
	svc, _ := NewRefreshTokenService(codec, rev, rev, &stubByID{users: map[uint64]*User{508: user}})

	_, err := svc.Rotate(context.Background(), "old-token")
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("吊销列表故障必须 500，实际 %v", err)
	}
}

// TestRefreshRotateDeletedUser：主体已删除 → 401 固定文案（不泄露「用户曾存在」）。
func TestRefreshRotateDeletedUser(t *testing.T) {
	codec := &stubRefreshCodec{}
	rev := &memRevocation{}
	svc, _ := NewRefreshTokenService(codec, rev, rev, &stubByID{users: map[uint64]*User{}})

	_, err := svc.Rotate(context.Background(), "old-token")
	e := errs.As(err)
	if e == nil || e.Code != errs.CodeIDNUnauthenticated || e.Detail != detailRefreshRejected {
		t.Fatalf("主体不存在必须 401 + 固定文案：%+v", e)
	}
}

// TestRefreshRotateDisabledUser：禁用账号 → 403（不换发令牌）。
func TestRefreshRotateDisabledUser(t *testing.T) {
	user := testUser(508, "user508", testHash(t, "fixed-pass-1"), UserDisabled)
	codec := &stubRefreshCodec{}
	rev := &memRevocation{}
	svc, _ := NewRefreshTokenService(codec, rev, rev, &stubByID{users: map[uint64]*User{508: user}})

	_, err := svc.Rotate(context.Background(), "old-token")
	e := errs.As(err)
	if e == nil || e.Code != errs.CodeIDNAccountDisabled {
		t.Fatalf("禁用账号必须 403，实际 %v", err)
	}
}

// TestRefreshRotateRevokeFailureIs500：作废旧 jti 失败 → 500 且不签发新令牌。
func TestRefreshRotateRevokeFailureIs500(t *testing.T) {
	user := testUser(508, "user508", testHash(t, "fixed-pass-1"), UserActive)
	codec := &stubRefreshCodec{}
	rev := &memRevocation{revokeErr: errors.New("redis down")}
	svc, _ := NewRefreshTokenService(codec, rev, rev, &stubByID{users: map[uint64]*User{508: user}})

	_, err := svc.Rotate(context.Background(), "old-token")
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("作废失败必须 500，实际 %v", err)
	}
	if codec.issued != 0 {
		t.Fatal("作废失败后不得签发新令牌（否则留下两把可用令牌）")
	}
}

// ── 5. HMAC 刷新令牌编解码（安全专项） ────────────────────────────────

const testJWTSecret = "0123456789abcdef0123456789abcdef" // 32 字节

func newTestRefreshCodec(t *testing.T) *HMACRefreshTokenCodec {
	t.Helper()
	c, err := NewHMACRefreshTokenCodec(testJWTSecret, "caiwu", 720*time.Hour, nowTime)
	if err != nil {
		t.Fatalf("NewHMACRefreshTokenCodec: %v", err)
	}
	return c
}

// TestRefreshTokenRoundTrip：签发 → 解析，sub/jti/时刻一致。
func TestRefreshTokenRoundTrip(t *testing.T) {
	c := newTestRefreshCodec(t)
	issued, err := c.IssueRefreshToken(context.Background(), "508", nowTime())
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	parsed, err := c.ParseRefreshToken(context.Background(), issued.Value, nowTime())
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if parsed.Subject != "508" || parsed.JTI != issued.JTI {
		t.Fatalf("载荷不一致：%+v vs %+v", parsed, issued)
	}
}

// TestRefreshTokenDomainSeparation：**安全专项**。
//
// 三种攻击都必须失败：
//  1. 用 JWT secret 直接签的 access token 当 refresh 用；
//  2. 把 refresh token 的载荷改成 typ=client 重新签名（密钥不同，签不出来）；
//  3. 篡改载荷而不改签名。
func TestRefreshTokenDomainSeparation(t *testing.T) {
	c := newTestRefreshCodec(t)
	ctx := context.Background()

	// 攻击 1：真实 authz.Manager 签出的 access token。
	manager, err := authz.New(
		authzTestConfig(), authz.NewMemoryRevoker(nowTime))
	if err != nil {
		t.Fatalf("authz.New: %v", err)
	}
	access, err := manager.Issue("508", authz.TypClient, nil)
	if err != nil {
		t.Fatalf("Issue access: %v", err)
	}
	if _, perr := c.ParseRefreshToken(ctx, access.Value, nowTime()); perr == nil {
		t.Fatal("access token 不得被当作刷新令牌接受")
	}

	// 攻击 2：篡改载荷（把 typ 改掉）但不改签名。
	issued, _ := c.IssueRefreshToken(ctx, "508", nowTime())
	parts := strings.Split(issued.Value, ".")
	tampered := parts[0] + "." + b64([]byte(`{"sub":"1","typ":"client","jti":"aa","iss":"caiwu","iat":1,"exp":9999999999}`)) + "." + parts[2]
	if _, perr := c.ParseRefreshToken(ctx, tampered, nowTime()); perr == nil {
		t.Fatal("篡改载荷必须被签名校验拒绝")
	}

	// 攻击 2b：**用刷新密钥正确签名**但把 typ 写成 client。
	//
	// 这条专门隔离 typ 闸门：如果实现只依赖「密钥不同」而不校验 typ，
	// 一旦运维把两个密钥配成同一个值（或将来把派生逻辑改掉），
	// access token 就会立刻变成可接受的刷新令牌。这里必须仍然被拒绝。
	clientTypPayload := `{"sub":"508","typ":"client","jti":"aabbccdd","iss":"caiwu","iat":1,"exp":9999999999}`
	signingInput := b64([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + b64([]byte(clientTypPayload))
	forged := signingInput + "." + b64(c.sign(signingInput))
	if _, perr := c.ParseRefreshToken(ctx, forged, nowTime()); perr == nil {
		t.Fatal("typ=client 的载荷必须被 typ 闸门拒绝（不能只依赖密钥分离）")
	}

	// 攻击 3：截断 / 乱码。
	for _, bad := range []string{"", "a.b", "a.b.c.d", strings.Repeat("x", maxRefreshTokenLen+1)} {
		if _, perr := c.ParseRefreshToken(ctx, bad, nowTime()); perr == nil {
			t.Fatalf("非法令牌 %q 必须被拒绝", bad)
		}
	}
}

// TestRefreshTokenExpired：过期令牌必须拒绝。
func TestRefreshTokenExpired(t *testing.T) {
	c := newTestRefreshCodec(t)
	issued, _ := c.IssueRefreshToken(context.Background(), "508", nowTime())
	later := nowTime().Add(721 * time.Hour)
	_, err := c.ParseRefreshToken(context.Background(), issued.Value, later)
	if err == nil {
		t.Fatal("过期令牌必须拒绝")
	}
	if !errors.Is(err, ErrRefreshTokenInvalid) {
		t.Fatalf("过期必须包装 ErrRefreshTokenInvalid：%v", err)
	}
}

// TestRefreshTokenCodecConfig：密钥长度 / issuer / TTL / clock 四类配置错误。
func TestRefreshTokenCodecConfig(t *testing.T) {
	if _, err := NewHMACRefreshTokenCodec("short", "caiwu", 720*time.Hour, nowTime); err == nil {
		t.Fatal("短密钥必须拒绝")
	}
	if _, err := NewHMACRefreshTokenCodec(testJWTSecret, "", 720*time.Hour, nowTime); err == nil {
		t.Fatal("空 issuer 必须拒绝")
	}
	if _, err := NewHMACRefreshTokenCodec(testJWTSecret, "caiwu", time.Minute, nowTime); err == nil {
		t.Fatal("过短的 TTL 必须拒绝")
	}
	if _, err := NewHMACRefreshTokenCodec(testJWTSecret, "caiwu", 720*time.Hour, nil); err == nil {
		t.Fatal("nil 时钟必须拒绝")
	}
}

// authzTestConfig 是 authz.Manager 的测试配置。
//
// 用真实 config.JWTConfig：authz.New 会校验 TTL 区间与密钥长度，
// 手搓一个「看起来像」的结构体会让这些校验在测试里失效。
func authzTestConfig() config.JWTConfig {
	return config.JWTConfig{
		Secret:     testJWTSecret,
		Issuer:     "caiwu",
		AccessTTL:  15 * time.Minute,
		RefreshTTL: 720 * time.Hour,
	}
}

// TestCodeDigestIsKeyed：**安全专项**。
//
// 摘要必须依赖密钥、依赖全部参数、且不同参数组合不碰撞。
func TestCodeDigestIsKeyed(t *testing.T) {
	a, err := NewCodeSecrets(testJWTSecret)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewCodeSecrets(testJWTSecret + "x")
	if err != nil {
		t.Fatal(err)
	}
	if CodeDigest(a, "login", "sms", "13800005678") == CodeDigest(b, "login", "sms", "13800005678") {
		t.Fatal("不同密钥必须产出不同摘要")
	}
	if CodeDigest(a, "login", "sms", "1") == CodeDigest(a, "login", "sms", "2") {
		t.Fatal("不同目标必须产出不同摘要")
	}
	// 分隔符必须生效：("ab","c") 与 ("a","bc") 不能碰撞。
	if CodeDigest(a, "ab", "c") == CodeDigest(a, "a", "bc") {
		t.Fatal("参数拼接必须用分隔符（否则存在碰撞）")
	}
	if len(CodeDigest(a, "x")) != 64 {
		t.Fatalf("摘要必须是 64 个十六进制字符，实际 %d", len(CodeDigest(a, "x")))
	}
	// nil / 空密钥必须返回空串（fail-closed，而不是放行）。
	if CodeDigest(nil, "x") != "" || CodeDigest(&CodeSecrets{}, "x") != "" {
		t.Fatal("无密钥时摘要必须为空")
	}
	if _, err := NewCodeSecrets("short"); err == nil {
		t.Fatal("短密钥必须拒绝")
	}
	if !DigestEqual(CodeDigest(a, "x"), CodeDigest(a, "x")) {
		t.Fatal("相同摘要必须相等")
	}
	if DigestEqual(CodeDigest(a, "x"), CodeDigest(a, "y")) {
		t.Fatal("不同摘要必须不等")
	}
}

// ── 6. 脱敏（安全专项） ────────────────────────────────────────────────

// TestMaskHelpers 覆盖手机号 / 邮箱 / 支付宝账号的脱敏口径。
func TestMaskHelpers(t *testing.T) {
	phoneCases := map[string]string{
		"13800005678":   "138****5678",
		"138-0000-5678": "138****5678",
		"1234567":       "*******", // ≤7 位整体打码
		"":              "",
		"abc":           "",
	}
	for in, want := range phoneCases {
		if got := MaskPhoneNumber(in); got != want {
			t.Fatalf("MaskPhoneNumber(%q) = %q，期望 %q", in, got, want)
		}
	}
	emailCases := map[string]string{
		"alice@example.com": "al***@example.com",
		"ab@example.com":    "a*@example.com",
		"a@example.com":     "a*@example.com",
		"not-an-email":      "",
		"":                  "",
	}
	for in, want := range emailCases {
		if got := MaskEmail(in); got != want {
			t.Fatalf("MaskEmail(%q) = %q，期望 %q", in, got, want)
		}
	}
	if got := MaskAccount("alice@example.com"); got != "al***@example.com" {
		t.Fatalf("支付宝邮箱账号脱敏不对：%q", got)
	}
	if got := MaskAccount("13800005678"); got != "138****5678" {
		t.Fatalf("支付宝手机号脱敏不对：%q", got)
	}
	if got := MaskAccount(""); got != "" {
		t.Fatalf("空账号必须脱敏成空串：%q", got)
	}
}

// TestDeriveNotificationChannels：渠道视图的派生口径。
func TestDeriveNotificationChannels(t *testing.T) {
	on := DeriveNotificationChannels(true)
	if !on.InApp || !on.Email || !on.SMS {
		t.Fatalf("全开派生错误：%+v", on)
	}
	off := DeriveNotificationChannels(false)
	if !off.InApp || off.Email || !off.SMS {
		t.Fatalf("邮件关闭派生错误：%+v", off)
	}
}

// ── 7. HTTP 层 ─────────────────────────────────────────────────────────

// authExtraHTTP 是 HTTP 测试的完整装配。
type authExtraHTTP struct {
	f   *httpFixture
	h   *AuthExtraHandler
	acc *memAccounts
	cod *memCodes
	prf *memPrefs
	ali *memAlipay
	aud *memAuditor
	cap *stubCaptcha
	snd *stubSender
	rtc *stubRefreshCodec
	rvk *memRevocation
}

// newAuthExtraHTTP 装配 base Handler（既有 httpFixture）+ 本文件的 handler。
func newAuthExtraHTTP(t *testing.T) *authExtraHTTP {
	t.Helper()
	base := newHTTPFixture(t, testHash(t, "old-password"))
	phone := "13800005678"
	email := "user508@example.com"
	masked := "138****5678"
	base.users.users[508].Phone = &phone
	base.users.users[508].PhoneMasked = &masked
	base.users.users[508].Email = &email

	acc := newMemAccounts(base.users.users[508])
	cod := &memCodes{accepted: map[string]bool{}}
	byID := &stubByID{users: map[uint64]*User{508: base.users.users[508]}}
	svc, err := NewClientAuthServiceWith(acc, byID, cod, realVerifier(t),
		&memRevoker{}, WithClientAuthClock(nowTime))
	if err != nil {
		t.Fatalf("NewClientAuthService: %v", err)
	}
	rtc := &stubRefreshCodec{}
	rvk := &memRevocation{}
	refresh, err := NewRefreshTokenService(rtc, rvk, rvk, byID)
	if err != nil {
		t.Fatalf("NewRefreshTokenService: %v", err)
	}
	prf := &memPrefs{}
	ali := &memAlipay{}
	aud := &memAuditor{}
	cap := &stubCaptcha{cfg: &CaptchaConfig{Enabled: true, Provider: "geetest", SiteKey: "k"}}
	snd := &stubSender{}

	h, err := NewAuthExtraHandler(AuthExtraDeps{
		Base: base.handler, Auth: svc, Refresh: refresh, RefreshTokens: rtc,
		Prefs: prf, Alipay: ali, CodeSender: snd, Captcha: cap, Auditor: aud,
		Clock: nowTime,
	})
	if err != nil {
		t.Fatalf("NewAuthExtraHandler: %v", err)
	}
	return &authExtraHTTP{
		f: base, h: h, acc: acc, cod: cod, prf: prf, ali: ali,
		aud: aud, cap: cap, snd: snd, rtc: rtc, rvk: rvk,
	}
}

// do 发送请求到「base + extra」合并后的路由器。
func (a *authExtraHTTP) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, http.NoBody)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	r.RemoteAddr = "203.0.113.7:51234"
	r.Header.Set("User-Agent", "Mozilla/5.0 (test)")
	router := a.f.handler.Routes()
	a.h.MountPublicExtra(router)
	a.h.MountClientExtra(router)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

// TestHTTPExtraRoutesMounted：13 条路由全部可达（不因未挂载而 404）。
func TestHTTPExtraRoutesMounted(t *testing.T) {
	a := newAuthExtraHTTP(t)
	a.f.asClient("508")
	cases := []struct{ method, path string }{
		{http.MethodPost, "/client/auth/token/refresh"},
		{http.MethodPost, "/client/auth/login/code"},
		{http.MethodPost, "/client/auth/register"},
		{http.MethodPost, "/client/auth/password/reset"},
		{http.MethodPatch, "/client/auth/me/phone"},
		{http.MethodPatch, "/client/auth/me/email"},
		{http.MethodGet, "/client/auth/me/notification_preferences"},
		{http.MethodPatch, "/client/auth/me/notification_preferences"},
		{http.MethodGet, "/client/auth/me/alipay_account"},
		{http.MethodPatch, "/client/auth/me/alipay_account"},
		{http.MethodPost, "/client/auth/codes/sms"},
		{http.MethodPost, "/client/auth/codes/email"},
		{http.MethodGet, "/client/auth/captcha/config"},
	}
	for _, c := range cases {
		// 空 body 的 POST/PATCH 会得到 422（解析失败），但绝不应该是 404/405。
		w := a.do(t, c.method, c.path, "")
		if w.Code == http.StatusNotFound || w.Code == http.StatusMethodNotAllowed {
			t.Fatalf("%s %s 未挂载（%d）", c.method, c.path, w.Code)
		}
	}
}

// TestHTTPExtraAuthBoundary：受保护端点缺令牌 401；公开端点不要求令牌。
func TestHTTPExtraAuthBoundary(t *testing.T) {
	a := newAuthExtraHTTP(t)
	// 未登录访问受保护端点 → 401。
	w := a.do(t, http.MethodGet, "/client/auth/me/notification_preferences", "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("未登录读偏好必须 401，实际 %d", w.Code)
	}
	// 公开端点：匿名也应得到业务响应（而不是 401）。
	w = a.do(t, http.MethodGet, "/client/auth/captcha/config", "")
	if w.Code != http.StatusOK {
		t.Fatalf("验证码配置必须公开可读，实际 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestHTTPRefreshToken：刷新成功返回 TokenPair（含新 refresh_token）。
func TestHTTPRefreshToken(t *testing.T) {
	a := newAuthExtraHTTP(t)
	w := a.do(t, http.MethodPost, "/client/auth/token/refresh",
		`{"refresh_token":"`+strings.Repeat("a", 40)+`"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("刷新失败：%d %s", w.Code, w.Body.String())
	}
	var dto tokenPairDTO
	decodeData(t, w, &dto)
	if dto.AccessToken == "" || dto.RefreshToken == "" || dto.TokenType != labelTokenBearer {
		t.Fatalf("TokenPair 不完整：%+v", dto)
	}
	if dto.ExpiresIn <= 0 {
		t.Fatalf("expires_in 必须为正：%d", dto.ExpiresIn)
	}
}

// TestHTTPRefreshTokenShortRejected：短令牌 → 401（不泄露长度以外的信息）。
func TestHTTPRefreshTokenShortRejected(t *testing.T) {
	a := newAuthExtraHTTP(t)
	w := a.do(t, http.MethodPost, "/client/auth/token/refresh", `{"refresh_token":"abc"}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("短令牌必须 401，实际 %d", w.Code)
	}
	if code := problemCode(t, w); code != errs.CodeIDNUnauthenticated {
		t.Fatalf("错误码不对：%s", code)
	}
}

// TestHTTPLoginByCode：验证码登录成功返回 TokenPair + 审计。
func TestHTTPLoginByCode(t *testing.T) {
	a := newAuthExtraHTTP(t)
	a.cod.accepted[codeKey(PurposeLogin, ChannelSMS, "13800005678", "123456")] = true
	w := a.do(t, http.MethodPost, "/client/auth/login/code",
		`{"target":"13800005678","channel":"sms","code":"123456"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("登录失败：%d %s", w.Code, w.Body.String())
	}
	var dto tokenPairDTO
	decodeData(t, w, &dto)
	if dto.AccessToken == "" || dto.RefreshToken == "" {
		t.Fatalf("登录必须同时返回两种令牌：%+v", dto)
	}
	if len(a.aud.events) != 1 || a.aud.events[0].Action != ActionSecurityCodeLogin {
		t.Fatalf("验证码登录必须写审计：%+v", a.aud.events)
	}
}

// TestHTTPLoginByCodeUnknownField：未知字段 422（含误传 user_id）。
func TestHTTPLoginByCodeUnknownField(t *testing.T) {
	a := newAuthExtraHTTP(t)
	w := a.do(t, http.MethodPost, "/client/auth/login/code",
		`{"target":"13800005678","channel":"sms","code":"123456","user_id":"1"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("未知字段必须 422，实际 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestHTTPCodeFailuresAreIndistinguishable：**安全专项（传输层）**。
//
// 两种失败必须产出完全相同的 status / Content-Type / body。
func TestHTTPCodeFailuresAreIndistinguishable(t *testing.T) {
	a := newAuthExtraHTTP(t)
	// A：码不对。
	wrong := a.do(t, http.MethodPost, "/client/auth/login/code",
		`{"target":"13800005678","channel":"sms","code":"000000"}`)
	// B：码对但账号不存在。
	a.cod.accepted[codeKey(PurposeLogin, ChannelSMS, "13999999999", "123456")] = true
	unknown := a.do(t, http.MethodPost, "/client/auth/login/code",
		`{"target":"13999999999","channel":"sms","code":"123456"}`)

	if wrong.Code != unknown.Code {
		t.Fatalf("状态码不同：%d vs %d", wrong.Code, unknown.Code)
	}
	if wrong.Header().Get("Content-Type") != unknown.Header().Get("Content-Type") {
		t.Fatal("Content-Type 不同")
	}
	if wrong.Body.String() != unknown.Body.String() {
		t.Fatalf("响应体不同（账号枚举面）：\nA=%s\nB=%s", wrong.Body.String(), unknown.Body.String())
	}
}

// TestHTTPRegister：注册 201 + Location + TokenPair。
func TestHTTPRegister(t *testing.T) {
	a := newAuthExtraHTTP(t)
	a.cod.accepted[codeKey(PurposeRegister, ChannelSMS, "13900001111", "654321")] = true
	w := a.do(t, http.MethodPost, "/client/auth/register",
		`{"account":"13900001111","password":"brand-new-pass","channel":"sms","code":"654321"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("注册必须 201，实际 %d %s", w.Code, w.Body.String())
	}
	if loc := w.Header().Get("Location"); loc == "" {
		t.Fatal("注册必须返回 Location")
	}
	var dto tokenPairDTO
	decodeData(t, w, &dto)
	if dto.AccessToken == "" || dto.RefreshToken == "" {
		t.Fatalf("注册必须签发两种令牌：%+v", dto)
	}
}

// TestHTTPResetPassword：成功 204。
func TestHTTPResetPassword(t *testing.T) {
	a := newAuthExtraHTTP(t)
	a.cod.accepted[codeKey(PurposeResetPassword, ChannelSMS, "13800005678", "111111")] = true
	w := a.do(t, http.MethodPost, "/client/auth/password/reset",
		`{"target":"13800005678","channel":"sms","code":"111111","new_password":"new-strong-pass"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("重置必须 204，实际 %d %s", w.Code, w.Body.String())
	}
}

// TestHTTPNotificationPreferences：读 → 改 → 回读；响应形状与渠道派生一致。
func TestHTTPNotificationPreferences(t *testing.T) {
	a := newAuthExtraHTTP(t)
	a.f.asClient("508")

	w := a.do(t, http.MethodGet, "/client/auth/me/notification_preferences", "")
	if w.Code != http.StatusOK {
		t.Fatalf("读偏好失败：%d %s", w.Code, w.Body.String())
	}
	var got notificationPreferencesDTO
	decodeData(t, w, &got)
	if !got.Channels.InApp || !got.Channels.SMS || !got.Channels.Email {
		t.Fatalf("默认偏好派生不对：%+v", got.Channels)
	}
	if len(got.EventToggles) != len(NotificationToggleKeys()) {
		t.Fatalf("event_toggles 必须完整：%d", len(got.EventToggles))
	}

	// 只改 marketing，其余不动。
	w = a.do(t, http.MethodPatch, "/client/auth/me/notification_preferences",
		`{"event_toggles":{"marketing":true}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("改偏好失败：%d %s", w.Code, w.Body.String())
	}
	if a.prf.written == nil || !a.prf.written.EventToggles[ToggleMarketing] {
		t.Fatalf("营销开关未写入：%+v", a.prf.written)
	}
	if !a.prf.written.EventToggles[ToggleLoginLocation] {
		t.Fatal("未提交的开关必须保持原值（不能被零值覆盖）")
	}
}

// TestHTTPNotificationPreferencesRejectsUnclosableChannels：站内信 / 短信不可关。
func TestHTTPNotificationPreferencesRejectsUnclosableChannels(t *testing.T) {
	a := newAuthExtraHTTP(t)
	a.f.asClient("508")
	for _, body := range []string{
		`{"channels":{"inapp":false}}`,
		`{"channels":{"sms":false}}`,
	} {
		w := a.do(t, http.MethodPatch, "/client/auth/me/notification_preferences", body)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("不可关闭的渠道必须 422：body=%s 实际 %d", body, w.Code)
		}
	}
	// 只发 email 时不得因为 inapp/sms 缺省被判 false。
	w := a.do(t, http.MethodPatch, "/client/auth/me/notification_preferences",
		`{"channels":{"email":true}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("只改 email 必须成功：%d %s", w.Code, w.Body.String())
	}
}

// TestHTTPNotificationPreferencesUnknownToggle：未知事件键 422。
func TestHTTPNotificationPreferencesUnknownToggle(t *testing.T) {
	a := newAuthExtraHTTP(t)
	a.f.asClient("508")
	w := a.do(t, http.MethodPatch, "/client/auth/me/notification_preferences",
		`{"event_toggles":{"nope":true}}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("未知键必须 422，实际 %d", w.Code)
	}
}

// TestHTTPAlipayAccount：读（未绑定）→ 改 → 回读脱敏。
func TestHTTPAlipayAccount(t *testing.T) {
	a := newAuthExtraHTTP(t)
	a.f.asClient("508")

	w := a.do(t, http.MethodGet, "/client/auth/me/alipay_account", "")
	if w.Code != http.StatusOK {
		t.Fatalf("读支付宝账号失败：%d", w.Code)
	}
	var got alipayAccountDTO
	decodeData(t, w, &got)
	if got.Account != nil || got.Verified {
		t.Fatalf("未绑定时应为空视图：%+v", got)
	}

	// 回传 GET 的响应形状（含 real_name_masked）必须被接受且不写姓名。
	// **必须先验证二次因子**（第 1 道审查 B-5）：无口令直接 422。
	if w := a.do(t, http.MethodPatch, "/client/auth/me/alipay_account",
		`{"account":"13900002222"}`); w.Code == http.StatusOK {
		t.Fatal("无二次验证因子不得修改支付宝账号（这是资金打款目标）")
	}

	// 带正确口令 + 回传 GET 的响应形状（含 real_name_masked）必须被接受且不写姓名。
	w = a.do(t, http.MethodPatch, "/client/auth/me/alipay_account",
		`{"account":"13900002222","current_password":"old-password","real_name_masked":"张*","verified":true,"updated_at":"2026-01-01T00:00:00Z"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("改支付宝账号失败：%d %s", w.Code, w.Body.String())
	}
	var after alipayAccountDTO
	decodeData(t, w, &after)
	if after.Account == nil || *after.Account != "139****2222" {
		t.Fatalf("响应必须是脱敏账号：%+v", after)
	}
	if a.ali.written != "13900002222" {
		t.Fatalf("写入值不对：%q", a.ali.written)
	}
	if len(a.aud.events) != 1 || a.aud.events[0].Action != ActionSecurityAlipayUpdate {
		t.Fatalf("改支付宝账号必须写审计：%+v", a.aud.events)
	}
	if strings.Contains(a.aud.events[0].Detail, "13900002222") {
		t.Fatalf("审计 detail 含完整账号（PII 泄露）：%q", a.aud.events[0].Detail)
	}
}

// TestHTTPAlipayAccountValidation：空账号 / 非法形态 422。
func TestHTTPAlipayAccountValidation(t *testing.T) {
	a := newAuthExtraHTTP(t)
	a.f.asClient("508")
	for _, body := range []string{
		`{"account":""}`,
		`{"account":"not-an-account"}`,
		`{}`,
	} {
		w := a.do(t, http.MethodPatch, "/client/auth/me/alipay_account", body)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("非法账号必须 422：body=%s 实际 %d", body, w.Code)
		}
	}
}

// TestHTTPSendCodeWithoutSender：**未接入发码时显式拒绝**（不伪造 202）。
func TestHTTPSendCodeWithoutSender(t *testing.T) {
	base := newHTTPFixture(t, testHash(t, "old-password"))
	h, err := NewAuthExtraHandler(AuthExtraDeps{Base: base.handler, Clock: nowTime})
	if err != nil {
		t.Fatal(err)
	}
	router := base.handler.Routes()
	h.MountPublicExtra(router)

	for _, c := range []struct{ path, body string }{
		{"/client/auth/codes/sms", `{"phone":"13800005678","purpose":"login"}`},
		{"/client/auth/codes/email", `{"email":"a@example.com","purpose":"login"}`},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, c.path, strings.NewReader(c.body))
		r.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, r)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s 必须 422（未接入），实际 %d", c.path, w.Code)
		}
		if !strings.Contains(w.Body.String(), "尚未接入") {
			t.Fatalf("必须说明「尚未接入」：%s", w.Body.String())
		}
	}
}

// TestHTTPSendCodeValidation：格式错误先于「未接入」返回（否则永远修不好请求）。
func TestHTTPSendCodeValidation(t *testing.T) {
	a := newAuthExtraHTTP(t)
	// 即使注入了 sender，非法入参也必须 422 且不发送。
	w := a.do(t, http.MethodPost, "/client/auth/codes/sms",
		`{"phone":"123","purpose":"login"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法手机号必须 422，实际 %d", w.Code)
	}
	// 渠道不支持的用途。
	w = a.do(t, http.MethodPost, "/client/auth/codes/sms",
		`{"phone":"13800005678","purpose":"bind_email"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("sms 不得接受 bind_email，实际 %d", w.Code)
	}
	if len(a.snd.sent) != 0 {
		t.Fatalf("非法请求不得触达发送器：%v", a.snd.sent)
	}
	// 合法请求 → 202。
	w = a.do(t, http.MethodPost, "/client/auth/codes/sms",
		`{"phone":"13800005678","purpose":"login"}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("合法发码必须 202，实际 %d %s", w.Code, w.Body.String())
	}
	if len(a.snd.sent) != 1 {
		t.Fatalf("发送器未被调用：%v", a.snd.sent)
	}
}

// TestHTTPCaptchaConfig：配了 provider 就回 enabled；没配就回禁用状态。
func TestHTTPCaptchaConfig(t *testing.T) {
	a := newAuthExtraHTTP(t)
	w := a.do(t, http.MethodGet, "/client/auth/captcha/config", "")
	var dto captchaConfigDTO
	decodeData(t, w, &dto)
	if !dto.Enabled || dto.Provider != "geetest" || dto.SiteKey != "k" {
		t.Fatalf("配置映射不对：%+v", dto)
	}

	// 未注入 provider → 禁用状态（契约合法值）。
	base := newHTTPFixture(t, testHash(t, "fixed-pass-1"))
	h, _ := NewAuthExtraHandler(AuthExtraDeps{Base: base.handler, Clock: nowTime})
	router := base.handler.Routes()
	h.MountPublicExtra(router)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/client/auth/captcha/config", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("禁用状态也必须 200，实际 %d", rec.Code)
	}
	var off captchaConfigDTO
	decodeData(t, rec, &off)
	if off.Enabled || off.Provider != "none" {
		t.Fatalf("未接入时必须返回禁用状态：%+v", off)
	}
}

// TestHTTPChangePhoneRequiresAuth：未登录换绑 → 401（身份只从 claims 取）。
func TestHTTPChangePhoneRequiresAuth(t *testing.T) {
	a := newAuthExtraHTTP(t)
	w := a.do(t, http.MethodPatch, "/client/auth/me/phone",
		`{"phone":"13900002222","code":"222222","password":"old-password"}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("未登录必须 401，实际 %d", w.Code)
	}
}

// TestHTTPChangePhoneIgnoresBodyUserID：请求体带 user_id 必须 422（不得被采纳）。
func TestHTTPChangePhoneIgnoresBodyUserID(t *testing.T) {
	a := newAuthExtraHTTP(t)
	a.f.asClient("508")
	w := a.do(t, http.MethodPatch, "/client/auth/me/phone",
		`{"phone":"13900002222","code":"222222","password":"old-password","user_id":"1"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("未知字段 user_id 必须 422，实际 %d", w.Code)
	}
}

// TestHTTPChangePhoneSuccess：成功 204，且审计 detail 不含完整手机号。
func TestHTTPChangePhoneSuccess(t *testing.T) {
	a := newAuthExtraHTTP(t)
	a.f.asClient("508")
	a.cod.accepted[codeKey(PurposeBindPhone, ChannelSMS, "13900002222", "222222")] = true
	w := a.do(t, http.MethodPatch, "/client/auth/me/phone",
		`{"phone":"13900002222","code":"222222","password":"old-password"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("换绑失败：%d %s", w.Code, w.Body.String())
	}
	if len(a.aud.events) != 1 || a.aud.events[0].Action != ActionSecurityPhoneUpdate {
		t.Fatalf("换绑必须写审计：%+v", a.aud.events)
	}
	if strings.Contains(a.aud.events[0].Detail, "13900002222") {
		t.Fatalf("审计 detail 含完整手机号：%q", a.aud.events[0].Detail)
	}
}

// TestHTTPChangeEmailSuccess：成功 204。
func TestHTTPChangeEmailSuccess(t *testing.T) {
	a := newAuthExtraHTTP(t)
	a.f.asClient("508")
	a.cod.accepted[codeKey(PurposeBindEmail, ChannelEmail, "next@example.com", "333333")] = true
	w := a.do(t, http.MethodPatch, "/client/auth/me/email",
		`{"email":"next@example.com","code":"333333","password":"old-password"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("换绑邮箱失败：%d %s", w.Code, w.Body.String())
	}
}

// TestAuthExtraResponsesCarryNoSecrets：**安全专项**。
//
// 遍历所有成功响应，断言其中**不含**口令哈希、完整手机号、完整邮箱。
// 这是「凭据与完整 PII 不得进响应」这条红线的具名执行点。
func TestAuthExtraResponsesCarryNoSecrets(t *testing.T) {
	a := newAuthExtraHTTP(t)
	hash := a.f.users.users[508].PasswordHash
	if hash == "" {
		t.Fatal("fixture 缺口令哈希")
	}
	a.f.asClient("508")
	a.cod.accepted[codeKey(PurposeLogin, ChannelSMS, "13800005678", "123456")] = true
	a.cod.accepted[codeKey(PurposeBindPhone, ChannelSMS, "13900002222", "222222")] = true
	a.ali.acct = &AlipayAccount{Account: ptr("13800005678"), RealName: "张三"}

	responses := []*httptest.ResponseRecorder{
		a.do(t, http.MethodPost, "/client/auth/login/code",
			`{"target":"13800005678","channel":"sms","code":"123456"}`),
		a.do(t, http.MethodGet, "/client/auth/me/notification_preferences", ""),
		a.do(t, http.MethodGet, "/client/auth/me/alipay_account", ""),
		a.do(t, http.MethodPatch, "/client/auth/me/alipay_account",
			`{"account":"13900002222"}`),
		a.do(t, http.MethodPatch, "/client/auth/me/notification_preferences",
			`{"event_toggles":{"marketing":true}}`),
	}
	for i, w := range responses {
		body := w.Body.String()
		if strings.Contains(body, hash) {
			t.Fatalf("响应 #%d 含口令哈希：%s", i, body)
		}
		if strings.Contains(body, "$2y$") || strings.Contains(body, "$2a$") {
			t.Fatalf("响应 #%d 含 bcrypt 前缀：%s", i, body)
		}
		// 完整手机号 / 邮箱不得出现（脱敏形式可以）。
		if strings.Contains(body, "13800005678") {
			t.Fatalf("响应 #%d 含完整手机号：%s", i, body)
		}
		if strings.Contains(body, "13900002222") {
			t.Fatalf("响应 #%d 含完整支付宝账号：%s", i, body)
		}
		if strings.Contains(body, "user508@example.com") {
			t.Fatalf("响应 #%d 含完整邮箱：%s", i, body)
		}
	}
}

// TestHTTPRefreshMissingField：缺 refresh_token → 401（不是 422，避免泄露字段要求差异）。
func TestHTTPRefreshMissingField(t *testing.T) {
	a := newAuthExtraHTTP(t)
	w := a.do(t, http.MethodPost, "/client/auth/token/refresh", `{}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("缺字段必须 401，实际 %d %s", w.Code, w.Body.String())
	}
}

// TestHTTPRefreshRotateFailure：轮换失败 → 401 且响应不含旧令牌原文。
func TestHTTPRefreshRotateFailure(t *testing.T) {
	a := newAuthExtraHTTP(t)
	a.rvk.revoked = true
	raw := strings.Repeat("b", 40)
	w := a.do(t, http.MethodPost, "/client/auth/token/refresh",
		`{"refresh_token":"`+raw+`"}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("已撤销令牌必须 401，实际 %d", w.Code)
	}
	if strings.Contains(w.Body.String(), raw) {
		t.Fatalf("响应回显了令牌原文：%s", w.Body.String())
	}
}

// TestAuditNilIsWarningNotFailure：未接入审计时业务仍成功（显式降级）。
func TestAuditNilIsWarningNotFailure(t *testing.T) {
	base := newHTTPFixture(t, testHash(t, "old-password"))
	phone, masked := "13800005678", "138****5678"
	base.users.users[508].Phone = &phone
	base.users.users[508].PhoneMasked = &masked
	acc := newMemAccounts(base.users.users[508])
	codes := &memCodes{accepted: map[string]bool{
		codeKey(PurposeLogin, ChannelSMS, phone, "123456"): true,
	}}
	svc, _ := NewClientAuthServiceWith(acc,
		&stubByID{users: map[uint64]*User{508: base.users.users[508]}},
		codes, realVerifier(t), &memRevoker{}, WithClientAuthClock(nowTime))
	h, err := NewAuthExtraHandler(AuthExtraDeps{
		Base: base.handler, Auth: svc, Clock: nowTime, // 无 Auditor / RefreshTokens
	})
	if err != nil {
		t.Fatal(err)
	}
	router := base.handler.Routes()
	h.MountPublicExtra(router)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/client/auth/login/code",
		strings.NewReader(`{"target":"13800005678","channel":"sms","code":"123456"}`))
	r.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("无审计时登录必须成功，实际 %d %s", w.Code, w.Body.String())
	}
	// 未注入 RefreshTokens 时响应不含 refresh_token（契约可选字段）。
	var dto tokenPairDTO
	decodeData(t, w, &dto)
	if dto.RefreshToken != "" {
		t.Fatalf("未注入 codec 时不得伪造 refresh_token：%+v", dto)
	}
}

// TestJSONShapeOfPrefsAndAlipay：DTO 字段名与契约逐字一致（前端按此解析）。
func TestJSONShapeOfPrefsAndAlipay(t *testing.T) {
	prefsDTO := newNotificationPreferencesDTO(defaultTestPrefs())
	raw, err := json.Marshal(prefsDTO)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	ch, ok := m["channels"].(map[string]any)
	if !ok {
		t.Fatalf("channels 缺失：%s", raw)
	}
	for _, k := range []string{"inapp", "email", "sms"} {
		if _, ok := ch[k]; !ok {
			t.Fatalf("channels.%s 缺失：%s", k, raw)
		}
	}

	acct := newAlipayAccountDTO(AlipayAccountView{})
	raw, _ = json.Marshal(acct)
	for _, k := range []string{"account", "real_name_masked", "verified", "updated_at"} {
		if !strings.Contains(string(raw), `"`+k+`"`) {
			t.Fatalf("AlipayAccount.%s 缺失：%s", k, raw)
		}
	}
}

// TestRefreshRotationIsAtomic 并发轮换同一把令牌只能成功一次（第 1 道审查 B-3）。
//
// # 为什么这条是安全关键
//
// 轮换的作废用的是 SETNX 语义：第二次作废同一 jti **静默成功**（条目已存在）。
// 若不检查「是否首次」，两个并发请求都会认为作废成功并各自签发新令牌——
// 同一把 refresh token 换出两组凭据，重放检测归零。
//
// 更关键的是：这个并发**攻击者可以主动制造**（拿一把偷到的令牌同时发两个
// 请求），不需要碰巧撞上，所以不能按「极端情况」放过。
func TestRefreshRotationIsAtomic(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	user := &User{ID: 508, Status: UserActive}

	codec := &stubRefreshCodec{
		parseRes: &RefreshToken{
			Value: "raw", Subject: "508", JTI: "jti-old",
			IssuedAt: now.Add(-time.Hour), ExpiresAt: now.Add(6 * 24 * time.Hour),
		},
	}
	rev := &memRevocation{}
	users := &stubByID{users: map[uint64]*User{508: user}}

	svc, err := NewRefreshTokenService(codec, rev, rev, users)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}

	// 首次轮换：应成功。
	if _, err := svc.Rotate(context.Background(), "raw"); err != nil {
		t.Fatalf("首次轮换应成功: %v", err)
	}
	issuedAfterFirst := codec.issued

	// 二次轮换同一把：必须被拒绝，且**不得签发新令牌**。
	if _, err := svc.Rotate(context.Background(), "raw"); err == nil {
		t.Fatal("同一把令牌二次轮换必须失败（否则可换出两组凭据）")
	}
	if codec.issued != issuedAfterFirst {
		t.Fatalf("二次轮换不得签发新令牌（已签发 %d 次，首次后为 %d）",
			codec.issued, issuedAfterFirst)
	}
}
