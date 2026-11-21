package billing

// 优惠券：券模板（`billing_coupons`）与用户持券（`billing_user_coupons`）的领域模型。
//
// # 契约字段 ↔ 列名对照（**必读**）
//
// | 契约字段                | 落库列                                     |
// |------------------------|-------------------------------------------|
// | `scope`                | **无列**（读时按 `product_ids` 反推；见 `CouponScope`）|
// | `scope_ids`            | `product_ids`（仅 `scope='product'` 时）    |
// | `discount_type`        | `discount_type`：契约 fixed/percent ↔ 库 fixed/percentage |
// | `value`                | fixed → `discount_value_cents`；percent → `discount_percent_bp`（万分比）|
// | `min_amount_cents`     | `min_amount_cents`                        |
// | `max_discount_cents`   | `max_discount_amount_cents`               |
// | `claim_limit_per_user` | **无列**（`uk_coupon_user` 恒为每人一张）    |
// | `total_quantity`       | `total_usage_limit`                       |
// | `valid_from` / `valid_to` | `starts_at` / `expires_at`             |
// | `high_value`           | **无列**（派生：fixed/override 且面额 > 100000 分）|
// | `status`               | `status`（0/1）+ 时间窗派生四态             |
//
// **`discount_scope` 与契约 `scope` 同名不同义**：前者是优惠**阶段**
// （first_month/recurring/renew，000010 的列），后者是优惠**适用范围**
// （all/product_group/marketing_group/product）。本文件只在需要写
// `discount_scope` 的地方写 `first_month`（沿用旧系统「券作用于首月」的默认值），
// 绝不把 `scope` 赋给它。

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ─────────────────────────────────────────────────────────────
// 枚举与派生状态
// ─────────────────────────────────────────────────────────────

// CouponScope 是券的**适用范围**（契约 `Coupon.scope`）。
//
// 落库没有对应列：本批只在「product」时把 `scope_ids` 写进
// `billing_coupons.product_ids`；回读按「product_ids 非空 → product，
// 否则 all」反推。`marketing_group` / `product_group` 需要额外的分组关联表，
// 因此**创建/更新时拒绝**（见 `Persistable`），已列入 coordinatorTodo。
type CouponScope string

const (
	// CouponScopeAll 全部商品可用。
	CouponScopeAll CouponScope = "all"
	// CouponScopeProductGroup 指定商品分组可用（**本批不可落库**）。
	CouponScopeProductGroup CouponScope = "product_group"
	// CouponScopeMarketingGroup 指定营销分组可用（**本批不可落库**）。
	CouponScopeMarketingGroup CouponScope = "marketing_group"
	// CouponScopeProduct 指定商品可用（落 `product_ids`）。
	CouponScopeProduct CouponScope = "product"
)

// Valid 报告取值范围。
func (s CouponScope) Valid() bool {
	switch s {
	case CouponScopeAll, CouponScopeProductGroup, CouponScopeMarketingGroup, CouponScopeProduct:
		return true
	}
	return false
}

// Persistable 报告该 scope 在当前 schema 下能否完整落库。
//
// `all` 无附加数据；`product` 有 `product_ids` 列。另外两种需要分组关联表，
// 创建/更新时拒绝而不是静默降级成 all —— 静默降级会让运营以为券只对
// 某个分组生效，实际全站可用，是**多发优惠**这类直接资金损失。
func (s CouponScope) Persistable() bool {
	return s == CouponScopeAll || s == CouponScopeProduct
}

// CouponStatus 是券模板的四态展示状态（契约 `Coupon.status`）。
//
// **派生而非落库**：库只有 `status TINYINT(0/1)` + 时间窗。派生顺序
// 与旧系统 `resolveAdminDisplayStatus` 一致：停用 → 未开始 → 已过期 → 生效中。
// `draft` 无列可承载，因此本批**永不产生**（创建即 active/paused），
// 但保留在枚举里以对齐契约（读取时不会出现，筛选时会得到空集）。
type CouponStatus string

const (
	// CouponStatusDraft 草稿（无列承载，本批不产生）。
	CouponStatusDraft CouponStatus = "draft"
	// CouponStatusActive 生效中。
	CouponStatusActive CouponStatus = "active"
	// CouponStatusPaused 已停用。
	CouponStatusPaused CouponStatus = "paused"
	// CouponStatusExpired 已过期。
	CouponStatusExpired CouponStatus = "expired"
)

// Valid 报告取值范围。
func (s CouponStatus) Valid() bool {
	switch s {
	case CouponStatusDraft, CouponStatusActive, CouponStatusPaused, CouponStatusExpired:
		return true
	}
	return false
}

// DeriveCouponStatus 把库里的 `status` 与时间窗折叠成四态。
//
// **派生口径的唯一定义**：SQL 的 `mode` 谓词（`db/queries/billing/coupons.sql`）
// 必须与此逐条一致，否则「筛选 active 却看到 expired 的券」。
func DeriveCouponStatus(dbStatus int8, startsAt, expiresAt *time.Time, now time.Time) CouponStatus {
	if dbStatus != 1 {
		return CouponStatusPaused
	}
	if startsAt != nil && startsAt.After(now) {
		return CouponStatusDraft // 未到生效时间：契约没有 pending，最接近的是 draft
	}
	if expiresAt != nil && expiresAt.Before(now) {
		return CouponStatusExpired
	}
	return CouponStatusActive
}

// UserCouponStatus 是用户持券的三态（契约 `UserCoupon.status`）。
type UserCouponStatus string

const (
	// UserCouponAvailable 可用。
	UserCouponAvailable UserCouponStatus = "available"
	// UserCouponUsed 已使用。
	UserCouponUsed UserCouponStatus = "used"
	// UserCouponExpired 已失效（已回收，或券已停用/未开始/过期）。
	UserCouponExpired UserCouponStatus = "expired"
)

// Valid 报告取值范围。
func (s UserCouponStatus) Valid() bool {
	switch s {
	case UserCouponAvailable, UserCouponUsed, UserCouponExpired:
		return true
	}
	return false
}

// 用户持券的库内状态值（000010 `ck_user_coupon_status`）。
const (
	userCouponOwned   int8 = 1
	userCouponUsed    int8 = 2
	userCouponRevoked int8 = 3
)

// DeriveUserCouponStatus 把持券行与券模板折叠成三态。
//
// 与 `DeriveCouponStatus` 同构，且必须与 SQL 的 `mode` 谓词逐条一致。
// 注意 `used` 优先：已核销的券即使模板后来停用，也继续显示「已使用」。
func DeriveUserCouponStatus(userStatus int8, couponStatus int8, startsAt, expiresAt *time.Time, now time.Time) UserCouponStatus {
	if userStatus == userCouponUsed {
		return UserCouponUsed
	}
	if userStatus == userCouponRevoked {
		return UserCouponExpired
	}
	// userStatus == userCouponOwned
	if couponStatus != 1 {
		return UserCouponExpired
	}
	if startsAt != nil && startsAt.After(now) {
		return UserCouponExpired
	}
	if expiresAt != nil && expiresAt.Before(now) {
		return UserCouponExpired
	}
	return UserCouponAvailable
}

// ─────────────────────────────────────────────────────────────
// 金额换算的常量
// ─────────────────────────────────────────────────────────────

// percentBasis 是「万分比」的分母：契约 `value` 在 percent 下是 9000 = 9 折。
const percentBasis = 10000

// couponHighValueThresholdCents 是高价值券的面额阈值（契约 `high_value`）。
//
// 与旧系统 `CouponService::HIGH_VALUE_GRANT_THRESHOLD = 1000.0`（元）同值：
// 1000 元 = 100000 分。落在服务层而不是 DTO：它决定是否需要审计留痕。
const couponHighValueThresholdCents int64 = 100_000

// ─────────────────────────────────────────────────────────────
// 领域模型
// ─────────────────────────────────────────────────────────────

// CouponTemplate 是券模板的领域视图（不打库的 `billing_coupons` 原始行）。
//
// 字段命名对齐**契约**（scope/discount_type/value…），适配器负责列名翻译，
// 服务层与 handler 只见这一套名字。金额一律 int64 分。
type CouponTemplate struct {
	ID   uint64
	Code string
	Name string
	// DistributionType 取 public / private（库列，不对外暴露；领取资格判定用）。
	DistributionType string
	// Scope 是适用范围；ProductIDs 仅在 scope='product' 时有意义。
	Scope      CouponScope
	ProductIDs []uint64
	// RequiresProductIDs 是领取前置：须持有任一指定产品的运行中服务。
	RequiresProductIDs []uint64
	// OnlyOldClient 表示仅限已有成交订单的用户领取。
	OnlyOldClient bool

	// DiscountType 取 fixed / percentage / override（库值域）。
	//
	// 契约只有 fixed/percent：DTO 层把 percent 翻成 `percentage`。
	// `override`（覆盖价）不在本批契约内，**创建/更新不接受**，但读取保留
	// 原值——库里的历史 override 券不能因为契约缺一个枚举就显示成 fixed。
	DiscountType       string
	DiscountValueCents int64
	// DiscountPercentBp 是 percentage 的万分比折扣率（9000 = 9 折）。
	DiscountPercentBp *int32

	MinAmountCents         int64
	MaxDiscountAmountCents *int64

	// TotalUsageLimit 是领取总量上限（契约 total_quantity）；nil = 不限。
	TotalUsageLimit *int32
	// PerUserLimit 是「同一用户核销次数」上限（**不是领取张数**）。
	PerUserLimit *int32

	// DBStatus 是库里的 0/1；对外状态由 Status() 派生。
	DBStatus  int8
	StartsAt  *time.Time
	ExpiresAt *time.Time
	CreatedAt time.Time

	// ClaimedCount / UsedCount 是读时聚合（非库列）。
	ClaimedCount int64
	UsedCount    int64
}

// Status 派生四态。
func (c *CouponTemplate) Status(now time.Time) CouponStatus {
	return DeriveCouponStatus(c.DBStatus, c.StartsAt, c.ExpiresAt, now)
}

// HighValue 报告该券是否属于「高价值」。
//
// 派生规则：面额型券（fixed/override）的减免额超过 10 万分会触发额外审计。
// percentage 券不按折扣率判高价值——同样 9 折，对 100 元单与 10 万元单的
// 让利差三个数量级，用折扣率判会两头都不对。
func (c *CouponTemplate) HighValue() bool {
	switch c.DiscountType {
	case "fixed", "override":
		return c.DiscountValueCents > couponHighValueThresholdCents
	default:
		return false
	}
}

// UserCoupon 是「用户持券 + 券模板展示字段」的读模型（契约 `UserCoupon`）。
type UserCoupon struct {
	ID       uint64
	CouponID uint64
	UserID   uint64
	// DBStatus 是库里的 1/2/3；对外状态由 Status() 派生。
	DBStatus int8

	Name               string
	DiscountType       string
	DiscountValueCents int64
	DiscountPercentBp  *int32

	// CouponDBStatus 是模板的 0/1，参与派生。
	CouponDBStatus int8
	StartsAt       *time.Time
	ExpiresAt      *time.Time
	ClaimedAt      *time.Time
	UsedAt         *time.Time
}

// Status 派生三态。
func (u *UserCoupon) Status(now time.Time) UserCouponStatus {
	return DeriveUserCouponStatus(u.DBStatus, u.CouponDBStatus, u.StartsAt, u.ExpiresAt, now)
}

// ─────────────────────────────────────────────────────────────
// 写入口的输入
// ─────────────────────────────────────────────────────────────

// CouponDraft 是「创建/更新券模板」的领域输入（已通过 DTO 校验与翻译）。
//
// 与契约 `CouponInput` 的差别只在命名与类型：`Value` 已拆成
// 面额/万分比两列，`TotalQuantity` 是 `*int32`（nil = 不限量）。
type CouponDraft struct {
	Name         string
	Scope        CouponScope
	ScopeIDs     []uint64
	DiscountType string // fixed / percentage
	// ValueCents 在 fixed 下是减免额（分）；percentage 下为 0。
	ValueCents int64
	// ValuePercentBp 在 percentage 下是万分比；fixed 下为 nil。
	ValuePercentBp *int32

	MinAmountCents         int64
	MaxDiscountAmountCents *int64
	TotalQuantity          *int32
	StartsAt               *time.Time
	ExpiresAt              *time.Time
}

// Validate 校验草稿的业务不变量。
//
// 与旧系统 `CouponNormalizer::normalizeAdminCouponPayload` 的断言逐条对齐：
// 名称非空且 <= 64 字（契约 maxLength）、类型合法、面额 > 0、折扣率在
// (0, 10000]、时间窗方向正确、scope 可落库。
func (d *CouponDraft) Validate() error {
	name := strings.TrimSpace(d.Name)
	if name == "" {
		return fieldError("name", "名称不能为空")
	}
	if len([]rune(name)) > 64 {
		return fieldError("name", "名称不能超过 64 个字符")
	}
	if !d.Scope.Valid() {
		return fieldError("scope", "适用范围不在契约枚举内")
	}
	if !d.Scope.Persistable() {
		return fieldError("scope",
			"当前版本只能保存 scope=all 或 scope=product（分组维度需要额外的关联表）")
	}
	if d.Scope == CouponScopeProduct && len(d.ScopeIDs) == 0 {
		return fieldError("scope_ids", "scope=product 时必须至少指定一个商品 ID")
	}
	if d.Scope != CouponScopeProduct && len(d.ScopeIDs) > 0 {
		return fieldError("scope_ids", "只有 scope=product 时才接受 scope_ids")
	}

	switch d.DiscountType {
	case "fixed":
		if d.ValueCents <= 0 {
			return fieldError("value", "面额券的减免额必须大于 0")
		}
		if d.ValuePercentBp != nil {
			return fieldError("value", "面额券不应携带折扣率")
		}
	case "percentage":
		if d.ValuePercentBp == nil {
			return fieldError("value", "折扣券必须给出折扣率")
		}
		if *d.ValuePercentBp <= 0 || *d.ValuePercentBp > percentBasis {
			return fieldError("value", "折扣率必须在 (0, 10000] 万分比之间")
		}
		if d.ValueCents != 0 {
			return fieldError("value", "折扣券不应携带面额")
		}
	default:
		return fieldError("discount_type", "优惠类型必须是 fixed 或 percent")
	}

	if d.MinAmountCents < 0 {
		return fieldError("min_amount_cents", "使用门槛不能为负")
	}
	if d.MaxDiscountAmountCents != nil && *d.MaxDiscountAmountCents < 0 {
		return fieldError("max_discount_cents", "最高优惠金额不能为负")
	}
	if d.TotalQuantity != nil && *d.TotalQuantity < 1 {
		return fieldError("total_quantity", "发放总量必须 >= 1（不限量请留空）")
	}
	if d.StartsAt != nil && d.ExpiresAt != nil && !d.ExpiresAt.After(*d.StartsAt) {
		return fieldError("valid_to", "结束时间必须晚于开始时间")
	}
	return nil
}

// fieldError 构造一个 422 字段错误。
func fieldError(field, msg string) error {
	return errs.New(errs.CodePLTValidationFailed, msg).
		WithFields(errs.FieldError{Field: field, Message: msg})
}

// ─────────────────────────────────────────────────────────────
// 错误
// ─────────────────────────────────────────────────────────────

var (
	// ErrCouponNotFound 券模板不存在（含已软删）。
	ErrCouponNotFound = errors.New("billing: 优惠券不存在")

	// ErrCouponCodeTaken 券码唯一键冲突（服务层据此重试或报错）。
	ErrCouponCodeTaken = errors.New("billing: 优惠券编码已存在")

	// ErrCouponAlreadyClaimed 同一用户重复领取同一张券。
	ErrCouponAlreadyClaimed = errors.New("billing: 你已经领取过这张优惠券")

	// ErrCouponNotClaimable 券当前不可领（停用/未开始/过期/非公开/领完）。
	ErrCouponNotClaimable = errors.New("billing: 该优惠券当前不可领取")

	// ErrCouponClaimForbidden 领取资格不满足（仅老客 / 需持有指定产品）。
	ErrCouponClaimForbidden = errors.New("billing: 你不满足该优惠券的领取条件")

	// ErrUserCouponNotFound 用户持券不存在（或不属于该用户）。
	ErrUserCouponNotFound = errors.New("billing: 优惠券不存在或不属于当前用户")
)

// ClaimError 是「可领性判定失败」的带原因错误。
//
// 与裸哨兵的区别：它带上给用户看的具体原因（「优惠券已被领完」），
// 由 handler 转成 409 problem+json 的 detail。用哨兵 + 原因而不是
// 每个原因一个哨兵：原因会继续增长，而**状态码只有两种**
// （已领过/领完/停用/过期都是 409，资格不足是 403）。
type ClaimError struct {
	// Reason 是面向用户的原因描述。
	Reason string
	// Kind 决定 HTTP 状态码。
	Kind error
}

// Error 实现 error。
func (e *ClaimError) Error() string { return e.Reason }

// Unwrap 让 errors.Is 能匹配到 Kind。
func (e *ClaimError) Unwrap() error { return e.Kind }

// newClaimError 构造一个可领性错误。
func newClaimError(kind error, reason string) error {
	return &ClaimError{Kind: kind, Reason: reason}
}

// percentToBp 把契约的万分比整数转成 int32（已是 0..10000，转换安全）。
//
// 单独抽出来是为了让「契约值 → 列值」的转换在一处可查：
// 契约 percent 的 9000 直接落到 `discount_percent_bp=9000`，**不做 /100**。
func percentToBp(v int) (int32, error) {
	if v <= 0 || v > percentBasis {
		return 0, fieldError("value",
			fmt.Sprintf("折扣率必须在 (0, %d] 万分比之间", percentBasis))
	}
	return int32(v), nil // 已由 v <= percentBasis 限定在 int32 内
}
