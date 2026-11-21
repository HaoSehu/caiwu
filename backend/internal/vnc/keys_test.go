package vnc

// keys_test.go —— 键形状与 relay 地址校验。
//
// # 为什么键形状要单独钉
//
// 键里出现凭据原文，等于把「知道即能用」的票券复制进 Redis 键列表、
// 慢查询日志与备份。本文件的断言是「**任何**凭据都不出现在键里」的
// 可执行版本：改摘要算法或换键前缀时，这两条会立刻失败。

import (
	"strings"
	"testing"
	"time"
)

// TestKeysNeverContainCredential 键里只有摘要，没有原文。
func TestKeysNeverContainCredential(t *testing.T) {
	const secret = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for name, key := range map[string]string{
		"ticket":    TicketKey(secret),
		"session":   SessionKey(secret),
		"tombstone": TombstoneKey(secret),
	} {
		if strings.Contains(key, secret) {
			t.Fatalf("%s 键包含凭据原文：%s", name, key)
		}
		if !strings.HasPrefix(key, keyPrefix) {
			t.Fatalf("%s 键缺少公共前缀 %q：%s", name, keyPrefix, key)
		}
		// 摘要固定 64 位十六进制：截断摘要会让不同凭据落到同一个键。
		suffix := key[strings.LastIndex(key, ":")+1:]
		if len(suffix) != 64 {
			t.Fatalf("%s 键的摘要长度 = %d，应为 64", name, len(suffix))
		}
	}
}

// TestKeysAreDeterministicAndDistinct 同输入稳定、异输入不同、三类键互不相同。
func TestKeysAreDeterministicAndDistinct(t *testing.T) {
	a, b := "aaaa", "bbbb"
	if TicketKey(a) != TicketKey(a) {
		t.Fatal("同输入必须得到同一键")
	}
	if TicketKey(a) == TicketKey(b) {
		t.Fatal("不同输入必须得到不同键")
	}
	if TicketKey(a) == SessionKey(a) {
		t.Fatal("票券键与会话键必须使用不同前缀")
	}
	if TicketKey(a) == TombstoneKey(a) {
		t.Fatal("票券键与墓碑键必须使用不同前缀")
	}
}

// TestTombstoneOutlivesTicket 墓碑必须比票券活得久。
//
// 这条不等式被破坏时，刚过期的票券会退化成 404（用户看到「链接无效」而不是
// 「请重新获取」），而且没有任何其它测试会失败。
func TestTombstoneOutlivesTicket(t *testing.T) {
	if TombstoneTTL() <= DefaultTicketTTL {
		t.Fatalf("墓碑 TTL(%v) 必须大于票券 TTL(%v)", TombstoneTTL(), DefaultTicketTTL)
	}
	if TombstoneTTL() <= time.Duration(0) {
		t.Fatal("墓碑 TTL 必须为正")
	}
}

// TestValidRelayURL 只接受 ws/wss 且有 host。
func TestValidRelayURL(t *testing.T) {
	ok := []string{
		"ws://relay.example.test",
		"wss://relay.example.test/vnc",
		"wss://relay.example.test:8443/vnc?token=1",
		"  wss://relay.example.test  ",
	}
	for _, raw := range ok {
		if !validRelayURL(raw) {
			t.Fatalf("%q 应合法", raw)
		}
	}
	bad := []string{
		"", "https://relay.example.test", "http://relay.example.test",
		"relay.example.test", "wss://", "ftp://x.test", strings.Repeat("wss://", 500),
	}
	for _, raw := range bad {
		if validRelayURL(raw) {
			t.Fatalf("%q 应被拒绝", raw)
		}
	}
}

// TestTrimRelayURL 结尾斜杠必须去掉（否则前端拼出双斜杠路径，部分网关 404）。
func TestTrimRelayURL(t *testing.T) {
	if got := trimRelayURL("  wss://relay.example.test/vnc/  "); got != "wss://relay.example.test/vnc" {
		t.Fatalf("trimRelayURL = %q", got)
	}
}

// TestNewTokenEntropy 随机凭据：长度正确、互不相同、拒绝非法长度。
func TestNewTokenEntropy(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 64; i++ {
		tok, err := NewToken(32)
		if err != nil {
			t.Fatalf("NewToken: %v", err)
		}
		if len(tok) != 64 {
			t.Fatalf("令牌长度 = %d，应为 64", len(tok))
		}
		if seen[tok] {
			t.Fatalf("重复令牌：%s", tok)
		}
		seen[tok] = true
	}
	if _, err := NewToken(0); err == nil {
		t.Fatal("长度 0 必须被拒绝")
	}
	if _, err := NewToken(-1); err == nil {
		t.Fatal("负长度必须被拒绝")
	}
}
