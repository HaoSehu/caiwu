// 服务写操作的**身份来源**抽象。
//
// # 为什么需要它
//
// services 域的写端点（电源 / 改密 / 重装 / 安全组 / NAT）原本只服务会员端：
// 身份从 JWT claims 取。开放 API 也要提供同样的能力，但身份来自 HMAC
// （`apauth.OpenIdentity`）。如果把「取 userID」写死在 handler 里，两条
// 链路就得各写一份 handler——那是 5 个文件 × 2 份 = 10 份重复逻辑，
// 而重复的归属校验最容易在其中一份里漏掉。
//
// 因此抽出 `UserResolver`：handler 只认「从请求里拿到 userID」，
// 具体来源由装配层决定。
//
// # 为什么两个实现都不做「回退」
//
// client 实现只认 claims，open 实现只认 HMAC 身份。**绝不交叉回退**
// （例如「claims 没有就试 HMAC」）：那会让一条被误挂到开放分组的路由
// 意外接受 JWT，或反过来——两种令牌的信任级别不同，混用是提权面。
package services

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"caiwu/reconstruction/internal/platform/apauth"
	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// UserResolver 从请求中解析「本次操作归属的会员 ID」。
//
// 返回 false 表示已写出错误响应（handler 直接 return）。
type UserResolver func(w http.ResponseWriter, r *http.Request) (uint64, bool)

// ClaimsUserResolver 是会员端实现（JWT claims）。
//
// 与 `requireClientUserID` 等价，只是包装成可注入的函数值。
func ClaimsUserResolver(claimsFrom func(ctx context.Context) (*authz.Claims, bool)) UserResolver {
	return func(w http.ResponseWriter, r *http.Request) (uint64, bool) {
		return requireClientUserID(w, r, claimsFrom)
	}
}

// OpenUserResolver 是开放 API 实现（HMAC 身份）。
//
// 缺身份是**装配错误**（500）：验签中间件没挂上，不是客户端的问题。
func OpenUserResolver() UserResolver {
	return func(w http.ResponseWriter, r *http.Request) (uint64, bool) {
		ident, ok := apauth.OpenIdentityFrom(r.Context())
		if !ok || ident.UserID == 0 {
			errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "鉴权上下文缺失"))
			return 0, false
		}
		return ident.UserID, true
	}
}

// parsePathID 解析路径里的十进制 ID（0 与非法格式都返回错误）。
func parsePathID(raw string) (uint64, error) {
	v, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil || v == 0 {
		return 0, errs.New(errs.CodePLTNotFound, "资源不存在")
	}
	return v, nil
}
