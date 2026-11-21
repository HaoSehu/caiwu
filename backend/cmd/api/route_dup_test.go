package main

// 路由重复注册的静态检查。
//
// # 为什么需要它（来自 finance 批次的审查发现 B1）
//
// chi 对「同一 method + pattern」的重复注册**不 panic**，而是静默让后注册的
// handler 覆盖前者（`chi/tree.go` 的 latest-wins 语义）。后果：
//
//   - 先注册的 handler 是死代码，永远不会被调用；
//   - `verifyRouteTable` 用 map 去重、`chi.Walk` 只看到一个 leaf、
//     `spectest` 只比对路径是否存在——**三重门禁全部看不见**。
//
// finance 批次实际踩到了：`finance/http.go` 与 `finance/admin_extra.go`
// 注册了同一路径，本批新增的日报 handler 在生产从未生效。
//
// 本测试直接检查 `apiRoutes` 表里是否存在重复的 method+path 键。
// 它挡不住「handler 内部注册重复」的情况（那是 chi 的运行时行为），
// 但能挡住「路由表自己有两行一样」这个最容易发生的形态。

import "testing"

// TestNoDuplicateRouteKeys 路由表不得有重复的 method + path。
func TestNoDuplicateRouteKeys(t *testing.T) {
	seen := make(map[string]int, len(apiRoutes))
	for _, rt := range apiRoutes {
		seen[rt.key()]++
	}
	for key, count := range seen {
		if count > 1 {
			t.Errorf("路由表里 %q 出现 %d 次（chi 会让后者静默覆盖前者）", key, count)
		}
	}
}

// TestNoRouteShadowedBySibling 没有路由被同一 method 下更宽松的模式遮蔽。
//
// chi 的 radix 树对静态段优先于参数段，因此 `/a/b` 不会遮蔽 `/a/{id}`。
// 这条测试检查的是更隐蔽的一种：**同一路径在不同鉴权类别里各注册一次**。
// 那会在装配时由 `mountOpenRoutes` / `registerLeftovers` 各挂一遍，
// 后挂的（open 分组）会覆盖前者——如果 open 分组排在最后。
func TestNoRouteShadowedBySibling(t *testing.T) {
	byPath := make(map[string][]string, len(apiRoutes))
	for _, rt := range apiRoutes {
		byPath[rt.method+" "+rt.path] = append(byPath[rt.method+" "+rt.path], rt.auth)
	}
	for key, auths := range byPath {
		if len(auths) > 1 {
			t.Errorf("%q 被多个鉴权类别声明：%v（后装配的会覆盖先装配的）", key, auths)
		}
	}
}
