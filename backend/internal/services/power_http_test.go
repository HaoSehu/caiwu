package services

// 电源动作与密码重置的 HTTP 层测试。
//
// 四类必测路径（成功 / 401 / 403 / 越权 404 / 500）逐条覆盖，另加本批特有的：
//
//   - 缺 Idempotency-Key → 422（且**先于** body 校验：body 也坏时仍报缺键）；
//   - 上游未配置 → 503；上游不可达 → 502；上游拒绝 → 422；
//   - 并发冲突 → 409；
//   - 改密响应带 `Cache-Control: no-store`（明文密码不得被缓存）。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/plugincall"
)

// powerFixture 是本批两个端点的测试装配。
type powerFixture struct {
	handler *PowerHandler
	router  chi.Router
	repo    *memServices
	rec     *stubRecorder
	targets *stubTargets
	deps    *PowerDeps
}

// newPowerFixture 构造「真实用例 + 真实 plugincall + 假上游」的完整装配。
func newPowerFixture(t *testing.T, opts ...func(*PowerDeps)) *powerFixture {
	t.Helper()
	f := &powerFixture{
		repo:    newMemServices(testService(1)),
		rec:     &stubRecorder{},
		targets: &stubTargets{},
	}
	f.deps = &PowerDeps{
		Services: f.repo,
		Targets:  f.targets,
		Recorder: f.rec,
		Client:   newTestPluginClient(t),
		Guard:    NewMemoryActionGuard(fixedClock()),
		Clock:    fixedClock(),
	}
	for _, o := range opts {
		o(f.deps)
	}

	power, err := NewPowerUseCase(f.deps)
	if err != nil {
		t.Fatalf("构造电源用例: %v", err)
	}
	reset, err := NewPasswordResetUseCase(&PasswordResetDeps{
		Services: f.deps.Services,
		Targets:  f.deps.Targets,
		Recorder: f.deps.Recorder,
		Client:   f.deps.Client,
		Clock:    f.deps.Clock,
	})
	if err != nil {
		t.Fatalf("构造改密用例: %v", err)
	}
	h, err := NewPowerHandler(PowerHandlerDeps{
		Power:         power,
		PasswordReset: reset,
		ClaimsFrom:    stubClaimsFrom,
	})
	if err != nil {
		t.Fatalf("构造 handler: %v", err)
	}
	f.handler = h
	r := chi.NewRouter()
	h.MountClientPower(r)
	f.router = r
	return f
}

// do 发一次请求。
func (f *powerFixture) do(method, path, body string, claims *authz.Claims, headers map[string]string) *httptest.ResponseRecorder {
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
	f.router.ServeHTTP(rec, r)
	return rec
}

// ── 端点挂载 ───────────────────────────────────────────────────────────

// TestMountClientPowerRegistersBothRoutes 两条路由都必须挂在约定的路径上。
func TestMountClientPowerRegistersBothRoutes(t *testing.T) {
	f := newPowerFixture(t)
	// 未带 claims 时应是 401（证明路由存在，而不是 404）。
	rec := f.do(http.MethodPost, "/client/services/1/power_actions", `{"action":"start"}`, nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("power_actions 应已挂载（401），实际 %d", rec.Code)
	}
	rec = f.do(http.MethodPost, "/client/services/1/password_resets", `{"username":"root"}`, nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("password_resets 应已挂载（401），实际 %d", rec.Code)
	}
}

// TestNewPowerHandlerRejectsNilDeps fail-closed。
func TestNewPowerHandlerRejectsNilDeps(t *testing.T) {
	if _, err := NewPowerHandler(PowerHandlerDeps{}); err == nil {
		t.Fatalf("全 nil 依赖必须拒绝")
	}
	power, reset := mustUseCases(t)
	cases := map[string]PowerHandlerDeps{
		"power":         {PasswordReset: reset, ClaimsFrom: stubClaimsFrom},
		"passwordReset": {Power: power, ClaimsFrom: stubClaimsFrom},
		"claimsFrom":    {Power: power, PasswordReset: reset},
	}
	for name, deps := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := NewPowerHandler(deps); err == nil {
				t.Fatalf("缺 %s 必须拒绝", name)
			}
		})
	}
}

func mustUseCases(t *testing.T) (*PowerUseCase, *PasswordResetUseCase) {
	t.Helper()
	f := newPowerFixture(t)
	power, _ := NewPowerUseCase(f.deps)
	reset, _ := NewPasswordResetUseCase(&PasswordResetDeps{
		Services: f.deps.Services, Targets: f.deps.Targets,
		Recorder: f.deps.Recorder, Client: f.deps.Client, Clock: f.deps.Clock,
	})
	return power, reset
}

// ── 电源动作 ───────────────────────────────────────────────────────────

// TestHTTPPowerActionSuccess 202 + 受理回执 + 无凭据泄露。
func TestHTTPPowerActionSuccess(t *testing.T) {
	up := newUpstreamStub(t, http.StatusOK)
	f := newPowerFixture(t)
	f.targets.target = targetFor(up)

	rec := f.do(http.MethodPost, "/client/services/1/power_actions", `{"action":"start"}`,
		clientClaims("7"), map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("应为 202，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	got := decodeEnvelope[serviceOperationDTO](t, rec)
	if got.Status != "pending" || got.Action != "start" || got.Actor != "client" {
		t.Fatalf("回执字段不符: %+v", got)
	}
	if got.ID == "" {
		t.Fatalf("回执必须带 id")
	}
	if up.gotPath != "/v1/hosts/9001/module/on" {
		t.Fatalf("上游路径不符: %s", up.gotPath)
	}
}

// TestHTTPPowerActionUnauthorized 无 claims → 401。
func TestHTTPPowerActionUnauthorized(t *testing.T) {
	f := newPowerFixture(t)
	rec := f.do(http.MethodPost, "/client/services/1/power_actions", `{"action":"start"}`,
		nil, map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应为 401，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodeIDNUnauthenticated {
		t.Fatalf("错误码应为 %s，实际 %s", errs.CodeIDNUnauthenticated, p.Code)
	}
}

// TestHTTPPowerActionWrongTokenType 管理端令牌 → 403。
func TestHTTPPowerActionWrongTokenType(t *testing.T) {
	f := newPowerFixture(t)
	rec := f.do(http.MethodPost, "/client/services/1/power_actions", `{"action":"start"}`,
		adminClaims("9"), map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("应为 403，实际 %d", rec.Code)
	}
}

// TestHTTPPowerActionOtherUserIs404 越权 → 404（不是 403，避免泄露存在性）。
func TestHTTPPowerActionOtherUserIs404(t *testing.T) {
	f := newPowerFixture(t)
	f.targets.target = targetFor(newUpstreamStub(t, http.StatusOK))
	rec := f.do(http.MethodPost, "/client/services/1/power_actions", `{"action":"start"}`,
		clientClaims("999"), map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("应为 404，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTNotFound {
		t.Fatalf("错误码应为 PLT_NOT_FOUND，实际 %s", p.Code)
	}
}

// TestHTTPPowerActionBadID 非数字服务 ID → 422。
func TestHTTPPowerActionBadID(t *testing.T) {
	f := newPowerFixture(t)
	rec := f.do(http.MethodPost, "/client/services/abc/power_actions", `{"action":"start"}`,
		clientClaims("7"), map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应为 422，实际 %d", rec.Code)
	}
}

// TestHTTPPowerActionInvalidAction 闭集外 action → 422。
func TestHTTPPowerActionInvalidAction(t *testing.T) {
	f := newPowerFixture(t)
	f.targets.target = targetFor(newUpstreamStub(t, http.StatusOK))
	rec := f.do(http.MethodPost, "/client/services/1/power_actions", `{"action":"shutdown"}`,
		clientClaims("7"), map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应为 422，实际 %d", rec.Code)
	}
}

// TestHTTPPowerActionMissingIdempotencyKey 缺键 → 422。
func TestHTTPPowerActionMissingIdempotencyKey(t *testing.T) {
	f := newPowerFixture(t)
	f.targets.target = targetFor(newUpstreamStub(t, http.StatusOK))
	rec := f.do(http.MethodPost, "/client/services/1/power_actions", `{"action":"start"}`,
		clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺幂等键应 422，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Fatalf("错误码应为 %s，实际 %s", errs.CodePLTIdempotencyKeyInvalid, p.Code)
	}
}

// TestHTTPPowerActionIdempotencyKeyCheckedBeforeBody 缺键优先于 body 校验。
func TestHTTPPowerActionIdempotencyKeyCheckedBeforeBody(t *testing.T) {
	f := newPowerFixture(t)
	rec := f.do(http.MethodPost, "/client/services/1/power_actions", `{"action":123}`,
		clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应为 422，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Fatalf("应报缺幂等键而不是 body 解析错误，实际 %s", p.Code)
	}
}

// TestHTTPPowerActionMalformedBody body 不是合法 JSON → 422。
func TestHTTPPowerActionMalformedBody(t *testing.T) {
	f := newPowerFixture(t)
	rec := f.do(http.MethodPost, "/client/services/1/power_actions", `{"action":`,
		clientClaims("7"), map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应为 422，实际 %d", rec.Code)
	}
}

// TestHTTPPowerActionUpstreamNotConfigured 未配置 → 503。
func TestHTTPPowerActionUpstreamNotConfigured(t *testing.T) {
	f := newPowerFixture(t, func(d *PowerDeps) {
		d.Targets = &stubTargets{err: ErrUpstreamNotConfigured}
	})
	rec := f.do(http.MethodPost, "/client/services/1/power_actions", `{"action":"start"}`,
		clientClaims("7"), map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("应为 503，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); p.Code != CodeSVCUpstreamNotConfigured {
		t.Fatalf("错误码应为 %s，实际 %s", CodeSVCUpstreamNotConfigured, p.Code)
	}
}

// TestHTTPPowerActionUpstreamUnavailable 5xx → 502。
func TestHTTPPowerActionUpstreamUnavailable(t *testing.T) {
	up := newUpstreamStub(t, http.StatusInternalServerError)
	f := newPowerFixture(t)
	f.targets.target = targetFor(up)
	rec := f.do(http.MethodPost, "/client/services/1/power_actions", `{"action":"start"}`,
		clientClaims("7"), map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("应为 502，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); p.Code != CodeSVCUpstreamUnavailable {
		t.Fatalf("错误码应为 %s，实际 %s", CodeSVCUpstreamUnavailable, p.Code)
	}
}

// TestHTTPPowerActionUpstreamRejected 4xx → 422。
func TestHTTPPowerActionUpstreamRejected(t *testing.T) {
	up := newUpstreamStub(t, http.StatusBadRequest)
	f := newPowerFixture(t)
	f.targets.target = targetFor(up)
	rec := f.do(http.MethodPost, "/client/services/1/power_actions", `{"action":"start"}`,
		clientClaims("7"), map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应为 422，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPPowerActionConcurrentIs409 同服务并发动作 → 409。
func TestHTTPPowerActionConcurrentIs409(t *testing.T) {
	f := newPowerFixture(t)
	f.targets.target = targetFor(newUpstreamStub(t, http.StatusOK))
	release, ok, err := f.deps.Guard.Acquire(context.Background(), 1, 60_000_000_000)
	if err != nil || !ok {
		t.Fatalf("占用失败: %v %v", ok, err)
	}
	defer release()

	rec := f.do(http.MethodPost, "/client/services/1/power_actions", `{"action":"start"}`,
		clientClaims("7"), map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("应为 409，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPPowerActionStoreError500 仓储故障 → 500 且 detail 不外泄。
func TestHTTPPowerActionStoreError500(t *testing.T) {
	f := newPowerFixture(t, func(d *PowerDeps) {
		repo := newMemServices(testService(1))
		repo.getErr = errors.New("db down")
		d.Services = repo
	})
	rec := f.do(http.MethodPost, "/client/services/1/power_actions", `{"action":"start"}`,
		clientClaims("7"), map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应为 500，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Detail != "" {
		t.Fatalf("500 不得外泄内部细节，实际 %q", p.Detail)
	}
}

// TestHTTPPowerActionCredentialUnavailable500 凭据解密失败 → 500（我方配置问题）。
func TestHTTPPowerActionCredentialUnavailable500(t *testing.T) {
	f := newPowerFixture(t, func(d *PowerDeps) {
		d.Targets = &stubTargets{err: plugincall.ErrCredentialUnavailable}
	})
	rec := f.do(http.MethodPost, "/client/services/1/power_actions", `{"action":"start"}`,
		clientClaims("7"), map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应为 500，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// ── 改密 ───────────────────────────────────────────────────────────────

// TestHTTPPasswordResetSuccess 200 + 明文 + no-store。
func TestHTTPPasswordResetSuccess(t *testing.T) {
	up := newUpstreamStub(t, http.StatusOK)
	f := newPowerFixture(t)
	f.targets.target = targetFor(up)

	rec := f.do(http.MethodPost, "/client/services/1/password_resets",
		`{"username":"root","password":"S3cret-Pass"}`,
		clientClaims("7"), map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusOK {
		t.Fatalf("应为 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	got := decodeEnvelope[passwordResetDTO](t, rec)
	if got.Username != "root" || got.Password != "S3cret-Pass" {
		t.Fatalf("回执不符: %+v", got)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("改密响应必须 Cache-Control: no-store，实际 %q", cc)
	}
}

// TestHTTPPasswordResetGeneratesPassword 留空password 由服务端生成。
func TestHTTPPasswordResetGeneratesPassword(t *testing.T) {
	up := newUpstreamStub(t, http.StatusOK)
	f := newPowerFixture(t)
	f.targets.target = targetFor(up)

	rec := f.do(http.MethodPost, "/client/services/1/password_resets", `{"username":"root"}`,
		clientClaims("7"), map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusOK {
		t.Fatalf("应为 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	got := decodeEnvelope[passwordResetDTO](t, rec)
	if len(got.Password) != generatedPwLen {
		t.Fatalf("应生成 %d 位密码，实际 %d", generatedPwLen, len(got.Password))
	}
}

// TestHTTPPasswordResetUnauthorized 401。
func TestHTTPPasswordResetUnauthorized(t *testing.T) {
	f := newPowerFixture(t)
	rec := f.do(http.MethodPost, "/client/services/1/password_resets", `{"username":"root"}`,
		nil, map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应为 401，实际 %d", rec.Code)
	}
}

// TestHTTPPasswordResetWrongTokenType 403。
func TestHTTPPasswordResetWrongTokenType(t *testing.T) {
	f := newPowerFixture(t)
	rec := f.do(http.MethodPost, "/client/services/1/password_resets", `{"username":"root"}`,
		adminClaims("9"), map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("应为 403，实际 %d", rec.Code)
	}
}

// TestHTTPPasswordResetOtherUserIs404 越权 404。
func TestHTTPPasswordResetOtherUserIs404(t *testing.T) {
	f := newPowerFixture(t)
	f.targets.target = targetFor(newUpstreamStub(t, http.StatusOK))
	rec := f.do(http.MethodPost, "/client/services/1/password_resets", `{"username":"root"}`,
		clientClaims("999"), map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("应为 404，实际 %d", rec.Code)
	}
}

// TestHTTPPasswordResetMissingIdempotencyKey 缺键 422。
func TestHTTPPasswordResetMissingIdempotencyKey(t *testing.T) {
	f := newPowerFixture(t)
	f.targets.target = targetFor(newUpstreamStub(t, http.StatusOK))
	rec := f.do(http.MethodPost, "/client/services/1/password_resets", `{"username":"root"}`,
		clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺幂等键应 422，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Fatalf("错误码应为 %s，实际 %s", errs.CodePLTIdempotencyKeyInvalid, p.Code)
	}
}

// TestHTTPPasswordResetUpstreamUnavailable502 上游 5xx → 502。
func TestHTTPPasswordResetUpstreamUnavailable502(t *testing.T) {
	up := newUpstreamStub(t, http.StatusServiceUnavailable)
	f := newPowerFixture(t)
	f.targets.target = targetFor(up)
	rec := f.do(http.MethodPost, "/client/services/1/password_resets", `{"username":"root"}`,
		clientClaims("7"), map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("应为 502，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPPowerRoutesNotWiredIntoMountClient 断言本批路由**没有**混进 MountClient。
//
// 混进去会让 `verifyRouteTable` 在启动期 panic（表里没有这两条），
// 而那条失败只有在完整装配时才会暴露。这条用例把它提前到单测。
func TestHTTPPowerRoutesNotWiredIntoMountClient(t *testing.T) {
	f := newFixture(t) // 旧的 Handler，只挂既有路由
	rec := f.do(http.MethodPost, "/client/services/1/power_actions", `{"action":"start"}`,
		clientClaims("7"), map[string]string{idempotencyHeader: "idem-key-0123456789"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("MountClient 不应注册 power_actions（应 404），实际 %d", rec.Code)
	}
}
