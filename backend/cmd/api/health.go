// Package main 的健康检查实现。
//
// **关键区分**（API-DESIGN.md §2.5 + 部署常识）：
//   - `/healthz`（存活）：进程活着即 200，**不查依赖**。
//     依赖故障时 Pod 不该被重启（否则故障扩散）。
//   - `/readyz`（就绪）：依赖可用才 200。
//     依赖故障时应从负载均衡摘除，但**不重启**。
//
// 把这两者混为一谈是常见事故：若 readyz 也只查「进程活着」，
// 依赖挂了流量仍会打进来；若 healthz 查依赖，一次 DB 抖动会把全部实例重启。
package main

import (
	"context"
	"net/http"
	"sync"
	"time"

	"caiwu/reconstruction/internal/platform/httpx"
)

// ReadinessChecker 是一个依赖检查项。
//
// 返回 nil 表示该依赖可用。
type ReadinessChecker struct {
	Name  string
	Check func(ctx context.Context) error
}

// readinessHandler 构造 /readyz。
//
// 并发检查所有依赖（避免串行累加超时），任一失败即 503。
// **检查超时必须有上限**：否则一个挂死的依赖会让 /readyz 自己也挂死，
// 负载均衡拿不到响应，行为退化成「超时」而不是「明确的 503」。
func readinessHandler(checkers []ReadinessChecker, timeout time.Duration) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		checks := make(map[string]string, len(checkers))
		if len(checkers) == 0 {
			// 没配任何检查：明确报未就绪，而不是假装健康
			httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
				"status": "fail",
				"checks": map[string]string{"_": "no readiness checkers configured"},
			})
			return
		}

		var mu sync.Mutex
		var wg sync.WaitGroup
		failed := false
		// 在启动 goroutine 之前取出 ctx：contextcheck 要求 ctx 显式传递，
		// 而不是在 goroutine 里隐式捕获 r（那会让「哪个请求的 ctx」变得不明确）。
		reqCtx := r.Context()

		for _, c := range checkers {
			wg.Add(1)
			go func(c ReadinessChecker, ctx context.Context) {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(ctx, timeout)
				defer cancel()

				status := "ok"
				if err := c.Check(ctx); err != nil {
					status = "fail"
					mu.Lock()
					failed = true
					mu.Unlock()
				}
				mu.Lock()
				checks[c.Name] = status
				mu.Unlock()
			}(c, reqCtx)
		}
		wg.Wait()

		if failed {
			httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
				"status": "fail",
				"checks": checks,
			})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok", "checks": checks})
	}
}
