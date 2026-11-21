// totp.go —— RFC 4226 / RFC 6238 的一次性动态口令（TOTP）。
//
// # 为什么自带实现而不是引第三方包
//
// 算法只有三步：Base32 解码 → HMAC-SHA1 → 动态截断。引一个包反而增加供应链
// 面，而且本仓库当下的依赖策略是「标准库优先」（见 go.mod 的注释与 CI 门禁）。
// 参数与主流认证器一致：SHA-1、30 秒步长、6 位数字、Base32 密钥（RFC 4648，
// 无填充字符）、160 bit（20 字节）密钥。
//
// # 与旧实现的等价性
//
// 逐行对齐 `old_backend/app/Support/Security/TotpService.php`：
//   - `generateSecret` 生成 20 随机字节后 Base32 编码（32 个字符）；
//   - `code` 用 `pack('N*', 0, counter)` 的等价形式：8 字节大端计数器；
//   - 动态截断取 HMAC 末字节低 4 位作偏移，读 4 字节并抹掉符号位；
//   - `verify` 容忍前后各一个时间片（±30 秒），比较用常量时间。
//
// 等价性很重要：管理员在旧系统绑定的认证器，迁移到新系统后必须还能算出同一个
// 码；参数差一位就会表现为「所有人绑定后立刻登录失败」。
//
// # 常量时间比较
//
// `Verify` 的候选码比较使用 `subtle.ConstantTimeCompare`，避免按字节短路泄露
// 「前几位对了」。虽然 TOTP 的窗口只有 3 个候选值、时序攻击的实际收益很小，
// 但这是零成本的防御，没有理由不做。
package identity

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // G505：TOTP 的 RFC 6238 默认算法就是 HMAC-SHA1，认证器生态只认它
	"crypto/subtle"
	"encoding/base32"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// TOTP 的固定参数（与旧实现逐字一致，改动会让已绑定的认证器全部失效）。
const (
	// totpPeriodSeconds 是时间步长。
	totpPeriodSeconds = 30
	// totpDigits 是动态码位数。
	totpDigits = 6
	// totpSecretBytes 是密钥字节数（160 bit，RFC 4226 推荐）。
	totpSecretBytes = 20
	// totpWindow 是校验容忍的时间片数（前后各 1 片）。
	totpWindow = 1
	// totpCodeLen 是动态码的字符串长度。
	totpCodeLen = 6
	// totpMaxCodeLen 是「动态码或恢复码」共用字段的长度上限。
	//
	// 恢复码是 10 位；动态码 6 位。上限 32 与旧库的请求校验一致，
	// 用来在解析前拦住超长输入（避免把 8KB 字符串丢给 Base32 解码）。
	totpMaxCodeLen = 32
)

// totpBase32 是无填充的 RFC 4648 Base32（认证器通用形态）。
var totpBase32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// TOTPError 是 TOTP 参数/密钥错误（内部诊断，不含明文）。
type TOTPError struct{ Reason string }

func (e *TOTPError) Error() string { return "identity: TOTP 失败: " + e.Reason }

func totpErr(reason string) error { return &TOTPError{Reason: reason} }

// GenerateTOTPSecret 生成一个新的 Base32 密钥（32 字符，可直接手工录入）。
func GenerateTOTPSecret() (string, error) {
	raw := make([]byte, totpSecretBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("identity: 生成 TOTP 密钥失败: %w", err)
	}
	return totpBase32.EncodeToString(raw), nil
}

// TOTPCode 计算指定时刻的动态码。
//
// 空密钥 / 非法 Base32 返回错误而不是 panic：密钥来自数据库密文，损坏的行
// 必须表现为「这一步校验失败」，不能把整个登录接口打成 500。
func TOTPCode(secret string, at time.Time) (string, error) {
	key, err := decodeTOTPSecret(secret)
	if err != nil {
		return "", err
	}
	return totpCodeWithKey(key, at.Unix()), nil
}

// TOTPVerify 校验动态码，容忍前后各 totpWindow 个时间片。
//
// 长度先于解码检查：`code` 是用户输入，任意长度都可能出现；只接受 6 位数字。
// 动态码不匹配返回 (false, nil)——这是**正常的业务失败**，不是错误；
// 只有密钥本身不可用时才返回 error，调用方据此区分「输错」与「数据损坏」。
func TOTPVerify(secret, code string, at time.Time) (bool, error) {
	candidate := strings.TrimSpace(code)
	if len(candidate) != totpCodeLen {
		return false, nil
	}
	for i := 0; i < len(candidate); i++ {
		if candidate[i] < '0' || candidate[i] > '9' {
			return false, nil
		}
	}
	key, err := decodeTOTPSecret(secret)
	if err != nil {
		return false, err
	}
	now := at.Unix()
	for offset := -totpWindow; offset <= totpWindow; offset++ {
		want := totpCodeWithKey(key, now+int64(offset*totpPeriodSeconds))
		if subtle.ConstantTimeCompare([]byte(want), []byte(candidate)) == 1 {
			return true, nil
		}
	}
	return false, nil
}

// TOTPProvisioningURI 生成认证器可识别的 `otpauth://` 链接。
//
// 后端不渲染二维码图片（那需要引入图像编码器）；契约里的 `qr_code_url`
// 就是这条 URI——前端/认证器把 URI 本身编码成二维码即可。
func TOTPProvisioningURI(secret, account, issuer string) string {
	// label 的两段必须按 RFC 3986 严格转义（`:` 与 `@` 也要编码）：
	// 认证器按 `issuer:account` 拆 label，未转义的 `@` 会让含邮箱的账号
	// 在某些实现里被截断。`url.PathEscape` 保留 `:` 与 `@`（它们是 pchar），
	// 因此这里用 QueryEscape + 空格回填，得到与 PHP `rawurlencode` 一致的结果。
	label := rawURLEncode(issuer) + ":" + rawURLEncode(account)
	q := url.Values{}
	q.Set("secret", secret)
	q.Set("issuer", issuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", fmt.Sprintf("%d", totpDigits))
	q.Set("period", fmt.Sprintf("%d", totpPeriodSeconds))
	return "otpauth://totp/" + label + "?" + q.Encode()
}

// rawURLEncode 等价于 PHP 的 `rawurlencode`（RFC 3986 未保留字符之外全部转义）。
//
// 不能用 `url.QueryEscape`：它把空格编成 `+`，且**保留 `:` 与 `@`**（这两者
// 是 query 的合法字符）。label 里未转义的 `:` 会让认证器在错误的位置拆分
// `issuer:account`，含邮箱的账号会因此显示成 issuer 的一部分。
func rawURLEncode(s string) string {
	const upperhex = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s) * 3)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(upperhex[c>>4])
		b.WriteByte(upperhex[c&0x0F])
	}
	return b.String()
}

// totpCodeWithKey 用已解码的密钥计算某一 Unix 秒的动态码。
func totpCodeWithKey(key []byte, unix int64) string {
	counter := unix / totpPeriodSeconds
	if unix < 0 && unix%totpPeriodSeconds != 0 {
		// Go 的整数除法向零截断；RFC 4226 的计数器是 floor(t/30)。
		// 负时间戳在业务上不可达（会先被「挑战已过期」拦住），但写对更省心。
		counter--
	}

	var msg [8]byte
	putUint64BE(msg[:], uint64(counter))

	mac := hmac.New(sha1.New, key)
	mac.Write(msg[:])
	sum := mac.Sum(nil)

	offset := sum[len(sum)-1] & 0x0F
	value := (uint32(sum[offset]&0x7F) << 24) |
		(uint32(sum[offset+1]) << 16) |
		(uint32(sum[offset+2]) << 8) |
		uint32(sum[offset+3])

	mod := uint32(1)
	for i := 0; i < totpDigits; i++ {
		mod *= 10
	}
	return fmt.Sprintf("%0*d", totpDigits, value%mod)
}

// putUint64BE 写 8 字节大端（等价于 PHP 的 `pack('N*', 0, counter)`）。
func putUint64BE(dst []byte, v uint64) {
	for i := 7; i >= 0; i-- {
		dst[i] = byte(v)
		v >>= 8
	}
}

// decodeTOTPSecret 解码 Base32 密钥（忽略空格、连字符与大小写）。
//
// 与旧实现一致：只保留 [A-Za-z2-7]，其余字符剔除后解码。剔除而不是报错，
// 是因为管理员手工录入时常带空格或分组连字符（`ABCD EFGH IJKL`）。
func decodeTOTPSecret(secret string) ([]byte, error) {
	normalized := strings.ToUpper(strings.TrimSpace(secret))
	var b strings.Builder
	b.Grow(len(normalized))
	for i := 0; i < len(normalized); i++ {
		c := normalized[i]
		if (c >= 'A' && c <= 'Z') || (c >= '2' && c <= '7') {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return nil, totpErr("密钥为空或不含合法 Base32 字符")
	}
	key, err := totpBase32.DecodeString(b.String())
	if err != nil {
		return nil, totpErr("密钥不是合法 Base32")
	}
	if len(key) == 0 {
		return nil, totpErr("密钥解码后为空")
	}
	return key, nil
}
