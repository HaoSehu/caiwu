package adapter

// 收件人号码的 HMAC 哈希器（`sms.PhoneHasher`）。
//
// # 为什么用 HMAC 而不是裸哈希
//
// 中国大陆手机号的取值空间只有约 1e11（1[3-9] 开头的 11 位）。裸 SHA-256
// 在这个空间上可被离线穷举还原（一张显卡几小时），而 `recipient_hash` 的
// 用途（跨批次关联同一号码、黑名单命中）要求它**不可反推**。
//
// 用服务端密钥做 HMAC 后，穷举需要同一把密钥；密钥泄露才失效——那已经是
// 更大的事故。
//
// # 密钥来源
//
// 复用 `APP_KEY`（与 Laravel 加密同源）：它已经是本部署的核心密钥，
// 引入第二把只会增加「配了这把忘了那把」的风险，而本哈希不与旧系统对账，
// 不存在兼容性约束。

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// phoneHashContext 是 HMAC 的用途前缀。
//
// 加前缀让同一个密钥在不同用途下产出不同哈希：若将来也用 APP_KEY 做别的
// HMAC，两处的输出不会互相泄漏（知道一处的哈希推不出另一处的）。
const phoneHashContext = "caiwu:sms:phone:v1:"

// PhoneHMACHasher 实现 `sms.PhoneHasher`。
type PhoneHMACHasher struct {
	key []byte
}

// NewPhoneHMACHasher 构造。
//
// 密钥为空直接拒绝：空密钥等于无密钥，任何人都能算哈希。
func NewPhoneHMACHasher(secret string) (*PhoneHMACHasher, error) {
	s := strings.TrimSpace(secret)
	if s == "" {
		return nil, fmt.Errorf("adapter: 号码哈希密钥不能为空")
	}
	// 与 APP_KEY 的最小长度要求一致：过短的密钥可被暴力破解。
	const minKeyLen = 16
	if len(s) < minKeyLen {
		return nil, fmt.Errorf("adapter: 号码哈希密钥至少 %d 字节（当前 %d）", minKeyLen, len(s))
	}
	return &PhoneHMACHasher{key: []byte(s)}, nil
}

// Hash 返回号码的 HMAC-SHA256（十六进制，64 字符，与列宽 CHAR(64) 一致）。
//
// 空号码返回空串（调用方已校验格式，这里只防御性地处理）。
func (h *PhoneHMACHasher) Hash(phone string) string {
	if h == nil || len(h.key) == 0 {
		return ""
	}
	phone = strings.TrimSpace(phone)
	if phone == "" {
		return ""
	}
	mac := hmac.New(sha256.New, h.key)
	mac.Write([]byte(phoneHashContext))
	mac.Write([]byte(phone))
	return hex.EncodeToString(mac.Sum(nil))
}
