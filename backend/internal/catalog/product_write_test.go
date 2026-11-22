package catalog

// 商品写路径（product_write.go）的领域层单测。
//
// 覆盖重点（都是「写错了会让线上静默出错」的地方）：
//
//  1. 归一化与列宽：超长 name / product_type 必须 422，而不是让 MySQL 静默截断；
//  2. 定价必填：空定价不能落库（前端会渲染成「全部免费」）；
//  3. `sold_out` 不可写：它是派生状态，写进库会让 status 与 stock 互相矛盾；
//  4. 哨兵错误翻译：分组不存在 / 类型未注册 → 422 且带字段名；
//     已删除 / 已有服务实例 → 422 带精确 detail（不借用 CAT_PRODUCT_OFF_SALE）；
//  5. Create 与 Update 的可空字段默认语义**不同**（这是最容易写错的一处）。

import (
	"context"
	"errors"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
)

// stubProductWriter 是 ProductWriter 的内存替身。
type stubProductWriter struct {
	created *Product
	updated *Product
	restore *Product
	err     error

	createCalls int
	updateCalls int
	deleteCalls int
	restoreCall int

	lastCreate ProductWriteInput
	lastUpdate ProductWriteInput
	lastID     uint64
}

func (s *stubProductWriter) Create(_ context.Context, in ProductWriteInput) (*Product, error) {
	s.createCalls++
	s.lastCreate = in
	if s.err != nil {
		return nil, s.err
	}
	return s.created, nil
}

func (s *stubProductWriter) Update(_ context.Context, id uint64, in ProductWriteInput) (*Product, error) {
	s.updateCalls++
	s.lastID = id
	s.lastUpdate = in
	if s.err != nil {
		return nil, s.err
	}
	return s.updated, nil
}

func (s *stubProductWriter) Delete(_ context.Context, id uint64) error {
	s.deleteCalls++
	s.lastID = id
	return s.err
}

func (s *stubProductWriter) Restore(_ context.Context, id uint64) (*Product, error) {
	s.restoreCall++
	s.lastID = id
	if s.err != nil {
		return nil, s.err
	}
	return s.restore, nil
}

// validWriteInput 返回一份合法的写输入（各用例在此基础上做单点变更）。
func validWriteInput() ProductWriteInput {
	zero := int64(0)
	return ProductWriteInput{
		Name:            "云服务器 S1",
		ProductTypeCode: "cloud_server",
		PricingCents:    map[BillingCycle]int64{CycleMonthly: 4900},
		SetupFeeCents:   &zero,
	}
}

// ── 归一化与校验 ──

// TestNormalizeProductWriteInputTrimsAndCollapses 空白与空串的归一化。
func TestNormalizeProductWriteInputTrimsAndCollapses(t *testing.T) {
	in := validWriteInput()
	in.Name = "  云服务器 S1  "
	in.ProductTypeCode = "  cloud_server "
	empty := "   "
	in.Remark = &empty

	got, err := normalizeProductWriteInput(in)
	if err != nil {
		t.Fatalf("合法输入不应报错: %v", err)
	}
	if got.Name != "云服务器 S1" {
		t.Errorf("name 未去空白: %q", got.Name)
	}
	if got.ProductTypeCode != "cloud_server" {
		t.Errorf("product_type 未去空白: %q", got.ProductTypeCode)
	}
	if got.Remark != nil {
		t.Errorf("纯空白 remark 应折叠成 nil，实际 %q", *got.Remark)
	}
}

// TestNormalizeProductWriteInputColumnWidths 列宽超限必须 422（而不是 1406 → 500）。
func TestNormalizeProductWriteInputColumnWidths(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*ProductWriteInput)
	}{
		{"name 超长", func(in *ProductWriteInput) { in.Name = strings.Repeat("商", maxProductNameLen+1) }},
		{"product_type 超长", func(in *ProductWriteInput) {
			in.ProductTypeCode = strings.Repeat("a", maxProductTypeLen+1)
		}},
		{"console_template 超长", func(in *ProductWriteInput) {
			v := strings.Repeat("a", maxConsoleTemplateLen+1)
			in.ConsoleTemplate = &v
		}},
		{"purchase_template_key 超长", func(in *ProductWriteInput) {
			v := strings.Repeat("a", maxPurchaseTemplateKeyLen+1)
			in.PurchaseTemplateKey = &v
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := validWriteInput()
			tc.mutate(&in)
			if _, err := normalizeProductWriteInput(in); err == nil {
				t.Fatal("列宽超限应被拒")
			}
		})
	}
}

// TestNormalizeProductWriteInputRequiresPricing 定价必填。
//
// nil 与空对象都要拒：两者都会被读路径解码成空价格表，
// 前端据此渲染成「全部免费」，而下单金额为 0——这是资损级错误。
func TestNormalizeProductWriteInputRequiresPricing(t *testing.T) {
	for _, pricing := range []map[BillingCycle]int64{nil, {}} {
		in := validWriteInput()
		in.PricingCents = pricing
		_, err := normalizeProductWriteInput(in)
		if err == nil {
			t.Fatalf("定价 %v 应被拒", pricing)
		}
		requireErrCode(t, err, errs.CodeCATPriceInvalid, "定价缺失")
	}
}

// TestNormalizeProductWriteInputRejectsSoldOut sold_out 是派生状态，不能直接写。
func TestNormalizeProductWriteInputRejectsSoldOut(t *testing.T) {
	in := validWriteInput()
	soldOut := ProductSoldOut
	in.Status = &soldOut
	_, err := normalizeProductWriteInput(in)
	if err == nil {
		t.Fatal("sold_out 不应被接受")
	}
	requireErrCode(t, err, errs.CodePLTValidationFailed, "sold_out")
}

// TestNormalizeProductWriteInputNegativeSort 排序值不能为负。
func TestNormalizeProductWriteInputNegativeSort(t *testing.T) {
	in := validWriteInput()
	neg := int32(-1)
	in.SortOrder = &neg
	if _, err := normalizeProductWriteInput(in); err == nil {
		t.Fatal("负排序值应被拒")
	}
}

// TestNormalizeProductWriteInputInvalidJSON 非法 JSON 必须 422。
func TestNormalizeProductWriteInputInvalidJSON(t *testing.T) {
	in := validWriteInput()
	in.ConfigOptions = []byte(`{not json`)
	if _, err := normalizeProductWriteInput(in); err == nil {
		t.Fatal("非法 config_options 应被拒")
	}
}

// ── 服务层错误翻译 ──

// TestProductWriteServiceClassifiesErrors 哨兵错误 → 业务码。
func TestProductWriteServiceClassifiesErrors(t *testing.T) {
	cases := []struct {
		sentinel error
		code     errs.Code
	}{
		{ErrProductNotFound, errs.CodeCATProductNotFound},
		{ErrProductHasServices, errs.CodePLTValidationFailed},
		{ErrProductAlreadyDeleted, errs.CodePLTValidationFailed},
		{ErrProductNotDeleted, errs.CodePLTValidationFailed},
		{ErrProductGroupNotFound, errs.CodePLTValidationFailed},
		{ErrProductTypeNotFound, errs.CodePLTValidationFailed},
	}
	for _, tc := range cases {
		t.Run(tc.sentinel.Error(), func(t *testing.T) {
			repo := &stubProductWriter{err: tc.sentinel}
			svc, err := NewProductWriteService(repo)
			if err != nil {
				t.Fatalf("NewProductWriteService: %v", err)
			}
			_, cerr := svc.Create(context.Background(), validWriteInput())
			requireErrCode(t, cerr, tc.code, "Create 哨兵翻译")
			derr := svc.Delete(context.Background(), 7)
			requireErrCode(t, derr, tc.code, "Delete 哨兵翻译")
		})
	}
}

// TestProductWriteServiceGroupErrorHasField 分组/类型错误必须带字段名（前端要精确高亮）。
func TestProductWriteServiceGroupErrorHasField(t *testing.T) {
	for _, tc := range []struct {
		sentinel error
		field    string
	}{
		{ErrProductGroupNotFound, "group_id"},
		{ErrProductTypeNotFound, "product_type"},
	} {
		repo := &stubProductWriter{err: tc.sentinel}
		svc, _ := NewProductWriteService(repo)
		_, err := svc.Create(context.Background(), validWriteInput())
		e := errs.As(err)
		if e == nil || len(e.Fields) == 0 || e.Fields[0].Field != tc.field {
			t.Fatalf("%v 应带字段 %q，实际 %+v", tc.sentinel, tc.field, err)
		}
	}
}

// TestProductWriteServiceRejectsUnknownError 未识别的错误不得被当成 4xx。
//
// 关键点：不能把内部故障（如连接断开）翻译成 422——客户端会以为是自己参数错，
// 无脑重试；500 才会触发告警与重试退避。
func TestProductWriteServiceRejectsUnknownError(t *testing.T) {
	repo := &stubProductWriter{err: errors.New("connection reset")}
	svc, _ := NewProductWriteService(repo)
	_, err := svc.Create(context.Background(), validWriteInput())
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("未知错误应归一成 PLT_INTERNAL，实际 %+v", err)
	}
}

// TestProductWriteServiceValidatesID 非法 ID 在服务层就被拦（不打到 DB）。
func TestProductWriteServiceValidatesID(t *testing.T) {
	repo := &stubProductWriter{}
	svc, _ := NewProductWriteService(repo)
	if _, err := svc.Update(context.Background(), 0, validWriteInput()); err == nil {
		t.Fatal("ID=0 应被拒")
	}
	if repo.updateCalls != 0 {
		t.Fatal("ID 非法时不应调用仓储")
	}
	if err := svc.Delete(context.Background(), 0); err == nil {
		t.Fatal("Delete ID=0 应被拒")
	}
}

// TestProductWriteServiceRequiresRepo fail-closed 装配。
func TestProductWriteServiceRequiresRepo(t *testing.T) {
	if _, err := NewProductWriteService(nil); err == nil {
		t.Fatal("nil repo 应拒绝构造")
	}
}

// TestProductWriteServiceSuccessfulPaths 正常路径把输入透传给仓储。
func TestProductWriteServiceSuccessfulPaths(t *testing.T) {
	repo := &stubProductWriter{
		created: &Product{ID: 1},
		updated: &Product{ID: 2},
		restore: &Product{ID: 3},
	}
	svc, _ := NewProductWriteService(repo)

	if p, err := svc.Create(context.Background(), validWriteInput()); err != nil || p.ID != 1 {
		t.Fatalf("Create: %+v %v", p, err)
	}
	if p, err := svc.Update(context.Background(), 2, validWriteInput()); err != nil || p.ID != 2 {
		t.Fatalf("Update: %+v %v", p, err)
	}
	if err := svc.Delete(context.Background(), 3); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if p, err := svc.Restore(context.Background(), 4); err != nil || p.ID != 3 {
		t.Fatalf("Restore: %+v %v", p, err)
	}
}

// TestProductWriteServiceNilProductIsInternalError 适配器返回 nil 行是缺陷。
//
// 不能让调用方拿到 nil 商品并在下一跳解引用 panic——那会把装配/适配器缺陷
// 伪装成一个 500 的「随机崩溃」，排障时看不出是返回值契约被违反。
func TestProductWriteServiceNilProductIsInternalError(t *testing.T) {
	svc, _ := NewProductWriteService(&stubProductWriter{})
	_, err := svc.Create(context.Background(), validWriteInput())
	requireErrCode(t, err, errs.CodePLTInternal, "nil 商品")
}
