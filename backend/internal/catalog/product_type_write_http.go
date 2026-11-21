package catalog

// 产品类型新建端点的传输层 —— `adminCreateProductType`（1 条）。
//
// # 路由（相对 `/api/v1`）
//
//	POST /admin/product_types  新建产品类型（201 + Location）
//
// # 为什么单独一个 Handler
//
// 与 `admin_extra.go` / `admin_write.go` / `admin_group_write.go` /
// `release_write_http.go` / `product_approval_http.go` 同一先例：`http.go` 的
// `Deps` 不扩字段，本批用独立的 `AdminProductTypeHandler`，由装配层
// `MountAdminProductType` 挂到同一棵 chi 路由树上。
//
// **不复用 `AdminExtraHandler`**：那个 handler 的依赖集合是只读能力
// （`ProductTypeLister` 等），把写能力塞进去会让「只读 handler 持有写服务」，
// 将来任何一次误挂都会变成未授权写入口的直接通道。
//
// # 响应形状
//
// 201 + `Location: /api/v1/admin/product_types/{id}` + 单个 `ProductType`。
//
// Location 指向**按 ID 取单个类型**的路径，而 spec 里没有这条 GET——这与
// `adminCreateProductRelease` 同一处理（`releaseWriteLocationPrefix` 的注释：
// 指向 `.../product_releases/{id}`，而 `adminGetProductRelease` 不在本批契约里）。
// 语义是「该资源将来可通过这个 URI 定位」，比指向列表更精确。
//
// # 请求体字段
//
// `code` / `name` 必填；其余是附加可写字段（见 `product_type_write.go` 文件头）。
// `description` **不在**请求体结构里——传了会被 `httpx.DecodeJSON` 的
// DisallowUnknownFields 判成 422 并指明 field=description，而不是静默忽略。
// 这是刻意的：库里没有承载它的列，静默忽略会让调用方以为「描述已保存」。
//
// # 鉴权
//
// 管理端端点，装配层已套 `requireAuth(admin)`；handler 内的 `requireAdmin`
// 是**第二道**校验（与其它管理端 handler 同口径），用于拒绝错误类型的令牌。
// 本端点不写审计主体，因此不需要解析 claims.Subject（与营销组端点同类）。

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// adminProductTypeLocationPrefix 是新建产品类型 201 响应的 Location 前缀。
const adminProductTypeLocationPrefix = "/api/v1/admin/product_types/"

// productTypeWriteMaxBodyBytes 是本端点的请求体上限（64 KiB）。
//
// 契约声明的字段都很短（code/name 各 64），能力清单最多 16 条 × 50 字符；
// 64 KiB 留足 JSON 转义空间，同时挡住明显畸形的请求。
const productTypeWriteMaxBodyBytes = 64 << 10

// AdminProductTypeDeps 是产品类型写端点的依赖集合，任一为 nil 即拒绝构造。
type AdminProductTypeDeps struct {
	Types      *ProductTypeWriteService
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// AdminProductTypeHandler 是 `adminCreateProductType` 的 HTTP 处理器。
//
// 零值不可用，必须以 `NewAdminProductTypeHandler` 构造。
type AdminProductTypeHandler struct {
	types      *ProductTypeWriteService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewAdminProductTypeHandler 构造处理器；任一依赖为 nil 即拒绝（fail-closed）。
func NewAdminProductTypeHandler(deps AdminProductTypeDeps) (*AdminProductTypeHandler, error) {
	switch {
	case deps.Types == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: AdminProductTypeDeps.Types 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: AdminProductTypeDeps.ClaimsFrom 不能为 nil（handler 装配缺失）")
	}
	return &AdminProductTypeHandler{types: deps.Types, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdminProductType 注册产品类型新建路由（装配层负责套 `requireAuth(admin)`）。
func (h *AdminProductTypeHandler) MountAdminProductType(r chi.Router) {
	r.Post("/admin/product_types", h.handleAdminCreateProductType)
}

// handleAdminCreateProductType 新建产品类型（POST /admin/product_types）。
func (h *AdminProductTypeHandler) handleAdminCreateProductType(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	var req productTypeCreateRequest
	if derr := httpx.DecodeJSON(w, r, &req, productTypeWriteMaxBodyBytes); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	in, err := req.toInput()
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	t, err := h.types.Create(r.Context(), in)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.Created(w, adminProductTypeLocationPrefix+formatID(t.ID), newProductTypeResponse(t))
}

// requireAdmin 校验管理端令牌（与其它管理端 handler 的第二道校验同口径）。
func (h *AdminProductTypeHandler) requireAdmin(ctx context.Context) error {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	return authz.RequireType(c, authz.TypAdmin)
}

// ─────────────────────────────────────────────────────────────
// 请求体
// ─────────────────────────────────────────────────────────────

// productTypeCreateRequest 是 `adminCreateProductType` 的请求体。
//
// `Code` / `Name` 用 `*string` 以区分「未提交」与「提交空串」：两者都应 422，
// 但字段级错误信息不同（前者「不能为空」来自必填校验，后者来自归一化）。
// 这里统一交给 `toInput` 的必填校验处理，与 `cpuModelCreateRequest` 同一写法。
//
// `Description` **刻意缺席**（见文件头）。`Capabilities` 收 `[]string`：
// 契约没有声明它，但库里有 `capabilities_json`，接受它属于纯增量。
type productTypeCreateRequest struct {
	Code                *string  `json:"code"`
	Name                *string  `json:"name"`
	Icon                *string  `json:"icon"`
	PurchaseTemplateKey *string  `json:"purchase_template_key"`
	ConsoleTemplateKey  *string  `json:"console_template_key"`
	Capabilities        []string `json:"capabilities"`
	BillingMode         *string  `json:"billing_mode"`
	FulfillmentMode     *string  `json:"fulfillment_mode"`
	PluginDriven        *bool    `json:"plugin_driven"`
	SortOrder           *uint16  `json:"sort_order"`
	Enabled             *bool    `json:"enabled"`
}

// toInput 把请求体转成新建输入。
//
// **code 与 name 必填**：契约的 `required: [code, name]` 与列 `NOT NULL` 一致。
// 缺字段在这里报 422 并指明字段，而不是落库时被列约束兜成 500。
func (req productTypeCreateRequest) toInput() (ProductTypeCreateInput, error) {
	if req.Code == nil {
		return ProductTypeCreateInput{}, errs.New(errs.CodePLTValidationFailed, "code 不能为空").
			WithFields(errs.FieldError{Field: "code", Message: "不能为空"})
	}
	if req.Name == nil {
		return ProductTypeCreateInput{}, errs.New(errs.CodePLTValidationFailed, "name 不能为空").
			WithFields(errs.FieldError{Field: "name", Message: "不能为空"})
	}
	in := ProductTypeCreateInput{
		Code:                *req.Code,
		Name:                *req.Name,
		PurchaseTemplateKey: req.PurchaseTemplateKey,
		ConsoleTemplateKey:  req.ConsoleTemplateKey,
		Capabilities:        req.Capabilities,
		PluginDriven:        req.PluginDriven != nil && *req.PluginDriven,
		Enabled:             req.Enabled,
	}
	if req.Icon != nil {
		in.Icon = *req.Icon
	}
	if req.BillingMode != nil {
		in.BillingMode = BillingMode(*req.BillingMode)
	}
	if req.FulfillmentMode != nil {
		in.FulfillmentMode = FulfillmentMode(*req.FulfillmentMode)
	}
	if req.SortOrder != nil {
		in.SortOrder = *req.SortOrder
	}
	return in, nil
}
