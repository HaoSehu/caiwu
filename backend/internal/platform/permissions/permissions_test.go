package permissions

// 权限目录的测试：目录自洽性 + HTTP 层四类边界。
//
// # 目录自洽性为什么值得测
//
// 目录是**代码常量**，它错的时候不会报错——只会让前端少渲染一个入口，
// 或者让某个权限码永远无法被授予。因此这里钉死四件事：
//
//  1. 80 个码、24 个组、无重复（与旧库 `AdminPermissions` 逐条对齐）；
//  2. 每个码都匹配 `group.action` 格式（`*` 除外）——
//     `identity.ValidatePermissionCode` 会用它校验角色保存，格式不对的码
//     永远存不进角色表；
//  3. 每个码的 group 都在 groupLabels 里登记（否则目录里它会被排到末尾
//     且没有中文组名）；
//  4. 高危档与旧库的高危清单一致（风险档错判会让一个资金权限看起来人畜无害）。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
)

// adminClaims 返回固定管理端身份访问器（主体恒为 "42"）。
func adminClaims() func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "42", Type: authz.TypAdmin, ID: "jti-a"}, true
	}
}

// clientClaims 返回会员端身份访问器（用于 403 用例）。
func clientClaims() func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "508", Type: authz.TypClient, ID: "jti-c"}, true
	}
}

// newRouter 构造只含本域路由的 router。
func newRouter(t *testing.T, claims func(context.Context) (*authz.Claims, bool)) chi.Router {
	t.Helper()
	h, err := NewHandler(Deps{ClaimsFrom: claims})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return h.Routes()
}

// do 执行一次请求。
func do(r chi.Router, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, http.NoBody)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// decodeBody 解析响应体。
func decodeBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("响应不是合法 JSON: %v\n%s", err, body)
	}
	return m
}

// problemCode 取 problem+json 的 code，并核对 HTTP 状态码。
func problemCode(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) string {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("状态码应为 %d，实际 %d（body=%s）", wantStatus, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Errorf("Content-Type 应为 problem+json，实际 %q", ct)
	}
	body := decodeBody(t, rec.Body.Bytes())
	code, ok := body["code"].(string)
	if !ok {
		t.Fatalf("problem 响应缺 code 字段: %s", rec.Body.String())
	}
	return code
}

// ── 目录自洽性 ────────────────────────────────────────────────────

// codePattern 是权限码格式（与 identity.permissionCodeRe 同口径）。
var codePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*(?:\.[a-z][a-z0-9_]*)+$`)

// TestCatalogSizeMatchesLegacy 目录规模 = 旧库 80 个码 + 1 个**有意新增**。
//
// 新增的是 `verification.review`（审核实名认证，RiskHigh）。原因：旧库把
// approve / reject 挂在 `verification.list`（低风险只读）上，等于「能看实名
// 列表就能替客户通过审核」——实名校验是风控与合规关卡，必须单独授权。
//
// 这是**显式偏离**，不是漂移：任何后续新增都必须在这里显式 +1 并写明理由，
// 否则该测试会红。数量本身不是目的，「每一处偏离都被看见」才是。
func TestCatalogSizeMatchesLegacy(t *testing.T) {
	const want = 81 // 旧库 80 + verification.review
	if got := len(catalog); got != want {
		t.Fatalf("权限码数量应为 %d（旧库 80 + 1 项有意新增），实际 %d", want, got)
	}
	if got := len(All()); got != want {
		t.Fatalf("All() 应返回 %d 个码，实际 %d", want, got)
	}
}

// TestCatalogHasNoDuplicates 无重复码（重复会让计数虚高、前端渲染两次）。
func TestCatalogHasNoDuplicates(t *testing.T) {
	seen := make(map[string]struct{}, len(catalog))
	for _, p := range catalog {
		if _, dup := seen[p.Code]; dup {
			t.Fatalf("权限码重复：%q", p.Code)
		}
		seen[p.Code] = struct{}{}
	}
}

// TestCatalogCodesMatchFormat 除通配符外全部匹配 `group.action`。
//
// 格式不对的码会被 `identity.ValidatePermissionCode` 拒绝，
// 表现为「目录里有、角色保存时 422」——一个自相矛盾的权限目录。
func TestCatalogCodesMatchFormat(t *testing.T) {
	for _, p := range catalog {
		if p.Code == "*" {
			continue
		}
		if !codePattern.MatchString(p.Code) {
			t.Errorf("权限码格式非法（要求 group.action 全小写）：%q", p.Code)
		}
	}
}

// TestCatalogGroupsAreRegistered 每个码的分组都在 groupLabels 里。
func TestCatalogGroupsAreRegistered(t *testing.T) {
	registered := make(map[string]struct{}, len(groupLabels))
	for _, g := range groupLabels {
		if _, dup := registered[g.Code]; dup {
			t.Fatalf("分组重复：%q", g.Code)
		}
		registered[g.Code] = struct{}{}
	}
	for _, p := range catalog {
		if _, ok := registered[p.Group]; !ok {
			t.Errorf("权限码 %q 的分组 %q 未在 groupLabels 登记（会被排到末尾且无中文名）",
				p.Code, p.Group)
		}
	}
}

// TestGroupLabelsHaveNoEmptyValues 分组码与中文名都不为空。
func TestGroupLabelsHaveNoEmptyValues(t *testing.T) {
	for i, g := range groupLabels {
		if strings.TrimSpace(g.Code) == "" {
			t.Errorf("第 %d 个分组的分组码为空", i)
		}
		if strings.TrimSpace(g.Label) == "" {
			t.Errorf("分组 %q 的中文名为空", g.Code)
		}
	}
}

// TestEveryPermissionHasName 每个权限码都有非空中文名。
func TestEveryPermissionHasName(t *testing.T) {
	for _, p := range catalog {
		if strings.TrimSpace(p.Name) == "" {
			t.Errorf("权限码 %q 缺中文名（目录是给人看的）", p.Code)
		}
	}
}

// TestRiskLevelsAreValid 风险档只允许 low / medium / high。
func TestRiskLevelsAreValid(t *testing.T) {
	valid := map[string]struct{}{RiskLow: {}, RiskMedium: {}, RiskHigh: {}}
	for _, p := range catalog {
		if _, ok := valid[p.Risk]; !ok {
			t.Errorf("权限码 %q 的风险档非法：%q", p.Code, p.Risk)
		}
	}
}

// TestHighRiskSetMatchesLegacy 高危清单与旧库 `riskLevel()` 的 high 分支一致。
//
// 少一个高危码 = 一个资金写入权限在目录里看起来「不危险」；
// 多一个 = 前端把普通只读标红，运营会很快学会忽略红色。
func TestHighRiskSetMatchesLegacy(t *testing.T) {
	want := []string{
		"*",
		"role.manage", "staff.manage",
		"settings.manage", "settings.secret_reveal",
		"database.manage",
		"supplier.secret_reveal", "integration_plugin.secret_reveal",
		"privacy.view_raw",
		"finance.withdraw", "user.recharge", "finance.manual_reversal",
		"finance.refund",
		"order.manual_entry", "invoice.manual_entry",
		"verification.unbind",
		// 有意新增：审核实名是写操作，必须与「查看」分开授权。
		"verification.review",
		"coupon.grant", "coupon.high_value_grant",
		"user.login_as",
		"release.publish", "release.rollback", "release.approve",
		"sms_package.adjust",
		"schedule.retry", "schedule.queue_manage",
	}
	sort.Strings(want)

	got := make([]string, 0, len(want))
	for _, p := range catalog {
		if p.HighRisk() {
			got = append(got, p.Code)
		}
	}
	sort.Strings(got)

	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("高危权限集合不一致\n实际: %v\n期望: %v", got, want)
	}
}

// TestIsKnownCoversCatalogAndWildcard IsKnown 覆盖全部码（含 `*`）。
func TestIsKnownCoversCatalogAndWildcard(t *testing.T) {
	for _, code := range All() {
		if !IsKnown(code) {
			t.Errorf("IsKnown(%q) 应为 true", code)
		}
	}
	if !IsKnown("*") {
		t.Error("IsKnown(\"*\") 应为 true（超管的合法取值）")
	}
	for _, bogus := range []string{"", "user", "user.", ".manage", "nope.nothing"} {
		if IsKnown(bogus) {
			t.Errorf("IsKnown(%q) 应为 false", bogus)
		}
	}
}

// TestGroupsOrderIsStable 分组顺序与 groupLabels 一致。
func TestGroupsOrderIsStable(t *testing.T) {
	groups := Groups()
	if len(groups) != len(groupLabels) {
		t.Fatalf("Groups() 应返回 %d 组，实际 %d", len(groupLabels), len(groups))
	}
	for i, g := range groups {
		if g.Code != groupLabels[i].Code {
			t.Fatalf("第 %d 组应为 %q，实际 %q", i, groupLabels[i].Code, g.Code)
		}
		if g.Name != groupLabels[i].Label {
			t.Fatalf("第 %d 组中文名应为 %q，实际 %q", i, groupLabels[i].Label, g.Name)
		}
	}
}

// TestGroupsCoverEveryPermission 每个权限码都落在某个分组里（无遗漏）。
func TestGroupsCoverEveryPermission(t *testing.T) {
	sum := 0
	for _, g := range Groups() {
		sum += len(g.Permissions)
		for _, item := range g.Permissions {
			if item.Description == "" {
				t.Errorf("权限码 %q 的 description 为空（契约要求可读说明）", item.Code)
			}
			if item.HighRisk != (item.Risk == RiskHigh) {
				t.Errorf("权限码 %q 的 high_risk 与 risk 不一致（%t vs %s）",
					item.Code, item.HighRisk, item.Risk)
			}
		}
	}
	if sum != len(catalog) {
		t.Fatalf("分组内权限码总数 %d 与目录 %d 不一致", sum, len(catalog))
	}
}

// TestGroupsEmptySliceNotNil 空分组输出空切片而不是 nil（序列化成 []）。
func TestGroupsEmptySliceNotNil(t *testing.T) {
	for _, g := range Groups() {
		if g.Permissions == nil {
			t.Fatalf("分组 %q 的 permissions 为 nil（应序列化成 []）", g.Code)
		}
	}
}

// ── HTTP 层 ──────────────────────────────────────────────────────

// TestRequiresAdminClaims 缺 claims → 401；client 令牌 → 403。
func TestRequiresAdminClaims(t *testing.T) {
	t.Run("缺 claims 返回 401", func(t *testing.T) {
		r := newRouter(t, func(context.Context) (*authz.Claims, bool) { return nil, false })
		code := problemCode(t, do(r, http.MethodGet, "/admin/permissions"), http.StatusUnauthorized)
		if code != "IDN_UNAUTHENTICATED" {
			t.Fatalf("错误码应为 IDN_UNAUTHENTICATED，实际 %q", code)
		}
	})
	t.Run("client 令牌返回 403", func(t *testing.T) {
		r := newRouter(t, clientClaims())
		code := problemCode(t, do(r, http.MethodGet, "/admin/permissions"), http.StatusForbidden)
		if code != "IDN_FORBIDDEN" {
			t.Fatalf("错误码应为 IDN_FORBIDDEN，实际 %q", code)
		}
	})
}

// TestListSuccess 成功路径：信封 + data 是分组数组。
func TestListSuccess(t *testing.T) {
	r := newRouter(t, adminClaims())
	rec := do(r, http.MethodGet, "/admin/permissions")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec.Body.Bytes())
	if body["code"] != float64(0) {
		t.Fatalf("信封 code 应为 0，实际 %v", body["code"])
	}
	data, ok := body["data"].([]any)
	if !ok {
		t.Fatalf("data 应为数组（信封 data = PermissionGroup[]），实际 %T", body["data"])
	}
	if len(data) != len(groupLabels) {
		t.Fatalf("分组数应为 %d，实际 %d", len(groupLabels), len(data))
	}
	// 第一组必须是超级权限，且含 `*`。
	first, ok := data[0].(map[string]any)
	if !ok {
		t.Fatalf("分组不是对象：%T", data[0])
	}
	if first["code"] != "system_root" {
		t.Fatalf("第一组应为 system_root，实际 %v", first["code"])
	}
	perms, ok := first["permissions"].([]any)
	if !ok || len(perms) != 1 {
		t.Fatalf("system_root 应恰有 1 条权限，实际 %v", first["permissions"])
	}
	p0 := perms[0].(map[string]any)
	if p0["code"] != "*" || p0["high_risk"] != true {
		t.Fatalf("通配符条目形状不对：%v", p0)
	}
}

// TestHandlerFailClosed 构造器缺依赖即拒绝。
func TestHandlerFailClosed(t *testing.T) {
	if _, err := NewHandler(Deps{}); err == nil {
		t.Fatal("ClaimsFrom 为 nil 时 NewHandler 必须报错")
	}
}

// TestMountPathMatchesContract 路由路径与契约一致。
func TestMountPathMatchesContract(t *testing.T) {
	r := newRouter(t, adminClaims())
	req := httptest.NewRequest(http.MethodGet, "/admin/permissions", http.NoBody)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code == http.StatusNotFound {
		t.Fatal("/admin/permissions 未注册（路由与契约漂移）")
	}
	// 错误方法应 405。
	rec2 := do(r, http.MethodPost, "/admin/permissions")
	if rec2.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /admin/permissions 应为 405，实际 %d", rec2.Code)
	}
}
