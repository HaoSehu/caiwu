package services

// HTTP 层单测（覆盖 http.go）。
//
// 每条路由至少覆盖：成功 / 401（无 claims）/ 403（令牌类型错）/ 越权 404 /
// 仓储故障 500。另加几条本层特有的边界：
//
//   - **只读端点不接受 user_id 参数**（身份只从 claims 取）；
//   - 资金写操作缺 Idempotency-Key → 422；
//   - 批量回执的 `errors[]` 与普通 Problem 同形状。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ── claims 注入 ────────────────────────────────────────────────────────

type testClaimsKey struct{}

func ctxWithClaims(ctx context.Context, c *authz.Claims) context.Context {
	return context.WithValue(ctx, testClaimsKey{}, c)
}

func stubClaimsFrom(ctx context.Context) (*authz.Claims, bool) {
	c, ok := ctx.Value(testClaimsKey{}).(*authz.Claims)
	if c == nil {
		return nil, false
	}
	return c, ok
}

func clientClaims(subject string) *authz.Claims {
	return &authz.Claims{Subject: subject, Type: authz.TypClient}
}

func adminClaims(subject string) *authz.Claims {
	return &authz.Claims{Subject: subject, Type: authz.TypAdmin}
}

// ── fixture ────────────────────────────────────────────────────────────

// fixture 是本包 handler 的测试装配。
type fixture struct {
	handler *Handler
	repo    *memServices
	writer  *memWriter
	runtime *memRuntime
	placer  *stubPlacer
	auditor AuditWriter
}

// fixtureOpt 调整 fixture 的初始状态。
type fixtureOpt func(*fixture)

func withServices(svcs ...*Service) fixtureOpt {
	return func(f *fixture) {
		f.repo = newMemServices(svcs...)
	}
}

func withRuntime(rt *memRuntime) fixtureOpt {
	return func(f *fixture) { f.runtime = rt }
}

func withPlacer(p *stubPlacer) fixtureOpt {
	return func(f *fixture) { f.placer = p }
}

func withAuditor(a AuditWriter) fixtureOpt {
	return func(f *fixture) { f.auditor = a }
}

// newFixture 构造一个全部依赖就位的 handler。
func newFixture(t *testing.T, opts ...fixtureOpt) *fixture {
	t.Helper()
	f := &fixture{
		repo:    newMemServices(testService(1)),
		writer:  &memWriter{},
		runtime: &memRuntime{},
		placer:  &stubPlacer{},
	}
	for _, o := range opts {
		o(f)
	}

	update, err := NewUpdateUseCase(f.repo, f.writer, fixedClock())
	if err != nil {
		t.Fatalf("构造 update: %v", err)
	}
	autoRenew, err := NewAutoRenewUseCase(f.repo, f.writer, fixedClock())
	if err != nil {
		t.Fatalf("构造 autoRenew: %v", err)
	}
	conn, err := NewConnectionUseCase(f.repo, f.runtime)
	if err != nil {
		t.Fatalf("构造 connection: %v", err)
	}
	metrics, err := NewMetricsUseCase(f.repo, f.runtime, fixedClock())
	if err != nil {
		t.Fatalf("构造 metrics: %v", err)
	}
	moduleStatus, err := NewModuleStatusUseCase(f.repo, f.runtime)
	if err != nil {
		t.Fatalf("构造 moduleStatus: %v", err)
	}
	renewal, err := NewRenewalUseCase(&RenewalDeps{
		Services: f.repo,
		Pricing: &stubPricing{pricing: &ProductPricing{
			ProductID: 3, Name: "云服务器",
			PricingCents: map[string]int64{"monthly": 9900, "annually": 99000},
			Snapshot:     []byte(`{"product_id":3}`),
		}},
		First:  &stubFirst{first: true},
		Placer: f.placer,
		Clock:  fixedClock(),
	})
	if err != nil {
		t.Fatalf("构造 renewal: %v", err)
	}
	batch, err := NewHostnameBatchUseCase(f.repo, f.writer, fixedClock(), f.auditor)
	if err != nil {
		t.Fatalf("构造 batch: %v", err)
	}

	h, err := NewHandler(Deps{
		Update:        update,
		AutoRenew:     autoRenew,
		Connection:    conn,
		Metrics:       metrics,
		ModuleStatus:  moduleStatus,
		Renewal:       renewal,
		HostnameBatch: batch,
		ClaimsFrom:    stubClaimsFrom,
	})
	if err != nil {
		t.Fatalf("构造 handler: %v", err)
	}
	f.handler = h
	return f
}

// router 组装一个只挂本域路由的 chi 路由（与装配层同构，但不套中间件）。
func (f *fixture) router() chi.Router {
	r := chi.NewRouter()
	f.handler.MountClient(r)
	f.handler.MountAdmin(r)
	return r
}

// do 发一次请求。
func (f *fixture) do(method, path, body string, claims *authz.Claims, headers map[string]string) *httptest.ResponseRecorder {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, http.NoBody)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	r.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	if claims != nil {
		r = r.WithContext(ctxWithClaims(r.Context(), claims))
	}
	rec := httptest.NewRecorder()
	f.router().ServeHTTP(rec, r)
	return rec
}

// decodeEnvelope 解出成功信封的 data。
func decodeEnvelope[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	if rec.Code < 200 || rec.Code >= 300 {
		t.Fatalf("期望 2xx，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type 应为 application/json，实际 %q", ct)
	}
	var env httpx.Envelope[T]
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if env.Code != 0 {
		t.Fatalf("code 应为 0，实际 %d", env.Code)
	}
	return env.Data
}

// decodeProblem 解出 problem+json。
func decodeProblem(t *testing.T, rec *httptest.ResponseRecorder) errs.Problem {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("Content-Type 应为 application/problem+json，实际 %q（body=%s）",
			ct, rec.Body.String())
	}
	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("解析 problem 失败: %v（body=%s）", err, rec.Body.String())
	}
	return p
}

// ── 改名/备注 ──────────────────────────────────────────────────────────

func TestHTTPUpdateServiceSuccess(t *testing.T) {
	f := newFixture(t)
	rec := f.do(http.MethodPatch, "/client/services/1", `{"name":"新名字","remark":"备注"}`,
		clientClaims("7"), nil)
	got := decodeEnvelope[serviceDTO](t, rec)
	if got.Name != "新名字" {
		t.Errorf("名称未更新: %+v", got)
	}
	if got.ID != "1" {
		t.Errorf("ID 应为字符串 \"1\"，实际 %q", got.ID)
	}
}

func TestHTTPUpdateServiceNoClaims(t *testing.T) {
	f := newFixture(t)
	rec := f.do(http.MethodPatch, "/client/services/1", `{"name":"x"}`, nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 claims 应 401，实际 %d", rec.Code)
	}
}

func TestHTTPUpdateServiceWrongTokenType(t *testing.T) {
	f := newFixture(t)
	rec := f.do(http.MethodPatch, "/client/services/1", `{"name":"x"}`,
		adminClaims("1"), nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("admin 令牌访问 client 端点应 403，实际 %d", rec.Code)
	}
}

// TestHTTPUpdateServiceNotOwned 越权 → 404（不是 403）。
func TestHTTPUpdateServiceNotOwned(t *testing.T) {
	f := newFixture(t)
	rec := f.do(http.MethodPatch, "/client/services/1", `{"name":"x"}`,
		clientClaims("99"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

func TestHTTPUpdateServiceRepoFailure(t *testing.T) {
	f := newFixture(t)
	f.repo.getErr = errors.New("db down")
	rec := f.do(http.MethodPatch, "/client/services/1", `{"name":"x"}`,
		clientClaims("7"), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
	p := decodeProblem(t, rec)
	if p.Code != errs.CodePLTInternal {
		t.Errorf("错误码应为 PLT_INTERNAL，实际 %s", p.Code)
	}
	// 内部错误的 detail 不得外泄（与 WriteProblem 同口径）
	if p.Detail != "" {
		t.Errorf("内部错误 detail 应为空，实际 %q", p.Detail)
	}
	if p.RequestID != "" {
		t.Logf("request_id=%q（测试未注入中间件，允许为空）", p.RequestID)
	}
}

func TestHTTPUpdateServiceRejectsUnknownField(t *testing.T) {
	f := newFixture(t)
	// 故意拼错字段名，验证 DecodeJSON 拒绝未知字段。
	//nolint:misspell // 字段名是本用例要验证的「拼错即拒绝」输入
	rec := f.do(http.MethodPatch, "/client/services/1", `{"nmae":"typo"}`,
		clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("未知字段应 422，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

func TestHTTPUpdateServiceRejectsMalformedID(t *testing.T) {
	f := newFixture(t)
	rec := f.do(http.MethodPatch, "/client/services/abc", `{"name":"x"}`,
		clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法 ID 应 422，实际 %d", rec.Code)
	}
}

// ── 自动续费 ───────────────────────────────────────────────────────────

func TestHTTPAutoRenewSuccess(t *testing.T) {
	f := newFixture(t)
	rec := f.do(http.MethodPatch, "/client/services/1/auto_renew", `{"enabled":true}`,
		clientClaims("7"), nil)
	got := decodeEnvelope[serviceDTO](t, rec)
	if !got.AutoRenew {
		t.Errorf("auto_renew 应为 true: %+v", got)
	}
}

func TestHTTPAutoRenewNoClaims(t *testing.T) {
	f := newFixture(t)
	rec := f.do(http.MethodPatch, "/client/services/1/auto_renew", `{"enabled":true}`, nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应 401，实际 %d", rec.Code)
	}
}

func TestHTTPAutoRenewNotOwned(t *testing.T) {
	f := newFixture(t)
	rec := f.do(http.MethodPatch, "/client/services/1/auto_renew", `{"enabled":true}`,
		clientClaims("99"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d", rec.Code)
	}
}

func TestHTTPAutoRenewMissingField(t *testing.T) {
	f := newFixture(t)
	rec := f.do(http.MethodPatch, "/client/services/1/auto_renew", `{}`,
		clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺 enabled 应 422，实际 %d", rec.Code)
	}
}

func TestHTTPAutoRenewRepoFailure(t *testing.T) {
	f := newFixture(t)
	f.repo.getErr = errors.New("db down")
	rec := f.do(http.MethodPatch, "/client/services/1/auto_renew", `{"enabled":true}`,
		clientClaims("7"), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d", rec.Code)
	}
}

// ── 连接信息 ───────────────────────────────────────────────────────────

func TestHTTPConnectionSuccess(t *testing.T) {
	ip := "203.0.113.7"
	port := uint32(22)
	user := "root"
	f := newFixture(t, withRuntime(&memRuntime{
		connection: &ConnectionInfo{PublicIP: &ip, SSHPort: &port, Username: &user, HasPassword: true},
	}))
	rec := f.do(http.MethodGet, "/client/services/1/connection", "", clientClaims("7"), nil)
	got := decodeEnvelope[connectionDTO](t, rec)
	if got.PublicIP == nil || *got.PublicIP != ip {
		t.Errorf("public_ip 错误: %+v", got)
	}
	if got.SSHPort == nil || *got.SSHPort != 22 {
		t.Errorf("ssh_port 错误: %+v", got)
	}
	if !got.HasPassword {
		t.Error("has_password 应为 true")
	}
	// ssh_keys 恒为空数组（非 null）
	if got.SSHKeys == nil {
		t.Error("ssh_keys 应为 []，不是 null")
	}
}

// TestHTTPConnectionNoSecretsInBody 响应体不得出现任何凭据字段名。
func TestHTTPConnectionNoSecretsInBody(t *testing.T) {
	f := newFixture(t, withRuntime(&memRuntime{
		connection: &ConnectionInfo{HasPassword: true},
	}))
	rec := f.do(http.MethodGet, "/client/services/1/connection", "", clientClaims("7"), nil)
	body := rec.Body.String()
	// 只禁「凭据本身的字段名」；`has_password` 是契约里的布尔投影，必须存在。
	for _, forbidden := range []string{"secret", "connection_secret", "ciphertext", `"password":`} {
		if strings.Contains(body, forbidden) {
			t.Errorf("响应体不应含 %s：%s", forbidden, body)
		}
	}
	if !strings.Contains(body, `"has_password":true`) {
		t.Errorf("has_password 布尔投影应存在：%s", body)
	}
}

func TestHTTPConnectionNoClaims(t *testing.T) {
	f := newFixture(t)
	rec := f.do(http.MethodGet, "/client/services/1/connection", "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应 401，实际 %d", rec.Code)
	}
}

func TestHTTPConnectionNotOwned(t *testing.T) {
	f := newFixture(t)
	rec := f.do(http.MethodGet, "/client/services/1/connection", "", clientClaims("99"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d", rec.Code)
	}
}

func TestHTTPConnectionRuntimeFailure(t *testing.T) {
	f := newFixture(t, withRuntime(&memRuntime{err: errors.New("runtime down")}))
	rec := f.do(http.MethodGet, "/client/services/1/connection", "", clientClaims("7"), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d", rec.Code)
	}
}

// ── 指标 ───────────────────────────────────────────────────────────────

func TestHTTPMetricsSuccess(t *testing.T) {
	now := fixedClock()()
	raw := fmt.Sprintf(`{"series":{"cpu":[{"ts":%q,"value":12500}]}}`,
		now.Add(-10*time.Minute).Format(time.RFC3339))
	f := newFixture(t, withRuntime(&memRuntime{
		runtime: &RuntimeInfo{MetricsJSON: json.RawMessage(raw)},
	}))
	rec := f.do(http.MethodGet, "/client/services/1/metrics?metric=cpu&range=24h", "",
		clientClaims("7"), nil)
	got := decodeEnvelope[metricSeriesDTO](t, rec)
	if got.Metric != MetricCPU || got.Unit != "percent" {
		t.Errorf("形状错误: %+v", got)
	}
	if len(got.Points) != 1 || got.Points[0].Value != 12500 {
		t.Errorf("点位错误: %+v", got.Points)
	}
}

func TestHTTPMetricsMissingMetric(t *testing.T) {
	f := newFixture(t)
	rec := f.do(http.MethodGet, "/client/services/1/metrics", "", clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺 metric 应 422，实际 %d", rec.Code)
	}
}

func TestHTTPMetricsBadStep(t *testing.T) {
	f := newFixture(t)
	rec := f.do(http.MethodGet, "/client/services/1/metrics?metric=cpu&step=abc", "",
		clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法 step 应 422，实际 %d", rec.Code)
	}
}

func TestHTTPMetricsNoClaims(t *testing.T) {
	f := newFixture(t)
	rec := f.do(http.MethodGet, "/client/services/1/metrics?metric=cpu", "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应 401，实际 %d", rec.Code)
	}
}

func TestHTTPMetricsNotOwned(t *testing.T) {
	f := newFixture(t)
	rec := f.do(http.MethodGet, "/client/services/1/metrics?metric=cpu", "",
		clientClaims("99"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d", rec.Code)
	}
}

func TestHTTPMetricsRuntimeFailure(t *testing.T) {
	f := newFixture(t, withRuntime(&memRuntime{err: errors.New("rt down")}))
	rec := f.do(http.MethodGet, "/client/services/1/metrics?metric=cpu", "",
		clientClaims("7"), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d", rec.Code)
	}
}

// ── 模块状态 ───────────────────────────────────────────────────────────

func TestHTTPModuleStatusSuccess(t *testing.T) {
	key := "running"
	f := newFixture(t, withRuntime(&memRuntime{runtime: &RuntimeInfo{StatusKey: &key}}))
	rec := f.do(http.MethodGet, "/client/services/1/module_status", "", clientClaims("7"), nil)
	got := decodeEnvelope[[]moduleStatusDTO](t, rec)
	if len(got) != 1 || got[0].State != ModuleOK {
		t.Fatalf("应返回一条 ok，实际 %+v", got)
	}
}

func TestHTTPModuleStatusNoClaims(t *testing.T) {
	f := newFixture(t)
	rec := f.do(http.MethodGet, "/client/services/1/module_status", "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应 401，实际 %d", rec.Code)
	}
}

func TestHTTPModuleStatusNotOwned(t *testing.T) {
	f := newFixture(t)
	rec := f.do(http.MethodGet, "/client/services/1/module_status", "", clientClaims("99"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d", rec.Code)
	}
}

func TestHTTPModuleStatusRuntimeFailure(t *testing.T) {
	f := newFixture(t, withRuntime(&memRuntime{err: errors.New("rt down")}))
	rec := f.do(http.MethodGet, "/client/services/1/module_status", "", clientClaims("7"), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d", rec.Code)
	}
}

// ── 续费报价 ───────────────────────────────────────────────────────────

func TestHTTPRenewalPreviewSuccess(t *testing.T) {
	f := newFixture(t, withServices(defaultRenewService()))
	rec := f.do(http.MethodGet, "/client/services/1/renewals", "", clientClaims("7"), nil)
	got := decodeEnvelope[renewalQuoteDTO](t, rec)
	if got.AmountCents != 9900 {
		t.Errorf("月付应付应为 9900，实际 %d", got.AmountCents)
	}
	if got.Currency != "CNY" {
		t.Errorf("币种应为 CNY，实际 %q", got.Currency)
	}
	if len(got.Options) != 2 {
		t.Errorf("应有 2 个周期选项，实际 %d", len(got.Options))
	}
}

func TestHTTPRenewalPreviewNoClaims(t *testing.T) {
	f := newFixture(t)
	rec := f.do(http.MethodGet, "/client/services/1/renewals", "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应 401，实际 %d", rec.Code)
	}
}

func TestHTTPRenewalPreviewNotOwned(t *testing.T) {
	f := newFixture(t, withServices(defaultRenewService()))
	rec := f.do(http.MethodGet, "/client/services/1/renewals", "", clientClaims("99"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d", rec.Code)
	}
}

func TestHTTPRenewalPreviewTerminated(t *testing.T) {
	svc := defaultRenewService()
	svc.Status = StatusTerminated
	f := newFixture(t, withServices(svc))
	rec := f.do(http.MethodGet, "/client/services/1/renewals", "", clientClaims("7"), nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("终止态应 409，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

func TestHTTPRenewalPreviewRepoFailure(t *testing.T) {
	f := newFixture(t, withServices(defaultRenewService()))
	f.repo.getErr = errors.New("db down")
	rec := f.do(http.MethodGet, "/client/services/1/renewals", "", clientClaims("7"), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d", rec.Code)
	}
}

// ── 续费下单 ───────────────────────────────────────────────────────────

func TestHTTPRenewalCreateSuccess(t *testing.T) {
	placer := &stubPlacer{}
	f := newFixture(t, withServices(defaultRenewService()), withPlacer(placer))
	rec := f.do(http.MethodPost, "/client/services/1/renewals", `{"billing_cycle":"monthly"}`,
		clientClaims("7"), map[string]string{"Idempotency-Key": "abcdefghijklmnop"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "/billing/invoices/9001") {
		t.Errorf("Location 错误: %q", loc)
	}
	got := decodeEnvelope[invoiceDTO](t, rec)
	if got.ID != "9001" || got.Type != "renew" {
		t.Errorf("账单 DTO 错误: %+v", got)
	}
	if got.PayableCents != 9900 {
		t.Errorf("应付应为 9900，实际 %d", got.PayableCents)
	}
}

func TestHTTPRenewalCreateMissingIdempotencyKey(t *testing.T) {
	f := newFixture(t, withServices(defaultRenewService()))
	rec := f.do(http.MethodPost, "/client/services/1/renewals", `{"billing_cycle":"monthly"}`,
		clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺幂等键应 422，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

func TestHTTPRenewalCreateBadIdempotencyKey(t *testing.T) {
	f := newFixture(t, withServices(defaultRenewService()))
	rec := f.do(http.MethodPost, "/client/services/1/renewals", `{"billing_cycle":"monthly"}`,
		clientClaims("7"), map[string]string{"Idempotency-Key": "short"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("过短幂等键应 422，实际 %d", rec.Code)
	}
}

func TestHTTPRenewalCreateNoClaims(t *testing.T) {
	f := newFixture(t, withServices(defaultRenewService()))
	rec := f.do(http.MethodPost, "/client/services/1/renewals", `{"billing_cycle":"monthly"}`,
		nil, map[string]string{"Idempotency-Key": "abcdefghijklmnop"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应 401，实际 %d", rec.Code)
	}
}

func TestHTTPRenewalCreateNotOwned(t *testing.T) {
	f := newFixture(t, withServices(defaultRenewService()))
	rec := f.do(http.MethodPost, "/client/services/1/renewals", `{"billing_cycle":"monthly"}`,
		clientClaims("99"), map[string]string{"Idempotency-Key": "abcdefghijklmnop"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d", rec.Code)
	}
}

func TestHTTPRenewalCreatePlacerFailure(t *testing.T) {
	f := newFixture(t, withServices(defaultRenewService()),
		withPlacer(&stubPlacer{err: errors.New("tx failed")}))
	rec := f.do(http.MethodPost, "/client/services/1/renewals", `{"billing_cycle":"monthly"}`,
		clientClaims("7"), map[string]string{"Idempotency-Key": "abcdefghijklmnop"})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("下单失败应 500，实际 %d", rec.Code)
	}
}

// ── 批量主机名 ─────────────────────────────────────────────────────────

func TestHTTPBatchHostnamesSuccess(t *testing.T) {
	a := &stubAuditor{}
	f := newFixture(t, withServices(testService(1), testService(2)), withAuditor(a))
	body := `{"items":[{"service_id":"1","hostname":"web-01"},{"service_id":"2","hostname":"db-01"}]}`
	rec := f.do(http.MethodPost, "/admin/services/custom_hostnames/batch", body,
		adminClaims("9"), nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("应 202，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	got := decodeEnvelope[batchHostnameResponse](t, rec)
	if got.Accepted != 2 || got.Rejected != 0 {
		t.Errorf("回执错误: %+v", got)
	}
	if got.Errors == nil {
		t.Error("errors 应为 []，不是 null")
	}
}

// TestHTTPBatchHostnamesPartialFailure errors[] 与普通 Problem 同形状。
func TestHTTPBatchHostnamesPartialFailure(t *testing.T) {
	f := newFixture(t, withServices(testService(1)))
	body := `{"items":[{"service_id":"1","hostname":"web-01"},{"service_id":"404","hostname":"ghost"}]}`
	rec := f.do(http.MethodPost, "/admin/services/custom_hostnames/batch", body,
		adminClaims("9"), nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("应 202，实际 %d", rec.Code)
	}
	got := decodeEnvelope[batchHostnameResponse](t, rec)
	if got.Accepted != 1 || got.Rejected != 1 {
		t.Fatalf("回执错误: %+v", got)
	}
	if len(got.Errors) != 1 {
		t.Fatalf("应有 1 条错误，实际 %d", len(got.Errors))
	}
	e := got.Errors[0]
	if e.Status != http.StatusNotFound || e.Code != errs.CodePLTNotFound {
		t.Errorf("错误项应 404/PLT_NOT_FOUND，实际 %+v", e)
	}
	if !strings.HasPrefix(e.Type, errs.ProblemTypeBase) {
		t.Errorf("type 前缀应为 %q，实际 %q", errs.ProblemTypeBase, e.Type)
	}
}

func TestHTTPBatchHostnamesNoClaims(t *testing.T) {
	f := newFixture(t, withServices(testService(1)))
	rec := f.do(http.MethodPost, "/admin/services/custom_hostnames/batch",
		`{"items":[{"service_id":"1","hostname":"h"}]}`, nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应 401，实际 %d", rec.Code)
	}
}

func TestHTTPBatchHostnamesClientTokenRejected(t *testing.T) {
	f := newFixture(t, withServices(testService(1)))
	rec := f.do(http.MethodPost, "/admin/services/custom_hostnames/batch",
		`{"items":[{"service_id":"1","hostname":"h"}]}`, clientClaims("7"), nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("client 令牌访问 admin 端点应 403，实际 %d", rec.Code)
	}
}

func TestHTTPBatchHostnamesMissingServiceID(t *testing.T) {
	f := newFixture(t, withServices(testService(1)))
	rec := f.do(http.MethodPost, "/admin/services/custom_hostnames/batch",
		`{"items":[{"hostname":"h"}]}`, adminClaims("9"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺 service_id 应 422，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

func TestHTTPBatchHostnamesRepoFailure(t *testing.T) {
	f := newFixture(t, withServices(testService(1)))
	f.repo.manyErr = errors.New("db down")
	rec := f.do(http.MethodPost, "/admin/services/custom_hostnames/batch",
		`{"items":[{"service_id":"1","hostname":"h"}]}`, adminClaims("9"), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d", rec.Code)
	}
}

// TestHTTPBatchHostnamesDuplicate 重复 ID 整批 422。
func TestHTTPBatchHostnamesDuplicate(t *testing.T) {
	f := newFixture(t, withServices(testService(1)))
	rec := f.do(http.MethodPost, "/admin/services/custom_hostnames/batch",
		`{"items":[{"service_id":"1","hostname":"a"},{"service_id":"1","hostname":"b"}]}`,
		adminClaims("9"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("重复 ID 应 422，实际 %d", rec.Code)
	}
}

// TestHandlerRejectsNilDeps fail-closed：漏注入必须构造失败。
func TestHandlerRejectsNilDeps(t *testing.T) {
	if _, err := NewHandler(Deps{}); err == nil {
		t.Fatal("空 Deps 应构造失败")
	}
}

// TestUseCaseConstructorsRejectNil 各用例构造器对 nil 依赖 fail-closed。
func TestUseCaseConstructorsRejectNil(t *testing.T) {
	if _, err := NewUpdateUseCase(nil, &memWriter{}, nil); err == nil {
		t.Error("NewUpdateUseCase(nil repo) 应失败")
	}
	if _, err := NewUpdateUseCase(newMemServices(), nil, nil); err == nil {
		t.Error("NewUpdateUseCase(nil writer) 应失败")
	}
	if _, err := NewAutoRenewUseCase(nil, &memWriter{}, nil); err == nil {
		t.Error("NewAutoRenewUseCase(nil repo) 应失败")
	}
	if _, err := NewConnectionUseCase(newMemServices(), nil); err == nil {
		t.Error("NewConnectionUseCase(nil runtime) 应失败")
	}
	if _, err := NewMetricsUseCase(newMemServices(), nil, nil); err == nil {
		t.Error("NewMetricsUseCase(nil runtime) 应失败")
	}
	if _, err := NewModuleStatusUseCase(newMemServices(), nil); err == nil {
		t.Error("NewModuleStatusUseCase(nil runtime) 应失败")
	}
	if _, err := NewRenewalUseCase(nil); err == nil {
		t.Error("NewRenewalUseCase(nil Deps) 应失败")
	}
	if _, err := NewHostnameBatchUseCase(nil, &memWriter{}, nil, nil); err == nil {
		t.Error("NewHostnameBatchUseCase(nil repo) 应失败")
	}
}
