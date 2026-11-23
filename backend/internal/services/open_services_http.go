// 服务写端点的**开放 API 挂载**。
//
// # 与 client 挂载的区别
//
//  1. 路径前缀 `/open/services/...`；
//  2. 路径参数名：契约用 `group_id` / `forwarding_id`，handler 内部读
//     `gid` / `rule_id`（历史命名）；
//  3. **身份来源**：HMAC 而非 JWT。
//
// 归属校验、上游调用、证据链写入、错误映射**完全复用** client 端 handler。
//
// # 身份为什么走 context 而不是改字段
//
// 同一组 handler 实例同时服务 client 与 open 两条链路。若在挂载时改写
// `handler.resolver`，client 端会连带切成 HMAC 身份——那是越权面
// （会员端不再认 JWT，或反过来开放端认了 JWT）。
// context 注入只作用于**本次请求**，两条链路互不影响。
package services

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
)

// resolverCtxKey 是 context 里存 UserResolver 的键（未导出空结构体，包外无法伪造）。
type resolverCtxKey struct{}

// withUserResolver 挂载本次请求专用的身份解析器。
func withUserResolver(res UserResolver) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := context.WithValue(r.Context(), resolverCtxKey{}, res)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// resolverFrom 取本次请求的解析器；没有则返回 nil（回落 handler 自带的 claims 口径）。
func resolverFrom(ctx context.Context) UserResolver {
	if v, ok := ctx.Value(resolverCtxKey{}).(UserResolver); ok {
		return v
	}
	return nil
}

// ConsoleHandlersMountOpen 注册全部服务写端点的开放版路由。
//
// `resolver` 必须是 `OpenUserResolver()`：开放端只认 HMAC 身份，绝不回退 JWT。
func ConsoleHandlersMountOpen(power *PowerHandler, reinstall *ReinstallHandler,
	groups *SecurityGroupHandler, vncNat *VncNatHandler, resolver UserResolver, r chi.Router) {
	// 每条路由单独套 withUserResolver：只影响本次请求，不动 handler 字段。
	open := func(h http.HandlerFunc, method, path string, extra ...func(http.Handler) http.Handler) {
		mws := append([]func(http.Handler) http.Handler{withUserResolver(resolver)}, extra...)
		r.With(mws...).Method(method, path, h)
	}

	if power != nil {
		open(power.handleCreatePowerAction, http.MethodPost, "/open/services/{id}/power_actions")
		open(power.handleResetPassword, http.MethodPost, "/open/services/{id}/password_resets")
	}
	if reinstall != nil {
		open(reinstall.handleListReinstallOptions, http.MethodGet,
			"/open/services/{id}/reinstallations/options")
		open(reinstall.handleCreateReinstallation, http.MethodPost,
			"/open/services/{id}/reinstallations")
	}
	if groups != nil {
		open(groups.handleListSecurityGroups, http.MethodGet,
			"/open/services/{id}/security_groups")
		open(groups.handleCreateSecurityGroup, http.MethodPost,
			"/open/services/{id}/security_groups")
		// 契约用 {group_id}，handler 内部读 {gid}：挂载时补一个同名参数。
		alias := aliasPathParam("group_id", securityGroupPathParam)
		open(groups.handleListSecurityGroupRules, http.MethodGet,
			"/open/services/{id}/security_groups/{group_id}/rules", alias)
		open(groups.handleCreateSecurityGroupRule, http.MethodPost,
			"/open/services/{id}/security_groups/{group_id}/rules", alias)
		open(groups.handleApplySecurityGroup, http.MethodPost,
			"/open/services/{id}/security_groups/{group_id}/apply", alias)
		// 规则 ID 的路径参数名契约用 {rule_id}，handler 内部同名，无需别名。
		open(groups.handleDeleteSecurityGroupRule, http.MethodDelete,
			"/open/services/{id}/security_groups/{group_id}/rules/{rule_id}", alias)
	}
	if vncNat != nil {
		open(vncNat.handleListNatRules, http.MethodGet, "/open/services/{id}/nat_forwardings")
		open(vncNat.handleCreateNatRule, http.MethodPost, "/open/services/{id}/nat_forwardings")
		open(vncNat.handleDeleteNatRule, http.MethodDelete,
			"/open/services/{id}/nat_forwardings/{forwarding_id}",
			aliasPathParam("forwarding_id", natRulePathParam))
	}
}

// aliasPathParam 把契约参数名复制成 handler 内部使用的名字。
func aliasPathParam(from, to string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if v := chi.URLParam(r, from); v != "" {
				if rctx := chi.RouteContext(r.Context()); rctx != nil {
					rctx.URLParams.Add(to, v)
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}
