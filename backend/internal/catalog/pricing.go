// 定价计算：给定「商品基础价 + 周期 + 数量 + 已选属性」产出应付金额与明细。
//
// 本文件是**纯函数**：不读库、不取时钟、不打日志、不改入参。相同入参必得相同结果。
// 这样前端预览价、下单金额、账单复核可以共用同一份逻辑，事后也能按快照重算对账。
//
// # 金额口径
//
//   - 一切金额为 int64 **分**，禁止 float（《重构任务文档》硬约束）；
//   - 折扣用**基点**（bp）：10000 bp = 原价，9000 bp = 九折；
//   - 每一处除法都**向下取整应付**（等价于少收用户），与 billing
//     `CalculateDiscount` 的取整方向一致；
//   - 单笔金额上限 2^53（与 finance/billing 的安全整数线一致），
//     乘法前先检查，绝不允许静默回绕成负数或巨额正数。

package catalog

import (
	"fmt"

	"caiwu/reconstruction/internal/platform/errs"
)

// maxAmountCents 是单笔金额的算术安全上限（2^53）。
//
// 不是业务上限，而是与 JS 安全整数对齐的精度线：超过它之后
// JSON 互操作会丢精度，多笔累加也可能回绕。真实订单远小于此值。
const maxAmountCents int64 = 1 << 53

// bpFull 表示「不打折」的基点值。
const bpFull = 10000

// maxQuantity 是单笔数量上限。
//
// 不是业务限制，而是防溢出的工程量级闸门：数量再大，基础价乘以数量
// 也早已越过 2^53。真实售卖不会接近这个值，超过它基本是入参被污染。
const maxQuantity int64 = 1_000_000

// QuantityTier 是数量阶梯：数量达到 MinQuantity 后适用该档 DiscountBp。
//
// 阶梯只表达**折扣比例**，不表达绝对单价。允许阶梯直接给绝对单价，
// 会让同一商品出现两份互相矛盾的「价格真源」（基础价 vs 阶梯价），
// 账单复核时无法判定哪个为准——宁可表达力弱一点，也不制造歧义。
type QuantityTier struct {
	// MinQuantity 是该档的起始数量（含），必须 >= 1。
	MinQuantity int64
	// DiscountBp 是该档的折扣基点；0 表示未配置（等价于 10000）。
	DiscountBp int32
}

// PriceRule 是某一计费周期的定价规则。
//
// 一个 `CalculatePrice` 调用里每个周期最多一条规则；同周期重复传入
// 视为配置歧义（无法判定以谁为准），直接拒绝而不是「后者覆盖前者」。
type PriceRule struct {
	Cycle BillingCycle
	// BasePriceCents 是该周期的覆盖单价（分）。
	//
	// 仅当 HasBasePrice 为 true 时生效；否则沿用入参里的商品基础价。
	// 用显式布尔而不是「0 表示未设置」：0 分是合法的免费档位，
	// 拿 0 兼顾两种语义会让「免费商品」与「未配置」无法区分。
	BasePriceCents int64
	// HasBasePrice 表示该规则是否覆盖商品基础价。
	HasBasePrice bool
	// DiscountBp 是该周期的折扣基点（9000 = 九折）。
	//
	// 零值表示「未配置折扣」= 10000 bp，**不是免费**：
	// 结构体漏填该字段时商品不会被白送。0 bp（100% 减免）不可表达，
	// 免费商品请用基础价 0；这样误配的最坏后果是原价，而不是零元。
	DiscountBp int32
	// Tiers 是数量阶梯，须按 MinQuantity **严格递增**排列。
	//
	// 要求调用方排好序而不是内部兜底排序：顺序错乱通常意味着配置生成
	// 逻辑有 bug，静默排序会把问题藏起来，直到某个档位算错才暴露。
	Tiers []QuantityTier
}

// SelectedAttribute 是用户选中的商品属性及其附加价。
type SelectedAttribute struct {
	// Name 是属性名（用于明细展示与重复检测），不能为空。
	Name string
	// PriceCents 是附加价（分），必须非负。
	PriceCents int64
	// PerUnit 为 true 时附加价按购买数量倍增；否则整单只收一次。
	//
	// 必须显式声明：一次性初装费与每台机器都收的配置费是两种完全不同的
	// 计价模型，靠字段默认值猜错会直接算错一个数量级的钱。
	PerUnit bool
}

// PriceInput 是定价入参。
type PriceInput struct {
	// ProductBaseCents 是所选周期的**单价**（分），来自商品的定价表。
	ProductBaseCents int64
	// Cycle 是计费周期，必须为合法枚举。
	Cycle BillingCycle
	// Quantity 是购买数量，必须显式 >= 1；不替调用方默认成 1。
	Quantity int64
	// Attributes 是已选属性（已通过 Schema 校验），可能带有附加价。
	Attributes []SelectedAttribute
}

// PriceLineKind 是价格明细行的类型。
type PriceLineKind string

const (
	// PriceLineBase 基础价（单价 × 数量）
	PriceLineBase PriceLineKind = "base"
	// PriceLineCycleDiscount 周期折扣（减项）
	PriceLineCycleDiscount PriceLineKind = "cycle_discount"
	// PriceLineTierDiscount 数量阶梯折扣（减项）
	PriceLineTierDiscount PriceLineKind = "tier_discount"
	// PriceLineAddon 属性附加项（加项）
	PriceLineAddon PriceLineKind = "addon"
)

// PriceLine 是价格明细的一行，供前端展示「原价 / 折扣 / 附加项」。
//
// AmountCents 带符号：正数为加项，负数为减项；所有行的代数和等于 TotalCents。
type PriceLine struct {
	Kind        PriceLineKind
	Label       string
	AmountCents int64
}

// PriceResult 是定价结果。
//
// 恒等式（CalculatePrice 在返回前断言）：
//
//	TotalCents == OriginalCents - DiscountCents + AddonCents
type PriceResult struct {
	// OriginalCents 原价 = 单价 × 数量（未打折、未含附加项）
	OriginalCents int64
	// DiscountCents 折扣减免合计（周期折扣 + 数量阶梯折扣），恒 >= 0
	DiscountCents int64
	// AddonCents 属性附加项合计，恒 >= 0
	AddonCents int64
	// TotalCents 应付总额
	TotalCents int64
	// UnitPriceCents 实际采用的单价（规则覆盖后）
	UnitPriceCents int64
	// Quantity 购买数量
	Quantity int64
	// Cycle 计费周期
	Cycle BillingCycle
	// EffectiveDiscountBp 折扣复合后的实际保留比例（10000 = 原价）
	EffectiveDiscountBp int64
	// Lines 明细行，按「基础价 → 周期折扣 → 阶梯折扣 → 附加项」排列
	Lines []PriceLine
}

// CalculatePrice 按定价规则计算金额与明细。
//
// 计算顺序固定为：
//
//	原价 = 单价 × 数量
//	周期折扣与数量阶梯折扣**乘法复合**（年付九折 + 满 10 件九折 = 八一折）
//	应付 = 原价 × 复合折扣（向下取整）
//	总额 = 应付 + 附加项
//
// 两种折扣叠加而不是「取更大者」：周期折扣与批量折扣是彼此独立的让利理由，
// 各自都该生效；取其一等于悄悄取消了另一项承诺。
//
// rules 可为空（无规则时只用入参基础价，无折扣）。规则本身会先整体校验：
// 一条未命中的坏规则同样说明配置已损坏，不能因为「本次没用到」就放过。
func CalculatePrice(in PriceInput, rules []PriceRule) (*PriceResult, error) {
	if !in.Cycle.Valid() {
		return nil, errs.Newf(errs.CodeCATPriceInvalid, "计费周期非法：%q", in.Cycle)
	}
	if in.Quantity < 1 {
		return nil, errs.Newf(errs.CodeCATPriceInvalid,
			"购买数量必须 >= 1，实际为 %d（不做默认值兜底，避免漏传被静默按 1 件收费）", in.Quantity)
	}
	if in.Quantity > maxQuantity {
		return nil, errs.Newf(errs.CodeCATPriceInvalid,
			"购买数量 %d 超出单笔上限 %d", in.Quantity, maxQuantity)
	}
	if in.ProductBaseCents < 0 {
		return nil, errs.Newf(errs.CodeCATPriceInvalid, "商品基础价不能为负：%d 分", in.ProductBaseCents)
	}
	if in.ProductBaseCents > maxAmountCents {
		return nil, errs.Newf(errs.CodeCATPriceInvalid,
			"商品基础价 %d 分超出单笔金额上限 %d", in.ProductBaseCents, maxAmountCents)
	}

	// 先整体校验规则，再挑选命中项：坏配置必须当场暴露。
	rule, err := matchRule(rules, in.Cycle)
	if err != nil {
		return nil, err
	}

	unitPrice := in.ProductBaseCents
	cycleBp := int64(bpFull)
	if rule != nil {
		if rule.HasBasePrice {
			unitPrice = rule.BasePriceCents
		}
		cycleBp, err = normalizeBp(rule.DiscountBp)
		if err != nil {
			return nil, err
		}
	}

	original, err := mulAmount(unitPrice, in.Quantity)
	if err != nil {
		return nil, err
	}

	// 阶梯折扣：取「起始数量 <= 购买数量」中最高的那一档。
	tierBp := int64(bpFull)
	if rule != nil {
		if tier := selectTier(rule.Tiers, in.Quantity); tier != nil {
			tierBp, err = normalizeBp(tier.DiscountBp)
			if err != nil {
				return nil, err
			}
		}
	}

	// 两重折扣复合：bp×bp/10000。两个因子都 <= 10000，乘积 <= 1e8，
	// 不会溢出；向上取整保留比例，方向与「少收用户」一致。
	effectiveBp := (cycleBp*tierBp + bpFull - 1) / bpFull

	payable, err := mulDivBp(original, effectiveBp)
	if err != nil {
		return nil, err
	}
	discount := original - payable

	lines := make([]PriceLine, 0, 3+len(in.Attributes))
	lines = append(lines, PriceLine{
		Kind:        PriceLineBase,
		Label:       fmt.Sprintf("基础价（%s × %d）", in.Cycle, in.Quantity),
		AmountCents: original,
	})

	// 周期折扣与阶梯折扣分行展示：前端要能分别说明「年付让利」和「批量让利」，
	// 合成一行会让用户以为只有一种优惠。
	afterCycle, err := mulDivBp(original, cycleBp)
	if err != nil {
		return nil, err
	}
	cycleDiscount := original - afterCycle
	if cycleDiscount > 0 {
		lines = append(lines, PriceLine{
			Kind:        PriceLineCycleDiscount,
			Label:       fmt.Sprintf("周期折扣（%s，%d bp）", in.Cycle, cycleBp),
			AmountCents: -cycleDiscount,
		})
	}
	if tierDiscount := afterCycle - payable; tierDiscount > 0 {
		lines = append(lines, PriceLine{
			Kind:        PriceLineTierDiscount,
			Label:       fmt.Sprintf("数量阶梯折扣（%d bp）", tierBp),
			AmountCents: -tierDiscount,
		})
	}

	addonTotal, addonLines, err := sumAddons(in.Attributes, in.Quantity)
	if err != nil {
		return nil, err
	}
	lines = append(lines, addonLines...)

	total, err := addAmount(payable, addonTotal)
	if err != nil {
		return nil, err
	}

	// 恒等式断言：若未来有人在此处插入后处理（如抹零、取整），
	// 这行会立刻拦下，而不是把对不上的账单放出去。
	if total != original-discount+addonTotal {
		return nil, errs.New(errs.CodePLTInternal,
			"定价恒等式被破坏：total != original - discount + addon（计算逻辑缺陷）")
	}

	return &PriceResult{
		OriginalCents:       original,
		DiscountCents:       discount,
		AddonCents:          addonTotal,
		TotalCents:          total,
		UnitPriceCents:      unitPrice,
		Quantity:            in.Quantity,
		Cycle:               in.Cycle,
		EffectiveDiscountBp: effectiveBp,
		Lines:               lines,
	}, nil
}

// matchRule 校验全部规则并返回命中周期的规则（无命中返回 nil）。
func matchRule(rules []PriceRule, cycle BillingCycle) (*PriceRule, error) {
	var matched *PriceRule
	seen := make(map[BillingCycle]struct{}, len(rules))
	for i := range rules {
		if err := validateRule(&rules[i]); err != nil {
			return nil, err
		}
		if _, dup := seen[rules[i].Cycle]; dup {
			return nil, errs.Newf(errs.CodeCATPriceInvalid,
				"周期 %s 存在多条定价规则（配置歧义，拒绝猜测以哪条为准）", rules[i].Cycle)
		}
		seen[rules[i].Cycle] = struct{}{}
		if rules[i].Cycle == cycle {
			matched = &rules[i]
		}
	}
	return matched, nil
}

// validateRule 校验单条规则的全部不变量。
func validateRule(r *PriceRule) error {
	if !r.Cycle.Valid() {
		return errs.Newf(errs.CodeCATPriceInvalid, "定价规则的计费周期非法：%q", r.Cycle)
	}
	if r.BasePriceCents < 0 {
		return errs.Newf(errs.CodeCATPriceInvalid,
			"周期 %s 的规则基础价不能为负：%d 分", r.Cycle, r.BasePriceCents)
	}
	if r.BasePriceCents > maxAmountCents {
		return errs.Newf(errs.CodeCATPriceInvalid,
			"周期 %s 的规则基础价 %d 分超出单笔上限 %d", r.Cycle, r.BasePriceCents, maxAmountCents)
	}
	if _, err := normalizeBp(r.DiscountBp); err != nil {
		return err
	}
	prev := int64(0)
	for i, tier := range r.Tiers {
		if tier.MinQuantity < 1 {
			return errs.Newf(errs.CodeCATPriceInvalid,
				"周期 %s 的第 %d 档数量起点必须 >= 1，实际为 %d", r.Cycle, i, tier.MinQuantity)
		}
		if tier.MinQuantity <= prev {
			return errs.Newf(errs.CodeCATPriceInvalid,
				"周期 %s 的数量阶梯必须严格递增：第 %d 档起点 %d 未大于上一档 %d",
				r.Cycle, i, tier.MinQuantity, prev)
		}
		if _, err := normalizeBp(tier.DiscountBp); err != nil {
			return err
		}
		prev = tier.MinQuantity
	}
	return nil
}

// selectTier 返回数量命中的最高阶梯；未命中返回 nil。
//
// 规则已按严格递增校验，直接线性扫最后一个满足条件的即可。
func selectTier(tiers []QuantityTier, quantity int64) *QuantityTier {
	var hit *QuantityTier
	for i := range tiers {
		if tiers[i].MinQuantity > quantity {
			break
		}
		hit = &tiers[i]
	}
	return hit
}

// normalizeBp 把「未配置」（0）归一为 10000，并校验其余取值在 (0, 10000]。
func normalizeBp(bp int32) (int64, error) {
	if bp == 0 {
		return bpFull, nil
	}
	if bp < 0 || bp > bpFull {
		return 0, errs.Newf(errs.CodeCATPriceInvalid,
			"折扣基点 %d 超出 (0, 10000] 范围（10000 = 原价）", bp)
	}
	return int64(bp), nil
}

// sumAddons 汇总属性附加项，并生成明细行。
func sumAddons(attrs []SelectedAttribute, quantity int64) (int64, []PriceLine, error) {
	var total int64
	lines := make([]PriceLine, 0, len(attrs))
	seen := make(map[string]struct{}, len(attrs))
	for _, attr := range attrs {
		if attr.Name == "" {
			return 0, nil, errs.New(errs.CodeCATAttributeInvalid, "属性名不能为空")
		}
		if _, dup := seen[attr.Name]; dup {
			return 0, nil, errs.Newf(errs.CodeCATAttributeInvalid,
				"属性 %q 重复选中（无法判定是一份还是两份，拒绝猜测）", attr.Name)
		}
		seen[attr.Name] = struct{}{}

		if attr.PriceCents < 0 {
			return 0, nil, errs.Newf(errs.CodeCATAttributeInvalid,
				"属性 %q 的附加价不能为负：%d 分", attr.Name, attr.PriceCents)
		}
		if attr.PriceCents > maxAmountCents {
			return 0, nil, errs.Newf(errs.CodeCATAttributeInvalid,
				"属性 %q 的附加价 %d 分超出单笔上限 %d", attr.Name, attr.PriceCents, maxAmountCents)
		}

		amount := attr.PriceCents
		if attr.PerUnit {
			scaled, err := mulAmount(attr.PriceCents, quantity)
			if err != nil {
				return 0, nil, err
			}
			amount = scaled
		}
		next, err := addAmount(total, amount)
		if err != nil {
			return 0, nil, err
		}
		total = next
		lines = append(lines, PriceLine{
			Kind:        PriceLineAddon,
			Label:       addonLabel(attr.Name, attr.PerUnit, quantity),
			AmountCents: amount,
		})
	}
	return total, lines, nil
}

// addonLabel 生成附加项明细文案。
func addonLabel(name string, perUnit bool, quantity int64) string {
	if perUnit {
		return fmt.Sprintf("附加项 %s（× %d）", name, quantity)
	}
	return fmt.Sprintf("附加项 %s", name)
}

// mulAmount 做非负整数乘法，并在越过 2^53 前拒绝。
//
// 用「先除后比」而不是先乘再判：Go 的整数溢出静默回绕，
// 乘完再比较已经晚了。注意 maxAmountCents/0 的情形已由 a==0 分支排除。
func mulAmount(a, b int64) (int64, error) {
	if a < 0 || b < 0 {
		return 0, errs.Newf(errs.CodeCATPriceInvalid,
			"乘法因子不能为负：%d × %d", a, b)
	}
	if a == 0 || b == 0 {
		return 0, nil
	}
	if a > maxAmountCents || b > maxAmountCents || b > maxAmountCents/a {
		return 0, errs.Newf(errs.CodeCATPriceInvalid,
			"%d × %d 超出单笔金额上限 %d 分", a, b, maxAmountCents)
	}
	return a * b, nil
}

// addAmount 做非负整数加法并检查上限。
func addAmount(a, b int64) (int64, error) {
	if a < 0 || b < 0 {
		return 0, errs.Newf(errs.CodeCATPriceInvalid, "加法因子不能为负：%d + %d", a, b)
	}
	if a > maxAmountCents-b {
		return 0, errs.Newf(errs.CodeCATPriceInvalid,
			"%d + %d 超出单笔金额上限 %d 分", a, b, maxAmountCents)
	}
	return a + b, nil
}

// mulDivBp 计算 amount × bp / 10000（向下取整），全程不溢出。
//
// 不能直接先乘：amount 可达 2^53，乘以 10000 后远超 int64。
// 把 amount 拆成 q*10000 + r：q*bp <= 2^53，r*bp < 1e8，各自安全。
func mulDivBp(amount, bp int64) (int64, error) {
	if amount < 0 || bp < 0 || bp > bpFull {
		return 0, errs.Newf(errs.CodeCATPriceInvalid,
			"基点运算入参非法：amount=%d bp=%d", amount, bp)
	}
	q := amount / bpFull
	r := amount % bpFull
	hi, err := mulAmount(q, bp)
	if err != nil {
		return 0, err
	}
	lo, err := mulAmount(r, bp)
	if err != nil {
		return 0, err
	}
	// hi <= amount <= maxAmountCents，加上余数项不会越过上限。
	return hi + lo/bpFull, nil
}
