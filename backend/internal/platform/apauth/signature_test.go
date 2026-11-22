package apauth

// HMAC 鉴权的测试。
//
// 重点不是「正常情况能过」，而是**安全属性**：
// 恒定时间比较、时间窗、规范串不受参数顺序影响、签名大小写。

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"
)

// TestParseAuthorizationValid 合法头解析出四元组。
func TestParseAuthorizationValid(t *testing.T) {
	sig := strings.Repeat("a", 64)
	c, err := ParseAuthorization("CAIWU-HMAC-SHA256 api_id=AKID1, timestamp=1700000000, nonce=abc, signature=" + sig)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if c.APIID != "AKID1" || c.Timestamp != 1700000000 || c.Nonce != "abc" || c.Signature != sig {
		t.Fatalf("字段有误: %+v", c)
	}
}

// TestParseAuthorizationSignatureUppercaseIsNormalized 签名统一小写。
//
// 客户端可能输出大写 hex；统一小写后比对，避免「只是大小写不同」的接入失败。
func TestParseAuthorizationSignatureUppercaseIsNormalized(t *testing.T) {
	sig := strings.Repeat("A", 64)
	c, err := ParseAuthorization("CAIWU-HMAC-SHA256 api_id=K, timestamp=1, nonce=n, signature=" + sig)
	if err != nil {
		t.Fatalf("大写签名应被接受: %v", err)
	}
	if c.Signature != strings.ToLower(sig) {
		t.Fatalf("签名应归一为小写，实际 %q", c.Signature)
	}
}

// TestParseAuthorizationRejectsMalformed 各种格式偏差一律拒绝。
func TestParseAuthorizationRejectsMalformed(t *testing.T) {
	sig := strings.Repeat("a", 64)
	cases := []string{
		"",
		"Basic abc",
		"CAIWU-HMAC-SHA256",
		"CAIWU-HMAC-SHA256 ",
		"caiwu-hmac-sha256 api_id=K, timestamp=1, nonce=n, signature=" + sig,                     // scheme 大小写
		"CAIWU-HMAC-SHA256 api_id=, timestamp=1, nonce=n, signature=" + sig,                      // 空 api_id
		"CAIWU-HMAC-SHA256 api_id=K, timestamp=abc, nonce=n, signature=" + sig,                   // 非数字时间戳
		"CAIWU-HMAC-SHA256 api_id=K, timestamp=-1, nonce=n, signature=" + sig,                    // 负时间戳
		"CAIWU-HMAC-SHA256 api_id=K, timestamp=1, nonce=n, signature=short",                      // 签名太短
		"CAIWU-HMAC-SHA256 api_id=K, timestamp=1, nonce=n, signature=" + strings.Repeat("z", 64), // 非 hex
		"CAIWU-HMAC-SHA256 api_id=K timestamp=1 nonce=n signature=" + sig,                        // 缺逗号
	}
	for _, h := range cases {
		if _, err := ParseAuthorization(h); err == nil {
			t.Fatalf("应拒绝: %q", h)
		}
	}
}

// TestCanonicalQuerySortsAndEncodes 规范串里的 query 按 key 排序、RFC3986 编码。
func TestCanonicalQuerySortsAndEncodes(t *testing.T) {
	// 顺序不同、编码不同，规范化后必须一致。
	a := CanonicalQuery("b=2&a=1")
	b := CanonicalQuery("a=1&b=2")
	if a != b {
		t.Fatalf("顺序不应影响规范串: %q vs %q", a, b)
	}
	if a != "a=1&b=2" {
		t.Fatalf("规范串 = %q，期望 a=1&b=2", a)
	}

	// 空格编码为 %20（不是 +）：+ 在 RFC3986 里是字面加号。
	if got := CanonicalQuery("q=a b"); got != "q=a%20b" {
		t.Fatalf("空格应编码为 %%20，实际 %q", got)
	}
}

// TestCanonicalQuerySameKeySortedByValue 同名参数按值排序。
func TestCanonicalQuerySameKeySortedByValue(t *testing.T) {
	a := CanonicalQuery("k=2&k=1")
	b := CanonicalQuery("k=1&k=2")
	if a != b {
		t.Fatalf("同名参数顺序不应影响: %q vs %q", a, b)
	}
}

// TestCanonicalQueryEmpty 无 query 时返回空串（规范串保留空行）。
func TestCanonicalQueryEmpty(t *testing.T) {
	if got := CanonicalQuery(""); got != "" {
		t.Fatalf("空 query 应为空串，实际 %q", got)
	}
	if got := CanonicalQuery("?"); got != "" {
		t.Fatalf("单个 ? 应为空串，实际 %q", got)
	}
}

// TestCanonicalStringHasSevenSegments 规范串必须恰好 7 段。
//
// 少一段（如漏掉 host）会让不同租户的请求签名碰撞。
func TestCanonicalStringHasSevenSegments(t *testing.T) {
	s := CanonicalString("post", "/api/v1/open/x", "b=2&a=1", "API.Example.com", 1700000000, "n1", "digest")
	parts := strings.Split(s, "\n")
	if len(parts) != 7 {
		t.Fatalf("规范串应有 7 段，实际 %d: %q", len(parts), s)
	}
	if parts[0] != "POST" {
		t.Fatalf("method 应大写，实际 %q", parts[0])
	}
	if parts[1] != "/api/v1/open/x" {
		t.Fatalf("path 应带前导斜杠，实际 %q", parts[1])
	}
	if parts[3] != "api.example.com" {
		t.Fatalf("host 应小写，实际 %q", parts[3])
	}
}

// TestCanonicalStringPathLeadingSlashNormalized 路径有无前导斜杠结果一致。
func TestCanonicalStringPathLeadingSlashNormalized(t *testing.T) {
	a := CanonicalString("GET", "/x", "", "h", 1, "n", "d")
	b := CanonicalString("GET", "x", "", "h", 1, "n", "d")
	if a != b {
		t.Fatalf("前导斜杠不应影响: %q vs %q", a, b)
	}
}

// TestVerifyAcceptsCorrectSignature 正确签名通过。
func TestVerifyAcceptsCorrectSignature(t *testing.T) {
	secret := []byte("s3cr3t")
	canonical := CanonicalString("GET", "/x", "", "h", 1, "n", BodyDigest(nil))
	sig := signForTest(secret, canonical)
	if !Verify(secret, canonical, sig) {
		t.Fatal("正确签名应通过")
	}
}

// TestVerifyRejectsWrongSecret 密钥不同则签名不通过。
func TestVerifyRejectsWrongSecret(t *testing.T) {
	canonical := CanonicalString("GET", "/x", "", "h", 1, "n", BodyDigest(nil))
	sig := signForTest([]byte("right"), canonical)
	if Verify([]byte("wrong"), canonical, sig) {
		t.Fatal("错误密钥不应通过")
	}
}

// TestVerifyRejectsTamperedBody body 被改则签名不通过（防中间人篡改）。
func TestVerifyRejectsTamperedBody(t *testing.T) {
	secret := []byte("s3cr3t")
	orig := CanonicalString("POST", "/x", "", "h", 1, "n", BodyDigest([]byte(`{"a":1}`)))
	sig := signForTest(secret, orig)

	tampered := CanonicalString("POST", "/x", "", "h", 1, "n", BodyDigest([]byte(`{"a":2}`)))
	if Verify(secret, tampered, sig) {
		t.Fatal("body 被篡改后签名不应通过")
	}
}

// TestCheckTimestampWindow 时间窗 ±5 分钟。
func TestCheckTimestampWindow(t *testing.T) {
	now := time.Unix(1700000000, 0)
	cases := []struct {
		ts   int64
		want bool
	}{
		{1700000000, true},  // 当前
		{1700000300, true},  // 未来 5 分钟（边界）
		{1700000301, false}, // 未来 5 分 1 秒
		{1699999700, true},  // 过去 5 分钟（边界）
		{1699999699, false}, // 过去 5 分 1 秒
	}
	for _, c := range cases {
		if got := CheckTimestamp(c.ts, now); got != c.want {
			t.Fatalf("ts=%d 期望 %v 实际 %v", c.ts, c.want, got)
		}
	}
}

// TestBodyDigestEmpty 空 body 的摘要是 sha256("") 的固定值。
func TestBodyDigestEmpty(t *testing.T) {
	const want = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	if got := BodyDigest(nil); got != want {
		t.Fatalf("空 body 摘要 = %q，期望 %q", got, want)
	}
}

// signForTest 用给定密钥计算签名（仅测试用）。
func signForTest(secret []byte, canonical string) string {
	// 复用 Verify 的实现路径会产生循环依赖，这里直接用标准库重算。
	return hmacHex(secret, canonical)
}

// hmacHex 是测试用的独立实现（不复用 Verify，避免「自证」）。
func hmacHex(secret []byte, canonical string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(canonical))
	return hex.EncodeToString(mac.Sum(nil))
}
