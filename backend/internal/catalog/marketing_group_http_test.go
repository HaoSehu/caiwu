package catalog

// 营销组端点的 HTTP 层单测（覆盖 marketing_group_http.go）。
//
// 每个端点都覆盖五类用例：
//
//	成功 / 401（缺 claims）/ 403（client 令牌）/ 404（不存在）/ 500（仓储故障）
//
// 其中 **404 对列表端点不成立**（列表没有单个资源的概念），改写为
// 「列表端点返回空数组而不是 null」——那是同一个风险的另一种表现：
// 前端拿到 null 后 `for...of` 会炸，而它看起来像「请求失败」而不是「没有数据」。
//
// 列表端点也没有路径参数，因此路径 ID 非法只测新建端点。
//
// # 为什么单独核对 product_ids 的序列化
//
// 空组必须输出 `[]` 而不是 `null`：这是前端 `.length` 与 `for...of` 的前提，
// 也是「创建成功但组是空的」与「创建成功且有成员」在 JSON 上唯一的区别。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 夹具 ──

// memMarketingGroupRepo 同时实现读与写两个接口的内存替身。
type memMarketingGroupRepo struct {
	// groups 是 List 的返回值；nil 时返回空切片。
	groups []MarketingGroup
	// listErr 非 nil 时 List 返回它。
	listErr error
	// createErr 非 nil 时 Create 返回它。
	createErr error
	// created 是 Create 成功时的返回值；nil 时按输入构造。
	created *MarketingGroup

	listCalls   int
	createCalls int
	lastInput   MarketingGroupCreateInput
}

func (m *memMarketingGroupRepo) ListMarketingGroups(_ context.Context) ([]MarketingGroup, error) {
	m.listCalls++
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.groups, nil
}

func (m *memMarketingGroupRepo) CreateMarketingGroup(
	_ context.Context, in MarketingGroupCreateInput,
) (*MarketingGroup, error) {
	m.createCalls++
	m.lastInput = in
	if m.createErr != nil {
		return nil, m.createErr
	}
	if m.created != nil {
		return m.created, nil
	}
	createdAt := testCatalogTime()
	return &MarketingGroup{
		ID:         21,
		Name:       in.Name,
		ProductIDs: append([]uint64{}, in.ProductIDs...),
		CreatedAt:  &createdAt,
	}, nil
}

// marketingFetch 组装一个只挂 MountAdminMarketingGroups 的 router。
type marketingFetch struct {
	router *chi.Mux
}

// newMarketingFetch 构造测试 router。
func newMarketingFetch(t *testing.T, claims *authz.Claims, repo *memMarketingGroupRepo) (*marketingFetch, *memMarketingGroupRepo) {
	t.Helper()
	if repo == nil {
		repo = &memMarketingGroupRepo{}
	}
	svc, err := NewMarketingGroupService(repo, repo)
	if err != nil {
		t.Fatalf("NewMarketingGroupService: %v", err)
	}
	h, err := NewMarketingGroupHandler(MarketingGroupDeps{
		Groups: svc,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if claims == nil {
				return nil, false
			}
			return claims, true
		},
	})
	if err != nil {
		t.Fatalf("NewMarketingGroupHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountAdminMarketingGroups(r)
	return &marketingFetch{router: r}, repo
}

// do 发起一次请求。
func (f *marketingFetch) do(method, target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec
}

// ── 鉴权 ──

// TestMarketingGroupRequiresAdmin 两条端点逐一验证 401 / 403。
func TestMarketingGroupRequiresAdmin(t *testing.T) {
	endpoints := []struct{ method, path, body string }{
		{http.MethodGet, "/admin/marketing_groups", ""},
		{http.MethodPost, "/admin/marketing_groups", `{"name":"双十一组","product_ids":["9"]}`},
	}
	for _, ep := range endpoints {
		t.Run(ep.method+" "+ep.path, func(t *testing.T) {
			// 无 claims → 401
			f, probe := newMarketingFetch(t, nil, &memMarketingGroupRepo{})
			rec := f.do(ep.method, ep.path, ep.body)
			requireProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated, "缺 claims")
			if probe.listCalls != 0 || probe.createCalls != 0 {
				t.Errorf("未认证请求不得触达仓储")
			}

			// client 令牌 → 403
			f, probe = newMarketingFetch(t, clientClaims("42"), &memMarketingGroupRepo{})
			rec = f.do(ep.method, ep.path, ep.body)
			requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "client 令牌")
			if probe.listCalls != 0 || probe.createCalls != 0 {
				t.Errorf("越权请求不得触达仓储")
			}
		})
	}
}

// ── 列表 ──

// TestMarketingGroupListSuccess200 列表成功：`{data: [...]}` + 成员 ID 字符串化。
func TestMarketingGroupListSuccess200(t *testing.T) {
	createdAt := testCatalogTime()
	repo := &memMarketingGroupRepo{groups: []MarketingGroup{
		{ID: 3, Name: "双十一组", SortOrder: 0, ProductIDs: []uint64{7, 9}, CreatedAt: &createdAt},
		{ID: 4, Name: "空组", SortOrder: 5, ProductIDs: []uint64{}},
	}}
	f, probe := newMarketingFetch(t, adminClaims(), repo)
	rec := f.do(http.MethodGet, "/admin/marketing_groups", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Code int `json:"code"`
		Data []struct {
			ID         string   `json:"id"`
			Name       string   `json:"name"`
			ProductIDs []string `json:"product_ids"`
			CreatedAt  *string  `json:"created_at"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是信封形状: %v（%s）", err, rec.Body.String())
	}
	if body.Code != 0 {
		t.Errorf("成功信封 code 应为 0，实际 %d", body.Code)
	}
	if len(body.Data) != 2 {
		t.Fatalf("应返回 2 个组，实际 %d", len(body.Data))
	}
	if body.Data[0].ID != "3" || body.Data[0].Name != "双十一组" {
		t.Errorf("首个组字段不正确: %+v", body.Data[0])
	}
	if len(body.Data[0].ProductIDs) != 2 ||
		body.Data[0].ProductIDs[0] != "7" || body.Data[0].ProductIDs[1] != "9" {
		t.Errorf("成员 ID 应为十进制字符串 [7 9]，实际 %v", body.Data[0].ProductIDs)
	}
	if probe.listCalls != 1 {
		t.Errorf("应调用一次列表仓储，实际 %d", probe.listCalls)
	}
}

// TestMarketingGroupListEmptyIsArray 空列表输出 `[]` 而不是 `null`。
func TestMarketingGroupListEmptyIsArray(t *testing.T) {
	f, _ := newMarketingFetch(t, adminClaims(), &memMarketingGroupRepo{groups: nil})
	rec := f.do(http.MethodGet, "/admin/marketing_groups", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Fatalf("空列表应序列化为 []，实际 %s", rec.Body.String())
	}
}

// TestMarketingGroupEmptyProductIDsIsArray 空组的 product_ids 输出 `[]`。
func TestMarketingGroupEmptyProductIDsIsArray(t *testing.T) {
	repo := &memMarketingGroupRepo{groups: []MarketingGroup{{ID: 4, Name: "空组"}}}
	f, _ := newMarketingFetch(t, adminClaims(), repo)
	rec := f.do(http.MethodGet, "/admin/marketing_groups", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"product_ids":[]`) {
		t.Fatalf("空组的 product_ids 应为 []，实际 %s", rec.Body.String())
	}
}

// TestMarketingGroupListInternalError 列表仓储故障 → 500。
func TestMarketingGroupListInternalError(t *testing.T) {
	f, _ := newMarketingFetch(t, adminClaims(), &memMarketingGroupRepo{listErr: errMarketingBoom})
	rec := f.do(http.MethodGet, "/admin/marketing_groups", "")
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "列表仓储故障")
}

// ── 新建 ──

// TestMarketingGroupCreateSuccess201 新建成功：201 + Location + 回显成员。
func TestMarketingGroupCreateSuccess201(t *testing.T) {
	f, probe := newMarketingFetch(t, adminClaims(), &memMarketingGroupRepo{})
	rec := f.do(http.MethodPost, "/admin/marketing_groups",
		`{"name":"双十一组","product_ids":["9","7"]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	// Location 指向集合本身：契约里没有「按 ID 取单个营销组」的端点，
	// 拼 `/<id>` 会给出一个恒 404 的死链（见 marketingGroupLocationPrefix 注释）。
	if loc := rec.Header().Get("Location"); loc != "/api/v1/admin/marketing_groups" {
		t.Fatalf("Location 应指向集合（契约无单组端点），实际 %q", loc)
	}
	if probe.createCalls != 1 {
		t.Errorf("应调用一次创建仓储，实际 %d", probe.createCalls)
	}
	if probe.lastInput.Name != "双十一组" {
		t.Errorf("名称未透传，实际 %q", probe.lastInput.Name)
	}
	if len(probe.lastInput.ProductIDs) != 2 {
		t.Errorf("商品 ID 数量不正确: %v", probe.lastInput.ProductIDs)
	}
}

// TestMarketingGroupCreateDedupsProductIDs 重复商品 ID 去重而不是 422。
//
// 前端从多选框回传时重复 ID 很常见；把它判成 422 属于无谓的严格。
func TestMarketingGroupCreateDedupsProductIDs(t *testing.T) {
	f, probe := newMarketingFetch(t, adminClaims(), &memMarketingGroupRepo{})
	rec := f.do(http.MethodPost, "/admin/marketing_groups",
		`{"name":"组","product_ids":["9","9","7","7"]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if len(probe.lastInput.ProductIDs) != 2 {
		t.Fatalf("应去重成 2 个 ID，实际 %v", probe.lastInput.ProductIDs)
	}
}

// TestMarketingGroupCreateEmptyProducts 允许不圈品（空组是合法状态）。
func TestMarketingGroupCreateEmptyProducts(t *testing.T) {
	f, probe := newMarketingFetch(t, adminClaims(), &memMarketingGroupRepo{})
	rec := f.do(http.MethodPost, "/admin/marketing_groups", `{"name":"先建个空组"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if len(probe.lastInput.ProductIDs) != 0 {
		t.Errorf("未传 product_ids 时应为空，实际 %v", probe.lastInput.ProductIDs)
	}
	if !strings.Contains(rec.Body.String(), `"product_ids":[]`) {
		t.Errorf("响应应回显空数组，实际 %s", rec.Body.String())
	}
}

// TestMarketingGroupCreateValidation 参数校验失败 → 422，且不触达仓储。
func TestMarketingGroupCreateValidation(t *testing.T) {
	cases := []struct{ name, body string }{
		{"缺名称", `{"product_ids":["9"]}`},
		{"空白名称", `{"name":"   "}`},
		{"商品 ID 非数字", `{"name":"组","product_ids":["abc"]}`},
		{"商品 ID 为 0", `{"name":"组","product_ids":["0"]}`},
		{"未知字段", `{"name":"组","sort_order":1}`},
		{"名称超长", `{"name":"` + strings.Repeat("长", marketingGroupNameMaxRunes+1) + `"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, probe := newMarketingFetch(t, adminClaims(), &memMarketingGroupRepo{})
			rec := f.do(http.MethodPost, "/admin/marketing_groups", tc.body)
			requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, tc.name)
			if probe.createCalls != 0 {
				t.Errorf("%s 不得触达仓储", tc.name)
			}
		})
	}
}

// TestMarketingGroupCreateNameConflict 名称冲突 → 409。
func TestMarketingGroupCreateNameConflict(t *testing.T) {
	f, _ := newMarketingFetch(t, adminClaims(),
		&memMarketingGroupRepo{createErr: ErrMarketingGroupNameConflict})
	rec := f.do(http.MethodPost, "/admin/marketing_groups", `{"name":"已存在"}`)
	requireProblem(t, rec, http.StatusConflict, errs.CodeIDNConflict, "名称冲突")
}

// TestMarketingGroupCreateProductMissing 商品不存在/已软删 → 409。
func TestMarketingGroupCreateProductMissing(t *testing.T) {
	f, _ := newMarketingFetch(t, adminClaims(),
		&memMarketingGroupRepo{createErr: ErrMarketingGroupProductMissing})
	rec := f.do(http.MethodPost, "/admin/marketing_groups",
		`{"name":"组","product_ids":["9"]}`)
	requireProblem(t, rec, http.StatusConflict, errs.CodeIDNConflict, "商品缺失")
}

// TestMarketingGroupCreateInternalError 未识别的仓储故障 → 500。
func TestMarketingGroupCreateInternalError(t *testing.T) {
	f, _ := newMarketingFetch(t, adminClaims(),
		&memMarketingGroupRepo{createErr: errMarketingBoom})
	rec := f.do(http.MethodPost, "/admin/marketing_groups", `{"name":"组"}`)
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "仓储故障")
}

// ── 构造函数 fail-closed ──

// TestNewMarketingGroupHandlerFailClosed 依赖缺失时拒绝构造。
func TestNewMarketingGroupHandlerFailClosed(t *testing.T) {
	repo := &memMarketingGroupRepo{}
	svc, err := NewMarketingGroupService(repo, repo)
	if err != nil {
		t.Fatalf("NewMarketingGroupService: %v", err)
	}
	if _, err := NewMarketingGroupHandler(MarketingGroupDeps{}); err == nil {
		t.Error("Groups 与 ClaimsFrom 都为 nil 时应拒绝构造")
	}
	if _, err := NewMarketingGroupHandler(MarketingGroupDeps{Groups: svc}); err == nil {
		t.Error("ClaimsFrom 为 nil 时应拒绝构造")
	}
	if _, err := NewMarketingGroupHandler(MarketingGroupDeps{
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) { return nil, false },
	}); err == nil {
		t.Error("Groups 为 nil 时应拒绝构造")
	}
}

// TestNewMarketingGroupServiceFailClosed 任一依赖为 nil 时拒绝构造。
func TestNewMarketingGroupServiceFailClosed(t *testing.T) {
	repo := &memMarketingGroupRepo{}
	if _, err := NewMarketingGroupService(nil, repo); err == nil {
		t.Error("nil reader 时应拒绝构造")
	}
	if _, err := NewMarketingGroupService(repo, nil); err == nil {
		t.Error("nil writer 时应拒绝构造")
	}
}

// errMarketingBoom 是一个未识别的仓储故障（模拟连接断开）。
var errMarketingBoom = &marketingBoomError{}

type marketingBoomError struct{}

func (*marketingBoomError) Error() string { return "boom: connection reset" }

// testCatalogTime 返回一个固定的测试时刻。
//
// 用固定值而不是 time.Now()：响应里 `created_at` 的 RFC3339 文本可预测，
// 断言才能写死字符串；用 now 会让「格式对但值变了」与「值对但时区错」
// 混在同一个失败里。
func testCatalogTime() time.Time {
	return time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
}
