package httpx

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

// mustNets 解析 CIDR 列表，测试辅助。
func mustNets(t *testing.T, cidrs ...string) []*net.IPNet {
	t.Helper()
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			t.Fatalf("bad cidr %q: %v", c, err)
		}
		out = append(out, n)
	}
	return out
}

// TestRealIPIgnoresHeaderFromUntrustedPeer 直连客户端伪造 X-Real-IP 不得生效。
//
// 这是「防伪造」的核心：对端不在可信代理名单里时，它填什么都不能改写
// RemoteAddr——否则登录审计里的 IP 就是攻击者填的值。
func TestRealIPIgnoresHeaderFromUntrustedPeer(t *testing.T) {
	trusted := mustNets(t, "127.0.0.1/32")

	var got string
	h := RealIP(trusted, "X-Real-IP")(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = r.RemoteAddr
	}))

	r := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	r.RemoteAddr = "203.0.113.9:51234" // 公网直连，不在名单
	r.Header.Set("X-Real-IP", "1.2.3.4")
	h.ServeHTTP(httptest.NewRecorder(), r)

	if got != "203.0.113.9:51234" {
		t.Fatalf("不可信对端的 X-Real-IP 被采信了：RemoteAddr = %q", got)
	}
}

// TestRealIPTrustsHeaderFromTrustedProxy 代理转发时改写为真实客户端 IP（保留端口）。
func TestRealIPTrustsHeaderFromTrustedProxy(t *testing.T) {
	trusted := mustNets(t, "127.0.0.1/32", "::1/128")

	var got string
	h := RealIP(trusted, "X-Real-IP")(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = r.RemoteAddr
	}))

	r := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	r.RemoteAddr = "127.0.0.1:40000" // nginx
	r.Header.Set("X-Real-IP", "198.51.100.7")
	h.ServeHTTP(httptest.NewRecorder(), r)

	if host, _, err := net.SplitHostPort(got); err != nil || host != "198.51.100.7" {
		t.Fatalf("可信代理的 X-Real-IP 未生效：RemoteAddr = %q", got)
	}
}

// TestRealIPForwardedForSkipsTrustedHops 从右往左取第一个非可信地址。
//
// 客户端可以伪造 XFF 的左侧部分（"1.1.1.1, 198.51.100.7"），
// 只有右侧（代理追加的那一跳）可信。取最右的非代理地址才不会被骗。
func TestRealIPForwardedForSkipsTrustedHops(t *testing.T) {
	trusted := mustNets(t, "127.0.0.1/32")

	var got string
	h := RealIP(trusted, "X-Forwarded-For")(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = r.RemoteAddr
	}))

	r := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	r.RemoteAddr = "127.0.0.1:40000"
	// 客户端伪造了 1.1.1.1；nginx 追加了真实客户端 198.51.100.7
	r.Header.Set("X-Forwarded-For", "1.1.1.1, 198.51.100.7")
	h.ServeHTTP(httptest.NewRecorder(), r)

	if host, _, err := net.SplitHostPort(got); err != nil || host != "198.51.100.7" {
		t.Fatalf("XFF 应取最右的非可信地址，实际 %q", got)
	}
}

// TestRealIPNoTrustedListIsNoop 名单为空时完全不读转发头。
func TestRealIPNoTrustedListIsNoop(t *testing.T) {
	var got string
	h := RealIP(nil, "X-Real-IP")(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = r.RemoteAddr
	}))

	r := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	r.RemoteAddr = "127.0.0.1:40000"
	r.Header.Set("X-Real-IP", "1.2.3.4")
	h.ServeHTTP(httptest.NewRecorder(), r)

	if got != "127.0.0.1:40000" {
		t.Fatalf("未配置可信代理时不得改写 RemoteAddr，实际 %q", got)
	}
}

// TestRealIPIgnoresGarbageHeader 头里全是垃圾时保持原值，不能把 RemoteAddr 写成空。
func TestRealIPIgnoresGarbageHeader(t *testing.T) {
	trusted := mustNets(t, "127.0.0.1/32")

	var got string
	h := RealIP(trusted, "X-Real-IP")(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = r.RemoteAddr
	}))

	r := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	r.RemoteAddr = "127.0.0.1:40000"
	r.Header.Set("X-Real-IP", "not-an-ip")
	h.ServeHTTP(httptest.NewRecorder(), r)

	if got != "127.0.0.1:40000" {
		t.Fatalf("非法转发头应被忽略，实际 %q", got)
	}
}
