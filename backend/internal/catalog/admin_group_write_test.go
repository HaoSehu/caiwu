package catalog

// 商品分组写端点的 HTTP 层单测（覆盖 admin_group_write.go）。
//
// # 每端点五类用例（任务要求）
//
//   - 成功：201 + Location（POST）/ 200 + 分组体（PATCH）/ 204（DELETE）
//   - 401：缺 claims
//   - 403：client 令牌
//   - 404：目标分组不存在
//   - 500：仓储故障
//
// # 另外三条最易出事的边界
//
//  1. **未知字段必须 422**：spec 的 `ProductGroupInput` 只有 name / parent_id /
//     sort / enabled；客户端按旧实现传 `effective_product_group_level` 或
//     `service_type_code` 时必须当场报错，而不是「保存成功但层级没生效」。
//  2. **parent_id 是字符串**：传 JSON number 要 422（全局「ID 对外一律字符串」）。
//  3. **`?level=` 解析**：非法值必须在触达仓储前就 422。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 夹具 ────────────────────────────────────────────────────────────────

// groupWriteFetch 组装一个只挂分组写路由的 router。
type groupWriteFetch struct {
	router *chi.Mux
	repo   *stubGroupWriter
}

// newGroupWriteFetch 构造测试用 router。
//
// `claims` 为 nil 表示「无认证信息」（claimsFrom 返回 false）；
// 传 claims 时模拟已通过中间件注入。
func newGroupWriteFetch(t *testing.T, claims *authz.Claims, repo *stubGroupWriter) *groupWriteFetch {
	t.Helper()
	svc := mustGroupWriteService(t, repo)
	h, err := NewAdminGroupWriteHandler(AdminGroupWriteDeps{
		Groups: svc,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if claims == nil {
				return nil, false
			}
			return claims, true
		},
	})
	if err != nil {
		t.Fatalf("NewAdminGroupWriteHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountAdminGroupWrite(r)
	return &groupWriteFetch{router: r, repo: repo}
}

// do 发起一次请求。
func (f *groupWriteFetch) do(method, target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec
}

// adminGroupFetch 构造一个带管理端 claims 的夹具。
func adminGroupFetch(t *testing.T, repo *stubGroupWriter) *groupWriteFetch {
	t.Helper()
	return newGroupWriteFetch(t, adminClaims(), repo)
}

// decodeGroupNode 解析成功信封里的分组节点。
func decodeGroupNode(t *testing.T, rec *httptest.ResponseRecorder) adminGroupNodeResponse {
	t.Helper()
	return decodeData[adminGroupNodeResponse](t, rec)
}

// ── 构造器 ──────────────────────────────────────────────────────────────

// TestNewAdminGroupWriteHandlerFailClosed 任一依赖为 nil 都拒绝构造。
func TestNewAdminGroupWriteHandlerFailClosed(t *testing.T) {
	if _, err := NewAdminGroupWriteHandler(AdminGroupWriteDeps{}); err == nil {
		t.Fatal("Groups 为 nil 应拒绝构造")
	}
	svc := mustGroupWriteService(t, &stubGroupWriter{})
	if _, err := NewAdminGroupWriteHandler(AdminGroupWriteDeps{Groups: svc}); err == nil {
		t.Fatal("ClaimsFrom 为 nil 应拒绝构造")
	}
	if _, err := NewAdminGroupWriteHandler(AdminGroupWriteDeps{
		Groups:     svc,
		ClaimsFrom: stubClaimsFrom,
	}); err != nil {
		t.Fatalf("完整依赖应允许构造: %v", err)
	}
}

// ── 401 / 403：逐端点 ───────────────────────────────────────────────────

// TestAdminGroupWriteRequiresAdmin 三条端点缺 claims → 401；client 令牌 → 403。
func TestAdminGroupWriteRequiresAdmin(t *testing.T) {
	endpoints := []struct{ method, path, body string }{
		{http.MethodPost, "/admin/product_groups", `{"name":"云计算"}`},
		{http.MethodPatch, "/admin/product_groups/1", `{"name":"云计算"}`},
		{http.MethodDelete, "/admin/product_groups/1", ""},
	}
	for _, ep := range endpoints {
		t.Run(ep.method+" "+ep.path, func(t *testing.T) {
			// 无 claims → 401
			f := newGroupWriteFetch(t, nil, &stubGroupWriter{})
			rec := f.do(ep.method, ep.path, ep.body)
			requireProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated, "缺 claims")
			if f.repo.createOK+f.repo.updateOK+f.repo.deleteOK != 0 {
				t.Fatal("未认证请求不得触达仓储")
			}

			// client 令牌 → 403
			f = newGroupWriteFetch(t, clientClaims("7"), &stubGroupWriter{})
			rec = f.do(ep.method, ep.path, ep.body)
			requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "client 令牌")
			if f.repo.createOK+f.repo.updateOK+f.repo.deleteOK != 0 {
				t.Fatal("越权请求不得触达仓储")
			}
		})
	}
}

// ── POST：成功 / 404 / 500 ─────────────────────────────────────────────

// TestAdminCreateProductGroupSuccess 201 + Location + 分组体。
func TestAdminCreateProductGroupSuccess(t *testing.T) {
	repo := &stubGroupWriter{
		created: &ProductGroup{ID: 42, Level: 1, Name: "云计算", SortOrder: 5, Visible: true},
	}
	f := adminGroupFetch(t, repo)
	rec := f.do(http.MethodPost, "/admin/product_groups", `{"name":"云计算","sort":5,"enabled":true}`)

	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Location"); got != "/api/v1/admin/product_groups/42" {
		t.Fatalf("Location 不正确: %q", got)
	}
	node := decodeGroupNode(t, rec)
	if node.ID != "42" || node.Level != 1 || node.Name != "云计算" || node.Sort != 5 || !node.Enabled {
		t.Fatalf("响应节点不正确: %+v", node)
	}
	if node.Children == nil {
		t.Fatal("children 必须是空数组而不是 null（前端会 .map 崩）")
	}
	if repo.createIn.Level != 1 {
		t.Fatalf("无父应推断为一级，实际 %d", repo.createIn.Level)
	}
}

// TestAdminCreateProductGroupNested 带父 → 二级；响应带 parent_id。
func TestAdminCreateProductGroupNested(t *testing.T) {
	parent := uint64(7)
	repo := &stubGroupWriter{
		candidates: map[uint64][]GroupRef{7: {{Level: 1, ID: 7}}},
		created:    &ProductGroup{ID: 43, Level: 2, ParentID: &parent, Name: "子分组", Visible: true},
	}
	f := adminGroupFetch(t, repo)
	rec := f.do(http.MethodPost, "/admin/product_groups", `{"name":"子分组","parent_id":"7"}`)

	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	node := decodeGroupNode(t, rec)
	if node.Level != 2 || node.ParentID == nil || *node.ParentID != "7" {
		t.Fatalf("响应节点不正确: %+v", node)
	}
	if repo.createIn.Level != 2 {
		t.Fatalf("父在一级应推断为二级，实际 %d", repo.createIn.Level)
	}
}

// TestAdminCreateProductGroupParentNotFoundIs422 父不存在 → 422（带 parent_id 字段错）。
func TestAdminCreateProductGroupParentNotFoundIs422(t *testing.T) {
	repo := &stubGroupWriter{} // 候选为空
	f := adminGroupFetch(t, repo)
	rec := f.do(http.MethodPost, "/admin/product_groups", `{"name":"子分组","parent_id":"999"}`)

	p := decodeProblem(t, rec)
	if rec.Code != http.StatusUnprocessableEntity || p.Code != errs.CodePLTValidationFailed {
		t.Fatalf("应 422 PLT_VALIDATION_FAILED，实际 %d %s", rec.Code, p.Code)
	}
	if !hasFieldError(p, "parent_id") {
		t.Fatalf("422 应带 parent_id 字段错误，实际 %+v", p.Errors)
	}
	if repo.createOK != 0 {
		t.Fatal("父不存在时不得写库")
	}
}

// TestAdminCreateProductGroupRepoFailureIs500 仓储故障 → 500，且不外泄内部原因。
func TestAdminCreateProductGroupRepoFailureIs500(t *testing.T) {
	repo := &stubGroupWriter{
		created:   nil,
		createErr: errors.New("connection reset by peer: 10.0.0.9:3306"),
	}
	f := adminGroupFetch(t, repo)
	rec := f.do(http.MethodPost, "/admin/product_groups", `{"name":"云计算"}`)

	p := decodeProblem(t, rec)
	if rec.Code != http.StatusInternalServerError || p.Code != errs.CodePLTInternal {
		t.Fatalf("应 500 PLT_INTERNAL，实际 %d %s", rec.Code, p.Code)
	}
	if p.Detail != "" {
		t.Fatalf("500 的 detail 必须清空（不外泄内部原因），实际 %q", p.Detail)
	}
	if strings.Contains(rec.Body.String(), "10.0.0.9") {
		t.Fatal("响应体泄露了内部地址")
	}
}

// TestAdminCreateProductGroupRejectsUnknownFields 旧实现的字段必须 422。
func TestAdminCreateProductGroupRejectsUnknownFields(t *testing.T) {
	for _, body := range []string{
		`{"name":"x","effective_product_group_level":2}`,
		`{"name":"x","service_type_code":"vm"}`,
		`{"name":"x","is_visible":1}`,
	} {
		repo := &stubGroupWriter{}
		f := adminGroupFetch(t, repo)
		rec := f.do(http.MethodPost, "/admin/product_groups", body)
		requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, body)
		if repo.createOK != 0 {
			t.Fatalf("%s 不应写库", body)
		}
	}
}

// TestAdminCreateProductGroupRejectsNumericParentID parent_id 必须是字符串。
func TestAdminCreateProductGroupRejectsNumericParentID(t *testing.T) {
	f := adminGroupFetch(t, &stubGroupWriter{})
	rec := f.do(http.MethodPost, "/admin/product_groups", `{"name":"x","parent_id":7}`)
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "parent_id 传 number")
}

// TestAdminCreateProductGroupRejectsMissingName name 缺失 → 422。
func TestAdminCreateProductGroupRejectsMissingName(t *testing.T) {
	f := adminGroupFetch(t, &stubGroupWriter{})
	rec := f.do(http.MethodPost, "/admin/product_groups", `{"sort":1}`)
	p := decodeProblem(t, rec)
	if rec.Code != http.StatusUnprocessableEntity || !hasFieldError(p, "name") {
		t.Fatalf("应 422 且带 name 字段错误，实际 %d %+v", rec.Code, p.Errors)
	}
}

// TestAdminCreateProductGroupRejectsBadLevelQuery `?level=` 非法 → 422。
func TestAdminCreateProductGroupRejectsBadLevelQuery(t *testing.T) {
	for _, raw := range []string{"0", "4", "abc", "-1"} {
		f := adminGroupFetch(t, &stubGroupWriter{})
		rec := f.do(http.MethodPost, "/admin/product_groups?level="+raw, `{"name":"x"}`)
		requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "level="+raw)
	}
}

// TestAdminCreateProductGroupExplicitLevel 显式 level 直通领域层。
func TestAdminCreateProductGroupExplicitLevel(t *testing.T) {
	repo := &stubGroupWriter{candidates: map[uint64][]GroupRef{7: {{Level: 1, ID: 7}}}}
	repo.created = &ProductGroup{ID: 50, Level: 2, Name: "子分组", Visible: true}
	f := adminGroupFetch(t, repo)
	rec := f.do(http.MethodPost, "/admin/product_groups?level=2", `{"name":"子分组","parent_id":"7"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if repo.createIn.Level != 2 {
		t.Fatalf("显式 level=2 应直通，实际 %d", repo.createIn.Level)
	}
}

// ── PATCH：成功 / 404 / 500 ────────────────────────────────────────────

// TestAdminUpdateProductGroupSuccess 200 + 更新后的分组。
func TestAdminUpdateProductGroupSuccess(t *testing.T) {
	repo := &stubGroupWriter{
		candidates: map[uint64][]GroupRef{3: {{Level: 2, ID: 3}}},
		updated:    &ProductGroup{ID: 3, Level: 2, Name: "改名", SortOrder: 9, Visible: false},
	}
	f := adminGroupFetch(t, repo)
	rec := f.do(http.MethodPatch, "/admin/product_groups/3", `{"name":"改名","sort":9,"enabled":false}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	node := decodeGroupNode(t, rec)
	if node.Name != "改名" || node.Sort != 9 || node.Enabled {
		t.Fatalf("响应节点不正确: %+v", node)
	}
	if repo.updateAt != (GroupRef{Level: 2, ID: 3}) {
		t.Fatalf("目标引用不正确: %+v", repo.updateAt)
	}
}

// TestAdminUpdateProductGroupNotFoundIs404 目标不存在 → 404。
func TestAdminUpdateProductGroupNotFoundIs404(t *testing.T) {
	f := adminGroupFetch(t, &stubGroupWriter{})
	rec := f.do(http.MethodPatch, "/admin/product_groups/999", `{"name":"x"}`)
	requireProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound, "分组不存在")
}

// TestAdminUpdateProductGroupRepoFailureIs500 仓储故障 → 500。
func TestAdminUpdateProductGroupRepoFailureIs500(t *testing.T) {
	repo := &stubGroupWriter{
		candidates: map[uint64][]GroupRef{3: {{Level: 2, ID: 3}}},
		updateErr:  errors.New("deadlock found when trying to get lock"),
	}
	f := adminGroupFetch(t, repo)
	rec := f.do(http.MethodPatch, "/admin/product_groups/3", `{"name":"x"}`)
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "死锁")
}

// TestAdminUpdateProductGroupEmptyPatchIsNoop 空体是合法 no-op（不是 422）。
func TestAdminUpdateProductGroupEmptyPatchIsNoop(t *testing.T) {
	repo := &stubGroupWriter{
		candidates: map[uint64][]GroupRef{3: {{Level: 1, ID: 3}}},
		updated:    &ProductGroup{ID: 3, Level: 1, Name: "原样"},
	}
	f := adminGroupFetch(t, repo)
	rec := f.do(http.MethodPatch, "/admin/product_groups/3", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("空 patch 应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if repo.updateIn.Name != nil || repo.updateIn.SortOrder != nil || repo.updateIn.Enabled != nil {
		t.Fatalf("空 patch 不应带入任何字段: %+v", repo.updateIn)
	}
}

// TestAdminUpdateProductGroupBadPathID 非数字 ID → 422。
func TestAdminUpdateProductGroupBadPathID(t *testing.T) {
	f := adminGroupFetch(t, &stubGroupWriter{})
	rec := f.do(http.MethodPatch, "/admin/product_groups/abc", `{"name":"x"}`)
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "非数字 ID")
}

// ── DELETE：成功 / 404 / 409 / 500 ─────────────────────────────────────

// TestAdminDeleteProductGroupSuccess 204，无 body。
func TestAdminDeleteProductGroupSuccess(t *testing.T) {
	repo := &stubGroupWriter{candidates: map[uint64][]GroupRef{5: {{Level: 3, ID: 5}}}}
	f := adminGroupFetch(t, repo)
	rec := f.do(http.MethodDelete, "/admin/product_groups/5", "")

	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("204 不应有 body，实际 %q", rec.Body.String())
	}
	if repo.deleteRef != (GroupRef{Level: 3, ID: 5}) {
		t.Fatalf("删除引用不正确: %+v", repo.deleteRef)
	}
}

// TestAdminDeleteProductGroupNotFoundIs404 不存在 → 404。
func TestAdminDeleteProductGroupNotFoundIs404(t *testing.T) {
	f := adminGroupFetch(t, &stubGroupWriter{})
	rec := f.do(http.MethodDelete, "/admin/product_groups/999", "")
	requireProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound, "分组不存在")
}

// TestAdminDeleteProductGroupConflict 仍有子分组 / 商品 / 系统内置 → 409。
func TestAdminDeleteProductGroupConflict(t *testing.T) {
	cases := []struct {
		name     string
		sentinel error
	}{
		{"仍有下级分组", ErrGroupHasChildren},
		{"仍有商品", ErrGroupHasProducts},
		{"系统内置", ErrGroupSystem},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &stubGroupWriter{
				candidates: map[uint64][]GroupRef{5: {{Level: 1, ID: 5}}},
				deleteErr:  tc.sentinel,
			}
			f := adminGroupFetch(t, repo)
			rec := f.do(http.MethodDelete, "/admin/product_groups/5", "")
			requireProblem(t, rec, http.StatusConflict, errs.CodeIDNConflict, tc.name)
		})
	}
}

// TestAdminDeleteProductGroupRepoFailureIs500 仓储故障 → 500。
func TestAdminDeleteProductGroupRepoFailureIs500(t *testing.T) {
	repo := &stubGroupWriter{
		candidates: map[uint64][]GroupRef{5: {{Level: 1, ID: 5}}},
		deleteErr:  errors.New("disk full"),
	}
	f := adminGroupFetch(t, repo)
	rec := f.do(http.MethodDelete, "/admin/product_groups/5", "")
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "磁盘满")
}

// ── 解析细节 ────────────────────────────────────────────────────────────

// TestParseOptionalGroupLevel 空串 → 0；1/2/3 直通；其余 422。
func TestParseOptionalGroupLevel(t *testing.T) {
	if got, err := parseOptionalGroupLevel("  "); err != nil || got != 0 {
		t.Fatalf("空串应返回 0，实际 %d / %v", got, err)
	}
	for _, want := range []uint8{1, 2, 3} {
		got, err := parseOptionalGroupLevel(string(rune('0' + want)))
		if err != nil || got != want {
			t.Fatalf("level=%d 应直通，实际 %d / %v", want, got, err)
		}
	}
	for _, bad := range []string{"0", "4", "9", "x", "-2", "1.5"} {
		if _, err := parseOptionalGroupLevel(bad); err == nil {
			t.Fatalf("level=%q 应报错", bad)
		}
	}
}

// TestGroupNodeJSONShape 响应 JSON 的字段名与形状（契约 ProductGroupNode）。
func TestGroupNodeJSONShape(t *testing.T) {
	repo := &stubGroupWriter{
		candidates: map[uint64][]GroupRef{6: {{Level: 1, ID: 6}}},
		updated:    &ProductGroup{ID: 6, Level: 2, ParentID: ptrGroupID(6), Name: "云", SortOrder: 2, Visible: true},
	}
	f := adminGroupFetch(t, repo)
	rec := f.do(http.MethodPatch, "/admin/product_groups/6", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}

	var body struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	for _, key := range []string{"id", "level", "name", "parent_id", "sort", "enabled", "children"} {
		if _, ok := body.Data[key]; !ok {
			t.Fatalf("响应缺字段 %q；实际字段：%v", key, keysOf(body.Data))
		}
	}
	// 不允许泄露内部列名
	for _, forbidden := range []string{"sort_order", "is_visible", "is_system", "created_at", "updated_at"} {
		if _, ok := body.Data[forbidden]; ok {
			t.Fatalf("响应不应包含内部字段 %q", forbidden)
		}
	}
}

// TestGroupNodeNeverLeaksPII 响应不含任何 PII / 密钥类字段名。
func TestGroupNodeNeverLeaksPII(t *testing.T) {
	repo := &stubGroupWriter{created: &ProductGroup{ID: 1, Level: 1, Name: "云", Visible: true}}
	f := adminGroupFetch(t, repo)
	rec := f.do(http.MethodPost, "/admin/product_groups", `{"name":"云"}`)
	lower := strings.ToLower(rec.Body.String())
	for _, forbidden := range []string{"password", "secret", "token", "email", "phone", "access_key"} {
		if strings.Contains(lower, forbidden) {
			t.Fatalf("响应含疑似敏感字段 %q: %s", forbidden, rec.Body.String())
		}
	}
}

// keysOf 返回 map 的键（供失败信息使用）。
func keysOf(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// ── parent_id 的三种「空」必须可区分（缺陷修复的回归测试）──

// TestAdminUpdateProductGroupExplicitNullParentIs422 显式 `parent_id: null` 必须报错。
//
// 缺陷背景：契约里 `parent_id` 是 `type: ['string','null']`，而 `*string`
// 把「字段缺失」与「显式 null」解码成同一个 nil。于是 PATCH
// `{"parent_id": null}` 返回 200，运营以为「已把分组移到根」，
// 实际什么都没改——正是本文件反复声明要避免的「静默的错误写入」。
//
// 正确行为是 422：把二级/三级分组移到根是跨层移动（要换表），
// 不在本端点范围内（见 group_write.go 的 GroupUpdateInput 注释）。
// 不支持的能力必须明确拒绝，而不是回 200 假装成功。
func TestAdminUpdateProductGroupExplicitNullParentIs422(t *testing.T) {
	repo := &stubGroupWriter{
		candidates: map[uint64][]GroupRef{3: {{Level: 2, ID: 3}}},
		// 预置返回值：若实现把它当 no-op，就会走到 200（正是缺陷表现）。
		updated: &ProductGroup{ID: 3, Level: 2, Name: "原样"},
	}
	f := adminGroupFetch(t, repo)
	rec := f.do(http.MethodPatch, "/admin/product_groups/3", `{"parent_id":null}`)

	p := decodeProblem(t, rec)
	if rec.Code != http.StatusUnprocessableEntity || p.Code != errs.CodePLTValidationFailed {
		t.Fatalf("显式 null 应 422 PLT_VALIDATION_FAILED，实际 %d %s（body=%s）",
			rec.Code, p.Code, rec.Body.String())
	}
	if !hasFieldError(p, "parent_id") {
		t.Fatalf("422 应带 parent_id 字段错误，实际 %+v", p.Errors)
	}
	if repo.updateOK != 0 {
		t.Fatal("拒绝时不得触达仓储")
	}
}

// TestAdminUpdateProductGroupAbsentParentIsNoop 字段**缺失**仍是 no-op（不报错）。
//
// 与上一条成对：只测「null 报 422」不够——把两者都拒会让「只改名字」的
// 正常调用失败；把两者都放行则是原缺陷。必须区分。
func TestAdminUpdateProductGroupAbsentParentIsNoop(t *testing.T) {
	repo := &stubGroupWriter{
		candidates: map[uint64][]GroupRef{3: {{Level: 2, ID: 3}}},
		updated:    &ProductGroup{ID: 3, Level: 2, Name: "改名"},
	}
	f := adminGroupFetch(t, repo)
	rec := f.do(http.MethodPatch, "/admin/product_groups/3", `{"name":"改名"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("字段缺失应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if repo.updateIn.ParentID != nil {
		t.Fatalf("字段缺失不应带入 parent_id: %+v", repo.updateIn)
	}
}

// TestAdminCreateProductGroupExplicitNullParentIsRoot POST 的 `parent_id: null` 是合法的「一级」。
//
// 新建时 null 与缺失语义相同（都是「没有父」），契约也明确允许 null，
// 因此这里不能跟着 PATCH 一起拒。
func TestAdminCreateProductGroupExplicitNullParentIsRoot(t *testing.T) {
	repo := &stubGroupWriter{
		created: &ProductGroup{ID: 44, Level: 1, Name: "云计算", Visible: true},
	}
	f := adminGroupFetch(t, repo)
	rec := f.do(http.MethodPost, "/admin/product_groups", `{"name":"云计算","parent_id":null}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST 的 parent_id:null 应 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if repo.createIn.Level != 1 || repo.createIn.ParentID != nil {
		t.Fatalf("应新建一级分组，实际 level=%d parent=%v", repo.createIn.Level, repo.createIn.ParentID)
	}
}
