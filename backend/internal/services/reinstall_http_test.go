package services

// 重装系统两个端点的 HTTP 层测试。
//
// 四类必测路径（成功 / 401 / 403 / 越权 404 / 500）逐条覆盖，另加本批特有的：
//
//   - 缺 Idempotency-Key → 422（且**先于** body 校验）；
//   - 上游未配置 → 503；上游不可达 → 502；上游拒绝 → 422；
//   - 非运行中状态 → 409；
//   - `root_password` / `ssh_key_id` → 422（显式拒绝而不是静默丢弃）；
//   - 列表里 `version` / `arch` 缺省时不输出空串。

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

// reinstallFixture 是本批两个端点的测试装配。
type reinstallFixture struct {
	handler   *ReinstallHandler
	router    chi.Router
	repo      *memServices
	rec       *stubRecorder
	targets   *stubTargets
	options   *ReinstallOptionsUseCase
	reinstall *ReinstallUseCase
}

// newReinstallFixture 构造「真实用例 + 真实 plugincall + 假上游」的完整装配。
func newReinstallFixture(t *testing.T, opts ...func(*ReinstallDeps)) *reinstallFixture {
	t.Helper()
	f := &reinstallFixture{
		repo:    newMemServices(testService(1)),
		rec:     &stubRecorder{},
		targets: &stubTargets{},
	}
	deps := &ReinstallDeps{
		Services: f.repo,
		Targets:  f.targets,
		Recorder: f.rec,
		Client:   newTestPluginClient(t),
		Guard:    NewMemoryActionGuard(fixedClock()),
		Clock:    fixedClock(),
	}
	for _, o := range opts {
		o(deps)
	}

	opts_uc, err := NewReinstallOptionsUseCase(&ReinstallOptionsDeps{
		Services: deps.Services,
		Targets:  deps.Targets,
		Client:   deps.Client,
		Clock:    deps.Clock,
	})
	if err != nil {
		t.Fatalf("构造列表用例: %v", err)
	}
	reinstall, err := NewReinstallUseCase(deps)
	if err != nil {
		t.Fatalf("构造重装用例: %v", err)
	}
	h, err := NewReinstallHandler(ReinstallHandlerDeps{
		Options:    opts_uc,
		Reinstall:  reinstall,
		ClaimsFrom: stubClaimsFrom,
	})
	if err != nil {
		t.Fatalf("构造 handler: %v", err)
	}
	f.handler = h
	f.options = opts_uc
	f.reinstall = reinstall
	r := chi.NewRouter()
	h.MountClientReinstall(r)
	f.router = r
	return f
}

// do 发一次请求。
func (f *reinstallFixture) do(method, path, body string, claims *authz.Claims, headers map[string]string) *httptest.ResponseRecorder {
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

// idem 是合法的幂等键请求头。
func idem() map[string]string {
	return map[string]string{idempotencyHeader: "idem-key-0123456789"}
}

// ── 端点挂载与构造器 ───────────────────────────────────────────────────

// TestMountClientReinstallRegistersBothRoutes 两条路由都必须挂在约定的路径上。
func TestMountClientReinstallRegistersBothRoutes(t *testing.T) {
	f := newReinstallFixture(t)
	rec := f.do(http.MethodGet, "/client/services/1/reinstall_options", "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("reinstall_options 应已挂载（401），实际 %d", rec.Code)
	}
	rec = f.do(http.MethodPost, "/client/services/1/reinstallations", `{"image_id":"101"}`, nil, idem())
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("reinstallations 应已挂载（401），实际 %d", rec.Code)
	}
}

// TestNewReinstallHandlerRejectsNilDeps fail-closed。
func TestNewReinstallHandlerRejectsNilDeps(t *testing.T) {
	if _, err := NewReinstallHandler(ReinstallHandlerDeps{}); err == nil {
		t.Fatalf("全 nil 依赖必须拒绝")
	}
	f := newReinstallFixture(t)
	cases := map[string]ReinstallHandlerDeps{
		"options":    {Reinstall: f.reinstall, ClaimsFrom: stubClaimsFrom},
		"reinstall":  {Options: f.options, ClaimsFrom: stubClaimsFrom},
		"claimsFrom": {Options: f.options, Reinstall: f.reinstall},
	}
	for name, deps := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := NewReinstallHandler(deps); err == nil {
				t.Fatalf("缺 %s 必须拒绝", name)
			}
		})
	}
}

// TestReinstallRoutesNotWiredIntoMountClient 断言本批路由**没有**混进 MountClient。
//
// 混进去会让 `verifyRouteTable` 在启动期 panic（表里没有这两条），
// 而那条失败只有在完整装配时才会暴露。这条用例把它提前到单测。
func TestReinstallRoutesNotWiredIntoMountClient(t *testing.T) {
	f := newFixture(t) // 旧的 Handler，只挂既有路由
	rec := f.do(http.MethodGet, "/client/services/1/reinstall_options", "", clientClaims("7"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("MountClient 不应注册 reinstall_options（应 404），实际 %d", rec.Code)
	}
}

// ── 镜像列表 ───────────────────────────────────────────────────────────

// TestHTTPReinstallOptionsSuccess 200 + 数组 + 缺省字段不输出空串。
func TestHTTPReinstallOptionsSuccess(t *testing.T) {
	up := newReinstallUpstream(t, http.StatusOK, `{"data":{"os":[
		{"os_id":"101","name":"CentOS 7.9","group_name":"Linux","version":"7.9","arch":"x86_64"},
		{"os_id":"202","name":"Windows Server 2022","group_name":"Windows"}
	]}}`)
	f := newReinstallFixture(t)
	f.targets.target = targetForReinstallUpstream(up)

	rec := f.do(http.MethodGet, "/client/services/1/reinstall_options", "", clientClaims("7"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应为 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	got := decodeEnvelope[[]osImageDTO](t, rec)
	if len(got) != 2 {
		t.Fatalf("应返回 2 个镜像，实际 %d", len(got))
	}
	if got[0].Family != OSFamilyLinux || got[0].Version != "7.9" || got[0].Arch != OSArchX8664 {
		t.Fatalf("首项字段不符: %+v", got[0])
	}
	// 缺省字段用 omitempty：不得出现 `"version":""`。
	if strings.Contains(rec.Body.String(), `"version":""`) {
		t.Fatalf("缺省 version 不应输出空串: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"arch":""`) {
		t.Fatalf("缺省 arch 不应输出空串: %s", rec.Body.String())
	}
}

// TestHTTPReinstallOptionsUnauthorized 无 claims → 401。
func TestHTTPReinstallOptionsUnauthorized(t *testing.T) {
	f := newReinstallFixture(t)
	rec := f.do(http.MethodGet, "/client/services/1/reinstall_options", "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应为 401，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodeIDNUnauthenticated {
		t.Fatalf("错误码应为 %s，实际 %s", errs.CodeIDNUnauthenticated, p.Code)
	}
}

// TestHTTPReinstallOptionsWrongTokenType 管理端令牌 → 403。
func TestHTTPReinstallOptionsWrongTokenType(t *testing.T) {
	f := newReinstallFixture(t)
	rec := f.do(http.MethodGet, "/client/services/1/reinstall_options", "", adminClaims("9"), nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("应为 403，实际 %d", rec.Code)
	}
}

// TestHTTPReinstallOptionsOtherUserIs404 越权 → 404（不是 403，避免泄露存在性）。
func TestHTTPReinstallOptionsOtherUserIs404(t *testing.T) {
	f := newReinstallFixture(t)
	f.targets.target = targetForReinstallUpstream(newReinstallUpstream(t, http.StatusOK, `{"os":[]}`))
	rec := f.do(http.MethodGet, "/client/services/1/reinstall_options", "", clientClaims("999"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("应为 404，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTNotFound {
		t.Fatalf("错误码应为 PLT_NOT_FOUND，实际 %s", p.Code)
	}
}

// TestHTTPReinstallOptionsUpstreamNotConfigured 未配置 → 503。
func TestHTTPReinstallOptionsUpstreamNotConfigured(t *testing.T) {
	f := newReinstallFixture(t, func(d *ReinstallDeps) {
		d.Targets = &stubTargets{err: ErrUpstreamNotConfigured}
	})
	rec := f.do(http.MethodGet, "/client/services/1/reinstall_options", "", clientClaims("7"), nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("应为 503，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); p.Code != CodeSVCUpstreamNotConfigured {
		t.Fatalf("错误码应为 %s，实际 %s", CodeSVCUpstreamNotConfigured, p.Code)
	}
}

// TestHTTPReinstallOptionsUpstreamUnavailable 5xx → 502。
func TestHTTPReinstallOptionsUpstreamUnavailable(t *testing.T) {
	up := newReinstallUpstream(t, http.StatusInternalServerError, `{"code":1}`)
	f := newReinstallFixture(t)
	f.targets.target = targetForReinstallUpstream(up)
	rec := f.do(http.MethodGet, "/client/services/1/reinstall_options", "", clientClaims("7"), nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("应为 502，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); p.Code != CodeSVCUpstreamUnavailable {
		t.Fatalf("错误码应为 %s，实际 %s", CodeSVCUpstreamUnavailable, p.Code)
	}
}

// TestHTTPReinstallOptionsStoreError500 仓储故障 → 500 且 detail 不外泄。
func TestHTTPReinstallOptionsStoreError500(t *testing.T) {
	f := newReinstallFixture(t, func(d *ReinstallDeps) {
		repo := newMemServices(testService(1))
		repo.getErr = errors.New("db down")
		d.Services = repo
	})
	rec := f.do(http.MethodGet, "/client/services/1/reinstall_options", "", clientClaims("7"), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应为 500，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Detail != "" {
		t.Fatalf("500 不得外泄内部细节，实际 %q", p.Detail)
	}
}

// ── 执行重装 ───────────────────────────────────────────────────────────

// TestHTTPReinstallSuccess 202 + 受理回执。
func TestHTTPReinstallSuccess(t *testing.T) {
	up := newReinstallUpstream(t, http.StatusOK, `{"code":0,"msg":"ok"}`)
	f := newReinstallFixture(t)
	f.targets.target = targetForReinstallUpstream(up)

	rec := f.do(http.MethodPost, "/client/services/1/reinstallations",
		`{"image_id":"101"}`, clientClaims("7"), idem())
	if rec.Code != http.StatusAccepted {
		t.Fatalf("应为 202，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	got := decodeEnvelope[serviceOperationDTO](t, rec)
	if got.Status != "pending" || got.Action != "reinstall" || got.Actor != "client" {
		t.Fatalf("回执字段不符: %+v", got)
	}
	if got.ID == "" {
		t.Fatalf("回执必须带 id")
	}
	if up.gotPath != "/v1/hosts/9001/module/reinstall" {
		t.Fatalf("上游路径不符: %s", up.gotPath)
	}
	if len(up.gotKeys) != 1 || up.gotKeys[0] != "idem-key-0123456789" {
		t.Fatalf("上游必须收到幂等键，实际 %v", up.gotKeys)
	}
}

// TestHTTPReinstallUnauthorized 无 claims → 401。
func TestHTTPReinstallUnauthorized(t *testing.T) {
	f := newReinstallFixture(t)
	rec := f.do(http.MethodPost, "/client/services/1/reinstallations",
		`{"image_id":"101"}`, nil, idem())
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应为 401，实际 %d", rec.Code)
	}
}

// TestHTTPReinstallWrongTokenType 管理端令牌 → 403。
func TestHTTPReinstallWrongTokenType(t *testing.T) {
	f := newReinstallFixture(t)
	rec := f.do(http.MethodPost, "/client/services/1/reinstallations",
		`{"image_id":"101"}`, adminClaims("9"), idem())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("应为 403，实际 %d", rec.Code)
	}
}

// TestHTTPReinstallOtherUserIs404 越权 → 404。
func TestHTTPReinstallOtherUserIs404(t *testing.T) {
	f := newReinstallFixture(t)
	f.targets.target = targetForReinstallUpstream(newReinstallUpstream(t, http.StatusOK, `{"code":0}`))
	rec := f.do(http.MethodPost, "/client/services/1/reinstallations",
		`{"image_id":"101"}`, clientClaims("999"), idem())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("应为 404，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPReinstallBadID 非数字服务 ID → 422。
func TestHTTPReinstallBadID(t *testing.T) {
	f := newReinstallFixture(t)
	rec := f.do(http.MethodPost, "/client/services/abc/reinstallations",
		`{"image_id":"101"}`, clientClaims("7"), idem())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应为 422，实际 %d", rec.Code)
	}
}

// TestHTTPReinstallMissingImageID 缺 image_id → 422。
func TestHTTPReinstallMissingImageID(t *testing.T) {
	f := newReinstallFixture(t)
	rec := f.do(http.MethodPost, "/client/services/1/reinstallations",
		`{}`, clientClaims("7"), idem())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应为 422，实际 %d", rec.Code)
	}
}

// TestHTTPReinstallMissingIdempotencyKey 缺键 → 422。
func TestHTTPReinstallMissingIdempotencyKey(t *testing.T) {
	f := newReinstallFixture(t)
	rec := f.do(http.MethodPost, "/client/services/1/reinstallations",
		`{"image_id":"101"}`, clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺幂等键应 422，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Fatalf("错误码应为 %s，实际 %s", errs.CodePLTIdempotencyKeyInvalid, p.Code)
	}
}

// TestHTTPReinstallIdempotencyKeyCheckedBeforeBody 缺键优先于 body 校验。
func TestHTTPReinstallIdempotencyKeyCheckedBeforeBody(t *testing.T) {
	f := newReinstallFixture(t)
	rec := f.do(http.MethodPost, "/client/services/1/reinstallations",
		`{"image_id":123}`, clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应为 422，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Fatalf("应报缺幂等键而不是 body 解析错误，实际 %s", p.Code)
	}
}

// TestHTTPReinstallMalformedBody body 不是合法 JSON → 422。
func TestHTTPReinstallMalformedBody(t *testing.T) {
	f := newReinstallFixture(t)
	rec := f.do(http.MethodPost, "/client/services/1/reinstallations",
		`{"image_id":`, clientClaims("7"), idem())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应为 422，实际 %d", rec.Code)
	}
}

// TestHTTPReinstallRejectsRootPassword root_password → 422（显式拒绝）。
func TestHTTPReinstallRejectsRootPassword(t *testing.T) {
	f := newReinstallFixture(t)
	up := newReinstallUpstream(t, http.StatusOK, `{"code":0}`)
	f.targets.target = targetForReinstallUpstream(up)

	rec := f.do(http.MethodPost, "/client/services/1/reinstallations",
		`{"image_id":"101","root_password":"S3cret-Pass"}`, clientClaims("7"), idem())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应为 422，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if up.calls != 0 {
		t.Fatalf("被拒绝的请求不得触达上游，实际 %d 次", up.calls)
	}
	if strings.Contains(rec.Body.String(), "S3cret-Pass") {
		t.Fatalf("响应不得回显密码: %s", rec.Body.String())
	}
}

// TestHTTPReinstallRejectsSSHKeyID ssh_key_id → 422（显式拒绝）。
func TestHTTPReinstallRejectsSSHKeyID(t *testing.T) {
	f := newReinstallFixture(t)
	f.targets.target = targetForReinstallUpstream(newReinstallUpstream(t, http.StatusOK, `{"code":0}`))
	rec := f.do(http.MethodPost, "/client/services/1/reinstallations",
		`{"image_id":"101","ssh_key_id":"k-1"}`, clientClaims("7"), idem())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应为 422，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPReinstallAllowsNullSSHKeyID 显式 null 的 ssh_key_id 视为「不指定」。
func TestHTTPReinstallAllowsNullSSHKeyID(t *testing.T) {
	f := newReinstallFixture(t)
	f.targets.target = targetForReinstallUpstream(newReinstallUpstream(t, http.StatusOK, `{"code":0}`))
	rec := f.do(http.MethodPost, "/client/services/1/reinstallations",
		`{"image_id":"101","ssh_key_id":null}`, clientClaims("7"), idem())
	if rec.Code != http.StatusAccepted {
		t.Fatalf("应为 202，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPReinstallStateConflict 非运行中 → 409。
func TestHTTPReinstallStateConflict(t *testing.T) {
	for _, st := range []ServiceStatus{StatusSuspended, StatusTerminated, StatusProvisioning, StatusFailed} {
		t.Run(string(st), func(t *testing.T) {
			svc := testService(1)
			svc.Status = st
			f := newReinstallFixture(t, func(d *ReinstallDeps) {
				d.Services = newMemServices(svc)
			})
			f.targets.target = targetForReinstallUpstream(newReinstallUpstream(t, http.StatusOK, `{"code":0}`))
			rec := f.do(http.MethodPost, "/client/services/1/reinstallations",
				`{"image_id":"101"}`, clientClaims("7"), idem())
			if rec.Code != http.StatusConflict {
				t.Fatalf("%s 下应为 409，实际 %d（body=%s）", st, rec.Code, rec.Body.String())
			}
		})
	}
}

// TestHTTPReinstallConcurrentIs409 同服务并发动作 → 409。
func TestHTTPReinstallConcurrentIs409(t *testing.T) {
	f := newReinstallFixture(t)
	f.targets.target = targetForReinstallUpstream(newReinstallUpstream(t, http.StatusOK, `{"code":0}`))
	guard := f.reinstall.guard
	release, ok, err := guard.Acquire(context.Background(), 1, 60*1e9)
	if err != nil || !ok {
		t.Fatalf("占用失败: %v %v", ok, err)
	}
	defer release()

	rec := f.do(http.MethodPost, "/client/services/1/reinstallations",
		`{"image_id":"101"}`, clientClaims("7"), idem())
	if rec.Code != http.StatusConflict {
		t.Fatalf("应为 409，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPReinstallUpstreamNotConfigured 未配置 → 503。
func TestHTTPReinstallUpstreamNotConfigured(t *testing.T) {
	f := newReinstallFixture(t, func(d *ReinstallDeps) {
		d.Targets = &stubTargets{err: ErrUpstreamNotConfigured}
	})
	rec := f.do(http.MethodPost, "/client/services/1/reinstallations",
		`{"image_id":"101"}`, clientClaims("7"), idem())
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("应为 503，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); p.Code != CodeSVCUpstreamNotConfigured {
		t.Fatalf("错误码应为 %s，实际 %s", CodeSVCUpstreamNotConfigured, p.Code)
	}
}

// TestHTTPReinstallUpstreamUnavailable 5xx → 502。
func TestHTTPReinstallUpstreamUnavailable(t *testing.T) {
	f := newReinstallFixture(t)
	f.targets.target = targetForReinstallUpstream(newReinstallUpstream(t, http.StatusInternalServerError, `{"code":1}`))
	rec := f.do(http.MethodPost, "/client/services/1/reinstallations",
		`{"image_id":"101"}`, clientClaims("7"), idem())
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("应为 502，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); p.Code != CodeSVCUpstreamUnavailable {
		t.Fatalf("错误码应为 %s，实际 %s", CodeSVCUpstreamUnavailable, p.Code)
	}
}

// TestHTTPReinstallUpstreamRejected 4xx → 422。
func TestHTTPReinstallUpstreamRejected(t *testing.T) {
	f := newReinstallFixture(t)
	f.targets.target = targetForReinstallUpstream(newReinstallUpstream(t, http.StatusBadRequest, `{"code":1}`))
	rec := f.do(http.MethodPost, "/client/services/1/reinstallations",
		`{"image_id":"101"}`, clientClaims("7"), idem())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应为 422，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPReinstallCredentialUnavailable500 凭据解密失败 → 500（我方配置问题）。
func TestHTTPReinstallCredentialUnavailable500(t *testing.T) {
	f := newReinstallFixture(t, func(d *ReinstallDeps) {
		d.Targets = &stubTargets{err: plugincall.ErrCredentialUnavailable}
	})
	rec := f.do(http.MethodPost, "/client/services/1/reinstallations",
		`{"image_id":"101"}`, clientClaims("7"), idem())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应为 500，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPReinstallStoreError500 仓储故障 → 500 且 detail 不外泄。
func TestHTTPReinstallStoreError500(t *testing.T) {
	f := newReinstallFixture(t, func(d *ReinstallDeps) {
		repo := newMemServices(testService(1))
		repo.getErr = errors.New("db down")
		d.Services = repo
	})
	rec := f.do(http.MethodPost, "/client/services/1/reinstallations",
		`{"image_id":"101"}`, clientClaims("7"), idem())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应为 500，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Detail != "" {
		t.Fatalf("500 不得外泄内部细节，实际 %q", p.Detail)
	}
}
