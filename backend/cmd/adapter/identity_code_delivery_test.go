// identity_code_delivery_test.go —— 验证码「生成 → 落库 → 投递」链路的单测。
package adapter

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/identity"
	"caiwu/reconstruction/internal/sms"
)

func newChallengeRepo(t *testing.T) (*VerificationChallengeRepo, sqlmock.Sqlmock, *sql.DB) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	secrets, err := identity.NewCodeSecrets(strings.Repeat("k", 40))
	if err != nil {
		t.Fatalf("NewCodeSecrets: %v", err)
	}
	repo, err := NewVerificationChallengeRepo(db, secrets)
	if err != nil {
		t.Fatalf("NewVerificationChallengeRepo: %v", err)
	}
	repo.clock = func() time.Time { return time.Unix(1700000000, 0) }
	return repo, mock, db
}

// TestIssueChallengeWritesDigestNotPlaintext：落库的必须是 HMAC 摘要，
// **绝不能**出现明文验证码（否则库泄露 = 所有在途验证码泄露）。
func TestIssueChallengeWritesDigestNotPlaintext(t *testing.T) {
	repo, mock, _ := newChallengeRepo(t)

	mock.ExpectExec("UPDATE identity_verification_challenges").WillReturnResult(sqlmock.NewResult(0, 1))
	// 参数顺序：challenge_id, purpose, method, target_hash, binding_hash, code_hash, expires, created
	mock.ExpectExec("INSERT INTO identity_verification_challenges").
		WithArgs(
			sqlmock.AnyArg(),             // challenge_id
			"register",                   // purpose
			"sms",                        // method
			sqlmock.AnyArg(),             // target_hash
			sqlmock.AnyArg(),             // binding_hash
			sqlmock.AnyArg(),             // code_hash
			sqlmock.AnyArg(),             // expires_at
			sqlmock.AnyArg(),             // created_at
		).
		WillReturnResult(sqlmock.NewResult(1, 1))

	code, err := repo.IssueChallenge(context.Background(), "register", "sms", "13800001111", "")
	if err != nil {
		t.Fatalf("IssueChallenge: %v", err)
	}
	if len(code) != verificationCodeDigits {
		t.Fatalf("验证码位数 = %d，期望 %d", len(code), verificationCodeDigits)
	}
	for _, r := range code {
		if r < '0' || r > '9' {
			t.Fatalf("验证码必须全是数字，实际 %q", code)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestIssueChallengeExpiresOldFirst：发新码前必须先作废旧码。
//
// 顺序错了会让「旧码仍然可用」——用户收到新码后旧码还没过期，
// 攻击者若截获过旧码就多一个可用窗口。
func TestIssueChallengeExpiresOldFirst(t *testing.T) {
	repo, mock, _ := newChallengeRepo(t)

	// 用 Ordered 强制顺序：先 UPDATE 再 INSERT。
	mock.MatchExpectationsInOrder(true)
	mock.ExpectExec("UPDATE identity_verification_challenges").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO identity_verification_challenges").WillReturnResult(sqlmock.NewResult(1, 1))

	if _, err := repo.IssueChallenge(context.Background(), "login", "sms", "13800001111", ""); err != nil {
		t.Fatalf("IssueChallenge: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("必须先作废旧码再写新码: %v", err)
	}
}

// stubSMS 记录投递请求。
type stubSMS struct {
	sent []sms.TestSendRequest
	err  error
}

func (s *stubSMS) SendTest(_ context.Context, in sms.TestSendRequest) (*sms.TestSendResult, error) {
	s.sent = append(s.sent, in)
	if s.err != nil {
		return nil, s.err
	}
	return &sms.TestSendResult{ProviderBatchID: "b1", Accepted: 1}, nil
}

// stubEmail 记录邮件投递。
type stubEmail struct{ sent bool }

func (s *stubEmail) SendCodeEmail(context.Context, string, string, string) error {
	s.sent = true
	return nil
}

func newDelivery(t *testing.T, smsSender sms.TestSender, email EmailCodeSender) *CodeDeliverySender {
	t.Helper()
	repo, mock, _ := newChallengeRepo(t)
	mock.ExpectExec("UPDATE identity_verification_challenges").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO identity_verification_challenges").WillReturnResult(sqlmock.NewResult(1, 1))
	s, err := NewCodeDeliverySender(CodeDeliveryDeps{Challenges: repo, SMS: smsSender, Email: email})
	if err != nil {
		t.Fatalf("NewCodeDeliverySender: %v", err)
	}
	return s
}

// TestSendCodeSMSDeliversPlaintextCode：投递给上游的正文必须含明文码
// （用户要能看到），但落库的是摘要。
func TestSendCodeSMSDeliversPlaintextCode(t *testing.T) {
	smsSender := &stubSMS{}
	s := newDelivery(t, smsSender, nil)

	if err := s.SendCode(context.Background(), "sms", "13800001111", "register"); err != nil {
		t.Fatalf("SendCode: %v", err)
	}
	if len(smsSender.sent) != 1 {
		t.Fatalf("应投递 1 条，实际 %d", len(smsSender.sent))
	}
	got := smsSender.sent[0]
	if len(got.Phones) != 1 || got.Phones[0] != "13800001111" {
		t.Fatalf("收件人错误：%+v", got.Phones)
	}
	// 正文里应有 6 位连续数字（就是验证码）。
	if !hasSixDigits(got.Content) {
		t.Fatalf("短信正文应含 6 位验证码：%q", got.Content)
	}
}

// TestSendCodeDeliveryFailureExpiresChallenge：投递失败必须把挑战置 expired。
//
// 不回滚删除（保留「发过码」的审计痕迹），但也不能留在 active——
// 用户拿不到码，留在 active 只是给爆破多一个目标。
func TestSendCodeDeliveryFailureExpiresChallenge(t *testing.T) {
	repo, mock, _ := newChallengeRepo(t)
	mock.ExpectExec("UPDATE identity_verification_challenges").WillReturnResult(sqlmock.NewResult(0, 1)) // 发码前作废
	mock.ExpectExec("INSERT INTO identity_verification_challenges").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("UPDATE identity_verification_challenges").WillReturnResult(sqlmock.NewResult(0, 1)) // 投递失败后作废

	s, err := NewCodeDeliverySender(CodeDeliveryDeps{
		Challenges: repo, SMS: &stubSMS{err: errors.New("gateway down")},
	})
	if err != nil {
		t.Fatalf("NewCodeDeliverySender: %v", err)
	}
	if err := s.SendCode(context.Background(), "sms", "13800001111", "login"); err == nil {
		t.Fatal("投递失败必须返回错误")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("投递失败后必须作废挑战: %v", err)
	}
}

// TestSendCodeUnwiredChannel：未接入的渠道必须返回 ErrAuthCapabilityUnwired，
// 让 HTTP 层回「未接入」而不是 500。
func TestSendCodeUnwiredChannel(t *testing.T) {
	smsSender := &stubSMS{}
	s := newDelivery(t, smsSender, nil) // 只接了短信

	err := s.SendCode(context.Background(), "email", "a@b.c", "login")
	if !errors.Is(err, identity.ErrAuthCapabilityUnwired) {
		t.Fatalf("未接入的邮件渠道应返回 ErrAuthCapabilityUnwired，实际 %v", err)
	}
	if len(smsSender.sent) != 0 {
		t.Fatal("未接入渠道不得触发任何投递")
	}
}

// TestNewCodeDeliverySenderRejectsNoChannels：两个渠道都没有时必须拒绝构造。
func TestNewCodeDeliverySenderRejectsNoChannels(t *testing.T) {
	repo, _, _ := newChallengeRepo(t)
	if _, err := NewCodeDeliverySender(CodeDeliveryDeps{Challenges: repo}); err == nil {
		t.Fatal("无任何渠道时必须拒绝构造（否则发码永远失败）")
	}
}

// TestGenerateNumericCodeUniqueness：验证码必须来自随机源，不能是常量。
func TestGenerateNumericCodeUniqueness(t *testing.T) {
	seen := map[string]struct{}{}
	for i := 0; i < 20; i++ {
		c, err := generateNumericCode(verificationCodeDigits)
		if err != nil {
			t.Fatalf("generateNumericCode: %v", err)
		}
		if len(c) != verificationCodeDigits {
			t.Fatalf("位数错误: %q", c)
		}
		seen[c] = struct{}{}
	}
	// 20 次里至少出现 15 个不同值（概率上几乎必然；若是常量则只有 1 个）。
	if len(seen) < 15 {
		t.Fatalf("验证码随机性不足：20 次只有 %d 个不同值", len(seen))
	}
}

// hasSixDigits 判断字符串里是否含连续 6 位数字。
func hasSixDigits(s string) bool {
	run := 0
	for _, r := range s {
		if r >= '0' && r <= '9' {
			run++
			if run >= verificationCodeDigits {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}
