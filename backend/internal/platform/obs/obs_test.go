package obs

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestHandlerServesMetrics `/metrics` 必须可被抓取且含我们的指标。
func TestHandlerServesMetrics(t *testing.T) {
	m := New()
	m.httpRequests.WithLabelValues("GET", "/x", "200").Inc()

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"caiwu_http_requests_total", "caiwu_http_in_flight_requests"} {
		if !strings.Contains(body, want) {
			t.Errorf("指标输出缺少 %q", want)
		}
	}
	// Go 运行时指标也应在（排障必需）
	if !strings.Contains(body, "go_goroutines") {
		t.Error("缺少 Go 运行时指标")
	}
}

// TestMiddlewareRecordsRequest 中间件必须记录请求数、状态码与耗时。
func TestMiddlewareRecordsRequest(t *testing.T) {
	m := New()
	h := m.Middleware(func(*http.Request) string { return "/api/v1/invoices/{id}" })(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
		}))

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/v1/invoices/3150", http.NoBody))

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))
	body := rec.Body.String()

	// 必须用路由模板，不得出现原始路径里的 ID
	if !strings.Contains(body, `route="/api/v1/invoices/{id}"`) {
		t.Error("未记录路由模板标签")
	}
	if strings.Contains(body, "/api/v1/invoices/3150") {
		t.Error("指标里出现了原始路径（会导致 time series 爆炸）")
	}
	if !strings.Contains(body, `status="201"`) {
		t.Error("未记录状态码")
	}
	if !strings.Contains(body, `method="POST"`) {
		t.Error("未记录方法")
	}
}

// TestMiddlewareDefaultsToUnmatched routeFn 为 nil 或返回空串时用 unmatched，
// 不得 panic、也不得退化成记录原始路径。
func TestMiddlewareDefaultsToUnmatched(t *testing.T) {
	m := New()
	h := m.Middleware(nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/secret/12345", http.NoBody))

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))
	body := rec.Body.String()

	if !strings.Contains(body, `route="unmatched"`) {
		t.Error("routeFn 为 nil 时应记 unmatched")
	}
	if strings.Contains(body, "/secret/12345") {
		t.Error("指标里出现了原始路径")
	}
}

// TestMiddlewareRecordsImplicit200 未显式 WriteHeader 时状态码应为 200。
func TestMiddlewareRecordsImplicit200(t *testing.T) {
	m := New()
	h := m.Middleware(func(*http.Request) string { return "/ok" })(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if _, err := w.Write([]byte("hi")); err != nil {
				t.Errorf("write: %v", err)
			}
		}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ok", http.NoBody))

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))
	if !strings.Contains(rec.Body.String(), `status="200"`) {
		t.Error("隐式 200 未被记录")
	}
}

// TestInFlightGaugeReturnsToZero 并发计数必须回到 0（否则会误报持续过载）。
func TestInFlightGaugeReturnsToZero(t *testing.T) {
	m := New()
	h := m.Middleware(func(*http.Request) string { return "/x" })(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
	for i := 0; i < 10; i++ {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", http.NoBody))
	}
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))
	if !strings.Contains(rec.Body.String(), "caiwu_http_in_flight_requests 0") {
		t.Error("in-flight 计数未回到 0")
	}
}

// TestRegistriesAreIsolated 每个 Metrics 用独立 registry，互不干扰。
func TestRegistriesAreIsolated(t *testing.T) {
	a := New()
	b := New()
	a.httpRequests.WithLabelValues("GET", "/a", "200").Inc()

	recB := httptest.NewRecorder()
	b.Handler().ServeHTTP(recB, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))
	if strings.Contains(recB.Body.String(), `route="/a"`) {
		t.Error("两个 Metrics 实例的 registry 未隔离")
	}
}

// TestDurationHistogramHasApiSloBuckets 分桶必须覆盖 API 的 P99 目标
// （读 ≤100ms、写 ≤300ms），否则无法观测是否达标。
func TestDurationHistogramHasApiSloBuckets(t *testing.T) {
	m := New()
	h := m.Middleware(func(*http.Request) string { return "/x" })(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", http.NoBody))

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", http.NoBody))
	body := rec.Body.String()
	for _, bucket := range []string{`le="0.1"`, `le="0.3"`} {
		if !strings.Contains(body, bucket) {
			t.Errorf("耗时直方图缺少分桶 %s（无法观测 P99 目标）", bucket)
		}
	}
}
