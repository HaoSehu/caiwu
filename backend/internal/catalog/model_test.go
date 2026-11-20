package catalog

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// requireBizError 断言 err 是带业务码的 *errs.Error，且按错误码映射到期望的 HTTP 状态。
//
// 为什么不用「错误非 nil」了事：裸 errors.New 到 HTTP 层会被归一成 500，
// 而校验失败必须是 422、脏数据必须是 500。两者混同会让运维分不清
// 「用户填错」和「库坏了」，也让 problem+json 的 code 字段失去意义。
func requireBizError(t *testing.T, err error, wantHTTP int, why string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s：期望报错，实际通过", why)
	}
	e := errs.As(err)
	if e == nil {
		t.Fatalf("%s：期望 *errs.Error（可映射 problem+json），实际 %T: %v", why, err, err)
	}
	if got := errs.Status(e.Code); got != wantHTTP {
		t.Fatalf("%s：错误码 %s 映射 HTTP %d，期望 %d（详情：%s）",
			why, e.Code, got, wantHTTP, e.Detail)
	}
}

// ── ProductStatus ──

// TestProductStatusEnumValid 商品状态是闭集：合法值放行，空串/大小写变体必须拒绝。
//
// 与 catalog_test.go 的同名主题并存：这里覆盖大小写变体这一更严的边界。
func TestProductStatusEnumValid(t *testing.T) {
	cases := []struct {
		value ProductStatus
		want  bool
	}{
		{ProductOnSale, true},
		{ProductOffSale, true},
		{ProductSoldOut, true},
		{"", false},
		{"unknown", false},
		{"ON_SALE", false},
		{"On_Sale", false},
	}
	for _, tc := range cases {
		t.Run(string(tc.value), func(t *testing.T) {
			if got := tc.value.Valid(); got != tc.want {
				t.Errorf("Valid(%q) = %v，期望 %v：枚举是闭集，大小写变体与空串都必须被拒", tc.value, got, tc.want)
			}
		})
	}
}

// TestProductStatusSellable 只有 on_sale 允许下单。
func TestProductStatusSellable(t *testing.T) {
	cases := []struct {
		status ProductStatus
		want   bool
		why    string
	}{
		{ProductOnSale, true, "上架可售是唯一下单入口"},
		{ProductOffSale, false, "下架不可下单"},
		{ProductSoldOut, false, "sold_out 是「曾经上架、当下无货」，下单前必须再看实时库存"},
	}
	for _, tc := range cases {
		t.Run(string(tc.status), func(t *testing.T) {
			if got := tc.status.Sellable(); got != tc.want {
				t.Errorf("Sellable(%q) = %v，期望 %v：%s", tc.status, got, tc.want, tc.why)
			}
		})
	}
}

// TestProductStatusFromDB 库里的 0/1 才合法；其它值必须报错而不是默认成下架。
//
// 静默映射会让一条脏数据让商品在后台「凭空消失」且无人知晓，
// 因此同时断言返回值为空、错误信息里带上了非法值。
func TestProductStatusFromDB(t *testing.T) {
	cases := []struct {
		db      int8
		want    ProductStatus
		wantErr bool
	}{
		{1, ProductOnSale, false},
		{0, ProductOffSale, false},
		{2, "", true},
		{-1, "", true},
		{127, "", true},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("db=%d", tc.db), func(t *testing.T) {
			got, err := ProductStatusFromDB(tc.db)
			if tc.wantErr {
				requireBizError(t, err, 500, fmt.Sprintf("status=%d 是非法 DB 值", tc.db))
				if got != "" {
					t.Fatalf("非法值 %d 必须返回空状态，实际 %q：不能静默映射成某个默认值", tc.db, got)
				}
				if !strings.Contains(err.Error(), fmt.Sprint(tc.db)) {
					t.Fatalf("错误信息应带上非法值 %d 以便人工核查，实际 %v", tc.db, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("status=%d 应映射成功，实际报错 %v", tc.db, err)
			}
			if got != tc.want {
				t.Errorf("status=%d → %q，期望 %q", tc.db, got, tc.want)
			}
		})
	}
}

// TestProductEffectiveFromStock 派生状态只看「上架 + 库存恰好为 0」。
func TestProductEffectiveFromStock(t *testing.T) {
	cases := []struct {
		name   string
		status ProductStatus
		stock  int32
		want   ProductStatus
		why    string
	}{
		{"上架不限库存", ProductOnSale, -1, ProductOnSale, "-1 表示不限，永远不派生 sold_out"},
		{"上架库存为零", ProductOnSale, 0, ProductSoldOut, "库存 0 才是售罄"},
		{"上架有库存", ProductOnSale, 5, ProductOnSale, "有货即正常售卖"},
		{"下架库存为零", ProductOffSale, 0, ProductOffSale, "下架商品不该显示售罄，否则两状态自相矛盾"},
		{"下架不限库存", ProductOffSale, -1, ProductOffSale, "下架保持下架"},
		{"售罄透传", ProductSoldOut, 5, ProductSoldOut, "派生值不落库，再派生不应被库存回滚成 on_sale"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.status.EffectiveFromStock(tc.stock); got != tc.want {
				t.Errorf("EffectiveFromStock(stock=%d) = %q，期望 %q：%s", tc.stock, got, tc.want, tc.why)
			}
		})
	}
}

// TestProductEffectiveStatus 商品级封装必须把自身 Status 与 Stock 一起送进派生逻辑。
func TestProductEffectiveStatus(t *testing.T) {
	cases := []struct {
		name  string
		stock int32
		want  ProductStatus
	}{
		{"库存为零", 0, ProductSoldOut},
		{"有库存", 3, ProductOnSale},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &Product{Status: ProductOnSale, Stock: tc.stock}
			if got := p.EffectiveStatus(); got != tc.want {
				t.Errorf("EffectiveStatus(stock=%d) = %q，期望 %q", tc.stock, got, tc.want)
			}
		})
	}
}

// TestProductPriceCents 用逗号 ok 区分「免费（0 分）」与「没有该周期定价」。
func TestProductPriceCents(t *testing.T) {
	p := &Product{PricingCents: map[BillingCycle]int64{CycleMonthly: 0}}

	if cents, ok := p.PriceCents(CycleMonthly); !ok || cents != 0 {
		t.Errorf("月付 = (%d, %v)，期望 (0, true)：0 分是合法免费档位", cents, ok)
	}
	if _, ok := p.PriceCents(CycleAnnually); ok {
		t.Error("未定价的周期必须返回 ok=false：不能用 0 表示「没有」")
	}

	var nilPricing Product
	if _, ok := nilPricing.PriceCents(CycleMonthly); ok {
		t.Error("nil 定价表必须返回 ok=false，而不是零值 0 被当成已定价")
	}
}

// ── BillingCycle ──

// TestBillingCycleEnumValid 计费周期是闭集。
func TestBillingCycleEnumValid(t *testing.T) {
	cases := []struct {
		cycle BillingCycle
		want  bool
	}{
		{CycleMonthly, true},
		{CycleQuarterly, true},
		{CycleSemiannually, true},
		{CycleAnnually, true},
		{CycleBiennially, true},
		{CycleTriennially, true},
		{CycleOnetime, true},
		{"", false},
		{"weekly", false},
		{"MONTHLY", false},
	}
	for _, tc := range cases {
		t.Run(string(tc.cycle), func(t *testing.T) {
			if got := tc.cycle.Valid(); got != tc.want {
				t.Errorf("Valid(%q) = %v，期望 %v：周期拼错会让续费金额按错误月数计算", tc.cycle, got, tc.want)
			}
		})
	}
}

// TestBillingCycleMonths 月数映射；onetime 与未知值一律 0。
//
// 为什么未知值不默认成 1：把一次性商品当按月卖会直接算错价格，
// 宁可让调用方拿到 0 显式拒绝，也不静默取默认值。
func TestBillingCycleMonths(t *testing.T) {
	cases := []struct {
		cycle BillingCycle
		want  int
	}{
		{CycleMonthly, 1},
		{CycleQuarterly, 3},
		{CycleSemiannually, 6},
		{CycleAnnually, 12},
		{CycleBiennially, 24},
		{CycleTriennially, 36},
		{CycleOnetime, 0},
		{"", 0},
		{"weekly", 0},
		{"Monthly", 0},
	}
	for _, tc := range cases {
		t.Run(string(tc.cycle), func(t *testing.T) {
			if got := tc.cycle.Months(); got != tc.want {
				t.Errorf("Months(%q) = %d，期望 %d", tc.cycle, got, tc.want)
			}
		})
	}
}

// ── 其余枚举 ──

// TestProvisionTypeValid 开通方式枚举。
func TestProvisionTypeValid(t *testing.T) {
	cases := []struct {
		prov ProvisionType
		want bool
	}{
		{ProvisionManual, true},
		{ProvisionAuto, true},
		{ProvisionPlugin, true},
		{"", false},
		{"unknown", false},
		{"MANUAL", false},
	}
	for _, tc := range cases {
		t.Run(string(tc.prov), func(t *testing.T) {
			if got := tc.prov.Valid(); got != tc.want {
				t.Errorf("Valid(%q) = %v，期望 %v", tc.prov, got, tc.want)
			}
		})
	}
}

// TestBillingModeValid 计费形态枚举。
func TestBillingModeValid(t *testing.T) {
	cases := []struct {
		mode BillingMode
		want bool
	}{
		{BillingRecurring, true},
		{BillingOneTime, true},
		{BillingUsage, true},
		{"", false},
		{"unknown", false},
		{"RECURRING", false},
	}
	for _, tc := range cases {
		t.Run(string(tc.mode), func(t *testing.T) {
			if got := tc.mode.Valid(); got != tc.want {
				t.Errorf("Valid(%q) = %v，期望 %v", tc.mode, got, tc.want)
			}
		})
	}
}

// TestFulfillmentModeValid 交付形态枚举。
func TestFulfillmentModeValid(t *testing.T) {
	cases := []struct {
		mode FulfillmentMode
		want bool
	}{
		{FulfillProvisioning, true},
		{FulfillEntitlementGrant, true},
		{FulfillManual, true},
		{"", false},
		{"unknown", false},
		{"PROVISIONING", false},
	}
	for _, tc := range cases {
		t.Run(string(tc.mode), func(t *testing.T) {
			if got := tc.mode.Valid(); got != tc.want {
				t.Errorf("Valid(%q) = %v，期望 %v", tc.mode, got, tc.want)
			}
		})
	}
}

// TestServiceStatusValid 服务状态枚举。
func TestServiceStatusValid(t *testing.T) {
	cases := []struct {
		status ServiceStatus
		want   bool
	}{
		{ServiceProvisioning, true},
		{ServiceActive, true},
		{ServiceSuspended, true},
		{ServiceTerminated, true},
		{ServiceFailed, true},
		{"", false},
		{"unknown", false},
		{"ACTIVE", false},
	}
	for _, tc := range cases {
		t.Run(string(tc.status), func(t *testing.T) {
			if got := tc.status.Valid(); got != tc.want {
				t.Errorf("Valid(%q) = %v，期望 %v", tc.status, got, tc.want)
			}
		})
	}
}

// TestServiceStatusFromDB 库里的 0..4 才合法；非法值必须报错。
//
// 服务状态决定是否续费、是否展示，猜错会直接影响用户，
// 所以不许静默当成「开通中」之类的默认值。
func TestServiceStatusFromDB(t *testing.T) {
	cases := []struct {
		db      int8
		want    ServiceStatus
		wantErr bool
	}{
		{0, ServiceProvisioning, false},
		{1, ServiceActive, false},
		{2, ServiceSuspended, false},
		{3, ServiceTerminated, false},
		{4, ServiceFailed, false},
		{5, "", true},
		{-1, "", true},
		{127, "", true},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("db=%d", tc.db), func(t *testing.T) {
			got, err := ServiceStatusFromDB(tc.db)
			if tc.wantErr {
				requireBizError(t, err, 500, fmt.Sprintf("status=%d 是非法 DB 值", tc.db))
				if got != "" {
					t.Fatalf("非法值 %d 必须返回空状态，实际 %q：不能静默映射成某个默认值", tc.db, got)
				}
				if !strings.Contains(err.Error(), fmt.Sprint(tc.db)) {
					t.Fatalf("错误信息应带上非法值 %d 以便人工核查，实际 %v", tc.db, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("status=%d 应映射成功，实际报错 %v", tc.db, err)
			}
			if got != tc.want {
				t.Errorf("status=%d → %q，期望 %q", tc.db, got, tc.want)
			}
		})
	}
}

// ── 实体校验 ──

// validProduct 返回一个满足全部不变量的商品，供各失败用例作为基线。
func validProduct() *Product {
	return &Product{
		ID:              7,
		Name:            "云主机",
		ProductTypeCode: "vm",
		Status:          ProductOnSale,
		Stock:           10,
		PricingCents:    map[BillingCycle]int64{CycleMonthly: 5000},
	}
}

// TestProductValidate 逐条覆盖商品的不变量；每条失败都说明「为什么必须拒」。
func TestProductValidate(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*Product)
		wantErr bool
		why     string
	}{
		{"合法商品", func(*Product) {}, false, ""},
		{"ID 为 0", func(p *Product) { p.ID = 0 }, true, "0 不是合法主键，且会让查询退化成全表扫描"},
		{"name 为空", func(p *Product) { p.Name = "" }, true, "无名称的商品无法在售卖页展示"},
		{"product_type 为空", func(p *Product) { p.ProductTypeCode = "" }, true, "缺类型就无法确定购买模板与交付方式"},
		{"分组 ID 为 0", func(p *Product) { zero := uint64(0); p.GroupID = &zero }, true, "0 不是合法分组主键"},
		{"分组 ID 正常", func(p *Product) { id := uint64(9); p.GroupID = &id }, false, ""},
		{"状态非法", func(p *Product) { p.Status = "listing" }, true, "状态是闭集，未知值无法派生可售性"},
		{"初装费为负", func(p *Product) { p.SetupFeeCents = -1 }, true, "金额只能是整数分且不得为负"},
		{"库存小于 -1", func(p *Product) { p.Stock = -2 }, true, "-1 是「不限」哨兵，其余必须 >= 0"},
		{"库存为 -1", func(p *Product) { p.Stock = -1 }, false, "-1 表示不限库存，必须合法"},
		{"库存为 0", func(p *Product) { p.Stock = 0 }, false, "0 表示售罄，是合法库存"},
		{"价格周期非法", func(p *Product) { p.PricingCents = map[BillingCycle]int64{"weekly": 100} }, true, "未知周期会让续费金额按错误月数计算"},
		{"价格为负", func(p *Product) { p.PricingCents = map[BillingCycle]int64{CycleMonthly: -1} }, true, "负价等于倒贴，必须拒绝"},
		{"价格为零", func(p *Product) { p.PricingCents = map[BillingCycle]int64{CycleMonthly: 0} }, false, "0 分是合法免费档位"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := validProduct()
			tc.mutate(p)
			err := p.Validate()
			if tc.wantErr {
				requireBizError(t, err, 422, tc.why)
				return
			}
			if err != nil {
				t.Fatalf("应通过校验，实际报错：%v", err)
			}
		})
	}
}

// validProductType 返回一个满足全部不变量的产品类型。
func validProductType() *ProductType {
	return &ProductType{
		ID:              1,
		Code:            "vm",
		Label:           "云主机",
		BillingMode:     BillingRecurring,
		FulfillmentMode: FulfillProvisioning,
	}
}

// TestProductTypeValidate 产品类型决定购买模板与交付方式，字段必须齐全且枚举合法。
func TestProductTypeValidate(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*ProductType)
		wantErr bool
		why     string
	}{
		{"合法类型", func(*ProductType) {}, false, ""},
		{"code 为空", func(pt *ProductType) { pt.Code = "" }, true, "code 是跨域引用的稳定键，不能为空"},
		{"label 为空", func(pt *ProductType) { pt.Label = "" }, true, "无展示名的类型无法出现在购买页"},
		{"计费形态非法", func(pt *ProductType) { pt.BillingMode = "weekly" }, true, "计费形态是闭集，未知值无法计算价格"},
		{"交付形态非法", func(pt *ProductType) { pt.FulfillmentMode = "email" }, true, "交付形态是闭集，未知值无法确定开通路径"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pt := validProductType()
			tc.mutate(pt)
			err := pt.Validate()
			if tc.wantErr {
				requireBizError(t, err, 422, tc.why)
				return
			}
			if err != nil {
				t.Fatalf("应通过校验，实际报错：%v", err)
			}
		})
	}
}

// TestProductGroupValidate 分组严格三级，父子关系串错会让用户端菜单挂错树。
func TestProductGroupValidate(t *testing.T) {
	cases := []struct {
		name    string
		group   ProductGroup
		wantErr bool
		why     string
	}{
		{
			name:  "一级分组无父",
			group: ProductGroup{ID: 11, Level: 1, Name: "计算"},
		},
		{
			name:    "一级分组带父",
			group:   ProductGroup{ID: 11, Level: 1, Name: "计算", ParentID: ptrU64(99)},
			wantErr: true,
			why:     "一级分组没有父节点，有父说明层级被串错，用户端菜单会挂错树",
		},
		{
			name:  "二级分组",
			group: ProductGroup{ID: 12, Level: 2, Name: "云服务器", ParentID: ptrU64(11)},
		},
		{
			name:    "二级分组缺父",
			group:   ProductGroup{ID: 12, Level: 2, Name: "云服务器"},
			wantErr: true,
			why:     "二/三级节点必须能沿父链找到一级分组，缺父会变成孤儿节点",
		},
		{
			name:    "二级分组父 ID 为 0",
			group:   ProductGroup{ID: 12, Level: 2, Name: "云服务器", ParentID: ptrU64(0)},
			wantErr: true,
			why:     "0 不是合法主键，按它查父节点只会得到空结果",
		},
		{
			name:  "三级分组",
			group: ProductGroup{ID: 13, Level: 3, Name: "入门型", ParentID: ptrU64(12)},
		},
		{
			name:    "三级分组缺父",
			group:   ProductGroup{ID: 13, Level: 3, Name: "入门型"},
			wantErr: true,
			why:     "三级分组同样必须有父，否则无法归入一级菜单",
		},
		{
			name:    "层级为 0",
			group:   ProductGroup{ID: 11, Level: 0, Name: "计算"},
			wantErr: true,
			why:     "只允许 1/2/3 三级",
		},
		{
			name:    "层级为 4",
			group:   ProductGroup{ID: 11, Level: 4, Name: "计算"},
			wantErr: true,
			why:     "越级挂载会破坏三级树结构",
		},
		{
			name:    "分组 ID 为 0",
			group:   ProductGroup{ID: 0, Level: 1, Name: "计算"},
			wantErr: true,
			why:     "0 不是合法主键",
		},
		{
			name:    "name 为空",
			group:   ProductGroup{ID: 11, Level: 1, Name: ""},
			wantErr: true,
			why:     "无名称的分组无法在菜单中展示",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.group.Validate()
			if tc.wantErr {
				requireBizError(t, err, 422, tc.why)
				return
			}
			if err != nil {
				t.Fatalf("应通过校验，实际报错：%v", err)
			}
		})
	}
}

// ptrU64 取局部变量的地址；每个调用点独立，不共享可变状态。
func ptrU64(v uint64) *uint64 { return &v }

// validService 返回一个满足全部不变量的服务实例。
func validService() *Service {
	return &Service{
		ID:                 1,
		UserID:             2,
		ProductID:          3,
		BillingCycle:       CycleMonthly,
		AmountCents:        5000,
		Status:             ServiceActive,
		LockedPricingCents: map[BillingCycle]int64{CycleMonthly: 5000},
	}
}

// TestServiceValidate 服务实例是交易四表之一，金额/周期/状态都必须自洽。
func TestServiceValidate(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*Service)
		wantErr bool
		why     string
	}{
		{"合法服务", func(*Service) {}, false, ""},
		{"ID 为 0", func(s *Service) { s.ID = 0 }, true, "0 不是合法主键"},
		{"用户 ID 为 0", func(s *Service) { s.UserID = 0 }, true, "无归属用户的服务无法鉴权与续费"},
		{"商品 ID 为 0", func(s *Service) { s.ProductID = 0 }, true, "无来源商品的服务无法核对定价"},
		{"周期为空", func(s *Service) { s.BillingCycle = "" }, true, "周期为空无法计算续费"},
		{"周期非法", func(s *Service) { s.BillingCycle = "weekly" }, true, "未知周期会被按错误月数计费"},
		{"金额为负", func(s *Service) { s.AmountCents = -1 }, true, "金额只能是整数分且不得为负"},
		{"状态非法", func(s *Service) { s.Status = "expired" }, true, "状态是闭集，未知值无法决定是否续费/展示"},
		{"锁定定价周期非法", func(s *Service) { s.LockedPricingCents = map[BillingCycle]int64{"weekly": 100} }, true, "未知周期会让锁价失去意义"},
		{"锁定定价为负", func(s *Service) { s.LockedPricingCents = map[BillingCycle]int64{CycleMonthly: -1} }, true, "负价等于倒贴，必须拒绝"},
		{"锁定定价为零", func(s *Service) { s.LockedPricingCents = map[BillingCycle]int64{CycleMonthly: 0} }, false, "0 分是合法免费档位"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := validService()
			tc.mutate(s)
			err := s.Validate()
			if tc.wantErr {
				requireBizError(t, err, 422, tc.why)
				return
			}
			if err != nil {
				t.Fatalf("应通过校验，实际报错：%v", err)
			}
		})
	}
}

// TestServiceIsExpired nil 表示永久有效；等于 now 视为已到期（不 After 即过期）。
func TestServiceIsExpired(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name      string
		expiresAt *time.Time
		want      bool
		why       string
	}{
		{"无到期时间", nil, false, "nil 表示旧库本来就是永久有效，不能当成过期"},
		{"零值时间", &time.Time{}, true, "零值时间远早于 now，实际语义就是已过期"},
		{"已过期", timePtr(now.Add(-time.Second)), true, "到期时刻在当前之前"},
		{"恰好到期", timePtr(now), true, "ExpiresAt 不晚于 now 即视为到期，边界必须判过期"},
		{"未过期", timePtr(now.Add(time.Second)), false, "到期时刻在将来仍可继续使用"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Service{ExpiresAt: tc.expiresAt}
			if got := s.IsExpired(now); got != tc.want {
				t.Errorf("IsExpired = %v，期望 %v：%s", got, tc.want, tc.why)
			}
		})
	}
}

// timePtr 取局部时间的地址，便于构造 nil/非 nil 两种到期语义。
func timePtr(t time.Time) *time.Time { return &t }
