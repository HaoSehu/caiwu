package catalog

// 本文件是 catalog 域的 HTTP 层（C-CAT-020 的只读端点）。
//
// 职责边界（《重构任务文档》第二节）：handler 只做
// 「解析请求 → 调服务 → 写响应」，不含业务逻辑；状态判断、分页归一化、
// 错误分类都在域服务里完成，这里只做传输层映射。
//
// # 鉴权边界（本文件最重要的一条）
//
// `/site/*` 是**公开路由**，**不得**套鉴权中间件，handler 也**不读 claims**
// （匿名请求没有 claims，读它只会换来 401 或者 nil 解引用）。
// `/client/*` 与 `/admin/*` 的路由由装配层包上 `requireAuth`，claims 由
// 中间件写入 context，handler 经 Deps.ClaimsFrom 只读获取。
//
// # 响应约定（API-DESIGN.md §1）
//
//   - 成功：直接返回数据；列表用 `{data, meta, links}`（httpx.NewPage）
//   - 失败：一律 `errs.WriteProblem`（RFC 9457 problem+json），禁手写错误 JSON
//   - 金额：整数分，JSON 里仍是数字（`int64`），不转字符串、不转 float
//   - ID：对外用字符串（避免 JS 精度丢失），内部仍是 uint64
//
// 本文件不导出任何业务逻辑，也不做 SQL —— 仓储实现由 `cmd/` 注入。

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// siteCacheControl 是 `/site/*` 的缓存策略（API-DESIGN.md §2.4 的 SEO 门禁：
// 官网在构建期/边缘缓存取数，首屏不依赖客户端 JS）。
const siteCacheControl = "public, s-maxage=60, stale-while-revalidate=300"

// pathParamID 是 chi 路由里的 ID 参数名。
const pathParamID = "id"

// AdminProductQuery 是管理端商品列表的查询条件。
//
// Status / GroupID 为 nil 表示「不过滤」——管理端默认要看到含下架的全部商品，
// 这与 `/site/products` 只列上架商品的语义刻意不同。
type AdminProductQuery struct {
	Page     int32
	PageSize int32
	Status   *ProductStatus
	GroupID  *uint64
}

// AdminProductLister 是管理端商品列表能力（含下架商品）。
//
// 之所以单独定义接口而不是扩 `ProductRepository`：站点售卖路径与管理端
// 运营路径的可见性判据本来就不同，混成一个方法会让「列表是否含下架」
// 取决于调用方记得传哪个布尔值。返回 items 必须非 nil 由本层兜底。
type AdminProductLister interface {
	ListProducts(ctx context.Context, q AdminProductQuery) ([]Product, int64, error)
}

// Deps 是 HTTP 层的依赖集合。
//
// ClaimsFrom 由装配层注入（生产实现即 `authz.ClaimsFrom`，见 B1 批次），
// 这样本包只依赖已校验的 claims，不自己解析令牌、也不自造 context key。
type Deps struct {
	Products      *ProductService
	Groups        *GroupService
	Services      *ServiceService
	AdminProducts AdminProductLister
	ClaimsFrom    func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是 catalog 域的 HTTP handler。
//
// 零值不可用；必须以 NewHandler 构造（fail-closed）。
type Handler struct {
	products      *ProductService
	groups        *GroupService
	services      *ServiceService
	adminProducts AdminProductLister
	claimsFrom    func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 handler。
//
// **nil 即拒**：任一依赖为空都返回错误，而不是等到第一个请求才 panic。
// 漏注入属于装配错误，必须在启动阶段暴露。
func NewHandler(deps Deps) (*Handler, error) {
	switch {
	case deps.Products == nil:
		return nil, errs.New(errs.CodePLTInternal, "catalog: Deps.Products 不能为 nil（handler 装配缺失）")
	case deps.Groups == nil:
		return nil, errs.New(errs.CodePLTInternal, "catalog: Deps.Groups 不能为 nil（handler 装配缺失）")
	case deps.Services == nil:
		return nil, errs.New(errs.CodePLTInternal, "catalog: Deps.Services 不能为 nil（handler 装配缺失）")
	case deps.AdminProducts == nil:
		return nil, errs.New(errs.CodePLTInternal, "catalog: Deps.AdminProducts 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "catalog: Deps.ClaimsFrom 不能为 nil（handler 装配缺失）")
	}
	return &Handler{
		products:      deps.Products,
		groups:        deps.Groups,
		services:      deps.Services,
		adminProducts: deps.AdminProducts,
		claimsFrom:    deps.ClaimsFrom,
	}, nil
}

// MountSite 注册公开站点路由，路径相对 `/api/v1` 挂载点。
//
// **不得**在外层套鉴权中间件：官网是匿名可见的。
func (h *Handler) MountSite(r chi.Router) {
	r.Get("/site/products", h.handleSiteListProducts)
	r.Get("/site/products/{id}", h.handleSiteGetProduct)
	r.Get("/site/product_groups", h.handleSiteProductGroups)
}

// MountClient 注册客户端路由（装配层负责套 requireAuth(client)）。
func (h *Handler) MountClient(r chi.Router) {
	r.Get("/client/services", h.handleClientListServices)
	r.Get("/client/services/{id}", h.handleClientGetService)
}

// MountAdmin 注册管理端路由（装配层负责套 requireAuth(admin)）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/catalog/products", h.handleAdminListProducts)
}

// ── /site ──

// handleSiteListProducts 列出上架商品（公开，匿名可读）。
func (h *Handler) handleSiteListProducts(w http.ResponseWriter, r *http.Request) {
	preq, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	res, err := h.products.ListOnSale(r.Context(), clampToInt32(preq.Page), clampToInt32(preq.PageSize))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	items := make([]productResponse, 0, len(res.Items))
	for i := range res.Items {
		items = append(items, newProductResponse(&res.Items[i]))
	}

	preq.Page = int(res.Page)
	preq.PageSize = int(res.PageSize)
	setSiteCacheHeaders(w)
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, safeInt(res.Total), items, r))
}

// handleSiteGetProduct 读取公开商品详情（公开，匿名可读）。
func (h *Handler) handleSiteGetProduct(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	p, err := h.products.Get(r.Context(), id)
	if err != nil {
		errs.WriteProblem(w, r, classifyProductError(err))
		return
	}

	setSiteCacheHeaders(w)
	httpx.WriteJSON(w, http.StatusOK, newProductResponse(p))
}

// handleSiteProductGroups 返回三级商品分组树（公开，匿名可读）。
func (h *Handler) handleSiteProductGroups(w http.ResponseWriter, r *http.Request) {
	tree, err := h.groups.BuildTree(r.Context())
	if err != nil {
		// GroupTreeError 的 Unwrap 携带 CAT_GROUP_TREE_INVALID（422），
		// detail 里是逐节点问题清单，正是运营需要的信息。
		errs.WriteProblem(w, r, err)
		return
	}

	setSiteCacheHeaders(w)
	httpx.WriteJSON(w, http.StatusOK, groupTreeResponse{Groups: nodesFromTree(tree)})
}

// ── /client ──

// clientUserID 从 claims 解析当前会员 ID。
//
// 用户身份**只**来自中间件写入的 claims；解析失败一律 403，绝不 fallback 到 0
// （0 会命中「用户 0 的服务」这类越权读取）。
//
// 抽成方法而不是每个 handler 重复：控制台 20+ 个端点都要同一个校验，
// 各写一份必然漂移（有的忘了判 0，有的把 401 写成 500）。
func (h *Handler) clientUserID(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	claims, ok := h.claimsFrom(r.Context())
	if !ok || claims == nil || claims.Subject == "" {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, "缺少有效的访问令牌"))
		return 0, false
	}
	userID, parseErr := strconv.ParseUint(claims.Subject, 10, 64)
	if parseErr != nil || userID == 0 {
		errs.WriteProblem(w, r,
			errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的用户 ID"))
		return 0, false
	}
	return userID, true
}

// handleClientListServices 列出当前用户的服务实例。
func (h *Handler) handleClientListServices(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}

	preq, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	res, err := h.services.ListByUser(r.Context(), userID,
		clampToInt32(preq.Page), clampToInt32(preq.PageSize))
	if err != nil {
		errs.WriteProblem(w, r, classifyServiceError(err))
		return
	}

	items := make([]serviceResponse, 0, len(res.Items))
	for i := range res.Items {
		items = append(items, newServiceResponse(&res.Items[i]))
	}

	preq.Page = int(res.Page)
	preq.PageSize = int(res.PageSize)
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, safeInt(res.Total), items, r))
}

// handleClientGetService 返回当前用户某个服务实例的详情。
//
// 归属校验在此处而不是仓储：仓储的 Get 不按用户过滤（管理端也要用），
// 若把归属判断下推到 SQL，管理端与会员端就得各写一份查询。
// 不属于当前用户时返回**404 而非 403**——403 会泄露「这个 ID 存在但不是你的」。
func (h *Handler) handleClientGetService(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}

	idText := chi.URLParam(r, "id")
	id, err := strconv.ParseUint(idText, 10, 64)
	if err != nil || id == 0 {
		errs.WriteProblem(w, r, errs.Newf(errs.CodePLTValidationFailed, "服务 ID 非法: %q", idText))
		return
	}

	svc, err := h.services.Get(r.Context(), id)
	if err != nil {
		errs.WriteProblem(w, r, classifyServiceError(err))
		return
	}
	if svc.UserID != userID {
		// 与「不存在」同响应：不暴露他人服务的存在性。
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "服务不存在"))
		return
	}

	httpx.WriteJSON(w, http.StatusOK, newServiceDetailResponse(svc))
}

// ── /admin ──

// handleAdminListProducts 列出管理端商品（默认含下架）。
func (h *Handler) handleAdminListProducts(w http.ResponseWriter, r *http.Request) {
	preq, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	status, err := parseProductStatus(r.URL.Query().Get("status"))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	groupID, err := parseOptionalID(r.URL.Query().Get("group_id"))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	items, total, err := h.adminProducts.ListProducts(r.Context(), AdminProductQuery{
		Page:     clampToInt32(preq.Page),
		PageSize: clampToInt32(preq.PageSize),
		Status:   status,
		GroupID:  groupID,
	})
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	out := make([]productResponse, 0, len(items))
	for i := range items {
		out = append(out, newProductResponse(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, safeInt(total), out, r))
}

// ── 请求解析 ──

// pathID 解析路径里的 `{id}`。
func pathID(r *http.Request) (uint64, error) {
	return parseRequiredID(chi.URLParam(r, pathParamID), pathParamID)
}

// parseRequiredID 解析必填的正整数 ID。
func parseRequiredID(raw, field string) (uint64, error) {
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 {
		return 0, errs.Newf(errs.CodePLTValidationFailed, "%s 必须是正整数", field).
			WithFields(errs.FieldError{Field: field, Message: "必须是正整数"})
	}
	return id, nil
}

// parseOptionalID 解析可选的正整数 ID（空串表示不过滤）。
//
// 错误信息固定写 "group_id"：本函数目前只服务这一个过滤条件。
// 若将来有第二个调用点，再补 field 参数。
func parseOptionalID(raw string) (*uint64, error) {
	if raw == "" {
		return nil, nil
	}
	id, err := parseRequiredID(raw, "group_id")
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// parseProductStatus 解析可选的商品状态过滤条件。
func parseProductStatus(raw string) (*ProductStatus, error) {
	if raw == "" {
		return nil, nil
	}
	s := ProductStatus(raw)
	if !s.Valid() {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "status 非法：%q", raw).
			WithFields(errs.FieldError{Field: "status", Message: "只允许 on_sale / off_sale / sold_out"})
	}
	return &s, nil
}

// ── 错误分类 ──

// classifyProductError 把域哨兵错误映射为业务错误码。
func classifyProductError(err error) error {
	if errors.Is(err, ErrProductNotFound) {
		return errs.New(errs.CodeCATProductNotFound, "商品不存在或已删除")
	}
	return err
}

// classifyServiceError 把服务实例哨兵错误映射为业务错误码。
func classifyServiceError(err error) error {
	if errors.Is(err, ErrServiceNotFound) {
		return errs.New(errs.CodePLTNotFound, "服务实例不存在")
	}
	return err
}

// ── 响应映射 ──

// productResponse 是商品的对外表示（公开端与管理端共用）。
//
// 金额字段都是整数分；ID 为字符串以避开 JS 精度问题。
// 不暴露 DeletedAt / ActiveReleaseID 等运营内部字段。
type productResponse struct {
	ID                  string           `json:"id"`
	Name                string           `json:"name"`
	GroupID             *string          `json:"group_id"`
	ProductType         string           `json:"product_type"`
	ServiceType         *string          `json:"service_type"`
	ConsoleTemplate     string           `json:"console_template"`
	PurchaseTemplateKey *string          `json:"purchase_template_key"`
	DisplayName         *string          `json:"display_name"`
	Remark              *string          `json:"remark"`
	PricingCents        map[string]int64 `json:"pricing_cents"`
	SetupFeeCents       int64            `json:"setup_fee_cents"`
	Stock               int32            `json:"stock"`
	Status              string           `json:"status"`
	SortOrder           int32            `json:"sort_order"`
	AutoSetup           bool             `json:"auto_setup"`
	ConfigOptions       json.RawMessage  `json:"config_options,omitempty"`
	PurchaseRequires    json.RawMessage  `json:"purchase_requires,omitempty"`
}

// newProductResponse 把领域商品映射为响应 DTO。
func newProductResponse(p *Product) productResponse {
	pricing := make(map[string]int64, len(p.PricingCents))
	for cycle, cents := range p.PricingCents {
		pricing[string(cycle)] = cents
	}
	return productResponse{
		ID:                  formatID(p.ID),
		Name:                p.Name,
		GroupID:             formatOptionalID(p.GroupID),
		ProductType:         p.ProductTypeCode,
		ServiceType:         p.ServiceTypeCode,
		ConsoleTemplate:     p.ConsoleTemplate,
		PurchaseTemplateKey: p.PurchaseTemplateKey,
		DisplayName:         p.CustomDisplayName,
		Remark:              p.Remark,
		PricingCents:        pricing,
		SetupFeeCents:       p.SetupFeeCents,
		Stock:               p.Stock,
		Status:              string(p.EffectiveStatus()),
		SortOrder:           p.SortOrder,
		AutoSetup:           p.AutoSetup,
		ConfigOptions:       safeRawJSON(p.ConfigOptions),
		PurchaseRequires:    safeRawJSON(p.PurchaseRequires),
	}
}

// serviceDetailResponse 是控制台详情页的对外表示。
//
// **同样不含 ProvisionData**：其中是加密凭据（connection_secret / password）。
// 控制台所需的运行态信息必须由 provisioning 域通过独立端点提供，
// 而不是把整块 provision_data 透传给前端。
//
// 只暴露 `catalog_services` 这一张表里真实存在的字段；
// 商品名、规格等需要 JOIN `catalog_products`，由后续端点按需补。
type serviceDetailResponse struct {
	serviceResponse
	OrderID   *string `json:"order_id"`
	InvoiceID *string `json:"invoice_id"`
	Remark    *string `json:"remark"`
	UpdatedAt *string `json:"updated_at"`
}

// newServiceDetailResponse 在列表 DTO 之上补齐详情字段。
func newServiceDetailResponse(s *Service) serviceDetailResponse {
	return serviceDetailResponse{
		serviceResponse: newServiceResponse(s),
		OrderID:         formatOptionalID(s.OrderID),
		InvoiceID:       formatOptionalID(s.InvoiceID),
		Remark:          s.Remark,
		UpdatedAt:       formatTime(s.UpdatedAt),
	}
}

// serviceResponse 是服务实例的对外表示。
//
// **不含 ProvisionData**：其中是加密凭据，绝不能出现在客户端响应里。
type serviceResponse struct {
	ID              string  `json:"id"`
	ProductID       string  `json:"product_id"`
	Name            string  `json:"name"`
	Domain          string  `json:"domain"`
	BillingCycle    string  `json:"billing_cycle"`
	AmountCents     int64   `json:"amount_cents"`
	Status          string  `json:"status"`
	ExpiresAt       *string `json:"expires_at"`
	AutoRenew       bool    `json:"auto_renew"`
	SuspendedReason *string `json:"suspended_reason"`
	CreatedAt       *string `json:"created_at"`
}

// newServiceResponse 把领域服务实例映射为响应 DTO。
func newServiceResponse(s *Service) serviceResponse {
	return serviceResponse{
		ID:              formatID(s.ID),
		ProductID:       formatID(s.ProductID),
		Name:            s.Name,
		Domain:          s.Domain,
		BillingCycle:    string(s.BillingCycle),
		AmountCents:     s.AmountCents,
		Status:          string(s.Status),
		ExpiresAt:       formatTime(s.ExpiresAt),
		AutoRenew:       s.AutoRenew,
		SuspendedReason: s.SuspendedReason,
		CreatedAt:       formatTime(s.CreatedAt),
	}
}

// groupTreeResponse 是公开分组树的响应体。
type groupTreeResponse struct {
	Groups []groupNodeResponse `json:"groups"`
}

// groupNodeResponse 是分组树节点（三级共用同一形状，children 为空表示叶子）。
type groupNodeResponse struct {
	ID          string              `json:"id"`
	Level       int                 `json:"level"`
	ParentID    *string             `json:"parent_id"`
	Code        *string             `json:"code"`
	ProductType *string             `json:"product_type"`
	Name        string              `json:"name"`
	Slug        *string             `json:"slug"`
	Description *string             `json:"description"`
	Icon        *string             `json:"icon"`
	BannerImage *string             `json:"banner_image"`
	SortOrder   int32               `json:"sort_order"`
	Visible     bool                `json:"visible"`
	System      bool                `json:"system"`
	Children    []groupNodeResponse `json:"children"`
}

// nodesFromTree 把组装好的三级树映射为响应节点。
func nodesFromTree(tree *GroupTree) []groupNodeResponse {
	if tree == nil {
		return []groupNodeResponse{}
	}
	out := make([]groupNodeResponse, 0, len(tree.Level1))
	for _, l1 := range tree.Level1 {
		n1 := newNodeResponse(&l1.Group)
		n1.Children = make([]groupNodeResponse, 0, len(l1.Children))
		for _, l2 := range l1.Children {
			n2 := newNodeResponse(&l2.Group)
			n2.Children = make([]groupNodeResponse, 0, len(l2.Children))
			for _, l3 := range l2.Children {
				n2.Children = append(n2.Children, newNodeResponse(&l3.Group))
			}
			n1.Children = append(n1.Children, n2)
		}
		out = append(out, n1)
	}
	return out
}

// newNodeResponse 映射单个分组节点。
func newNodeResponse(g *ProductGroup) groupNodeResponse {
	return groupNodeResponse{
		ID:          formatID(g.ID),
		Level:       int(g.Level),
		ParentID:    formatOptionalID(g.ParentID),
		Code:        g.Code,
		ProductType: g.ProductTypeCode,
		Name:        g.Name,
		Slug:        g.Slug,
		Description: g.Description,
		Icon:        g.Icon,
		BannerImage: g.BannerImage,
		SortOrder:   g.SortOrder,
		Visible:     g.Visible,
		System:      g.System,
		Children:    []groupNodeResponse{},
	}
}

// ── 小工具 ──

// formatID 把内部 ID 转成对外的字符串形式。
func formatID(id uint64) string {
	return strconv.FormatUint(id, 10)
}

// formatOptionalID 把可空 ID 转成对外形式。
func formatOptionalID(id *uint64) *string {
	if id == nil {
		return nil
	}
	s := formatID(*id)
	return &s
}

// formatTime 把可空时间格式化为 RFC 3339（带时区偏移）。
func formatTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.Format(time.RFC3339)
	return &s
}

// safeRawJSON 过滤空的或非法的 JSON 原文。
//
// 直接透传非法 JSON 会让 encoding/json 在写响应时失败，且此时状态码已发出，
// 客户端只会拿到半截 body —— 宁可少一个可选字段。
func safeRawJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || !json.Valid(raw) {
		return nil
	}
	return raw
}

// clampToInt32 把分页参数夹到 int32 正区间，避免 int→int32 回绕成负值。
func clampToInt32(n int) int32 {
	if n < 1 {
		return 1
	}
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(n)
}

// safeInt 把 int64 总数夹到 int 区间。
func safeInt(n int64) int {
	if n < 0 {
		return 0
	}
	if n > math.MaxInt {
		return math.MaxInt
	}
	return int(n)
}

// setSiteCacheHeaders 设置公开站点端点的缓存头。
func setSiteCacheHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", siteCacheControl)
}
