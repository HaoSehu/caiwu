package catalog

// 发布包写端点的 HTTP 层单测（覆盖 release_write_http.go）。
//
// 每个端点都覆盖五类用例，缺一不算完成：
//
//	成功 / 401（缺 claims）/ 403（client 令牌）/ 404（发布包不存在）/ 500（仓储故障）
//
// 另有三条本端点特有的边界：
//
//  1. **路径 ID 非法 → 422**（不是 404）：`abc` 与 `0` 是参数错误，
//     报 404 会让运维以为「版本被删了」；
//  2. **publish 的空 body 合法**：契约 requestBody 是 required: false，
//     空 body 与 `{}` 等价（不配置灰度）；
//  3. **响应不含 PII / 密钥**：发布包 DTO 只有 id/product_id/status/version/
//     snapshot/checksum/timestamps/reason。snapshot 是调用方自己提交的快照，
//     不是本域附加的内部字段。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 夹具 ──

// releaseWriteFetch 组装一个只挂 MountAdminProductReleases 的 router。
type releaseWriteFetch struct {
	router *chi.Mux
}

// newReleaseWriteFetch 构造测试 router。
//
// claims 为 nil 表示「无认证信息」；传 claims 时模拟已通过中间件注入。
func newReleaseWriteFetch(t *testing.T, claims *authz.Claims, repo *memReleaseWriter) (*releaseWriteFetch, *memReleaseWriterProbe) {
	t.Helper()
	if repo == nil {
		repo = &memReleaseWriter{}
	}
	probe := &memReleaseWriterProbe{inner: repo}
	h, err := NewReleaseWriteHandler(ReleaseWriteDeps{
		Releases: mustReleaseWriteService(t, probe),
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if claims == nil {
				return nil, false
			}
			return claims, true
		},
	})
	if err != nil {
		t.Fatalf("NewReleaseWriteHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountAdminProductReleases(r)
	return &releaseWriteFetch{router: r}, probe
}

// do 发起一次请求。
func (f *releaseWriteFetch) do(method, target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec
}

// mustReleaseWriteService 构造服务并在失败时终止测试。
func mustReleaseWriteService(t *testing.T, repo ReleaseWriter) *ReleaseWriteService {
	t.Helper()
	svc, err := NewReleaseWriteService(repo)
	if err != nil {
		t.Fatalf("NewReleaseWriteService: %v", err)
	}
	return svc
}

// memReleaseWriterProbe 包一层内存替身，记录被调用的次数。
type memReleaseWriterProbe struct {
	inner *memReleaseWriter
	calls int
}

func (p *memReleaseWriterProbe) CreateDraft(ctx context.Context, actorID uint64, in ReleaseCreateInput) (*ProductReleaseSummary, error) {
	p.calls++
	return p.inner.CreateDraft(ctx, actorID, in)
}

func (p *memReleaseWriterProbe) Publish(ctx context.Context, actorID, releaseID uint64, in ReleasePublishInput) (*ProductReleaseSummary, error) {
	p.calls++
	return p.inner.Publish(ctx, actorID, releaseID, in)
}

func (p *memReleaseWriterProbe) Rollback(ctx context.Context, actorID, releaseID uint64, reason string) (*ProductReleaseSummary, error) {
	p.calls++
	return p.inner.Rollback(ctx, actorID, releaseID, reason)
}

// ── 端点表 ──

// releaseEndpoints 是三条写端点及其合法请求体。
//
// 集中定义：鉴权、路径 ID、仓储故障三组用例都要逐条跑，
// 散在三处会让「新增一条端点忘了测 401」变成常态。
func releaseEndpoints() []struct{ method, path, body string } {
	return []struct{ method, path, body string }{
		{http.MethodPost, "/admin/product_releases", `{"product_id":"9","snapshot":{"name":"S1"},"note":"首发"}`},
		{http.MethodPost, "/admin/product_releases/17/publish", `{}`},
		{http.MethodPost, "/admin/product_releases/17/rollback", `{"reason":"配置回退到上一版"}`},
	}
}

// ── 鉴权 ──

// TestReleaseWriteRequiresAdmin 三条端点逐一验证 401 / 403。
//
// 漏掉一条就是运营数据的未授权写入口：发布包决定线上售卖配置。
func TestReleaseWriteRequiresAdmin(t *testing.T) {
	for _, ep := range releaseEndpoints() {
		t.Run(ep.method+" "+ep.path, func(t *testing.T) {
			// 无 claims → 401
			f, probe := newReleaseWriteFetch(t, nil, &memReleaseWriter{})
			rec := f.do(ep.method, ep.path, ep.body)
			requireProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated, "缺 claims")
			if probe.calls != 0 {
				t.Errorf("未认证请求不得触达仓储，实际调用 %d 次", probe.calls)
			}

			// client 令牌 → 403
			f, probe = newReleaseWriteFetch(t, clientClaims("42"), &memReleaseWriter{})
			rec = f.do(ep.method, ep.path, ep.body)
			requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "client 令牌")
			if probe.calls != 0 {
				t.Errorf("越权请求不得触达仓储，实际调用 %d 次", probe.calls)
			}
		})
	}
}

// TestReleaseWriteRejectsNonNumericSubject 令牌主体不是正整数 → 403。
//
// 不回退到 0：事件账本里 actor_id=0 的含义是「系统发起」，
// 畸形令牌若被写成 0，审计会看到一条不存在的系统操作。
func TestReleaseWriteRejectsNonNumericSubject(t *testing.T) {
	for _, sub := range []string{"", "abc", "0", "  "} {
		f, probe := newReleaseWriteFetch(t, &authz.Claims{Subject: sub, Type: authz.TypAdmin}, &memReleaseWriter{})
		rec := f.do(http.MethodPost, "/admin/product_releases/17/publish", `{}`)
		requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "主体 "+sub)
		if probe.calls != 0 {
			t.Errorf("主体 %q 不得触达仓储", sub)
		}
	}
}

// ── 成功路径 ──

// TestReleaseCreateSuccess201 创建成功：201 + Location + 信封 data。
func TestReleaseCreateSuccess201(t *testing.T) {
	repo := &memReleaseWriter{result: testReleaseSummary()}
	f, probe := newReleaseWriteFetch(t, adminClaims(), repo)
	rec := f.do(http.MethodPost, "/admin/product_releases",
		`{"product_id":"9","snapshot":{"name":"云服务器 S1"},"note":"首发"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/admin/product_releases/17" {
		t.Fatalf("Location 不正确: %q", loc)
	}
	var body struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是信封形状: %v（%s）", err, rec.Body.String())
	}
	if body.Code != 0 {
		t.Errorf("成功信封 code 应为 0，实际 %d", body.Code)
	}
	var dto adminReleaseResponse
	if err := json.Unmarshal(body.Data, &dto); err != nil {
		t.Fatalf("data 不是发布包形状: %v", err)
	}
	if dto.ID != "17" || dto.ProductID != "9" || dto.Status != "draft" {
		t.Fatalf("发布包 DTO 字段不正确: %+v", dto)
	}
	if probe.calls != 1 {
		t.Errorf("应调用一次仓储，实际 %d", probe.calls)
	}
	if repo.actorID != 1 {
		t.Errorf("操作人 ID 应为 claims.sub，实际 %d", repo.actorID)
	}
}

// TestReleasePublishSuccess202 发布成功：202 + 发布包 DTO。
func TestReleasePublishSuccess202(t *testing.T) {
	summary := testReleaseSummary()
	summary.Status = ReleaseStatusPublished
	repo := &memReleaseWriter{result: summary}
	f, probe := newReleaseWriteFetch(t, adminClaims(), repo)
	rec := f.do(http.MethodPost, "/admin/product_releases/17/publish", `{}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("期望 202，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if probe.calls != 1 {
		t.Errorf("应调用一次仓储，实际 %d", probe.calls)
	}
	if repo.pubID != 17 {
		t.Errorf("发布包 ID 未透传，实际 %d", repo.pubID)
	}
}

// TestReleasePublishEmptyBodyAllowed 空 body 合法（契约 required: false）。
//
// httpx.DecodeJSON 对空 body 会报「请求体格式错误」（422），
// 因此 publish 必须走可选请求体解析路径。
func TestReleasePublishEmptyBodyAllowed(t *testing.T) {
	f, probe := newReleaseWriteFetch(t, adminClaims(), &memReleaseWriter{})
	rec := f.do(http.MethodPost, "/admin/product_releases/17/publish", "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("空 body 应被接受（202），实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if probe.calls != 1 {
		t.Errorf("应调用一次仓储，实际 %d", probe.calls)
	}
}

// TestReleaseRollbackSuccess202 回滚成功：202 + 原因透传。
func TestReleaseRollbackSuccess202(t *testing.T) {
	repo := &memReleaseWriter{}
	f, _ := newReleaseWriteFetch(t, adminClaims(), repo)
	rec := f.do(http.MethodPost, "/admin/product_releases/17/rollback",
		`{"reason":"上线后价格异常，回退上一版"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("期望 202，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if repo.rollWhy != "上线后价格异常，回退上一版" {
		t.Fatalf("回滚原因未透传，实际 %q", repo.rollWhy)
	}
	if repo.rollID != 17 {
		t.Fatalf("回滚目标 ID 未透传，实际 %d", repo.rollID)
	}
}

// ── 409：非法状态迁移 ──

// TestReleaseWriteStateConflict409 状态迁移非法一律 409（不是 422 / 500）。
//
// 本批要点明确「publish/rollback 是状态迁移，非法迁移 409」。422 会让客户端
// 以为改改参数就能成功，而实际需要运营先走审批，或换一个历史版本。
func TestReleaseWriteStateConflict409(t *testing.T) {
	cases := []struct {
		name string
		path string
		body string
		repo *memReleaseWriter
		why  string
	}{
		{"发布未审批版本", "/admin/product_releases/17/publish", `{}`,
			&memReleaseWriter{pubErr: ErrReleaseNotPublishable}, "只有 approved 可发布"},
		{"发布已是当前版本", "/admin/product_releases/17/publish", `{}`,
			&memReleaseWriter{pubErr: ErrReleaseAlreadyCurrent}, "目标已是生效版本"},
		{"并发创建版本号冲突", "/admin/product_releases", `{"product_id":"9","snapshot":{"a":1}}`,
			&memReleaseWriter{createErr: ErrReleaseVersionConflict}, "同版本号并发创建"},
		{"回滚从未生效的版本", "/admin/product_releases/17/rollback",
			`{"reason":"配置回退到上一版"}`,
			&memReleaseWriter{rollErr: ErrReleaseNotRollbackable},
			"draft/待审版本不得经回滚上线（绕过审批）"},
		{"回滚已是当前版本", "/admin/product_releases/17/rollback",
			`{"reason":"配置回退到上一版"}`,
			&memReleaseWriter{rollErr: ErrReleaseAlreadyCurrent}, "目标已是生效版本"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newReleaseWriteFetch(t, adminClaims(), tc.repo)
			rec := f.do(http.MethodPost, tc.path, tc.body)
			requireProblem(t, rec, http.StatusConflict, errs.CodeIDNConflict, tc.why)
		})
	}
}

// ── 404 ──

// TestReleaseWriteNotFound404 三条端点的「不存在」都必须是 404。
//
// 错误码分域：商品不存在用 CAT_PRODUCT_NOT_FOUND（客户端据此区分「商品被删」
// 与「发布包被删」），发布包不存在用通用的 PLT_NOT_FOUND。
func TestReleaseWriteNotFound404(t *testing.T) {
	cases := []struct {
		path string
		body string
		repo *memReleaseWriter
		code errs.Code
		why  string
	}{
		{"/admin/product_releases", `{"product_id":"99","snapshot":{"a":1}}`,
			&memReleaseWriter{createErr: ErrProductNotFound}, errs.CodeCATProductNotFound, "创建时商品不存在"},
		{"/admin/product_releases/17/publish", `{}`,
			&memReleaseWriter{pubErr: ErrReleaseRecordNotFound}, errs.CodePLTNotFound, "发布包不存在"},
		{"/admin/product_releases/17/rollback", `{"reason":"配置回退到上一版"}`,
			&memReleaseWriter{rollErr: ErrReleaseRecordNotFound}, errs.CodePLTNotFound, "发布包不存在"},
	}
	for _, tc := range cases {
		t.Run(tc.path+" "+tc.why, func(t *testing.T) {
			f, _ := newReleaseWriteFetch(t, adminClaims(), tc.repo)
			rec := f.do(http.MethodPost, tc.path, tc.body)
			requireProblem(t, rec, http.StatusNotFound, tc.code, tc.why)
		})
	}
}

// TestReleasePublishProductMissingIs404 发布包的商品被删 → 404（不是 500）。
func TestReleasePublishProductMissingIs404(t *testing.T) {
	f, _ := newReleaseWriteFetch(t, adminClaims(), &memReleaseWriter{pubErr: ErrReleaseProductNotFound})
	rec := f.do(http.MethodPost, "/admin/product_releases/17/publish", `{}`)
	requireProblem(t, rec, http.StatusNotFound, errs.CodeCATProductNotFound, "商品不存在")
}

// ── 500 ──

// TestReleaseWriteRepoFailure500 仓储故障一律 500，且不泄露内部原因。
func TestReleaseWriteRepoFailure500(t *testing.T) {
	for _, ep := range releaseEndpoints() {
		t.Run(ep.method+" "+ep.path, func(t *testing.T) {
			boom := errBoom{}
			repo := &memReleaseWriter{createErr: boom, pubErr: boom, rollErr: boom}
			f, _ := newReleaseWriteFetch(t, adminClaims(), repo)
			rec := f.do(ep.method, ep.path, ep.body)
			requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "仓储故障")
			if strings.Contains(rec.Body.String(), boom.Error()) {
				t.Fatalf("500 响应不得泄露内部原因，body=%s", rec.Body.String())
			}
		})
	}
}

// errBoom 是一个可识别的内部故障错误。
type errBoom struct{}

func (errBoom) Error() string { return "db 连接被重置（内部细节）" }

// ── 路径 ID ──

// TestReleaseWriteBadPathID 非正整数路径 ID → 422（不是 404）。
//
// 404 会让运维以为「这个版本被删了」，而实际是 URL 拼错。
func TestReleaseWriteBadPathID(t *testing.T) {
	for _, ep := range []struct{ path, body string }{
		{"/admin/product_releases/abc/publish", `{}`},
		{"/admin/product_releases/0/publish", `{}`},
		{"/admin/product_releases/-1/rollback", `{"reason":"配置回退到上一版"}`},
	} {
		t.Run(ep.path, func(t *testing.T) {
			f, probe := newReleaseWriteFetch(t, adminClaims(), &memReleaseWriter{})
			rec := f.do(http.MethodPost, ep.path, ep.body)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("期望 422，实际 %d（%s）", rec.Code, rec.Body.String())
			}
			if probe.calls != 0 {
				t.Errorf("非法 ID 不得触达仓储，实际调用 %d 次", probe.calls)
			}
		})
	}
}

// ── 请求体校验 ──

// TestReleaseCreateBadBody 请求体的字段级错误都是 422 且能定位到字段。
func TestReleaseCreateBadBody(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		field string
	}{
		{"商品 ID 缺失", `{"snapshot":{"a":1}}`, "product_id"},
		{"商品 ID 非数字", `{"product_id":"abc","snapshot":{"a":1}}`, "product_id"},
		{"商品 ID 为 0", `{"product_id":"0","snapshot":{"a":1}}`, "product_id"},
		{"快照为空对象", `{"product_id":"9","snapshot":{}}`, "snapshot"},
		{"快照是数组", `{"product_id":"9","snapshot":[1,2]}`, "snapshot"},
		{"快照缺失", `{"product_id":"9"}`, "snapshot"},
		{"note 超长", `{"product_id":"9","snapshot":{"a":1},"note":"` + strings.Repeat("测", releaseNoteMaxLen+1) + `"}`, "note"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, probe := newReleaseWriteFetch(t, adminClaims(), &memReleaseWriter{})
			rec := f.do(http.MethodPost, "/admin/product_releases", tc.body)
			requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, tc.name)
			p := decodeProblem(t, rec)
			if !hasFieldError(p, tc.field) {
				t.Errorf("应带 %s 字段错误，实际 %+v", tc.field, p.Errors)
			}
			if probe.calls != 0 {
				t.Errorf("校验失败不得触达仓储")
			}
		})
	}
}

// TestReleaseCreateRejectsUnknownFields 未知字段必须被拒（422）。
//
// 契约里没有 `version` / `status` / `manifest` 这些字段：
// 静默忽略会让调用方以为「指定了版本号」或「直接发布了」。
func TestReleaseCreateRejectsUnknownFields(t *testing.T) {
	for _, body := range []string{
		`{"product_id":"9","snapshot":{"a":1},"version":3}`,
		`{"product_id":"9","snapshot":{"a":1},"status":"published"}`,
		`{"product_id":"9","manifest":{"a":1}}`,
	} {
		f, _ := newReleaseWriteFetch(t, adminClaims(), &memReleaseWriter{})
		rec := f.do(http.MethodPost, "/admin/product_releases", body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("含未知字段的请求应 422，实际 %d（%s）", rec.Code, rec.Body.String())
		}
	}
}

// TestReleasePublishBadRolloutBody 灰度字段的非法值都是 422。
func TestReleasePublishBadRolloutBody(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		field string
	}{
		{"未知策略", `{"rollout":{"strategy":"segment"}}`, "rollout.strategy"},
		{"百分比越界", `{"rollout":{"strategy":"percentage","percentage":101}}`, "rollout.percentage"},
		{"percentage 带名单", `{"rollout":{"strategy":"percentage","percentage":5,"whitelist_user_ids":["3"]}}`, "rollout.whitelist_user_ids"},
		{"whitelist 空名单", `{"rollout":{"strategy":"whitelist"}}`, "rollout.whitelist_user_ids"},
		{"whitelist 非数字", `{"rollout":{"strategy":"whitelist","whitelist_user_ids":["abc"]}}`, "rollout.whitelist_user_ids"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, probe := newReleaseWriteFetch(t, adminClaims(), &memReleaseWriter{})
			rec := f.do(http.MethodPost, "/admin/product_releases/17/publish", tc.body)
			requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, tc.name)
			p := decodeProblem(t, rec)
			if !hasFieldError(p, tc.field) {
				t.Errorf("应带 %s 字段错误，实际 %+v", tc.field, p.Errors)
			}
			if probe.calls != 0 {
				t.Errorf("校验失败不得触达仓储")
			}
		})
	}
}

// TestReleasePublishRolloutPassThrough 合法灰度值必须原样（经归一后）到达仓储。
func TestReleasePublishRolloutPassThrough(t *testing.T) {
	repo := &memReleaseWriter{}
	f, _ := newReleaseWriteFetch(t, adminClaims(), repo)
	rec := f.do(http.MethodPost, "/admin/product_releases/17/publish",
		`{"rollout":{"strategy":"whitelist","whitelist_user_ids":["3","5"]}}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("期望 202，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if len(repo.publish) != 1 || repo.publish[0].Rollout == nil {
		t.Fatalf("灰度未透传: %+v", repo.publish)
	}
	got := repo.publish[0].Rollout
	if got.Strategy != RolloutWhitelist || len(got.WhitelistUserIDs) != 2 {
		t.Fatalf("灰度归一错误: %+v", *got)
	}
}

// TestReleaseRollbackBadBody 回滚请求体的字段级错误。
func TestReleaseRollbackBadBody(t *testing.T) {
	cases := []struct{ name, body, field string }{
		{"原因缺失", `{}`, "reason"},
		{"原因太短", `{"reason":"回滚"}`, "reason"},
		{"原因超长", `{"reason":"` + strings.Repeat("测", releaseNoteMaxLen+1) + `"}`, "reason"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, probe := newReleaseWriteFetch(t, adminClaims(), &memReleaseWriter{})
			rec := f.do(http.MethodPost, "/admin/product_releases/17/rollback", tc.body)
			requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, tc.name)
			p := decodeProblem(t, rec)
			if !hasFieldError(p, tc.field) {
				t.Errorf("应带 %s 字段错误，实际 %+v", tc.field, p.Errors)
			}
			if probe.calls != 0 {
				t.Errorf("校验失败不得触达仓储")
			}
		})
	}
}

// ── 响应不含 PII / 密钥 ──

// TestReleaseWriteResponseHasNoSecrets 响应字段集必须只有发布包本身。
//
// 发布包 DTO 里 snapshot 是调用方提交的内容，不属于本域附加。
// 这条用例钉死「有人往 DTO 里塞 internals」：新增字段必须同时更新白名单，
// 从而在评审时被看见。
func TestReleaseWriteResponseHasNoSecrets(t *testing.T) {
	allowed := map[string]bool{
		"id": true, "product_id": true, "status": true, "version": true,
		"snapshot": true, "approval_id": true, "published_at": true,
		"created_at": true, "reason": true, "checksum": true,
	}
	f, _ := newReleaseWriteFetch(t, adminClaims(), &memReleaseWriter{})
	rec := f.do(http.MethodPost, "/admin/product_releases",
		`{"product_id":"9","snapshot":{"name":"S1"}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d", rec.Code)
	}
	var body struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	for key := range body.Data {
		if !allowed[key] {
			t.Errorf("响应出现未登记字段 %q（可能泄露内部信息；如确属契约请更新白名单）", key)
		}
	}
	lower := strings.ToLower(rec.Body.String())
	for _, forbidden := range []string{"password", "secret", "token", "private_key"} {
		if strings.Contains(lower, forbidden) {
			t.Errorf("响应疑似包含敏感字段 %q: %s", forbidden, rec.Body.String())
		}
	}
}

// ── 构造器 ──

// TestNewReleaseWriteHandlerRejectsNilDeps 任一依赖为 nil 必须拒绝构造。
func TestNewReleaseWriteHandlerRejectsNilDeps(t *testing.T) {
	svc := mustReleaseWriteService(t, &memReleaseWriter{})
	if _, err := NewReleaseWriteHandler(ReleaseWriteDeps{}); err == nil {
		t.Fatal("全 nil 依赖应报错")
	}
	if _, err := NewReleaseWriteHandler(ReleaseWriteDeps{Releases: svc}); err == nil {
		t.Fatal("缺 ClaimsFrom 应报错")
	}
	if _, err := NewReleaseWriteHandler(ReleaseWriteDeps{
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) { return nil, false },
	}); err == nil {
		t.Fatal("缺 Releases 应报错")
	}
}
