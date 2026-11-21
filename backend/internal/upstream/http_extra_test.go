package upstream

// 补全端点（PATCH 供应商 / 余额 / 上游商品）的传输层测试。
//
// 每个端点覆盖：成功 / 401 / 403 / 404 / 500，以及该端点特有的语义：
//   - PATCH：三态（未提交保持、null 清空、有值覆盖）、编码不可改、必填校验、
//     UK 冲突 → 409；
//   - balance：上游 502、响应缺字段 502、无启用绑定 422、上游未给时刻时补取数时刻；
//   - products：本地分页与 total 同源、空目录必须是 []、上游坏条目整批拒绝。
//
// 断言口径与 `http_test.go` 一致（成功响应剥信封、错误响应按 problem+json）。
// 额外断言：响应里不得出现凭据密文与上游原始响应体。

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
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 测试替身 ──

// fakeSupplierUpdateRepo 是 SupplierUpdateRepository 的内存实现。
//
// 直接改写 `fakeSupplierRepo` 的索引，让服务层的「写后回读」读到新值——
// 这正是要验证的行为（回读库里的真值，而不是回显补丁）。
type fakeSupplierUpdateRepo struct {
	suppliers *fakeSupplierRepo
	err       error
	calls     int
	lastNow   time.Time
	lastModel *Supplier
}

func (r *fakeSupplierUpdateRepo) Update(_ context.Context, s *Supplier, now time.Time) error {
	r.calls++
	r.lastNow = now
	clone := *s
	r.lastModel = &clone
	if r.err != nil {
		return r.err
	}
	if _, ok := r.suppliers.byID[s.ID]; !ok {
		return ErrSupplierNotFound
	}
	stored := clone
	r.suppliers.byID[s.ID] = &stored
	r.suppliers.byCode[s.Code] = &stored
	return nil
}

// fakeRemoteReader 是 SupplierRemoteReader 的内存实现。
type fakeRemoteReader struct {
	balance    *RemoteBalance
	products   []RemoteProduct
	balErr     error
	prodErr    error
	balCalls   int
	prodCalls  int
	lastBind   SupplierPluginBinding
	lastSuppl  Supplier
	balanceNil bool
}

func (r *fakeRemoteReader) Balance(_ context.Context, s Supplier, b SupplierPluginBinding) (*RemoteBalance, error) {
	r.balCalls++
	r.lastSuppl, r.lastBind = s, b
	if r.balErr != nil {
		return nil, r.balErr
	}
	if r.balanceNil {
		return nil, nil
	}
	return r.balance, nil
}

func (r *fakeRemoteReader) Products(_ context.Context, s Supplier, b SupplierPluginBinding) ([]RemoteProduct, error) {
	r.prodCalls++
	r.lastSuppl, r.lastBind = s, b
	if r.prodErr != nil {
		return nil, r.prodErr
	}
	return r.products, nil
}

// extraFixture 是补全路由的装配夹具。
type extraFixture struct {
	handler  *ExtraHandler
	supplier *fakeSupplierRepo
	binding  *fakeBindingRepo
	update   *fakeSupplierUpdateRepo
	remote   *fakeRemoteReader
}

// newExtraFixture 构造夹具；suppliers 会同时进入读仓储与 lookups。
func newExtraFixture(t *testing.T, suppliers ...*Supplier) *extraFixture {
	t.Helper()

	repo := newFakeSupplierRepo(suppliers...)
	supplierSvc, err := NewSupplierService(repo)
	if err != nil {
		t.Fatalf("构造 SupplierService 失败: %v", err)
	}
	bindings := newFakeBindingRepo()
	bindingSvc, err := NewBindingService(bindings, lookupWith(suppliers...))
	if err != nil {
		t.Fatalf("构造 BindingService 失败: %v", err)
	}
	updateRepo := &fakeSupplierUpdateRepo{suppliers: repo}
	updates, err := NewSupplierUpdateService(supplierSvc, updateRepo)
	if err != nil {
		t.Fatalf("构造 SupplierUpdateService 失败: %v", err)
	}
	remote := &fakeRemoteReader{}
	remoteSvc, err := NewSupplierRemoteService(supplierSvc, bindingSvc, remote)
	if err != nil {
		t.Fatalf("构造 SupplierRemoteService 失败: %v", err)
	}
	h, err := NewExtraHandler(ExtraDeps{
		SupplierUpdates: updates,
		Remote:          remoteSvc,
		ClaimsFrom:      claimsFromContext,
	})
	if err != nil {
		t.Fatalf("构造 ExtraHandler 失败: %v", err)
	}
	return &extraFixture{
		handler: h, supplier: repo, binding: bindings, update: updateRepo, remote: remote,
	}
}

// serveExtra 用指定 claims 发一个请求（nil 表示不带 claims）。
func serveExtra(h *ExtraHandler, method, target, body string, claims *authz.Claims) *httptest.ResponseRecorder {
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

// okBindingFor 构造一条指向 supplier 7 的启用绑定（本文件的端点都作用于供应商 7）。
func okBindingFor(id uint64) *SupplierPluginBinding {
	b := okBinding()
	b.ID = id
	b.SupplierID = 7
	return b
}

// ── 构造器 ──

func TestNewExtraHandlerRejectsNilDeps(t *testing.T) {
	svc, err := NewSupplierService(newFakeSupplierRepo())
	if err != nil {
		t.Fatalf("构造 SupplierService 失败: %v", err)
	}
	bindingSvc, err := NewBindingService(newFakeBindingRepo(), lookupWith())
	if err != nil {
		t.Fatalf("构造 BindingService 失败: %v", err)
	}
	updates, err := NewSupplierUpdateService(svc, &fakeSupplierUpdateRepo{suppliers: newFakeSupplierRepo()})
	if err != nil {
		t.Fatalf("构造 SupplierUpdateService 失败: %v", err)
	}
	remote, err := NewSupplierRemoteService(svc, bindingSvc, &fakeRemoteReader{})
	if err != nil {
		t.Fatalf("构造 SupplierRemoteService 失败: %v", err)
	}
	cases := []struct {
		name string
		deps ExtraDeps
	}{
		{"SupplierUpdates 为 nil", ExtraDeps{Remote: remote, ClaimsFrom: claimsFromContext}},
		{"Remote 为 nil", ExtraDeps{SupplierUpdates: updates, ClaimsFrom: claimsFromContext}},
		{"ClaimsFrom 为 nil", ExtraDeps{SupplierUpdates: updates, Remote: remote}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := NewExtraHandler(c.deps); err == nil {
				t.Fatal("nil 依赖必须在装配阶段被拒绝（fail-closed）")
			}
		})
	}
}

// TestSupplierUpdateServiceRejectsNilDeps 修改服务同样 fail-closed。
func TestSupplierUpdateServiceRejectsNilDeps(t *testing.T) {
	svc, err := NewSupplierService(newFakeSupplierRepo())
	if err != nil {
		t.Fatalf("构造 SupplierService 失败: %v", err)
	}
	if _, err := NewSupplierUpdateService(nil, &fakeSupplierUpdateRepo{}); err == nil {
		t.Fatal("nil SupplierService 应拒绝构造")
	}
	if _, err := NewSupplierUpdateService(svc, nil); err == nil {
		t.Fatal("nil SupplierUpdateRepository 应拒绝构造")
	}
}

// TestSupplierRemoteServiceRejectsNilDeps 远端服务同样 fail-closed。
//
// 特别地：`remote` 为 nil **不得**被当成「本部署未配置」——那会把装配遗漏
// 伪装成部署特性，永远不会在启动阶段暴露。
func TestSupplierRemoteServiceRejectsNilDeps(t *testing.T) {
	svc, err := NewSupplierService(newFakeSupplierRepo())
	if err != nil {
		t.Fatalf("构造 SupplierService 失败: %v", err)
	}
	bindingSvc, err := NewBindingService(newFakeBindingRepo(), lookupWith())
	if err != nil {
		t.Fatalf("构造 BindingService 失败: %v", err)
	}
	if _, err := NewSupplierRemoteService(nil, bindingSvc, &fakeRemoteReader{}); err == nil {
		t.Fatal("nil SupplierService 应拒绝构造")
	}
	if _, err := NewSupplierRemoteService(svc, nil, &fakeRemoteReader{}); err == nil {
		t.Fatal("nil BindingService 应拒绝构造")
	}
	if _, err := NewSupplierRemoteService(svc, bindingSvc, nil); err == nil {
		t.Fatal("nil SupplierRemoteReader 应拒绝构造（无客户端请显式注入 UnavailableRemoteReader{}）")
	}
}

// TestZeroValueExtraHandlerRejected 零值 handler 不得放行（会 nil 解引用）。
//
// 返回 500 而不是 panic：装配错误要在响应里可辨认（panic 会被兜底成 500，
// 但丢掉错误码与「handler 未初始化」这句话）。
func TestZeroValueExtraHandlerRejected(t *testing.T) {
	var h ExtraHandler
	for _, c := range []struct {
		method, target, body string
		fn                   http.HandlerFunc
	}{
		{http.MethodPatch, "/admin/upstream/suppliers/7", `{"name":"x","code":"mcloud"}`, h.handleUpdateSupplier},
		{http.MethodGet, "/admin/upstream/suppliers/7/balance", "", h.handleGetSupplierBalance},
		{http.MethodGet, "/admin/upstream/suppliers/7/products", "", h.handleListSupplierProducts},
	} {
		t.Run(c.method+" "+c.target, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(c.method, c.target, strings.NewReader(c.body))
			c.fn(rec, req)
			wantProblem(t, rec, http.StatusInternalServerError, "PLT_INTERNAL")
		})
	}
}

// ── 鉴权 ──

// TestHandBuiltServicesRejectNilClock 绕过构造函数手工拼的服务必须报「未初始化」，
// 而不是在 `s.now()` 处 panic。
//
// 这不是假想场景：装配层为了替换时钟（测试夹具、将来接注入式时钟）会写出
// `&SupplierUpdateService{repo: ..., suppliers: ...}` 这样的字面量。漏掉 now 时
// `now()` 会因为 nil 函数调用直接 panic——HTTP 兜底会把它变成 500，但错误码
// 与「服务未初始化」这句话一起丢失，排障只能靠堆栈。remote 服务更隐蔽：
// 只有「上游未给 updated_at」那条分支才会 panic，其余请求全绿。
func TestHandBuiltServicesRejectNilClock(t *testing.T) {
	svc, err := NewSupplierService(newFakeSupplierRepo(okSupplier(7, "mcloud")))
	if err != nil {
		t.Fatalf("构造 SupplierService 失败: %v", err)
	}
	bindingSvc, err := NewBindingService(newFakeBindingRepo(), lookupWith(okSupplier(7, "mcloud")))
	if err != nil {
		t.Fatalf("构造 BindingService 失败: %v", err)
	}

	t.Run("SupplierUpdateService", func(t *testing.T) {
		built := &SupplierUpdateService{suppliers: svc, repo: &fakeSupplierUpdateRepo{suppliers: newFakeSupplierRepo()}}
		_, uerr := built.Update(context.Background(), 7, &SupplierPatch{Name: "MCloud", Code: "mcloud"})
		if e := errs.As(uerr); e == nil || e.Code != errs.CodePLTInternal {
			t.Fatalf("err = %v，期望 PLT_INTERNAL（未初始化），不得 panic", uerr)
		}
	})

	t.Run("SupplierRemoteService", func(t *testing.T) {
		built := &SupplierRemoteService{suppliers: svc, bindings: bindingSvc, remote: &fakeRemoteReader{}}
		_, berr := built.Balance(context.Background(), 7)
		if e := errs.As(berr); e == nil || e.Code != errs.CodePLTInternal {
			t.Fatalf("err = %v，期望 PLT_INTERNAL（未初始化），不得 panic", berr)
		}
	})
}

// TestExtraRoutesRequireAdminClaims 三条路由在 claims 缺失时 401。
func TestExtraRoutesRequireAdminClaims(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	cases := []struct{ method, target, body string }{
		{http.MethodPatch, "/admin/upstream/suppliers/7", `{"name":"x","code":"mcloud"}`},
		{http.MethodGet, "/admin/upstream/suppliers/7/balance", ""},
		{http.MethodGet, "/admin/upstream/suppliers/7/products", ""},
	}
	for _, c := range cases {
		t.Run(c.method+" "+c.target, func(t *testing.T) {
			rec := serveExtra(f.handler, c.method, c.target, c.body, nil)
			wantProblem(t, rec, http.StatusUnauthorized, errsUnauthenticated)
		})
	}
}

// TestExtraRoutesRejectClientToken 客户端令牌不得访问管理端路由（403）。
func TestExtraRoutesRejectClientToken(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	client := &authz.Claims{Subject: "508", Type: authz.TypClient}
	cases := []struct{ method, target, body string }{
		{http.MethodPatch, "/admin/upstream/suppliers/7", `{"name":"x","code":"mcloud"}`},
		{http.MethodGet, "/admin/upstream/suppliers/7/balance", ""},
		{http.MethodGet, "/admin/upstream/suppliers/7/products", ""},
	}
	for _, c := range cases {
		t.Run(c.method+" "+c.target, func(t *testing.T) {
			rec := serveExtra(f.handler, c.method, c.target, c.body, client)
			wantProblem(t, rec, http.StatusForbidden, errsForbidden)
		})
	}
	if f.update.calls != 0 || f.remote.balCalls != 0 || f.remote.prodCalls != 0 {
		t.Fatal("跨端令牌不得触达服务层")
	}
}

// ── PATCH 供应商：成功路径 ──

func TestUpdateSupplierHappy(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))

	body := `{"name":"MCloud 新名","code":"mcloud","contact_name":"李四","status":0,"sort_order":3,"notes":"已换对接人"}`
	rec := serveExtra(f.handler, http.MethodPatch, "/admin/upstream/suppliers/7", body, adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	out := decodeBody(t, rec)
	if out["name"] != "MCloud 新名" {
		t.Fatalf("name = %v", out["name"])
	}
	if out["status"] != float64(SupplierDisabled) {
		t.Fatalf("status = %v, want 0", out["status"])
	}
	if out["sort_order"] != float64(3) {
		t.Fatalf("sort_order = %v, want 3", out["sort_order"])
	}
	if out["contact_name"] != "李四" {
		t.Fatalf("contact_name = %v", out["contact_name"])
	}
	if f.update.calls != 1 {
		t.Fatalf("仓储 Update 调用次数 = %d, want 1", f.update.calls)
	}
	if f.update.lastNow.IsZero() || f.update.lastNow.Location() != time.UTC {
		t.Fatalf("updated_at 必须是 UTC 非零时间，实际 %v", f.update.lastNow)
	}
	if strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("响应不得含凭据字段: %s", rec.Body.String())
	}
}

// TestUpdateSupplierTriState 未提交保持、显式 null 清空。
func TestUpdateSupplierTriState(t *testing.T) {
	s := okSupplier(7, "mcloud")
	contact := "张三"
	website := "https://old.example.com"
	s.ContactName = &contact
	s.Website = &website
	f := newExtraFixture(t, s)

	// website 显式 null → 清空；contact_name 未提交 → 保持。
	rec := serveExtra(f.handler, http.MethodPatch, "/admin/upstream/suppliers/7",
		`{"name":"MCloud","code":"mcloud","website":null}`, adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	out := decodeBody(t, rec)
	if out["website"] != nil {
		t.Fatalf("website 显式 null 应清空为 null，实际 %v", out["website"])
	}
	if out["contact_name"] != "张三" {
		t.Fatalf("未提交的 contact_name 必须保持现值，实际 %v", out["contact_name"])
	}
}

// TestUpdateSupplierRejectsCodeChange 编码不可修改（422 + code 字段错误）。
func TestUpdateSupplierRejectsCodeChange(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))

	rec := serveExtra(f.handler, http.MethodPatch, "/admin/upstream/suppliers/7",
		`{"name":"MCloud","code":"renamed"}`, adminClaims())
	wantProblem(t, rec, http.StatusUnprocessableEntity, "PLT_VALIDATION_FAILED")
	wantFieldError(t, rec, "code")
	if f.update.calls != 0 {
		t.Fatal("编码变更不得触达仓储")
	}
}

// TestUpdateSupplierRequiresNameAndCode name/code 按契约必填。
func TestUpdateSupplierRequiresNameAndCode(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	cases := []struct{ name, body string }{
		{"缺 name", `{"code":"mcloud"}`},
		{"name 只有空白", `{"name":"   ","code":"mcloud"}`},
		{"缺 code", `{"name":"MCloud"}`},
		{"code 只有空白", `{"name":"MCloud","code":" "}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := serveExtra(f.handler, http.MethodPatch, "/admin/upstream/suppliers/7", c.body, adminClaims())
			wantProblem(t, rec, http.StatusUnprocessableEntity, "PLT_VALIDATION_FAILED")
		})
	}
	if f.update.calls != 0 {
		t.Fatal("必填缺失不得触达仓储")
	}
}

// TestUpdateSupplierRejectsInvalidFieldValues 字段格式由领域校验统一判定。
func TestUpdateSupplierRejectsInvalidFieldValues(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	cases := []struct{ name, body string }{
		{"email 非法", `{"name":"MCloud","code":"mcloud","contact_email":"not-an-email"}`},
		{"website 非 http", `{"name":"MCloud","code":"mcloud","website":"ftp://x.example.com"}`},
		{"website 内嵌账号", `{"name":"MCloud","code":"mcloud","website":"https://u:p@x.example.com"}`},
		{"notes 过长", `{"name":"MCloud","code":"mcloud","notes":"` + strings.Repeat("x", 4001) + `"}`},
		{"sort_order 为负", `{"name":"MCloud","code":"mcloud","sort_order":-1}`},
		{"contact_name 空串", `{"name":"MCloud","code":"mcloud","contact_name":""}`},
		{"status 越界", `{"name":"MCloud","code":"mcloud","status":257}`},
		{"未知字段", `{"name":"MCloud","code":"mcloud","foo":1}`},
		{"JSON 畸形", `{`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := serveExtra(f.handler, http.MethodPatch, "/admin/upstream/suppliers/7", c.body, adminClaims())
			wantProblem(t, rec, http.StatusUnprocessableEntity, "PLT_VALIDATION_FAILED")
		})
	}
	if f.update.calls != 0 {
		t.Fatal("非法入参不得触达仓储")
	}
}

// TestUpdateSupplierNotFound 供应商不存在 → 404。
func TestUpdateSupplierNotFound(t *testing.T) {
	f := newExtraFixture(t)

	rec := serveExtra(f.handler, http.MethodPatch, "/admin/upstream/suppliers/404",
		`{"name":"MCloud","code":"mcloud"}`, adminClaims())
	wantProblem(t, rec, http.StatusNotFound, "UPS_SUPPLIER_NOT_FOUND")
	if f.update.calls != 0 {
		t.Fatal("不存在时不得触达仓储")
	}
}

// TestUpdateSupplierInvalidID 非法 ID → 422（不是 404）。
func TestUpdateSupplierInvalidID(t *testing.T) {
	f := newExtraFixture(t)
	for _, id := range []string{"0", "abc", "-1"} {
		t.Run(id, func(t *testing.T) {
			rec := serveExtra(f.handler, http.MethodPatch, "/admin/upstream/suppliers/"+id,
				`{"name":"MCloud","code":"mcloud"}`, adminClaims())
			wantProblem(t, rec, http.StatusUnprocessableEntity, "PLT_VALIDATION_FAILED")
		})
	}
}

// TestUpdateSupplierRepoErrorIs500 仓储故障 → 500 且 detail 不泄露。
func TestUpdateSupplierRepoErrorIs500(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	f.update.err = errors.New("dial tcp 10.0.0.1:3306: connection refused")

	rec := serveExtra(f.handler, http.MethodPatch, "/admin/upstream/suppliers/7",
		`{"name":"MCloud","code":"mcloud"}`, adminClaims())
	p := wantProblem(t, rec, http.StatusInternalServerError, "PLT_INTERNAL")
	if detail := problemDetail(p); detail != "" {
		t.Fatalf("500 的 detail 必须为空，实际 %q", detail)
	}
}

// TestUpdateSupplierDuplicateCodeIs409 并发下编码被占用 → 409（与创建同一口径）。
func TestUpdateSupplierDuplicateCodeIs409(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	f.update.err = fmt.Errorf("adapter: 唯一键冲突: %w", ErrSupplierCodeTaken)

	rec := serveExtra(f.handler, http.MethodPatch, "/admin/upstream/suppliers/7",
		`{"name":"MCloud","code":"mcloud"}`, adminClaims())
	wantProblem(t, rec, http.StatusConflict, "UPS_SUPPLIER_CODE_TAKEN")
}

// ── 余额 ──

func TestGetSupplierBalanceHappy(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	f.binding.byID[1] = okBindingFor(1)
	available, credit := int64(12345), int64(500000)
	ts := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	f.remote.balance = &RemoteBalance{
		Currency: "CNY", Available: "123.45",
		AvailableCents: &available, CreditLimitCents: &credit, UpdatedAt: ts,
	}

	rec := serveExtra(f.handler, http.MethodGet, "/admin/upstream/suppliers/7/balance", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	out := decodeBody(t, rec)
	if out["currency"] != "CNY" || out["available"] != "123.45" {
		t.Fatalf("余额字段映射错误: %s", rec.Body.String())
	}
	if out["available_cents"] != float64(12345) {
		t.Fatalf("available_cents = %v, want 12345", out["available_cents"])
	}
	if out["credit_limit_cents"] != float64(500000) {
		t.Fatalf("credit_limit_cents = %v", out["credit_limit_cents"])
	}
	if out["updated_at"] != "2026-11-20T08:00:00Z" {
		t.Fatalf("updated_at = %v", out["updated_at"])
	}
	if f.remote.lastBind.ID != 1 || f.remote.lastSuppl.ID != 7 {
		t.Fatalf("reader 入参错误: supplier=%d binding=%d", f.remote.lastSuppl.ID, f.remote.lastBind.ID)
	}
}

// TestGetSupplierBalanceFillsUpdatedAt 上游未给时刻时补取数时刻（契约必填）。
func TestGetSupplierBalanceFillsUpdatedAt(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	f.binding.byID[1] = okBindingFor(1)
	f.remote.balance = &RemoteBalance{Currency: "CNY", Available: "0.00"}

	rec := serveExtra(f.handler, http.MethodGet, "/admin/upstream/suppliers/7/balance", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	out := decodeBody(t, rec)
	if out["updated_at"] == nil || out["updated_at"] == "" {
		t.Fatalf("updated_at 必填，实际 %v", out["updated_at"])
	}
	if _, has := out["available_cents"]; has {
		t.Fatalf("上游未给整数分时必须省略 available_cents（不得猜数字），实际 %v", out["available_cents"])
	}
}

// TestGetSupplierBalancePicksEnabledBinding 选路只认启用绑定，且按仓储顺序取第一条。
func TestGetSupplierBalancePicksEnabledBinding(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	disabled := okBindingFor(1)
	disabled.Status = BindingDisabled
	disabled.Priority = 100
	enabled := okBindingFor(2)
	enabled.Priority = 1
	f.binding.byID[1] = disabled
	f.binding.byID[2] = enabled
	f.remote.balance = &RemoteBalance{Currency: "CNY", Available: "1.00"}

	rec := serveExtra(f.handler, http.MethodGet, "/admin/upstream/suppliers/7/balance", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if f.remote.lastBind.ID != 2 {
		t.Fatalf("必须选启用绑定 2（停用绑定即使优先级更高也不得使用），实际 %d", f.remote.lastBind.ID)
	}
}

// TestGetSupplierBalanceNoEnabledBindingIs422 无启用绑定是配置问题 → 422。
func TestGetSupplierBalanceNoEnabledBindingIs422(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	disabled := okBindingFor(1)
	disabled.Status = BindingDisabled
	f.binding.byID[1] = disabled

	rec := serveExtra(f.handler, http.MethodGet, "/admin/upstream/suppliers/7/balance", "", adminClaims())
	wantProblem(t, rec, http.StatusUnprocessableEntity, "PLT_VALIDATION_FAILED")
	if f.remote.balCalls != 0 {
		t.Fatal("无启用绑定时不得调用上游")
	}
}

// TestGetSupplierBalanceSupplierNotFound 供应商不存在 → 404。
func TestGetSupplierBalanceSupplierNotFound(t *testing.T) {
	f := newExtraFixture(t)

	rec := serveExtra(f.handler, http.MethodGet, "/admin/upstream/suppliers/404/balance", "", adminClaims())
	wantProblem(t, rec, http.StatusNotFound, "UPS_SUPPLIER_NOT_FOUND")
}

// TestGetSupplierBalanceUpstreamUnavailableIs502 上游未接入/不可达 → 502。
func TestGetSupplierBalanceUpstreamUnavailableIs502(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	f.binding.byID[1] = okBindingFor(1)
	f.remote.balErr = fmt.Errorf("adapter: %w（UPSTREAM_CLIENT 未配置）", ErrRemoteUnavailable)

	rec := serveExtra(f.handler, http.MethodGet, "/admin/upstream/suppliers/7/balance", "", adminClaims())
	p := wantProblem(t, rec, http.StatusBadGateway, string(CodeUPSRemoteUnavailable))
	if strings.Contains(problemDetail(p), "UPSTREAM_CLIENT") {
		t.Fatalf("detail 不得回显部署内部标识: %v", problemDetail(p))
	}
}

// TestGetSupplierBalanceBadPayloadIs502 上游响应不合约定 → 502（不是 200 脏数据）。
func TestGetSupplierBalanceBadPayloadIs502(t *testing.T) {
	cases := []struct {
		name string
		bal  *RemoteBalance
	}{
		{"缺币种", &RemoteBalance{Available: "1.00"}},
		{"缺余额原文", &RemoteBalance{Currency: "CNY"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newExtraFixture(t, okSupplier(7, "mcloud"))
			f.binding.byID[1] = okBindingFor(1)
			f.remote.balance = c.bal
			rec := serveExtra(f.handler, http.MethodGet, "/admin/upstream/suppliers/7/balance", "", adminClaims())
			wantProblem(t, rec, http.StatusBadGateway, string(CodeUPSRemoteUnavailable))
		})
	}
}

// TestGetSupplierBalanceNilResultIs500 reader 违约（nil, nil）→ 500，不得当作空余额。
func TestGetSupplierBalanceNilResultIs500(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	f.binding.byID[1] = okBindingFor(1)
	f.remote.balanceNil = true

	rec := serveExtra(f.handler, http.MethodGet, "/admin/upstream/suppliers/7/balance", "", adminClaims())
	wantProblem(t, rec, http.StatusInternalServerError, "PLT_INTERNAL")
}

// TestGetSupplierBalanceGenericErrorIs500 非哨兵错误 → 500（不得伪装成上游故障）。
func TestGetSupplierBalanceGenericErrorIs500(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	f.binding.byID[1] = okBindingFor(1)
	f.remote.balErr = errors.New("panic recovery: index out of range")

	rec := serveExtra(f.handler, http.MethodGet, "/admin/upstream/suppliers/7/balance", "", adminClaims())
	p := wantProblem(t, rec, http.StatusInternalServerError, "PLT_INTERNAL")
	if detail := problemDetail(p); detail != "" {
		t.Fatalf("500 的 detail 必须为空，实际 %q", detail)
	}
}

// ── 上游商品 ──

func TestListSupplierProductsHappy(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	f.binding.byID[1] = okBindingFor(1)
	price := int64(9900)
	stock := int32(5)
	region := "cn-hk"
	f.remote.products = []RemoteProduct{
		{RemoteID: "p-1", Name: "入门型", PriceCents: &price, Stock: &stock, Region: &region},
		{RemoteID: "p-2", Name: "标准型"},
	}

	rec := serveExtra(f.handler, http.MethodGet, "/admin/upstream/suppliers/7/products", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	if body["total"] != float64(2) || body["page"] != float64(1) || body["page_size"] != float64(20) {
		t.Fatalf("分页元数据错误: %s", rec.Body.String())
	}
	first := firstDataItem(t, body)
	if first["remote_id"] != "p-1" || first["name"] != "入门型" {
		t.Fatalf("商品字段映射错误: %v", first)
	}
	if first["price_cents"] != float64(9900) {
		t.Fatalf("price_cents = %v", first["price_cents"])
	}
	if strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("响应不得含凭据字段: %s", rec.Body.String())
	}
}

// TestListSupplierProductsLocalPagination 分页在本地切片，total 与当前页同源。
func TestListSupplierProductsLocalPagination(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	f.binding.byID[1] = okBindingFor(1)
	for i := 1; i <= 5; i++ {
		f.remote.products = append(f.remote.products, RemoteProduct{
			RemoteID: fmt.Sprintf("p-%d", i), Name: fmt.Sprintf("商品 %d", i),
		})
	}

	rec := serveExtra(f.handler, http.MethodGet,
		"/admin/upstream/suppliers/7/products?page=2&page_size=2", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	list, ok := body["list"].([]any)
	if !ok || len(list) != 2 {
		t.Fatalf("第 2 页应有 2 条，实际 %s", rec.Body.String())
	}
	first, ok := list[0].(map[string]any)
	if !ok {
		t.Fatalf("第 2 页首条不是对象: %v", list[0])
	}
	if first["remote_id"] != "p-3" {
		t.Fatalf("第 2 页首条应为 p-3，实际 %v", first["remote_id"])
	}
	if body["total"] != float64(5) || body["total_pages"] != float64(3) {
		t.Fatalf("分页元数据错误: %s", rec.Body.String())
	}
}

// TestListSupplierProductsEmptyIsArray 上游没有商品时返回 []（不是 null）。
func TestListSupplierProductsEmptyIsArray(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	f.binding.byID[1] = okBindingFor(1)

	rec := serveExtra(f.handler, http.MethodGet, "/admin/upstream/suppliers/7/products", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"list":[]`) {
		t.Fatalf("空目录必须是 []: %s", rec.Body.String())
	}
	body := decodeBody(t, rec)
	if body["total"] != float64(0) {
		t.Fatalf("total = %v, want 0", body["total"])
	}
}

// TestListSupplierProductsOutOfRangePage 越界页返回空数组（不是 422）。
func TestListSupplierProductsOutOfRangePage(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	f.binding.byID[1] = okBindingFor(1)
	f.remote.products = []RemoteProduct{{RemoteID: "p-1", Name: "入门型"}}

	rec := serveExtra(f.handler, http.MethodGet,
		"/admin/upstream/suppliers/7/products?page=99", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	list, ok := body["list"].([]any)
	if !ok || len(list) != 0 {
		t.Fatalf("越界页应为空数组，实际 %s", rec.Body.String())
	}
	if body["total"] != float64(1) {
		t.Fatalf("越界页 total 仍应是真实总数，实际 %v", body["total"])
	}
}

// TestListSupplierProductsBadPaging 分页参数非法 → 422（与既有列表同口径）。
func TestListSupplierProductsBadPaging(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	for _, q := range []string{"page=0", "page=abc", "page_size=0", "page_size=101"} {
		t.Run(q, func(t *testing.T) {
			rec := serveExtra(f.handler, http.MethodGet,
				"/admin/upstream/suppliers/7/products?"+q, "", adminClaims())
			wantProblem(t, rec, http.StatusUnprocessableEntity, "PLT_VALIDATION_FAILED")
		})
	}
	if f.remote.prodCalls != 0 {
		t.Fatal("分页非法时不得调用上游")
	}
}

// TestListSupplierProductsSupplierNotFound 供应商不存在 → 404。
func TestListSupplierProductsSupplierNotFound(t *testing.T) {
	f := newExtraFixture(t)

	rec := serveExtra(f.handler, http.MethodGet, "/admin/upstream/suppliers/404/products", "", adminClaims())
	wantProblem(t, rec, http.StatusNotFound, "UPS_SUPPLIER_NOT_FOUND")
}

// TestListSupplierProductsBadItemRejectsWholeBatch 任一条不合约定即整批 502。
//
// 部分下发会让运营以为目录只有前面几条，进而漏配商品。
func TestListSupplierProductsBadItemRejectsWholeBatch(t *testing.T) {
	negative := int64(-1)
	badStock := int32(-2)
	cases := []struct {
		name  string
		items []RemoteProduct
	}{
		{"缺 remote_id", []RemoteProduct{{RemoteID: "p-1", Name: "ok"}, {Name: "缺 ID"}}},
		{"缺 name", []RemoteProduct{{RemoteID: "p-1", Name: "ok"}, {RemoteID: "p-2"}}},
		{"负价格", []RemoteProduct{{RemoteID: "p-1", Name: "ok", PriceCents: &negative}}},
		{"负库存", []RemoteProduct{{RemoteID: "p-1", Name: "ok", Stock: &badStock}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newExtraFixture(t, okSupplier(7, "mcloud"))
			f.binding.byID[1] = okBindingFor(1)
			f.remote.products = c.items
			rec := serveExtra(f.handler, http.MethodGet, "/admin/upstream/suppliers/7/products", "", adminClaims())
			wantProblem(t, rec, http.StatusBadGateway, string(CodeUPSRemoteUnavailable))
		})
	}
}

// TestListSupplierProductsUpstreamUnavailableIs502 上游未接入 → 502。
func TestListSupplierProductsUpstreamUnavailableIs502(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	f.binding.byID[1] = okBindingFor(1)
	f.remote.prodErr = fmt.Errorf("adapter: %w", ErrRemoteUnavailable)

	rec := serveExtra(f.handler, http.MethodGet, "/admin/upstream/suppliers/7/products", "", adminClaims())
	wantProblem(t, rec, http.StatusBadGateway, string(CodeUPSRemoteUnavailable))
}

// TestListSupplierProductsGenericErrorIs500 非哨兵错误 → 500（不得伪装成上游故障）。
func TestListSupplierProductsGenericErrorIs500(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	f.binding.byID[1] = okBindingFor(1)
	f.remote.prodErr = errors.New("runtime error: index out of range [3] with length 2")

	rec := serveExtra(f.handler, http.MethodGet, "/admin/upstream/suppliers/7/products", "", adminClaims())
	p := wantProblem(t, rec, http.StatusInternalServerError, "PLT_INTERNAL")
	if detail := problemDetail(p); detail != "" {
		t.Fatalf("500 的 detail 必须为空，实际 %q", detail)
	}
}

// TestUnavailableRemoteReaderRejects 显式桩必须让两个端点都 502（不得伪造数据）。
func TestUnavailableRemoteReaderRejects(t *testing.T) {
	f := newExtraFixture(t, okSupplier(7, "mcloud"))
	f.binding.byID[1] = okBindingFor(1)

	svc, err := NewSupplierService(f.supplier)
	if err != nil {
		t.Fatalf("构造 SupplierService 失败: %v", err)
	}
	bindingSvc, err := NewBindingService(f.binding, lookupWith(okSupplier(7, "mcloud")))
	if err != nil {
		t.Fatalf("构造 BindingService 失败: %v", err)
	}
	remoteSvc, err := NewSupplierRemoteService(svc, bindingSvc, UnavailableRemoteReader{Reason: "UPSTREAM_CLIENT 未配置"})
	if err != nil {
		t.Fatalf("构造 SupplierRemoteService 失败: %v", err)
	}
	h, err := NewExtraHandler(ExtraDeps{
		SupplierUpdates: f.handler.updates,
		Remote:          remoteSvc,
		ClaimsFrom:      claimsFromContext,
	})
	if err != nil {
		t.Fatalf("构造 ExtraHandler 失败: %v", err)
	}

	for _, target := range []string{
		"/admin/upstream/suppliers/7/balance",
		"/admin/upstream/suppliers/7/products",
	} {
		t.Run(target, func(t *testing.T) {
			rec := serveExtra(h, http.MethodGet, target, "", adminClaims())
			p := wantProblem(t, rec, http.StatusBadGateway, string(CodeUPSRemoteUnavailable))
			if strings.Contains(problemDetail(p), "UPSTREAM_CLIENT") {
				t.Fatalf("detail 不得回显部署内部标识: %v", problemDetail(p))
			}
		})
	}
}

// ── DTO 边界 ──

// TestOptionalStringUnmarshal 三态解码：缺席 / null / 字符串 / 非法类型。
func TestOptionalStringUnmarshal(t *testing.T) {
	type payload struct {
		A OptionalString `json:"a"`
		B OptionalString `json:"b"`
		C OptionalString `json:"c"`
	}
	var p payload
	if err := json.Unmarshal([]byte(`{"b":null,"c":"v"}`), &p); err != nil {
		t.Fatalf("反序列化失败: %v", err)
	}
	if p.A.Present {
		t.Fatal("缺席字段必须 Present=false")
	}
	if !p.B.Present || p.B.Value != nil {
		t.Fatalf("显式 null 必须 Present=true 且 Value=nil，实际 %+v", p.B)
	}
	if !p.C.Present || p.C.Value == nil || *p.C.Value != "v" {
		t.Fatalf("字符串必须 Present=true 且 Value 指向值，实际 %+v", p.C)
	}

	var bad payload
	if err := json.Unmarshal([]byte(`{"a":123}`), &bad); err == nil {
		t.Fatal("数字应被拒绝（字段类型不匹配），不得静默转成字符串")
	}
}

// TestSupplierBalanceDTOOmitsUnknownCents 上游给不出整数分时字段必须省略。
func TestSupplierBalanceDTOOmitsUnknownCents(t *testing.T) {
	ts := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	raw, err := json.Marshal(newSupplierBalanceDTO(&RemoteBalance{
		Currency: "CNY", Available: "n/a", UpdatedAt: ts,
	}))
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("反序列化失败: %v", err)
	}
	if _, has := out["available_cents"]; has {
		t.Fatalf("未给出整数分时不得输出 available_cents: %s", raw)
	}
	if out["updated_at"] != "2026-11-20T00:00:00Z" {
		t.Fatalf("updated_at = %v", out["updated_at"])
	}
}
