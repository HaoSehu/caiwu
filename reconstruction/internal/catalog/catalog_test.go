package catalog

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// ── 属性校验 ──

// TestValidateAttributesRequired 必填字段缺失必须报错。
func TestValidateAttributesRequired(t *testing.T) {
	schema := []AttributeSchema{
		{Key: "region", Type: AttributeTypeText, Required: true},
	}
	// 缺失
	if err := ValidateAttributes(schema, nil); err == nil {
		t.Fatal("缺必填字段应报错")
	}
	// 提供
	if err := ValidateAttributes(schema, []AttributeValue{{Key: "region", Value: "cn-hz"}}); err != nil {
		t.Fatalf("提供必填字段应通过: %v", err)
	}
}

// TestValidateAttributesUnknownField 未知字段必须拒绝。
//
// 为什么要拒：未知字段意味着前端与后端对 schema 的理解不一致，
// 静默忽略会让用户以为配置生效了，实际没有。
func TestValidateAttributesUnknownField(t *testing.T) {
	schema := []AttributeSchema{{Key: "region", Type: AttributeTypeText}}
	values := []AttributeValue{
		{Key: "region", Value: "cn-hz"},
		{Key: "typo_field", Value: "x"},
	}
	err := ValidateAttributes(schema, values)
	if err == nil {
		t.Fatal("未知字段应报错")
	}
	if !strings.Contains(err.Error(), "typo_field") {
		t.Errorf("错误应指出哪个字段: %v", err)
	}
}

// TestValidateAttributesSelectOption 选项必须在允许范围内。
func TestValidateAttributesSelectOption(t *testing.T) {
	schema := []AttributeSchema{
		{Key: "os", Type: AttributeTypeSelect, Required: true,
			Options: []string{"ubuntu", "debian"}},
	}
	if err := ValidateAttributes(schema, []AttributeValue{{Key: "os", Value: "ubuntu"}}); err != nil {
		t.Fatalf("合法选项应通过: %v", err)
	}
	if err := ValidateAttributes(schema, []AttributeValue{{Key: "os", Value: "windows"}}); err == nil {
		t.Fatal("非法选项应报错")
	}
}

// TestValidateAttributesNumber 数字字段必须是合法整数。
func TestValidateAttributesNumber(t *testing.T) {
	schema := []AttributeSchema{{Key: "cores", Type: AttributeTypeNumber, Required: true}}

	if err := ValidateAttributes(schema, []AttributeValue{{Key: "cores", Value: "4"}}); err != nil {
		t.Fatalf("合法数字应通过: %v", err)
	}
	for _, bad := range []string{"abc", "4.5", "", "-1"} {
		if err := ValidateAttributes(schema, []AttributeValue{{Key: "cores", Value: bad}}); err == nil {
			t.Errorf("数字 %q 应被拒", bad)
		}
	}
}

// TestValidateAttributesBool 布尔字段只接受明确取值。
func TestValidateAttributesBool(t *testing.T) {
	schema := []AttributeSchema{{Key: "ipv6", Type: AttributeTypeBool}}
	for _, ok := range []string{"true", "false"} {
		if err := ValidateAttributes(schema, []AttributeValue{{Key: "ipv6", Value: ok}}); err != nil {
			t.Errorf("%q 应通过: %v", ok, err)
		}
	}
	for _, bad := range []string{"yes", "1", ""} {
		if err := ValidateAttributes(schema, []AttributeValue{{Key: "ipv6", Value: bad}}); err == nil {
			t.Errorf("%q 应被拒", bad)
		}
	}
}

// TestAttributeSchemaSetRejectsDuplicateKey 重复字段名必须拒绝。
func TestAttributeSchemaSetRejectsDuplicateKey(t *testing.T) {
	_, err := NewAttributeSchemaSet([]AttributeSchema{
		{Key: "region", Type: AttributeTypeText},
		{Key: "region", Type: AttributeTypeNumber},
	})
	if err == nil {
		t.Fatal("重复字段名应报错")
	}
}

// TestAttributeSchemaSetRejectsBadKey 非法字段名必须拒绝。
func TestAttributeSchemaSetRejectsBadKey(t *testing.T) {
	for _, bad := range []string{"", "a b", "字段", "a-b"} {
		if _, err := NewAttributeSchemaSet([]AttributeSchema{
			{Key: bad, Type: AttributeTypeText},
		}); err == nil {
			t.Errorf("字段名 %q 应被拒", bad)
		}
	}
}

// ── 定价 ──

func priceInput(base int64, cycle BillingCycle, qty int64) PriceInput {
	return PriceInput{ProductBaseCents: base, Cycle: cycle, Quantity: qty}
}

// TestCalculatePriceBasic 基础价格 = 单价 × 数量。
func TestCalculatePriceBasic(t *testing.T) {
	r, err := CalculatePrice(priceInput(10000, CycleMonthly, 3), nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.OriginalCents != 30000 {
		t.Errorf("原价 = %d，期望 30000", r.OriginalCents)
	}
	if r.TotalCents != 30000 {
		t.Errorf("总价 = %d，期望 30000", r.TotalCents)
	}
	if r.DiscountCents != 0 {
		t.Errorf("无折扣时减免应为 0，实际 %d", r.DiscountCents)
	}
}

// TestCalculatePriceIdentity 恒等式必须成立：
// Total = Original - Discount + Addon
func TestCalculatePriceIdentity(t *testing.T) {
	rules := []PriceRule{
		{Cycle: CycleAnnually, DiscountBp: 9000}, // 九折
	}
	in := priceInput(10000, CycleAnnually, 2)
	in.Attributes = []SelectedAttribute{{Name: "extra_ip", PriceCents: 500, PerUnit: false}}

	r, err := CalculatePrice(in, rules)
	if err != nil {
		t.Fatal(err)
	}
	want := r.OriginalCents - r.DiscountCents + r.AddonCents
	if r.TotalCents != want {
		t.Fatalf("恒等式不成立：total=%d，original(%d) - discount(%d) + addon(%d) = %d",
			r.TotalCents, r.OriginalCents, r.DiscountCents, r.AddonCents, want)
	}
}

// TestCalculatePricePercentageDiscount 百分比折扣用**基点整数运算**。
func TestCalculatePricePercentageDiscount(t *testing.T) {
	rules := []PriceRule{{Cycle: CycleAnnually, DiscountBp: 9000}} // 九折 → 减 10%
	r, err := CalculatePrice(priceInput(10000, CycleAnnually, 1), rules)
	if err != nil {
		t.Fatal(err)
	}
	if r.DiscountCents != 1000 {
		t.Errorf("减免 = %d，期望 1000（10000 的 10%%）", r.DiscountCents)
	}
	if r.TotalCents != 9000 {
		t.Errorf("总价 = %d，期望 9000", r.TotalCents)
	}
}

// TestCalculatePriceBaseOverride 规则覆盖基础价。
func TestCalculatePriceBaseOverride(t *testing.T) {
	rules := []PriceRule{
		{Cycle: CycleMonthly, BasePriceCents: 8000, HasBasePrice: true},
	}
	r, err := CalculatePrice(priceInput(10000, CycleMonthly, 1), rules)
	if err != nil {
		t.Fatal(err)
	}
	if r.UnitPriceCents != 8000 {
		t.Errorf("单价 = %d，期望被覆盖为 8000", r.UnitPriceCents)
	}
}

// TestCalculatePriceFreeTierIsNotUnset **0 分是合法的免费档位**，不是「未配置」。
//
// 这是 `HasBasePrice` 布尔存在的理由——若用「0 表示未设置」，
// 免费商品会被误判为「沿用商品价」。
func TestCalculatePriceFreeTierIsNotUnset(t *testing.T) {
	rules := []PriceRule{
		{Cycle: CycleMonthly, BasePriceCents: 0, HasBasePrice: true}, // 明确免费
	}
	r, err := CalculatePrice(priceInput(10000, CycleMonthly, 1), rules)
	if err != nil {
		t.Fatal(err)
	}
	if r.UnitPriceCents != 0 {
		t.Fatalf("免费档位应覆盖为 0，实际 %d（说明把 0 当成「未设置」了）", r.UnitPriceCents)
	}
	if r.TotalCents != 0 {
		t.Errorf("总价 = %d，期望 0", r.TotalCents)
	}
}

// TestCalculatePriceRejectsBadCycle 非法周期必须报错。
func TestCalculatePriceRejectsBadCycle(t *testing.T) {
	if _, err := CalculatePrice(priceInput(1000, BillingCycle("weekly"), 1), nil); err == nil {
		t.Fatal("非法周期应报错")
	}
}

// TestCalculatePriceRejectsBadQuantity 数量必须 >= 1。
func TestCalculatePriceRejectsBadQuantity(t *testing.T) {
	for _, q := range []int64{0, -1} {
		if _, err := CalculatePrice(priceInput(1000, CycleMonthly, q), nil); err == nil {
			t.Errorf("数量 %d 应报错", q)
		}
	}
}

// TestCalculatePriceRejectsNegativeBase 负基础价必须报错。
func TestCalculatePriceRejectsNegativeBase(t *testing.T) {
	if _, err := CalculatePrice(priceInput(-100, CycleMonthly, 1), nil); err == nil {
		t.Fatal("负基础价应报错")
	}
}

// TestCalculatePriceOverflowGuarded 大额乘法不得静默溢出。
func TestCalculatePriceOverflowGuarded(t *testing.T) {
	// 单价接近 2^53，数量 2 → 必然溢出
	in := priceInput(int64(1)<<53, CycleMonthly, 2)
	if _, err := CalculatePrice(in, nil); err == nil {
		t.Fatal("溢出应被拒绝，而不是回绕成负数")
	}
}

// TestCalculatePriceDiscountNeverExceedsOriginal 减免不得超过原价。
func TestCalculatePriceDiscountNeverExceedsOriginal(t *testing.T) {
	rules := []PriceRule{{Cycle: CycleMonthly, DiscountBp: 1}} // 近乎全免
	r, err := CalculatePrice(priceInput(1000, CycleMonthly, 1), rules)
	if err != nil {
		t.Fatal(err)
	}
	if r.DiscountCents > r.OriginalCents {
		t.Fatalf("减免 %d 超过原价 %d", r.DiscountCents, r.OriginalCents)
	}
	if r.TotalCents < 0 {
		t.Fatalf("总价为负: %d", r.TotalCents)
	}
}

// ── 商品服务 ──

type memProducts struct {
	items map[uint64]*Product
}

func (m *memProducts) Get(_ context.Context, id uint64) (*Product, error) {
	p, ok := m.items[id]
	if !ok {
		return nil, ErrProductNotFound
	}
	c := *p
	return &c, nil
}

func (m *memProducts) ListOnSale(_ context.Context, limit, offset int32) ([]Product, error) {
	var all []Product
	for id := uint64(1); id <= 100; id++ {
		if p, ok := m.items[id]; ok && p.Status == ProductOnSale {
			all = append(all, *p)
		}
	}
	start := int(offset)
	if start >= len(all) {
		return []Product{}, nil
	}
	end := start + int(limit)
	if end > len(all) {
		end = len(all)
	}
	return all[start:end], nil
}

func (m *memProducts) ListByType(_ context.Context, _ uint64, limit, offset int32) ([]Product, error) {
	var all []Product
	for id := uint64(1); id <= 100; id++ {
		if p, ok := m.items[id]; ok {
			all = append(all, *p)
		}
	}
	start := int(offset)
	if start >= len(all) {
		return []Product{}, nil
	}
	end := start + int(limit)
	if end > len(all) {
		end = len(all)
	}
	return all[start:end], nil
}

func (m *memProducts) CountOnSale(context.Context) (int64, error) {
	var n int64
	for _, p := range m.items {
		if p.Status == ProductOnSale {
			n++
		}
	}
	return n, nil
}

func testProduct(id uint64, status ProductStatus) *Product {
	return &Product{ID: id, Name: "云主机", Status: status}
}

// TestProductServiceGetRejectsZeroID ID 为 0 必须拒绝。
func TestProductServiceGetRejectsZeroID(t *testing.T) {
	s, err := NewProductService(&memProducts{items: map[uint64]*Product{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, gerr := s.Get(context.Background(), 0); gerr == nil {
		t.Fatal("ID 为 0 应报错")
	}
}

// TestProductServiceGetNotFound 不存在返回哨兵。
func TestProductServiceGetNotFound(t *testing.T) {
	s, err := NewProductService(&memProducts{items: map[uint64]*Product{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, gerr := s.Get(context.Background(), 999); !errors.Is(gerr, ErrProductNotFound) {
		t.Fatalf("应为 ErrProductNotFound，实际 %v", gerr)
	}
}

// TestProductServiceListPaging 分页归一化。
func TestProductServiceListPaging(t *testing.T) {
	items := map[uint64]*Product{}
	for i := uint64(1); i <= 5; i++ {
		items[i] = testProduct(i, ProductOnSale)
	}
	s, err := NewProductService(&memProducts{items: items})
	if err != nil {
		t.Fatal(err)
	}

	page, perr := s.ListOnSale(context.Background(), 1, 2)
	if perr != nil {
		t.Fatal(perr)
	}
	if len(page.Items) != 2 {
		t.Fatalf("应有 2 条，实际 %d", len(page.Items))
	}
	if page.Total != 5 {
		t.Errorf("总数 = %d，期望 5", page.Total)
	}
}

// TestNewProductServiceRejectsNil nil 仓储必须报错。
func TestNewProductServiceRejectsNil(t *testing.T) {
	if _, err := NewProductService(nil); err == nil {
		t.Fatal("nil 仓储应报错")
	}
}

// ── 枚举 ──

// TestProductStatusValid 商品状态枚举。
func TestProductStatusValid(t *testing.T) {
	for _, s := range []ProductStatus{ProductOnSale, ProductOffSale, ProductSoldOut} {
		if !s.Valid() {
			t.Errorf("%q 应合法", s)
		}
	}
	for _, s := range []ProductStatus{"", "unknown", "ON_SALE"} {
		if s.Valid() {
			t.Errorf("%q 不应合法", s)
		}
	}
}

// TestBillingCycleValid 计费周期枚举。
func TestBillingCycleValid(t *testing.T) {
	valid := []BillingCycle{CycleMonthly, CycleQuarterly, CycleSemiannually,
		CycleAnnually, CycleBiennially, CycleTriennially, CycleOnetime}
	for _, c := range valid {
		if !c.Valid() {
			t.Errorf("%q 应合法", c)
		}
	}
	for _, c := range []BillingCycle{"", "weekly", "MONTHLY"} {
		if c.Valid() {
			t.Errorf("%q 不应合法", c)
		}
	}
}

// TestAttributeTypeValid 属性类型枚举。
func TestAttributeTypeValid(t *testing.T) {
	for _, at := range []AttributeType{AttributeTypeText, AttributeTypeNumber, AttributeTypeSelect, AttributeTypeBool} {
		if !at.Valid() {
			t.Errorf("%q 应合法", at)
		}
	}
	for _, at := range []AttributeType{"", "date", "TEXT"} {
		if at.Valid() {
			t.Errorf("%q 不应合法", at)
		}
	}
}
