package billing

// 优惠券 HTTP 层：`/api/v1/client/coupons*`（3 条）与 `/api/v1/admin/coupons*`（4 条）。
//
// # 契约对照（api/openapi.yaml）
//
//	GET    /client/coupons                 clientListCoupons
//	GET    /client/coupons/public          clientListPublicCoupons
//	POST   /client/coupons/{id}/claim      clientClaimCoupon
//	GET    /admin/coupons                  adminListCoupons
//	POST   /admin/coupons                  adminCreateCoupon
//	PATCH  /admin/coupons/{id}             adminUpdateCoupon
//	PUT    /admin/coupons/{id}/status      adminUpdateCouponStatus
//
// # 为什么单独一个 Handler
//
// 与 `admin_extra.go` 同一理由：本批不允许改 `cmd/api/routes.go` 之外的共享
// 装配文件，而 `billing.Handler` 的 `MountClient` / `MountAdmin` 已被既有端点
// 占满。`CouponHandler` 自带两个 `Mount*`，装配层构造后追加挂载即可。
//
// # 字段翻译（**最容易接错的地方**）
//
// 契约 `scope`（适用范围：all/product_group/marketing_group/product）与库列
// `discount_scope`（优惠阶段：first_month/recurring/renew）**同名不同义**。
// 本文件的 DTO **永不读写** `discount_scope`；`scope` 只映射到
// `product_ids`（scope=product 时）。
//
// 其余翻译：
//   - 契约 `discount_type`: fixed | percent ↔ 库 fixed | percentage；
//   - 契约 `value`: fixed 下是整数分（Money），percent 下是万分比整数
//     （9000 = 9 折）→ 分别落 `discount_value_cents` / `discount_percent_bp`；
//   - 契约 `claim_limit_per_user` ↔ 库**无列**（恒 1，由 uk_coupon_user 保证），
//     回读时固定回 1；
//   - 契约 `total_quantity` ↔ `total_usage_limit`（null = 不限量）；
//   - 契约 `valid_from` / `valid_to` ↔ `starts_at` / `expires_at`；
//   - 契约 `high_value` ↔ 派生（面额 > 10 万元）。
//
// # 身份
//
// 客户端身份只取 claims（`Deps.ClaimsFrom`），路径里的 `{id}` **只**用来定位
// 券模板，不是「我是谁」。持券查询与领取都以 claims 的 userID 为准，
// 因此不存在「拿别人 ID 读别人券」的入口。
//
// # 错误映射
//
//   - 券不存在 → 404（`PLT_NOT_FOUND`）；
//   - 重复领取 / 已领完 / 已停用 / 已过期 / 非公开 → 409；
//   - 资格不足（仅老客 / 需持有产品）→ 403；
//   - 参数问题 → 422；限流 → 429（`platform/ratelimit`，见 `Mount*` 注释）。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/ratelimit"
)

// ─────────────────────────────────────────────────────────────
// 装配
// ─────────────────────────────────────────────────────────────

// CouponDeps 是优惠券 handler 的依赖。
//
// 全部必须非 nil：券的领取是资金链路的一环，缺任何一环都应在启动期暴露。
type CouponDeps struct {
	// Coupons 是券模板与领取服务。
	Coupons *CouponService
	// ClaimsFrom 读取已校验的 claims（装配层注入）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
	// Now 是时间源（nil → time.Now）。派生状态与 429 判定都要用它。
	Now func() time.Time
	// Summarizer 读券与活动的头部计数；**可为 nil**（未注入时 summary 端点 500，
	// 不伪造 0——「全站 0 张券」会被运营当真）。
	Summarizer CouponSummarizer
	// CampaignSummarizer 读活动计数；同样可为 nil。
	CampaignSummarizer CouponCampaignSummarizer
	// Limiter 是领取端点的限流器（契约 clientClaimCoupon 声明了 429）。
	//
	// **必填**：领取是「一人一张」的写操作，没有限流时脚本可以把它打成
	// 全表 COUNT 风暴（每次领取都要在行锁下统计该券领取总数）。
	// 用 `ratelimit.NewLimiter(nil)`（进程内）即可起步；多实例部署要换
	// `ratelimit.NewDistributed`，否则每个实例独立计数、实际限额放大 N 倍。
	Limiter ratelimit.AllowChecker
}

// CouponHandler 是优惠券的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewCouponHandler 构造。
type CouponHandler struct {
	coupons            *CouponService
	summarizer         CouponSummarizer
	campaignSummarizer CouponCampaignSummarizer
	claimsFrom         func(ctx context.Context) (*authz.Claims, bool)
	now                func() time.Time
	limiter            ratelimit.AllowChecker
}

// NewCouponHandler 构造；任一依赖为 nil 即拒绝。
func NewCouponHandler(deps CouponDeps) (*CouponHandler, error) {
	switch {
	case deps.Coupons == nil:
		return nil, errors.New("billing: CouponDeps.Coupons 不能为 nil")
	case deps.ClaimsFrom == nil:
		return nil, errors.New("billing: CouponDeps.ClaimsFrom 不能为 nil（否则无法取当前用户）")
	case deps.Limiter == nil:
		return nil, errors.New("billing: CouponDeps.Limiter 不能为 nil（领取端点必须限流）")
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	return &CouponHandler{
		coupons:            deps.Coupons,
		summarizer:         deps.Summarizer,
		campaignSummarizer: deps.CampaignSummarizer,
		claimsFrom:         deps.ClaimsFrom,
		now:                now,
		limiter:            deps.Limiter,
	}, nil
}

// MountClient 注册客户端 3 条路由（路径相对 `/api/v1`）。
//
// 装配层负责套 `requireAuth(manager, authz.TypClient)`，与既有
// `MountClient` 一致——本层不重复鉴权。
//
// `/coupons/public` 必须注册在 `/coupons/{id}` 之前：chi 的静态段优先匹配，
// 顺序只影响可读性，但把保留字写在前面能避免「public 被当成 ID」的误会。
func (h *CouponHandler) MountClient(r chi.Router) {
	r.Get("/client/coupons", h.listOwned)
	r.Get("/client/coupons/public", h.listPublic)
	r.Post("/client/coupons/{id}/claim", h.claim)
}

// MountAdmin 注册管理端 4 条路由。
//
// 装配层负责套 `requireAuth(manager, authz.TypAdmin)`。
func (h *CouponHandler) MountAdmin(r chi.Router) {
	r.Get("/admin/coupons", h.adminList)
	// `/summary` 必须在 `{id}` 之前注册，否则会被当成券 ID。
	r.Get("/admin/coupons/summary", h.adminSummary)
	r.Post("/admin/coupons", h.adminCreate)
	r.Patch("/admin/coupons/{id}", h.adminUpdate)
	r.Put("/admin/coupons/{id}/status", h.adminUpdateStatus)
}

// adminSummary 处理 GET /admin/coupons/summary。
//
// 七项计数 + 券功能总开关。`expired` 是**派生**口径（已过期且未禁用），
// 与列表里 `DeriveCouponStatus` 的判定保持同一套规则。
//
// 鉴权由装配层的 admin 中间件承担（与本 handler 其它 admin 端点同约定）。
func (h *CouponHandler) adminSummary(w http.ResponseWriter, r *http.Request) {
	if h.summarizer == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "券概览未接线"))
		return
	}
	got, err := h.summarizer.CouponSummary(r.Context(), h.now().UTC())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, struct {
		Total        int64 `json:"total"`
		Active       int64 `json:"active"`
		Expired      int64 `json:"expired"`
		Disabled     int64 `json:"disabled"`
		PublicTotal  int64 `json:"public_total"`
		PrivateTotal int64 `json:"private_total"`
		TotalUsed    int64 `json:"total_used"`
		Enabled      bool  `json:"enabled"`
	}{
		Total:        got.Total,
		Active:       got.Active,
		Expired:      got.Expired,
		Disabled:     got.Disabled,
		PublicTotal:  got.PublicTotal,
		PrivateTotal: got.PrivateTotal,
		TotalUsed:    got.TotalUsed,
		// 券功能总开关：Go 侧没有独立的「功能开关」配置，恒为 true。
		// 旧后台有一个 `is_coupon_feature_enabled` 设置项；未实现前不能编造 false，
		// 否则前端会把整个券模块藏起来。
		Enabled: true,
	})
}

// ─────────────────────────────────────────────────────────────
// DTO
// ─────────────────────────────────────────────────────────────

// couponValue 承载契约 `CouponInput.value` 的多态值。
//
// 契约用 `oneOf: [Money, integer(1..10000)]`：两者都是 JSON number，
// 因此解码成 json.Number 再按 `discount_type` 解释——
// fixed 下是「分」，percent 下是「万分比」。不接受字符串（契约未声明）。
type couponValue json.Number

// UnmarshalJSON 实现 json.Unmarshaler（接受数字，拒绝其它类型）。
func (v *couponValue) UnmarshalJSON(b []byte) error {
	raw := strings.TrimSpace(string(b))
	if raw == "" || raw == "null" {
		return fieldError("value", "value 不能为空")
	}
	if raw[0] == '"' {
		return fieldError("value", "value 必须是整数（不接受字符串）")
	}
	if strings.ContainsAny(raw, ".eE") {
		return fieldError("value", "value 必须是整数（金额是分，不接受小数）")
	}
	if _, err := strconv.ParseInt(raw, 10, 64); err != nil {
		return fieldError("value", "value 必须是整数")
	}
	*v = couponValue(raw)
	return nil
}

// int64 返回原始整数值。
//
// 解析失败返回 0：`couponValue` 只能由 `UnmarshalJSON` 构造，而那里已经
// 用同一个 `ParseInt` 做过校验，走到失败分支说明值被**绕过 JSON 解码**
// 手工塞进了这个类型（包外不可见，包内没有其它赋值点）。返回 0 会让
// 后续校验以「面额必须大于 0」的形式拒绝，而不是放行一个未定义值。
func (v couponValue) int64() int64 {
	n, err := strconv.ParseInt(string(v), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// couponInput 是 `CouponInput` 的**请求体**形状（严格解码，拒绝未知字段）。
//
// 指针字段用于区分「未提交」与「提交了零值」：契约 required 的
// name/discount_type/value/scope 缺失时必须 422，而不是被静默当成空串。
type couponInput struct {
	Name         *string      `json:"name"`
	DiscountType *string      `json:"discount_type"`
	Value        *couponValue `json:"value"`
	Scope        *string      `json:"scope"`
	ScopeIDs     []string     `json:"scope_ids"`

	MinAmountCents   *int64 `json:"min_amount_cents"`
	MaxDiscountCents *int64 `json:"max_discount_cents"`

	ClaimLimitPerUser *int    `json:"claim_limit_per_user"`
	TotalQuantity     *int    `json:"total_quantity"`
	ValidFrom         *string `json:"valid_from"`
	ValidTo           *string `json:"valid_to"`
	HighValue         *bool   `json:"high_value"`
}

// couponDTO 是 `Coupon` 的响应形状。
//
// `Value` 用 `any`：fixed 是整数分，percent 是万分比，两者都是整数，
// 序列化一致；用 any 是为了让「类型即语义」在字段名上可见。
type couponDTO struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	DiscountType      string   `json:"discount_type"`
	Value             any      `json:"value"`
	Scope             string   `json:"scope"`
	ScopeIDs          []string `json:"scope_ids"`
	MinAmountCents    int64    `json:"min_amount_cents"`
	MaxDiscountCents  *int64   `json:"max_discount_cents"`
	ClaimLimitPerUser int      `json:"claim_limit_per_user"`
	TotalQuantity     *int     `json:"total_quantity"`
	ValidFrom         *string  `json:"valid_from"`
	ValidTo           *string  `json:"valid_to"`
	HighValue         bool     `json:"high_value"`
	Status            string   `json:"status"`
	ClaimedCount      int      `json:"claimed_count"`
	UsedCount         int      `json:"used_count"`
}

// userCouponDTO 是 `UserCoupon` 的响应形状。
type userCouponDTO struct {
	ID           string  `json:"id"`
	CouponID     string  `json:"coupon_id"`
	Name         string  `json:"name"`
	DiscountType string  `json:"discount_type"`
	Value        int64   `json:"value"`
	Status       string  `json:"status"`
	ValidFrom    *string `json:"valid_from"`
	ValidTo      *string `json:"valid_to"`
	ClaimedAt    *string `json:"claimed_at"`
	UsedAt       *string `json:"used_at"`
}

// 契约枚举与库值的翻译表。
const (
	contractFixed   = "fixed"
	contractPercent = "percent"
	dbPercentage    = "percentage"
)

// contractDiscountType 把库值翻成契约值。
//
// `override`（覆盖价）不在契约枚举内，但库里有历史数据；读取时按
// `fixed` 下发并保留 `discount_value_cents`（覆盖价就是用户实付价），
// 让前端至少能显示「减 X 元」的近似值，而不是把整张券隐藏掉。
// 写入侧不接受 override（见 couponDraftFromInput）。
func contractDiscountType(db string) string {
	switch db {
	case dbPercentage:
		return contractPercent
	default:
		return contractFixed
	}
}

// dbDiscountType 把契约值翻成库值。
func dbDiscountType(contract string) (string, error) {
	switch contract {
	case contractFixed:
		return "fixed", nil
	case contractPercent:
		return dbPercentage, nil
	default:
		return "", fieldError("discount_type", "优惠类型必须是 fixed 或 percent")
	}
}

// newCouponDTO 把领域视图转成响应 DTO。
func newCouponDTO(c *CouponTemplate, now time.Time) couponDTO {
	var value any
	switch c.DiscountType {
	case dbPercentage:
		if c.DiscountPercentBp != nil {
			value = int64(*c.DiscountPercentBp)
		} else {
			value = int64(0)
		}
	default:
		value = c.DiscountValueCents
	}
	scope := c.Scope
	if scope == "" {
		scope = CouponScopeAll
	}
	return couponDTO{
		ID:                formatID(c.ID),
		Name:              c.Name,
		DiscountType:      contractDiscountType(c.DiscountType),
		Value:             value,
		Scope:             string(scope),
		ScopeIDs:          formatIDs(c.ProductIDs),
		MinAmountCents:    c.MinAmountCents,
		MaxDiscountCents:  c.MaxDiscountAmountCents,
		ClaimLimitPerUser: 1, // 见文件头：uk_coupon_user 强制每人一张
		TotalQuantity:     int32ToIntPtr(c.TotalUsageLimit),
		ValidFrom:         formatOptTime(c.StartsAt),
		ValidTo:           formatOptTime(c.ExpiresAt),
		HighValue:         c.HighValue(),
		Status:            string(c.Status(now)),
		ClaimedCount:      clampCount(c.ClaimedCount),
		UsedCount:         clampCount(c.UsedCount),
	}
}

// newUserCouponDTO 把持券视图转成响应 DTO。
func newUserCouponDTO(u *UserCoupon, now time.Time) userCouponDTO {
	var value int64
	if u.DiscountType == dbPercentage && u.DiscountPercentBp != nil {
		value = int64(*u.DiscountPercentBp)
	} else {
		value = u.DiscountValueCents
	}
	return userCouponDTO{
		ID:           formatID(u.ID),
		CouponID:     formatID(u.CouponID),
		Name:         u.Name,
		DiscountType: contractDiscountType(u.DiscountType),
		Value:        value,
		Status:       string(u.Status(now)),
		ValidFrom:    formatOptTime(u.StartsAt),
		ValidTo:      formatOptTime(u.ExpiresAt),
		ClaimedAt:    formatOptTime(u.ClaimedAt),
		UsedAt:       formatOptTime(u.UsedAt),
	}
}

// formatIDs 把 ID 切片渲染成字符串切片（恒非 nil，序列化为 []）。
func formatIDs(ids []uint64) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = formatID(id)
	}
	return out
}

// int32ToIntPtr 把 *int32 转成 *int（nil 保持 nil，序列化为 null）。
func int32ToIntPtr(v *int32) *int {
	if v == nil {
		return nil
	}
	n := int(*v)
	return &n
}

// clampCount 把 int64 计数饱和到 int（避免 32 位平台溢出成负数）。
func clampCount(n int64) int {
	const maxInt = int64(^uint(0) >> 1)
	if n > maxInt {
		return int(maxInt)
	}
	if n < 0 {
		return 0
	}
	return int(n)
}

// couponDraftFromInput 把请求体翻译成领域草稿。
//
// `high_value` 是**只读派生**字段：请求里提交它不改变任何行为（值由面额
// 决定），因此这里忽略而不是报错——报错会让「回读后再整体提交」的前端
// 组合（PATCH 全量语义下很常见）无故失败。文件头已写明它是派生。
func couponDraftFromInput(in *couponInput) (*CouponDraft, error) {
	if in.Name == nil {
		return nil, fieldError("name", "name 不能为空")
	}
	if in.DiscountType == nil {
		return nil, fieldError("discount_type", "discount_type 不能为空")
	}
	if in.Value == nil {
		return nil, fieldError("value", "value 不能为空")
	}
	if in.Scope == nil {
		return nil, fieldError("scope", "scope 不能为空")
	}

	scope := CouponScope(strings.TrimSpace(*in.Scope))
	scopeIDs, err := parseIDList(in.ScopeIDs)
	if err != nil {
		return nil, err
	}

	dbType, err := dbDiscountType(strings.TrimSpace(*in.DiscountType))
	if err != nil {
		return nil, err
	}

	d := &CouponDraft{
		Name:         strings.TrimSpace(*in.Name),
		Scope:        scope,
		ScopeIDs:     scopeIDs,
		DiscountType: dbType,
	}
	// value 的解释取决于类型：fixed → 分；percent → 万分比。
	raw := in.Value.int64()
	if dbType == "fixed" {
		if raw <= 0 {
			return nil, fieldError("value", "面额券的减免额必须大于 0 分")
		}
		d.ValueCents = raw
	} else {
		bp, berr := percentToBp(int(raw))
		if berr != nil {
			return nil, berr
		}
		d.ValuePercentBp = &bp
	}

	if in.MinAmountCents != nil {
		d.MinAmountCents = *in.MinAmountCents
	}
	if in.MaxDiscountCents != nil {
		v := *in.MaxDiscountCents
		d.MaxDiscountAmountCents = &v
	}
	if in.TotalQuantity != nil {
		v := *in.TotalQuantity
		if v < 1 {
			return nil, fieldError("total_quantity", "总发放量必须 >= 1（不限量请留空）")
		}
		if v > int(^uint32(0)>>1) {
			return nil, fieldError("total_quantity", "总发放量超出允许范围")
		}
		iv := int32(v) //nolint:gosec // 上界已限制在 int32 内
		d.TotalQuantity = &iv
	}
	if in.ValidFrom != nil && strings.TrimSpace(*in.ValidFrom) != "" {
		t, perr := parseRFC3339("valid_from", *in.ValidFrom)
		if perr != nil {
			return nil, perr
		}
		d.StartsAt = &t
	}
	if in.ValidTo != nil && strings.TrimSpace(*in.ValidTo) != "" {
		t, perr := parseRFC3339("valid_to", *in.ValidTo)
		if perr != nil {
			return nil, perr
		}
		d.ExpiresAt = &t
	}
	// claim_limit_per_user 只接受 1：DB 的唯一键把领取张数钉死为每人一张，
	// 接受 >1 会让「提交成功但实际领不到第二张」。>1 显式 422 而不是静默钳制
	// ——静默钳制会让运营以为配置生效了。
	if in.ClaimLimitPerUser != nil && *in.ClaimLimitPerUser != 1 {
		return nil, fieldError("claim_limit_per_user",
			"当前版本每张券每人只能领取 1 张（由唯一约束保证），请填 1 或不提交")
	}
	return d, nil
}

// parseIDList 把字符串形式的 ID 列表解析成 uint64 切片并去重排序。
//
// 契约里 ID 对外是十进制字符串（避免 JS 精度问题），因此这里必须解析
// 而不是直接透传。
func parseIDList(raw []string) ([]uint64, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	seen := make(map[uint64]struct{}, len(raw))
	out := make([]uint64, 0, len(raw))
	for _, s := range raw {
		id, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
		if err != nil || id == 0 {
			return nil, fieldError("scope_ids", "每个 ID 都必须是正整数字符串")
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

// parseRFC3339 解析时间字段（契约是 date-time）。
func parseRFC3339(field, raw string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}, fieldError(field, "必须是 RFC 3339 时间（如 2026-01-01T00:00:00Z）")
	}
	return t.UTC(), nil
}

// ─────────────────────────────────────────────────────────────
// 客户端 handler
// ─────────────────────────────────────────────────────────────

// subjectID 取当前登录用户（claims.sub）。
//
// 解析失败一律 403 而不是回退 0：0 在服务层是「系统」的语义，
// 回退会让匿名请求变成系统操作。
func (h *CouponHandler) subjectID(ctx context.Context) (uint64, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return 0, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	id, err := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if err != nil || id == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "令牌主体无法识别")
	}
	return id, nil
}

// clientCouponSortFields 是客户端持券列表的排序白名单。
//
// 列表固定按持券 ID 倒序（最近领取在前），没有可配置排序；
// 白名单仍要传（`ParsePage` 要求），只含 `id` 一项。
var clientCouponSortFields = map[string]bool{"id": true}

// listOwned 处理 GET /client/coupons。
func (h *CouponHandler) listOwned(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	req, err := httpx.ParsePage(r, clientDefaultPageSize, clientCouponSortFields)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	req = clampPage(req)
	page, size, err := pageParams(req)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var filter OwnedCouponFilter
	if raw := strings.TrimSpace(r.URL.Query().Get("status")); raw != "" {
		st := UserCouponStatus(raw)
		if !st.Valid() {
			errs.WriteProblem(w, r, invalidEnum("status", raw))
			return
		}
		filter.Status = &st
	}

	// 列表把「已使用」的券按 used_at 展示，派生状态需要当前时刻。
	//
	// 与筛选共用 `h.now()`：`ListOwned` 内部用注入的 clock（同一来源）判定
	// 分组，DTO 再用一次 `h.now()` 派生展示状态——两个时刻最多相差毫秒级，
	// 对「恰好卡在过期瞬间」的券可能差一个状态。这属于可接受的展示抖动，
	// 但不能反过来：**筛选必须用带缓冲的判断**，否则分页 total 与响应
	// 内容会不一致（见 CouponFilter.Now 的注释）。
	now := h.now().UTC()
	result, err := h.coupons.ListOwned(ctx, userID, filter, page, size)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items := make([]userCouponDTO, len(result.Data))
	for i := range result.Data {
		items[i] = newUserCouponDTO(&result.Data[i], now)
	}
	httpx.WriteJSON(w, http.StatusOK,
		httpx.NewPage(req, pageTotal(result.Meta.Total), items, r))
}

// listPublic 处理 GET /client/coupons/public。
//
// 契约**没有分页参数**：返回 `{data: [...]}`（不分页信封）。
// 条数由服务层封顶（见 `publicClaimLimit`），避免全表下发。
func (h *CouponHandler) listPublic(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items, err := h.coupons.ListPublicClaimable(ctx, userID)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	now := h.now().UTC()
	views := make([]couponDTO, len(items))
	for i := range items {
		views[i] = newCouponDTO(&items[i], now)
	}
	httpx.WriteJSON(w, http.StatusOK, views)
}

// claim 处理 POST /client/coupons/{id}/claim。
//
// 成功返回 201 + Location（API-DESIGN §1.1：创建成功必须附 Location）。
func (h *CouponHandler) claim(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.subjectID(ctx)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	if !h.allowClaim(w, r, userID) {
		return
	}
	couponID, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	uc, err := h.coupons.Claim(ctx, userID, couponID)
	if err != nil {
		errs.WriteProblem(w, r, claimProblem(err))
		return
	}
	httpx.Created(w, "/api/v1/client/coupons", newUserCouponDTO(uc, h.now().UTC()))
}

// allowClaim 对领取做过限流；超限时写 429 + Retry-After 并返回 false。
//
// **按 userID 限流**（不是按 IP）：领取是登录后的写操作，同一出口 IP 后面
// 可能有整栋楼的会员；按 IP 限流会误伤邻居。IP 级防刷应由网关层承担。
func (h *CouponHandler) allowClaim(w http.ResponseWriter, r *http.Request, userID uint64) bool {
	key := "billing:coupon_claim:" + strconv.FormatUint(userID, 10)
	res, rlErr := h.limiter.Allow(r.Context(), key, ratelimit.ClientWrite)
	if rlErr != nil {
		// 存储故障 fail-closed：宁可拒绝，也不要在限流失效时放行写操作。
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "限流服务暂时不可用"))
		return false
	}
	if res.Allowed {
		return true
	}
	secs := int(res.RetryAfter.Seconds() + 0.5)
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	errs.WriteProblem(w, r, errs.New(errs.CodePLTRateLimited, "领取过于频繁，请稍后重试"))
	return false
}

// claimProblem 把领取失败翻译成带状态码的业务错误。
//
// 映射（见文件头）：资格不足 → 403；其余可领性失败 → 409。
// 非 ClaimError 的错误原样返回，交给 `errs.From` 归一（DB 故障 → 500）。
//
// **关于 409 的错误码**：`platform/errs` 里没有券专用的 409 码，本批边界
// 不允许改 platform，因此复用 `BIL_INVOICE_STATUS_INVALID`（状态码正确，
// 但 problem 的 title 是「账单状态不允许该操作」，与券语义不符）。
// 已列入 coordinatorTodo：需要新增 `BIL_COUPON_*` 码族（CONFLICT/NOT_FOUND），
// 届时只改本函数的两处 `errs.New`。
func claimProblem(err error) error {
	// 券不存在（含已软删）→ 404。契约的 clientClaimCoupon 只声明了
	// 201/409/429，但对一个不存在的 ID 报 500 是错的。
	if errors.Is(err, ErrCouponNotFound) {
		return errs.New(errs.CodePLTNotFound, "优惠券不存在或已失效")
	}
	var ce *ClaimError
	if !errors.As(err, &ce) {
		return err
	}
	switch {
	case errors.Is(ce.Kind, ErrCouponClaimForbidden):
		return errs.New(errs.CodeIDNForbidden, ce.Reason)
	default:
		return errs.New(errs.CodeBILInvoiceStatusInvalid, ce.Reason)
	}
}

// ─────────────────────────────────────────────────────────────
// 管理端 handler
// ─────────────────────────────────────────────────────────────

// adminCouponSortFields 是管理端列表的排序白名单。
var adminCouponSortFields = map[string]bool{"created_at": true, "id": true}

// adminList 处理 GET /admin/coupons。
//
// 契约只声明 `status` 一个筛选参数；额外接受 `q`（关键字）是为了运营可用性，
// 属于**契约超集**：不传 `q` 时行为与契约完全一致。
func (h *CouponHandler) adminList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	req, err := httpx.ParsePage(r, adminExtraDefaultPageSize, adminCouponSortFields)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	req = clampPage(req)
	page, size, err := pageParams(req)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var filter CouponFilter
	if raw := strings.TrimSpace(r.URL.Query().Get("status")); raw != "" {
		st := CouponStatus(raw)
		if !st.Valid() {
			errs.WriteProblem(w, r, invalidEnum("status", raw))
			return
		}
		filter.Status = &st
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("q")); raw != "" {
		if len([]rune(raw)) > adminExtraMaxQueryLen {
			errs.WriteProblem(w, r, errs.Newf(errs.CodePLTValidationFailed,
				"q 不能超过 %d 个字符", adminExtraMaxQueryLen).
				WithFields(errs.FieldError{Field: "q", Message: "过长"}))
			return
		}
		filter.Keyword = raw
	}

	result, err := h.coupons.List(ctx, filter, page, size)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	now := h.now().UTC()
	items := make([]couponDTO, len(result.Data))
	for i := range result.Data {
		items[i] = newCouponDTO(&result.Data[i], now)
	}
	httpx.WriteJSON(w, http.StatusOK,
		httpx.NewPage(req, pageTotal(result.Meta.Total), items, r))
}

// adminCreate 处理 POST /admin/coupons。
func (h *CouponHandler) adminCreate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ac, err := h.adminContext(ctx, r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var in couponInput
	if derr := httpx.DecodeJSON(w, r, &in, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	draft, err := couponDraftFromInput(&in)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	created, err := h.coupons.Create(ctx, *draft, ac)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.Created(w, "/api/v1/admin/coupons/"+formatID(created.ID),
		newCouponDTO(created, h.now().UTC()))
}

// adminUpdate 处理 PATCH /admin/coupons/{id}。
//
// 契约的 requestBody 是完整 `CouponInput`（required 含 name/discount_type/
// value/scope），因此按**全量提交**处理：缺任一必填字段即 422。
// 这与旧系统 D5B-01 的「未提交字段保持原值」相反，已在文件头记录。
func (h *CouponHandler) adminUpdate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	ac, err := h.adminContext(ctx, r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var in couponInput
	if derr := httpx.DecodeJSON(w, r, &in, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	draft, err := couponDraftFromInput(&in)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	updated, err := h.coupons.Update(ctx, id, *draft, ac)
	if err != nil {
		errs.WriteProblem(w, r, notFoundIf(err, ErrCouponNotFound, "优惠券不存在"))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newCouponDTO(updated, h.now().UTC()))
}

// couponStatusBody 是 `adminUpdateCouponStatus` 的请求体。
type couponStatusBody struct {
	Status *string `json:"status"`
}

// adminUpdateStatus 处理 PUT /admin/coupons/{id}/status。
//
// 成功返回 204（契约声明）。
func (h *CouponHandler) adminUpdateStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	ac, err := h.adminContext(ctx, r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var body couponStatusBody
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	if body.Status == nil {
		errs.WriteProblem(w, r, fieldError("status", "status 不能为空"))
		return
	}
	want := CouponStatus(strings.TrimSpace(*body.Status))
	if !want.Valid() {
		errs.WriteProblem(w, r, invalidEnum("status", string(want)))
		return
	}
	if _, err := h.coupons.UpdateStatus(ctx, id, want, ac); err != nil {
		errs.WriteProblem(w, r, notFoundIf(err, ErrCouponNotFound, "优惠券不存在"))
		return
	}
	httpx.NoContent(w)
}

// adminContext 构造管理端写操作的留痕上下文。
//
// 取 claims.Subject 作为 operator（稳定标识），`X-Request-Id` 作为 trace_id。
//
// **不校验 admin 身份**：那是装配层 `requireAuth(manager, authz.TypAdmin)` 的
// 职责，本层重复判定会与中间件产生两套口径（且 handler 拿不到 Manager）。
// 但 `Operator` 为空时兜底成 `admin` 而不是空串——`operator_name` 虽可空，
// 「这次改动是谁做的」在审计里不该是空白。
func (h *CouponHandler) adminContext(ctx context.Context, r *http.Request) (CouponAdminContext, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return CouponAdminContext{}, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	traceID := strings.TrimSpace(r.Header.Get("X-Request-Id"))
	if len(traceID) > 64 {
		// trace_id 列宽 64；超长直接截断而不是报错——它是留痕辅助字段，
		// 不该让一个过长的请求头把业务请求打回。
		traceID = traceID[:64]
	}
	ac := CouponActorFromClaims(c, traceID)
	if ac.Operator == "" {
		ac.Operator = "admin"
	}
	if len([]rune(ac.Operator)) > 100 {
		ac.Operator = string([]rune(ac.Operator)[:100])
	}
	return ac, nil
}
