// test_send_test.go —— 控制台测试发送的守卫与 nil 依赖处理。
package sms

import (
	"context"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// newSendTestService 构造一个「其余依赖齐全、测试发送能力可注入」的服务。
//
// 只在 SendTest 的守卫路径上做断言，因此仓储用最简桩实现即可
// （守卫必须在触碰仓储之前就拦下，缺 cipher/hasher 时不会查库）。
func newSendTestService(t *testing.T) *WriteService {
	t.Helper()
	svc, err := NewWriteService(WriteDeps{
		Signatures:  &memSignatureWriteRepo{rows: map[uint64]*SignatureWriteRecord{}},
		Templates:   newMemTemplateWriteRepo(),
		Channels:    newMemChannelWriteRepo(),
		Grants:      &memGrantRepo{},
		Accounts:    newMemAccountWriteRepo(508),
		Pricing:     &memPricingWriteRepo{},
		TestStore:   stubTestSendStore{},
		TestSender:  stubTestSender{},
		PhoneCipher: stubPhoneCipher{},
		PhoneHasher: stubPhoneHasher{},
		Clock:       func() time.Time { return timeZero },
	})
	if err != nil {
		t.Fatalf("NewWriteService: %v", err)
	}
	return svc
}

// TestSendTestRejectsNilCipherInsteadOfPanicking：APP_KEY 缺失时装配层把
// phoneCipher / phoneHasher 置 nil，必须返回 501 而不是解引用 panic。
//
// 经 httpx.Recover 兜成 500 + 栈会让会员看到「点了就报错」，
// 而运维从一条 panic 日志里看不出该配什么。
func TestSendTestRejectsNilCipherInsteadOfPanicking(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mutate   func(*WriteService)
		wantWord string
	}{
		{"cipher nil", func(s *WriteService) { s.phoneCipher = nil }, "加密"},
		{"hasher nil", func(s *WriteService) { s.phoneHasher = nil }, "哈希"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSendTestService(t)
			tc.mutate(s)
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("不得 panic：%v", r)
				}
			}()
			_, err := s.SendTest(context.Background(), 508, TestSendInput{
				Phones: []string{"13800001111"}, SignatureID: 1, TemplateID: 1,
			})
			if err == nil {
				t.Fatal("必须返回错误")
			}
			if !strings.Contains(err.Error(), tc.wantWord) {
				t.Fatalf("错误应指明原因（%s）: %v", tc.wantWord, err)
			}
			if e := errs.As(err); e == nil || e.Code != errs.CodePLTNotImplemented {
				t.Fatalf("应为 501（PLT_NOT_IMPLEMENTED），实际 %v", err)
			}
		})
	}
}

// ── 最小桩：只满足接口，守卫路径不会调用它们 ───────────────────────────

type stubTestSendStore struct{}

func (stubTestSendStore) LoadSignature(context.Context, uint64, uint64) (*Signature, error) {
	return nil, ErrSignatureNotApproved
}

func (stubTestSendStore) LoadTemplate(context.Context, uint64, uint64) (*TemplateView, error) {
	return nil, ErrTemplateNotApproved
}

func (stubTestSendStore) InsertTestBatch(context.Context, TestBatchInsert) (uint64, error) {
	return 0, nil
}

func (stubTestSendStore) MarkBatchResult(context.Context, uint64, *TestSendResult, string) error {
	return nil
}

type stubTestSender struct{}

func (stubTestSender) SendTest(context.Context, TestSendRequest) (*TestSendResult, error) {
	return &TestSendResult{ProviderBatchID: "stub"}, nil
}

type stubPhoneCipher struct{}

func (stubPhoneCipher) Encrypt(string) (string, error) { return "enc", nil }

type stubPhoneHasher struct{}

func (stubPhoneHasher) Hash(string) string { return "hash" }
