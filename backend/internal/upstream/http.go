// 本文件是 upstream 域的管理端 HTTP 适配层。
//
// 职责边界（《重构任务文档》第二节）：**解析请求 → 调服务 → 写响应**。
// 这里不出现编码唯一性规则、状态闭集判断、分页归一化或 SQL：
// 这些都在域服务（supplier.go / binding.go）里完成，本层只做传输层映射。
//
// 契约依据：docs/API-DESIGN.md §1
//   - 路由挂载在 `/api/v1` 下：`/admin/upstream/*`
//   - 成功：直接返回数据；分页列表用 {data, meta, links}（httpx.NewPage）
//   - 错误：RFC 9457 application/problem+json（统一经 errs.WriteProblem）
//   - **不用 code=0 信封**
//   - ID 对外用字符串（避免 JS 精度丢失），内部仍是 uint64
//   - 时间 RFC 3339；空值用 null
//
// # 凭据边界（本文件最重要的一条）
//
// `supplier_plugin_bindings.secret_json` 是整块**密文**（见 model.go 不变量 4）。
// 本文件的响应 DTO **完全没有** SecretEncrypted 字段：即使是密文也不回显——
// 密文一旦离开服务端，就多了一份可离线爆破的副本。响应只回答
// 「是否已配置凭据」（has_secret 布尔），不回答「凭据是什么」。
// 请求侧可选接收 `secret_json`，本层原样透传（加解密属于凭据层，不在这里）。
//
// # 身份边界
//
// 管理端身份**只**来自鉴权中间件写入 context 的 claims（经 Deps.ClaimsFrom
// 注入，与 finance/http.go 的注入方式一致）。claims 缺失返回 401，令牌类型不是
// admin 返回 403；写操作的操作人 ID 取 claims.sub，解析失败一律 403，绝不回退成 0。
package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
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

// pathParamID 是 chi 路由里的 ID 参数名。
const pathParamID = "id"

// maxPageParam 是 page 的上界。
//
// 服务层按 int32 计算 offset `(page-1)*page_size`；放任 page 取到 int32 上限
// 会让乘法溢出成负数，SQL OFFSET 报错或返回错误数据。取 (MaxInt32 / 100) + 1，
// 保证乘积不超出 int32。
const maxPageParam = math.MaxInt32/httpx.MaxPageSize + 1

// locationBase 是管理端 upstream 资源的路径前缀（用于 201 的 Location 头）。
const locationBase = "/api/v1/admin/upstream"

// CodeUPSSupplierCodeTaken 是「供应商编码已被占用」的业务错误码。
//
// # 为什么定义在域内而不是 platform/errs
//
// 错误码表集中在 `platform/errs` 维护（API-DESIGN §1.4），本域也确认需要
// 一个 409 的 `UPS_SUPPLIER_CODE_TAKEN`（supplier.go:158-161 已注明「登记后应替换」）。
// 但本批次的写入范围只允许本文件与 http_test.go，无法修改 errs 表；把它建成
// 未登记码又会让 `errs.WriteProblem` 按 500 输出——那正是最坏的语义。
//
// 因此这里沿用装配层 `cmd/api/routes.go:42-47` 的既有做法：码值放本地，
// 响应体仍用导出的 `errs.Problem` 构造（不手写 JSON），只在写出口按 409 输出。
// `platform/errs` 登记同名码后，删除本常量与 writeProblemWithStatus 的 409 分支。
const CodeUPSSupplierCodeTaken errs.Code = "UPS_SUPPLIER_CODE_TAKEN"

// ErrSupplierCodeTaken 表示供应商编码已被占用。
//
// 这是 **SupplierWriter.Create 的契约**（supplier.go:11-13 提到的哨兵）：
// 预检查命中或唯一键 uk_code 冲突都必须翻译成它，本层据此输出 409。
// 编码冲突报成 422 会让客户端提示「改个字段重试」，而真正的解法是换编码或
// 去编辑既有供应商——两者需要不同的 UI 反馈。
var ErrSupplierCodeTaken = errors.New("upstream: 供应商编码已被占用")

// SupplierWriter 是供应商写能力的契约（新建 / 启停）。
//
// 域服务目前只提供读路径（supplier.go:3-16 明确写路径由管理端批次实现），
// 因此本层在这里声明所需的最小接口，由装配层注入实现。把它定义在传输层而不是
// 直接持有 *SupplierService：读服务不会因为写需求的演变被迫膨胀。
//
// 实现方必须遵守：
//   - Create：先 Validate，再 EnsureCodeAvailable（含 excludeID=0），最后落库；
//     唯一键冲突必须 errors.Is 可命中 ErrSupplierCodeTaken。
//   - SetStatus：目标状态与当前一致时直接返回当前值（幂等，不写库、不报错），
//     管理端批量启停重放不该收到冲突错误。
//   - 两者对「不存在」都返回 errors.Is 可命中 ErrSupplierNotFound 的错误。
type SupplierWriter interface {
	// Create 新建供应商并回填 ID / 时间戳。
	Create(ctx context.Context, supplier *Supplier) (*Supplier, error)
	// SetStatus 启用或停用供应商（operatorID 仅用于审计）。
	SetStatus(ctx context.Context, id uint64, status SupplierStatus, operatorID *uint64) (*Supplier, error)
}

// Deps 是 HTTP 层的依赖集合。
//
// 全部字段**必须非 nil**：缺任何一个都说明装配链断了，应在启动阶段失败，
// 而不是等第一个请求到来才 panic。
type Deps struct {
	// Suppliers 提供供应商读取（*SupplierService）。
	Suppliers *SupplierService
	// SupplierWriter 提供供应商写入（装配层注入，见接口注释）。
	SupplierWriter SupplierWriter
	// Bindings 提供绑定读写（*BindingService）。
	Bindings *BindingService
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入 authz.ClaimsFrom）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
	// Stats 读供应商概览计数；**可为 nil**（未注入时 summary 端点 500）。
	Stats SupplierStatsReader
}

// Handler 是 upstream 域的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewHandler 构造。
type Handler struct {
	stats          SupplierStatsReader
	suppliers      *SupplierService
	supplierWriter SupplierWriter
	bindings       *BindingService
	claimsFrom     func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 Handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewHandler(deps Deps) (*Handler, error) {
	switch {
	case deps.Suppliers == nil:
		return nil, errors.New("upstream: Deps.Suppliers 不能为 nil（handler 装配缺失）")
	case deps.SupplierWriter == nil:
		return nil, errors.New("upstream: Deps.SupplierWriter 不能为 nil（否则无法新建/启停供应商）")
	case deps.Bindings == nil:
		return nil, errors.New("upstream: Deps.Bindings 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errors.New("upstream: Deps.ClaimsFrom 不能为 nil（否则无法取当前操作人）")
	}
	return &Handler{
		stats:          deps.Stats,
		suppliers:      deps.Suppliers,
		supplierWriter: deps.SupplierWriter,
		bindings:       deps.Bindings,
		claimsFrom:     deps.ClaimsFrom,
	}, nil
}

// MountAdmin 注册管理端路由（装配层负责套 `requireAuth(manager, authz.TypAdmin)`）。
//
// 路径相对 `/api/v1` 挂载点，即最终为 `/api/v1/admin/upstream/*`。
func (h *Handler) MountAdmin(r chi.Router) {
	// 平铺挂载：组级权限中间件依赖 chi 的 RoutePattern；
	// 嵌套 r.Route 会让 RoutePattern 为空，导致管理端路由被判「未登记权限码」而 500。
	r.Get("/admin/upstream/suppliers", h.handleListSuppliers)
	// `/summary` 静态段优先，写在 `{id}` 前更清楚。
	r.Get("/admin/upstream/suppliers/summary", h.handleSupplierStats)
	r.Post("/admin/upstream/suppliers", h.handleCreateSupplier)
	r.Get("/admin/upstream/suppliers/{id}", h.handleGetSupplier)
	r.Post("/admin/upstream/suppliers/{id}/status", h.handleSetSupplierStatus)
	r.Get("/admin/upstream/suppliers/{id}/bindings", h.handleListBindings)
	r.Post("/admin/upstream/bindings", h.handleCreateBinding)
}

// Routes 返回包含本域全部路由的子路由器。
//
// 生产装配应调用 MountAdmin 以便套鉴权中间件；Routes 主要用于测试。
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountAdmin(r)
	return r
}

// ── 供应商 ──────────────────────────────────────────────────────────────

// handleListSuppliers 处理 GET /admin/upstream/suppliers。
//
// 分页默认 20、上限 100，由 httpx.ParsePage 与 SupplierService.List 各归一化一次；
// 越界页返回空列表而不是 422（翻页翻过了头不是参数错误）。
func (h *Handler) handleListSuppliers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}

	preq, err := httpx.ParsePage(r, int(defaultSupplierPageSize), nil)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	preq = clampPage(preq)

	filter, err := parseSupplierFilter(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	page, err := h.suppliers.List(ctx, filter, clampToInt32(preq.Page), clampToInt32(preq.PageSize))
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if page == nil {
		h.writeError(w, r, errs.New(errs.CodePLTInternal, "upstream: 供应商列表服务返回空结果"))
		return
	}

	items := make([]supplierDTO, 0, len(page.Items))
	for i := range page.Items {
		items = append(items, newSupplierDTO(&page.Items[i]))
	}

	// 以服务层归一化后的 page/page_size 构造 meta：客户端传 page_size=1000 时
	// 实际返回的是 100，meta 必须说 100，否则 links 会指向不存在的页。
	preq.Page = int(page.Page)
	preq.PageSize = int(page.PageSize)
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, safeInt(page.Total), items, r))
}

// handleGetSupplier 处理 GET /admin/upstream/suppliers/{id}。
//
// 停用供应商必须可读：历史绑定、商品映射与订单快照仍引用它。
func (h *Handler) handleGetSupplier(w http.ResponseWriter, r *http.Request) {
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

	supplier, err := h.suppliers.Get(ctx, id)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newSupplierDTO(supplier))
}

// handleCreateSupplier 处理 POST /admin/upstream/suppliers。
//
// 编码唯一性、状态闭集与字段长度都由写入服务校验；本层只负责把 JSON 映射成
// 领域对象。编码冲突（预检查或唯一键）由服务返回 ErrSupplierCodeTaken → 409。
func (h *Handler) handleCreateSupplier(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}

	var body createSupplierRequest
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	supplier, perr := body.toSupplier()
	if perr != nil {
		h.writeError(w, r, perr)
		return
	}
	// **校验必须在进仓储前完成**：SupplierWriter 是适配器的直接实现，
	// 没有任何领域服务在中间调用 Validate，漏掉这一步会让空名称/空编码
	// 一路落到 SQL 层，由适配器以普通 error 冒成 500——而它是用户输入错误，
	// 应当是 422。
	if verr := supplier.Validate(); verr != nil {
		h.writeError(w, r, verr)
		return
	}

	created, err := h.supplierWriter.Create(ctx, supplier)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if created == nil {
		h.writeError(w, r, errs.New(errs.CodePLTInternal, "upstream: 供应商写入服务返回空结果"))
		return
	}
	httpx.Created(w, locationBase+"/suppliers/"+formatID(created.ID), newSupplierDTO(created))
}

// handleSetSupplierStatus 处理 POST /admin/upstream/suppliers/{id}/status。
//
// 用 200 + 最新资源而不是 204：管理端列表需要在同一响应里刷新状态列。
// 幂等：重复提交同一状态不会报错（服务层保证）。
func (h *Handler) handleSetSupplierStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	operatorID, err := h.adminID(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	var body struct {
		Status *int `json:"status"`
	}
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	if body.Status == nil {
		h.writeError(w, r, invalidField("status", "必须显式给出 0（停用）或 1（启用）"))
		return
	}
	status, perr := parseSupplierStatus(*body.Status)
	if perr != nil {
		h.writeError(w, r, perr)
		return
	}

	updated, err := h.supplierWriter.SetStatus(ctx, id, status, &operatorID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if updated == nil {
		h.writeError(w, r, errs.New(errs.CodePLTInternal, "upstream: 供应商写入服务返回空结果"))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newSupplierDTO(updated))
}

// ── 绑定 ────────────────────────────────────────────────────────────────

// handleListBindings 处理 GET /admin/upstream/suppliers/{id}/bindings。
//
// 绑定按 (priority DESC, id ASC) 全量返回，**不分页**：一个供应商的绑定数
// 以个位数计，分页只会让运营多点几次。因此响应是 {"data": [...]} 而不是
// {data, meta, links}——伪造一个 total 会让前端误判还有下一页。
func (h *Handler) handleListBindings(w http.ResponseWriter, r *http.Request) {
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

	items, err := h.bindings.ListBySupplier(ctx, id)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	out := make([]bindingDTO, 0, len(items))
	for i := range items {
		out = append(out, newBindingDTO(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, bindingListResponse{Data: out})
}

// handleCreateBinding 处理 POST /admin/upstream/bindings。
//
// 供应商存在且启用、唯一键 (supplier, plugin, environment) 为空由绑定服务
// 判定；本层把请求体映射成领域对象。请求里的 `secret_json` 是**已封装的密文**，
// 原样透传（本层不做加解密），且**永不回显**。
func (h *Handler) handleCreateBinding(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	operatorID, err := h.adminID(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	var body createBindingRequest
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	binding, perr := body.toBinding(operatorID)
	if perr != nil {
		h.writeError(w, r, perr)
		return
	}

	created, err := h.bindings.Create(ctx, binding)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if created == nil {
		h.writeError(w, r, errs.New(errs.CodePLTInternal, "upstream: 绑定写入服务返回空结果"))
		return
	}
	httpx.Created(w, locationBase+"/bindings/"+formatID(created.ID), newBindingDTO(created))
}

// ── 身份 ────────────────────────────────────────────────────────────────

// claims 读取中间件写入的 claims；缺失即 401（不是 500、也不是匿名放行）。
func (h *Handler) claims(ctx context.Context) (*authz.Claims, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return nil, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	return c, nil
}

// requireAdmin 校验管理端令牌（读路径只需要端别正确，不需要操作人 ID）。
func (h *Handler) requireAdmin(ctx context.Context) error {
	c, err := h.claims(ctx)
	if err != nil {
		return err
	}
	return authz.RequireType(c, authz.TypAdmin)
}

// adminID 返回当前管理员 ID（写路径用于审计与操作人字段）。
//
// 主体无法解析为数字时返回 403 而不是 0：0 会写进 created_by/updated_by，
// 让「谁改的」变成一条无法追查的假记录。
func (h *Handler) adminID(ctx context.Context) (uint64, error) {
	c, err := h.claims(ctx)
	if err != nil {
		return 0, err
	}
	if terr := authz.RequireType(c, authz.TypAdmin); terr != nil {
		return 0, terr
	}
	id, perr := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if perr != nil || id == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的管理员 ID")
	}
	return id, nil
}

// ── 请求解析 ────────────────────────────────────────────────────────────

// createSupplierRequest 是新建供应商的请求体。
//
// Status / SortOrder 用指针区分「未传」与「传了 0」：status=0 是合法的停用，
// 用零值表达「未传」会让创建停用供应商被静默改成立即启用。
type createSupplierRequest struct {
	Name         string  `json:"name"`
	Code         string  `json:"code"`
	ContactName  *string `json:"contact_name"`
	ContactPhone *string `json:"contact_phone"`
	ContactEmail *string `json:"contact_email"`
	Website      *string `json:"website"`
	Status       *int    `json:"status"`
	SortOrder    *int32  `json:"sort_order"`
	Notes        *string `json:"notes"`
}

// toSupplier 把请求体映射为领域对象。
//
// 只做传输层的枚举解析（status 0/1）；名称/编码/联系方式的格式与长度由
// 写入服务的 Supplier.Validate 负责，避免同一规则在两处各写一份后漂移。
func (b *createSupplierRequest) toSupplier() (*Supplier, error) {
	status := SupplierEnabled // 与旧实现默认 status=1 一致
	if b.Status != nil {
		parsed, perr := parseSupplierStatus(*b.Status)
		if perr != nil {
			return nil, perr
		}
		status = parsed
	}
	var sortOrder int32
	if b.SortOrder != nil {
		sortOrder = *b.SortOrder
	}
	return &Supplier{
		Name:         b.Name,
		Code:         b.Code,
		ContactName:  b.ContactName,
		ContactPhone: b.ContactPhone,
		ContactEmail: b.ContactEmail,
		Website:      b.Website,
		Status:       status,
		SortOrder:    sortOrder,
		Notes:        b.Notes,
	}, nil
}

// createBindingRequest 是新建绑定的请求体。
//
// SecretJSON 是**整块已加密的信封**（Laravel Crypt / cw1）。本层原样放进
// SecretEncrypted，不解析、不 trim、不打日志；响应侧永不回显（见 bindingDTO）。
type createBindingRequest struct {
	SupplierID  string          `json:"supplier_id"`
	PluginID    string          `json:"plugin_id"`
	ProviderKey string          `json:"provider_key"`
	Environment string          `json:"environment"`
	Status      *int            `json:"status"`
	Priority    *int32          `json:"priority"`
	BaseURL     *string         `json:"base_url"`
	AccountName *string         `json:"account_name"`
	ConfigJSON  json.RawMessage `json:"config_json"`
	SecretJSON  *string         `json:"secret_json"`
}

// toBinding 把请求体映射为领域对象。
//
// supplier_id / plugin_id 对外是字符串（API-DESIGN §1.1），这里转回 uint64；
// 0 与「缺失」同义，由 Binding.Validate 报 422。
func (b *createBindingRequest) toBinding(operatorID uint64) (*SupplierPluginBinding, error) {
	supplierID, err := parseOptionalUint64(b.SupplierID, "supplier_id")
	if err != nil {
		return nil, err
	}
	pluginID, err := parseOptionalUint64(b.PluginID, "plugin_id")
	if err != nil {
		return nil, err
	}

	status := BindingEnabled // 与旧实现默认 status=1 一致
	if b.Status != nil {
		parsed, perr := parseBindingStatus(*b.Status)
		if perr != nil {
			return nil, perr
		}
		status = parsed
	}
	var priority int32
	if b.Priority != nil {
		priority = *b.Priority
	}

	operator := operatorID
	return &SupplierPluginBinding{
		SupplierID:      supplierID,
		PluginID:        pluginID,
		ProviderKey:     b.ProviderKey,
		Environment:     b.Environment, // 空串由服务层落到 production
		Status:          status,
		Priority:        priority,
		BaseURL:         b.BaseURL,
		AccountName:     b.AccountName,
		ConfigJSON:      b.ConfigJSON,
		SecretEncrypted: b.SecretJSON,
		CreatedBy:       &operator,
		UpdatedBy:       &operator,
	}, nil
}

// parseSupplierFilter 解析供应商列表的过滤条件。
func parseSupplierFilter(r *http.Request) (SupplierFilter, error) {
	q := r.URL.Query()
	filter := SupplierFilter{Keyword: strings.TrimSpace(q.Get("keyword"))}

	raw := strings.TrimSpace(q.Get("status"))
	if raw == "" {
		return filter, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return filter, invalidField("status", "只允许 0（停用）或 1（启用）")
	}
	status, serr := parseSupplierStatus(n)
	if serr != nil {
		return filter, serr
	}
	filter.Status = &status
	return filter, nil
}

// parseSupplierStatus 把传输层的整数解析为供应商状态。
//
// **必须先做范围判断再转换**：SupplierStatus 的底层类型是 uint8，直接
// `SupplierStatus(257)` 会静默回绕成 1（启用）——一个明显的越界值反而被
// 当成合法状态写进库。因此这里在 int 上判断闭集，再转换。
func parseSupplierStatus(n int) (SupplierStatus, error) {
	switch n {
	case int(SupplierDisabled):
		return SupplierDisabled, nil
	case int(SupplierEnabled):
		return SupplierEnabled, nil
	default:
		return 0, invalidField("status", "只允许 0（停用）或 1（启用）")
	}
}

// parseBindingStatus 把传输层的整数解析为绑定状态（同上，先判断再转换）。
func parseBindingStatus(n int) (BindingStatus, error) {
	switch n {
	case int(BindingDisabled):
		return BindingDisabled, nil
	case int(BindingEnabled):
		return BindingEnabled, nil
	default:
		return 0, invalidField("status", "只允许 0（停用）或 1（启用）")
	}
}

// pathID 解析路径里的 `{id}`（0 与非法值一律 422）。
func pathID(r *http.Request) (uint64, error) {
	return parseRequiredUint64(chi.URLParam(r, pathParamID), pathParamID)
}

// parseRequiredUint64 解析必填的正整数 ID。
func parseRequiredUint64(raw, field string) (uint64, error) {
	id, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil || id == 0 {
		return 0, invalidField(field, "必须是正整数")
	}
	return id, nil
}

// parseOptionalUint64 解析可选的正整数 ID（字符串形式的 ID；空串视为 0）。
func parseOptionalUint64(raw, field string) (uint64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	return parseRequiredUint64(raw, field)
}

// invalidField 构造字段级 422 错误。
func invalidField(field, msg string) error {
	return errs.Newf(errs.CodePLTValidationFailed, "%s：%s", field, msg).
		WithFields(errs.FieldError{Field: field, Message: msg})
}

// clampPage 限制 page 上界，避免 `(page-1)*size` 溢出（服务层还会再归一化一次）。
func clampPage(p httpx.PageRequest) httpx.PageRequest {
	if p.Page > maxPageParam {
		p.Page = maxPageParam
	}
	return p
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

// safeInt 把 int64 总数收敛到 httpx.NewPage 的 int 入参。
func safeInt(total int64) int {
	if total < 0 {
		return 0
	}
	if total > math.MaxInt32 {
		return math.MaxInt32
	}
	return int(total)
}

// ── 错误映射 ────────────────────────────────────────────────────────────

// writeError 把服务层错误映射为 RFC 9457 problem+json。
//
// 顺序：
//  1. 已登记的业务错误（errs.As 命中）原样输出——服务层已把 404/409/422 分好类；
//  2. 编码冲突（本批无法在 errs 登记 409，见 CodeUPSSupplierCodeTaken）按 409 输出；
//  3. 域哨兵兜底：供应商 / 绑定不存在 → 404；
//  4. 其余一律归一为 PLT_INTERNAL（detail 不对外泄露）。
func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		if e.Code == errs.CodePLTInternal {
			slog.Error("upstream: 内部错误",
				slog.String("path", r.URL.Path),
				slog.String("detail", e.Detail),
				slog.Any("cause", e.Cause()))
		}
		if e.Code == CodeUPSSupplierCodeTaken {
			writeProblemWithStatus(w, r, e, http.StatusConflict, "供应商编码已被占用")
			return
		}
		errs.WriteProblem(w, r, e)
		return
	}
	switch {
	case errors.Is(err, ErrSupplierCodeTaken):
		writeProblemWithStatus(w, r, supplierCodeTakenError(), http.StatusConflict, "供应商编码已被占用")
	case errors.Is(err, ErrSupplierNotFound):
		errs.WriteProblem(w, r,
			errs.New(errs.CodeUPSSupplierNotFound, "供应商不存在").WithCause(err))
	case errors.Is(err, ErrBindingNotFound):
		errs.WriteProblem(w, r,
			errs.New(errs.CodePLTNotFound, "供应商插件绑定不存在").WithCause(err))
	default:
		// 未映射错误必须留下原文：否则日志里只有 PLT_INTERNAL，
		// 无法区分「适配器未接线」「SQL 列漂移」与「领域错误漏映射」。
		slog.Error("upstream: 未映射错误",
			slog.String("path", r.URL.Path),
			slog.String("error", err.Error()))
		errs.WriteProblem(w, r, errs.From(err))
	}
}

// supplierCodeTakenError 构造编码冲突的业务错误（带 code 字段错误）。
func supplierCodeTakenError() *errs.Error {
	return errs.New(CodeUPSSupplierCodeTaken,
		"供应商编码已被占用：同一上游若注册成两家，余额与绑定会各自为政").
		WithFields(errs.FieldError{Field: "code", Message: "编码已被占用"})
}

// writeProblemWithStatus 按指定状态码输出 RFC 9457 problem+json。
//
// 只服务于「errs 表里尚未登记状态码」的码（当前仅 UPS_SUPPLIER_CODE_TAKEN）。
// 仍然用导出的 errs.Problem 构造响应体，不手写 JSON；日志字段与
// errs.WriteProblem 保持一致，避免这条路径的错误在可观测性上变成黑盒。
func writeProblemWithStatus(w http.ResponseWriter, r *http.Request, e *errs.Error, status int, title string) {
	p := errs.Problem{
		Type:      errs.ProblemTypeBase + "/" + strings.ToLower(strings.ReplaceAll(string(e.Code), "_", "-")),
		Title:     title,
		Status:    status,
		Detail:    e.Detail,
		Instance:  r.URL.Path,
		Code:      e.Code,
		RequestID: errs.RequestIDFromContext(r.Context()),
		Errors:    e.Fields,
	}

	attrs := []any{
		slog.String("code", string(e.Code)),
		slog.Int("status", status),
		slog.String("path", r.URL.Path),
		slog.String("request_id", p.RequestID),
	}
	if cause := e.Cause(); cause != nil {
		attrs = append(attrs, slog.String("cause", cause.Error()))
	}
	if status >= http.StatusInternalServerError {
		slog.ErrorContext(r.Context(), "request failed", attrs...)
	} else {
		slog.WarnContext(r.Context(), "request rejected", attrs...)
	}

	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	if encErr := json.NewEncoder(w).Encode(p); encErr != nil {
		slog.ErrorContext(r.Context(), "write problem body failed",
			slog.String("error", encErr.Error()))
	}
}

// ── 响应 DTO 与映射 ─────────────────────────────────────────────────────
//
// 与域模型分开：只暴露该暴露的字段。ID 一律字符串；时间 RFC 3339（UTC）；
// 空字符串统一输出 null（域模型已经用指针表达）。

// supplierDTO 是供应商的对外表示。
type supplierDTO struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Code         string  `json:"code"`
	ContactName  *string `json:"contact_name"`
	ContactPhone *string `json:"contact_phone"`
	ContactEmail *string `json:"contact_email"`
	Website      *string `json:"website"`
	Status       int     `json:"status"` // 0=停用 1=启用
	SortOrder    int32   `json:"sort_order"`
	Notes        *string `json:"notes"`
	CreatedAt    *string `json:"created_at"`
	UpdatedAt    *string `json:"updated_at"`
}

// newSupplierDTO 把领域供应商映射为响应 DTO。
func newSupplierDTO(s *Supplier) supplierDTO {
	return supplierDTO{
		ID:           formatID(s.ID),
		Name:         s.Name,
		Code:         s.Code,
		ContactName:  s.ContactName,
		ContactPhone: s.ContactPhone,
		ContactEmail: s.ContactEmail,
		Website:      s.Website,
		Status:       int(s.Status),
		SortOrder:    s.SortOrder,
		Notes:        s.Notes,
		CreatedAt:    formatOptionalTime(s.CreatedAt),
		UpdatedAt:    formatOptionalTime(s.UpdatedAt),
	}
}

// bindingDTO 是绑定的对外表示。
//
// **不含 SecretEncrypted / secret_json（密文也不回显）**，也不含
// HasSecretJSON 的逐键投影——「配置了哪几个键」本身就可能泄露凭据形态。
// 只回答一个布尔：凭据是否已配置。
type bindingDTO struct {
	ID              string          `json:"id"`
	SupplierID      string          `json:"supplier_id"`
	PluginID        string          `json:"plugin_id"`
	ProviderKey     string          `json:"provider_key"`
	Environment     string          `json:"environment"`
	Status          int             `json:"status"` // 0=停用 1=启用
	Priority        int32           `json:"priority"`
	BaseURL         *string         `json:"base_url"`
	AccountName     *string         `json:"account_name"`
	ConfigJSON      json.RawMessage `json:"config_json,omitempty"`
	HasSecret       bool            `json:"has_secret"`
	LastCheckedAt   *string         `json:"last_checked_at"`
	LastCheckStatus *string         `json:"last_check_status"`
	LastCheckError  *string         `json:"last_check_error"`
	CreatedBy       *string         `json:"created_by"`
	UpdatedBy       *string         `json:"updated_by"`
	CreatedAt       *string         `json:"created_at"`
	UpdatedAt       *string         `json:"updated_at"`
}

// newBindingDTO 把领域绑定映射为响应 DTO。
func newBindingDTO(b *SupplierPluginBinding) bindingDTO {
	return bindingDTO{
		ID:              formatID(b.ID),
		SupplierID:      formatID(b.SupplierID),
		PluginID:        formatID(b.PluginID),
		ProviderKey:     b.ProviderKey,
		Environment:     b.Environment,
		Status:          int(b.Status),
		Priority:        b.Priority,
		BaseURL:         b.BaseURL,
		AccountName:     b.AccountName,
		ConfigJSON:      safeRawJSON(b.ConfigJSON),
		HasSecret:       b.HasSecret(),
		LastCheckedAt:   formatOptionalTime(b.LastCheckedAt),
		LastCheckStatus: b.LastCheckStatus,
		LastCheckError:  b.LastCheckError,
		CreatedBy:       formatOptionalID(b.CreatedBy),
		UpdatedBy:       formatOptionalID(b.UpdatedBy),
		CreatedAt:       formatOptionalTime(b.CreatedAt),
		UpdatedAt:       formatOptionalTime(b.UpdatedAt),
	}
}

// bindingListResponse 是绑定列表的响应体（全量，不分页，见 handler 注释）。
type bindingListResponse struct {
	Data []bindingDTO `json:"data"`
}

// formatID 把自增主键渲染成字符串（API-DESIGN §1.1）。
func formatID(id uint64) string { return strconv.FormatUint(id, 10) }

// formatOptionalID 渲染可空 ID（nil → null）。
func formatOptionalID(id *uint64) *string {
	if id == nil {
		return nil
	}
	s := formatID(*id)
	return &s
}

// formatOptionalTime 以 RFC 3339（UTC）渲染可空时间（nil → null）。
func formatOptionalTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

// safeRawJSON 过滤空的或非法的 JSON 原文。
//
// 直接透传非法 JSON 会让 encoding/json 在写响应时失败，且此时状态码已发出，
// 客户端只会拿到半截 body——宁可少一个可选字段。
func safeRawJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || !json.Valid(raw) {
		return nil
	}
	return raw
}

// ── 供应商概览（adminGetSupplierSummary）──────────────────────────────

// SupplierStats 是管理端供应商列表的头部计数。
//
// 三个计数对应 `upstream_suppliers.status`（000013 建表：0 停用 / 1 启用）。
// `total` 含已停用，因为管理端要看到全部供应商。
type SupplierStats struct {
	Total    int64
	Active   int64
	Inactive int64
}

// SupplierStatsReader 是供应商概览的只读能力。
type SupplierStatsReader interface {
	SupplierStats(ctx context.Context) (SupplierStats, error)
}

// handleSupplierStats 处理 GET /admin/upstream/suppliers/summary。
//
// 鉴权由装配层中间件承担。统计器未注入时返回 500 而不是全 0。
func (h *Handler) handleSupplierStats(w http.ResponseWriter, r *http.Request) {
	if h.stats == nil {
		slog.Error("upstream: 供应商概览统计器未注入", slog.String("path", r.URL.Path))
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "供应商概览未接线"))
		return
	}
	got, err := h.stats.SupplierStats(r.Context())
	if err != nil {
		slog.Error("upstream: 供应商概览失败",
			slog.String("path", r.URL.Path),
			slog.String("error", err.Error()))
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, struct {
		Total    int64 `json:"total"`
		Active   int64 `json:"active"`
		Inactive int64 `json:"inactive"`
	}{Total: got.Total, Active: got.Active, Inactive: got.Inactive})
}
