package billing

// 充值轮询凭证测试。
//
// 票据是**无状态**的：没有服务端存储意味着所有安全性都压在签名与
// 字段比对这两步上，因此逐条钉死篡改场景。

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func newTokenIssuer(t *testing.T) *PollTokenIssuer {
	t.Helper()
	iss, err := NewPollTokenIssuer([]byte("test-secret-key-0123456789"))
	if err != nil {
		t.Fatalf("NewPollTokenIssuer: %v", err)
	}
	// 固定时钟，便于断言过期边界。
	fixed := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	iss.now = func() time.Time { return fixed }
	return iss
}

// TestPollTokenRoundTrip 签发 → 校验通过，并带出正确过期时刻。
func TestPollTokenRoundTrip(t *testing.T) {
	iss := newTokenIssuer(t)
	token, exp, err := iss.Issue("PY-1", 508)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if token == "" || !strings.HasPrefix(token, pollTokenVersion+".") {
		t.Fatalf("票据格式不对: %q", token)
	}
	if exp.Sub(iss.now()) != PollTokenTTL {
		t.Fatalf("过期时间应为 TTL 之后，实际差 %v", exp.Sub(iss.now()))
	}
	if verr := iss.Verify(token, "PY-1", 508); verr != nil {
		t.Fatalf("合法票据应通过: %v", verr)
	}
}

// TestPollTokenRejectsTampering 篡改任意一段（载荷/签名）都必须拒绝。
func TestPollTokenRejectsTampering(t *testing.T) {
	iss := newTokenIssuer(t)
	token, _, _ := iss.Issue("PY-1", 508)
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("票据应有 3 段: %q", token)
	}

	// 改签名
	badSig := parts[0] + "." + parts[1] + "." + strings.Repeat("A", len(parts[2]))
	if err := iss.Verify(badSig, "PY-1", 508); !errors.Is(err, ErrPollTokenInvalid) {
		t.Fatalf("篡改签名应判无效，实际 %v", err)
	}
	// 改载荷（换支付单号）
	other, _, _ := iss.Issue("PY-2", 508)
	otherParts := strings.Split(other, ".")
	swapped := parts[0] + "." + otherParts[1] + "." + parts[2]
	if err := iss.Verify(swapped, "PY-2", 508); !errors.Is(err, ErrPollTokenInvalid) {
		t.Fatalf("载荷与签名不匹配应判无效，实际 %v", err)
	}
	// 改版本前缀
	if err := iss.Verify("v0."+parts[1]+"."+parts[2], "PY-1", 508); !errors.Is(err, ErrPollTokenInvalid) {
		t.Fatalf("版本不符应判无效，实际 %v", err)
	}
	// 段数不对
	if err := iss.Verify("v1.abc", "PY-1", 508); !errors.Is(err, ErrPollTokenInvalid) {
		t.Fatalf("段数不符应判无效，实际 %v", err)
	}
}

// TestPollTokenRejectsCrossPaymentAndUser **关键**：拿 A 单票据查 B 单、
// 或换个用户查，都必须拒绝（防越权轮询）。
func TestPollTokenRejectsCrossPaymentAndUser(t *testing.T) {
	iss := newTokenIssuer(t)
	token, _, _ := iss.Issue("PY-1", 508)

	if err := iss.Verify(token, "PY-2", 508); !errors.Is(err, ErrPollTokenInvalid) {
		t.Fatalf("跨支付单应拒绝，实际 %v", err)
	}
	if err := iss.Verify(token, "PY-1", 509); !errors.Is(err, ErrPollTokenInvalid) {
		t.Fatalf("跨用户应拒绝，实际 %v", err)
	}
}

// TestPollTokenRejectsExpired 过期票据必须拒绝。
func TestPollTokenRejectsExpired(t *testing.T) {
	iss := newTokenIssuer(t)
	token, _, _ := iss.Issue("PY-1", 508)

	// 把时钟拨到 TTL 之后。
	base := iss.now()
	iss.now = func() time.Time { return base.Add(PollTokenTTL + time.Second) }
	if err := iss.Verify(token, "PY-1", 508); !errors.Is(err, ErrPollTokenInvalid) {
		t.Fatalf("过期票据应拒绝，实际 %v", err)
	}
}

// TestPollTokenRejectsEmptySecret 空密钥不得构造（否则谁都能伪造）。
func TestPollTokenRejectsEmptySecret(t *testing.T) {
	if _, err := NewPollTokenIssuer(nil); err == nil {
		t.Fatal("空密钥必须拒绝")
	}
	if _, err := NewPollTokenIssuer([]byte{}); err == nil {
		t.Fatal("空密钥必须拒绝")
	}
}

// TestPollTokenIssueValidatesInputs 缺单号/用户时拒绝签发。
func TestPollTokenIssueValidatesInputs(t *testing.T) {
	iss := newTokenIssuer(t)
	if _, _, err := iss.Issue("", 508); err == nil {
		t.Fatal("缺支付单号必须拒绝")
	}
	if _, _, err := iss.Issue("PY-1", 0); err == nil {
		t.Fatal("缺用户 ID 必须拒绝")
	}
}

// TestPollTokenRejectsNULInPaymentNo 单号含 NUL 会破坏载荷分段，必须拒绝签发。
func TestPollTokenRejectsNULInPaymentNo(t *testing.T) {
	iss := newTokenIssuer(t)
	if _, _, err := iss.Issue("PY\x00EVIL", 508); err == nil {
		t.Fatal("含 NUL 的支付单号必须拒绝签发")
	}
}
