package apauth

// Laravel `Crypt` 解密测试。
//
// 重点不是「能解开自己造的密文」（那只证明加解密互逆），而是：
//   - 密文格式的每个字段被篡改都必须被拒绝
//   - MAC 校验在解密之前（padding oracle 前提）
//   - 轮换密钥能解开旧密文
//   - 配置错误在构造期暴露，而不是运行期

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

// encryptForTest 复现 Laravel `Crypt::encryptString`（仅测试用）。
//
// 独立实现而不是复用生产代码：复用会让「加密与解密写了同一个 bug」
// 的密文仍然往返成功，测试就失去意义。
func encryptForTest(t *testing.T, key []byte, plaintext string) string {
	t.Helper()
	iv := make([]byte, aes.BlockSize)
	if _, err := rand.Read(iv); err != nil {
		t.Fatalf("生成 IV 失败: %v", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("构造 AES 失败: %v", err)
	}
	padded := pkcs7PadForTest([]byte(plaintext), aes.BlockSize)
	encrypted := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(encrypted, padded)

	ivB64 := base64.StdEncoding.EncodeToString(iv)
	valueB64 := base64.StdEncoding.EncodeToString(encrypted)

	// Laravel 拼的是**两个 base64 字符串**，不是解码后的字节。
	// 见 laravel_crypt.go 的 computeLaravelMAC —— 这里必须与它一致，
	// 否则测试会「自证通过」而生产上 100% 验签失败。
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(ivB64))
	mac.Write([]byte(valueB64))

	payload := map[string]string{
		"iv":    ivB64,
		"value": valueB64,
		"mac":   hex.EncodeToString(mac.Sum(nil)),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func pkcs7PadForTest(data []byte, blockSize int) []byte {
	pad := blockSize - len(data)%blockSize
	out := make([]byte, len(data)+pad)
	copy(out, data)
	for i := len(data); i < len(out); i++ {
		out[i] = byte(pad)
	}
	return out
}

// testKey 返回一个固定的 32 字节密钥。
func testKey(seed byte) []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = seed + byte(i)
	}
	return k
}

// TestDecryptRoundTrip 正常往返。
func TestDecryptRoundTrip(t *testing.T) {
	key := testKey(1)
	d, err := NewCryptDecrypter("base64:"+base64.StdEncoding.EncodeToString(key), nil)
	if err != nil {
		t.Fatalf("构造解密器失败: %v", err)
	}

	for _, plain := range []string{"", "sk_live_abc123", strings.Repeat("x", 1000), "中文密钥🔑"} {
		ct := encryptForTest(t, key, plain)
		got, err := d.Decrypt(ct)
		if err != nil {
			t.Fatalf("解密 %q 失败: %v", plain, err)
		}
		if got != plain {
			t.Fatalf("明文不匹配: 期望 %q 实际 %q", plain, got)
		}
	}
}

// TestDecryptWithoutBase64Prefix 不带 `base64:` 前缀也能用。
func TestDecryptWithoutBase64Prefix(t *testing.T) {
	key := testKey(2)
	d, err := NewCryptDecrypter(base64.StdEncoding.EncodeToString(key), nil)
	if err != nil {
		t.Fatalf("无前缀也应接受: %v", err)
	}
	got, err := d.Decrypt(encryptForTest(t, key, "hello"))
	if err != nil || got != "hello" {
		t.Fatalf("解密失败: got=%q err=%v", got, err)
	}
}

// TestDecryptWithPreviousKey 轮换后旧密钥仍能解开旧密文。
//
// 这是轮换期间不中断服务的必要条件：库里新旧密文并存。
func TestDecryptWithPreviousKey(t *testing.T) {
	oldKey := testKey(10)
	newKey := testKey(20)

	d, err := NewCryptDecrypter(
		"base64:"+base64.StdEncoding.EncodeToString(newKey),
		[]string{"base64:" + base64.StdEncoding.EncodeToString(oldKey)},
	)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}

	// 旧密文（旧密钥加密）必须能解开
	got, err := d.Decrypt(encryptForTest(t, oldKey, "legacy-secret"))
	if err != nil {
		t.Fatalf("旧密钥应能解开旧密文: %v", err)
	}
	if got != "legacy-secret" {
		t.Fatalf("明文不匹配: %q", got)
	}

	// 新密文也能解开
	got, err = d.Decrypt(encryptForTest(t, newKey, "new-secret"))
	if err != nil || got != "new-secret" {
		t.Fatalf("新密钥应能解开新密文: got=%q err=%v", got, err)
	}
}

// TestDecryptRejectsTamperedMAC 篡改 MAC 必须拒绝。
func TestDecryptRejectsTamperedMAC(t *testing.T) {
	key := testKey(3)
	d := mustDecrypter(t, key)
	ct := encryptForTest(t, key, "secret")

	raw, _ := base64.StdEncoding.DecodeString(ct)
	var payload map[string]string
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	// 把 MAC 的第一个字符改掉
	mac := payload["mac"]
	replacement := "0"
	if mac[0] == '0' {
		replacement = "1"
	}
	payload["mac"] = replacement + mac[1:]
	tampered := reencode(t, payload)

	if _, err := d.Decrypt(tampered); err == nil {
		t.Fatal("篡改 MAC 后必须失败")
	}
}

// TestDecryptRejectsTamperedValue 篡改密文必须被 MAC 拒绝。
//
// 这条证明「MAC 在解密之前」：如果先解密再校验，padding 错误会先暴露。
func TestDecryptRejectsTamperedValue(t *testing.T) {
	key := testKey(4)
	d := mustDecrypter(t, key)
	payload := decodePayload(t, encryptForTest(t, key, "secret"))

	enc, _ := base64.StdEncoding.DecodeString(payload["value"])
	enc[len(enc)-1] ^= 0xFF // 翻转最后一字节（改变 padding）
	payload["value"] = base64.StdEncoding.EncodeToString(enc)

	if _, err := d.Decrypt(reencode(t, payload)); err == nil {
		t.Fatal("篡改密文后必须失败")
	}
}

// TestDecryptRejectsShortIV IV 长度不对必须拒绝。
func TestDecryptRejectsShortIV(t *testing.T) {
	key := testKey(5)
	d := mustDecrypter(t, key)
	payload := decodePayload(t, encryptForTest(t, key, "secret"))
	payload["iv"] = base64.StdEncoding.EncodeToString([]byte("short"))

	if _, err := d.Decrypt(reencode(t, payload)); err == nil {
		t.Fatal("IV 长度不为 16 必须失败")
	}
}

// TestDecryptRejectsNonBase64 非 base64 密文必须拒绝。
func TestDecryptRejectsNonBase64(t *testing.T) {
	d := mustDecrypter(t, testKey(6))
	for _, bad := range []string{"not-base64!!!", "", "   "} {
		if _, err := d.Decrypt(bad); err == nil {
			t.Fatalf("非 base64 密文 %q 必须失败", bad)
		}
	}
}

// TestDecryptRejectsNonJSON 非 JSON 信封必须拒绝。
func TestDecryptRejectsNonJSON(t *testing.T) {
	d := mustDecrypter(t, testKey(7))
	notJSON := base64.StdEncoding.EncodeToString([]byte("plain text, not json"))
	if _, err := d.Decrypt(notJSON); err == nil {
		t.Fatal("非 JSON 信封必须失败")
	}
}

// TestNewCryptDecrypterRejectsBadKey 配置错误在构造期暴露。
//
// 不做「运行期才发现解不开」：那会把整个开放 API 表现为「所有签名都失败」，
// 排查方向完全跑偏。
func TestNewCryptDecrypterRejectsBadKey(t *testing.T) {
	cases := []struct {
		name string
		app  string
		prev []string
	}{
		{"空 APP_KEY", "", nil},
		{"非 base64", "not-base64!!!", nil},
		{"解码后不是 32 字节", "base64:" + base64.StdEncoding.EncodeToString(make([]byte, 16)), nil},
		{"旧密钥格式非法", validKeyString(t), []string{"broken"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := NewCryptDecrypter(c.app, c.prev); err == nil {
				t.Fatal("非法配置必须构造失败")
			}
		})
	}
}

// TestDecryptNilDecrypter nil 解密器不得 panic。
func TestDecryptNilDecrypter(t *testing.T) {
	var d *CryptDecrypter
	if _, err := d.Decrypt("anything"); err == nil {
		t.Fatal("nil 解密器必须返回错误而不是 panic")
	}
}

// TestPKCS7UnpadRejectsBadPadding 填充字节不一致必须拒绝。
//
// 只校验最后一个字节的实现会放过「最后一个字节碰巧等于长度」的损坏数据。
func TestPKCS7UnpadRejectsBadPadding(t *testing.T) {
	// 最后一个字节说填充 4 字节，但前 3 个不是 4
	data := []byte{1, 2, 3, 4, 5, 6, 6, 4}
	if _, err := pkcs7Unpad(data, 8); err == nil {
		t.Fatal("填充字节不一致必须失败")
	}
	// 填充长度 > 块大小
	if _, err := pkcs7Unpad([]byte{1, 2, 3, 4, 5, 6, 7, 200}, 8); err == nil {
		t.Fatal("填充长度超过块大小必须失败")
	}
	// 填充长度为 0
	if _, err := pkcs7Unpad([]byte{1, 2, 3, 4, 5, 6, 7, 0}, 8); err == nil {
		t.Fatal("填充长度为 0 必须失败")
	}
}

// ── 测试辅助 ──────────────────────────────────────────────────────

func mustDecrypter(t *testing.T, key []byte) *CryptDecrypter {
	t.Helper()
	d, err := NewCryptDecrypter("base64:"+base64.StdEncoding.EncodeToString(key), nil)
	if err != nil {
		t.Fatalf("构造解密器失败: %v", err)
	}
	return d
}

func validKeyString(t *testing.T) string {
	t.Helper()
	return "base64:" + base64.StdEncoding.EncodeToString(testKey(9))
}

func decodePayload(t *testing.T, ciphertext string) map[string]string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(ciphertext)
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	var payload map[string]string
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	return payload
}

func reencode(t *testing.T, payload map[string]string) string {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// ── 互操作性验证（金标准）──────────────────────────────────────────
//
// # 为什么不能用「往返测试」证明正确
//
// 用 Go 生成的密文验 Go 的解密，两边同一个 bug 也会通过。
// 初版正是这样：`encryptForTest` 与 `Decrypt` 都按「原始字节拼 MAC」写，
// 测试全绿，而生产上会 **100% 验签失败**——Laravel 实际拼的是
// **两个 base64 字符串**（`Encrypter.php:117-122`）。
//
// # 这些向量来自 Laravel 本体的真实 Encrypter
//
// 生成脚本（在 `old_backend` 下执行，用的是它 vendor 里的框架代码）：
//
//	require 'vendor/autoload.php';
//	$enc = new Illuminate\Encryption\Encrypter(base64_decode("<APP_KEY>"), 'AES-256-CBC');
//	echo $enc->encryptString($plaintext);
//
// 能解开它们，才说明 Go 实现与 Laravel 真正二进制兼容。
// **不要**用自己写的「Laravel 算法复现」生成向量——那是第二次自证。
func TestDecryptLaravelGeneratedVectors(t *testing.T) {
	// 测试专用固定密钥（不是任何环境的真实 APP_KEY）。
	const appKey = "base64:Y2Fpd3UtdGVzdC1rZXktY2Fpd3UtdGVzdC1rZXktYWI="
	d, err := NewCryptDecrypter(appKey, nil)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	cases := []struct{ want, ciphertext string }{
		{"", "eyJpdiI6ImYxS0dQRFNDbEhYNjdSaDF3SEdORVE9PSIsInZhbHVlIjoieTBHOTNxZ0NhOGhkV24vcHNFdVl6dz09IiwibWFjIjoiNTJhZTQ4MzU0NzYyMmViNDkwMDk0ZGQzMGE2ZWJkMGY0OWM0N2FlYzY1YjIzNDBiNjQ0YzI5YmIxNWYwMjczMyIsInRhZyI6IiJ9"},
		{"sk_live_test_123", "eyJpdiI6InJaN3RCVVEwOVE2YkhzNTVpRmlhVmc9PSIsInZhbHVlIjoiciszVFl2VWMycERYWEdxZ1EvSWlTOTdpUzBGbFEyU2JDa2swa3pvU3JPND0iLCJtYWMiOiI2MTJmN2FiN2U5NzNjMTRkMzFmZTA4YzFkNjBkODNiMGJkYTUxNWJkMjU2Njc4YWY3YjZmNGUyNzEwNjc3Y2IwIiwidGFnIjoiIn0="},
		{"中文密钥test", "eyJpdiI6ImoyUTQzMEkzMG1kbDl3L3IwM1FUemc9PSIsInZhbHVlIjoiY096NzZMLzQrbm41TFNvdnlvclZHZWV4RWhWVElIcWNib2JRK25KcUVuMD0iLCJtYWMiOiJkNzUzNTM0NDEyMWZmNzUxMGIyMmVkMDY4OWE5MGUwZWI1MDAyNDRmOGU2NTNkOTFlY2E5OWNjMTYwMjU4YWI3IiwidGFnIjoiIn0="},
	}
	for _, c := range cases {
		got, err := d.Decrypt(c.ciphertext)
		if err != nil {
			t.Fatalf("解密 %q 失败: %v", truncate(c.want), err)
		}
		if got != c.want {
			t.Fatalf("明文不符: 期望 %q 实际 %q", truncate(c.want), truncate(got))
		}
	}
}

// truncate 截断过长明文，让失败信息可读。
func truncate(s string) string {
	if len(s) <= 40 {
		return s
	}
	return s[:40] + "..."
}
