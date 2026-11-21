package services

// 流量包与升降配的 HTTP 层（本批 5 条端点）：
//
//	GET  /client/services/{id}/traffic_packages         clientListServiceTrafficPackages
//	POST /client/services/{id}/traffic_packages/quotes  clientQuoteServiceTrafficPackage
//	POST /client/services/{id}/traffic_packages         clientCreateServiceTrafficPackageOrder
//	GET  /client/services/{id}/upgrades                 clientPreviewServiceUpgrade
//	POST /client/services/{id}/upgrades                 clientCreateServiceUpgrade
//
// # 为什么不并入 http.go 的 MountClient
//
// `cmd/api/routes.go` 的 `apiRoutes` 表是路由的**唯一清单**，装配完成后
// `verifyRouteTable` 用 chi.Walk 双向核对，漂移即启动失败。本批硬规则禁止改
// `cmd/api/routes.go`，因此 5 条新路由放在独立的 `MountClientBilling`：
// 协调者把 5 条表行补进 `apiRoutes`（wired=true）并调用本方法后即可上线。
// 在此之前把它挂进 `MountClient` 会让进程启动即 panic。
//
// # 状态码口径（取自契约）
//
//	list / preview  200 / 401 / 403 / 404 / 500 / 502 / 503
//	quote           200 / 401 / 403 / 404 / 422 / 500 / 502 / 503
//	order           201 / 401 / 403 / 404 / 409 / 422 / 500 / 502 / 503
//
// 502（上游不可达）与 503（上游插件未配置）的码值复用 `power_http.go` 的
// `CodeSVCUpstreamUnavailable` / `CodeSVCUpstreamNotConfigured`：同域同语义
// 必须同码，否则前端要按端点分支。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/plugincall"
)

// billingBodyLimit 是流量包/升降配请求体上限（最多四个短字段）。
const billingBodyLimit int64 = 8 << 10

// BillingHandlerDeps 是本批 handler 的依赖集合（全部必填，fail-closed）。
type BillingHandlerDeps struct {
	Traffic    *TrafficUseCase
	Upgrade    *UpgradeUseCase
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// BillingHandler 承载流量包与升降配 5 条端点。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewBillingHandler 构造。
type BillingHandler struct {
	traffic    *TrafficUseCase
	upgrade    *UpgradeUseCase
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewBillingHandler 构造。
func NewBillingHandler(deps BillingHandlerDeps) (*BillingHandler, error) {
	switch {
	case deps.Traffic == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.Traffic 不能为 nil（handler 装配缺失）")
	case deps.Upgrade == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.Upgrade 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: Deps.ClaimsFrom 不能为 nil（handler 装配缺失）")
	}
	return &BillingHandler{traffic: deps.Traffic, upgrade: deps.Upgrade, claimsFrom: deps.ClaimsFrom}, nil
}

// MountClientBilling 注册 5 条路由（装配层负责套 requireAuth(client)）。
//
// 与 `MountClient` 分开的理由见文件头。
func (h *BillingHandler) MountClientBilling(r chi.Router) {
	r.Get("/client/services/{id}/traffic_packages", h.handleListTrafficPackages)
	r.Post("/client/services/{id}/traffic_packages/quotes", h.handleQuoteTrafficPackage)
	r.Post("/client/services/{id}/traffic_packages", h.handleCreateTrafficPackageOrder)
	r.Get("/client/services/{id}/upgrades", h.handlePreviewUpgrade)
	r.Post("/client/services/{id}/upgrades", h.handleCreateUpgrade)
}

// ── 流量包 ─────────────────────────────────────────────────────────────

// handleListTrafficPackages 返回可售档位。
func (h *BillingHandler) handleListTrafficPackages(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	options, err := h.traffic.List(r.Context(), id, userID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	out := make([]trafficPackageDTO, 0, len(options))
	for _, o := range options {
		out = append(out, trafficPackageDTO{
			ID:           o.ID,
			Name:         o.Name,
			TrafficGB:    o.TrafficGB,
			AmountCents:  o.AmountCents,
			BillingCycle: o.BillingCycle,
		})
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

// trafficPackageDTO 是 TrafficPackageOption 的对外表示。
//
// `id` 是 `tp_<容量GB>`：容量是档位唯一稳定标识（运营改价/改排序都不变）。
type trafficPackageDTO struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	TrafficGB    int64  `json:"traffic_gb"`
	AmountCents  int64  `json:"amount_cents"`
	BillingCycle string `json:"billing_cycle"`
}

// trafficQuoteRequest 是 POST .../traffic_packages/quotes 的请求体。
type trafficQuoteRequest struct {
	TrafficPackageID string  `json:"traffic_package_id"`
	UserCouponID     *string `json:"user_coupon_id"`
}

// handleQuoteTrafficPackage 计算流量包报价。
func (h *BillingHandler) handleQuoteTrafficPackage(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	var body trafficQuoteRequest
	if derr := httpx.DecodeJSON(w, r, &body, billingBodyLimit); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	couponID, err := parseOptionalIDString(body.UserCouponID, "user_coupon_id")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	quote, err := h.traffic.Quote(r.Context(), &TrafficQuoteInput{
		ServiceID:        id,
		UserID:           userID,
		TrafficPackageID: body.TrafficPackageID,
		UserCouponID:     couponID,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newPriceQuoteDTO(quote))
}

// priceQuoteDTO 是契约 `PriceQuote` 的对外表示。
type priceQuoteDTO struct {
	QuoteID             string `json:"quote_id"`
	Currency            string `json:"currency"`
	ListPriceCents      int64  `json:"list_price_cents"`
	DiscountCents       int64  `json:"discount_cents"`
	MemberDiscountCents int64  `json:"member_discount_cents"`
	AmountCents         int64  `json:"amount_cents"`
	BillingCycle        string `json:"billing_cycle"`
	ExpiresAt           string `json:"expires_at"`
}

// newPriceQuoteDTO 映射通用报价。
func newPriceQuoteDTO(q *PriceQuote) priceQuoteDTO {
	return priceQuoteDTO{
		QuoteID:             q.QuoteID,
		Currency:            q.Currency,
		ListPriceCents:      q.ListPriceCents,
		DiscountCents:       q.DiscountCents,
		MemberDiscountCents: q.MemberDiscountCents,
		AmountCents:         q.AmountCents,
		BillingCycle:        q.BillingCycle,
		ExpiresAt:           q.ExpiresAt.UTC().Format(time.RFC3339),
	}
}

// trafficOrderRequest 是 POST .../traffic_packages 的请求体。
type trafficOrderRequest struct {
	TrafficPackageID string  `json:"traffic_package_id"`
	QuoteID          *string `json:"quote_id"`
}

// handleCreateTrafficPackageOrder 创建流量包账单。
func (h *BillingHandler) handleCreateTrafficPackageOrder(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	// 幂等键先于 body 校验：缺键是资金写操作的第一道门。
	key, err := idempotencyKey(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	var body trafficOrderRequest
	if derr := httpx.DecodeJSON(w, r, &body, billingBodyLimit); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	order, err := h.traffic.Create(r.Context(), &TrafficOrderInput{
		ServiceID:        id,
		UserID:           userID,
		TrafficPackageID: body.TrafficPackageID,
		QuoteID:          body.QuoteID,
		IdempotencyKey:   key,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	writePlacedOrder(w, order)
}

// ── 升降配 ─────────────────────────────────────────────────────────────

// handlePreviewUpgrade 返回升降配报价。
func (h *BillingHandler) handlePreviewUpgrade(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	// target_spec_id 是契约必填的查询参数。
	specID, err := parseRequiredID(r.URL.Query().Get("target_spec_id"), "target_spec_id")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	quote, err := h.upgrade.Preview(r.Context(), &UpgradePreviewInput{
		ServiceID:    id,
		UserID:       userID,
		TargetSpecID: specID,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newUpgradeQuoteDTO(quote))
}

// upgradeQuoteDTO 是契约 `UpgradeQuote` 的对外表示（PriceQuote 的超集）。
type upgradeQuoteDTO struct {
	priceQuoteDTO
	ServiceID           string `json:"service_id"`
	TargetSpecID        string `json:"target_spec_id"`
	TargetSpecSummary   string `json:"target_spec_summary"`
	ProratedCreditCents int64  `json:"prorated_credit_cents"`
}

// newUpgradeQuoteDTO 映射升降配报价。
func newUpgradeQuoteDTO(q *UpgradeQuote) upgradeQuoteDTO {
	return upgradeQuoteDTO{
		priceQuoteDTO:       newPriceQuoteDTO(&q.PriceQuote),
		ServiceID:           strconv.FormatUint(q.ServiceID, 10),
		TargetSpecID:        strconv.FormatUint(q.TargetSpecID, 10),
		TargetSpecSummary:   q.TargetSpecSummary,
		ProratedCreditCents: q.ProratedCreditCents,
	}
}

// upgradeOrderRequest 是 POST .../upgrades 的请求体。
type upgradeOrderRequest struct {
	TargetSpecID string  `json:"target_spec_id"`
	QuoteID      *string `json:"quote_id"`
	UserCouponID *string `json:"user_coupon_id"`
}

// handleCreateUpgrade 创建升降配账单。
func (h *BillingHandler) handleCreateUpgrade(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	key, err := idempotencyKey(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	var body upgradeOrderRequest
	if derr := httpx.DecodeJSON(w, r, &body, billingBodyLimit); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	specID, err := parseRequiredID(body.TargetSpecID, "target_spec_id")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	couponID, err := parseOptionalIDString(body.UserCouponID, "user_coupon_id")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	order, err := h.upgrade.Create(r.Context(), &UpgradeOrderInput{
		ServiceID:      id,
		UserID:         userID,
		TargetSpecID:   specID,
		QuoteID:        body.QuoteID,
		UserCouponID:   couponID,
		IdempotencyKey: key,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	writePlacedOrder(w, order)
}

// writePlacedOrder 输出 201 + Location + 账单 DTO（与续费下单同形）。
func writePlacedOrder(w http.ResponseWriter, order *PlacedOrder) {
	location := fmt.Sprintf("/api/v1/client/billing/invoices/%d", order.InvoiceID)
	httpx.Created(w, location, newInvoiceDTO(order))
}

// ── 身份与错误 ─────────────────────────────────────────────────────────

// clientUserID 解析当前会员（与其它 handler 共用同一实现）。
func (h *BillingHandler) clientUserID(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	return requireClientUserID(w, r, h.claimsFrom)
}

// writeError 把用例错误映射为 RFC 9457 problem+json。
//
// 顺序即优先级：上游配置/故障 → 域哨兵（404/409/422）→ 其余 500。
// 与 `power_http.go` 的同名逻辑同口径，但**不处理**电源特有的并发冲突码。
func (h *BillingHandler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrUpstreamNotConfigured),
		errors.Is(err, plugincall.ErrPluginNotConfigured):
		writeProblemWithStatus(w, r,
			errs.New(CodeSVCUpstreamNotConfigured,
				"该服务未配置可用的上游插件（缺少上游绑定或 base_url），请联系运维核对").
				WithCause(err),
			http.StatusServiceUnavailable, "上游插件未配置")
	case errors.Is(err, plugincall.ErrUpstreamUnavailable):
		writeProblemWithStatus(w, r,
			errs.New(CodeSVCUpstreamUnavailable,
				"上游插件暂不可达（网络/超时/上游 5xx），请稍后重试").
				WithCause(err),
			http.StatusBadGateway, "上游插件不可达")
	case errors.Is(err, plugincall.ErrUpstreamRejected):
		// 上游拒绝：档位不可售/实例状态不匹配。调用方可以纠正（换档位/换商品）。
		errs.WriteProblem(w, r,
			errs.New(errs.CodePLTValidationFailed,
				"上游拒绝了本次请求（目标档位不可售或与实例状态不匹配）").WithCause(err))
	case errors.Is(err, plugincall.ErrCredentialUnavailable):
		// 凭据解密失败是**我方**配置问题：对外 500 且不外泄细节。
		errs.WriteProblem(w, r,
			errs.New(errs.CodePLTInternal, "上游凭据不可用").WithCause(err))
	case errors.Is(err, ErrUpgradeTargetNotFound):
		errs.WriteProblem(w, r,
			errs.New(errs.CodePLTValidationFailed, "目标规格不存在或已下架").WithCause(err))
	default:
		// 域哨兵（ErrServiceNotFound / ErrNotOwned → 404）与已登记业务错误。
		errs.WriteProblem(w, r, translateErr(err))
	}
}
