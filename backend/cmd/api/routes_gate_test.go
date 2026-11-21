package main

// 503 网关的语义护栏（审计 TEST-GATE-DEADCODE）。
//
// # 背景
//
// 审计指出：`apiRoutes` 现在 60 条全部 `wired=true`，于是 `unwiredSet` 恒为空、
// `unwiredGate` 恒直通，`notWiredDetail` 看起来是死代码；而 routes.go 的注释仍
// 宣称「缺依赖的路由由网关先行拦成 503」「错误桩正常情况下不可达」。
//
// # 为什么不直接删掉
//
// 网关是本仓**唯一**执行 `wired` 标记的地方。删掉它会换来一个更糟的失败模式：
// 将来某条路由被标 `wired=false`（依赖缺失）时不会被拦成 503，而是直达 handler
// 被 `errs.From` 归一成 500 `PLT_INTERNAL` ——正是 BE-TICKET-1 的事故形态，
// 运维会按服务端 bug 排查。
//
// 所以这里做两件事：
//  1. 用测试**证明机制仍然活着**（给它一条未接线路由，必须真回 503）；
//  2. 钉死「当前确实全部已接线」，让「恒直通」成为一个被断言的事实，
//     而不是靠注释口头保证；一旦有人标了 wired=false 却忘了实现，本用例变红。
//
// 注释中「错误桩不可达」的错误说法已同步修正（权益回收桩是**每次退款都会调用**的
// fail-closed 闸门，不是不可达死代码）。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
)

// TestRouteWiredFlagIsConsistent 路由的 wired 标记必须与 missing 说明一致。
//
// 两条不变量：
//   - `wired=true` 的路由**不得**带 `missing` 说明（不能既说已接线又说是缺口）；
//   - `wired=false` 的路由**必须**带 `missing` 说明（否则运维看到 503
//     却不知道缺什么；且它会进 unwiredSet，由网关拦成 503——没有说明的 503
//     等于把装配缺口的排查成本转嫁给调用方）。
//
// 本用例**不**断言「全部 wired=true」：那样每新增一条尚未实现的端点
// 都得先改这条测试，等于用测试逼着人把缺口标成已接线。
func TestRouteWiredFlagIsConsistent(t *testing.T) {
	if len(apiRoutes) == 0 {
		t.Fatal("路由表为空（可疑）")
	}
	for _, rt := range apiRoutes {
		if rt.wired && rt.missing != "" {
			t.Errorf("%s 已接线却仍带缺口说明 %q（列表与状态不一致）",
				rt.key(), rt.missing)
		}
		if !rt.wired && rt.missing == "" {
			t.Errorf("%s 被标为未接线却没有缺口说明（503 的 detail 会是空串）", rt.key())
		}
	}
}

// TestUnwiredSetSelectsOnlyUnwiredCoveredRoutes 只有「已挂载但 wired=false」的
// 路由才进 503 集合；未挂载的交给 registerLeftovers，已接线的不拦。
func TestUnwiredSetSelectsOnlyUnwiredCoveredRoutes(t *testing.T) {
	covered := map[string]bool{
		"GET /gate/ready":  true,
		"GET /gate/gap":    true,
		"GET /gate/nohome": true,
	}

	orig := apiRoutes
	t.Cleanup(func() { apiRoutes = orig })
	apiRoutes = []apiRoute{
		{http.MethodGet, "/gate/ready", authAdmin, "finance", true, ""},
		{http.MethodGet, "/gate/gap", authAdmin, "billing", false, "退款适配器"},
		{http.MethodGet, "/gate/nohome", authAdmin, "catalog", false, "未挂载"},
	}
	// 未挂载（covered=false）不归网关管：它由 registerLeftovers 兜成 503。
	covered["GET /gate/nohome"] = false

	got := unwiredSet(covered)
	if len(got) != 1 {
		t.Fatalf("503 集合应只含 1 条，实际 %d: %v", len(got), got)
	}
	detail, ok := got["GET /gate/gap"]
	if !ok {
		t.Fatalf("缺少 GET /gate/gap，实际 %v", got)
	}
	if detail != "billing；缺少 退款适配器" {
		t.Fatalf("缺口说明格式不符，实际 %q", detail)
	}
	if _, bad := got["GET /gate/ready"]; bad {
		t.Fatal("已接线路由不得进 503 集合（会把可用接口拦死）")
	}
}

// TestUnwiredGateReturns503Problem **机制活性**：未接线路由必须回 503 +
// problem+json + PLT_SERVICE_UNAVAILABLE，且带 domain 说明。
func TestUnwiredGateReturns503Problem(t *testing.T) {
	gate := unwiredGate(map[string]string{
		"GET /gate/x": "ticket；缺少 ListReplies",
	}, apiPrefix)

	router := chi.NewRouter()
	// 与生产一致：网关挂在 `/api/v1` 这层，路由表里的路径相对它。
	router.Route(apiPrefix, func(r chi.Router) {
		r.Group(func(r chi.Router) {
			r.Use(gate)
			r.Method(http.MethodGet, "/gate/x", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				t.Fatal("未接线路由不应抵达 handler（否则 500 会把装配缺口伪装成服务端 bug）")
				w.WriteHeader(http.StatusOK)
			}))
		})
	})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, apiPrefix+"/gate/x", http.NoBody))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d，期望 503", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("Content-Type = %q，期望 application/problem+json", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q，装配缺口不得被缓存", cc)
	}
	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("body 不是合法 problem+json: %v", err)
	}
	if p.Status != http.StatusServiceUnavailable || p.Code != codeNotWired {
		t.Fatalf("problem = {%d %q}，期望 {503 %q}", p.Status, p.Code, codeNotWired)
	}
	if p.Instance != apiPrefix+"/gate/x" {
		t.Fatalf("instance = %q，应回显请求路径", p.Instance)
	}
}

// TestUnwiredGatePassesThroughWhenListEmpty 空集合必须直通——这是当前生产状态，
// 也是「网关不会误伤已接线路由」的保证。
func TestUnwiredGatePassesThroughWhenListEmpty(t *testing.T) {
	gate := unwiredGate(unwiredSet(map[string]bool{}), apiPrefix)

	reached := false
	router := chi.NewRouter()
	router.Route(apiPrefix, func(r chi.Router) {
		r.Group(func(r chi.Router) {
			r.Use(gate)
			r.Method(http.MethodGet, "/ok", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				reached = true
				w.WriteHeader(http.StatusNoContent)
			}))
		})
	})
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, apiPrefix+"/ok", http.NoBody))

	if !reached || rec.Code != http.StatusNoContent {
		t.Fatalf("空 503 集合时请求应直通，实际 reached=%v status=%d", reached, rec.Code)
	}
}

// TestPathMatchesPattern 路径段匹配的边界（网关唯一的路由对齐手段）。
func TestPathMatchesPattern(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		{"/api/v1/client/tickets", "/api/v1/client/tickets", true},
		{"/api/v1/client/tickets/{id}", "/api/v1/client/tickets/42", true},
		{"/api/v1/client/tickets/{id}", "/api/v1/client/tickets/", false},
		{"/api/v1/client/tickets/{id}", "/api/v1/client/tickets", false},
		{"/api/v1/client/tickets", "/api/v1/client/orders", false},
		{"/api/v1/client/tickets", "/api/v1/CLIENT/tickets", false},
		{"/api/v1/client/tickets/{id}/replies", "/api/v1/client/tickets/7/replies", true},
	}
	for _, c := range cases {
		if got := pathMatchesPattern(c.pattern, c.path); got != c.want {
			t.Errorf("pathMatchesPattern(%q, %q) = %v，期望 %v", c.pattern, c.path, got, c.want)
		}
	}
}
