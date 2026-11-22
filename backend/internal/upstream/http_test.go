package upstream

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

	"caiwu/reconstruction/internal/platform/authz"
)

// ── 测试替身 ──

// fakeSupplierWriter 是 SupplierWriter 的内存实现。
//
// 它刻意不实现编码唯一性等业务规则：那些是真实写入服务的职责，
// 本层测试只关心「请求是否被正确映射 + 错误是否被正确映射为状态码」。
type fakeSupplierWriter struct {
	createErr error
	statusErr error
	// created 记录最近一次 Create 的入参，用于断言字段映射。
	created *Supplier
	// lastStatus 记录最近一次 SetStatus 的入参。
	lastStatus struct {
		id       uint64
		status   SupplierStatus
		operator *uint64
	}
	// updated 是 SetStatus 的返回资源。
	updated *Supplier
	// nextID 是 Create 回填的 ID。
	nextID uint64
}

func (f *fakeSupplierWriter) Create(_ context.Context, s *Supplier) (*Supplier, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	f.created = s
	clone := *s
	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	clone.ID = f.nextID
	if clone.ID == 0 {
		clone.ID = 1
	}
	clone.CreatedAt, clone.UpdatedAt = &now, &now
	return &clone, nil
}

func (f *fakeSupplierWriter) SetStatus(_ context.Context, id uint64, status SupplierStatus, operatorID *uint64) (*Supplier, error) {
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	f.lastStatus.id, f.lastStatus.status, f.lastStatus.operator = id, status, operatorID
	if f.updated != nil {
		clone := *f.updated
		clone.Status = status
		return &clone, nil
	}
	return &Supplier{ID: id, Name: "供应商", Code: "mcloud", Status: status}, nil
}

// recordingSupplierRepo 在既有 fakeSupplierRepo 之上记录过滤条件。
//
// 既有替身（supplier_test.go）不保存 filter，而本层要验证 keyword/status
// 是否原样透传到服务层，因此单独写一个记录型替身。
type recordingSupplierRepo struct {
	fakeSupplierRepo
	lastFilter SupplierFilter
}

func (r *recordingSupplierRepo) List(ctx context.Context, filter SupplierFilter, limit, offset int32) ([]Supplier, error) {
	r.lastFilter = filter
	return r.fakeSupplierRepo.List(ctx, filter, limit, offset)
}

func (r *recordingSupplierRepo) Count(ctx context.Context, filter SupplierFilter) (int64, error) {
	r.lastFilter = filter
	return r.fakeSupplierRepo.Count(ctx, filter)
}

// ── 装配辅助 ──

// testClaimsKey 是本测试文件私有的 context key，避免与真实中间件的 key 冲突。
type testClaimsKey struct{}

// withClaims 把 claims 注入请求 context。
func withClaims(r *http.Request, c *authz.Claims) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), testClaimsKey{}, c))
}

// claimsFromContext 模拟装配层注入的 authz.ClaimsFrom。
func claimsFromContext(ctx context.Context) (*authz.Claims, bool) {
	c, ok := ctx.Value(testClaimsKey{}).(*authz.Claims)
	return c, ok
}

// adminClaims 返回一个合法的管理端 claims。
func adminClaims() *authz.Claims {
	return &authz.Claims{Subject: "42", Type: authz.TypAdmin}
}

// testHandler 构造被测 handler；未指定的依赖使用空替身。
type handlerFixture struct {
	handler *Handler
	repo    *recordingSupplierRepo
	binding *fakeBindingRepo
	lookup  *fakeSupplierLookup
	writer  *fakeSupplierWriter
}

func newHandlerFixture(t *testing.T, suppliers ...*Supplier) *handlerFixture {
	t.Helper()

	repo := &recordingSupplierRepo{fakeSupplierRepo: *newFakeSupplierRepo(suppliers...)}
	supplierSvc, err := NewSupplierService(repo)
	if err != nil {
		t.Fatalf("构造 SupplierService 失败: %v", err)
	}

	f := &handlerFixture{
		repo:    repo,
		binding: newFakeBindingRepo(),
		lookup:  lookupWith(suppliers...),
		writer:  &fakeSupplierWriter{},
	}
	bindingSvc, err := NewBindingService(f.binding, f.lookup)
	if err != nil {
		t.Fatalf("构造 BindingService 失败: %v", err)
	}

	h, err := NewHandler(Deps{
		Suppliers:      supplierSvc,
		SupplierWriter: f.writer,
		Bindings:       bindingSvc,
		ClaimsFrom:     claimsFromContext,
	})
	if err != nil {
		t.Fatalf("构造 Handler 失败: %v", err)
	}
	f.handler = h
	return f
}

// serve 用指定 claims（nil 表示不带 claims）发一个请求。
func serve(h *Handler, method, target, body string, claims *authz.Claims) *httptest.ResponseRecorder {
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, target, http.NoBody)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	if claims != nil {
		req = withClaims(req, claims)
	}
	rec := httptest.NewRecorder()
	h.Routes().ServeHTTP(rec, req)
	return rec
}

// decodeProblem 解析 RFC 9457 响应。
func decodeProblem(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("Content-Type = %q, want application/problem+json", ct)
	}
	var p map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v（body=%s）", err, rec.Body.String())
	}
	return p
}

// wantProblem 断言状态码、业务码与字段级错误。
func wantProblem(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d（body=%s）", rec.Code, status, rec.Body.String())
	}
	p := decodeProblem(t, rec)
	if got := p["code"]; got != code {
		t.Fatalf("code = %v, want %s（body=%s）", got, code, rec.Body.String())
	}
	if got := p["status"]; got != float64(status) {
		t.Fatalf("problem.status = %v, want %d", got, status)
	}
	return p
}

// decodeBody 解析成功响应并**剥掉外层信封**，返回 `data`。
//
// 成功响应统一是 {code, message, data}（ADR-0001）；测试关心 data。
func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var env struct {
		Code int            `json:"code"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v（body=%s）", err, rec.Body.String())
	}
	if env.Code != 0 {
		t.Fatalf("成功响应的 code 应为 0，实际 %d（body=%s）", env.Code, rec.Body.String())
	}
	return env.Data
}

// wantFieldError 断言 422 响应里有指定的字段级错误。
func wantFieldError(t *testing.T, rec *httptest.ResponseRecorder, field string) {
	t.Helper()
	var p map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v（body=%s）", err, rec.Body.String())
	}
	raw, ok := p["errors"]
	if !ok {
		t.Fatalf("422 必须带字段级错误: %s", rec.Body.String())
	}
	fields, ok := raw.([]any)
	if !ok || len(fields) == 0 {
		t.Fatalf("errors 必须是非空数组: %s", rec.Body.String())
	}
	for _, item := range fields {
		fe, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if fe["field"] == field {
			return
		}
	}
	t.Fatalf("字段错误里没有 %q: %s", field, rec.Body.String())
}

// firstDataItem 取出响应 data[0] 并断言它是对象。
func firstDataItem(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	data, ok := body["list"].([]any)
	if !ok || len(data) == 0 {
		t.Fatalf("list 必须是非空数组: %v", body["list"])
	}
	item, ok := data[0].(map[string]any)
	if !ok {
		t.Fatalf("data[0] 不是对象: %v", data[0])
	}
	return item
}

// ── 构造器 ──

func TestNewHandlerRejectsNilDeps(t *testing.T) {
	supplierSvc, err := NewSupplierService(newFakeSupplierRepo())
	if err != nil {
		t.Fatalf("构造 SupplierService 失败: %v", err)
	}
	bindingSvc, err := NewBindingService(newFakeBindingRepo(), lookupWith())
	if err != nil {
		t.Fatalf("构造 BindingService 失败: %v", err)
	}
	cases := []struct {
		name string
		deps Deps
	}{
		{"Suppliers 为 nil", Deps{SupplierWriter: &fakeSupplierWriter{}, Bindings: bindingSvc, ClaimsFrom: claimsFromContext}},
		{"SupplierWriter 为 nil", Deps{Suppliers: supplierSvc, Bindings: bindingSvc, ClaimsFrom: claimsFromContext}},
		{"Bindings 为 nil", Deps{Suppliers: supplierSvc, SupplierWriter: &fakeSupplierWriter{}, ClaimsFrom: claimsFromContext}},
		{"ClaimsFrom 为 nil", Deps{Suppliers: supplierSvc, SupplierWriter: &fakeSupplierWriter{}, Bindings: bindingSvc}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := NewHandler(c.deps); err == nil {
				t.Fatal("nil 依赖必须在装配阶段被拒绝（fail-closed）")
			}
		})
	}
}

// ── 鉴权 ──

// TestAllRoutesRejectMissingClaims 所有路由在 claims 缺失时必须 401。
func TestAllRoutesRejectMissingClaims(t *testing.T) {
	f := newHandlerFixture(t, okSupplier(7, "mcloud"))
	cases := []struct{ method, target, body string }{
		{http.MethodGet, "/admin/upstream/suppliers", ""},
		{http.MethodPost, "/admin/upstream/suppliers", `{"name":"x","code":"x"}`},
		{http.MethodGet, "/admin/upstream/suppliers/7", ""},
		{http.MethodPost, "/admin/upstream/suppliers/7/status", `{"status":1}`},
		{http.MethodGet, "/admin/upstream/suppliers/7/bindings", ""},
		{http.MethodPost, "/admin/upstream/bindings", `{"supplier_id":"7","plugin_id":"11","provider_key":"mcloud"}`},
	}
	for _, c := range cases {
		t.Run(c.method+" "+c.target, func(t *testing.T) {
			rec := serve(f.handler, c.method, c.target, c.body, nil)
			wantProblem(t, rec, http.StatusUnauthorized, string(errsUnauthenticated))
		})
	}
}

// TestRoutesRejectClientToken 客户端令牌不得访问管理端路由（403）。
func TestRoutesRejectClientToken(t *testing.T) {
	f := newHandlerFixture(t, okSupplier(7, "mcloud"))
	client := &authz.Claims{Subject: "508", Type: authz.TypClient}

	rec := serve(f.handler, http.MethodGet, "/admin/upstream/suppliers", "", client)
	wantProblem(t, rec, http.StatusForbidden, string(errsForbidden))
}

// errsUnauthenticated / errsForbidden 是断言用的错误码文本（避免 import 别名混淆）。
const (
	errsUnauthenticated = "IDN_UNAUTHENTICATED"
	errsForbidden       = "IDN_FORBIDDEN"
)

// ── 供应商列表 ──

func TestListSuppliersHappy(t *testing.T) {
	f := newHandlerFixture(t, okSupplier(7, "mcloud"), okSupplier(8, "zjmf"))

	rec := serve(f.handler, http.MethodGet, "/admin/upstream/suppliers", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)

	data, ok := body["list"].([]any)
	if !ok {
		t.Fatalf("list 必须是数组: %s", rec.Body.String())
	}
	if len(data) != 2 {
		t.Fatalf("data 长度 = %d, want 2", len(data))
	}
	first := firstDataItem(t, body)
	if _, isString := first["id"].(string); !isString {
		t.Fatalf("id 必须是字符串（避免 JS 精度问题），实际 %T", first["id"])
	}
	if got := body["total"]; got != float64(2) {
		t.Fatalf("total = %v, want 2", got)
	}
	var raw struct {
		Links map[string]any `json:"links"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("解析 links 失败: %v", err)
	}
	if _, hasLinks := raw.Links["self"]; !hasLinks {
		t.Fatal("列表响应必须带 links.self")
	}
}

// TestListSuppliersPassesFilters keyword / status 必须原样透传到服务层。
func TestListSuppliersPassesFilters(t *testing.T) {
	f := newHandlerFixture(t, okSupplier(7, "mcloud"))

	rec := serve(f.handler, http.MethodGet,
		"/admin/upstream/suppliers?keyword=mcloud&status=0", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if f.repo.lastFilter.Keyword != "mcloud" {
		t.Fatalf("keyword 未透传: %+v", f.repo.lastFilter)
	}
	if f.repo.lastFilter.Status == nil || *f.repo.lastFilter.Status != SupplierDisabled {
		t.Fatalf("status=0（停用）必须被当成筛选条件，实际 %+v", f.repo.lastFilter.Status)
	}
}

func TestListSuppliersRejectsInvalidStatus(t *testing.T) {
	f := newHandlerFixture(t)

	// 257 覆盖「int→uint8 回绕」：若不先做范围判断，257 会变成 1（启用），
	// 筛选条件被静默丢弃。
	for _, status := range []string{"9", "257", "-1"} {
		t.Run(status, func(t *testing.T) {
			rec := serve(f.handler, http.MethodGet,
				"/admin/upstream/suppliers?status="+status, "", adminClaims())
			wantProblem(t, rec, http.StatusUnprocessableEntity, "PLT_VALIDATION_FAILED")
			wantFieldError(t, rec, "status")
		})
	}
}

func TestListSuppliersRejectsBadPaging(t *testing.T) {
	f := newHandlerFixture(t)
	cases := []string{
		"/admin/upstream/suppliers?page=0",
		"/admin/upstream/suppliers?page=abc",
		"/admin/upstream/suppliers?page_size=0",
		"/admin/upstream/suppliers?page_size=101",
	}
	for _, target := range cases {
		t.Run(target, func(t *testing.T) {
			rec := serve(f.handler, http.MethodGet, target, "", adminClaims())
			wantProblem(t, rec, http.StatusUnprocessableEntity, "PLT_VALIDATION_FAILED")
		})
	}
}

// TestListSuppliersOutOfRangePageReturnsEmpty 越界页返回空列表，而不是 422。
func TestListSuppliersOutOfRangePageReturnsEmpty(t *testing.T) {
	f := newHandlerFixture(t, okSupplier(7, "mcloud"))

	rec := serve(f.handler, http.MethodGet, "/admin/upstream/suppliers?page=99", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	data, ok := body["list"].([]any)
	if !ok || len(data) != 0 {
		t.Fatalf("越界页 data 应为空数组，实际 %s", rec.Body.String())
	}
}

// ── 供应商详情 ──

func TestGetSupplierHappy(t *testing.T) {
	f := newHandlerFixture(t, okSupplier(7, "mcloud"))

	rec := serve(f.handler, http.MethodGet, "/admin/upstream/suppliers/7", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	if body["id"] != "7" {
		t.Fatalf("id = %v, want \"7\"（字符串）", body["id"])
	}
	if body["status"] != float64(SupplierEnabled) {
		t.Fatalf("status = %v, want 1", body["status"])
	}
	if strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("供应商响应不得含任何凭据字段: %s", rec.Body.String())
	}
}

func TestGetSupplierNotFound(t *testing.T) {
	f := newHandlerFixture(t)

	rec := serve(f.handler, http.MethodGet, "/admin/upstream/suppliers/404", "", adminClaims())
	wantProblem(t, rec, http.StatusNotFound, "UPS_SUPPLIER_NOT_FOUND")
}

func TestGetSupplierInvalidID(t *testing.T) {
	f := newHandlerFixture(t)
	for _, target := range []string{
		"/admin/upstream/suppliers/0",
		"/admin/upstream/suppliers/abc",
		"/admin/upstream/suppliers/-1",
	} {
		t.Run(target, func(t *testing.T) {
			rec := serve(f.handler, http.MethodGet, target, "", adminClaims())
			wantProblem(t, rec, http.StatusUnprocessableEntity, "PLT_VALIDATION_FAILED")
		})
	}
}

// ── 新建供应商 ──

func TestCreateSupplierHappy(t *testing.T) {
	f := newHandlerFixture(t)
	f.writer.nextID = 21

	body := `{"name":"MCloud","code":"mcloud","contact_name":"张三","status":1,"sort_order":10,"notes":"主供应商"}`
	rec := serve(f.handler, http.MethodPost, "/admin/upstream/suppliers", body, adminClaims())
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/admin/upstream/suppliers/21" {
		t.Fatalf("Location = %q", loc)
	}
	out := decodeBody(t, rec)
	if out["id"] != "21" {
		t.Fatalf("id = %v, want \"21\"", out["id"])
	}
	if f.writer.created == nil {
		t.Fatal("Create 未被调用")
	}
	if f.writer.created.Code != "mcloud" || f.writer.created.Name != "MCloud" {
		t.Fatalf("字段映射错误: %+v", f.writer.created)
	}
	if f.writer.created.ContactName == nil || *f.writer.created.ContactName != "张三" {
		t.Fatalf("contact_name 未映射: %+v", f.writer.created.ContactName)
	}
}

// TestCreateSupplierDefaultsEnabled 未传 status 时按旧实现默认启用。
func TestCreateSupplierDefaultsEnabled(t *testing.T) {
	f := newHandlerFixture(t)

	rec := serve(f.handler, http.MethodPost, "/admin/upstream/suppliers",
		`{"name":"MCloud","code":"mcloud"}`, adminClaims())
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}
	if f.writer.created.Status != SupplierEnabled {
		t.Fatalf("默认状态应为启用，实际 %d", f.writer.created.Status)
	}
}

// TestCreateSupplierAllowsExplicitDisabled status=0 必须保持停用（不能被零值吞掉）。
func TestCreateSupplierAllowsExplicitDisabled(t *testing.T) {
	f := newHandlerFixture(t)

	rec := serve(f.handler, http.MethodPost, "/admin/upstream/suppliers",
		`{"name":"MCloud","code":"mcloud","status":0}`, adminClaims())
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}
	if f.writer.created.Status != SupplierDisabled {
		t.Fatalf("显式 status=0 应保持停用，实际 %d", f.writer.created.Status)
	}
}

func TestCreateSupplierRejectsInvalidStatus(t *testing.T) {
	f := newHandlerFixture(t)

	// 257 覆盖「int→uint8 回绕」：静默变成 1（启用）会让创建停用供应商的请求
	// 反向落成一条启用记录。
	for _, status := range []string{"9", "257", "-1"} {
		t.Run(status, func(t *testing.T) {
			rec := serve(f.handler, http.MethodPost, "/admin/upstream/suppliers",
				`{"name":"MCloud","code":"mcloud","status":`+status+`}`, adminClaims())
			wantProblem(t, rec, http.StatusUnprocessableEntity, "PLT_VALIDATION_FAILED")
			wantFieldError(t, rec, "status")
		})
	}
	if f.writer.created != nil {
		t.Fatal("非法入参不得触达写入服务")
	}
}

func TestCreateSupplierRejectsMalformedJSON(t *testing.T) {
	f := newHandlerFixture(t)
	cases := []string{
		`{`,
		`[]`,
		`{"name":"x","code":"x","unknown_field":1}`,
		`{"name":123,"code":"x"}`,
	}
	for _, body := range cases {
		t.Run(body, func(t *testing.T) {
			rec := serve(f.handler, http.MethodPost, "/admin/upstream/suppliers", body, adminClaims())
			wantProblem(t, rec, http.StatusUnprocessableEntity, "PLT_VALIDATION_FAILED")
		})
	}
}

// TestCreateSupplierCodeTaken 编码冲突必须 409（不能是 422 或 500）。
func TestCreateSupplierCodeTaken(t *testing.T) {
	f := newHandlerFixture(t)
	f.writer.createErr = ErrSupplierCodeTaken

	rec := serve(f.handler, http.MethodPost, "/admin/upstream/suppliers",
		`{"name":"MCloud","code":"mcloud"}`, adminClaims())
	wantProblem(t, rec, http.StatusConflict, "UPS_SUPPLIER_CODE_TAKEN")
	wantFieldError(t, rec, "code")
}

// TestCreateSupplierCodeTakenWrapped 服务层包装过的哨兵也必须识别为 409。
func TestCreateSupplierCodeTakenWrapped(t *testing.T) {
	f := newHandlerFixture(t)
	f.writer.createErr = fmt.Errorf("upstream: insert 失败: %w", ErrSupplierCodeTaken)

	rec := serve(f.handler, http.MethodPost, "/admin/upstream/suppliers",
		`{"name":"MCloud","code":"mcloud"}`, adminClaims())
	wantProblem(t, rec, http.StatusConflict, "UPS_SUPPLIER_CODE_TAKEN")
}

// TestCreateSupplierCodeTakenAsBusinessError 服务层返回带码的业务错误同样 409。
func TestCreateSupplierCodeTakenAsBusinessError(t *testing.T) {
	f := newHandlerFixture(t)
	f.writer.createErr = supplierCodeTakenError()

	rec := serve(f.handler, http.MethodPost, "/admin/upstream/suppliers",
		`{"name":"MCloud","code":"mcloud"}`, adminClaims())
	p := wantProblem(t, rec, http.StatusConflict, "UPS_SUPPLIER_CODE_TAKEN")
	if p["title"] != "供应商编码已被占用" {
		t.Fatalf("title = %v", p["title"])
	}
}

// TestCreateSupplierInternalErrorStaysHidden 未知错误不得泄露 detail。
func TestCreateSupplierInternalErrorStaysHidden(t *testing.T) {
	f := newHandlerFixture(t)
	f.writer.createErr = errors.New("dial tcp 10.0.0.1:3306: connection refused")

	rec := serve(f.handler, http.MethodPost, "/admin/upstream/suppliers",
		`{"name":"MCloud","code":"mcloud"}`, adminClaims())
	p := wantProblem(t, rec, http.StatusInternalServerError, "PLT_INTERNAL")
	if detail := problemDetail(p); detail != "" {
		t.Fatalf("500 的 detail 必须为空，实际 %q", detail)
	}
}

// problemDetail 安全地取出 problem.detail（缺失或非字符串时返回空串）。
func problemDetail(p map[string]any) string {
	if s, ok := p["detail"].(string); ok {
		return s
	}
	return ""
}

// ── 启停供应商 ──

func TestSetSupplierStatusHappy(t *testing.T) {
	f := newHandlerFixture(t)
	f.writer.updated = okSupplier(7, "mcloud")

	rec := serve(f.handler, http.MethodPost, "/admin/upstream/suppliers/7/status",
		`{"status":0}`, adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	out := decodeBody(t, rec)
	if out["status"] != float64(SupplierDisabled) {
		t.Fatalf("status = %v, want 0", out["status"])
	}
	if f.writer.lastStatus.id != 7 || f.writer.lastStatus.status != SupplierDisabled {
		t.Fatalf("SetStatus 入参错误: %+v", f.writer.lastStatus)
	}
	if f.writer.lastStatus.operator == nil || *f.writer.lastStatus.operator != 42 {
		t.Fatalf("操作人必须取自 claims.sub=42，实际 %v", f.writer.lastStatus.operator)
	}
}

func TestSetSupplierStatusRejectsMissingOrInvalid(t *testing.T) {
	f := newHandlerFixture(t)
	// 257 覆盖 int→uint8 回绕（回绕后会变成 1=启用，静默执行了停用的反面）。
	for _, body := range []string{`{}`, `{"status":2}`, `{"status":-1}`, `{"status":257}`} {
		t.Run(body, func(t *testing.T) {
			rec := serve(f.handler, http.MethodPost, "/admin/upstream/suppliers/7/status", body, adminClaims())
			wantProblem(t, rec, http.StatusUnprocessableEntity, "PLT_VALIDATION_FAILED")
		})
	}
	if f.writer.lastStatus.id != 0 {
		t.Fatal("非法入参不得触达写入服务")
	}
}

func TestSetSupplierStatusNotFound(t *testing.T) {
	f := newHandlerFixture(t)
	f.writer.statusErr = ErrSupplierNotFound

	rec := serve(f.handler, http.MethodPost, "/admin/upstream/suppliers/404/status",
		`{"status":1}`, adminClaims())
	wantProblem(t, rec, http.StatusNotFound, "UPS_SUPPLIER_NOT_FOUND")
}

// TestSetSupplierStatusRejectsNonNumericSubject 主体不是数字时 403（不得回退成 0）。
func TestSetSupplierStatusRejectsNonNumericSubject(t *testing.T) {
	f := newHandlerFixture(t)
	claims := &authz.Claims{Subject: "admin-x", Type: authz.TypAdmin}

	rec := serve(f.handler, http.MethodPost, "/admin/upstream/suppliers/7/status",
		`{"status":1}`, claims)
	wantProblem(t, rec, http.StatusForbidden, "IDN_FORBIDDEN")
	if f.writer.lastStatus.id != 0 {
		t.Fatal("主体非法时不得触达写入服务（否则审计人写成 0）")
	}
}

// ── 绑定列表 ──

func TestListBindingsHappy(t *testing.T) {
	f := newHandlerFixture(t, okSupplier(7, "mcloud"))
	// 构造一个「看起来像密文」的载荷：本测试只验证它绝不出现在响应里。
	secret := "cipher-" + "payload-for-test"
	f.binding.byID[3] = &SupplierPluginBinding{
		ID: 3, SupplierID: 7, PluginID: 11, ProviderKey: "mcloud",
		Environment: EnvironmentProduction, Status: BindingEnabled, Priority: 10,
		SecretEncrypted: &secret,
	}

	rec := serve(f.handler, http.MethodGet, "/admin/upstream/suppliers/7/bindings", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	// 该端点返回 {data:{data:[...]}}（绑定列表的既有形状，非标准分页）
	var env struct {
		Data struct {
			Data []map[string]any `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(env.Data.Data) != 1 {
		t.Fatalf("data 不符: %s", rec.Body.String())
	}
	item := env.Data.Data[0]
	if item["id"] != "3" || item["supplier_id"] != "7" || item["plugin_id"] != "11" {
		t.Fatalf("ID 必须是字符串: %v", item)
	}
	if item["has_secret"] != true {
		t.Fatalf("has_secret = %v, want true", item["has_secret"])
	}
	if _, hasSecret := item["secret_json"]; hasSecret {
		t.Fatal("响应不得含 secret_json")
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatal("响应体泄露了凭据密文")
	}
}

func TestListBindingsEmptyIsArray(t *testing.T) {
	f := newHandlerFixture(t, okSupplier(7, "mcloud"))

	rec := serve(f.handler, http.MethodGet, "/admin/upstream/suppliers/7/bindings", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Fatalf("空列表必须是 []: %s", rec.Body.String())
	}
}

func TestListBindingsSupplierNotFound(t *testing.T) {
	f := newHandlerFixture(t)

	rec := serve(f.handler, http.MethodGet, "/admin/upstream/suppliers/404/bindings", "", adminClaims())
	wantProblem(t, rec, http.StatusNotFound, "UPS_SUPPLIER_NOT_FOUND")
}

// ── 新建绑定 ──

func TestCreateBindingHappy(t *testing.T) {
	f := newHandlerFixture(t, okSupplier(7, "mcloud"))

	body := `{
		"supplier_id":"7","plugin_id":"11","provider_key":"mcloud",
		"environment":"sandbox","status":1,"priority":5,
		"base_url":"https://api.example.com","account_name":"ops",
		"config_json":{"legacy_supplier_code":"mcloud"},
		"secret_json":"{\"iv\":\"aa\",\"value\":\"bb\",\"mac\":\"cc\"}"
	}`
	rec := serve(f.handler, http.MethodPost, "/admin/upstream/bindings", body, adminClaims())
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/admin/upstream/bindings/1" {
		t.Fatalf("Location = %q", loc)
	}

	out := decodeBody(t, rec)
	if out["supplier_id"] != "7" || out["plugin_id"] != "11" {
		t.Fatalf("ID 必须是字符串: %v", out)
	}
	if out["environment"] != "sandbox" {
		t.Fatalf("environment = %v", out["environment"])
	}
	if out["has_secret"] != true {
		t.Fatalf("has_secret = %v, want true", out["has_secret"])
	}
	if _, ok := out["secret_json"]; ok {
		t.Fatal("响应不得含 secret_json")
	}
	if strings.Contains(rec.Body.String(), "bb") && strings.Contains(rec.Body.String(), "mac") {
		t.Fatal("响应体泄露了凭据密文")
	}

	stored := f.binding.byID[1]
	if stored == nil {
		t.Fatal("绑定未写入替身")
	}
	if stored.SecretEncrypted == nil || *stored.SecretEncrypted != `{"iv":"aa","value":"bb","mac":"cc"}` {
		t.Fatalf("secret_json 必须原样透传（不解析、不 trim），实际 %v", stored.SecretEncrypted)
	}
	if stored.CreatedBy == nil || *stored.CreatedBy != 42 {
		t.Fatalf("created_by 必须取自 claims.sub，实际 %v", stored.CreatedBy)
	}
}

// TestCreateBindingDefaultsEnvironment 未指定环境时由服务层落到 production。
func TestCreateBindingDefaultsEnvironment(t *testing.T) {
	f := newHandlerFixture(t, okSupplier(7, "mcloud"))

	rec := serve(f.handler, http.MethodPost, "/admin/upstream/bindings",
		`{"supplier_id":"7","plugin_id":"11","provider_key":"mcloud"}`, adminClaims())
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201（body=%s）", rec.Code, rec.Body.String())
	}
	out := decodeBody(t, rec)
	if out["environment"] != EnvironmentProduction {
		t.Fatalf("environment = %v, want production", out["environment"])
	}
}

// TestCreateBindingRejectsDisabledSupplier 停用供应商新增绑定必须 422（fail-closed）。
func TestCreateBindingRejectsDisabledSupplier(t *testing.T) {
	disabled := okSupplier(7, "mcloud")
	disabled.Status = SupplierDisabled
	f := newHandlerFixture(t, disabled)

	rec := serve(f.handler, http.MethodPost, "/admin/upstream/bindings",
		`{"supplier_id":"7","plugin_id":"11","provider_key":"mcloud"}`, adminClaims())
	wantProblem(t, rec, http.StatusUnprocessableEntity, "PLT_VALIDATION_FAILED")
}

func TestCreateBindingParsingErrors(t *testing.T) {
	f := newHandlerFixture(t, okSupplier(7, "mcloud"))
	cases := []struct{ name, body string }{
		{"缺少 supplier_id", `{"plugin_id":"11","provider_key":"mcloud"}`},
		{"supplier_id 非数字", `{"supplier_id":"abc","plugin_id":"11","provider_key":"mcloud"}`},
		{"plugin_id 为 0", `{"supplier_id":"7","plugin_id":"0","provider_key":"mcloud"}`},
		{"status 越界", `{"supplier_id":"7","plugin_id":"11","provider_key":"mcloud","status":9}`},
		{"未知字段", `{"supplier_id":"7","plugin_id":"11","provider_key":"mcloud","foo":1}`},
		{"JSON 畸形", `{`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := serve(f.handler, http.MethodPost, "/admin/upstream/bindings", c.body, adminClaims())
			wantProblem(t, rec, http.StatusUnprocessableEntity, "PLT_VALIDATION_FAILED")
		})
	}
	if f.binding.insertCall != 0 {
		t.Fatal("非法入参不得触达仓储")
	}
}

// TestCreateBindingDuplicateIs409 唯一键冲突必须 409 UPS_BINDING_EXISTS。
func TestCreateBindingDuplicateIs409(t *testing.T) {
	f := newHandlerFixture(t, okSupplier(7, "mcloud"))
	existing := okBinding()
	existing.ID = 1
	existing.SupplierID = 7
	f.binding.byID[1] = existing

	rec := serve(f.handler, http.MethodPost, "/admin/upstream/bindings",
		`{"supplier_id":"7","plugin_id":"11","provider_key":"mcloud","environment":"production"}`, adminClaims())
	wantProblem(t, rec, http.StatusConflict, "UPS_BINDING_EXISTS")
}

// TestCreateBindingMissingSupplierIs404 供应商不存在必须 404，而不是 FK 500。
func TestCreateBindingMissingSupplierIs404(t *testing.T) {
	f := newHandlerFixture(t)

	rec := serve(f.handler, http.MethodPost, "/admin/upstream/bindings",
		`{"supplier_id":"404","plugin_id":"11","provider_key":"mcloud"}`, adminClaims())
	wantProblem(t, rec, http.StatusNotFound, "UPS_SUPPLIER_NOT_FOUND")
}

// ── DTO 边界 ──

// TestBindingDTOStructurallyHasNoSecret 响应 DTO 在类型层面就没有密文字段。
func TestBindingDTOStructurallyHasNoSecret(t *testing.T) {
	secret := "cipher-text"
	b := okBinding()
	b.ID = 1
	b.SecretEncrypted = &secret

	raw, err := json.Marshal(newBindingDTO(b))
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	if strings.Contains(string(raw), secret) || strings.Contains(string(raw), "secret_json") {
		t.Fatalf("bindingDTO 泄露了凭据: %s", raw)
	}
	if !strings.Contains(string(raw), `"has_secret":true`) {
		t.Fatalf("应只暴露 has_secret: %s", raw)
	}
}

// TestSupplierDTOFormatsNilAndTime 空值用 null、时间 RFC 3339。
func TestSupplierDTOFormatsNilAndTime(t *testing.T) {
	ts := time.Date(2026, 11, 18, 2, 3, 4, 0, time.UTC)
	s := okSupplier(7, "mcloud")
	s.CreatedAt, s.UpdatedAt = &ts, &ts

	raw, err := json.Marshal(newSupplierDTO(s))
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("反序列化失败: %v", err)
	}
	if out["contact_name"] != nil {
		t.Fatalf("未填写的可空字段应为 null，实际 %v", out["contact_name"])
	}
	if out["created_at"] != "2026-11-18T02:03:04Z" {
		t.Fatalf("created_at = %v", out["created_at"])
	}
}

// TestSafeRawJSONDropsInvalid 非法 JSON 不得进入响应（否则会写坏 body）。
func TestSafeRawJSONDropsInvalid(t *testing.T) {
	if got := safeRawJSON(json.RawMessage(`{not json}`)); got != nil {
		t.Fatalf("非法 JSON 应被丢弃，实际 %s", got)
	}
	if got := safeRawJSON(nil); got != nil {
		t.Fatalf("nil 应保持 nil，实际 %s", got)
	}
	if got := safeRawJSON(json.RawMessage(`{"a":1}`)); string(got) != `{"a":1}` {
		t.Fatalf("合法 JSON 应原样保留，实际 %s", got)
	}
}
