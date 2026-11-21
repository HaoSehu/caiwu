package services

// VNC 票据与 NAT 规则端点的 HTTP 层测试。
//
// 每条路由覆盖：成功 / 401（无 claims）/ 403（令牌类型错）/ 越权 404 /
// 上游故障 502 / 我方故障 500，另加本批特有的：
//
//   - VNC 响应必须带 `Cache-Control: no-store`（短期凭证不得被缓存）；
//   - 建/删 NAT 规则缺 Idempotency-Key → 422，且**优先于** body 校验；
//   - 建规则成功是 **201 + Location**；
//   - 删规则成功是 **204**（无 body）；
//   - 规则不属于该服务 → 404（不是 403，不泄露存在性）；
//   - 上游拒绝（端口冲突）→ 409。

import (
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

// vncNatFixture 是本批四个端点的测试装配。
type vncNatFixture struct {
	handler *VncNatHandler
	router  chi.Router
	repo    *memServices
	targets *stubTargets
}

// newVncNatFixture 构造「真实用例 + 真实 plugincall + 假上游」的完整装配。
func newVncNatFixture(t *testing.T, opts ...func(*Service)) *vncNatFixture {
	t.Helper()
	svc := testService(1)
	for _, o := range opts {
		o(svc)
	}
	f := &vncNatFixture{
		repo:    newMemServices(svc),
		targets: &stubTargets{},
	}
	vnc, err := NewVncTicketUseCase(&VncTicketDeps{
		Services: f.repo,
		Targets:  f.targets,
		Client:   newTestPluginClient(t),
		Clock:    fixedVncNatClock(),
	})
	if err != nil {
		t.Fatalf("构造 VNC 用例: %v", err)
	}
	nat, err := NewNatRuleUseCase(&NatRuleDeps{
		Services: f.repo,
		Targets:  f.targets,
		Client:   newTestPluginClient(t),
		Clock:    fixedVncNatClock(),
	})
	if err != nil {
		t.Fatalf("构造 NAT 用例: %v", err)
	}
	h, err := NewVncNatHandler(VncNatHandlerDeps{
		VncTicket:  vnc,
		NatRules:   nat,
		ClaimsFrom: stubClaimsFrom,
	})
	if err != nil {
		t.Fatalf("构造 handler: %v", err)
	}
	f.handler = h
	r := chi.NewRouter()
	h.MountClientVncNat(r)
	f.router = r
	return f
}

// do 发一次请求。
func (f *vncNatFixture) do(method, path, body string, claims *authz.Claims, headers map[string]string) *httptest.ResponseRecorder {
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

// idemHeader 返回带幂等键的头表。
func idemHeader() map[string]string {
	return map[string]string{"Idempotency-Key": "idem-key-0123456789"}
}

// ── 路由挂载 ───────────────────────────────────────────────────────────

// TestMountClientVncNatRegistersAllRoutes 四条路由都必须挂在约定的路径上。
func TestMountClientVncNatRegistersAllRoutes(t *testing.T) {
	f := newVncNatFixture(t)
	cases := []struct{ method, path string }{
		{http.MethodGet, "/client/services/1/vnc_ticket"},
		{http.MethodGet, "/client/services/1/nat_rules"},
		{http.MethodPost, "/client/services/1/nat_rules"},
		{http.MethodDelete, "/client/services/1/nat_rules/r1"},
	}
	for _, c := range cases {
		rec := f.do(c.method, c.path, "", nil, idemHeader())
		// 未带 claims → 401 证明路由存在（404 说明没挂上）。
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s 应已挂载（401），实际 %d", c.method, c.path, rec.Code)
		}
	}
}

// ── VNC 票据 ───────────────────────────────────────────────────────────

func TestHTTPVncTicketSuccess(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "GET", path: "/v1/hosts/9001/vnc_ticket", status: 200,
		body: `{"ticket":"tk-http","expires_in":120}`,
	})
	f := newVncNatFixture(t)
	f.targets.target = targetForStub(up)

	rec := f.do(http.MethodGet, "/client/services/1/vnc_ticket", "", clientClaims("7"), nil)
	got := decodeEnvelope[vncTicketDTO](t, rec)
	if got.Ticket != "tk-http" {
		t.Errorf("ticket = %q", got.Ticket)
	}
	if got.ExpiresAt == "" {
		t.Error("expires_at 不能为空")
	}
	// 短期凭证必须禁止缓存。
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control 应为 no-store，实际 %q", cc)
	}
}

func TestHTTPVncTicketNoClaims(t *testing.T) {
	f := newVncNatFixture(t)
	rec := f.do(http.MethodGet, "/client/services/1/vnc_ticket", "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 claims 应 401，实际 %d", rec.Code)
	}
}

func TestHTTPVncTicketWrongTokenType(t *testing.T) {
	f := newVncNatFixture(t)
	rec := f.do(http.MethodGet, "/client/services/1/vnc_ticket", "", adminClaims("1"), nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("admin 令牌访问 client 端点应 403，实际 %d", rec.Code)
	}
}

func TestHTTPVncTicketNotOwned(t *testing.T) {
	f := newVncNatFixture(t)
	rec := f.do(http.MethodGet, "/client/services/1/vnc_ticket", "", clientClaims("99"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

func TestHTTPVncTicketRepoFailure(t *testing.T) {
	f := newVncNatFixture(t)
	f.repo.getErr = errors.New("db down")
	rec := f.do(http.MethodGet, "/client/services/1/vnc_ticket", "", clientClaims("7"), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
	p := decodeProblem(t, rec)
	if p.Code != errs.CodePLTInternal {
		t.Errorf("错误码应为 PLT_INTERNAL，实际 %s", p.Code)
	}
	if p.Detail != "" {
		t.Errorf("内部错误 detail 应为空，实际 %q", p.Detail)
	}
}

// TestHTTPVncTicketStatusConflict 服务状态不允许 → 409。
func TestHTTPVncTicketStatusConflict(t *testing.T) {
	f := newVncNatFixture(t, func(s *Service) { s.Status = StatusTerminated })
	rec := f.do(http.MethodGet, "/client/services/1/vnc_ticket", "", clientClaims("7"), nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("终止态应 409，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPVncTicketUnboundService 未绑定上游 → 503。
func TestHTTPVncTicketUnboundService(t *testing.T) {
	f := newVncNatFixture(t)
	f.targets.err = ErrUpstreamNotConfigured
	rec := f.do(http.MethodGet, "/client/services/1/vnc_ticket", "", clientClaims("7"), nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("未绑定上游应 503，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPVncTicketUpstreamDown 上游 5xx → 502。
func TestHTTPVncTicketUpstreamDown(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "GET", path: "/v1/hosts/9001/vnc_ticket", status: 503, body: `{}`,
	})
	f := newVncNatFixture(t)
	f.targets.target = targetForStub(up)

	rec := f.do(http.MethodGet, "/client/services/1/vnc_ticket", "", clientClaims("7"), nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("上游不可达应 502，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// ── NAT：列表 ──────────────────────────────────────────────────────────

func TestHTTPNatListSuccess(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "GET", path: "/v1/hosts/9001/nat_rules", status: 200,
		body: `[{"id":"r1","protocol":"tcp","external_port":1000,"internal_port":80,"created_at":"2026-11-20T08:00:00Z"}]`,
	})
	f := newVncNatFixture(t)
	f.targets.target = targetForStub(up)

	rec := f.do(http.MethodGet, "/client/services/1/nat_rules", "", clientClaims("7"), nil)
	got := decodeEnvelope[[]natRuleDTO](t, rec)
	if len(got) != 1 {
		t.Fatalf("期望 1 条规则，实际 %d", len(got))
	}
	if got[0].ID != "r1" || got[0].Protocol != "tcp" {
		t.Errorf("规则字段错误: %+v", got[0])
	}
	if got[0].CreatedAt == nil || *got[0].CreatedAt == "" {
		t.Error("created_at 应被格式化")
	}
}

// TestHTTPNatListEmptyReturnsArray 空列表必须是 `[]` 而不是 `null`。
func TestHTTPNatListEmptyReturnsArray(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "GET", path: "/v1/hosts/9001/nat_rules", status: 200, body: `[]`,
	})
	f := newVncNatFixture(t)
	f.targets.target = targetForStub(up)

	rec := f.do(http.MethodGet, "/client/services/1/nat_rules", "", clientClaims("7"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Errorf("空列表应序列化为 []，实际 %s", rec.Body.String())
	}
}

func TestHTTPNatListNoClaims(t *testing.T) {
	f := newVncNatFixture(t)
	rec := f.do(http.MethodGet, "/client/services/1/nat_rules", "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 claims 应 401，实际 %d", rec.Code)
	}
}

func TestHTTPNatListWrongTokenType(t *testing.T) {
	f := newVncNatFixture(t)
	rec := f.do(http.MethodGet, "/client/services/1/nat_rules", "", adminClaims("1"), nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("admin 令牌应 403，实际 %d", rec.Code)
	}
}

func TestHTTPNatListNotOwned(t *testing.T) {
	f := newVncNatFixture(t)
	rec := f.do(http.MethodGet, "/client/services/1/nat_rules", "", clientClaims("99"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d", rec.Code)
	}
}

func TestHTTPNatListRepoFailure(t *testing.T) {
	f := newVncNatFixture(t)
	f.repo.getErr = errors.New("db down")
	rec := f.do(http.MethodGet, "/client/services/1/nat_rules", "", clientClaims("7"), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// ── NAT：创建 ──────────────────────────────────────────────────────────

func TestHTTPNatCreateSuccess(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "POST", path: "/v1/hosts/9001/nat_rules", status: 200,
		body: `{"id":"new-9","protocol":"tcp","external_port":1000,"internal_port":80}`,
	})
	f := newVncNatFixture(t)
	f.targets.target = targetForStub(up)

	body := `{"protocol":"tcp","external_port":1000,"internal_port":80}`
	rec := f.do(http.MethodPost, "/client/services/1/nat_rules", body, clientClaims("7"), idemHeader())
	if rec.Code != http.StatusCreated {
		t.Fatalf("建规则应 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/client/services/1/nat_rules/new-9" {
		t.Errorf("Location = %q", loc)
	}
	got := decodeEnvelope[natRuleDTO](t, rec)
	if got.ID != "new-9" {
		t.Errorf("id = %q", got.ID)
	}
}

func TestHTTPNatCreateNoClaims(t *testing.T) {
	f := newVncNatFixture(t)
	body := `{"protocol":"tcp","external_port":1000,"internal_port":80}`
	rec := f.do(http.MethodPost, "/client/services/1/nat_rules", body, nil, idemHeader())
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 claims 应 401，实际 %d", rec.Code)
	}
}

func TestHTTPNatCreateWrongTokenType(t *testing.T) {
	f := newVncNatFixture(t)
	body := `{"protocol":"tcp","external_port":1000,"internal_port":80}`
	rec := f.do(http.MethodPost, "/client/services/1/nat_rules", body, adminClaims("1"), idemHeader())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("admin 令牌应 403，实际 %d", rec.Code)
	}
}

func TestHTTPNatCreateNotOwned(t *testing.T) {
	f := newVncNatFixture(t)
	body := `{"protocol":"tcp","external_port":1000,"internal_port":80}`
	rec := f.do(http.MethodPost, "/client/services/1/nat_rules", body, clientClaims("99"), idemHeader())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d", rec.Code)
	}
}

func TestHTTPNatCreateRepoFailure(t *testing.T) {
	f := newVncNatFixture(t)
	f.repo.getErr = errors.New("db down")
	body := `{"protocol":"tcp","external_port":1000,"internal_port":80}`
	rec := f.do(http.MethodPost, "/client/services/1/nat_rules", body, clientClaims("7"), idemHeader())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// TestHTTPNatCreateMissingIdempotencyKey 缺幂等键 → 422，且**先于** body 校验。
func TestHTTPNatCreateMissingIdempotencyKey(t *testing.T) {
	f := newVncNatFixture(t)
	// body 故意也坏（未知字段）：仍然必须报「缺幂等键」。
	rec := f.do(http.MethodPost, "/client/services/1/nat_rules",
		`{"bogus_field":1}`, clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺幂等键应 422，实际 %d", rec.Code)
	}
	p := decodeProblem(t, rec)
	if p.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Errorf("错误码应为 PLT_IDEMPOTENCY_KEY_INVALID，实际 %s", p.Code)
	}
}

// TestHTTPNatCreateMissingRequiredFields 缺 external_port / internal_port → 422。
func TestHTTPNatCreateMissingRequiredFields(t *testing.T) {
	f := newVncNatFixture(t)
	cases := []string{
		`{"protocol":"tcp","internal_port":80}`,
		`{"protocol":"tcp","external_port":1000}`,
	}
	for _, body := range cases {
		rec := f.do(http.MethodPost, "/client/services/1/nat_rules", body, clientClaims("7"), idemHeader())
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("缺字段应 422，实际 %d（body=%s，resp=%s）", rec.Code, body, rec.Body.String())
		}
	}
}

// TestHTTPNatCreateBadProtocol 非法协议 → 422。
func TestHTTPNatCreateBadProtocol(t *testing.T) {
	f := newVncNatFixture(t)
	rec := f.do(http.MethodPost, "/client/services/1/nat_rules",
		`{"protocol":"icmp","external_port":1000,"internal_port":80}`, clientClaims("7"), idemHeader())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法协议应 422，实际 %d", rec.Code)
	}
}

// TestHTTPNatCreateUpstreamRejectedIsConflict 上游端口冲突（4xx）→ 409。
func TestHTTPNatCreateUpstreamRejectedIsConflict(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "POST", path: "/v1/hosts/9001/nat_rules", status: 409, body: `{"msg":"port in use"}`,
	})
	f := newVncNatFixture(t)
	f.targets.target = targetForStub(up)

	rec := f.do(http.MethodPost, "/client/services/1/nat_rules",
		`{"protocol":"tcp","external_port":1000,"internal_port":80}`, clientClaims("7"), idemHeader())
	if rec.Code != http.StatusConflict {
		t.Fatalf("上游拒绝应 409，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPNatCreateUpstreamDown 上游 5xx → 502。
func TestHTTPNatCreateUpstreamDown(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "POST", path: "/v1/hosts/9001/nat_rules", status: 500, body: `{}`,
	})
	f := newVncNatFixture(t)
	f.targets.target = targetForStub(up)

	rec := f.do(http.MethodPost, "/client/services/1/nat_rules",
		`{"protocol":"tcp","external_port":1000,"internal_port":80}`, clientClaims("7"), idemHeader())
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("上游不可达应 502，实际 %d", rec.Code)
	}
}

// ── NAT：删除 ──────────────────────────────────────────────────────────

func TestHTTPNatDeleteSuccess(t *testing.T) {
	up := newRouteStub(t,
		routeReply{
			method: "GET", path: "/v1/hosts/9001/nat_rules", status: 200,
			body: `[{"id":"r1","protocol":"tcp","external_port":1000,"internal_port":80}]`,
		},
		routeReply{method: "DELETE", path: "/v1/hosts/9001/nat_rules/r1", status: 204},
	)
	f := newVncNatFixture(t)
	f.targets.target = targetForStub(up)

	rec := f.do(http.MethodDelete, "/client/services/1/nat_rules/r1", "", clientClaims("7"), idemHeader())
	if rec.Code != http.StatusNoContent {
		t.Fatalf("删除应 204，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Errorf("204 不应有 body，实际 %q", rec.Body.String())
	}
}

func TestHTTPNatDeleteNoClaims(t *testing.T) {
	f := newVncNatFixture(t)
	rec := f.do(http.MethodDelete, "/client/services/1/nat_rules/r1", "", nil, idemHeader())
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 claims 应 401，实际 %d", rec.Code)
	}
}

func TestHTTPNatDeleteWrongTokenType(t *testing.T) {
	f := newVncNatFixture(t)
	rec := f.do(http.MethodDelete, "/client/services/1/nat_rules/r1", "", adminClaims("1"), idemHeader())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("admin 令牌应 403，实际 %d", rec.Code)
	}
}

// TestHTTPNatDeleteForeignRule404 规则不属于该服务 → 404。
func TestHTTPNatDeleteForeignRule404(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "GET", path: "/v1/hosts/9001/nat_rules", status: 200,
		body: `[{"id":"mine","protocol":"tcp","external_port":1000,"internal_port":80}]`,
	})
	f := newVncNatFixture(t)
	f.targets.target = targetForStub(up)

	rec := f.do(http.MethodDelete, "/client/services/1/nat_rules/theirs", "", clientClaims("7"), idemHeader())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权删除应 404，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if n := up.countPath("DELETE", "/v1/hosts/9001/nat_rules/theirs"); n != 0 {
		t.Fatalf("越权删除不得打到上游，实际 %d 次", n)
	}
}

func TestHTTPNatDeleteRepoFailure(t *testing.T) {
	f := newVncNatFixture(t)
	f.repo.getErr = errors.New("db down")
	rec := f.do(http.MethodDelete, "/client/services/1/nat_rules/r1", "", clientClaims("7"), idemHeader())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// TestHTTPNatDeleteMissingIdempotencyKey 缺幂等键 → 422。
func TestHTTPNatDeleteMissingIdempotencyKey(t *testing.T) {
	f := newVncNatFixture(t)
	rec := f.do(http.MethodDelete, "/client/services/1/nat_rules/r1", "", clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺幂等键应 422，实际 %d", rec.Code)
	}
	p := decodeProblem(t, rec)
	if p.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Errorf("错误码应为 PLT_IDEMPOTENCY_KEY_INVALID，实际 %s", p.Code)
	}
}

// TestHTTPNatDeleteListUpstreamDown 拉列表失败 → 502（且不发 DELETE）。
func TestHTTPNatDeleteListUpstreamDown(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "GET", path: "/v1/hosts/9001/nat_rules", status: 500, body: `{}`,
	})
	f := newVncNatFixture(t)
	f.targets.target = targetForStub(up)

	rec := f.do(http.MethodDelete, "/client/services/1/nat_rules/r1", "", clientClaims("7"), idemHeader())
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("列表拉不到应 502，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if n := up.countPath("DELETE", "/v1/hosts/9001/nat_rules/r1"); n != 0 {
		t.Fatalf("列表失败后不得删除，实际 %d 次", n)
	}
}

// TestHTTPNatDeleteUnboundService 未绑定上游 → 503。
func TestHTTPNatDeleteUnboundService(t *testing.T) {
	f := newVncNatFixture(t)
	f.targets.err = ErrUpstreamNotConfigured
	rec := f.do(http.MethodDelete, "/client/services/1/nat_rules/r1", "", clientClaims("7"), idemHeader())
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("未绑定上游应 503，实际 %d", rec.Code)
	}
}

// TestHTTPNatDeleteCredentialUnavailable 凭据取不到 → 500（我方配置问题）。
func TestHTTPNatDeleteCredentialUnavailable(t *testing.T) {
	f := newVncNatFixture(t)
	f.targets.err = plugincall.ErrCredentialUnavailable
	rec := f.do(http.MethodDelete, "/client/services/1/nat_rules/r1", "", clientClaims("7"), idemHeader())
	// ErrCredentialUnavailable 不是 ErrUpstreamNotConfigured，也不在 plugincall 的
	// 4xx/5xx 分支：落进 translateErr 的默认分支 → 500。
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("凭据不可用应 500，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}
