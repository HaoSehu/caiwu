package adapter

// services 域的续费下单桥接：把 billing 域的「订单+账单同事务」能力
// 适配成 `services.OrderPlacer`。
//
// # 为什么不用 billing.PlaceOrderService
//
// `PlaceOrderService.Place` 的入参是「单商品 + 调用方传入的 AmountCents」，
// 且它生成的订单/账单**不带 service_id**（`PlaceOrderInput` 没有该字段），
// 而续费账单必须挂到服务上——否则「这笔钱是为哪台机器续的」无从回答，
// 客服与自动化履约都找不到目标。
//
// 因此本适配器直接用 `BillingOrderRepo.Insert` / `BillingInvoiceRepo.Insert`
// （两者都已实现、已被测试、走同一份列集）在一个 `BillingTxRunner` 事务里
// 写两张单，并显式写入 `service_id`。
//
// # 幂等
//
// 复用 `finance_operations`（`BillingCreateIdempotency` 的实现路径）：
// scope 用 `billing.renew_service`，与下单建账单的 `billing.create_invoice`
// 分开——两个场景的客户端即使撞键也不会互相干扰。
//
// **幂等外壳在事务之外**（DOMAIN-MODEL §2.1.3）：事务内记录会随回滚消失。
//
// # 金额
//
// 域层已算好三个金额（目录价 / 会员减免 / 券减免），本适配器**不重算**，
// 只做最后一道恒等式校验：`payable = amount - member - discount` 且 `>= 1`。
// 校验失败是域层缺陷，按内部错误暴露（500）而不是静默改数。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/services"
)

// ServicesOrderPlacer 实现 `services.OrderPlacer`。
type ServicesOrderPlacer struct {
	orders   *BillingOrderRepo
	invoices *BillingInvoiceRepo
	tx       *BillingTxRunner
	guard    *BillingCreateIdempotency
	clock    func() time.Time
}

// NewServicesOrderPlacer 构造。
//
// 四个依赖全部必填：缺任一个都会让「订单与账单同生共死」这条不变量失效
// （缺 guard 则重复提交会重复建单，缺 tx 则可能只写一半）。
func NewServicesOrderPlacer(
	orders *BillingOrderRepo,
	invoices *BillingInvoiceRepo,
	tx *BillingTxRunner,
	guard *BillingCreateIdempotency,
	clock func() time.Time,
) (*ServicesOrderPlacer, error) {
	switch {
	case orders == nil:
		return nil, errors.New("adapter: BillingOrderRepo 不能为 nil（续费下单缺少订单写入）")
	case invoices == nil:
		return nil, errors.New("adapter: BillingInvoiceRepo 不能为 nil（续费下单缺少账单写入）")
	case tx == nil:
		return nil, errors.New("adapter: BillingTxRunner 不能为 nil（订单与账单必须同事务）")
	case guard == nil:
		return nil, errors.New("adapter: BillingCreateIdempotency 不能为 nil（续费是资金写操作，必须幂等）")
	}
	if clock == nil {
		clock = time.Now
	}
	return &ServicesOrderPlacer{
		orders:   orders,
		invoices: invoices,
		tx:       tx,
		guard:    guard,
		clock:    clock,
	}, nil
}

var _ services.OrderPlacer = (*ServicesOrderPlacer)(nil)

// Place 在同一事务内写订单与账单，返回账单视图。
//
// 流程（顺序不可换）：
//  1. 域层入参校验（金额恒等式）；
//  2. **事务外**占用幂等键 —— 重放直接返回首次结果；
//  3. 事务内写订单 + 账单；
//  4. 事务外记录成功结果（供重放）。
//
// 第 4 步失败**不回滚第 3 步**：单已经建好了，把结果记录失败当成整体失败
// 会让调用方重试并建出第二张单。这里返回错误让运维知道「有一笔单的幂等记录
// 缺失」，但业务事实保留（由 billing 的账单查询兜底）。
func (p *ServicesOrderPlacer) Place(ctx context.Context, in *services.PlaceOrderInput) (*services.RenewalOrder, error) {
	if in == nil {
		return nil, errors.New("adapter: 续费下单入参不能为 nil")
	}
	if err := validatePlaceInput(in); err != nil {
		return nil, err
	}
	if len(in.ProductSnapshot) == 0 {
		return nil, errors.New("adapter: 续费下单缺少商品快照（改价后历史订单无法还原）")
	}

	payload, err := marshalPlacePayload(in)
	if err != nil {
		return nil, err
	}
	token, replay, err := p.guard.Begin(ctx, in.IdempotencyKey, payload, in.UserID)
	if err != nil {
		return nil, err
	}
	if replay != nil {
		// 重放：用首次的账单 ID 回读账单，返回与首次完全一致的结果。
		return p.loadReplay(ctx, replay.InvoiceID)
	}

	now := p.clock()
	order, invoice, err := p.insertBoth(ctx, in, now)
	if err != nil {
		// 失败允许同键重试：把幂等记录标成 failed。
		if ferr := p.guard.Fail(ctx, token, err); ferr != nil {
			return nil, errors.Join(err, fmt.Errorf("adapter: 标记续费幂等失败: %w", ferr))
		}
		return nil, err
	}

	if serr := p.guard.Succeed(ctx, token, invoice.ID); serr != nil {
		// 见方法注释：单已建成，不回滚业务事实，但必须让调用方知道
		// 幂等记录不完整（重试会建出第二张单，需要人工介入）。
		return nil, fmt.Errorf(
			"adapter: 续费单 %d 已生成但幂等记录写入失败（重试会重复建单，请人工核对）: %w",
			invoice.ID, serr)
	}
	// order 只用于「订单已建成」的事实；对外视图完全由账单（资金真源）决定，
	// 因此不把 order 传进映射函数。
	_ = order
	return toRenewalOrder(invoice), nil
}

// insertBoth 在事务内写订单与账单。
func (p *ServicesOrderPlacer) insertBoth(
	ctx context.Context, in *services.PlaceOrderInput, now time.Time,
) (*billing.Order, *billing.Invoice, error) {
	order := &billing.Order{
		OrderNo:             newRenewOrderNo(now, in.UserID),
		UserID:              in.UserID,
		ProductID:           uint64Ptr(in.ProductID),
		Type:                in.Type,
		Status:              billing.OrderPending,
		Currency:            billing.CurrencyCNY,
		AmountCents:         in.AmountCents,
		DiscountCents:       in.DiscountCents,
		MemberDiscountCents: in.MemberDiscountCents,
		BillingCycle:        in.BillingCycle,
		Quantity:            in.Quantity,
		ServiceID:           uint64Ptr(in.ServiceID),
		ProductSnapshot:     in.ProductSnapshot,
		CreatedAt:           now,
	}
	if order.Quantity == 0 {
		order.Quantity = 1
	}

	payable := in.AmountCents - in.MemberDiscountCents - in.DiscountCents
	invoice := &billing.Invoice{
		InvoiceNo:           newRenewInvoiceNo(now, in.UserID),
		UserID:              in.UserID,
		ProductID:           uint64Ptr(in.ProductID),
		Type:                in.Type,
		Status:              billing.InvoiceUnpaid,
		Currency:            billing.CurrencyCNY,
		BillingCycle:        in.BillingCycle,
		Quantity:            order.Quantity,
		AmountCents:         in.AmountCents,
		DiscountCents:       in.DiscountCents,
		MemberDiscountCents: in.MemberDiscountCents,
		PayableCents:        payable,
		RequiresRefundState: billing.RefundStateNone,
		CreatedAt:           now,
		UpdatedAt:           now,
	}

	// 账单写 `servicesInsertInvoiceSQL` 而不是 `BillingInvoiceRepo.Insert`：
	// 后者不写 `service_id` 与 `config_snapshot`，而这两列是本域账单的必要条件
	// （见下方该 SQL 的注释）。
	err := p.tx.RunInTx(ctx, func(txCtx context.Context) error {
		orderID, oerr := p.orders.Insert(txCtx, order)
		if oerr != nil {
			return fmt.Errorf("adapter: 写入%s订单失败: %w", placeKindLabel(in.Type), oerr)
		}
		invoice.OrderID = &orderID
		invoiceID, ierr := p.insertInvoice(txCtx, invoice, in)
		if ierr != nil {
			return fmt.Errorf("adapter: 写入%s账单失败: %w", placeKindLabel(in.Type), ierr)
		}
		invoice.ID = invoiceID
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return order, invoice, nil
}

// servicesInsertInvoiceSQL 是 services 域专用的账单插入语句。
//
// 与 `BillingInvoiceRepo.Insert` 的两点差别，都是为了「账单必须能追到服务」：
//
//  1. 写 `service_id`——`billing.Invoice` 域模型没有该字段，通用 Insert 的
//     列集里也没有它。流量包与升降配的账单如果脱离 service_id，支付成功后的
//     履约钩子就找不到该对哪台机器执行动作。
//  2. 写 `config_snapshot`——把下单快照（含 `kind=traffic_package|host_upgrade`）
//     落在账单上。两类订单在库里同为 `type=upgrade`，没有 kind 就只能靠猜。
//
// 金额恒等式由域层算好后在此原样写入；`ck_invoice_amounts` 是最后一道兜底。
const servicesInsertInvoiceSQL = `
INSERT INTO billing_invoices (
  invoice_no, user_id, order_id, origin_invoice_id, product_id, service_id,
  type, status, currency, billing_cycle, quantity,
  amount_cents, discount_cents, member_discount_cents,
  payable_cents, paid_cents, refund_cents,
  config_snapshot, requires_refund, requires_refund_state,
  created_at, updated_at
) VALUES (?, ?, ?, NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, 0, 'none', ?, ?)`

// insertInvoice 写账单（含 service_id 与下单快照）。
func (p *ServicesOrderPlacer) insertInvoice(
	ctx context.Context, invoice *billing.Invoice, in *services.PlaceOrderInput,
) (uint64, error) {
	if invoice == nil || in == nil {
		return 0, errors.New("adapter: 账单与下单入参不能为 nil")
	}
	res, err := billingConn(ctx, p.invoices.db).ExecContext(ctx, servicesInsertInvoiceSQL,
		invoice.InvoiceNo,
		invoice.UserID,
		nullU64Arg(invoice.OrderID),
		nullU64Arg(invoice.ProductID),
		in.ServiceID,
		invoice.Type,
		string(invoice.Status),
		invoice.Currency,
		nullStringArg(billingOptionalString(invoice.BillingCycle)),
		invoice.Quantity,
		invoice.AmountCents,
		invoice.DiscountCents,
		invoice.MemberDiscountCents,
		invoice.PayableCents,
		nullJSONArg(json.RawMessage(in.ProductSnapshot)),
		invoice.CreatedAt,
		invoice.UpdatedAt,
	)
	if err != nil {
		if isDuplicateKey(err) {
			return 0, fmt.Errorf("账单号 %s 已存在（唯一键冲突）: %w", invoice.InvoiceNo, err)
		}
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("读取账单自增 ID 失败: %w", err)
	}
	if id <= 0 {
		return 0, fmt.Errorf("插入账单后得到非法自增 ID %d", id)
	}
	return uint64(id), nil
}

// placeKindLabel 返回下单类型的中文名（错误文案用）。
func placeKindLabel(kind string) string {
	switch kind {
	case "upgrade":
		return "流量包/升降配"
	case "renew":
		return "续费"
	default:
		return kind
	}
}

// loadReplay 用首次账单 ID 回读账单（重放路径）。
func (p *ServicesOrderPlacer) loadReplay(ctx context.Context, invoiceID uint64) (*services.RenewalOrder, error) {
	inv, err := p.invoices.Get(ctx, invoiceID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 重放时回读账单 %d 失败: %w", invoiceID, err)
	}
	return &services.RenewalOrder{
		InvoiceID:           inv.ID,
		InvoiceNo:           inv.InvoiceNo,
		OrderID:             inv.OrderID,
		Type:                inv.Type,
		Status:              string(inv.Status),
		Currency:            inv.Currency,
		AmountCents:         inv.AmountCents,
		DiscountCents:       inv.DiscountCents,
		MemberDiscountCents: inv.MemberDiscountCents,
		PayableCents:        inv.PayableCents,
		PaidCents:           inv.PaidCents,
		CreatedAt:           inv.CreatedAt,
	}, nil
}

// placeableTypes 是本适配器允许落单的 order/invoice 类型。
//
// 只放这两个：
//
//	renew   续费
//	upgrade 流量包与升降配（靠快照里的 kind 区分，见 traffic.go / upgrade.go）
//
// 其它类型（new / recharge / refund / manual）各有独立的落单路径，
// 走错入口会让 `billing_invoices.type` 与真实业务不符，事后对账无从判断。
var placeableTypes = map[string]bool{"renew": true, "upgrade": true}

// validatePlaceInput 做最后一道金额恒等式校验。
func validatePlaceInput(in *services.PlaceOrderInput) error {
	if in.UserID == 0 {
		return errors.New("adapter: 下单 userID 不能为 0")
	}
	if in.ServiceID == 0 {
		return errors.New("adapter: 下单 serviceID 不能为 0（账单必须能追到服务）")
	}
	if in.AmountCents <= 0 {
		return errors.New("adapter: 下单目录价必须大于 0")
	}
	if in.MemberDiscountCents < 0 || in.DiscountCents < 0 {
		return errors.New("adapter: 减免额不能为负")
	}
	payable := in.AmountCents - in.MemberDiscountCents - in.DiscountCents
	if payable <= 0 {
		// 0 元账单没有支付入口（BIL-DISC-2）。域层已挡过，这里是兜底：
		// 静默改成 1 分等于替用户改价，绝不允许。
		return fmt.Errorf(
			"adapter: 应付为 %d 分（必须至少 1 分）：目录价 %d - 会员 %d - 券 %d",
			payable, in.AmountCents, in.MemberDiscountCents, in.DiscountCents)
	}
	if !placeableTypes[in.Type] {
		return fmt.Errorf("adapter: 下单类型必须是 renew 或 upgrade，收到 %q", in.Type)
	}
	return nil
}

// marshalPlacePayload 构造幂等摘要用的载荷。
//
// 只放「决定这笔单内容」的字段。**不放时间戳**：同一次重试的时间必然不同，
// 放进去会让每次重试都被判定为「同键异内容」并 409。
func marshalPlacePayload(in *services.PlaceOrderInput) ([]byte, error) {
	// SnapshotDigest 而不是快照原文：快照可达数 KB，而幂等摘要只需要
	// 「是不是同一份内容」。**必须包含它**：同一服务、同 type=upgrade、
	// 同金额的两个不同档位（如运营把 500G 与 1T 都标成 50 元）否则会被
	// 判成「同键同内容」而直接重放，用户付一次钱只拿到第一个档位。
	payload := struct {
		UserID              uint64 `json:"user_id"`
		ServiceID           uint64 `json:"service_id"`
		ProductID           uint64 `json:"product_id"`
		Type                string `json:"type"`
		BillingCycle        string `json:"billing_cycle"`
		Quantity            uint32 `json:"quantity"`
		AmountCents         int64  `json:"amount_cents"`
		MemberDiscountCents int64  `json:"member_discount_cents"`
		DiscountCents       int64  `json:"discount_cents"`
		SnapshotDigest      string `json:"snapshot_digest"`
	}{
		UserID:              in.UserID,
		ServiceID:           in.ServiceID,
		ProductID:           in.ProductID,
		Type:                in.Type,
		BillingCycle:        in.BillingCycle,
		Quantity:            in.Quantity,
		AmountCents:         in.AmountCents,
		MemberDiscountCents: in.MemberDiscountCents,
		DiscountCents:       in.DiscountCents,
		SnapshotDigest:      snapshotDigest(in.ProductSnapshot),
	}
	return jsonMarshal(payload)
}

// toRenewalOrder 把 billing 的订单/账单折叠成域视图。
func toRenewalOrder(invoice *billing.Invoice) *services.RenewalOrder {
	return &services.RenewalOrder{
		InvoiceID:           invoice.ID,
		InvoiceNo:           invoice.InvoiceNo,
		OrderID:             invoice.OrderID,
		Type:                invoice.Type,
		Status:              string(invoice.Status),
		Currency:            invoice.Currency,
		AmountCents:         invoice.AmountCents,
		DiscountCents:       invoice.DiscountCents,
		MemberDiscountCents: invoice.MemberDiscountCents,
		PayableCents:        invoice.PayableCents,
		PaidCents:           invoice.PaidCents,
		CreatedAt:           invoice.CreatedAt,
	}
}

// uint64Ptr 取地址（nil 由调用方保证 0 不传）。
func uint64Ptr(v uint64) *uint64 {
	if v == 0 {
		return nil
	}
	out := v
	return &out
}

// newRenewOrderNo 生成续费订单号。
//
// 与 billing 域同格式（`OD` + 时间 + 8 位随机），但**不用 billing 的
// 私有函数**（newOrderNo 未导出，且包外无法调用）。格式一致保证运维能按
// 同一套规则检索；唯一键仍由 `uk_order_no` 兜底。
func newRenewOrderNo(now time.Time, userID uint64) string {
	return buildRenewNo("OD", now, userID)
}

// newRenewInvoiceNo 生成续费账单号。
func newRenewInvoiceNo(now time.Time, userID uint64) string {
	return buildRenewNo("IV", now, userID)
}

// renewNoTimeLayout 与 billing 域同格式（`OD/IV + yyyymmddHHMMSS + 8 位十六进制`）。
const renewNoTimeLayout = "20060102150405"

// buildRenewNo 生成单号。
//
// **复刻而非调用** billing 的实现：`billing.newOrderNo` / `newInvoiceNo` 均未导出，
// 包外无法调用。格式必须逐字一致（运维按前缀 + 时间检索），因此这里照抄
// 同一套算法；唯一键 `uk_order_no` / `uk_invoice_no` 仍是最终保证。
func buildRenewNo(prefix string, now time.Time, userID uint64) string {
	ts := now.UTC().Format(renewNoTimeLayout)
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 熵源故障时用纳秒补位：宁可重复被唯一键拒绝，也不产生可枚举单号。
		return fmt.Sprintf("%s%sU%013d", prefix, ts, now.Nanosecond())
	}
	mixed := uint64(b[0])<<24 | uint64(b[1])<<16 | uint64(b[2])<<8 | uint64(b[3])
	mixed ^= (userID % (1 << 32)) * 0x9E3779B1
	return prefix + ts + fmt.Sprintf("%08X", mixed%0x100000000)
}

// ── 首单判定 ───────────────────────────────────────────────────────────

// ServicesFirstOrderChecker 实现 `services.FirstOrderChecker`。
//
// 直读 `billing_orders`：只要有过已支付订单就不是首单
// （cancelled/refunded 不改变「买过」这个事实，与旧系统同口径）。
type ServicesFirstOrderChecker struct {
	q dbgenCourier
}

// dbgenCourier 是首单查询所需的窄接口。
//
// 用一个只含一个方法的接口而不是 `*dbgen.Queries`：这个适配器只需要
// 「数一数已付订单」，让它能依赖更小的表面，也便于单测注入。
type dbgenCourier interface {
	CountPaidOrdersByUser(ctx context.Context, userID uint64) (int64, error)
}

// NewServicesFirstOrderChecker 构造。
func NewServicesFirstOrderChecker(q dbgenCourier) (*ServicesFirstOrderChecker, error) {
	if q == nil {
		return nil, errors.New("adapter: 首单查询不能为 nil（首单券判定缺失）")
	}
	return &ServicesFirstOrderChecker{q: q}, nil
}

var _ services.FirstOrderChecker = (*ServicesFirstOrderChecker)(nil)

// IsFirstOrder 报告该用户是否还有首单资格。
func (c *ServicesFirstOrderChecker) IsFirstOrder(ctx context.Context, userID uint64) (bool, error) {
	if c == nil || c.q == nil {
		return false, errors.New("adapter: 首单查询未初始化")
	}
	n, err := c.q.CountPaidOrdersByUser(ctx, userID)
	if err != nil {
		return false, fmt.Errorf("adapter: 统计已支付订单失败: %w", err)
	}
	return n == 0, nil
}

// ── 券的读取与计算 ─────────────────────────────────────────────────────

// ServicesCouponBridge 实现 `services.CouponReader` 与 `services.CouponDiscounter`。
//
// 读取直连 `billing_user_coupons` + `billing_coupons`（复用 billing 侧已有的
// `getCouponForOrderSQL` 列集与可用性判定口径），计算委托
// `billing.CalculateDiscount`（唯一实现，与下单/续费共用）。
//
// # 为什么不再实现一遍「可用性判定」
//
// 券的可用性有 6 条（持券状态 / 占用 / 模板启用 / 软删 / 未到生效 / 已过期）。
// 两处各写一份必然漂移，而漂移的后果是「预览说能用、下单说不能用」。
// 这里复用 `BillingCouponResolver.Resolve` 的同一份 SQL 与同一组判据，
// 只是把返回形状换成 `services.Coupon`。
type ServicesCouponBridge struct {
	db  *sql.DB
	now func() time.Time
}

// NewServicesCouponBridge 构造；nil DB 直接拒绝（fail-closed）。
func NewServicesCouponBridge(db *sql.DB) (*ServicesCouponBridge, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（券读取必须能查库）")
	}
	return &ServicesCouponBridge{db: db, now: time.Now}, nil
}

var (
	_ services.CouponReader     = (*ServicesCouponBridge)(nil)
	_ services.CouponDiscounter = (*ServicesCouponBridge)(nil)
)

// ReadUsableCoupon 读会员持有的可用券。
//
// 第二个返回值为 false 表示「不可用」（不属于该用户 / 已使用 / 已过期 /
// 模板停用）。**不区分具体原因**：域层统一回 422「不可用或不属于当前用户」，
// 细分原因会让接口变成「查别人券是否合法」的探测面。
func (b *ServicesCouponBridge) ReadUsableCoupon(ctx context.Context, userID, userCouponID uint64) (*services.Coupon, bool, error) {
	if b == nil || b.db == nil {
		return nil, false, errors.New("adapter: 券桥接未初始化")
	}
	if userCouponID == 0 || userID == 0 {
		return nil, false, nil
	}

	var (
		status        int
		reservedUntil sql.NullTime
		couponID      uint64
		name          string
		code          string
		discountType  string
		valueCents    int64
		percentBp     sql.NullInt32
		minAmount     int64
		maxDiscount   sql.NullInt64
		firstOrder    bool
		couponStatus  int
		couponDeleted sql.NullTime
		startsAt      sql.NullTime
		expiresAt     sql.NullTime
	)
	err := billingConn(ctx, b.db).QueryRowContext(ctx, getCouponForOrderSQL, userCouponID, userID).Scan(
		&status, &reservedUntil, &couponID,
		&name, &code, &discountType, &valueCents, &percentBp,
		&minAmount, &maxDiscount, &firstOrder,
		&couponStatus, &couponDeleted, &startsAt, &expiresAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("adapter: 查询持券 %d 失败: %w", userCouponID, err)
	}

	// 判据与 BillingCouponResolver.Resolve 逐条对齐（注释见那里）。
	if status != 1 {
		return nil, false, nil
	}
	now := b.now()
	if reservedUntil.Valid && reservedUntil.Time.After(now) {
		return nil, false, nil
	}
	if couponStatus != 1 || couponDeleted.Valid {
		return nil, false, nil
	}
	if startsAt.Valid && now.Before(startsAt.Time) {
		return nil, false, nil
	}
	if expiresAt.Valid && !now.Before(expiresAt.Time) {
		return nil, false, nil
	}

	coupon := &services.Coupon{
		ID:                 couponID,
		Code:               code,
		DiscountType:       discountType,
		DiscountValueCents: valueCents,
		MinAmountCents:     minAmount,
		FirstOrderOnly:     firstOrder,
	}
	if percentBp.Valid {
		bp := percentBp.Int32
		coupon.DiscountPercentBp = &bp
	}
	if maxDiscount.Valid {
		v := maxDiscount.Int64
		coupon.MaxDiscountAmountCents = &v
	}
	// name 只作展示：域模型的 Coupon 不带该字段，扫描出来即弃。
	// 用显式 `_ = name` 而不是 `&struct{}{}` 占位，是为了让「这里读到但不使用」
	// 在 review 时可见（而不是看起来漏扫了一列）。
	_ = name
	return coupon, true, nil
}

// Discount 计算券减免（委托 billing 的唯一实现）。
func (b *ServicesCouponBridge) Discount(c *services.Coupon, amountCents int64, isFirstOrder bool) (int64, error) {
	if c == nil {
		return 0, errors.New("adapter: 券不能为 nil")
	}
	res, err := billing.CalculateDiscount(&billing.Coupon{
		ID:                     c.ID,
		Code:                   c.Code,
		DiscountType:           c.DiscountType,
		DiscountValueCents:     c.DiscountValueCents,
		DiscountPercentBp:      c.DiscountPercentBp,
		MinAmountCents:         c.MinAmountCents,
		MaxDiscountAmountCents: c.MaxDiscountAmountCents,
		FirstOrderOnly:         c.FirstOrderOnly,
	}, amountCents, isFirstOrder)
	if err != nil {
		return 0, err
	}
	// **券不适用必须拒绝，不静默按原价**：与 billing 下单（invoice_create.go）
	// 同口径。CalculateDiscount 用 Reason 表达「不满足门槛/首单/覆盖价高于原价」，
	// 此处若只取 DiscountCents 会把「券没用上」当成「减免 0 元但券有效」，
	// 用户以为用了券却按原价付款（SVC-MONEY-01）。
	if res.DiscountCents <= 0 {
		reason := res.Reason
		if reason == "" {
			reason = "该券对本次订单不适用"
		}
		return 0, errs.Newf(errs.CodePLTValidationFailed, "优惠券不可用：%s", reason).
			WithFields(errs.FieldError{Field: "user_coupon_id", Message: reason})
	}
	return res.DiscountCents, nil
}

// ── 会员等级折扣 ───────────────────────────────────────────────────────

// ServicesMemberDiscounter 实现 `services.MemberDiscounter`（会员 × 营销组折扣）。
//
// 数据源：`identity_users.member_level_id` + `identity_member_level_group_discounts`
// + `catalog_products.product_group_id` → `catalog_third_product_groups.second_product_group_id`
// → `catalog_second_product_groups.first_product_group_id`，
// 与营销组 `marketing_product_groups` 的关联由运营在后台配置。
//
// **本批不实现**：侦察确认「等级 × 营销组」的营销组归属链在 Go 侧没有任何读取
// 实现，而营销组本身（`catalog_product_group_items` / `marketing_product_groups`）
// 也没有对应的 sqlc 查询。强行实现只能靠猜哪张表是「营销组」。
//
// 因此本批注入 `nil`（域层按「无会员折扣」处理，`member_discount_cents` 恒为 0）。
// 见 coordinatorTodo：补齐营销组归属后实现本接口，域层无需改动。

// ── 小工具 ─────────────────────────────────────────────────────────────

// snapshotDigest 返回下单快照的 sha256（十六进制）。
func snapshotDigest(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// jsonMarshal 是 json.Marshal 的薄包装（统一错误文案）。
func jsonMarshal(v any) ([]byte, error) {
	buf, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("adapter: 序列化幂等载荷失败: %w", err)
	}
	return buf, nil
}
