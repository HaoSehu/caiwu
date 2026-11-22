package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 测试替身 ──

// fakeSupplierRepo 是 SupplierRepository 的内存实现。
type fakeSupplierRepo struct {
	byID    map[uint64]*Supplier
	byCode  map[string]*Supplier
	getErr  error
	codeErr error
	listErr error
	cntErr  error
	listLim int32
	listOff int32
	// listCalls 记录 List 被调用的次数，用于断言越界页不会打到仓储。
	listCalls int
}

func newFakeSupplierRepo(items ...*Supplier) *fakeSupplierRepo {
	r := &fakeSupplierRepo{byID: map[uint64]*Supplier{}, byCode: map[string]*Supplier{}}
	for _, s := range items {
		r.byID[s.ID] = s
		r.byCode[s.Code] = s
	}
	return r
}

func (r *fakeSupplierRepo) GetByID(_ context.Context, id uint64) (*Supplier, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	if s, ok := r.byID[id]; ok {
		return s, nil
	}
	return nil, ErrSupplierNotFound
}

func (r *fakeSupplierRepo) GetByCode(_ context.Context, code string) (*Supplier, error) {
	if r.codeErr != nil {
		return nil, r.codeErr
	}
	if s, ok := r.byCode[code]; ok {
		return s, nil
	}
	return nil, ErrSupplierNotFound
}

func (r *fakeSupplierRepo) List(_ context.Context, _ SupplierFilter, limit, offset int32) ([]Supplier, error) {
	r.listCalls++
	r.listLim, r.listOff = limit, offset
	if r.listErr != nil {
		return nil, r.listErr
	}
	out := make([]Supplier, 0, len(r.byID))
	for _, s := range r.byID {
		out = append(out, *s)
	}
	return out, nil
}

func (r *fakeSupplierRepo) Count(_ context.Context, _ SupplierFilter) (int64, error) {
	if r.cntErr != nil {
		return 0, r.cntErr
	}
	return int64(len(r.byID)), nil
}

// nilSupplierRepo 返回 (nil, nil)，用于验证适配器违约被识别。
type nilSupplierRepo struct{ fakeSupplierRepo }

func (r *nilSupplierRepo) GetByCode(context.Context, string) (*Supplier, error) { return nil, nil }
func (r *nilSupplierRepo) GetByID(context.Context, uint64) (*Supplier, error)   { return nil, nil }

// okSupplier 构造一个字段完整的启用供应商。
func okSupplier(id uint64, code string) *Supplier {
	return &Supplier{
		ID:        id,
		Name:      "供应商 " + code,
		Code:      code,
		Status:    SupplierEnabled,
		SortOrder: 10,
	}
}

func newSupplierService(t *testing.T, repo SupplierRepository) *SupplierService {
	t.Helper()
	s, err := NewSupplierService(repo)
	if err != nil {
		t.Fatalf("构造 SupplierService 失败: %v", err)
	}
	return s
}

// codeOf 取出业务错误码，便于断言。
func codeOf(t *testing.T, err error) errs.Code {
	t.Helper()
	e := errs.As(err)
	if e == nil {
		t.Fatalf("期望业务错误（带错误码），实际得到: %v", err)
	}
	return e.Code
}

// ── 构造器 ──

// TestNewSupplierServiceRejectsNil nil 仓储必须在装配阶段就拒绝。
func TestNewSupplierServiceRejectsNil(t *testing.T) {
	if _, err := NewSupplierService(nil); err == nil {
		t.Fatal("nil 仓储应报错（fail-closed）")
	}
	if _, err := NewSupplierService(nil); codeOf(t, err) != errs.CodePLTInternal {
		t.Fatalf("期望 PLT_INTERNAL，实际 %s", codeOf(t, err))
	}
}

// TestSupplierServiceZeroValueRejected 零值服务不得放行（会 nil 解引用）。
func TestSupplierServiceZeroValueRejected(t *testing.T) {
	var s SupplierService
	if _, err := s.Get(context.Background(), 1); err == nil {
		t.Fatal("零值服务应报初始化错误")
	}
	if _, err := s.GetByCode(context.Background(), "x"); err == nil {
		t.Fatal("零值服务应报初始化错误")
	}
	if _, err := s.List(context.Background(), SupplierFilter{}, 1, 10); err == nil {
		t.Fatal("零值服务应报初始化错误")
	}
	if err := s.EnsureCodeAvailable(context.Background(), "x", 0); err == nil {
		t.Fatal("零值服务应报初始化错误")
	}
}

// ── Get / GetByCode ──

func TestSupplierGet(t *testing.T) {
	repo := newFakeSupplierRepo(okSupplier(7, "mcloud"))
	svc := newSupplierService(t, repo)

	got, err := svc.Get(context.Background(), 7)
	if err != nil {
		t.Fatalf("读取供应商失败: %v", err)
	}
	if got.Code != "mcloud" {
		t.Fatalf("code 不符: %q", got.Code)
	}
}

// TestSupplierGetRejectsBadID ID 为 0 会被越权利用，必须 422。
func TestSupplierGetRejectsBadID(t *testing.T) {
	svc := newSupplierService(t, newFakeSupplierRepo())
	_, err := svc.Get(context.Background(), 0)
	if err == nil || codeOf(t, err) != errs.CodePLTValidationFailed {
		t.Fatalf("期望 PLT_VALIDATION_FAILED，实际 %v", err)
	}
}

// TestSupplierGetNotFound 不存在必须是 UPS_SUPPLIER_NOT_FOUND（404），且保留原因链。
func TestSupplierGetNotFound(t *testing.T) {
	svc := newSupplierService(t, newFakeSupplierRepo())
	_, err := svc.Get(context.Background(), 99)
	if codeOf(t, err) != errs.CodeUPSSupplierNotFound {
		t.Fatalf("期望 UPS_SUPPLIER_NOT_FOUND，实际 %v", err)
	}
	if !errors.Is(err, ErrSupplierNotFound) {
		t.Fatal("错误链应保留仓储哨兵，便于日志定位")
	}
}

// TestSupplierGetAdapterViolation 适配器返回 (nil, nil) 不得把 nil 透给调用方。
func TestSupplierGetAdapterViolation(t *testing.T) {
	svc := newSupplierService(t, &nilSupplierRepo{})
	if _, err := svc.Get(context.Background(), 5); codeOf(t, err) != errs.CodeUPSSupplierNotFound {
		t.Fatalf("期望 UPS_SUPPLIER_NOT_FOUND，实际 %v", err)
	}
	if _, err := svc.GetByCode(context.Background(), "mcloud"); codeOf(t, err) != errs.CodeUPSSupplierNotFound {
		t.Fatalf("期望 UPS_SUPPLIER_NOT_FOUND，实际 %v", err)
	}
}

// TestSupplierGetRepoError 仓储错误必须包装后上抛，不能被吞成 404。
func TestSupplierGetRepoError(t *testing.T) {
	repo := newFakeSupplierRepo()
	repo.getErr = errors.New("db down")
	svc := newSupplierService(t, repo)
	_, err := svc.Get(context.Background(), 1)
	if err == nil || errs.As(err) != nil {
		t.Fatalf("仓储故障应作为内部错误返回（无业务码），实际 %v", err)
	}
	if !errors.Is(err, repo.getErr) {
		t.Fatal("错误链应保留原始原因")
	}
}

func TestSupplierGetByCode(t *testing.T) {
	svc := newSupplierService(t, newFakeSupplierRepo(okSupplier(3, "zjmf_finance")))
	got, err := svc.GetByCode(context.Background(), "zjmf_finance")
	if err != nil {
		t.Fatalf("按编码读取失败: %v", err)
	}
	if got.ID != 3 {
		t.Fatalf("ID 不符: %d", got.ID)
	}
}

// TestSupplierGetByCodeRejectsInvalidCode 非法编码在查库前就拒绝。
func TestSupplierGetByCodeRejectsInvalidCode(t *testing.T) {
	cases := []struct {
		name string
		code string
	}{
		{"empty", ""},
		{"leading space", " mcloud"},
		{"trailing space", "mcloud "},
		{"slash", "mcloud/primary"},
		{"chinese", "云供应商"},
		{"too long", strings.Repeat("a", maxSupplierCodeLen+1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := newSupplierService(t, newFakeSupplierRepo())
			_, err := svc.GetByCode(context.Background(), tc.code)
			if err == nil || codeOf(t, err) != errs.CodePLTValidationFailed {
				t.Fatalf("编码 %q 应被拒为 422，实际 %v", tc.code, err)
			}
		})
	}
}

func TestSupplierGetByCodeNotFound(t *testing.T) {
	svc := newSupplierService(t, newFakeSupplierRepo())
	_, err := svc.GetByCode(context.Background(), "missing")
	if codeOf(t, err) != errs.CodeUPSSupplierNotFound {
		t.Fatalf("期望 UPS_SUPPLIER_NOT_FOUND，实际 %v", err)
	}
}

// ── EnsureCodeAvailable ──

func TestEnsureCodeAvailableFree(t *testing.T) {
	svc := newSupplierService(t, newFakeSupplierRepo(okSupplier(1, "mcloud")))
	if err := svc.EnsureCodeAvailable(context.Background(), "newcode", 0); err != nil {
		t.Fatalf("空闲编码不应报错: %v", err)
	}
}

// TestEnsureCodeAvailableSelf 编辑自身时不应把自己的编码算成占用。
func TestEnsureCodeAvailableSelf(t *testing.T) {
	svc := newSupplierService(t, newFakeSupplierRepo(okSupplier(1, "mcloud")))
	if err := svc.EnsureCodeAvailable(context.Background(), "mcloud", 1); err != nil {
		t.Fatalf("排除自身后不应报错: %v", err)
	}
}

// TestEnsureCodeAvailableTaken 编码被他人占用时必须带字段错误，便于前端定位。
func TestEnsureCodeAvailableTaken(t *testing.T) {
	svc := newSupplierService(t, newFakeSupplierRepo(okSupplier(2, "mcloud")))
	err := svc.EnsureCodeAvailable(context.Background(), "mcloud", 5)
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("期望 PLT_VALIDATION_FAILED，实际 %v", err)
	}
	if len(e.Fields) != 1 || e.Fields[0].Field != "code" {
		t.Fatalf("应携带 code 字段错误，实际 %+v", e.Fields)
	}
	if !strings.Contains(e.Detail, "2") {
		t.Fatalf("详情应指出占用者是哪个供应商，实际 %q", e.Detail)
	}
}

// TestEnsureCodeAvailableAdapterViolation (nil,nil) 无法判定占用，只能报内部错误。
func TestEnsureCodeAvailableAdapterViolation(t *testing.T) {
	svc := newSupplierService(t, &nilSupplierRepo{})
	err := svc.EnsureCodeAvailable(context.Background(), "mcloud", 0)
	if codeOf(t, err) != errs.CodePLTInternal {
		t.Fatalf("期望 PLT_INTERNAL（不猜），实际 %v", err)
	}
}

func TestEnsureCodeAvailableRepoError(t *testing.T) {
	repo := newFakeSupplierRepo()
	repo.codeErr = errors.New("timeout")
	svc := newSupplierService(t, repo)
	err := svc.EnsureCodeAvailable(context.Background(), "mcloud", 0)
	if err == nil || errs.As(err) != nil {
		t.Fatalf("仓储故障应作为内部错误，实际 %v", err)
	}
	if !errors.Is(err, repo.codeErr) {
		t.Fatal("错误链应保留原始原因")
	}
}

func TestEnsureCodeAvailableRejectsBadCode(t *testing.T) {
	svc := newSupplierService(t, newFakeSupplierRepo())
	if err := svc.EnsureCodeAvailable(context.Background(), "", 0); err == nil {
		t.Fatal("空编码应被拒绝")
	}
	if err := svc.EnsureCodeAvailable(context.Background(), "ok", 0); err != nil {
		t.Fatalf("excludeID=0 表示新建，不应报错: %v", err)
	}
}

// ── List ──

func TestSupplierListNormalizesPaging(t *testing.T) {
	cases := []struct {
		name             string
		page, size       int32
		wantPage, wantSz int32
	}{
		{"zero page and size", 0, 0, 1, defaultSupplierPageSize},
		{"negative", -3, -1, 1, defaultSupplierPageSize},
		{"too big size", 2, 500, 2, maxSupplierPageSize},
		{"valid", 3, 25, 3, 25},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeSupplierRepo(okSupplier(1, "a"))
			svc := newSupplierService(t, repo)
			page, err := svc.List(context.Background(), SupplierFilter{}, tc.page, tc.size)
			if err != nil {
				t.Fatalf("列表失败: %v", err)
			}
			if page.Page != tc.wantPage || page.PageSize != tc.wantSz {
				t.Fatalf("分页归一化不符：得到 page=%d size=%d，期望 %d/%d",
					page.Page, page.PageSize, tc.wantPage, tc.wantSz)
			}
		})
	}
}

// TestSupplierListRejectsInvalidStatusFilter 闭集字段非法必须 422，不能猜默认值。
func TestSupplierListRejectsInvalidStatusFilter(t *testing.T) {
	svc := newSupplierService(t, newFakeSupplierRepo())
	bad := SupplierStatus(7)
	_, err := svc.List(context.Background(), SupplierFilter{Status: &bad}, 1, 20)
	if err == nil || codeOf(t, err) != errs.CodePLTValidationFailed {
		t.Fatalf("期望 PLT_VALIDATION_FAILED，实际 %v", err)
	}
}

func TestSupplierListRejectsLongKeyword(t *testing.T) {
	svc := newSupplierService(t, newFakeSupplierRepo())
	_, err := svc.List(context.Background(), SupplierFilter{
		Keyword: strings.Repeat("k", maxSupplierKeywordLen+1),
	}, 1, 20)
	if err == nil || codeOf(t, err) != errs.CodePLTValidationFailed {
		t.Fatalf("超长 keyword 应被拒绝，实际 %v", err)
	}
}

// TestSupplierListEmptyIsNotNil 空列表必须是 []，前端 .map 对 null 会崩。
func TestSupplierListEmptyIsNotNil(t *testing.T) {
	svc := newSupplierService(t, newFakeSupplierRepo())
	page, err := svc.List(context.Background(), SupplierFilter{}, 1, 20)
	if err != nil {
		t.Fatalf("列表失败: %v", err)
	}
	if page.Items == nil {
		t.Fatal("空列表不能是 nil")
	}
	if page.Total != 0 || page.TotalPages != 0 {
		t.Fatalf("空结果的分页元数据不符: %+v", page)
	}
}

// TestSupplierListOutOfRangePageSkipsRepo 越界页直接返回空页，不查库。
func TestSupplierListOutOfRangePageSkipsRepo(t *testing.T) {
	repo := newFakeSupplierRepo(okSupplier(1, "a"), okSupplier(2, "b"))
	svc := newSupplierService(t, repo)
	page, err := svc.List(context.Background(), SupplierFilter{}, 100, 20)
	if err != nil {
		t.Fatalf("列表失败: %v", err)
	}
	if len(page.Items) != 0 || page.Total != 2 {
		t.Fatalf("越界页应为空且 total 仍正确: %+v", page)
	}
	if repo.listCalls != 0 {
		t.Fatalf("越界页不应查询仓储，实际调用 %d 次", repo.listCalls)
	}
}

// TestSupplierListOffsetSaturation 超大页码不得让 offset 回绕成负数去查库。
func TestSupplierListOffsetSaturation(t *testing.T) {
	repo := newFakeSupplierRepo(okSupplier(1, "a"))
	// 用一个极大但合法的 total 触发 offset 饱和分支：让 Count 返回大数。
	big := &bigCountRepo{fakeSupplierRepo: repo, total: 1 << 40}
	svc := newSupplierService(t, big)
	page, err := svc.List(context.Background(), SupplierFilter{}, 1<<30, 100)
	if err != nil {
		t.Fatalf("列表失败: %v", err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("饱和偏移应返回空页: %+v", page)
	}
	if repo.listCalls != 0 {
		t.Fatal("饱和偏移不应查询仓储")
	}
}

// bigCountRepo 让 Count 返回可控的大数，用于覆盖偏移饱和分支。
type bigCountRepo struct {
	*fakeSupplierRepo
	total int64
}

func (r *bigCountRepo) Count(context.Context, SupplierFilter) (int64, error) { return r.total, nil }

// TestSupplierListNegativeCount 负计数是数据异常，不能透给前端。
func TestSupplierListNegativeCount(t *testing.T) {
	repo := &bigCountRepo{fakeSupplierRepo: newFakeSupplierRepo(), total: -5}
	svc := newSupplierService(t, repo)
	_, err := svc.List(context.Background(), SupplierFilter{}, 1, 20)
	if codeOf(t, err) != errs.CodePLTInternal {
		t.Fatalf("期望 PLT_INTERNAL，实际 %v", err)
	}
}

func TestSupplierListRepoErrors(t *testing.T) {
	repo := newFakeSupplierRepo(okSupplier(1, "a"))
	repo.cntErr = errors.New("count failed")
	svc := newSupplierService(t, repo)
	if _, err := svc.List(context.Background(), SupplierFilter{}, 1, 20); err == nil {
		t.Fatal("Count 失败应上抛")
	}

	repo2 := newFakeSupplierRepo(okSupplier(1, "a"))
	repo2.listErr = errors.New("list failed")
	svc2 := newSupplierService(t, repo2)
	if _, err := svc2.List(context.Background(), SupplierFilter{}, 1, 20); err == nil {
		t.Fatal("List 失败应上抛")
	}
}

// TestSupplierTotalPages 覆盖向上取整与饱和。
func TestSupplierTotalPages(t *testing.T) {
	cases := []struct {
		total    int64
		pageSize int32
		want     int32
	}{
		{0, 20, 0},
		{-1, 20, 0},
		{1, 20, 1},
		{20, 20, 1},
		{21, 20, 2},
		{1 << 40, 1, maxSupplierTotalPages},
		{100, 0, 0},
	}
	for _, tc := range cases {
		if got := supplierTotalPages(tc.total, tc.pageSize); got != tc.want {
			t.Fatalf("total=%d size=%d 期望 %d，得到 %d", tc.total, tc.pageSize, tc.want, got)
		}
	}
}

// ── 模型校验（拒绝路径） ──

func TestSupplierValidateRejects(t *testing.T) {
	ptr := func(s string) *string { return &s }
	base := func() Supplier { return *okSupplier(1, "mcloud") }

	cases := []struct {
		name   string
		mutate func(*Supplier)
	}{
		{"空名称", func(s *Supplier) { s.Name = "" }},
		{"名称首尾空白", func(s *Supplier) { s.Name = " 甲方 " }},
		{"名称超长", func(s *Supplier) { s.Name = strings.Repeat("名", maxSupplierNameLen+1) }},
		{"空编码", func(s *Supplier) { s.Code = "" }},
		{"编码含斜杠", func(s *Supplier) { s.Code = "a/b" }},
		{"编码含中文", func(s *Supplier) { s.Code = "供应商" }},
		{"编码超长", func(s *Supplier) { s.Code = strings.Repeat("c", maxSupplierCodeLen+1) }},
		{"状态越界", func(s *Supplier) { s.Status = SupplierStatus(2) }},
		{"排序为负", func(s *Supplier) { s.SortOrder = -1 }},
		{"排序超上限", func(s *Supplier) { s.SortOrder = maxSupplierSortOrder + 1 }},
		{"联系人空串", func(s *Supplier) { s.ContactName = ptr("") }},
		{"联系人超长", func(s *Supplier) { s.ContactName = ptr(strings.Repeat("c", maxContactNameLen+1)) }},
		{"电话含字母", func(s *Supplier) { s.ContactPhone = ptr("138abc") }},
		{"电话空串", func(s *Supplier) { s.ContactPhone = ptr("") }},
		{"邮箱无 at", func(s *Supplier) { s.ContactEmail = ptr("nope.example.com") }},
		{"邮箱双 at", func(s *Supplier) { s.ContactEmail = ptr("a@@b.com") }},
		{"邮箱无域名点", func(s *Supplier) { s.ContactEmail = ptr("a@localhost") }},
		{"邮箱带尖括号", func(s *Supplier) { s.ContactEmail = ptr("A <a@b.com>") }},
		{"邮箱域名以点结尾", func(s *Supplier) { s.ContactEmail = ptr("a@b.com.") }},
		{"邮箱空串", func(s *Supplier) { s.ContactEmail = ptr("") }},
		{"官网非 http", func(s *Supplier) { s.Website = ptr("ftp://example.com") }},
		{"官网无主机", func(s *Supplier) { s.Website = ptr("https:///path") }},
		{"官网内嵌账号", func(s *Supplier) { s.Website = ptr("https://user:pass@example.com") }},
		{"备注空串", func(s *Supplier) { s.Notes = ptr("") }},
		{"备注超长", func(s *Supplier) { s.Notes = ptr(strings.Repeat("n", maxSupplierNotesLen+1)) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := base()
			tc.mutate(&s)
			err := s.Validate()
			if err == nil {
				t.Fatal("期望校验失败")
			}
			if codeOf(t, err) != errs.CodePLTValidationFailed {
				t.Fatalf("期望 PLT_VALIDATION_FAILED，实际 %s", codeOf(t, err))
			}
		})
	}
}

// TestSupplierValidateAccepts 最小合法行与「全可空字段留空」都应通过。
func TestSupplierValidateAccepts(t *testing.T) {
	s := Supplier{Name: "甲方", Code: "mcloud", Status: SupplierEnabled}
	if err := s.Validate(); err != nil {
		t.Fatalf("最小合法供应商应通过: %v", err)
	}
	if !s.Enabled() {
		t.Fatal("启用状态的供应商应报告为启用")
	}
	if s.Status.Label() != labelEnabled {
		t.Fatalf("标签不符: %q", s.Status.Label())
	}
	var nilSupplier *Supplier
	if nilSupplier.Enabled() {
		t.Fatal("nil 供应商不得报告为启用")
	}
}

func TestSupplierValidateAcceptsFullContact(t *testing.T) {
	ptr := func(s string) *string { return &s }
	s := *okSupplier(1, "mcloud")
	s.ContactName = ptr("张三")
	s.ContactPhone = ptr("+86 (10) 1234-5678")
	s.ContactEmail = ptr("ops@example.com")
	s.Website = ptr("https://example.com")
	s.Notes = ptr("主供应商")
	if err := s.Validate(); err != nil {
		t.Fatalf("完整合法供应商应通过: %v", err)
	}
}

// TestSupplierStatusFromDB 值域必须显式、非法值报内部错误。
func TestSupplierStatusFromDB(t *testing.T) {
	if st, err := SupplierStatusFromDB(0); err != nil || st != SupplierDisabled {
		t.Fatalf("0 应为停用: %v %v", st, err)
	}
	if st, err := SupplierStatusFromDB(1); err != nil || st != SupplierEnabled {
		t.Fatalf("1 应为启用: %v %v", st, err)
	}
	_, err := SupplierStatusFromDB(2)
	if codeOf(t, err) != errs.CodePLTInternal {
		t.Fatalf("非法值应报 PLT_INTERNAL，实际 %v", err)
	}
}

func TestSupplierStatusValidAndLabel(t *testing.T) {
	if !SupplierEnabled.Valid() || !SupplierDisabled.Valid() {
		t.Fatal("0/1 都应合法")
	}
	if SupplierStatus(3).Valid() {
		t.Fatal("3 不应合法")
	}
	if SupplierEnabled.Label() != "启用" || SupplierDisabled.Label() != "停用" {
		t.Fatal("标签不符")
	}
	if SupplierStatus(3).Label() != "未知" {
		t.Fatal("未知状态标签应为「未知」")
	}
}

// ── 绑定模型校验 ──

func okBinding() *SupplierPluginBinding {
	return &SupplierPluginBinding{
		SupplierID:  7,
		PluginID:    11,
		ProviderKey: "mcloud",
		Environment: EnvironmentProduction,
		Status:      BindingEnabled,
		Priority:    10,
		ConfigJSON:  json.RawMessage(`{"source":"supplier_upsert"}`),
	}
}

func TestBindingValidateRejects(t *testing.T) {
	ptr := func(s string) *string { return &s }
	u := func(v uint64) *uint64 { return &v }
	ts := func() *time.Time { t := time.Now(); return &t }
	badJSON := json.RawMessage(`{not json}`)
	nullJSON := json.RawMessage(`null`)

	cases := []struct {
		name   string
		mutate func(*SupplierPluginBinding)
	}{
		{"供应商 ID 为 0", func(b *SupplierPluginBinding) { b.SupplierID = 0 }},
		{"插件 ID 为 0", func(b *SupplierPluginBinding) { b.PluginID = 0 }},
		{"provider_key 为空", func(b *SupplierPluginBinding) { b.ProviderKey = "" }},
		{"provider_key 带空格", func(b *SupplierPluginBinding) { b.ProviderKey = " mc loud" }},
		{"provider_key 超长", func(b *SupplierPluginBinding) { b.ProviderKey = strings.Repeat("p", maxProviderKeyLen+1) }},
		{"environment 为空", func(b *SupplierPluginBinding) { b.Environment = "" }},
		{"environment 含斜杠", func(b *SupplierPluginBinding) { b.Environment = "prod/us" }},
		{"environment 超长", func(b *SupplierPluginBinding) { b.Environment = strings.Repeat("e", maxEnvironmentLen+1) }},
		{"状态越界", func(b *SupplierPluginBinding) { b.Status = BindingStatus(9) }},
		{"优先级为负", func(b *SupplierPluginBinding) { b.Priority = -1 }},
		{"base_url 非 http", func(b *SupplierPluginBinding) { b.BaseURL = ptr("ftp://x.example.com") }},
		{"base_url 内嵌账号", func(b *SupplierPluginBinding) { b.BaseURL = ptr("https://u:p@x.example.com") }},
		{"account_name 空串", func(b *SupplierPluginBinding) { b.AccountName = ptr("") }},
		{"config_json 非法", func(b *SupplierPluginBinding) { b.ConfigJSON = badJSON }},
		{"config_json 为 null 字面量", func(b *SupplierPluginBinding) { b.ConfigJSON = nullJSON }},
		{"has_secret_json 非法", func(b *SupplierPluginBinding) { b.HasSecretJSON = badJSON }},
		{"检查状态未知", func(b *SupplierPluginBinding) { b.LastCheckStatus = ptr("timeout") }},
		{"检查状态超长", func(b *SupplierPluginBinding) {
			b.LastCheckStatus = ptr(strings.Repeat("s", maxCheckStatusLen+1))
		}},
		{"有错误摘要无状态", func(b *SupplierPluginBinding) { b.LastCheckError = ptr("boom") }},
		{"错误摘要超长", func(b *SupplierPluginBinding) {
			b.LastCheckStatus = ptr("failed")
			b.LastCheckError = ptr(strings.Repeat("e", maxCheckErrorLen+1))
		}},
		{"密文为空白", func(b *SupplierPluginBinding) { b.SecretEncrypted = ptr("   ") }},
		{"密文首尾空白", func(b *SupplierPluginBinding) { b.SecretEncrypted = ptr(" cw1:abc ") }},
		{"created_by 为 0", func(b *SupplierPluginBinding) { b.CreatedBy = u(0) }},
		{"updated_by 为 0", func(b *SupplierPluginBinding) { b.UpdatedBy = u(0) }},
		{"检查时间不影响校验但状态非法", func(b *SupplierPluginBinding) {
			b.LastCheckedAt = ts()
			b.LastCheckStatus = ptr("weird")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := okBinding()
			tc.mutate(b)
			err := b.Validate()
			if err == nil {
				t.Fatal("期望校验失败")
			}
			if codeOf(t, err) != errs.CodePLTValidationFailed {
				t.Fatalf("期望 PLT_VALIDATION_FAILED，实际 %s", codeOf(t, err))
			}
		})
	}
}

func TestBindingValidateAccepts(t *testing.T) {
	if err := okBinding().Validate(); err != nil {
		t.Fatalf("合法绑定应通过: %v", err)
	}
	// 带完整检查结果与凭据的合法绑定。
	b := okBinding()
	status := "success"
	b.LastCheckStatus = &status
	b.SecretEncrypted = new(string)
	*b.SecretEncrypted = `{"iv":"aa","value":"bb","mac":"cc"}`
	b.HasSecretJSON = json.RawMessage(`{"api_key":true}`)
	if err := b.Validate(); err != nil {
		t.Fatalf("完整合法绑定应通过: %v", err)
	}
	if !b.Enabled() || !b.HasSecret() {
		t.Fatal("启用且有凭据的绑定应报告 true")
	}
	var nilBinding *SupplierPluginBinding
	if nilBinding.Enabled() || nilBinding.HasSecret() {
		t.Fatal("nil 绑定不得报告启用或有凭据")
	}
}

func TestBindingStatusFromDB(t *testing.T) {
	if st, err := BindingStatusFromDB(0); err != nil || st != BindingDisabled {
		t.Fatalf("0 应为停用: %v %v", st, err)
	}
	if st, err := BindingStatusFromDB(1); err != nil || st != BindingEnabled {
		t.Fatalf("1 应为启用: %v %v", st, err)
	}
	if _, err := BindingStatusFromDB(2); codeOf(t, err) != errs.CodePLTInternal {
		t.Fatalf("非法值应报 PLT_INTERNAL，实际 %v", err)
	}
	if BindingEnabled.Label() != "启用" || BindingDisabled.Label() != "停用" || BindingStatus(2).Label() != "未知" {
		t.Fatal("标签不符")
	}
	if !CheckSuccess.Known() || !CheckFailed.Known() || CheckStatus("timeout").Known() {
		t.Fatal("CheckStatus.Known 不符")
	}
}

// TestValidateMachineKeyRejectsInvisibleChars 不可见字符会制造「看起来一样」的键。
func TestValidateMachineKeyRejectsInvisibleChars(t *testing.T) {
	cases := []string{"a\tb", "a b", "a\nb", "a b"}
	for _, v := range cases {
		if err := validateMachineKey("k", v, 50); err == nil {
			t.Fatalf("含空白/不可见字符的键 %q 应被拒绝", v)
		}
	}
}

// TestValidateOptionalURLDoesNotLeakValue 错误详情不得回显 URL 原文（可能含凭据）。
func TestValidateOptionalURLDoesNotLeakValue(t *testing.T) {
	raw := "https://user:secret@example.com"
	u := raw
	err := validateOptionalURL("website", &u, maxWebsiteLen)
	if err == nil {
		t.Fatal("内嵌账号的 URL 应被拒绝")
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("错误详情泄漏了凭据：%q", err.Error())
	}
}

// TestValidateSecretRejectsPlaintext 凭据列只存密文：明文必须被拒
// （UPS-CREATE-NO-ENCRYPT）。
func TestValidateSecretRejectsPlaintext(t *testing.T) {
	plain := "sk-live-1234567890abcdef" // 看起来像明文 API key
	if err := validateSecret(&plain); err == nil {
		t.Fatal("明文凭据必须被拒绝（只存密文）")
	}
	// 不是合法信封 JSON 也拒绝。
	notEnv := `{"foo":"bar"}`
	if err := validateSecret(&notEnv); err == nil {
		t.Fatal("非 {iv,value,mac} 结构必须被拒绝")
	}
	// 合法信封通过。
	ok := `{"iv":"aa","value":"bb","mac":"cc"}`
	if err := validateSecret(&ok); err != nil {
		t.Fatalf("合法加密信封应通过: %v", err)
	}
	// nil 表示未配置，允许。
	if err := validateSecret(nil); err != nil {
		t.Fatalf("nil 应允许（未配置）: %v", err)
	}
}
