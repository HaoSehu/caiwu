package menuprofiles

// 菜单模板更新端点的测试（域 + HTTP）。
//
// # 这份测试要钉死的四件事
//
//  1. **既有动作白名单必须被保留**：契约请求体没有 action_whitelist，
//     照搬「整份替换」会把白名单清成 NULL（= 放宽权限）。这是本端点
//     唯一有业务风险的决策，必须有一条用例专门证明它。
//  2. **首次配置时白名单为 nil**：没有既有行 → 落 NULL（不额外限制），
//     **不是** `[]`（禁止全部动作）。两者的区别是权限语义。
//  3. 空分群 / 空菜单 → 422（本层），且**不触碰仓储**（不能因为一次
//     非法请求写出一份空菜单）。
//  4. 身份：缺 claims → 401；client 令牌 → 403。
//
// 本端点**没有** 404：分群来自 body，「还没有模板」是正常状态。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 夹具 ──────────────────────────────────────────────────────────

// fakeRepo 是 Repository 的内存实现。
type fakeRepo struct {
	// existing 是 Get 的返回值；nil 表示该分群还没有模板。
	existing *Profile
	getErr   error
	saveErr  error

	// 调用记录。
	getCalls    int
	saveCalls   int
	lastWrite   Write
	lastGetType string
}

func (f *fakeRepo) Get(_ context.Context, customerType string) (*Profile, error) {
	f.getCalls++
	f.lastGetType = customerType
	if f.getErr != nil {
		return nil, f.getErr
	}
	return f.existing, nil
}

func (f *fakeRepo) Save(_ context.Context, in Write) (*Profile, error) {
	f.saveCalls++
	f.lastWrite = in
	if f.saveErr != nil {
		return nil, f.saveErr
	}
	// 模拟落库：返回写入内容 + 自增版本号。
	return &Profile{
		ID:              9,
		CustomerType:    in.CustomerType,
		MenuKeys:        in.MenuKeys,
		ActionWhitelist: in.ActionWhitelist,
		Version:         3,
		CreatedAt:       time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC),
		UpdatedAt:       time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC),
	}, nil
}

// adminClaims 返回固定管理端身份访问器。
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
func newRouter(t *testing.T, repo Repository, claims func(context.Context) (*authz.Claims, bool),
) chi.Router {
	t.Helper()
	svc, err := NewService(ServiceDeps{Repository: repo})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	h, err := NewHandler(Deps{Service: svc, ClaimsFrom: claims})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return h.Routes()
}

// doJSON 执行一次 PUT（带 JSON body）。
func doJSON(r chi.Router, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// do 执行一次无 body 的请求。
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

// problemCode 取 problem+json 的 code，并核对 HTTP 状态码与 Content-Type。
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

const savePath = "/admin/serviceconsole/menu_profiles"

// ── 构造器 ────────────────────────────────────────────────────────

// TestConstructorsFailClosed 缺依赖即拒绝。
func TestConstructorsFailClosed(t *testing.T) {
	if _, err := NewService(ServiceDeps{}); err == nil {
		t.Fatal("Repository 为 nil 时必须报错")
	}
	svc, err := NewService(ServiceDeps{Repository: &fakeRepo{}})
	if err != nil {
		t.Fatalf("完整依赖应构造成功: %v", err)
	}
	if _, err := NewHandler(Deps{ClaimsFrom: adminClaims()}); err == nil {
		t.Fatal("Service 为 nil 时必须报错")
	}
	if _, err := NewHandler(Deps{Service: svc}); err == nil {
		t.Fatal("ClaimsFrom 为 nil 时必须报错")
	}
}

// TestZeroValueServiceRejects 零值服务报错而不是 panic。
func TestZeroValueServiceRejects(t *testing.T) {
	var svc Service
	if _, err := svc.Save(context.Background(), SaveInput{
		CustomerType: "personal", MenuKeys: []string{"dashboard"},
	}); err == nil {
		t.Fatal("零值 Service 必须报错")
	}
}

// ── 业务核心：白名单保留 ──────────────────────────────────────────

// TestSavePreservesExistingActionWhitelist 只改菜单键时，既有白名单必须原样带回去。
//
// 这条用例是本端点存在的理由：若白名单被清成 nil（NULL = 不额外限制），
// 一次「隐藏几个菜单」的操作会**放宽**动作权限。
func TestSavePreservesExistingActionWhitelist(t *testing.T) {
	repo := &fakeRepo{existing: &Profile{
		ID:              9,
		CustomerType:    "personal",
		MenuKeys:        []string{"dashboard", "help"},
		ActionWhitelist: []string{"power", "vnc"},
		Version:         2,
	}}
	r := newRouter(t, repo, adminClaims())

	rec := doJSON(r, savePath,
		`{"customer_type":"personal","menu_keys":["services","help"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if repo.saveCalls != 1 {
		t.Fatalf("应写入一次，实际 %d", repo.saveCalls)
	}
	if got := repo.lastWrite.ActionWhitelist; len(got) != 2 ||
		got[0] != "power" || got[1] != "vnc" {
		t.Fatalf("既有白名单必须原样保留，实际 %#v", got)
	}
	if got := repo.lastWrite.MenuKeys; len(got) != 2 || got[0] != "services" {
		t.Fatalf("菜单键应为请求内容，实际 %#v", got)
	}

	// 响应里的白名单也必须回显（前端据此更新缓存）。
	body := decodeBody(t, rec.Body.Bytes())
	if body["code"] != float64(0) {
		t.Fatalf("信封 code 应为 0，实际 %v", body["code"])
	}
	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("data 应为对象，实际 %T", body["data"])
	}
	wl, ok := data["action_whitelist"].([]any)
	if !ok || len(wl) != 2 || wl[0] != "power" {
		t.Fatalf("响应 action_whitelist 不符：%v", data["action_whitelist"])
	}
	if data["version"] != float64(3) {
		t.Fatalf("version 应为 3，实际 %v", data["version"])
	}
	if data["id"] != "9" {
		t.Fatalf("id 应为字符串 \"9\"，实际 %v（%T）", data["id"], data["id"])
	}
}

// TestSavePreservesExplicitEmptyWhitelist 既有白名单是 `[]`（禁止全部动作）时也必须保留。
func TestSavePreservesExplicitEmptyWhitelist(t *testing.T) {
	repo := &fakeRepo{existing: &Profile{
		ID: 9, CustomerType: "enterprise",
		MenuKeys:        []string{"dashboard"},
		ActionWhitelist: []string{},
		Version:         1,
	}}
	r := newRouter(t, repo, adminClaims())
	rec := doJSON(r, savePath,
		`{"customer_type":"enterprise","menu_keys":["services"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if repo.lastWrite.ActionWhitelist == nil {
		t.Fatal("既有空白名单（禁止全部动作）不得被归一成 nil（不额外限制）")
	}
	if len(repo.lastWrite.ActionWhitelist) != 0 {
		t.Fatalf("空白名单长度应为 0，实际 %#v", repo.lastWrite.ActionWhitelist)
	}
}

// TestSaveFirstTimeWhitelistIsNil 首次配置（无既有行）：白名单必须是 nil。
func TestSaveFirstTimeWhitelistIsNil(t *testing.T) {
	repo := &fakeRepo{existing: nil}
	r := newRouter(t, repo, adminClaims())
	rec := doJSON(r, savePath,
		`{"customer_type":"channel","menu_keys":["dashboard"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if repo.lastWrite.ActionWhitelist != nil {
		t.Fatalf("首次配置的白名单必须是 nil（落 SQL NULL），实际 %#v",
			repo.lastWrite.ActionWhitelist)
	}
	// 响应注意区分「字段是 null」与「字段是空数组」。
	data := decodeBody(t, rec.Body.Bytes())["data"].(map[string]any)
	if v, has := data["action_whitelist"]; !has || v != nil {
		t.Fatalf("首次配置响应应为 action_whitelist:null，实际 %v（存在=%v）", v, has)
	}
}

// ── 参数校验（422）────────────────────────────────────────────────

// TestSaveRejectsBadInput 空分群 / 空菜单 → 422，且**不触碰仓储**。
func TestSaveRejectsBadInput(t *testing.T) {
	cases := []struct{ name, body, field string }{
		{"空分群", `{"customer_type":"","menu_keys":["dashboard"]}`, "customer_type"},
		{"空菜单", `{"customer_type":"personal","menu_keys":[]}`, "menu_keys"},
		{"缺菜单", `{"customer_type":"personal"}`, "menu_keys"},
		{"未知字段", `{"customer_type":"personal","menu_keys":["dashboard"],"extra":1}`, "body"},
		{"非法 JSON", `{`, "body"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &fakeRepo{}
			r := newRouter(t, repo, adminClaims())
			rec := doJSON(r, savePath, tc.body)
			code := problemCode(t, rec, http.StatusUnprocessableEntity)
			if code != "PLT_VALIDATION_FAILED" {
				t.Fatalf("错误码应为 PLT_VALIDATION_FAILED，实际 %q", code)
			}
			if repo.saveCalls != 0 {
				t.Errorf("非法请求不得写库，实际写入 %d 次", repo.saveCalls)
			}
			if repo.getCalls != 0 {
				t.Errorf("非法请求不得读库，实际读取 %d 次", repo.getCalls)
			}
		})
	}
}

// TestSavePropagatesDomainValidation 桥接层的 422（如菜单键字符集）原样透传。
func TestSavePropagatesDomainValidation(t *testing.T) {
	repo := &fakeRepo{saveErr: errs.New(errs.CodePLTValidationFailed,
		"菜单键 \"Bad Key\" 含非法字符（仅允许小写字母、数字、-、_）").
		WithFields(errs.FieldError{Field: "menu_keys", Message: "含非法字符"})}
	r := newRouter(t, repo, adminClaims())
	rec := doJSON(r, savePath,
		`{"customer_type":"personal","menu_keys":["Bad Key"]}`)
	code := problemCode(t, rec, http.StatusUnprocessableEntity)
	if code != "PLT_VALIDATION_FAILED" {
		t.Fatalf("错误码应为 PLT_VALIDATION_FAILED，实际 %q", code)
	}
	if !strings.Contains(rec.Body.String(), "menu_keys") {
		t.Errorf("字段级 errors 必须透出，实际 %s", rec.Body.String())
	}
}

// TestSaveReadFailureIs500 读既有行失败 → 500（不得继续写，否则白名单会被清空）。
func TestSaveReadFailureIs500(t *testing.T) {
	repo := &fakeRepo{getErr: errors.New("dial tcp 10.0.0.1:3306: connection refused")}
	r := newRouter(t, repo, adminClaims())
	rec := doJSON(r, savePath, `{"customer_type":"personal","menu_keys":["dashboard"]}`)
	code := problemCode(t, rec, http.StatusInternalServerError)
	if code != "PLT_INTERNAL" {
		t.Fatalf("错误码应为 PLT_INTERNAL，实际 %q", code)
	}
	if repo.saveCalls != 0 {
		t.Errorf("读取失败时不得写库（否则会用 nil 白名单覆盖既有值）")
	}
	if strings.Contains(rec.Body.String(), "10.0.0.1") {
		t.Fatal("响应体不得包含内部故障原文")
	}
}

// TestSaveWriteFailureIs500 写入失败 → 500，且不含内部原文。
func TestSaveWriteFailureIs500(t *testing.T) {
	repo := &fakeRepo{saveErr: errors.New("Error 1205: Lock wait timeout exceeded")}
	r := newRouter(t, repo, adminClaims())
	rec := doJSON(r, savePath, `{"customer_type":"personal","menu_keys":["dashboard"]}`)
	code := problemCode(t, rec, http.StatusInternalServerError)
	if code != "PLT_INTERNAL" {
		t.Fatalf("错误码应为 PLT_INTERNAL，实际 %q", code)
	}
	if strings.Contains(rec.Body.String(), "Lock wait") {
		t.Fatal("响应体不得包含内部故障原文")
	}
}

// TestSaveNilResultIs500 适配器返回 (nil, nil) → 500（违约）。
func TestSaveNilResultIs500(t *testing.T) {
	repo := &nilResultRepo{}
	svc, err := NewService(ServiceDeps{Repository: repo})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	h, err := NewHandler(Deps{Service: svc, ClaimsFrom: adminClaims()})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	rec := doJSON(h.Routes(), savePath, `{"customer_type":"personal","menu_keys":["dashboard"]}`)
	problemCode(t, rec, http.StatusInternalServerError)
}

// nilResultRepo 是「Save 返回 (nil, nil)」的违约实现。
type nilResultRepo struct{}

func (nilResultRepo) Get(context.Context, string) (*Profile, error) { return nil, nil }
func (nilResultRepo) Save(context.Context, Write) (*Profile, error) { return nil, nil }

// ── 身份 ──────────────────────────────────────────────────────────

// TestRequiresAdminClaims 缺 claims → 401；client 令牌 → 403。
func TestRequiresAdminClaims(t *testing.T) {
	body := `{"customer_type":"personal","menu_keys":["dashboard"]}`
	t.Run("缺 claims 返回 401", func(t *testing.T) {
		repo := &fakeRepo{}
		r := newRouter(t, repo, func(context.Context) (*authz.Claims, bool) { return nil, false })
		code := problemCode(t, doJSON(r, savePath, body), http.StatusUnauthorized)
		if code != "IDN_UNAUTHENTICATED" {
			t.Fatalf("错误码应为 IDN_UNAUTHENTICATED，实际 %q", code)
		}
		if repo.saveCalls != 0 {
			t.Error("未认证请求不得写库")
		}
	})
	t.Run("client 令牌返回 403", func(t *testing.T) {
		repo := &fakeRepo{}
		r := newRouter(t, repo, clientClaims())
		code := problemCode(t, doJSON(r, savePath, body), http.StatusForbidden)
		if code != "IDN_FORBIDDEN" {
			t.Fatalf("错误码应为 IDN_FORBIDDEN，实际 %q", code)
		}
		if repo.saveCalls != 0 {
			t.Error("会员端令牌不得写库")
		}
	})
}

// TestMethodNotAllowed 非 PUT → 405。
func TestMethodNotAllowed(t *testing.T) {
	r := newRouter(t, &fakeRepo{}, adminClaims())
	rec := do(r, http.MethodGet, savePath)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET 应为 405，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// ── 视图映射 ──────────────────────────────────────────────────────

// TestNewProfileDTO 字段映射：ID 字符串、菜单非 nil、白名单 nil/[] 区分。
func TestNewProfileDTO(t *testing.T) {
	created := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	p := &Profile{
		ID: 7, CustomerType: "personal",
		MenuKeys: []string{"dashboard"}, ActionWhitelist: nil,
		Version: 2, CreatedAt: created, UpdatedAt: created,
	}
	dto := newProfileDTO(p)
	if dto.ID != "7" {
		t.Errorf("ID 应为 \"7\"，实际 %q", dto.ID)
	}
	if dto.ActionWhitelist != nil {
		t.Errorf("nil 白名单必须保持 nil（序列化为 null），实际 %v", dto.ActionWhitelist)
	}
	if dto.CreatedAt != "2026-11-20T08:00:00Z" {
		t.Errorf("created_at 应为 RFC3339 UTC，实际 %q", dto.CreatedAt)
	}

	// 空切片 ≠ nil。
	empty := newProfileDTO(&Profile{ID: 1, MenuKeys: []string{}, ActionWhitelist: []string{}})
	if empty.ActionWhitelist == nil || len(*empty.ActionWhitelist) != 0 {
		t.Errorf("空白名单必须序列化为 []，实际 %v", empty.ActionWhitelist)
	}
	if empty.MenuKeys == nil {
		t.Error("menu_keys 必须序列化为 [] 而不是 null")
	}
}

// TestNewProfileDTONilReturnsSafeShape nil 输入不得 panic。
func TestNewProfileDTONilReturnsSafeShape(t *testing.T) {
	dto := newProfileDTO(nil)
	if dto.MenuKeys == nil {
		t.Error("menu_keys 应为 []")
	}
	if dto.ID != "" {
		t.Errorf("nil 输入的 ID 应为空串，实际 %q", dto.ID)
	}
}

// TestCloneStringsKeepsNilAndCopies 独立副本、nil 保持 nil。
func TestCloneStringsKeepsNilAndCopies(t *testing.T) {
	if cloneStrings(nil) != nil {
		t.Error("nil 必须保持 nil")
	}
	src := []string{"a", "b"}
	cp := cloneStrings(src)
	cp[0] = "changed"
	if src[0] != "a" {
		t.Error("cloneStrings 必须返回独立副本")
	}
}
