package identity

// totp_test.go —— RFC 6238 的官方测试向量 + 边界行为。
//
// # 为什么必须用 RFC 向量而不是「自算自比」
//
// 初版实现最容易犯的错是「测试用同一份实现生成期望值」——两边同一个 bug
// 就自证通过（这个坑在 apauth 的 Laravel 密文上实际踩过）。RFC 6238 附录 B
// 给的是**外部权威**向量，能同时钉住 Base32 解码、HMAC、动态截断与计数器编码。

import (
	"strings"
	"testing"
	"time"
)

// rfc6238SecretASCII 是 RFC 6238 附录 B 的种子（ASCII "12345678901234567890"）。
const rfc6238SecretASCII = "12345678901234567890"

// rfc6238SecretBase32 是上面种子的 Base32 编码（20 字节 → 32 字符）。
const rfc6238SecretBase32 = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"

// TestTOTPRFC6238Vectors 用 RFC 6238 附录 B 的 SHA-1 向量校验 6 位码。
//
// RFC 给的是 8 位码，本实现是 6 位：取末 6 位（`value % 10^6`），
// 这正是「位数」参数的作用位置。
func TestTOTPRFC6238Vectors(t *testing.T) {
	vectors := []struct {
		unix int64
		want string
	}{
		{59, "287082"},
		{1111111109, "081804"},
		{1111111111, "050471"},
		{1234567890, "005924"},
		{2000000000, "279037"},
		{20000000000, "353130"},
	}
	for _, v := range vectors {
		got, err := TOTPCode(rfc6238SecretBase32, time.Unix(v.unix, 0))
		if err != nil {
			t.Fatalf("TOTPCode(%d): %v", v.unix, err)
		}
		if got != v.want {
			t.Errorf("T=%d 期望 %s，得到 %s", v.unix, v.want, got)
		}
	}
}

// TestTOTPVerifyWindow 校验前后各一个时间片的容忍窗口。
func TestTOTPVerifyWindow(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	code, err := TOTPCode(rfc6238SecretBase32, now)
	if err != nil {
		t.Fatalf("TOTPCode: %v", err)
	}
	for _, delta := range []time.Duration{0, -30 * time.Second, 30 * time.Second} {
		ok, verr := TOTPVerify(rfc6238SecretBase32, code, now.Add(delta))
		if verr != nil {
			t.Fatalf("偏移 %v 时校验报错：%v", delta, verr)
		}
		if !ok {
			t.Errorf("偏移 %v 的码应被接受（窗口 ±1）", delta)
		}
	}
	// 两个步长以外必须拒绝：否则窗口就不再是 ±1。
	for _, delta := range []time.Duration{-60 * time.Second, 60 * time.Second} {
		ok, verr := TOTPVerify(rfc6238SecretBase32, code, now.Add(delta))
		if verr != nil {
			t.Fatalf("偏移 %v 时校验报错：%v", delta, verr)
		}
		if ok {
			t.Errorf("偏移 %v 的码不应被接受（窗口只有 ±1）", delta)
		}
	}
}

// TestTOTPVerifyRejectsMalformedInput 非 6 位数字一律直接失败（不解码密钥）。
func TestTOTPVerifyRejectsMalformedInput(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for _, code := range []string{"", "12345", "1234567", "abcdef", "12345a", " 12345 ", "１２３４５６"} {
		ok, err := TOTPVerify(rfc6238SecretBase32, code, now)
		if err != nil {
			t.Fatalf("%q 不应返回错误（只是不匹配）：%v", code, err)
		}
		if ok {
			t.Errorf("%q 不应通过校验", code)
		}
	}
}

// TestGenerateTOTPSecret 生成的密钥必须是 32 字符、可解码、且每次不同。
func TestGenerateTOTPSecret(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 16; i++ {
		s, err := GenerateTOTPSecret()
		if err != nil {
			t.Fatalf("GenerateTOTPSecret: %v", err)
		}
		if len(s) != 32 {
			t.Fatalf("密钥应为 32 字符，得到 %d（%q）", len(s), s)
		}
		key, derr := decodeTOTPSecret(s)
		if derr != nil {
			t.Fatalf("生成的密钥必须可解码：%v", derr)
		}
		if len(key) != totpSecretBytes {
			t.Fatalf("解码后应 %d 字节，得到 %d", totpSecretBytes, len(key))
		}
		if seen[s] {
			t.Fatal("生成了重复密钥（随机源有问题）")
		}
		seen[s] = true
	}
}

// TestTOTPSecretAcceptsGroupedInput 手工录入的带空格/连字符密钥必须能解码。
func TestTOTPSecretAcceptsGroupedInput(t *testing.T) {
	grouped := "GEZD GNBV-GY3T QOJQ GEZD GNBV GY3T QOJQ"
	key, err := decodeTOTPSecret(grouped)
	if err != nil {
		t.Fatalf("分组密钥应可解码：%v", err)
	}
	if len(key) != 20 {
		t.Fatalf("解码后应 20 字节，得到 %d", len(key))
	}
	code, cerr := TOTPCode(grouped, time.Unix(59, 0))
	if cerr != nil {
		t.Fatalf("分组密钥应可生成码：%v", cerr)
	}
	if code != "287082" {
		t.Fatalf("分组密钥与紧凑密钥必须等价，得到 %s", code)
	}
}

// TestTOTPSecretInvalid 空密钥 / 非法字符 / 过短密钥都必须报错（不 panic）。
func TestTOTPSecretInvalid(t *testing.T) {
	for _, secret := range []string{"", "   ", "----", "!!!!"} {
		if _, err := TOTPCode(secret, time.Unix(0, 0)); err == nil {
			t.Errorf("%q 应报错", secret)
		}
		ok, err := TOTPVerify(secret, "123456", time.Unix(0, 0))
		if err == nil && ok {
			t.Errorf("%q 不应通过校验", secret)
		}
	}
}

// TestTOTPProvisioningURI 校验 otpauth URI 的必需参数（认证器只认这几个键）。
func TestTOTPProvisioningURI(t *testing.T) {
	uri := TOTPProvisioningURI("ABC234", "alice@example.com", "Caiwu")
	for _, want := range []string{
		// label 形如 `issuer:account`：冒号是分隔符（不转义），账号里的 `@` 必须转义。
		"otpauth://totp/", "Caiwu:alice%40example.com",
		"secret=ABC234", "issuer=Caiwu", "algorithm=SHA1", "digits=6", "period=30",
	} {
		if !strings.Contains(uri, want) {
			t.Errorf("URI 缺少 %q：%s", want, uri)
		}
	}
}
