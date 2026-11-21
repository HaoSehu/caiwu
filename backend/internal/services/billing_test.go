package services

// 流量包与升降配的领域层测试：
//
//   - 上游配置项解析（`upgradeconfig` 的 options）；
//   - 档位对齐（目录 × 上游配置项 × 当前额度）；
//   - 金额换算（元 → 分的精确/四舍五入两条路径）；
//   - 统一计价顺序（会员折扣 → 券，券以折后价为基数）；
//   - 两类下单的状态门槛与快照形状。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/plugincall"
)

// ── 金额换算 ───────────────────────────────────────────────────────────

// TestDecimalToCents 元 → 分的精确换算与第 3 位四舍五入。
func TestDecimalToCents(t *testing.T) {
	cases := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{"12", 1200, false},
		{"12.3", 1230, false},
		{"12.34", 1234, false},
		{"12.345", 1235, false}, // 第 3 位 5 进位
		{"12.344", 1234, false},
		{"12.3400", 1234, false},
		{"0.01", 1, false},
		{"0", 0, false},
		{"", 0, true},
		{"abc", 0, true},
		{"1.2.3", 0, true},
		{"-5.50", -550, false},
	}
	for _, c := range cases {
		got, err := decimalToCents(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("%q：应报错，实际 %d", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q：意外错误 %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("%q：期望 %d，实际 %d", c.in, c.want, got)
		}
	}
}

// TestUpstreamAmountCents 报价金额候选键与币种校验。
func TestUpstreamAmountCents(t *testing.T) {
	// amount_total 优先。
	cents, err := upstreamAmountCents(map[string]json.RawMessage{
		"amount_total": json.RawMessage(`"99.50"`),
		"total":        json.RawMessage(`1.00`),
	})
	if err != nil || cents != 9950 {
		t.Fatalf("amount_total 优先：(%d, %v)", cents, err)
	}
	// 没有 amount_total 时用 total；数字类型也要认。
	cents, err = upstreamAmountCents(map[string]json.RawMessage{
		"total": json.RawMessage(`12.34`),
	})
	if err != nil || cents != 1234 {
		t.Fatalf("total 兜底：(%d, %v)", cents, err)
	}
	// 非 CNY 字符串币种必须拒绝。
	if _, err := upstreamAmountCents(map[string]json.RawMessage{
		"total":    json.RawMessage(`10.00`),
		"currency": json.RawMessage(`"USD"`),
	}); err == nil {
		t.Fatal("非 CNY 币种应拒绝")
	}
	// currency 是数组（zjmf 的可选币种表）时忽略，不参与判定。
	cents, err = upstreamAmountCents(map[string]json.RawMessage{
		"total":    json.RawMessage(`"10.00"`),
		"currency": json.RawMessage(`[{"code":"CNY"}]`),
	})
	if err != nil || cents != 1000 {
		t.Fatalf("数组币种应忽略：(%d, %v)", cents, err)
	}
	// 没有金额键 → 不合约定。
	if _, err := upstreamAmountCents(map[string]json.RawMessage{}); err == nil {
		t.Fatal("缺金额应报错")
	}
	// 金额为 0 → 上游拒绝（调用方可纠正）。
	if _, err := upstreamAmountCents(map[string]json.RawMessage{
		"total": json.RawMessage(`"0.00"`),
	}); !errors.Is(err, plugincall.ErrUpstreamRejected) {
		t.Fatalf("0 元报价应为 ErrUpstreamRejected，实际 %v", err)
	}
}

// ── 上游配置项 ─────────────────────────────────────────────────────────

const sampleUpgradeConfig = `{
  "status": 200,
  "data": {
    "host": {"bwusage": "12.5", "bwlimit": "100"},
    "options": [
      {"id": 31, "field": "flow_limit", "name": "流量|Flow", "option_type": 9,
       "qty_minimum": 10, "qty_maximum": 2000, "current_qty": 100},
      {"id": 32, "field": "bw", "name": "带宽", "option_type": 1,
       "sub": [
         {"id": 301, "version": "10M"},
         {"id": 302, "version": "100M"}
       ]},
      {"id": 33, "field": "traffic_bill", "name": "流量计费方式", "option_type": 1,
       "sub": [{"id": 401, "version": "100G"}]}
    ]
  }
}`

// TestParseUpgradeConfigOptionsAndPayload 解析三层结构并挑出流量配置项。
func TestParseUpgradeConfigOptionsAndPayload(t *testing.T) {
	resp := &plugincall.Response{StatusCode: 200, Body: []byte(sampleUpgradeConfig)}
	payload, _, err := upstreamPayload(resp)
	if err != nil {
		t.Fatalf("解包失败: %v", err)
	}
	options := parseUpgradeConfigOptions(payload["options"])
	if len(options) != 3 {
		t.Fatalf("应解析出 3 个配置项，实际 %d", len(options))
	}
	if options[0].ID != 31 || options[0].QtyMin != 10 || options[0].QtyMax != 2000 {
		t.Errorf("范围型配置项字段错误: %+v", options[0])
	}
	if len(options[1].Sub) != 2 || options[1].Sub[0].ID != 301 {
		t.Errorf("子项解析错误: %+v", options[1].Sub)
	}

	cfg := DefaultTrafficPackageConfig()
	opt := findTrafficOption(options, cfg)
	if opt == nil || opt.ID != 31 {
		t.Fatalf("应按 field=flow_limit 命中 id=31，实际 %+v", opt)
	}
}

// TestFindTrafficOptionExcludesBillFields 关键字兜底时必须排除「流量计费方式」。
func TestFindTrafficOptionExcludesBillFields(t *testing.T) {
	cfg := DefaultTrafficPackageConfig()
	cfg.OptionField = "no_such_field"
	options := []upstreamConfigOption{
		{ID: 33, Field: "traffic_bill", Name: "流量计费方式"},
		{ID: 34, Field: "flow", Name: "流量额度"},
	}
	opt := findTrafficOption(options, cfg)
	if opt == nil || opt.ID != 34 {
		t.Fatalf("应跳过 traffic_bill 命中 id=34，实际 %+v", opt)
	}
}

// TestFindTrafficOptionRespectsModeSwitches 关掉数量模式后范围型配置项不参与匹配。
func TestFindTrafficOptionRespectsModeSwitches(t *testing.T) {
	cfg := DefaultTrafficPackageConfig()
	cfg.AllowQuantityMode = false
	options := []upstreamConfigOption{
		{ID: 31, Field: "flow_limit", OptionType: 9},
	}
	if opt := findTrafficOption(options, cfg); opt != nil {
		t.Fatalf("数量模式关闭时范围型配置项不应命中，实际 %+v", opt)
	}
}

// TestBuildConfigOption 范围型按数量、选择型按子项容量。
func TestBuildConfigOption(t *testing.T) {
	rangeOpt := &upstreamConfigOption{ID: 31, OptionType: 9, QtyMin: 10, QtyMax: 2000}
	got, ok := buildConfigOption(rangeOpt, 500)
	if !ok || got["31"] != 500 {
		t.Fatalf("范围型应提交数量: %v %v", got, ok)
	}
	if _, ok := buildConfigOption(rangeOpt, 5); ok {
		t.Fatal("低于下限应不可售")
	}
	if _, ok := buildConfigOption(rangeOpt, 5000); ok {
		t.Fatal("高于上限应不可售")
	}

	choiceOpt := &upstreamConfigOption{ID: 32, OptionType: 1, Sub: []upstreamConfigSub{
		{ID: 301, Name: "100G"}, {ID: 302, Name: "1T"},
	}}
	got, ok = buildConfigOption(choiceOpt, 1024)
	if !ok || got["32"] != 302 {
		t.Fatalf("选择型应按容量匹配子项: %v %v", got, ok)
	}
	if _, ok := buildConfigOption(choiceOpt, 200); ok {
		t.Fatal("没有匹配子项时不可售")
	}
}

// TestTrafficRawValue 容量文本解析（含 T→1024 折算）。
func TestTrafficRawValue(t *testing.T) {
	cases := map[string]int64{
		"100": 100, "100G": 100, "1T": 1024, "1.5T": 1536, "不限": 0, "": 0,
	}
	for in, want := range cases {
		if got := trafficRawValue(in); got != want {
			t.Errorf("%q：期望 %d，实际 %d", in, want, got)
		}
	}
}

// ── 档位对齐 ───────────────────────────────────────────────────────────

// TestBuildTiers 过滤规则：未启用/0 价/低于当前额度/上游无档位/重复容量。
func TestBuildTiers(t *testing.T) {
	opt := &upstreamConfigOption{ID: 31, OptionType: 9, QtyMin: 10, QtyMax: 2000}
	enabled := true
	disabled := false
	entries := []TrafficPackageCatalogEntry{
		{TargetGB: 100, PriceCents: 1000, Enabled: enabled, SortOrder: 2},
		{TargetGB: 500, PriceCents: 5000, Enabled: enabled, SortOrder: 1},
		{TargetGB: 50, PriceCents: 500, Enabled: enabled},    // 等于/低于当前额度 50 → 跳过
		{TargetGB: 800, PriceCents: 0, Enabled: enabled},     // 0 价 → 跳过
		{TargetGB: 900, PriceCents: 9000, Enabled: disabled}, // 未启用 → 跳过
		{TargetGB: 500, PriceCents: 4000, Enabled: enabled},  // 重复容量 → 跳过
		{TargetGB: 9999, PriceCents: 100, Enabled: enabled},  // 超上游上限 → 跳过
	}
	tiers := buildTiers(entries, opt, 50)
	if len(tiers) != 2 {
		t.Fatalf("应剩 2 个档位，实际 %d：%+v", len(tiers), tiers)
	}
	// SortOrder 1 的 500G 排在前。
	if tiers[0].Entry.TargetGB != 500 || tiers[1].Entry.TargetGB != 100 {
		t.Fatalf("排序错误: %d, %d", tiers[0].Entry.TargetGB, tiers[1].Entry.TargetGB)
	}
	if tiers[0].Label != "500G" {
		t.Errorf("未配置 label 时应自动生成，实际 %q", tiers[0].Label)
	}
}

// TestFormatTrafficAmount 容量格式化。
func TestFormatTrafficAmount(t *testing.T) {
	if got := formatTrafficAmount(100); got != "100G" {
		t.Errorf("100 → %q", got)
	}
	if got := formatTrafficAmount(1024); got != "1TB" {
		t.Errorf("1024 → %q", got)
	}
	if got := formatTrafficAmount(1536); got != "1536G" {
		t.Errorf("1536 → %q", got)
	}
	if got := formatTrafficAmount(0); got != "0G" {
		t.Errorf("0 → %q", got)
	}
}

// TestDecodeTrafficPackageID 档位 ID 编解码。
func TestDecodeTrafficPackageID(t *testing.T) {
	if gb, err := decodeTrafficPackageID("tp_100", "traffic_package_id"); err != nil || gb != 100 {
		t.Fatalf("tp_100 → (%d, %v)", gb, err)
	}
	if gb, err := decodeTrafficPackageID("100", "traffic_package_id"); err != nil || gb != 100 {
		t.Fatalf("裸数字兼容：(%d, %v)", gb, err)
	}
	for _, bad := range []string{"", "tp_", "tp_abc", "tp_-5", "0"} {
		if _, err := decodeTrafficPackageID(bad, "traffic_package_id"); err == nil {
			t.Errorf("%q 应报错", bad)
		}
	}
	if encodeTrafficPackageID(2048) != "tp_2048" {
		t.Errorf("编码错误: %s", encodeTrafficPackageID(2048))
	}
}

// ── 统一计价顺序 ───────────────────────────────────────────────────────

// TestDiscountersPriceOrder 先减会员折扣、再以折后价为券基数。
func TestDiscountersPriceOrder(t *testing.T) {
	members := &stubMembers{discount: 1000} // 会员减 10 元
	coupons := &stubCoupons{
		coupon: &Coupon{ID: 5, Code: "SAVE10"}, usable: true, discount: 500,
	}
	d := newDiscounters(members, coupons, coupons, &stubFirst{first: true})
	qc, err := d.loadQuoteContext(context.Background(), 7, uint64Ptr(5))
	if err != nil {
		t.Fatalf("读取优惠上下文: %v", err)
	}
	got, err := d.price(context.Background(), 7, 3, 10000, qc)
	if err != nil {
		t.Fatalf("计价失败: %v", err)
	}
	if got.MemberDiscountCents != 1000 || got.DiscountCents != 500 || got.AmountCents != 8500 {
		t.Fatalf("计价结果错误: %+v", got)
	}
	if got.CouponCode == nil || *got.CouponCode != "SAVE10" {
		t.Errorf("券码应带出: %v", got.CouponCode)
	}
	if coupons.lastBase != 9000 {
		t.Errorf("券基数应为会员折后价 9000，实际 %d", coupons.lastBase)
	}
}

// TestDiscountersClampsOverDiscount 减免超过金额时夹取，不产出负应付。
func TestDiscountersClampsOverDiscount(t *testing.T) {
	members := &stubMembers{discount: 10000}
	d := newDiscounters(members, nil, nil, &stubFirst{first: false})
	got, err := d.price(context.Background(), 7, 3, 10000, &quoteContext{})
	if err != nil {
		t.Fatalf("计价失败: %v", err)
	}
	if got.MemberDiscountCents != 10000 || got.AmountCents != 0 {
		t.Fatalf("应夹到目录价: %+v", got)
	}
}

// TestDiscountersCouponWithoutCouponCapability 未接券能力时传券 → 422。
func TestDiscountersCouponWithoutCouponCapability(t *testing.T) {
	d := newDiscounters(nil, nil, nil, &stubFirst{first: true})
	_, err := d.loadQuoteContext(context.Background(), 7, uint64Ptr(5))
	mustCode(t, err, errs.CodePLTValidationFailed)
}

// TestNewDiscountersHalfWiredDegrades 只注入券读取不注入计算 → 视为不支持用券。
func TestNewDiscountersHalfWiredDegrades(t *testing.T) {
	d := newDiscounters(nil, &stubCoupons{}, nil, nil)
	if d.coupons != nil || d.discounts != nil {
		t.Fatal("半接线应降级为不支持用券")
	}
}

// ── 测试替身 ───────────────────────────────────────────────────────────

// stubTrafficCatalog 是 TrafficPackageCatalogReader 的替身。
type stubTrafficCatalog struct {
	config  *TrafficPackageConfig
	entries []TrafficPackageCatalogEntry
	cfgErr  error
	catErr  error
}

func (s *stubTrafficCatalog) ReadConfig(context.Context) (*TrafficPackageConfig, error) {
	if s.cfgErr != nil {
		return nil, s.cfgErr
	}
	return s.config, nil
}

func (s *stubTrafficCatalog) ReadCatalog(context.Context, *Service) ([]TrafficPackageCatalogEntry, error) {
	if s.catErr != nil {
		return nil, s.catErr
	}
	return s.entries, nil
}

// stubUpgradeSpecs 是 UpgradeTargetReader 的替身。
type stubUpgradeSpecs struct {
	spec *UpgradeTarget
	err  error
}

func (s *stubUpgradeSpecs) ResolveUpgradeTarget(context.Context, uint64) (*UpgradeTarget, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.spec, nil
}

// uint64Ptr 取 uint64 地址（测试用）。
func uint64Ptr(v uint64) *uint64 { return &v }

// ── 快照 ───────────────────────────────────────────────────────────────

// TestMarshalTrafficSnapshot 快照必须带 kind 与容量，且不含凭据。
func TestMarshalTrafficSnapshot(t *testing.T) {
	svc := testService(1)
	buf, err := marshalTrafficSnapshot(svc, trafficTier{
		Entry:        TrafficPackageCatalogEntry{TargetGB: 500, PriceCents: 5000},
		ConfigOption: map[string]int64{"31": 500},
		Label:        "500G",
	})
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	body := string(buf)
	for _, want := range []string{`"kind":"traffic_package"`, `"target_gb":500`, `"configoption":{"31":500}`} {
		if !strings.Contains(body, want) {
			t.Errorf("快照缺少 %s：%s", want, body)
		}
	}
	for _, forbidden := range []string{"secret", "password", "token"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("快照不应含 %s：%s", forbidden, body)
		}
	}
}

// TestMarshalUpgradeSnapshot 快照必须带 kind=host_upgrade 与源/目标商品。
func TestMarshalUpgradeSnapshot(t *testing.T) {
	svc := testService(1)
	quote := &UpgradeQuote{
		PriceQuote:        PriceQuote{ListPriceCents: 19900, BillingCycle: "monthly"},
		TargetSpecID:      9,
		TargetSpecSummary: "2C4G",
	}
	buf, err := marshalUpgradeSnapshot(svc, quote, &ProductPricing{Snapshot: []byte(`{"product_id":9}`)})
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	body := string(buf)
	for _, want := range []string{`"kind":"host_upgrade"`, `"source_product_id":3`, `"product_id":9`} {
		if !strings.Contains(body, want) {
			t.Errorf("快照缺少 %s：%s", want, body)
		}
	}
}

// ── 流量包 / 升降配用例夹具 ────────────────────────────────────────────

// newTrafficUC 构造一个依赖齐备的流量包用例（上游指向给定 httptest 服务）。
func newTrafficUC(t *testing.T, opts ...func(*TrafficDeps)) (*TrafficUseCase, *stubPlacer, *stubTrafficCatalog) {
	t.Helper()
	placer := &stubPlacer{}
	cat := &stubTrafficCatalog{config: DefaultTrafficPackageConfig()}
	deps := &TrafficDeps{
		Services: newMemServices(testService(1)),
		Targets:  &stubTargets{},
		Client:   newTestPluginClient(t),
		Catalog:  cat,
		Placer:   placer,
		Clock:    fixedClock(),
	}
	for _, o := range opts {
		o(deps)
	}
	uc, err := NewTrafficUseCase(deps)
	if err != nil {
		t.Fatalf("构造流量包用例: %v", err)
	}
	return uc, placer, cat
}

// newUpgradeUC 构造依赖齐备的升降配用例。
func newUpgradeUC(t *testing.T, opts ...func(*UpgradeDeps)) (*UpgradeUseCase, *stubPlacer) {
	t.Helper()
	placer := &stubPlacer{}
	deps := &UpgradeDeps{
		Services:     newMemServices(testService(1)),
		Targets:      &stubTargets{},
		UpgradeSpecs: &stubUpgradeSpecs{spec: &UpgradeTarget{ProductID: 9, Name: "2C4G", UpstreamProductID: "up-9"}},
		Pricing: &stubPricing{pricing: &ProductPricing{
			ProductID: 9, Name: "2C4G",
			PricingCents: map[string]int64{"monthly": 19900},
			Snapshot:     []byte(`{"product_id":9}`),
		}},
		Client: newTestPluginClient(t),
		Placer: placer,
		Clock:  fixedClock(),
	}
	for _, o := range opts {
		o(deps)
	}
	uc, err := NewUpgradeUseCase(deps)
	if err != nil {
		t.Fatalf("构造升降配用例: %v", err)
	}
	return uc, placer
}
