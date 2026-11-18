package httpx

import (
	"net"
	"net/http"
	"strings"
)

// RealIP 中间件：在「对端是可信代理」时，用转发头里的客户端地址改写 RemoteAddr。
//
// # 为什么必须带可信代理名单
//
// 部署架构是 nginx(443) → 127.0.0.1:8080。此时 Go 看到的 `RemoteAddr`
// 恒为 127.0.0.1，登录审计里的 IP 全是回环地址，取证与风控失效。
// 但 `X-Forwarded-For` / `X-Real-IP` 都是客户端可填的请求头：
// 无条件采信等于把审计字段交给攻击者，他填什么 IP 就记什么。
//
// 因此这里做两道闸：
//
//  1. **对端必须是名单内的代理**——直连客户端（对端不在名单）一律忽略转发头，
//     它自己填的 X-Real-IP 不会被采信；
//  2. **取值方向固定**——`X-Real-IP` 是 nginx 用 `$remote_addr` 覆盖写的单值，
//     直接取；`X-Forwarded-For` 是从左到右追加的列表，**从右往左**找第一个
//     不在可信网段里的地址（右侧最近一跳是代理追加的，左侧是客户端可伪造的）。
//
// 名单为空时本中间件是纯 no-op：不存在「默认信任」。
func RealIP(trusted []*net.IPNet, header string) func(http.Handler) http.Handler {
	header = strings.TrimSpace(header)
	if header == "" {
		header = "X-Real-IP"
	}
	return func(next http.Handler) http.Handler {
		if len(trusted) == 0 {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if peer, ok := peerIP(r.RemoteAddr); ok && ipInAny(peer, trusted) {
				if client, ok := clientFromHeader(r.Header.Get(header), trusted); ok {
					if _, port, err := net.SplitHostPort(r.RemoteAddr); err == nil {
						r.RemoteAddr = net.JoinHostPort(client.String(), port)
					} else {
						r.RemoteAddr = client.String()
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// peerIP 从 host:port 取出对端 IP（无端口时按裸 IP 解析）。
func peerIP(remoteAddr string) (net.IP, bool) {
	host, _, err := net.SplitHostPort(strings.TrimSpace(remoteAddr))
	if err != nil {
		host = strings.TrimSpace(remoteAddr)
	}
	ip := net.ParseIP(host)
	return ip, ip != nil
}

// clientFromHeader 从转发头取值。兼容两种头：
//   - X-Real-IP 等单值头：直接解析该 IP；
//   - X-Forwarded-For 列表：从右往左找第一个非可信地址。
//
// 解析失败的条目直接跳过；整条都不合法则返回 false（保持 RemoteAddr 不变）。
func clientFromHeader(raw string, trusted []*net.IPNet) (net.IP, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	parts := strings.Split(raw, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		v := strings.TrimSpace(parts[i])
		// 有的代理写 "ip:port"
		if host, _, err := net.SplitHostPort(v); err == nil {
			v = host
		}
		ip := net.ParseIP(v)
		if ip == nil {
			continue
		}
		if ipInAny(ip, trusted) {
			continue
		}
		return ip, true
	}
	return nil, false
}

// ipInAny 报告 ip 是否落在任一网段内。
func ipInAny(ip net.IP, networks []*net.IPNet) bool {
	for _, n := range networks {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
