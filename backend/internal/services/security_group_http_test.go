package services

// 安全组与规则端点的 HTTP 层测试。
//
// 每条路由至少覆盖：成功 / 401（无 claims）/ 403（令牌类型错）/ 越权 404 /
// 仓储故障 500，另加本批特有的：
//
//   - 变更类缺 Idempotency-Key → 422（且先于 body 解析）；
//   - 上游未配置 → 503；上游不可达 → 502；上游拒绝 → 409；
//   - 组不属于该服务 → 404（与「不存在」同形）；
//   - 列表端点返回**数组本身**（`data` 是数组，不是 `{data:...}` 再套一层）。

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

// sgFixture 是本批五个端点的测试装配。
type sgFixture struct {
	handler *SecurityGroupHandler
	router  chi.Router
	repo    *memServices
	rec     *stubRecorder
	targets *stubTargets
	up      *sgUpstream
}

// newSGFixture 构造「真实用例 + 真实 plugincall + 假上游」的完整装配。
func newSGFixture(t *testing.T, routes map[string]sgRoute, opts ...func(*SecurityGroupDeps)) *sgFixture {
	t.Helper()
	f := &sgFixture{
		repo:    newMemServices(testService(1)),
		rec:     &stubRecorder{},
		targets: &stubTargets{},
		up:      newSGUpstream(t, routes),
	}
	f.targets.target = &UpstreamTarget{
		Config:      &plugincall.PluginConfig{ID: 11, Key: "zjmf", BaseURL: f.up.URL},
		HostID:      "9001",
		ProviderKey: "zjmf",
	}
	deps := &SecurityGroupDeps{
		Services: f.repo,
		Targets:  f.targets,
		Recorder: f.rec,
		Client:   newTestPluginClient(t),
		Clock:    fixedClock(),
	}
	for _, o := range opts {
		o(deps)
	}
	uc, err := NewSecurityGroupUseCase(deps)
	if err != nil {
		t.Fatalf("构造安全组用例: %v", err)
	}
	h, err := NewSecurityGroupHandler(SecurityGroupHandlerDeps{
		SecurityGroups: uc,
		ClaimsFrom:     stubClaimsFrom,
	})
	if err != nil {
		t.Fatalf("构造 handler: %v", err)
	}
	f.handler = h
	r := chi.NewRouter()
	h.MountClientSecurityGroup(r)
	f.router = r
	return f
}

// do 发一次请求。
func (f *sgFixture) do(method, path, body string, claims *authz.Claims, headers map[string]string) *httptest.ResponseRecorder {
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

// idemHeaders 返回带幂等键的请求头。
func idemHeaders() map[string]string {
	return map[string]string{"Idempotency-Key": "idem-key-0000001"}
}

// sgGroupListRoutes 是「列表 + 归属校验」都会用到的路由集合。
func sgGroupListRoutes(extra map[string]sgRoute) map[string]sgRoute {
	out := map[string]sgRoute{
		"GET /v1/hosts/9001/security_groups": {200, sgGroupsBody},
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// ── 挂载 ───────────────────────────────────────────────────────────────

// TestMountClientSecurityGroupRegistersFiveRoutes 五条路由都必须挂上。
// 未带 claims 时应是 401（证明路由存在，而不是 404）。
func TestMountClientSecurityGroupRegistersFiveRoutes(t *testing.T) {
	f := newSGFixture(t, nil)
	cases := []struct{ method, path, body string }{
		{http.MethodGet, "/client/services/1/security_groups", ""},
		{http.MethodPost, "/client/services/1/security_groups", `{"name":"x"}`},
		{http.MethodPost, "/client/services/1/security_groups/g1/apply", ""},
		{http.MethodGet, "/client/services/1/security_groups/g1/rules", ""},
		{http.MethodPost, "/client/services/1/security_groups/g1/rules", `{}`},
	}
	for _, c := range cases {
		rec := f.do(c.method, c.path, c.body, nil, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s 应已挂载（401），实际 %d", c.method, c.path, rec.Code)
		}
	}
}

// TestNewSecurityGroupHandlerRejectsNilDeps 装配缺失必须在构造期暴露。
func TestNewSecurityGroupHandlerRejectsNilDeps(t *testing.T) {
	f := newSGFixture(t, nil)
	if _, err := NewSecurityGroupHandler(SecurityGroupHandlerDeps{ClaimsFrom: stubClaimsFrom}); err == nil {
		t.Error("缺 SecurityGroups 应拒绝构造")
	}
	if _, err := NewSecurityGroupHandler(SecurityGroupHandlerDeps{
		SecurityGroups: f.handler.groups,
	}); err == nil {
		t.Error("缺 ClaimsFrom 应拒绝构造")
	}
}

// ── 列表 ───────────────────────────────────────────────────────────────

// TestHTTPListSecurityGroupsSuccess data 必须是数组（不是 {data:{data:...}}）。
func TestHTTPListSecurityGroupsSuccess(t *testing.T) {
	f := newSGFixture(t, sgGroupListRoutes(nil))
	rec := f.do(http.MethodGet, "/client/services/1/security_groups", "", clientClaims("7"), nil)
	got := decodeEnvelope[[]securityGroupDTO](t, rec)
	if len(got) != 2 {
		t.Fatalf("应有 2 个组，实际 %+v", got)
	}
	if got[0].ID != "g2" || !got[0].Applied {
		t.Errorf("已应用的组应排最前，实际 %+v", got[0])
	}
}

// TestHTTPListSecurityGroupsUnauthorized 无 claims → 401。
func TestHTTPListSecurityGroupsUnauthorized(t *testing.T) {
	f := newSGFixture(t, nil)
	rec := f.do(http.MethodGet, "/client/services/1/security_groups", "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应 401，实际 %d", rec.Code)
	}
}

// TestHTTPListSecurityGroupsWrongTokenType admin 令牌访问 client 端点 → 403。
func TestHTTPListSecurityGroupsWrongTokenType(t *testing.T) {
	f := newSGFixture(t, nil)
	rec := f.do(http.MethodGet, "/client/services/1/security_groups", "", adminClaims("1"), nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("应 403，实际 %d", rec.Code)
	}
}

// TestHTTPListSecurityGroupsOtherUserIs404 越权 → 404（不是 403）。
func TestHTTPListSecurityGroupsOtherUserIs404(t *testing.T) {
	f := newSGFixture(t, nil)
	rec := f.do(http.MethodGet, "/client/services/1/security_groups", "", clientClaims("99"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPListSecurityGroupsRepoFailure 仓储故障 → 500 且 detail 不外泄。
func TestHTTPListSecurityGroupsRepoFailure(t *testing.T) {
	f := newSGFixture(t, nil)
	f.repo.getErr = errTestDBDown
	rec := f.do(http.MethodGet, "/client/services/1/security_groups", "", clientClaims("7"), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d", rec.Code)
	}
	p := decodeProblem(t, rec)
	if p.Code != errs.CodePLTInternal || p.Detail != "" {
		t.Errorf("内部错误应 PLT_INTERNAL 且 detail 为空，实际 %+v", p)
	}
}

// TestHTTPListSecurityGroupsBadID 非法 ID → 422。
func TestHTTPListSecurityGroupsBadID(t *testing.T) {
	f := newSGFixture(t, nil)
	rec := f.do(http.MethodGet, "/client/services/abc/security_groups", "", clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d", rec.Code)
	}
}

// TestHTTPListSecurityGroupsUpstreamNotConfigured 无上游目标 → 503。
func TestHTTPListSecurityGroupsUpstreamNotConfigured(t *testing.T) {
	f := newSGFixture(t, nil, func(d *SecurityGroupDeps) {
		d.Targets = &stubTargets{err: ErrUpstreamNotConfigured}
	})
	rec := f.do(http.MethodGet, "/client/services/1/security_groups", "", clientClaims("7"), nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("应 503，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); p.Code != CodeSVCUpstreamNotConfigured {
		t.Errorf("错误码应为 %s，实际 %s", CodeSVCUpstreamNotConfigured, p.Code)
	}
}

// TestHTTPListSecurityGroupsUpstreamUnavailable 上游 5xx → 502。
func TestHTTPListSecurityGroupsUpstreamUnavailable(t *testing.T) {
	f := newSGFixture(t, map[string]sgRoute{
		"GET /v1/hosts/9001/security_groups": {500, `{"message":"boom"}`},
	})
	rec := f.do(http.MethodGet, "/client/services/1/security_groups", "", clientClaims("7"), nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("应 502，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Code != CodeSVCUpstreamUnavailable {
		t.Errorf("错误码应为 %s，实际 %s", CodeSVCUpstreamUnavailable, p.Code)
	}
}

// ── 建组 ───────────────────────────────────────────────────────────────

// TestHTTPCreateSecurityGroupSuccess 201 + Location + 响应体。
func TestHTTPCreateSecurityGroupSuccess(t *testing.T) {
	f := newSGFixture(t, map[string]sgRoute{
		"POST /v1/hosts/9001/security_groups": {201, `{"data":{"id":"g9","name":"web"}}`},
	})
	rec := f.do(http.MethodPost, "/client/services/1/security_groups", `{"name":"web","description":"x"}`,
		clientClaims("7"), idemHeaders())
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.HasSuffix(loc, "/security_groups/g9") {
		t.Errorf("Location 错误: %q", loc)
	}
	got := decodeEnvelope[securityGroupDTO](t, rec)
	if got.ID != "g9" || got.Name != "web" {
		t.Errorf("响应体错误: %+v", got)
	}
}

// TestHTTPCreateSecurityGroupMissingKey 缺幂等键 → 422，且 body 也坏时仍报缺键。
func TestHTTPCreateSecurityGroupMissingKey(t *testing.T) {
	f := newSGFixture(t, nil)
	rec := f.do(http.MethodPost, "/client/services/1/security_groups", `{"name":"web"}`,
		clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Errorf("错误码应为 PLT_IDEMPOTENCY_KEY_INVALID，实际 %s", p.Code)
	}

	// 缺键先于 body 解析：body 里是未知字段时，错误码仍是「缺键」。
	rec = f.do(http.MethodPost, "/client/services/1/security_groups", `{"nmae":"typo"}`,
		clientClaims("7"), nil)
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Errorf("缺键应先于 body 校验，实际 %s", p.Code)
	}
}

// TestHTTPCreateSecurityGroupRejectsUnknownField 未知字段 → 422。
func TestHTTPCreateSecurityGroupRejectsUnknownField(t *testing.T) {
	f := newSGFixture(t, nil)
	//nolint:misspell // 字段名是本用例要验证的「拼错即拒绝」输入
	rec := f.do(http.MethodPost, "/client/services/1/security_groups", `{"nmae":"x"}`,
		clientClaims("7"), idemHeaders())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("未知字段应 422，实际 %d", rec.Code)
	}
}

// TestHTTPCreateSecurityGroupUpstreamRejected 上游 409 → 409。
func TestHTTPCreateSecurityGroupUpstreamRejected(t *testing.T) {
	f := newSGFixture(t, map[string]sgRoute{
		"POST /v1/hosts/9001/security_groups": {409, `{"message":"duplicate name"}`},
	})
	rec := f.do(http.MethodPost, "/client/services/1/security_groups", `{"name":"web"}`,
		clientClaims("7"), idemHeaders())
	if rec.Code != http.StatusConflict {
		t.Fatalf("应 409，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPCreateSecurityGroupOtherUserIs404 越权 → 404 且不触达上游。
func TestHTTPCreateSecurityGroupOtherUserIs404(t *testing.T) {
	f := newSGFixture(t, nil)
	rec := f.do(http.MethodPost, "/client/services/1/security_groups", `{"name":"web"}`,
		clientClaims("99"), idemHeaders())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d", rec.Code)
	}
	if f.up.callCount() != 0 {
		t.Errorf("越权不应触达上游，实际 %v", f.up.callSnapshot())
	}
}

// TestHTTPCreateSecurityGroupUnauthorized / WrongToken / RepoFailure 三条基础路径。
func TestHTTPCreateSecurityGroupBasePaths(t *testing.T) {
	f := newSGFixture(t, nil)
	if rec := f.do(http.MethodPost, "/client/services/1/security_groups", `{"name":"web"}`, nil, idemHeaders()); rec.Code != http.StatusUnauthorized {
		t.Errorf("无 claims 应 401，实际 %d", rec.Code)
	}
	if rec := f.do(http.MethodPost, "/client/services/1/security_groups", `{"name":"web"}`, adminClaims("1"), idemHeaders()); rec.Code != http.StatusForbidden {
		t.Errorf("admin 令牌应 403，实际 %d", rec.Code)
	}
	f.repo.getErr = errTestDBDown
	if rec := f.do(http.MethodPost, "/client/services/1/security_groups", `{"name":"web"}`, clientClaims("7"), idemHeaders()); rec.Code != http.StatusInternalServerError {
		t.Errorf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// ── 应用 ───────────────────────────────────────────────────────────────

// TestHTTPApplySecurityGroupSuccess 202 + ServiceOperation（status=pending）。
func TestHTTPApplySecurityGroupSuccess(t *testing.T) {
	f := newSGFixture(t, sgGroupListRoutes(map[string]sgRoute{
		"POST /v1/hosts/9001/security_groups/g2/apply": {202, `{"code":0}`},
	}))
	rec := f.do(http.MethodPost, "/client/services/1/security_groups/g2/apply", "",
		clientClaims("7"), idemHeaders())
	if rec.Code != http.StatusAccepted {
		t.Fatalf("应 202，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	got := decodeEnvelope[serviceOperationDTO](t, rec)
	if got.Status != "pending" || got.Action != "security_group.apply" {
		t.Errorf("回执错误: %+v", got)
	}
	if got.Actor != "client" {
		t.Errorf("actor 应为 client，实际 %q", got.Actor)
	}
	if got.ID == "" || got.ID == "0" {
		t.Errorf("id 应为非零字符串，实际 %q", got.ID)
	}
}

// TestHTTPApplySecurityGroupForeignGroupIs404 组不属于该服务 → 404 且不调 apply。
func TestHTTPApplySecurityGroupForeignGroupIs404(t *testing.T) {
	f := newSGFixture(t, sgGroupListRoutes(nil))
	rec := f.do(http.MethodPost, "/client/services/1/security_groups/not-mine/apply", "",
		clientClaims("7"), idemHeaders())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("应 404，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if f.up.sawCall("POST /v1/hosts/9001/security_groups/not-mine/apply") {
		t.Errorf("归属校验失败时不得调用 apply，实际 %v", f.up.callSnapshot())
	}
}

// TestHTTPApplySecurityGroupMissingKey 缺键 → 422。
func TestHTTPApplySecurityGroupMissingKey(t *testing.T) {
	f := newSGFixture(t, nil)
	rec := f.do(http.MethodPost, "/client/services/1/security_groups/g1/apply", "",
		clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Errorf("错误码错误: %s", p.Code)
	}
}

// TestHTTPApplySecurityGroupBadGID 非法 gid → 422。
func TestHTTPApplySecurityGroupBadGID(t *testing.T) {
	f := newSGFixture(t, nil)
	rec := f.do(http.MethodPost, "/client/services/1/security_groups/g1%2F..%2Fadmin/apply", "",
		clientClaims("7"), idemHeaders())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法 gid 应 422，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if f.up.callCount() != 0 {
		t.Errorf("非法 gid 不应触达上游，实际 %v", f.up.callSnapshot())
	}
}

// TestHTTPApplySecurityGroupBasePaths 401 / 403 / 越权 404 / 500。
func TestHTTPApplySecurityGroupBasePaths(t *testing.T) {
	f := newSGFixture(t, nil)
	if rec := f.do(http.MethodPost, "/client/services/1/security_groups/g1/apply", "", nil, idemHeaders()); rec.Code != http.StatusUnauthorized {
		t.Errorf("无 claims 应 401，实际 %d", rec.Code)
	}
	if rec := f.do(http.MethodPost, "/client/services/1/security_groups/g1/apply", "", adminClaims("1"), idemHeaders()); rec.Code != http.StatusForbidden {
		t.Errorf("admin 令牌应 403，实际 %d", rec.Code)
	}
	if rec := f.do(http.MethodPost, "/client/services/1/security_groups/g1/apply", "", clientClaims("99"), idemHeaders()); rec.Code != http.StatusNotFound {
		t.Errorf("越权应 404，实际 %d", rec.Code)
	}
	f.repo.getErr = errTestDBDown
	if rec := f.do(http.MethodPost, "/client/services/1/security_groups/g1/apply", "", clientClaims("7"), idemHeaders()); rec.Code != http.StatusInternalServerError {
		t.Errorf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// ── 规则列表 ───────────────────────────────────────────────────────────

// TestHTTPListSecurityGroupRulesSuccess data 是数组。
func TestHTTPListSecurityGroupRulesSuccess(t *testing.T) {
	f := newSGFixture(t, sgGroupListRoutes(map[string]sgRoute{
		"GET /v1/hosts/9001/security_groups/g1/rules": {200, sgRulesBody},
	}))
	rec := f.do(http.MethodGet, "/client/services/1/security_groups/g1/rules", "",
		clientClaims("7"), nil)
	got := decodeEnvelope[[]securityGroupRuleDTO](t, rec)
	if len(got) != 2 {
		t.Fatalf("应有 2 条规则，实际 %+v", got)
	}
	if got[0].Direction != DirectionIngress || got[0].Action != RuleActionAllow {
		t.Errorf("归一错误: %+v", got[0])
	}
}

// TestHTTPListSecurityGroupRulesForeignGroupIs404 组不属于该服务 → 404。
func TestHTTPListSecurityGroupRulesForeignGroupIs404(t *testing.T) {
	f := newSGFixture(t, sgGroupListRoutes(nil))
	rec := f.do(http.MethodGet, "/client/services/1/security_groups/other/rules", "",
		clientClaims("7"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("应 404，实际 %d", rec.Code)
	}
}

// TestHTTPListSecurityGroupRulesBasePaths 401 / 403 / 越权 404 / 500 / 502。
func TestHTTPListSecurityGroupRulesBasePaths(t *testing.T) {
	f := newSGFixture(t, nil)
	if rec := f.do(http.MethodGet, "/client/services/1/security_groups/g1/rules", "", nil, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("无 claims 应 401，实际 %d", rec.Code)
	}
	if rec := f.do(http.MethodGet, "/client/services/1/security_groups/g1/rules", "", adminClaims("1"), nil); rec.Code != http.StatusForbidden {
		t.Errorf("admin 令牌应 403，实际 %d", rec.Code)
	}
	if rec := f.do(http.MethodGet, "/client/services/1/security_groups/g1/rules", "", clientClaims("99"), nil); rec.Code != http.StatusNotFound {
		t.Errorf("越权应 404，实际 %d", rec.Code)
	}

	f2 := newSGFixture(t, map[string]sgRoute{
		"GET /v1/hosts/9001/security_groups": {500, `{"message":"boom"}`},
	})
	if rec := f2.do(http.MethodGet, "/client/services/1/security_groups/g1/rules", "", clientClaims("7"), nil); rec.Code != http.StatusBadGateway {
		t.Errorf("列表拉取失败应 502，实际 %d", rec.Code)
	}

	f.repo.getErr = errTestDBDown
	if rec := f.do(http.MethodGet, "/client/services/1/security_groups/g1/rules", "", clientClaims("7"), nil); rec.Code != http.StatusInternalServerError {
		t.Errorf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// ── 建规则 ─────────────────────────────────────────────────────────────

// TestHTTPCreateSecurityGroupRuleSuccess 201 + Location + 归一后的响应体。
func TestHTTPCreateSecurityGroupRuleSuccess(t *testing.T) {
	f := newSGFixture(t, sgGroupListRoutes(map[string]sgRoute{
		"POST /v1/hosts/9001/security_groups/g1/rules": {201,
			`{"data":{"id":"r9","direction":"ingress","protocol":"tcp","port_range":"443","cidr":"0.0.0.0/0","action":"allow"}}`},
	}))
	rec := f.do(http.MethodPost, "/client/services/1/security_groups/g1/rules",
		`{"direction":"ingress","protocol":"tcp","port_range":"443","cidr":"0.0.0.0/0"}`,
		clientClaims("7"), idemHeaders())
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.HasSuffix(loc, "/security_groups/g1/rules/r9") {
		t.Errorf("Location 错误: %q", loc)
	}
	got := decodeEnvelope[securityGroupRuleDTO](t, rec)
	// action 未传 → 契约默认 allow（不是空串）。
	if got.Action != RuleActionAllow {
		t.Errorf("省略 action 应默认 allow，实际 %q", got.Action)
	}
}

// TestHTTPCreateSecurityGroupRuleValidation 字段级 422 的响应里带 errors[]。
func TestHTTPCreateSecurityGroupRuleValidation(t *testing.T) {
	f := newSGFixture(t, nil)
	rec := f.do(http.MethodPost, "/client/services/1/security_groups/g1/rules",
		`{"direction":"ingress","protocol":"tcp","port_range":"22,80","cidr":"0.0.0.0/0"}`,
		clientClaims("7"), idemHeaders())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d", rec.Code)
	}
	p := decodeProblem(t, rec)
	if len(p.Errors) == 0 || p.Errors[0].Field != "port_range" {
		t.Errorf("应带 port_range 的字段级错误，实际 %+v", p.Errors)
	}
}

// TestHTTPCreateSecurityGroupRuleForeignGroupIs404 组不属于该服务 → 404。
func TestHTTPCreateSecurityGroupRuleForeignGroupIs404(t *testing.T) {
	f := newSGFixture(t, sgGroupListRoutes(nil))
	rec := f.do(http.MethodPost, "/client/services/1/security_groups/not-mine/rules",
		`{"direction":"ingress","protocol":"tcp","port_range":"22","cidr":"0.0.0.0/0"}`,
		clientClaims("7"), idemHeaders())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("应 404，实际 %d", rec.Code)
	}
}

// TestHTTPCreateSecurityGroupRuleMissingKey 缺键 → 422。
func TestHTTPCreateSecurityGroupRuleMissingKey(t *testing.T) {
	f := newSGFixture(t, nil)
	rec := f.do(http.MethodPost, "/client/services/1/security_groups/g1/rules",
		`{"direction":"ingress","protocol":"tcp","port_range":"22","cidr":"0.0.0.0/0"}`,
		clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Errorf("错误码错误: %s", p.Code)
	}
}

// TestHTTPCreateSecurityGroupRuleBasePaths 401 / 403 / 越权 404 / 500。
func TestHTTPCreateSecurityGroupRuleBasePaths(t *testing.T) {
	f := newSGFixture(t, nil)
	body := `{"direction":"ingress","protocol":"tcp","port_range":"22","cidr":"0.0.0.0/0"}`
	if rec := f.do(http.MethodPost, "/client/services/1/security_groups/g1/rules", body, nil, idemHeaders()); rec.Code != http.StatusUnauthorized {
		t.Errorf("无 claims 应 401，实际 %d", rec.Code)
	}
	if rec := f.do(http.MethodPost, "/client/services/1/security_groups/g1/rules", body, adminClaims("1"), idemHeaders()); rec.Code != http.StatusForbidden {
		t.Errorf("admin 令牌应 403，实际 %d", rec.Code)
	}
	if rec := f.do(http.MethodPost, "/client/services/1/security_groups/g1/rules", body, clientClaims("99"), idemHeaders()); rec.Code != http.StatusNotFound {
		t.Errorf("越权应 404，实际 %d", rec.Code)
	}
	f.repo.getErr = errTestDBDown
	if rec := f.do(http.MethodPost, "/client/services/1/security_groups/g1/rules", body, clientClaims("7"), idemHeaders()); rec.Code != http.StatusInternalServerError {
		t.Errorf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// errTestDBDown 是本文件用的仓储故障哨兵。
//
// 不复用 usecase_test.go 里的字面量：那里是每条用例各自 `errors.New`，
// 本文件的路径覆盖测试需要同一个值在多处复用。
var errTestDBDown = errors.New("db down")
