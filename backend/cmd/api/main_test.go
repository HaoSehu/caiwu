package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/config"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/obs"
)

// TestNewRouterHealthz 验证路由装配（不依赖 OS 信号）。
func TestNewRouterHealthz(t *testing.T) {
	h := newRouter()
	req := httptest.NewRequest(http.MethodGet, "/healthz", http.NoBody)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("healthz = %d, want 200", rec.Code)
	}
}

// TestNewRouterReadyzNoCheckers 未配置依赖检查时必须 503。
//
// 语义变更（本批修复）：旧实现硬编码 `{"db":"ok","redis":"ok"}`，
// 依赖挂了也返回 200，会让负载均衡继续导流。
// 新语义：没有配置检查项 = 未就绪 = 503，并说明原因。
func TestNewRouterReadyzNoCheckers(t *testing.T) {
	h := newRouter()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", http.NoBody))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("readyz = %d，未配置检查项时应 503（不得假装健康）", rec.Code)
	}
}

// TestReadyzAllHealthy 全部依赖可用时 200。
func TestReadyzAllHealthy(t *testing.T) {
	checkers := []ReadinessChecker{
		{Name: "db", Check: func(context.Context) error { return nil }},
		{Name: "redis", Check: func(context.Context) error { return nil }},
	}
	rec := httptest.NewRecorder()
	readinessHandler(checkers, time.Second).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d，期望 200", rec.Code)
	}
}

// TestReadyzOneFailing 任一依赖失败即 503（不能因为「多数健康」就报就绪）。
func TestReadyzOneFailing(t *testing.T) {
	checkers := []ReadinessChecker{
		{Name: "db", Check: func(context.Context) error { return nil }},
		{Name: "redis", Check: func(context.Context) error { return errors.New("down") }},
	}
	rec := httptest.NewRecorder()
	readinessHandler(checkers, time.Second).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", http.NoBody))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d，期望 503", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, `"redis":"fail"`) {
		t.Errorf("响应应指明哪个依赖失败: %s", body)
	}
}

// TestReadyzSlowDependencyTimesOut 挂死的依赖必须被超时截断，不能拖死 /readyz。
func TestReadyzSlowDependencyTimesOut(t *testing.T) {
	checkers := []ReadinessChecker{
		{Name: "slow", Check: func(ctx context.Context) error {
			<-ctx.Done() // 直到超时
			return ctx.Err()
		}},
	}
	start := time.Now()
	rec := httptest.NewRecorder()
	readinessHandler(checkers, 100*time.Millisecond).ServeHTTP(
		rec, httptest.NewRequest(http.MethodGet, "/readyz", http.NoBody))
	elapsed := time.Since(start)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d，期望 503", rec.Code)
	}
	if elapsed > time.Second {
		t.Fatalf("耗时 %v，超时未生效（会让负载均衡拿不到响应）", elapsed)
	}
}

func TestNewRouterVersion(t *testing.T) {
	h := newRouter()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/version", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Errorf("version = %d", rec.Code)
	}
}

func TestNewRouterNotFound(t *testing.T) {
	h := newRouter()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/nope", http.NoBody))
	if rec.Code != http.StatusNotFound {
		t.Errorf("404 = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q", ct)
	}
}

func TestNewRouterMethodNotAllowed(t *testing.T) {
	h := newRouter()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/healthz", http.NoBody))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("405 = %d, want 405", rec.Code)
	}
}

// ── /api/v1 路由装配（P3 逐域接入）──────────────────────────────────────
//
// 三个域的仓储适配器未实现，业务端点一律 503「仓储未接线」而非空数据。

// apiTestRouter 构造带鉴权管理器的完整路由（local 环境，内存吊销列表）。
func apiTestRouter(t *testing.T) (http.Handler, *authz.Manager) {
	t.Helper()
	cfg := &config.Config{Env: "local", JWT: testJWTConfig()}
	m, _, err := newAuthManager(cfg, nil)
	if err != nil {
		t.Fatalf("newAuthManager: %v", err)
	}
	return newRouterWithAuth(obs.New(), m), m
}

// doAPI 发一个带可选 Bearer 令牌的请求。
func doAPI(h http.Handler, method, path, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, http.NoBody)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// TestAPIRoutesAuthAndNotWired 逐条验证 apiRoutes：公开端不带令牌可达；
// 受保护端缺令牌 401、跨端令牌 403、正确令牌 503（仓储未接线）。
//
// admin 令牌带超管通配 `*`：本测试验证的是「鉴权链 + 未接线」，不掺入
// 权限码断言——用无 scopes 令牌会在权限中间件处被 403 拦住，掩盖 503 结论。
// 权限码语义由 TestAdminRoutePermissionEnforced 单独覆盖。
func TestAPIRoutesAuthAndNotWired(t *testing.T) {
	h, m := apiTestRouter(t)
	issue := func(typ string) string {
		var scopes []string
		if typ == authAdmin {
			scopes = []string{"*"}
		}
		tok, err := m.Issue("508", typ, scopes)
		if err != nil {
			t.Fatalf("Issue(%s): %v", typ, err)
		}
		return tok.Value
	}
	tokens := map[string]string{authClient: issue(authClient), authAdmin: issue(authAdmin)}

	for _, rt := range apiRoutes {
		// apiRoutes 里的 path 相对 /api/v1（与域 handler 的 Mount 口径一致）。
		path := "/api/v1" + rt.path
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			if rt.auth == authPublic {
				rec := doAPI(h, rt.method, path, "")
				if rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("status = %d，公开端不得要求鉴权且应为 503", rec.Code)
				}
				assertNotWiredProblem(t, rec)
				return
			}

			// 开放 API 是 HMAC 签名鉴权，**与 JWT 互不通用**。
			//
			// 本测试进程没有 DB / Redis / APP_KEY，装配层走
			// `mountOpenAuthUnavailable`：无签名头 401、带头 503。
			// 「Bearer 令牌能否冒充签名」在真实装配下由 apauth 中间件拒绝
			// （`ParseAuthorization` 只认 `CAIWU-HMAC-SHA256` 前缀，
			// 见 apauth/signature_test.go 的格式校验用例）。
			if rt.auth == authOpen {
				if rec := doAPI(h, rt.method, path, ""); rec.Code != http.StatusUnauthorized {
					t.Fatalf("无签名头 status = %d，期望 401", rec.Code)
				}
				// 带头（任何一种）都进入「鉴权能力未就绪」分支 → 503。
				if rec := doAPI(h, rt.method, path, tokens[authAdmin]); rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("鉴权未就绪时带签名头 status = %d，期望 503", rec.Code)
				}
				return
			}

			if rec := doAPI(h, rt.method, path, ""); rec.Code != http.StatusUnauthorized {
				t.Fatalf("无令牌 status = %d，期望 401", rec.Code)
			}
			// 跨端令牌：已认证但端不匹配 → 403，不得穿透到 handler。
			other := authAdmin
			if rt.auth == authAdmin {
				other = authClient
			}
			if rec := doAPI(h, rt.method, path, tokens[other]); rec.Code != http.StatusForbidden {
				t.Fatalf("跨端令牌 status = %d，期望 403", rec.Code)
			}
			rec := doAPI(h, rt.method, path, tokens[rt.auth])
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d，期望 503（仓储未接线）", rec.Code)
			}
			assertNotWiredProblem(t, rec)
		})
	}
}

// assertNotWiredProblem 断言完整 RFC 9457 problem+json，且 detail 点明未接线。
//
// 同时断言响应不含 `data`：200 + {"data":[]} 会被当成「查询结果为空」，
// 接线缺口将永远查不出来。
func assertNotWiredProblem(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("Content-Type = %q，期望 application/problem+json", ct)
	}
	body := rec.Body.String()
	if strings.Contains(body, `"data"`) {
		t.Fatalf("响应含 data 字段，疑似伪造空列表: %s", body)
	}
	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("body 不是合法 problem JSON: %v（%s）", err, body)
	}
	if p.Status != http.StatusServiceUnavailable || p.Code != codeNotWired {
		t.Errorf("problem = {%d %q}，期望 {503 %q}", p.Status, p.Code, codeNotWired)
	}
	if !strings.Contains(p.Detail, "仓储未接线") {
		t.Errorf("detail = %q，必须点明「仓储未接线」", p.Detail)
	}
	if p.RequestID == "" {
		t.Error("request_id 为空（中间件应保证非空）")
	}
}

// TestServerShutdown 验证 graceful shutdown 本身（不依赖 OS 信号）。
func TestServerShutdown(t *testing.T) {
	srv := &http.Server{
		Addr:              "127.0.0.1:0",
		Handler:           newRouter(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		// Shutdown 之后 ListenAndServe 必然返回 http.ErrServerClosed，属预期；
		// 其它错误（如端口绑定失败）说明测试前提不成立，必须让测试失败而不是忽略。
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("ListenAndServe: %v", err)
		}
	}()
	time.Sleep(50 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Errorf("Shutdown: %v", err)
	}
}

// TestMetricsEndpoint /metrics 必须可抓取（API-DESIGN.md §2.5）。
func TestMetricsEndpoint(t *testing.T) {
	h := newRouterWithMetrics(obs.New())
	// CounterVec 是延迟创建的：没有请求时不会有 caiwu_http_requests_total 样本，
	// 因此先打一个请求再抓取。
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", http.NoBody))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d，期望 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"caiwu_http_requests_total", "go_goroutines"} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics 缺少 %q", want)
		}
	}
}

// TestMetricsRecordsRoutes 业务请求应被指标记录，且 route 标签是模板而非原始路径。
func TestMetricsRecordsRoutes(t *testing.T) {
	h := newRouterWithMetrics(obs.New())
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", http.NoBody))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))
	body := rec.Body.String()
	if !strings.Contains(body, `route="/healthz"`) {
		t.Error("健康检查请求未被指标记录，或 route 标签不是模板")
	}
}
