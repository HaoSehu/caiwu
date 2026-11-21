package services

// 本文件是 services 域的持久化与跨域能力契约。
//
// # 依赖倒置
//
// 域隔离硬规则禁止本包 import catalog / provisioning / billing / identity。
// 需要的数据一律在这里**定义接口**，由 `cmd/adapter` 用对方的仓储或
// sqlc 查询实现，装配层（`cmd/api`）负责注入。
//
// # fail-closed 的两层含义
//
//  1. 构造器拒绝 nil（见各 UseCase 的 New*）；
//  2. **可选能力**用 nil 显式表达「未接线」，并且每个能力都有明确的降级语义
//     （例如无 memberDiscounter 时报价按原价，无 couponDiscounter 时忽略券）。
//     这条边界写进接口注释，避免调用方以为 nil 等于「什么都行」。

import (
	"context"
	"time"
)

// ServiceRepository 是服务实例的读取契约。
//
// 语义要求（适配器必须遵守）：
//   - 无行时返回 `ErrServiceNotFound`，不要返回 `(nil, nil)`；
//   - `GetMany` 按 ID 批量取，**缺失的 ID 不出现在结果里**（不补零值）；
//   - 不做任何状态过滤：已终止的服务也要能查到（运营需要回溯）。
type ServiceRepository interface {
	// Get 按主键读服务实例。
	Get(ctx context.Context, id uint64) (*Service, error)
	// GetMany 批量读；返回顺序不保证，调用方按 ID 建索引。
	GetMany(ctx context.Context, ids []uint64) ([]Service, error)
}

// ServiceWriter 是服务实例的写契约（窄口子，只暴露本域需要的四个动作）。
//
// 为什么拆成独立接口而不是塞进 ServiceRepository：读契约被列表/详情/导出
// 等多个调用方共用，把写方法并进去会让「只想读」的装配也必须拿到写权限，
// 也让「谁会改这张表」无法从类型上回答。
type ServiceWriter interface {
	// UpdateBasic 改名称与备注。`remark` 为 nil 表示清空。
	UpdateBasic(ctx context.Context, id uint64, name string, remark *string, at time.Time) error
	// UpdateAutoRenew 开关自动续费。
	UpdateAutoRenew(ctx context.Context, id uint64, enabled bool, at time.Time) error
	// SetCustomHostname 写自定义主机名（hostname 必须非空）。
	SetCustomHostname(ctx context.Context, id uint64, hostname string, adminID uint64, adminName string, at time.Time) error
	// ClearCustomHostname 删除自定义主机名相关键。
	ClearCustomHostname(ctx context.Context, id uint64, at time.Time) error
}

// RuntimeReader 读服务的上游运行态与连接快照（provisioning 域实现）。
//
// 返回 `(nil, nil)` 表示「从未同步过」——这是正常状态，不是错误。
// 调用方必须渲染成 unknown/空，而不是 404 或 500。
type RuntimeReader interface {
	// ReadRuntime 返回运行态；无快照返回 (nil, nil)。
	ReadRuntime(ctx context.Context, serviceID uint64) (*RuntimeInfo, error)
	// ReadConnection 返回连接信息；无快照返回 (nil, nil)。
	//
	// 实现方**必须**只投影非密文字段：`secret_encrypted` 的任何形式
	// （密文、密文长度、解密失败原因）都不得进入返回值。
	ReadConnection(ctx context.Context, serviceID uint64) (*ConnectionInfo, error)
}

// ProductPricing 是商品定价读取（catalog 域实现）。
//
// `PricingCents` 的键是计费周期，值是**整数分单价**。
// 实现方解码 JSON 时若遇到小数必须报错：带小数的金额说明 ETL 没做
// 「元 → 分」转换，静默截断会直接算错钱。
type ProductPricing struct {
	ProductID    uint64
	Name         string
	ProductType  string
	PricingCents map[string]int64
	// Snapshot 是下单时要冻结的商品快照 JSON（金额同样必须是整数分）。
	Snapshot []byte
}

// ProductPricingReader 读商品定价（跨域只读）。
type ProductPricingReader interface {
	ReadPricing(ctx context.Context, productID uint64) (*ProductPricing, error)
}

// MemberDiscounter 计算会员等级折扣（identity/marketing 交叉能力）。
//
// 返回 **减免额（分）**，恒 >= 0 且 <= amountCents。
// 未分级 / 无折扣时返回 0 而不是错误：没有折扣是正常结果。
//
// **可选**：未接线时报价与下单都按原价，`member_discount_cents` 恒为 0。
type MemberDiscounter interface {
	MemberDiscount(ctx context.Context, userID, productID uint64, amountCents int64) (int64, error)
}

// Coupon 是优惠券模板的计算所需字段（金额一律整数分）。
type Coupon struct {
	ID                     uint64
	Code                   string
	DiscountType           string // fixed / percentage / override
	DiscountValueCents     int64
	DiscountPercentBp      *int32
	MinAmountCents         int64
	MaxDiscountAmountCents *int64
	FirstOrderOnly         bool
}

// CouponReader 读会员持有的某张券（含模板与可用性判定）。
//
// 返回的第二个值 ok=false 表示「券不可用」（不属于该用户 / 已使用 / 已过期
// / 模板停用）。实现方**不做减免计算**，只回答「能不能用、参数是什么」。
type CouponReader interface {
	ReadUsableCoupon(ctx context.Context, userID, userCouponID uint64) (*Coupon, bool, error)
}

// CouponDiscounter 计算券的减免额（billing 域的算法）。
//
// **可选**：未接线时，带 `user_coupon_id` 的请求一律 422
// （宁可拒绝，也不落一张「记了券但没减钱」的账单）。
type CouponDiscounter interface {
	// Discount 返回减免额（分）。`isFirstOrder` 供首单券判定。
	Discount(c *Coupon, amountCents int64, isFirstOrder bool) (int64, error)
}

// FirstOrderChecker 判定会员是否还有首单资格（billing 域实现）。
type FirstOrderChecker interface {
	IsFirstOrder(ctx context.Context, userID uint64) (bool, error)
}

// PlaceOrderInput 是一次续费下单的入参（金额已由本域算好）。
type PlaceOrderInput struct {
	UserID       uint64
	ProductID    uint64
	ServiceID    uint64
	Type         string // renew
	BillingCycle string
	Quantity     uint32
	// AmountCents 是**目录价**（未扣任何优惠）。
	AmountCents int64
	// MemberDiscountCents 会员等级减免。
	MemberDiscountCents int64
	// DiscountCents 券减免（已校验、已计算）。
	DiscountCents int64
	// CouponCode / UserCouponID 落账单快照，供对账与事后核销。
	CouponCode   *string
	UserCouponID *uint64
	// ProductSnapshot 下单时冻结的商品快照（JSON）。
	ProductSnapshot []byte
	// IdempotencyKey 资金写操作幂等键。
	IdempotencyKey string
}

// OrderPlacer 生成「订单 + 账单」并在同一事务内落库（billing 域实现）。
//
// 契约：
//   - 必须保证 `payable = amount - memberDiscount - discount` 且 payable >= 1；
//   - 同 `IdempotencyKey` + 同内容重放时返回首次结果（不重复建单）；
//   - 失败时不得留下半张单（订单与账单同生共死）。
type OrderPlacer interface {
	Place(ctx context.Context, in *PlaceOrderInput) (*RenewalOrder, error)
}

// Clock 是可注入时钟（测试固定时间，生产 time.Now）。
type Clock func() time.Time
