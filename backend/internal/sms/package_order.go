package sms

// 资源包购买（`POST /api/v1/client/sms/packages/orders`，operationId
// `clientCreateSmsPackageOrder`）的用例层与**消费方接口**。
//
// # 这条链路分三段，本文件只做第一段的前半
//
//	① 下单建账单（billing）—— 本文件只定义 `PackageOrderPlacer` 并委托；
//	② 支付（billing / finance）—— 不在本文件；
//	③ 履约入包（billing 履约 → sms 新增资源包）—— 不在本文件。
//
// 购买的落点是**新增一条** `sms_resource_packs` 行（`source = 'purchase'`，
// `invoice_id` 填账单主键，唯一键 `uk_invoice` 保证「一张账单只入一个包」）。
// FEFO 是**消耗**侧的顺序（先到期先用），不是购买侧的逻辑；契约描述里的
// 「支付成功后按 FEFO 入包」指的是入包之后该包参与 FEFO 扣减，不是本端点
// 要在这里排期。
//
// # 为什么不直接调 billing
//
// 三条理由同时成立：
//
//  1. **域隔离**：sms 不得 import billing（`.golangci.yml` 的 depguard 会拦，
//     `cmd/` 除外）。跨域同步调用只能依赖倒置。
//  2. **金额来源不同**：billing 的 `InvoiceCreateService` 按 catalog 商品定价
//     （`ProductPricer` + `catalog_product_skus`），而资源包的售价在
//     `sms_package_skus.price_cents`（本域自持，000019_sms.up.sql 明确
//     「不借用商品 pricing」）。两者之间没有现成的商品映射，直接转调会让
//     billing 重新查一次 catalog 并按错误的货架定价。
//  3. **事务边界**：订单 + 账单 + 明细的同事务写入是 billing 的职责，
//     不该由 sms 持有，也不该让 sms 决定重放语义。
//
// 因此走依赖倒置：sms 定义消费方接口 `PackageOrderPlacer`，由 `cmd/adapter`
// 实现、装配层注入。**未注入时端点返回 501，绝不伪造一张账单**——
// 伪造的代价是客户端拿到一个不存在的 `invoice_id` 去支付：支付链路以
// 「账单不存在」失败，而用户已经被告知「下单成功」。
//
// 已就位的可复用件（实现 `PackageOrderPlacer` 时应当复用，不要另建一套）：
// `billing.InvoiceCreateService.Create`（服务层已接线，`POST
// /client/billing/invoices` 也已挂到 `apiRoutes`），它自带的
// `CreateIdempotency` 守卫满足本接口的第 2 条语义。缺的只是「sms SKU →
// 账单明细」的映射：要么在 catalog 为每个资源包规格建对应商品并在此校验
// 价格一致，要么给 billing 增加一条按「显式金额 + 描述」建账的入口（后者
// 属于 billing 的契约变更，需先走 openapi.yaml）。
//
// # 本文件做了哪些校验（都在判「能力是否接入」之前完成）
//
//  1. `Idempotency-Key` 格式（`^[A-Za-z0-9_-]{16,128}$`，API-DESIGN §1.5，
//     与 `internal/platform/idempotency.ValidateKey` 同一真源）；
//  2. `quantity` 在 1..100（契约）；
//  3. `sku_id` 是正整数——**严格解析**，见 `parsePackageOrderSKUID`；
//  4. SKU 存在**且上架**（`ListCatalog` 只返回 `status = 1` 的规格）；
//  5. 服务端计算金额 `quantity × price_cents`（int64 分，含溢出检查）。
//
// **参数错误优先于 501**：客户端应先看到「你的参数错了」，而不是
// 「能力没接入」——后者会让人误以为参数改对就能用。
//
// # 幂等的归属
//
// 本文件只校验键的**格式**，不落幂等记录。真正的幂等由 billing 下单链路
// 承担（它按同一个键 + 请求摘要判重放/冲突，见 `internal/platform/idempotency`
// 的语义表）。sms 侧再记一份只会制造「两个记录不一致时听谁的」问题，
// 而且 sms 侧没有可重放的业务结果（账单是 billing 的产物）。
//
// # 条数与金额是两套量纲
//
// `PackageSKU.Messages` 是条数，`PackageSKU.PriceCents` 是每份售价（分），
// 订单金额 = 份数 × 每份售价。**不要**把条数乘进金额，也不要在这里做
// 任何条数与分的换算——那是产品定价，不是本域能推导的。

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/idempotency"
)

// 购买数量的边界（契约 `clientCreateSmsPackageOrder` 的 quantity：
// minimum 1 / maximum 100）。
//
// 上限是契约里写死的：它同时是「单笔订单金额的上界」与「单次入包条数的
// 上界」，放宽它属于契约变更，必须先在 openapi.yaml 改。
const (
	minPackageOrderQuantity int64 = 1
	maxPackageOrderQuantity int64 = 100
)

// ErrPackageOrderNotWired 表示「购买资源包的下单链路未接入」。
//
// 服务的 `Create` 在参数全部合法后返回带 501 码的 `*errs.Error`，
// 并把本哨兵挂为 cause：装配层与测试可以用 `errors.Is` 判断
// 「这次失败是因为缺能力，而不是参数错」，不必解析中文 detail。
//
// 不用一个 nil 接口字段隐式表达：nil 只能说明「没注入」，无法在错误链里
// 被上层的统一错误出口识别（那会让 501 退化成 500）。
var ErrPackageOrderNotWired = errors.New("sms: 购买资源包的下单链路未接入")

// packageOrderNotWiredDetail 是 501 的对外说明。
//
// 必须写清「缺哪一环」与「解除条件」：这条 detail 会被会员、前端与运维
// 同时读到，含糊的「暂不支持」只会换来工单。它同时明确「本请求未做任何
// 修改」，避免客户端误判为「可能已经下单、只是响应失败」而重复提交。
const packageOrderNotWiredDetail = "购买资源包尚未接入：本部署未注入 PackageOrderPlacer。" +
	"资源包售价在 sms_package_skus.price_cents（本域自持），而 billing 的 " +
	"InvoiceCreateService 按 catalog 商品定价，两者之间还没有「sms 规格 → 商品」映射，" +
	"sms 域也没有订单意图表（sms_package_orders）可落单；本请求未做任何修改。" +
	"解除条件：① 由 cmd/adapter 实现并注入 sms.PackageOrderPlacer（复用 " +
	"billing.InvoiceCreateService.Create 的幂等与同事务语义）；" +
	"② 或在 catalog 为每个资源包规格建对应商品并校验价格一致。"

// ─────────────────────────────────────────────────────────────
// 输入与输出
// ─────────────────────────────────────────────────────────────

// PackageOrderInput 是购买资源包的领域入参（已从 HTTP 形状解开）。
//
// `UserCouponID` 是**已解析**的正整数指针：null 与空串的区分在 HTTP 层做
// （空串 422，见 `parseOptionalPackageOrderCouponID`），服务层只接受
// 「没有券」或「一张具体的券」两种状态。
//
// `IdempotencyKey` 来自请求头而不是 body（契约把它声明为 header 参数），
// 但它是这笔下单的**必填业务入参**，因此并进 input 而不是散成第四个参数
// （与 `TestSendInput.IdempotencyKey` 同一形状）。
type PackageOrderInput struct {
	// SKUID 是契约里的字符串 ID（十进制），服务层负责严格解析。
	SKUID string
	// Quantity 是购买份数（1..100），不是条数。
	Quantity int64
	// UserCouponID 为 nil 表示不使用优惠券；非 nil 必须是正整数。
	UserCouponID *uint64
	// IdempotencyKey 是资金类写操作的幂等键（契约必填）。
	IdempotencyKey string
}

// PackageOrderRequest 是交给 `PackageOrderPlacer` 的**只读快照**。
//
// 带上 SKU 全量字段（而不是只给 ID）的理由：billing 侧要写账单明细的
// 描述与金额，若让它再查一次 sms 货架，两个域就会对「下单瞬间的售价」
// 产生两种读法——价格快照必须在**同一时刻、同一处**确定。
//
// `AmountCents` 是服务端算出的总额（分），**不来自客户端**：契约的请求体
// 里没有金额字段，任何信任客户端金额的实现都会被改价攻击。
type PackageOrderRequest struct {
	UserID uint64
	// SKU 是下单瞬间的货架快照（含 Code / Name / Messages / PriceCents /
	// ValidityDays）。实现方不得把它当成本单价透出给会员端。
	SKU PackageSKU
	// Quantity 是份数（不是条数）。
	Quantity int64
	// AmountCents = Quantity × SKU.PriceCents（分），已做溢出检查。
	AmountCents int64
	// UserCouponID 为 nil 表示不使用券；否则由 billing 侧校验归属与可用性。
	UserCouponID *uint64
	// IdempotencyKey 必须原样交给 billing 的幂等守卫，不得改写或加前缀——
	// 改写过就与客户端重试时带的键不是同一个，幂等立即失效。
	IdempotencyKey string
}

// PackageOrderInvoiceItem 是账单明细行（对应契约 schema `InvoiceItem`）。
type PackageOrderInvoiceItem struct {
	Description string
	AmountCents int64
	ProductID   *uint64
	ServiceID   *uint64
}

// PackageOrderInvoice 是「已建单」的领域视图（对应契约 schema `Invoice`）。
//
// **刻意只含契约声明的字段**：billing 域的 `Invoice` 还有 user_id、refund_cents、
// fulfillment_pending、requires_refund 等字段，它们不在本端点的契约里；
// 领域模型不带，DTO 就不可能顺手透出（同 `ResourcePack` 不带 unit_price_cents
// 的理由）。
//
// `Type` / `Status` 用契约枚举的字符串值（`InvoiceType` / `InvoiceStatus`），
// 由 placer 填；此处不做二次枚举校验——枚举真源在 openapi.yaml，重写一份
// switch 只会漂移。
type PackageOrderInvoice struct {
	ID        uint64
	InvoiceNo string
	// Type 取值见契约 InvoiceType：new / renew / recharge / upgrade /
	// deduction / refund / referral_credit / manual。
	Type string
	// Status 取值见契约 InvoiceStatus：unpaid / paid / partially_paid /
	// cancelled / refunded。
	Status   string
	Currency string
	// AmountCents 是**目录价**；PayableCents 是**应付**（已扣优惠）。
	// 恒等式（由 billing 保证）：Payable = Amount − Discount − MemberDiscount。
	AmountCents         int64
	DiscountCents       int64
	MemberDiscountCents int64
	PayableCents        int64
	PaidCents           int64
	// OrderID 是 billing 订单主键（账单可无订单，故可空）。
	OrderID *uint64
	Items   []PackageOrderInvoiceItem
	DueAt   *time.Time
	PaidAt  *time.Time
	// CreatedAt 必填（契约 required）；零值视为实现违约。
	CreatedAt time.Time
}

// PackageOrderPlacer 是 **sms 域定义的消费方接口**，由 `cmd/adapter` 实现。
//
// # 实现方必须保证的语义
//
//  1. **同事务**写订单 + 账单 + 明细（billing 的 `InvoiceCreateService` 已如此），
//     返回的账单必须已持久化，`ID` 非 0；
//  2. **幂等**：以 `in.IdempotencyKey` + 请求摘要判重放/冲突。重放时返回
//     首次创建的同一张账单（不得新建第二张），冲突（同键不同内容）返回 409；
//  3. **不在本接口里发资源包**：入包发生在支付成功后的履约环节，
//     由 `sms_resource_packs.invoice_id` 唯一键保证不重复入包；
//  4. 错误必须可被 `errs.As` 识别（返回 `*errs.Error`），否则统一错误出口
//     会把它归一成 500，把「券不可用」这类业务错误伪装成服务端故障；
//  5. `in.UserCouponID` 非 nil 时必须校验券的归属与可用性；**本部署若未接
//     券能力，应明确拒绝（422）而不是忽略它**——静默不使用券等于偷走用户
//     的优惠。
//
// 实现方**不得**把 `SKU` 的成本口径（任何折算单价）写进账单明细描述。
type PackageOrderPlacer interface {
	// PlacePackageOrder 建单并返回账单。
	//
	// 第二个返回值 `replayed` 必须如实填写：
	//
	//	true  → 本键是重放，返回的是**首次**建出的账单，本次没有新建资源；
	//	false → 本次真的建了账单。
	//
	// handler 用它决定 201（新建）还是 200 + `Idempotent-Replay: true`（重放）。
	// 填错方向的两个后果都不轻：重放报 201 会让客户端以为多了一张账单并
	// 重复触发「去支付」；首次建单报 200 会让客户端漏掉「创建成功」的分支。
	PlacePackageOrder(ctx context.Context, in PackageOrderRequest) (*PackageOrderInvoice, bool, error)
}

// ─────────────────────────────────────────────────────────────
// 服务
// ─────────────────────────────────────────────────────────────

// PackageOrderService 是购买资源包的用例层。
//
// 与只读的 `PackageService` 分开：只读服务只需要「能读货架」，本服务还要
// 一个跨域的下单能力。合在一起会让「只想读列表」的装配也必须构造
// placer，或者让 placer 缺失连带关掉三条只读端点。
//
// 零值不可用；必须以 `NewPackageOrderService` 构造。
type PackageOrderService struct {
	packs  ResourcePackRepository
	placer PackageOrderPlacer
}

// NewPackageOrderService 构造服务。
//
// **fail-closed 只针对 `packs`**：它是「校验 SKU 存在且可售」的唯一来源，
// 缺失时任何下单请求都无法正确校验，属于装配错误，必须在启动阶段暴露。
//
// `placer` **允许为 nil**，语义是「本部署没有下单链路」——此时所有参数
// 合法的请求得到 501（见 `ErrPackageOrderNotWired`）。这不是静默降级：
// 501 是显式能力缺失，与 500（故障）、422（参数错）都不同。
func NewPackageOrderService(packs ResourcePackRepository, placer PackageOrderPlacer) (*PackageOrderService, error) {
	if packs == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"sms: PackageOrderService 需要 ResourcePackRepository（无法校验 SKU 与售价）")
	}
	return &PackageOrderService{packs: packs, placer: placer}, nil
}

// Create 校验并委托一笔资源包购买。
//
// 顺序（便宜的先做，且**参数校验全部先于 501**）：
//
//	身份 → 幂等键 → 数量 → SKU ID → SKU 存在且上架 → 金额 → 能力是否接入 → 委托
//
// 第二个返回值 `replayed` 由 placer 给出，语义见 `PackageOrderPlacer`。
// 本方法不写任何表。
func (s *PackageOrderService) Create(ctx context.Context, userID uint64, in PackageOrderInput) (invoice *PackageOrderInvoice, replayed bool, err error) {
	if s == nil || s.packs == nil {
		return nil, false, errs.New(errs.CodePLTInternal,
			"sms: 购买资源包服务未初始化（请用 NewPackageOrderService 构造）")
	}
	if userID == 0 {
		// 0 在服务层是「系统」身份，会命中平台预留行；会员端不可能是 0。
		return nil, false, errs.New(errs.CodePLTValidationFailed, "用户 ID 不能为 0").
			WithFields(errs.FieldError{Field: "user_id", Message: "必须是正整数"})
	}
	if verr := idempotency.ValidateKey(strings.TrimSpace(in.IdempotencyKey)); verr != nil {
		return nil, false, verr
	}

	quantity, verr := validatePackageOrderQuantity(in.Quantity)
	if verr != nil {
		return nil, false, verr
	}
	skuID, verr := parsePackageOrderSKUID(in.SKUID)
	if verr != nil {
		return nil, false, verr
	}

	sku, verr := s.findSellableSKU(ctx, skuID)
	if verr != nil {
		return nil, false, verr
	}
	if sku == nil {
		// 「不存在」与「已下架」共用同一个 422：货架是对外公开的，不存在
		// 枚举风险；区分两者反而让下架商品的主键泄露「它曾经存在」。
		return nil, false, errs.Newf(errs.CodePLTValidationFailed,
			"资源包规格 %d 不存在或已下架", skuID).
			WithFields(errs.FieldError{Field: "sku_id", Message: "不存在或已下架"})
	}

	amountCents, verr := packageOrderAmountCents(sku.PriceCents, quantity)
	if verr != nil {
		return nil, false, verr
	}

	// 参数全部合法，才判「能力是否接入」。反过来会让参数错误被 501 掩盖。
	if s.placer == nil {
		return nil, false, errs.New(errs.CodePLTNotImplemented, packageOrderNotWiredDetail).
			WithCause(ErrPackageOrderNotWired)
	}

	invoice, replayed, perr := s.placer.PlacePackageOrder(ctx, PackageOrderRequest{
		UserID:         userID,
		SKU:            *sku,
		Quantity:       quantity,
		AmountCents:    amountCents,
		UserCouponID:   in.UserCouponID,
		IdempotencyKey: strings.TrimSpace(in.IdempotencyKey),
	})
	if perr != nil {
		// 包一层只为在日志里标出「这是委托阶段失败」；`errs.As` 会沿错误链
		// 取回 placer 的原始业务码，状态码不被改写。
		return nil, false, fmt.Errorf("sms: 委托 billing 下单失败: %w", perr)
	}
	if invoice == nil {
		return nil, false, fmt.Errorf("sms: PackageOrderPlacer 返回空账单（实现违约）")
	}
	if invoice.ID == 0 {
		return nil, false, fmt.Errorf("sms: PackageOrderPlacer 返回的账单 ID 为 0（实现违约）")
	}
	if invoice.CreatedAt.IsZero() {
		return nil, false, fmt.Errorf("sms: PackageOrderPlacer 返回的账单缺少 created_at（实现违约）")
	}
	return invoice, replayed, nil
}

// findSellableSKU 在**上架**规格里按主键查找；找不到返回 (nil, nil)。
//
// 用 `ListCatalog` 而不是新增一个「按 ID 取上架 SKU」的仓储方法：
//   - 该查询已经存在且只返回 `status = 1`，语义正好是「可售」；
//   - 货架规模是个位数到几十（`sms_package.sql` 已注明不分页），
//     每次下单读一遍的代价可以忽略；
//   - 不新增 adapter 方法，协调者只需注入 `PackageOrderPlacer` 就能让整条
//     链路可用（少一个必改点）。
//
// 若将来货架规模显著变大，应换成按 ID 命中 `idx_status_sort` 的单行查询，
// 而不是继续在这里全量扫。
//
// 返回 (nil, nil) 而不是哨兵：调用方要区分「没找到」（422）与「查询失败」
// （500），用两个返回值比用一个哨兵再 `errors.Is` 更不容易写错。
func (s *PackageOrderService) findSellableSKU(ctx context.Context, skuID uint64) (*PackageSKU, error) {
	items, err := s.packs.ListCatalog(ctx)
	if err != nil {
		return nil, fmt.Errorf("sms: 查询资源包货架失败: %w", err)
	}
	for i := range items {
		if items[i].ID == skuID {
			return &items[i], nil
		}
	}
	return nil, nil
}

// validatePackageOrderQuantity 校验份数范围（契约 1..100）。
func validatePackageOrderQuantity(q int64) (int64, error) {
	if q < minPackageOrderQuantity || q > maxPackageOrderQuantity {
		return 0, errs.Newf(errs.CodePLTValidationFailed,
			"quantity 必须在 %d..%d 之间，实际 %d",
			minPackageOrderQuantity, maxPackageOrderQuantity, q).
			WithFields(errs.FieldError{
				Field:   "quantity",
				Message: fmt.Sprintf("取值范围 %d..%d", minPackageOrderQuantity, maxPackageOrderQuantity),
			})
	}
	return q, nil
}

// parsePackageOrderSKUID 严格解析 sku_id（十进制正整数）。
//
// **不复用 `parsePositiveID`**：后者用 `fmt.Sscanf("%d")`，它会把
// `"5abc"` 读成 5 并返回成功（`%d` 在非数字处停止但不报错）。对列表筛选
// 这类只读场景那是宽松而不是错误，但对**资金链路**的入参，
// 「静默截断成另一个 SKU」意味着按错误的价格下单。因此这里用
// `strconv.ParseUint` 整串解析。
func parsePackageOrderSKUID(raw string) (uint64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errs.New(errs.CodePLTValidationFailed, "sku_id 必填").
			WithFields(errs.FieldError{Field: "sku_id", Message: "必填"})
	}
	id, err := strconv.ParseUint(s, 10, 64)
	if err != nil || id == 0 {
		return 0, errs.Newf(errs.CodePLTValidationFailed, "sku_id 必须是正整数：%q", s).
			WithFields(errs.FieldError{Field: "sku_id", Message: "必须是正整数"})
	}
	return id, nil
}

// packageOrderAmountCents 计算订单金额（分）= 每份售价 × 份数。
//
// 三条防线：
//   - 售价为负：库有 `ck_sku_price_nonneg`，出现即数据异常 → 500；
//   - 份数非正：调用方已校验，这里是「实现违约」的兜底 → 500；
//   - 溢出：先比较再相乘，避免 `int64` 回绕成负数（负数金额会让
//     billing 侧把退款方向的企业逻辑套进来，是最坏的一类静默错误）。
//
// 返回裸 `error`（不是 `*errs.Error`）：这些都不是客户端能修正的问题，
// 由统一出口归一为 500 并只把原因写进日志。
func packageOrderAmountCents(unitPriceCents, quantity int64) (int64, error) {
	if unitPriceCents < 0 {
		return 0, fmt.Errorf("sms: 资源包规格售价为负：%d 分，数据或仓储适配器异常", unitPriceCents)
	}
	if quantity <= 0 {
		return 0, fmt.Errorf("sms: 下单份数非正：%d（调用方应已校验）", quantity)
	}
	if unitPriceCents > math.MaxInt64/quantity {
		return 0, fmt.Errorf("sms: 资源包订单金额溢出：单价 %d 分 × 份数 %d", unitPriceCents, quantity)
	}
	return unitPriceCents * quantity, nil
}
