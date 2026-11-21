package catalog

// 营销组端点的传输层（列表 / 新建，2 条）。
//
// # 路由（相对 `/api/v1`）
//
//	GET  /admin/marketing_groups  营销组列表
//	POST /admin/marketing_groups  新建营销组（201 + Location）
//
// # 为什么单独一个 Handler
//
// 与 `admin_extra.go` / `admin_write.go` / `release_write_http.go` /
// `product_approval_http.go` 同一先例：`http.go` 的 `Deps` 不扩字段，本批用
// 独立的 `MarketingGroupHandler`，由装配层挂到同一棵 chi 路由树上。
//
// # 响应形状
//
// 列表是 `{data: [...]}` 而**不是**分页信封——契约的 `adminListMarketingGroups`
// 只声明了一个对象包数组，没有 `links`。这与 `adminListMemberLevels` /
// `adminListProductTypes` 同类。
//
// 新建是 201 + `Location`（API-DESIGN.md §1.1：创建成功必须附 Location）。
// 契约没有「按 ID 取单个营销组」的端点，因此 Location 指向列表本身
// （与 `attributeSchemaLocationPrefix` / `releaseWriteLocationPrefix` 同一先例）。
//
// # 鉴权
//
// 两条都是管理端端点，装配层已套 `requireAuth(admin)`；handler 内的
// `requireAdmin` 是**第二道**校验，用于拒绝错误类型的令牌。
// 与审批端点不同，本组端点不写审计主体，因此不需要解析 claims.Subject。

import (
	"context"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// marketingGroupLocationPrefix 是新建营销组 201 响应的 Location（**集合本身**）。
//
// 与 `attributeSchemaLocationPrefix` / `releaseWriteLocationPrefix` 同一先例：
// 契约里没有「按 ID 取单个营销组」的端点（`api/openapi.yaml` 只有
// `/api/v1/admin/marketing_groups` 这一条路径，没有 `/{id}` 子路径），
// 因此 Location 指向列表：语义是「该资源可通过这个集合定位」。
//
// **不要拼成 `<前缀>/<id>`**：那会得到一个契约里不存在、实现也不服务的
// 死链（GET 它恒 404），而 201 的 Location 是客户端「新建后去哪里看」的
// 唯一指引。测试 `TestMarketingGroupCreateSuccess201` 钉住这一点。
const marketingGroupLocationPrefix = "/api/v1/admin/marketing_groups"

// marketingGroupMaxBodyBytes 是新建营销组的请求体上限（256 KiB）。
//
// 上限 1000 个商品 ID，每个最多 20 位十进制 + 引号 + 逗号 ≈ 22 字节，
// 20 KiB 就够；256 KiB 留足余量给未来的附加字段，同时挡住畸形请求。
const marketingGroupMaxBodyBytes = 256 << 10

// MarketingGroupDeps 是营销组端点的依赖集合，任一为 nil 即拒绝构造。
type MarketingGroupDeps struct {
	Groups     *MarketingGroupService
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// MarketingGroupHandler 是 2 条营销组端点的 HTTP 处理器。
//
// 零值不可用，必须以 `NewMarketingGroupHandler` 构造。
type MarketingGroupHandler struct {
	groups     *MarketingGroupService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewMarketingGroupHandler 构造处理器；任一依赖为 nil 即拒绝（fail-closed）。
func NewMarketingGroupHandler(deps MarketingGroupDeps) (*MarketingGroupHandler, error) {
	switch {
	case deps.Groups == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: MarketingGroupDeps.Groups 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: MarketingGroupDeps.ClaimsFrom 不能为 nil（handler 装配缺失）")
	}
	return &MarketingGroupHandler{groups: deps.Groups, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdminMarketingGroups 注册 2 条管理端营销组路由（装配层负责套
// `requireAuth(admin)`）。
func (h *MarketingGroupHandler) MountAdminMarketingGroups(r chi.Router) {
	r.Get("/admin/marketing_groups", h.handleAdminListMarketingGroups)
	r.Post("/admin/marketing_groups", h.handleAdminCreateMarketingGroup)
}

// handleAdminListMarketingGroups 营销组列表（GET /admin/marketing_groups）。
func (h *MarketingGroupHandler) handleAdminListMarketingGroups(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	groups, err := h.groups.List(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	out := make([]marketingGroupResponse, 0, len(groups))
	for i := range groups {
		out = append(out, newMarketingGroupResponse(&groups[i]))
	}
	// 直接传切片：WriteJSON 包成 `{"code":0,"message":"ok","data":[...]}`。
	httpx.WriteJSON(w, http.StatusOK, out)
}

// handleAdminCreateMarketingGroup 新建营销组（POST /admin/marketing_groups）。
func (h *MarketingGroupHandler) handleAdminCreateMarketingGroup(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	var req marketingGroupCreateRequest
	if derr := httpx.DecodeJSON(w, r, &req, marketingGroupMaxBodyBytes); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	in, err := req.toInput()
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	g, err := h.groups.Create(r.Context(), in)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	// Location 指向集合（契约没有单组 GET，见 marketingGroupLocationPrefix 注释）。
	// 资源本身已完整放在 body 里，客户端无需再取一次。
	httpx.Created(w, marketingGroupLocationPrefix, newMarketingGroupResponse(g))
}

// ── 鉴权 ──

// requireAdmin 校验管理端令牌（本组端点不需要审计主体）。
func (h *MarketingGroupHandler) requireAdmin(ctx context.Context) error {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	return authz.RequireType(c, authz.TypAdmin)
}

// ── 请求体与响应 ──

// marketingGroupCreateRequest 是新建营销组的请求体（契约 `adminCreateMarketingGroup`）。
//
// 契约把 `product_ids` 声明为字符串数组（对外 ID 一律十进制字符串）。
// 不声明 `sort_order`：契约的请求体只有 name / product_ids 两个字段，而
// `DecodeJSON` 开了 `DisallowUnknownFields`——多声明一个契约没有的字段会让
// 客户端传它时「意外成功」，传别的拼错字段时错误信息指向错的键。
type marketingGroupCreateRequest struct {
	Name       string   `json:"name"`
	ProductIDs []string `json:"product_ids"`
}

// toInput 把请求体转成领域输入。
func (req marketingGroupCreateRequest) toInput() (MarketingGroupCreateInput, error) {
	ids := make([]uint64, 0, len(req.ProductIDs))
	for _, raw := range req.ProductIDs {
		id, err := parseRequiredID(strings.TrimSpace(raw), "product_ids")
		if err != nil {
			return MarketingGroupCreateInput{}, err
		}
		ids = append(ids, id)
	}
	return MarketingGroupCreateInput{Name: req.Name, ProductIDs: ids}, nil
}

// marketingGroupListResponse 已删除：列表**直接传切片**。
//
// `httpx.WriteJSON` 会把切片包成 `{"code":0,"message":"ok","data":[...]}`，
// 与契约 `properties.data.type: array` 逐字对应。再套一层
// `struct{ Data []T }` 会产生 `{"data":{"data":[...]}}` 的双层嵌套——
// 那是 `admin_extra.go` 里三处列表的历史偏差（见 `admin_write.go` 的注释），
// 本文件不复制。

// marketingGroupResponse 是营销组响应 DTO（契约 `MarketingGroup`）。
type marketingGroupResponse struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	ProductIDs []string `json:"product_ids"`
	CreatedAt  *string  `json:"created_at"`
}

// newMarketingGroupResponse 把域模型映射为响应 DTO。
//
// `product_ids` 必须是空数组而不是 null：前端的 `for...of` 与 `.length`
// 在 null 上都会炸，而「空组」是合法状态（刚建好还没圈品）。
func newMarketingGroupResponse(g *MarketingGroup) marketingGroupResponse {
	ids := make([]string, 0, len(g.ProductIDs))
	for _, id := range g.ProductIDs {
		ids = append(ids, formatID(id))
	}
	return marketingGroupResponse{
		ID:         formatID(g.ID),
		Name:       g.Name,
		ProductIDs: ids,
		CreatedAt:  formatTime(g.CreatedAt),
	}
}
