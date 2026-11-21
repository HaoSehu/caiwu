package upstream

// upstream 域**补全路由**的管理端 HTTP 层（3 条）。
//
// # 为什么单独一个 handler 与 Mount 方法
//
// `http.go` 的 `Handler.MountAdmin` 已在生产装配中被调用，而 `apiRoutes`
// （`cmd/api/routes.go`）是本批**禁改**文件，`verifyRouteTable` 会把「已注册但
// 不在表中」的路由判成装配错误并 panic。把三条新路由并进 `MountAdmin` 会让
// 生产启动即崩。因此沿用 `ServiceOpsHandler.MountAdminExtra` /
// `TicketExtraHandler.MountAdminExtra` 的既有先例：拆出独立的 `ExtraHandler`
// 与 `MountAdminExtra`，由协调者把路径同时写进 `apiRoutes` 与 `probeCovered`。
//
// # 路由（相对 `/api/v1`）
//
//	PATCH /admin/upstream/suppliers/{id}           修改供应商（adminUpdateSupplier）
//	GET   /admin/upstream/suppliers/{id}/balance   供应商余额（adminGetSupplierBalance）
//	GET   /admin/upstream/suppliers/{id}/products  供应商商品（adminListSupplierProducts）
//
// # 状态码（取自契约）
//
//	PATCH    200 / 404 / 409 / 422
//	balance  200 / 404 / 422 / 502
//	products 200 / 404 / 422 / 502
//
// 401（无令牌）与 403（跨端令牌）由本层的 `requireAdmin` 统一给出。
//
// # 响应不含 PII 与密钥
//
// 供应商 DTO 复用 `http.go` 的 `supplierDTO`（联系方式是**运营自己填的**业务
// 联络人，不是客户 PII，且用于回填编辑表单）。余额与商品 DTO 只挑契约字段：
// 上游响应里的账号名、密钥形态字段一律不带出——reader 契约已要求它们不出现在
// 返回值里，本层再做一次白名单式的字段搬运（不是透传上游结构）。
//
// # 502 的错误码
//
// `platform/errs` 没有 502 条目（本批不得改 `platform/`），往 `PLT_INTERNAL`
// 里塞会被渲染成 500。与同域 `UPS_SUPPLIER_CODE_TAKEN`（409）同一做法：
// 码值放本地，响应体仍用导出的 `errs.Problem` 构造，只在写出口按 502 输出。

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// CodeUPSRemoteUnavailable 是「供应商上游不可达」的业务错误码（502）。
//
// 语义：我方链路正常，是上游没接或响应不合约定。与 500 严格区分——
// 500 要改我方代码，502 要接客户端/查网络/找对方修接口。
// `platform/errs` 登记同名码后，删除本常量并改用 `errs.CodeUPSRemoteUnavailable`。
const CodeUPSRemoteUnavailable errs.Code = "UPS_REMOTE_UNAVAILABLE"

// ExtraDeps 是补全路由的依赖集合，任一为 nil 即拒绝构造（fail-closed）。
type ExtraDeps struct {
	// SupplierUpdates 提供供应商修改（PATCH）。
	SupplierUpdates *SupplierUpdateService
	// Remote 提供上游实时取数（余额 / 商品目录）。
	Remote *SupplierRemoteService
	// ClaimsFrom 从 context 读取已校验的 claims（与 http.go 同一注入点）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// ExtraHandler 是 3 条补全端点的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewExtraHandler 构造。
type ExtraHandler struct {
	updates    *SupplierUpdateService
	remote     *SupplierRemoteService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewExtraHandler 构造处理器；任一依赖为 nil 即拒绝（fail-closed）。
func NewExtraHandler(deps ExtraDeps) (*ExtraHandler, error) {
	switch {
	case deps.SupplierUpdates == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"upstream: ExtraDeps.SupplierUpdates 不能为 nil（否则无法修改供应商）")
	case deps.Remote == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"upstream: ExtraDeps.Remote 不能为 nil（否则无法查询上游余额/商品）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"upstream: ExtraDeps.ClaimsFrom 不能为 nil（否则无法取当前操作人）")
	}
	return &ExtraHandler{
		updates:    deps.SupplierUpdates,
		remote:     deps.Remote,
		claimsFrom: deps.ClaimsFrom,
	}, nil
}

// MountAdminExtra 注册 3 条管理端补全路由（装配层负责套 `requireAuth(admin)`）。
//
// `{id}` 必须逐字保留：spectest 按字符串精确比对路径。
func (h *ExtraHandler) MountAdminExtra(r chi.Router) {
	r.Patch("/admin/upstream/suppliers/{id}", h.handleUpdateSupplier)
	r.Get("/admin/upstream/suppliers/{id}/balance", h.handleGetSupplierBalance)
	r.Get("/admin/upstream/suppliers/{id}/products", h.handleListSupplierProducts)
}

// Routes 返回包含本组路由的子路由器（仅供测试）。
//
// 生产装配调用 MountAdminExtra；**不要**同时把两者挂到同一 router（chi panic）。
func (h *ExtraHandler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountAdminExtra(r)
	return r
}

// ── 修改供应商 ──────────────────────────────────────────────────────────

// handleUpdateSupplier 处理 PATCH /admin/upstream/suppliers/{id}。
//
// `name` / `code` 按契约必填（PATCH 复用 `SupplierInput`）：缺席返回
// 422 字段错误，而不是「保持现值」——静默保留会让客户端以为改名成功。
func (h *ExtraHandler) handleUpdateSupplier(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	var body updateSupplierRequest
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	patch, perr := body.toPatch()
	if perr != nil {
		h.writeError(w, r, perr)
		return
	}

	updated, err := h.updates.Update(ctx, id, &patch)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if updated == nil {
		h.writeError(w, r, errs.New(errs.CodePLTInternal, "upstream: 供应商修改服务返回空结果"))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newSupplierDTO(updated))
}

// ── 余额 / 商品 ─────────────────────────────────────────────────────────

// handleGetSupplierBalance 处理 GET /admin/upstream/suppliers/{id}/balance。
func (h *ExtraHandler) handleGetSupplierBalance(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	balance, err := h.remote.Balance(ctx, id)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if balance == nil {
		h.writeError(w, r, errs.New(errs.CodePLTInternal, "upstream: 余额服务返回空结果"))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newSupplierBalanceDTO(balance))
}

// handleListSupplierProducts 处理 GET /admin/upstream/suppliers/{id}/products。
//
// 分页默认 20、上限 100（契约 `Page` / `PageSize` 参数）；越界页返回空列表
// 而不是 422——翻页翻过了头不是参数错误（与供应商列表同一口径）。
func (h *ExtraHandler) handleListSupplierProducts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	preq, err := httpx.ParsePage(r, int(defaultSupplierPageSize), nil)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	preq = clampPage(preq)

	page, err := h.remote.Products(ctx, id, clampToInt32(preq.Page), clampToInt32(preq.PageSize))
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if page == nil {
		h.writeError(w, r, errs.New(errs.CodePLTInternal, "upstream: 商品服务返回空结果"))
		return
	}

	items := make([]upstreamProductDTO, 0, len(page.Items))
	for i := range page.Items {
		items = append(items, newUpstreamProductDTO(&page.Items[i]))
	}
	// meta 用服务层归一化后的 page/page_size：客户端传 page_size=1000 时实际
	// 返回的是 100，meta 必须说 100，否则 links 会指向不存在的页。
	preq.Page = int(page.Page)
	preq.PageSize = int(page.PageSize)
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, safeInt(page.Total), items, r))
}

// ── 身份 ────────────────────────────────────────────────────────────────

// requireAdmin 校验管理端令牌（与 http.go 同口径：缺失 401，跨端 403）。
//
// `claimsFrom` 为 nil 说明用了零值 handler（绕过构造函数）：这是**装配错误**，
// 返回 500 而不是 panic——panic 会被 HTTP 兜底成 500 但丢失错误码与日志，
// 而这里能明确说「handler 未初始化」。
func (h *ExtraHandler) requireAdmin(ctx context.Context) error {
	if h == nil || h.claimsFrom == nil {
		return errs.New(errs.CodePLTInternal,
			"upstream: ExtraHandler 未初始化（必须用 NewExtraHandler 构造）")
	}
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	return authz.RequireType(c, authz.TypAdmin)
}

// ── 请求体 ──────────────────────────────────────────────────────────────

// updateSupplierRequest 是修改供应商的请求体（`SupplierInput` 的形状）。
//
// 可空字段用 `OptionalString` 承载三态（未提交 / null / 有值），见
// supplier_write.go 的注释。Status / SortOrder 用指针：0 是合法值。
type updateSupplierRequest struct {
	Name         *string        `json:"name"`
	Code         *string        `json:"code"`
	ContactName  OptionalString `json:"contact_name"`
	ContactPhone OptionalString `json:"contact_phone"`
	ContactEmail OptionalString `json:"contact_email"`
	Website      OptionalString `json:"website"`
	Status       *int           `json:"status"`
	SortOrder    *int32         `json:"sort_order"`
	Notes        OptionalString `json:"notes"`
}

// toPatch 把请求体映射成领域补丁。
//
// 只做传输层校验：name/code 必填、status 闭集。其余格式（长度、邮箱形态、
// URL 合法性）由 `Supplier.Validate` 统一判定，避免同一规则两处各写一份。
func (b *updateSupplierRequest) toPatch() (SupplierPatch, error) {
	if b.Name == nil || strings.TrimSpace(*b.Name) == "" {
		return SupplierPatch{}, invalidField("name", "不能为空（PATCH 复用 SupplierInput，name 为必填）")
	}
	if b.Code == nil || strings.TrimSpace(*b.Code) == "" {
		return SupplierPatch{}, invalidField("code", "不能为空（PATCH 复用 SupplierInput，code 为必填且不可修改）")
	}

	var status *SupplierStatus
	if b.Status != nil {
		parsed, perr := parseSupplierStatus(*b.Status)
		if perr != nil {
			return SupplierPatch{}, perr
		}
		status = &parsed
	}

	return SupplierPatch{
		Name:         *b.Name,
		Code:         *b.Code,
		ContactName:  b.ContactName,
		ContactPhone: b.ContactPhone,
		ContactEmail: b.ContactEmail,
		Website:      b.Website,
		Status:       status,
		SortOrder:    b.SortOrder,
		Notes:        b.Notes,
	}, nil
}

// ── 响应 DTO ────────────────────────────────────────────────────────────

// supplierBalanceDTO 是契约 `SupplierBalance` 的对外表示。
//
// `Available` 保留上游原文（不同 provider 的单位与精度各不相同，见 remote.go）；
// `*_cents` 可空——上游给不出整数分时留 null，绝不猜一个数字。
type supplierBalanceDTO struct {
	Currency         string  `json:"currency"`
	Available        string  `json:"available"`
	AvailableCents   *int64  `json:"available_cents,omitempty"`
	CreditLimitCents *int64  `json:"credit_limit_cents,omitempty"`
	UpdatedAt        *string `json:"updated_at"`
}

// newSupplierBalanceDTO 把领域余额映射为响应 DTO。
func newSupplierBalanceDTO(b *RemoteBalance) supplierBalanceDTO {
	return supplierBalanceDTO{
		Currency:         b.Currency,
		Available:        b.Available,
		AvailableCents:   b.AvailableCents,
		CreditLimitCents: b.CreditLimitCents,
		UpdatedAt:        formatOptionalTime(&b.UpdatedAt),
	}
}

// upstreamProductDTO 是契约 `UpstreamProduct` 的对外表示（白名单搬运，非透传）。
type upstreamProductDTO struct {
	RemoteID   string  `json:"remote_id"`
	Name       string  `json:"name"`
	PriceCents *int64  `json:"price_cents,omitempty"`
	Stock      *int32  `json:"stock,omitempty"`
	Region     *string `json:"region,omitempty"`
}

// newUpstreamProductDTO 把上游商品映射为响应 DTO。
func newUpstreamProductDTO(p *RemoteProduct) upstreamProductDTO {
	return upstreamProductDTO{
		RemoteID:   p.RemoteID,
		Name:       p.Name,
		PriceCents: p.PriceCents,
		Stock:      p.Stock,
		Region:     p.Region,
	}
}

// ── 错误映射 ────────────────────────────────────────────────────────────

// writeError 把服务层错误映射为 RFC 9457 problem+json。
//
// 顺序：
//  1. 上游不可达 / 响应不合约定（哨兵，可能被多层 `%w` 包装）→ **502**；
//  2. 编码冲突哨兵 → **409**（与 `http.go` 的创建路径同一口径）；
//  3. 已登记的业务错误（`errs.As` 命中）原样输出（404 / 422 已分好类）；
//  4. 其余一律归一为 PLT_INTERNAL（detail 不对外泄露）。
func (h *ExtraHandler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrRemoteUnavailable), errors.Is(err, ErrRemoteBadPayload):
		writeProblemWithStatus(w, r,
			errs.New(CodeUPSRemoteUnavailable, remoteUnavailableDetail(err)).
				WithCause(err),
			http.StatusBadGateway, "上游供应商不可达")
	case errors.Is(err, ErrSupplierCodeTaken):
		writeProblemWithStatus(w, r, supplierCodeTakenError(), http.StatusConflict, "供应商编码已被占用")
	default:
		errs.WriteProblem(w, r, err)
	}
}

// remoteUnavailableDetail 构造面向运维的 502 说明。
//
// 按哨兵区分两种缺口（**不能用字符串匹配**：`*errs.Error` 的 Error() 不含
// cause 文本，且 cause 可能被多层 `%w` 包装）：
//   - 响应不合约定 → 指向上游接口版本/适配器；
//   - 客户端未接入或不可达 → 指向部署配置与网络。
//
// 不回显上游原始响应体：它可能含凭据或账号名。
func remoteUnavailableDetail(err error) string {
	if errors.Is(err, ErrRemoteBadPayload) {
		return "上游响应不符合约定，已拒绝下发：请核对供应商适配器与对方接口版本"
	}
	return "供应商上游客户端未接入或暂不可达：请检查上游插件绑定、网络与对方服务状态"
}
