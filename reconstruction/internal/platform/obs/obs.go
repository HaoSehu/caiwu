// Package obs 提供统一可观测：Prometheus 指标 + 请求追踪 ID 的指标化。
//
// 设计依据：
//   - docs/ENGINEERING.md §2「统一可观测：trace_id / request_id 贯穿日志、指标、错误响应」
//   - docs/API-DESIGN.md §2.5（`/metrics` 内网限定）
//
// 本包只做**指标**。OTel trace 单独在后续批次接入（依赖较重，且当前无实际 span 产生点）。
//
// 命名约定（Prometheus 最佳实践）：
//   - 指标名带 `caiwu_` 前缀，避免与第三方库冲突
//   - 计数器以 `_total` 结尾
//   - 单位写进名字（`_seconds` / `_bytes`），不用裸数字
//   - 标签（label）只放**低基数**维度：绝不能放 user_id / request_id / 原始路径
//     （否则会导致 time series 爆炸，这是 Prometheus 最常见的生产事故）
package obs

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics 持有一组指标。
//
// 用显式结构体而非全局包级变量：便于测试隔离（每个测试用独立 registry），
// 也避免「所有测试共享一个 registry，重复注册 panic」。
type Metrics struct {
	registry *prometheus.Registry

	httpRequests *prometheus.CounterVec
	httpDuration *prometheus.HistogramVec
	httpInFlight prometheus.Gauge
}

// New 构造指标集并注册到独立 registry。
func New() *Metrics {
	reg := prometheus.NewRegistry()

	m := &Metrics{
		registry: reg,
		httpRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "caiwu",
			Name:      "http_requests_total",
			Help:      "HTTP 请求总数",
		}, []string{"method", "route", "status"}),
		httpDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "caiwu",
			Name:      "http_request_duration_seconds",
			Help:      "HTTP 请求耗时（秒）",
			// 分桶覆盖 API-DESIGN 的性能目标：读 P99 ≤100ms、写 P99 ≤300ms。
			// 桶边界取 5ms..5s，可观测到 100ms/300ms 两条线。
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.3, 0.5, 1, 2.5, 5},
		}, []string{"method", "route", "status"}),
		httpInFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "caiwu",
			Name:      "http_in_flight_requests",
			Help:      "当前处理中的 HTTP 请求数",
		}),
	}

	reg.MustRegister(m.httpRequests, m.httpDuration, m.httpInFlight)
	// Go 运行时与进程指标（GC / goroutine / 内存 / fd），排障必需
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return m
}

// Handler 返回 `/metrics` 的 HTTP handler。
//
// 用 `promhttp.HandlerFor` 挂在自有 registry 上，避免把 Go 默认 registry
// 里的第三方指标（若将来有库自动注册）一并暴露。
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{
		// 采集失败时继续返回其余指标，而不是整体 500
		ErrorHandling: promhttp.ContinueOnError,
	})
}

// Middleware 记录请求数、耗时与并发数。
//
// **route 标签的取值**：必须传**路由模板**（如 `/api/v1/invoices/{id}`），
// 不能是原始路径（`/api/v1/invoices/3150`）——否则每个 ID 都会生成一条
// time series，几百个用户就能撑爆内存。调用方通过 routeFn 提供模板。
//
// routeFn 为 nil 时退化为「未匹配」，避免 nil panic。
func (m *Metrics) Middleware(routeFn func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			m.httpInFlight.Inc()
			defer m.httpInFlight.Dec()

			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r)

			route := "unmatched"
			if routeFn != nil {
				if v := routeFn(r); v != "" {
					route = v
				}
			}
			labels := []string{r.Method, route, strconv.Itoa(rec.status)}

			m.httpRequests.WithLabelValues(labels...).Inc()
			m.httpDuration.WithLabelValues(labels...).Observe(time.Since(start).Seconds())
		})
	}
}

// statusRecorder 捕获状态码。
type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.wrote {
		return
	}
	s.status = code
	s.wrote = true
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if !s.wrote {
		s.status = http.StatusOK
		s.wrote = true
	}
	return s.ResponseWriter.Write(b)
}
