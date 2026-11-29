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
	"strings"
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

// AdminProductSummary 是商品目录页头部的七项计数。
//
// 与旧后台 `AdminProductSummaryStatsResource` 逐字对应。全部是**全量**口径
// （含已删商品），因为管理端要能看到「有 N 个已删商品待恢复」。
type AdminProductSummary struct {
	FirstGroupsTotal  int64
	SecondGroupsTotal int64
	ThirdGroupsTotal  int64
	ProductsTotal     int64
	ProductsDeleted   int64
	ProductsActive    int64
	ProductsLowStock  int64
}

// AdminProductSummarizer 是商品概览的只读能力。
type AdminProductSummarizer interface {
	ProductSummary(ctx context.Context) (AdminProductSummary, error)
}

// AdminProductDisplay 是管理端商品列表的展示行：商品本体 + JOIN 出来的分组与服务数。
//
// 分离而不是把这些字段塞进 `Product`：`Product` 是领域模型，分组名与服务数
// 都是**跨表聚合的展示投影**，不属于商品本身的不变量。
type AdminProductDisplay struct {
	Product Product
	// MonthlyPriceCents 是 monthly 周期价（分）；无该周期价时为 nil。
	MonthlyPriceCents *int64
	// ServicesCount / ActiveServices 是该商品下已开通的服务数与其中运行中的数量。
	ServicesCount  int64
	ActiveServices int64
	// 分组链（三级可为空：商品可能只挂在二级分组下）。
	FirstGroupID    *uint64
	FirstGroupName  *string
	SecondGroupID   *uint64
	SecondGroupName *string
	ThirdGroupName  *string
	// IsDeleted 报告是否软删（管理端列表默认含已删，前端需要标记）。
	IsDeleted bool
}

// AdminProductDisplayLister 是带展示字段的管理端商品列表能力。
//
// 与 AdminProductLister 并存：后者是纯商品行查询，被既有调用方与测试复用；
// 本接口多查三张分组表 + 一次服务计数，只服务商品目录页。
type AdminProductDisplayLister interface {
	ListProductsForDisplay(ctx context.Context, q AdminProductQuery) ([]AdminProductDisplay, int64, error)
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
	// Runtime 读上游运行态（provisioning 域实现）。
	//
	// **可为 nil**：未接线时 power_state 端点降级为 unknown，而不是 500。
	// 这是本包唯一的可选依赖——运行态是锦上添花，缺它不该让整个商品/服务域失效。
	Runtime ServiceRuntimeReader
	// AdminProductDisplay 读带分组名与服务数的管理端商品目录。
	//
	// **可为 nil**：未注入时管理端列表退回纯商品行（少分组名/服务数），
	// 而不是让整个商品域不可用。
	AdminProductDisplay AdminProductDisplayLister
	// AdminProductSummary 读商品目录页的计数；可为 nil（未注入时 summary 端点 500）。
	AdminProductSummary AdminProductSummarizer
}

// Handler 是 catalog 域的 HTTP handler。
//
// 零值不可用；必须以 NewHandler 构造（fail-closed）。
type Handler struct {
	products            *ProductService
	groups              *GroupService
	services            *ServiceService
	adminProducts       AdminProductLister
	adminProductDisplay AdminProductDisplayLister
	adminProductSummary AdminProductSummarizer
	runtime             ServiceRuntimeReader
	claimsFrom          func(ctx context.Context) (*authz.Claims, bool)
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
		products:            deps.Products,
		groups:              deps.Groups,
		services:            deps.Services,
		adminProducts:       deps.AdminProducts,
		adminProductDisplay: deps.AdminProductDisplay,
		adminProductSummary: deps.AdminProductSummary,
		runtime:             deps.Runtime,
		claimsFrom:          deps.ClaimsFrom,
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

// overviewMaxGroups 是概览返回的分组上限（超出并入「其它」）。
const overviewMaxGroups = 5

// handleClientServicesOverview 返回当前用户服务的分组概览。
//
// 按商品类型（product_type）聚合，取前 5 个，其余并入 `other`（is_fallback=true）。
// 只统计未终止的服务——终止态是历史凭证，算进来会让「我有 20 台」与实际不符。
func (h *Handler) handleClientServicesOverview(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}

	// 「即将到期」的窗口固定 30 天，与 spec 的 expiring_count 描述一致。
	expiringBefore := time.Now().UTC().Add(30 * 24 * time.Hour)
	rows, err := h.services.CountByProductType(r.Context(), userID, expiringBefore)
	if err != nil {
		errs.WriteProblem(w, r, classifyServiceError(err))
		return
	}

	out := make([]serviceGroupOverviewDTO, 0, len(rows)+1)
	var restTotal, restExpiring int64
	for i, row := range rows {
		if i < overviewMaxGroups {
			out = append(out, serviceGroupOverviewDTO{
				Code: row.Code, Name: groupDisplayName(row.Code),
				Count: safeInt(row.Total), ExpiringCount: safeInt(row.Expiring),
				IsFallback: false,
			})
			continue
		}
		restTotal += row.Total
		restExpiring += row.Expiring
	}
	if restTotal > 0 {
		out = append(out, serviceGroupOverviewDTO{
			Code: "other", Name: "其它服务",
			Count: safeInt(restTotal), ExpiringCount: safeInt(restExpiring),
			IsFallback: true,
		})
	}

	httpx.WriteJSON(w, http.StatusOK, struct {
		Data []serviceGroupOverviewDTO `json:"data"`
	}{Data: out})
}

// serviceGroupOverviewDTO 是概览的一个分组。
type serviceGroupOverviewDTO struct {
	Code          string `json:"code"`
	Name          string `json:"name"`
	Count         int    `json:"count"`
	ExpiringCount int    `json:"expiring_count"`
	IsFallback    bool   `json:"is_fallback"`
}

// groupDisplayName 把商品类型代码转成展示名。
//
// 未知类型原样返回代码：新增商品类型时不该因为没登记展示名就显示空白。
func groupDisplayName(code string) string {
	if name, ok := productTypeLabels[code]; ok {
		return name
	}
	return code
}

// productTypeLabels 是已知商品类型的展示名。
var productTypeLabels = map[string]string{
	"cloud_server": "云服务器",
	"game_cloud":   "游戏云",
	"vps":          "VPS",
	"dedicated":    "独立服务器",
	"hosting":      "虚拟主机",
	"domain":       "域名",
	"other":        "其它",
}

// MountClient 注册客户端路由（装配层负责套 requireAuth(client)）。
func (h *Handler) MountClient(r chi.Router) {
	r.Get("/client/services", h.handleClientListServices)
	r.Get("/client/services/overview", h.handleClientServicesOverview)
	r.Get("/client/services/{id}", h.handleClientGetService)
	r.Get("/client/services/{id}/power_state", h.handleClientGetServicePowerState)
	r.Get("/client/services/{id}/operation_logs", h.handleClientListServiceOperationLogs)
}

// MountAdmin 注册管理端路由（装配层负责套 requireAuth(admin)）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/catalog/products", h.handleAdminListProducts)
	r.Get("/admin/catalog/products/summary", h.handleAdminProductSummary)
}

// handleAdminProductSummary 处理 GET /admin/catalog/products/summary。
//
// 注意路由注册顺序：`/summary` 必须在 `{id}` 之前匹配，否则会被当成 ID。
// 本 handler 挂在 MountAdmin 内且 `{id}` 尚由 catalog admin 写路由注册，
// 若将来两条合并到同一 router，需保证 summary 先注册。
//
// 鉴权由装配层的 admin 中间件承担（与本域其它 admin handler 同约定），
// 这里不再重复校验 claims——重复校验会给「中间件漏配」制造一层假安全。
func (h *Handler) handleAdminProductSummary(w http.ResponseWriter, r *http.Request) {
	if h.adminProductSummary == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "商品概览未接线"))
		return
	}
	got, err := h.adminProductSummary.ProductSummary(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, struct {
		FirstGroupsTotal  int64 `json:"first_product_groups_total"`
		SecondGroupsTotal int64 `json:"second_product_groups_total"`
		ThirdGroupsTotal  int64 `json:"third_product_groups_total"`
		ProductsTotal     int64 `json:"products_total"`
		ProductsDeleted   int64 `json:"products_deleted"`
		ProductsActive    int64 `json:"products_active"`
		ProductsLowStock  int64 `json:"products_low_stock"`
	}{
		FirstGroupsTotal:  got.FirstGroupsTotal,
		SecondGroupsTotal: got.SecondGroupsTotal,
		ThirdGroupsTotal:  got.ThirdGroupsTotal,
		ProductsTotal:     got.ProductsTotal,
		ProductsDeleted:   got.ProductsDeleted,
		ProductsActive:    got.ProductsActive,
		ProductsLowStock:  got.ProductsLowStock,
	})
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
//
// 支持的筛选（与旧 /v2 对齐）：
//
//	keyword      服务名/域名包含匹配
//	status       精确状态（active/suspended/provisioning/failed/terminated）
//	status_scope active / expiring / expired（控制台快捷筛选）
//	quick_filter auto_renew_enabled / auto_renew_disabled
//
// 全部为空时行为与「无筛选列表」一致。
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

	filter, ferr := parseServiceListFilter(r, userID, preq)
	if ferr != nil {
		errs.WriteProblem(w, r, ferr)
		return
	}

	// 完全没有筛选条件时走原来的最简路径：少一次 COUNT 的形式变化，
	// 也保证开放 API 等既有调用方的行为逐字不变。
	if filterIsEmpty(filter) {
		res, lerr := h.services.ListByUser(r.Context(), userID,
			clampToInt32(preq.Page), clampToInt32(preq.PageSize))
		if lerr != nil {
			errs.WriteProblem(w, r, classifyServiceError(lerr))
			return
		}
		items := make([]serviceResponse, 0, len(res.Items))
		for i := range res.Items {
			items = append(items, newServiceResponse(&res.Items[i]))
		}
		preq.Page = int(res.Page)
		preq.PageSize = int(res.PageSize)
		httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, safeInt(res.Total), items, r))
		return
	}

	res, lerr := h.services.ListByUserFiltered(r.Context(), filter)
	if lerr != nil {
		errs.WriteProblem(w, r, classifyServiceError(lerr))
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

// parseServiceListFilter 解析控制台服务列表的筛选参数。
//
// 枚举用白名单：未知取值直接 422 而不是静默忽略——静默忽略会让
// 「筛选生效了」与「筛选被丢弃」看起来一样。
func parseServiceListFilter(r *http.Request, userID uint64,
	preq httpx.PageRequest) (ServiceListFilter, error) {
	q := r.URL.Query()
	f := ServiceListFilter{
		UserID:  userID,
		Keyword: strings.TrimSpace(q.Get("keyword")),
		Limit:   clampToInt32(preq.PageSize),
		Offset:  clampToInt32(preq.Offset()),
		Now:     time.Now().UTC(),
	}
	// 「即将到期」窗口固定 30 天，与 services/overview 的 expiring 判定一致。
	f.ExpiringBefore = f.Now.Add(30 * 24 * time.Hour)

	if raw := strings.TrimSpace(q.Get("status")); raw != "" {
		st := ServiceStatus(raw)
		if !st.Valid() {
			return f, errs.New(errs.CodePLTValidationFailed,
				"status 只支持 provisioning / active / suspended / failed / terminated")
		}
		f.Status = &st
	}

	if raw := strings.TrimSpace(q.Get("status_scope")); raw != "" {
		if !ValidServiceScope(raw) {
			return f, errs.New(errs.CodePLTValidationFailed, "status_scope 只支持 active / expiring / expired")
		}
		f.StatusScope = raw
	}

	switch raw := strings.TrimSpace(q.Get("quick_filter")); raw {
	case "":
	case "auto_renew_enabled":
		v := true
		f.AutoRenew = &v
	case "auto_renew_disabled":
		v := false
		f.AutoRenew = &v
	default:
		return f, errs.New(errs.CodePLTValidationFailed,
			"quick_filter 只支持 auto_renew_enabled / auto_renew_disabled")
	}

	return f, nil
}

// filterIsEmpty 报告筛选条件是否全空（用于走无筛选的最简路径）。
func filterIsEmpty(f ServiceListFilter) bool {
	return f.Keyword == "" && f.Status == nil && f.StatusScope == "" && f.AutoRenew == nil
}

// handleClientGetService 返回当前用户某个服务实例的详情。
//
// 归属校验在此处而不是仓储：仓储的 Get 不按用户过滤（管理端也要用），
// 若把归属判断下推到 SQL，管理端与会员端就得各写一份查询。
// 不属于当前用户时返回**404 而非 403**——403 会泄露「这个 ID 存在但不是你的」。
func (h *Handler) handleClientGetService(w http.ResponseWriter, r *http.Request) {
	svc, ok := h.loadOwnService(w, r)
	if !ok {
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newServiceDetailResponse(svc))
}

// ── 跨域只读：运行态（provisioning 域提供实现）─────────────────────────

// ServiceRuntimeReader 是「读某个服务的上游运行态快照」的能力。
//
// 由消费方（catalog）定义、provisioning 域的适配器实现——域隔离规则禁止
// catalog import provisioning，反之亦然。装配层（cmd/adapter）同时看到两边。
//
// 返回 `nil, nil` 表示「该服务从未同步过运行态」：这是正常状态（新开通的服务
// 在第一次同步前就是如此），调用方必须渲染成 unknown 而不是 404。
type ServiceRuntimeReader interface {
	// ReadRuntime 返回服务的最新运行态快照；无快照时返回 (nil, nil)。
	ReadRuntime(ctx context.Context, serviceID uint64) (*ServiceRuntime, error)
	// ListOperations 按服务分页列出履约尝试（时间倒序）；total 供分页元数据。
	ListOperations(ctx context.Context, serviceID uint64, limit, offset int32) ([]ServiceOperation, int64, error)
}

// ServiceOperation 是控制台「操作日志」的一条记录。
//
// 来源是 provisioning 域的履约尝试证据链（append-only）：
// **不是**「最后一条尝试决定服务状态」，只是「这个服务上执行过哪些动作」。
type ServiceOperation struct {
	// ID 是尝试行主键。
	ID uint64
	// Action 触发动作（provision/renew/upgrade/traffic_package/…），非闭集。
	Action string
	// Status 是映射到契约枚举后的结果：success→succeeded、failed→failed、
	// recorded→pending（上游结果未知）。
	Status string
	// Message 是错误摘要或状态原文；可能为 nil。
	Message *string
	// Actor 谁触发的；依据 operator 字段，缺省 system。
	Actor string
	// StartedAt 尝试发生时间；nil 表示旧库本来就是 NULL。
	StartedAt *time.Time
	// CreatedAt 落库时间（恒有）。
	CreatedAt time.Time
}

// ServiceRuntime 是运行态快照中对客户端可见的子集。
//
// **不是**上游快照的完整投影：snapshot_json 可能含排障用的附加字段，
// 一律不下发；只保留状态键与同步时间。
type ServiceRuntime struct {
	// StatusKey 上游状态键（running/suspended/…）。**非枚举**：上游可自定义，
	// 本层原样透传，由前端按已知值映射、未知值显示原文。
	StatusKey *string
	// StatusText 上游状态原文摘要，仅展示。
	StatusText *string
	// SyncedAt 最近同步时间；nil = 从未同步。
	SyncedAt *time.Time
}

// handleClientGetServicePowerState 返回服务的电源状态。
//
// 数据源是 provisioning 域的运行态快照（本域不持有）。三条规则：
//  1. 先校验归属，再读运行态——否则会为他人服务触发一次跨域读取；
//  2. 无快照时返回 `unknown` + 服务自身 updated_at，**不是 404**：
//     新开通服务在首次同步前就是没快照，报 404 会让用户以为服务丢了；
//  3. 上游 status_key 非枚举，未知值一律原样透传，不猜。
func (h *Handler) handleClientGetServicePowerState(w http.ResponseWriter, r *http.Request) {
	svc, ok := h.loadOwnService(w, r)
	if !ok {
		return
	}

	state := "unknown"
	updatedAt := formatTime(svc.UpdatedAt)

	if h.runtime != nil {
		rt, err := h.runtime.ReadRuntime(r.Context(), svc.ID)
		if err != nil {
			// 运行态读取失败不拖垮整个详情页：降级为 unknown + 记录。
			// 但归属校验已经通过，这里出错是上游/仓储故障，按 500 暴露给调用方。
			errs.WriteProblem(w, r,
				errs.Newf(errs.CodePLTInternal, "读取运行态失败: %v", err))
			return
		}
		if rt != nil {
			if k := mapPowerState(rt.StatusKey); k != "" {
				state = k
			}
			if rt.SyncedAt != nil {
				updatedAt = formatTime(rt.SyncedAt)
			}
		}
	}

	httpx.WriteJSON(w, http.StatusOK, struct {
		State     string  `json:"state"`
		UpdatedAt *string `json:"updated_at"`
	}{State: state, UpdatedAt: updatedAt})
}

// mapPowerState 把上游状态键映射到契约里的枚举；无法识别时返回 "unknown"。
//
// 上游键大小写与命名都不统一（running/Running/RUNNING、suspended/stopped），
// 这里统一小写后比对；未列出的值降级为 unknown 而不是透传原文——
// 契约里 state 是**闭集**，透传原文会让前端拿到枚举外的值。
func mapPowerState(key *string) string {
	if key == nil {
		return "unknown"
	}
	switch strings.ToLower(strings.TrimSpace(*key)) {
	case "running", "active", "on":
		return "running"
	case "stopped", "suspended", "off", "shutdown":
		return "stopped"
	case "starting", "booting":
		return "starting"
	case "stopping":
		return "stopping"
	case "rebooting", "restarting":
		return "rebooting"
	default:
		return "unknown"
	}
}

// loadOwnService 读取路径里的服务并校验归属。
//
// 成功返回 (服务, true)；失败时已写好响应，调用方直接 return。
// 不属于当前用户时返回 404（不是 403）——403 会泄露「这个 ID 存在但不是你的」。
func (h *Handler) loadOwnService(w http.ResponseWriter, r *http.Request) (*Service, bool) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return nil, false
	}
	idText := chi.URLParam(r, "id")
	id, err := strconv.ParseUint(idText, 10, 64)
	if err != nil || id == 0 {
		errs.WriteProblem(w, r, errs.Newf(errs.CodePLTValidationFailed, "服务 ID 非法: %q", idText))
		return nil, false
	}
	svc, err := h.services.Get(r.Context(), id)
	if err != nil {
		errs.WriteProblem(w, r, classifyServiceError(err))
		return nil, false
	}
	if svc.UserID != userID {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "服务不存在"))
		return nil, false
	}
	return svc, true
}

// handleClientListServiceOperationLogs 分页列出某个服务的履约操作日志。
//
// 数据源是 provisioning 域的尝试证据链。归属校验必须先做——否则会为他人
// 服务触发跨域查询并泄露「这个服务上执行过哪些动作」。
func (h *Handler) handleClientListServiceOperationLogs(w http.ResponseWriter, r *http.Request) {
	svc, ok := h.loadOwnService(w, r)
	if !ok {
		return
	}

	preq, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	// 未接线时返回空页而不是 500：控制台的其它部分仍应可用。
	if h.runtime == nil {
		httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, 0, []serviceOperationDTO{}, r))
		return
	}

	items, total, err := h.runtime.ListOperations(r.Context(), svc.ID,
		clampToInt32(preq.PageSize), clampToInt32((preq.Page-1)*preq.PageSize))
	if err != nil {
		errs.WriteProblem(w, r,
			errs.Newf(errs.CodePLTInternal, "读取操作日志失败: %v", err))
		return
	}

	out := make([]serviceOperationDTO, 0, len(items))
	for i := range items {
		out = append(out, newServiceOperationDTO(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, safeInt(total), out, r))
}

// serviceOperationDTO 是操作日志的对外表示。
type serviceOperationDTO struct {
	ID         string  `json:"id"`
	Action     string  `json:"action"`
	Status     string  `json:"status"`
	Actor      string  `json:"actor"`
	Message    *string `json:"message"`
	StartedAt  *string `json:"started_at"`
	FinishedAt *string `json:"finished_at"`
	CreatedAt  *string `json:"created_at"`
}

func newServiceOperationDTO(op *ServiceOperation) serviceOperationDTO {
	var created *string
	if !op.CreatedAt.IsZero() {
		s := op.CreatedAt.UTC().Format(time.RFC3339)
		created = &s
	}
	return serviceOperationDTO{
		ID:        formatID(op.ID),
		Action:    op.Action,
		Status:    op.Status,
		Actor:     op.Actor,
		Message:   op.Message,
		StartedAt: formatTime(op.StartedAt),
		// 契约里有 finished_at 但证据链不记录单独的完成时间：
		// 一次尝试是原子的，started_at 即其发生时刻。留 null 而不是
		// 用 created_at 冒充——那会让「耗时」看起来存在却恒为 0。
		FinishedAt: nil,
		CreatedAt:  created,
	}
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

	// 有展示能力时走带 JOIN 的查询（分组名、服务数）；否则退回纯商品行。
	// 这样既让商品目录页拿到完整列，又不强制所有装配方都实现新接口。
	if h.adminProductDisplay != nil {
		displays, total, lerr := h.adminProductDisplay.ListProductsForDisplay(r.Context(), AdminProductQuery{
			Page:     clampToInt32(preq.Page),
			PageSize: clampToInt32(preq.PageSize),
			Status:   status,
			GroupID:  groupID,
		})
		if lerr != nil {
			errs.WriteProblem(w, r, lerr)
			return
		}
		out := make([]productResponse, 0, len(displays))
		for i := range displays {
			out = append(out, newAdminProductDisplayResponse(&displays[i]))
		}
		httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, safeInt(total), out, r))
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

// newAdminProductDisplayResponse 组装管理端商品目录行。
//
// 在基础 DTO 之上补齐 JOIN 字段：分组链、月价、服务计数、软删标记。
// `CategoryFullName` 是「一级 / 二级 / 三级」的展示串，与旧后台口径一致。
func newAdminProductDisplayResponse(d *AdminProductDisplay) productResponse {
	out := newProductResponse(&d.Product)
	svc, act := d.ServicesCount, d.ActiveServices
	out.ServicesCount = &svc
	out.ActiveServices = &act
	out.IsDeleted = d.IsDeleted
	out.MonthlyPriceCents = d.MonthlyPriceCents
	out.FirstGroupID = formatOptionalID(d.FirstGroupID)
	out.FirstGroupName = d.FirstGroupName
	out.SecondGroupID = formatOptionalID(d.SecondGroupID)
	out.SecondGroupName = d.SecondGroupName
	out.ThirdGroupName = d.ThirdGroupName

	parts := make([]string, 0, 3)
	for _, s := range []*string{d.FirstGroupName, d.SecondGroupName, d.ThirdGroupName} {
		if s != nil && *s != "" {
			parts = append(parts, *s)
		}
	}
	if len(parts) > 0 {
		full := strings.Join(parts, " / ")
		out.CategoryFullName = &full
	}
	return out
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

	// ── 管理端展示字段（`catalog_products` 之外的 JOIN 结果，只在该端点填充）──
	//
	// 前端商品目录页需要这些列渲染列表；站点端点不返回它们（营销售卖页用不到，
	// 多查三张分组表只是浪费）。
	MonthlyPriceCents *int64  `json:"monthly_price_cents,omitempty"`
	ServicesCount     *int64  `json:"services_count,omitempty"`
	ActiveServices    *int64  `json:"active_services_count,omitempty"`
	FirstGroupID      *string `json:"first_product_group_id,omitempty"`
	FirstGroupName    *string `json:"first_product_group_name,omitempty"`
	SecondGroupID     *string `json:"second_product_group_id,omitempty"`
	SecondGroupName   *string `json:"second_product_group_name,omitempty"`
	ThirdGroupName    *string `json:"third_product_group_name,omitempty"`
	CategoryFullName  *string `json:"category_full_name,omitempty"`
	IsDeleted         bool    `json:"is_deleted"`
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
