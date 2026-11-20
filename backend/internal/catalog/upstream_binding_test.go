package catalog

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
)

// errProbeTimeout 是测试用的上游读取超时哨兵，用于断言错误链被完整保留。
var errProbeTimeout = errors.New("read timeout")

// ── 测试替身 ──

// fakeBindingRepo 同时实现 BindingRepository 与 ProvisionModeReader，
// 用于覆盖「零启用绑定需要判定开通方式」的路径。
type fakeBindingRepo struct {
	byProduct  map[uint64][]UpstreamBinding
	mode       map[uint64]ProvisionType
	listErr    error
	enabledErr error
	modeErr    error
}

func (f *fakeBindingRepo) ListByProduct(_ context.Context, productID uint64) ([]UpstreamBinding, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.byProduct[productID], nil
}

func (f *fakeBindingRepo) GetEnabled(_ context.Context, productID uint64) ([]UpstreamBinding, error) {
	if f.enabledErr != nil {
		return nil, f.enabledErr
	}
	return f.byProduct[productID], nil
}

func (f *fakeBindingRepo) ProductProvisionType(_ context.Context, productID uint64) (ProvisionType, error) {
	if f.modeErr != nil {
		return "", f.modeErr
	}
	return f.mode[productID], nil
}

// bindingOnlyRepo 只实现 BindingRepository，**不实现** ProvisionModeReader，
// 用来验证「依赖缺失必须 500、不得猜默认处置」。
type bindingOnlyRepo struct {
	items []UpstreamBinding
}

func (r *bindingOnlyRepo) ListByProduct(context.Context, uint64) ([]UpstreamBinding, error) {
	return r.items, nil
}

func (r *bindingOnlyRepo) GetEnabled(context.Context, uint64) ([]UpstreamBinding, error) {
	return r.items, nil
}

// okBinding 构造一条字段完整的启用绑定。
func okBinding(id, productID uint64, status uint8) UpstreamBinding {
	return UpstreamBinding{
		ID:                id,
		ProductID:         productID,
		SupplierID:        7,
		PluginID:          11,
		ProviderKey:       "mcloud",
		UpstreamProductID: "up-" + strconv.FormatUint(id, 10),
		AutoSetup:         true,
		Status:            status,
	}
}

func newBindingService(t *testing.T, repo BindingRepository) *BindingService {
	t.Helper()
	s, err := NewBindingService(repo)
	if err != nil {
		t.Fatalf("构造 BindingService 失败: %v", err)
	}
	return s
}

// ── 构造器 ──

// TestNewBindingServiceRejectsNil nil 仓储必须在装配阶段就拒绝。
func TestNewBindingServiceRejectsNil(t *testing.T) {
	if _, err := NewBindingService(nil); err == nil {
		t.Fatal("nil 仓储应报错（fail-closed）")
	}
}

// TestNewBindingServiceWithModeReaderRejectsNil 显式注入路径同样 fail-closed。
func TestNewBindingServiceWithModeReaderRejectsNil(t *testing.T) {
	if _, err := NewBindingServiceWithModeReader(nil, &fakeBindingRepo{}); err == nil {
		t.Fatal("nil 仓储应报错")
	}
	if _, err := NewBindingServiceWithModeReader(&bindingOnlyRepo{}, nil); err == nil {
		t.Fatal("nil 开通方式读取器应报错：缺它就无法区分人工开通与漏配")
	}
	if _, err := NewBindingServiceWithModeReader(&bindingOnlyRepo{}, &fakeBindingRepo{}); err != nil {
		t.Fatalf("两个依赖齐全时应构造成功: %v", err)
	}
}

// ── 绑定自身校验 ──

// TestUpstreamBindingEnabled 只有 status=1 才算启用；未知值一律按未启用。
func TestUpstreamBindingEnabled(t *testing.T) {
	cases := []struct {
		status uint8
		want   bool
		why    string
	}{
		{BindingStatusEnabled, true, "库值 1 是唯一启用语义"},
		{BindingStatusDisabled, false, "0 是停用"},
		{2, false, "未知状态按未启用处理，不能拿去开通真实订单"},
		{255, false, "未知状态按未启用处理"},
	}
	for _, tc := range cases {
		b := UpstreamBinding{Status: tc.status}
		if got := b.Enabled(); got != tc.want {
			t.Errorf("status=%d Enabled()=%v，期望 %v：%s", tc.status, got, tc.want, tc.why)
		}
	}
}

// TestUpstreamBindingValidate 分别打掉每个必填字段，都必须被拒。
//
// 绑定配置不合法会在此后每次开通时才暴露，错误归因到「开通失败」，
// 因此在写入口就要拦住。
func TestUpstreamBindingValidate(t *testing.T) {
	b := okBinding(1, 10, BindingStatusEnabled)
	if err := b.Validate(); err != nil {
		t.Fatalf("完整绑定应通过: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*UpstreamBinding)
	}{
		{"product_id 为 0", func(b *UpstreamBinding) { b.ProductID = 0 }},
		{"supplier 为 0", func(b *UpstreamBinding) { b.SupplierID = 0 }},
		{"plugin 为 0", func(b *UpstreamBinding) { b.PluginID = 0 }},
		{"上游商品为空", func(b *UpstreamBinding) { b.UpstreamProductID = "" }},
		{"上游商品只有空白", func(b *UpstreamBinding) { b.UpstreamProductID = "   " }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := okBinding(1, 10, BindingStatusEnabled)
			tc.mutate(&b)
			requireBizError(t, b.Validate(), 422, "配置不合法应报 422 而不是放行")
		})
	}
}

// ── 列表 ──

// TestBindingServiceListRejectsZeroProductID ID 为 0 必须拒绝，避免退化成全表扫描。
func TestBindingServiceListRejectsZeroProductID(t *testing.T) {
	s := newBindingService(t, &fakeBindingRepo{})
	if _, err := s.ListByProduct(context.Background(), 0); err == nil {
		t.Fatal("商品 ID 为 0 应报错")
	}
}

// TestBindingServiceListNilBecomesEmpty 仓储返回 nil 时必须归一为空切片。
func TestBindingServiceListNilBecomesEmpty(t *testing.T) {
	s := newBindingService(t, &fakeBindingRepo{})
	items, err := s.ListByProduct(context.Background(), 10)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if items == nil {
		t.Fatal("Items 必须是非 nil 空切片：JSON 里 null 会让前端 .map/.length 崩")
	}
	if len(items) != 0 {
		t.Fatalf("期望空列表，实际 %d 条", len(items))
	}
}

// TestBindingServiceListKeepsDisabled 停用绑定也要返回（审计与运营需要看到）。
func TestBindingServiceListKeepsDisabled(t *testing.T) {
	s := newBindingService(t, &fakeBindingRepo{byProduct: map[uint64][]UpstreamBinding{
		10: {okBinding(1, 10, BindingStatusEnabled), okBinding(2, 10, BindingStatusDisabled)},
	}})
	items, err := s.ListByProduct(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("应保留停用绑定，期望 2 条，实际 %d", len(items))
	}
}

// TestBindingServiceListWrapsError 仓储错误必须带上下文包装，便于定位。
func TestBindingServiceListWrapsError(t *testing.T) {
	s := newBindingService(t, &fakeBindingRepo{listErr: errors.New("db down")})
	_, err := s.ListByProduct(context.Background(), 10)
	if err == nil {
		t.Fatal("仓储错误应向上传递")
	}
	if !strings.Contains(err.Error(), "商品 10") {
		t.Errorf("错误应包含商品 ID 以便定位: %v", err)
	}
}

// ── 开通解析 ──

// TestResolveUniqueEnabled 恰好一个启用绑定 → 原样返回。
func TestResolveUniqueEnabled(t *testing.T) {
	s := newBindingService(t, &fakeBindingRepo{
		byProduct: map[uint64][]UpstreamBinding{10: {okBinding(3, 10, BindingStatusEnabled)}},
	})
	b, err := s.ResolveForProvision(context.Background(), 10)
	if err != nil {
		t.Fatalf("唯一启用绑定应解析成功: %v", err)
	}
	if b.ID != 3 || b.PluginID != 11 || b.UpstreamProductID != "up-3" {
		t.Fatalf("解析结果不符: %+v", b)
	}
}

// TestResolveFiltersDisabled 适配器漏过滤停用行时，服务层仍只认启用绑定。
func TestResolveFiltersDisabled(t *testing.T) {
	s := newBindingService(t, &fakeBindingRepo{
		byProduct: map[uint64][]UpstreamBinding{
			10: {okBinding(1, 10, BindingStatusDisabled), okBinding(2, 10, BindingStatusEnabled)},
		},
		mode: map[uint64]ProvisionType{10: ProvisionAuto},
	})
	b, err := s.ResolveForProvision(context.Background(), 10)
	if err != nil {
		t.Fatalf("应忽略停用行: %v", err)
	}
	if b.ID != 2 {
		t.Fatalf("应解析到启用绑定 2，实际 %d", b.ID)
	}
}

// TestResolveMultipleEnabledRejects 多个启用绑定必须报错，不能随便挑。
//
// 这是本文件最关键的不变量：挑错意味着订单被开到另一个上游商品。
func TestResolveMultipleEnabledRejects(t *testing.T) {
	s := newBindingService(t, &fakeBindingRepo{
		byProduct: map[uint64][]UpstreamBinding{
			10: {okBinding(1, 10, BindingStatusEnabled), okBinding(2, 10, BindingStatusEnabled)},
		},
	})
	_, err := s.ResolveForProvision(context.Background(), 10)
	requireBizError(t, err, 409, "多个启用绑定必须 409 拒绝开通")
	if !errors.Is(err, ErrUpstreamBindingAmbiguous) {
		t.Fatalf("应为 ErrUpstreamBindingAmbiguous，实际 %v", err)
	}
	// 错误里要列出候选 ID，运维才知道该停用哪一条。
	for _, id := range []string{"1", "2"} {
		if !strings.Contains(err.Error(), id) {
			t.Errorf("错误应列出候选绑定 ID %s: %v", id, err)
		}
	}
}

// TestResolveZeroEnabledManual 零启用 + manual → 明确「需人工开通」。
func TestResolveZeroEnabledManual(t *testing.T) {
	s := newBindingService(t, &fakeBindingRepo{
		mode: map[uint64]ProvisionType{10: ProvisionManual},
	})
	_, err := s.ResolveForProvision(context.Background(), 10)
	requireBizError(t, err, 409, "人工开通商品无上游绑定是预期状态")
	if !errors.Is(err, ErrManualProvisionRequired) {
		t.Fatalf("应为 ErrManualProvisionRequired，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "人工开通") {
		t.Errorf("提示必须明确指向人工开通: %v", err)
	}
}

// TestResolveZeroEnabledAutoOrPlugin 零启用 + auto/plugin → 「未配置上游」。
func TestResolveZeroEnabledAutoOrPlugin(t *testing.T) {
	for _, mode := range []ProvisionType{ProvisionAuto, ProvisionPlugin} {
		t.Run(string(mode), func(t *testing.T) {
			s := newBindingService(t, &fakeBindingRepo{
				mode: map[uint64]ProvisionType{10: mode},
			})
			_, err := s.ResolveForProvision(context.Background(), 10)
			requireBizError(t, err, 409, "自动开通商品缺绑定是运营漏配")
			if !errors.Is(err, ErrUpstreamBindingMissing) {
				t.Fatalf("应为 ErrUpstreamBindingMissing，实际 %v", err)
			}
			if errors.Is(err, ErrManualProvisionRequired) {
				t.Fatal("自动开通商品不得被误判为人工开通")
			}
		})
	}
}

// TestResolveZeroEnabledAllDisabled 全部是停用行时等同「零启用」。
func TestResolveZeroEnabledAllDisabled(t *testing.T) {
	s := newBindingService(t, &fakeBindingRepo{
		byProduct: map[uint64][]UpstreamBinding{10: {okBinding(1, 10, BindingStatusDisabled)}},
		mode:      map[uint64]ProvisionType{10: ProvisionPlugin},
	})
	_, err := s.ResolveForProvision(context.Background(), 10)
	if !errors.Is(err, ErrUpstreamBindingMissing) {
		t.Fatalf("停用绑定不应参与解析，实际 %v", err)
	}
}

// TestResolveModeReaderMissing 适配器未实现 ProvisionModeReader 时必须 500。
//
// 不能猜：把人工开通商品报成「未配置上游」会让运营去补一条不该存在的绑定。
func TestResolveModeReaderMissing(t *testing.T) {
	s := newBindingService(t, &bindingOnlyRepo{})
	_, err := s.ResolveForProvision(context.Background(), 10)
	requireBizError(t, err, 500, "依赖缺失是装配错误，不是业务状态")
}

// TestResolveInvalidMode 商品数据里的开通方式非法时不能猜默认值。
func TestResolveInvalidMode(t *testing.T) {
	s := newBindingService(t, &fakeBindingRepo{
		mode: map[uint64]ProvisionType{10: ProvisionType("bogus")},
	})
	_, err := s.ResolveForProvision(context.Background(), 10)
	requireBizError(t, err, 500, "非法枚举说明商品数据异常，需要人工核查")
}

// TestResolveRejectsZeroProductID 解析入口对 ID 为 0 必须拒绝。
func TestResolveRejectsZeroProductID(t *testing.T) {
	s := newBindingService(t, &fakeBindingRepo{})
	if _, err := s.ResolveForProvision(context.Background(), 0); err == nil {
		t.Fatal("商品 ID 为 0 应报错")
	}
}

// TestResolveEnabledErrorWrapped 仓储读取失败必须向上传递且带上下文。
func TestResolveEnabledErrorWrapped(t *testing.T) {
	s := newBindingService(t, &fakeBindingRepo{enabledErr: errors.New("timeout")})
	_, err := s.ResolveForProvision(context.Background(), 10)
	if err == nil {
		t.Fatal("仓储错误应向上传递")
	}
	if !strings.Contains(err.Error(), "商品 10") {
		t.Errorf("错误应包含商品 ID: %v", err)
	}
}

// TestResolveModeReaderErrorWrapped 读取开通方式失败不能被吞掉。
func TestResolveModeReaderErrorWrapped(t *testing.T) {
	s := newBindingService(t, &fakeBindingRepo{modeErr: errProbeTimeout})
	_, err := s.ResolveForProvision(context.Background(), 10)
	if err == nil {
		t.Fatal("开通方式读取失败应向上传递")
	}
	// 包装后仍应能用 errors.Is 追溯到原始原因（供日志/上层分支）。
	if !errors.Is(err, errProbeTimeout) {
		t.Fatalf("详情错误链未保留原始原因: %v", err)
	}
}

// TestResolveProductIDMismatch 绑定行属于别的商品时拒绝开通。
//
// 适配器漏写 WHERE 时可能返回别的商品的绑定，直接拿来下单就是串单。
func TestResolveProductIDMismatch(t *testing.T) {
	s := newBindingService(t, &fakeBindingRepo{
		byProduct: map[uint64][]UpstreamBinding{10: {okBinding(1, 99, BindingStatusEnabled)}},
	})
	_, err := s.ResolveForProvision(context.Background(), 10)
	requireBizError(t, err, 409, "绑定串商品时必须拒绝，不能拿别的商品绑定开通")
}

// TestResolveIncompleteEnabledBinding 唯一的启用绑定字段不全时拒绝开通。
func TestResolveIncompleteEnabledBinding(t *testing.T) {
	broken := okBinding(1, 10, BindingStatusEnabled)
	broken.UpstreamProductID = ""
	s := newBindingService(t, &fakeBindingRepo{
		byProduct: map[uint64][]UpstreamBinding{10: {broken}},
	})
	_, err := s.ResolveForProvision(context.Background(), 10)
	requireBizError(t, err, 409, "绑定数据不完整不能拿去下单")
	if !strings.Contains(err.Error(), "upstream_product_id") {
		t.Errorf("错误应指出缺失字段: %v", err)
	}
}
