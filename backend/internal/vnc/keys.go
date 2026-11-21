// keys.go —— 存储键的构造（摘要而非原文）与 relay 地址校验。
//
// # 为什么键里只放摘要
//
// 票券与会话令牌都是「知道即能用」的凭据。Redis 的键列表会出现在
// `SCAN`、慢查询日志、备份文件、监控采样与只读账号的输出里；把原文放进键，
// 等于给这些渠道各复制一份凭据。放 SHA-256 摘要后，拿到键也拿不到凭据，
// 而兑换侧只需要「同一原文算出同一键」这一点。
//
// 这与 `adapter.IdentityMFAStore` 的 `caiwu:auth:*:{sha256}` 键、
// openapi nonce 的既有口径一致。
//
// # 版本段
//
// 键里带 `v1`：摘要算法或载荷形状需要变更时，新版本使用新前缀，
// 旧键按 TTL 自然消失，不需要扫描删除（也不会让新旧键在过渡期互相命中）。
package vnc

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"strings"
	"time"
)

// 键前缀。
const (
	// keyPrefix 是所有 vnc 键的公共前缀，避免与其它域共用 Redis 时冲突。
	keyPrefix = "caiwu:vnc:v1:"
	// ticketKeyPrefix / sessionKeyPrefix / tombstoneKeyPrefix 是三类键。
	ticketKeyPrefix    = keyPrefix + "ticket:"
	sessionKeyPrefix   = keyPrefix + "session:"
	tombstoneKeyPrefix = keyPrefix + "used:"
)

// digest 返回 SHA-256 摘要的小写十六进制。
//
// 不截断：截断摘要会让不同凭据落到同一个键（业务上表现为「兑换出别人的会话」），
// 节省的那点键长度不值得。
func digest(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// TicketKey 返回票券在存储里的键。
func TicketKey(ticket string) string { return ticketKeyPrefix + digest(ticket) }

// SessionKey 返回会话令牌在存储里的键。
func SessionKey(token string) string { return sessionKeyPrefix + digest(token) }

// TombstoneKey 返回票券墓碑的键（与票券键同源，不同前缀）。
func TombstoneKey(ticket string) string { return tombstoneKeyPrefix + digest(ticket) }

// TombstoneTTL 返回墓碑的保留时长。
//
// 导出给适配器而**不是**让它自己写一个数：墓碑寿命必须严格大于票券寿命，
// 否则刚过期的票券会退化成 404（用户看到「链接无效」而不是「请重新获取」）。
// 两个数字分处两层时这条不等式迟早被破坏，而破坏时没有任何测试会失败——
// 用户只会说「有时候链接提示不一样」。
func TombstoneTTL() time.Duration { return tombstoneTTL }

// validRelayURL 报告 relay 地址是否可用。
//
// 只接受 ws:// 与 wss://：VNC 前端用 WebSocket 建连，http(s) 地址会让浏览器
// 直接拒绝握手，而错误只出现在前端控制台——服务端完全看不到。
// 要求有 host；query 与 fragment 允许（网关可能要求 token 走 query）。
func validRelayURL(raw string) bool {
	v := strings.TrimSpace(raw)
	if v == "" || len(v) > 2048 {
		return false
	}
	u, err := url.Parse(v)
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "ws", "wss":
	default:
		return false
	}
	return u.Host != ""
}

// trimRelayURL 归一化 relay 地址（去空白与结尾斜杠）。
//
// 结尾斜杠不去会让前端拼出 `wss://relay//ws` 这类双斜杠路径，部分网关会 404。
func trimRelayURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}
