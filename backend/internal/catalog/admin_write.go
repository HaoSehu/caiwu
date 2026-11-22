package catalog

// 商品写路径 + 属性 Schema + 体验模板的管理端端点（8 条）。
//
// # 为什么单独一个文件与 handler
//
// 与 `admin_extra.go` 同一先例：`http.go` 的 `Deps` 不扩字段，本批用独立的
// `AdminWriteHandler`，由装配层 `MountAdminWrite` 挂到同一棵 chi 路由树上。
// 后续批次可并入 `Handler`，届时只搬方法、不改行为。
//
// # 路由（相对 `/api/v1`）
//
//	POST   /admin/catalog/products                 新建商品
//	PATCH  /admin/catalog/products/{id}            修改商品（同时追加发布包）
//	DELETE /admin/catalog/products/{id}            软删商品
//	POST   /admin/catalog/products/{id}/restore    恢复商品
//	GET    /admin/catalog/attribute_schemas        属性 Schema 版本列表
//	POST   /admin/catalog/attribute_schemas        新建属性 Schema 版本
//	GET    /admin/catalog/console_templates        体验模板（kind=console）列表
//	POST   /admin/catalog/console_templates        注册体验模板
//
// # 鉴权
//
// 全部是管理端端点，装配层已套 `requireAuth(admin)`；handler 内的
// `requireAdmin` 是**第二道**校验（与 admin_extra.go 一致），用于拒绝
// 错误类型的令牌（client 令牌即便被中间件放行也在这里 403）。
//
// # 请求体是**部分更新**（与 spec 的 PATCH 语义一致）
//
// 可空字段用指针承载：字段缺席 = 「不改动」，显式 null = 「清空」。
// 这条区分对商品尤其重要——一次只改价格的保存若把 console_template 清空，
// 控制台的 ConsoleActionPolicy 会 fail-closed 成 console_unavailable，
// 而运营在界面上只看到「保存成功」。
//
// `name` / `product_type` / `pricing_cents` 仍然必填（全量替换「身份与价格」
// 三要素）：它们是发布包 manifest 的核心内容，缺任何一项都无法冻结出一份
// 完整快照。spec 的 `ProductInput.required` 同样只列了前两个。

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// AdminWriteDeps 是写路径 handler 的依赖集合，任一为 nil 即拒绝构造。
type AdminWriteDeps struct {
	Products   *ProductWriteService
	Schemas    *AttributeSchemaService
	Templates  *ExperienceTemplateService
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// AdminWriteHandler 是 8 条写端点的 HTTP 处理器。
type AdminWriteHandler struct {
	products   *ProductWriteService
	schemas    *AttributeSchemaService
	templates  *ExperienceTemplateService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewAdminWriteHandler 构造处理器；任一依赖为 nil 即拒绝（fail-closed）。
func NewAdminWriteHandler(deps AdminWriteDeps) (*AdminWriteHandler, error) {
	switch {
	case deps.Products == nil:
		return nil, errs.New(errs.CodePLTInternal, "catalog: AdminWriteDeps.Products 不能为 nil（handler 装配缺失）")
	case deps.Schemas == nil:
		return nil, errs.New(errs.CodePLTInternal, "catalog: AdminWriteDeps.Schemas 不能为 nil（handler 装配缺失）")
	case deps.Templates == nil:
		return nil, errs.New(errs.CodePLTInternal, "catalog: AdminWriteDeps.Templates 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "catalog: AdminWriteDeps.ClaimsFrom 不能为 nil（handler 装配缺失）")
	}
	return &AdminWriteHandler{
		products:   deps.Products,
		schemas:    deps.Schemas,
		templates:  deps.Templates,
		claimsFrom: deps.ClaimsFrom,
	}, nil
}

// MountAdminWrite 注册 8 条管理端写路由（装配层负责套 `requireAuth(admin)`）。
func (h *AdminWriteHandler) MountAdminWrite(r chi.Router) {
	r.Post("/admin/catalog/products", h.handleAdminCreateProduct)
	r.Patch("/admin/catalog/products/{id}", h.handleAdminUpdateProduct)
	r.Delete("/admin/catalog/products/{id}", h.handleAdminDeleteProduct)
	r.Post("/admin/catalog/products/{id}/restore", h.handleAdminRestoreProduct)
	r.Get("/admin/catalog/attribute_schemas", h.handleAdminListAttributeSchemas)
	r.Post("/admin/catalog/attribute_schemas", h.handleAdminCreateAttributeSchema)
	r.Get("/admin/catalog/console_templates", h.handleAdminListConsoleTemplates)
	r.Post("/admin/catalog/console_templates", h.handleAdminCreateConsoleTemplate)
}

// ── 商品 ──

// handleAdminCreateProduct 新建商品（POST /admin/catalog/products）。
func (h *AdminWriteHandler) handleAdminCreateProduct(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	var req productWriteRequest
	if derr := httpx.DecodeJSON(w, r, &req, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	in, err := req.toInput()
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	p, err := h.products.Create(r.Context(), in)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.Created(w, adminProductLocationPrefix+formatID(p.ID), newAdminProductResponse(p))
}

// handleAdminUpdateProduct 修改商品（PATCH /admin/catalog/products/{id}）。
func (h *AdminWriteHandler) handleAdminUpdateProduct(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	var req productWriteRequest
	if derr := httpx.DecodeJSON(w, r, &req, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	in, err := req.toInput()
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	p, err := h.products.Update(r.Context(), id, in)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAdminProductResponse(p))
}

// handleAdminDeleteProduct 软删商品（DELETE /admin/catalog/products/{id}）。
func (h *AdminWriteHandler) handleAdminDeleteProduct(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	if err := h.products.Delete(r.Context(), id); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// handleAdminRestoreProduct 恢复商品（POST /admin/catalog/products/{id}/restore）。
func (h *AdminWriteHandler) handleAdminRestoreProduct(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	p, err := h.products.Restore(r.Context(), id)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAdminProductResponse(p))
}

// adminProductLocationPrefix 是新建商品 201 响应的 Location 前缀。
const adminProductLocationPrefix = "/api/v1/admin/catalog/products/"

// productWriteRequest 是商品写请求体。
//
// 字段集以**库的真实列**为准（见 ProductWriteInput 的注释），不是 spec
// `ProductInput` 的假字段。金额一律整数分（`Money` = int64），不收小数：
// 前端若传 `99.5` 会被 DecodeJSON 判成「字段类型不匹配」（422），
// 这正是我们要的——静默截断会把 ¥99.5 变成 ¥99 或 ¥100。
type productWriteRequest struct {
	Name        string  `json:"name"`
	GroupID     *string `json:"group_id"`
	ServiceType *string `json:"service_type"`
	ProductType string  `json:"product_type"`
	// SetupFeeCents / Stock / Status / SortOrder / AutoSetup 为 nil 表示「本次不改」：
	// Create 用列默认值，Update 保留现值（见 ProductWriteInput 的注释）。
	// 全部用指针是关键——值类型在 PATCH 未传时会被解码成 0/false，静默清零资损字段。
	ConsoleTemplate     *string          `json:"console_template"`
	PurchaseTemplateKey *string          `json:"purchase_template_key"`
	DisplayName         *string          `json:"display_name"`
	Remark              *string          `json:"remark"`
	PricingCents        map[string]int64 `json:"pricing_cents"`
	SetupFeeCents       *int64           `json:"setup_fee_cents"`
	Stock               *int32           `json:"stock"`
	Status              *string          `json:"status"`
	SortOrder           *int32           `json:"sort_order"`
	AutoSetup           *bool            `json:"auto_setup"`
	ConfigOptions       json.RawMessage  `json:"config_options"`
	PurchaseRequires    json.RawMessage  `json:"purchase_requires"`
}

// toInput 把请求体转成领域输入。
//
// 这里的错误全部是**字段级 422**：ID 解析失败、状态不在闭集、价格周期非法。
// 缺失的可空字段在领域层被归一成 nil（见 normalizeProductWriteInput）。
func (req productWriteRequest) toInput() (ProductWriteInput, error) {
	groupID, err := parseOptionalIDText(req.GroupID, "group_id")
	if err != nil {
		return ProductWriteInput{}, err
	}
	var status *ProductStatus
	if req.Status != nil {
		raw := strings.TrimSpace(*req.Status)
		if raw != "" {
			s := ProductStatus(raw)
			if !s.Valid() {
				return ProductWriteInput{}, errs.Newf(errs.CodePLTValidationFailed,
					"status 非法：%q（只允许 on_sale / off_sale）", raw).
					WithFields(errs.FieldError{Field: "status", Message: "只允许 on_sale / off_sale"})
			}
			status = &s
		}
	}
	pricing, err := parsePricingCents(req.PricingCents)
	if err != nil {
		return ProductWriteInput{}, err
	}
	return ProductWriteInput{
		Name:                req.Name,
		GroupID:             groupID,
		ServiceTypeCode:     req.ServiceType,
		ProductTypeCode:     req.ProductType,
		ConsoleTemplate:     req.ConsoleTemplate,
		PurchaseTemplateKey: req.PurchaseTemplateKey,
		CustomDisplayName:   req.DisplayName,
		Remark:              req.Remark,
		PricingCents:        pricing,
		SetupFeeCents:       req.SetupFeeCents,
		Stock:               req.Stock,
		Status:              status,
		SortOrder:           req.SortOrder,
		AutoSetup:           req.AutoSetup,
		ConfigOptions:       req.ConfigOptions,
		PurchaseRequires:    req.PurchaseRequires,
	}, nil
}

// parsePricingCents 把「周期字符串 → 整数分」翻译成领域枚举键。
//
// 未知周期**必须报错**而不是丢弃：丢掉一个周期就是少卖一个档位，
// 而运营在界面上看到的是「保存成功」。
func parsePricingCents(raw map[string]int64) (map[BillingCycle]int64, error) {
	if raw == nil {
		return nil, nil
	}
	out := make(map[BillingCycle]int64, len(raw))
	for cycle, cents := range raw {
		c := BillingCycle(cycle)
		if !c.Valid() {
			return nil, errs.Newf(errs.CodePLTValidationFailed,
				"pricing_cents 含未知计费周期：%q（只允许 monthly/quarterly/semiannually/annually/biennially/triennially/onetime）", cycle).
				WithFields(errs.FieldError{Field: "pricing_cents", Message: "未知周期 " + cycle})
		}
		out[c] = cents
	}
	return out, nil
}

// ── 属性 Schema ──

// handleAdminListAttributeSchemas 列出某产品类型的 Schema 版本（GET，query 必填 code）。
func (h *AdminWriteHandler) handleAdminListAttributeSchemas(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	code := strings.TrimSpace(r.URL.Query().Get("product_type_code"))
	versions, err := h.schemas.List(r.Context(), code)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	out := make([]attributeSchemaVersionDTO, 0, len(versions))
	for i := range versions {
		dto, convErr := newAttributeSchemaVersionDTO(&versions[i])
		if convErr != nil {
			errs.WriteProblem(w, r, convErr)
			return
		}
		out = append(out, dto)
	}
	// **直接传切片**，不包 `struct{ Data []T }`：httpx.WriteJSON 会把它包成
	// `{"code":0,"message":"ok","data":[...]}`，与 spec 的
	// `properties.data.type: array` 逐字对应。再套一层会产生
	// `{"data":{"data":[...]}}` 的双层嵌套（admin_extra.go 里三处列表正是这个
	// 历史偏差，本文件不复制；修它们属于另一批，见 coordinatorTodo）。
	httpx.WriteJSON(w, http.StatusOK, out)
}

// handleAdminCreateAttributeSchema 新建 Schema 版本（POST /admin/catalog/attribute_schemas）。
func (h *AdminWriteHandler) handleAdminCreateAttributeSchema(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	var req attributeSchemaWriteRequest
	if derr := httpx.DecodeJSON(w, r, &req, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	fields := req.toFields()
	version, err := h.schemas.Create(r.Context(), req.ProductTypeCode, fields, req.Activate)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	dto, err := newAttributeSchemaVersionDTO(version)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.Created(w, attributeSchemaLocationPrefix, dto)
}

// attributeSchemaLocationPrefix 是新建 Schema 版本的 Location。
//
// 版本没有独立的 GET 端点（列表已含全部字段），因此 Location 指向列表本身：
// 语义是「该资源可以通过这个集合定位」，比编造一个不存在的路径诚实。
const attributeSchemaLocationPrefix = "/api/v1/admin/catalog/attribute_schemas"

// attributeSchemaWriteRequest 是新建 Schema 版本的请求体。
//
// `activate` 字段 spec 里没有，但旧实现（ProductRegistryController:187）
// 支持它，且这是运营「新建并切换生效版本」的唯一方式——没有它只能靠约定。
type attributeSchemaWriteRequest struct {
	ProductTypeCode string                `json:"product_type_code"`
	Fields          []attributeFieldInput `json:"fields"`
	Activate        bool                  `json:"activate"`
}

// attributeFieldInput 是单个字段定义。
//
// type 的取值是**域内闭集** text/number/select/bool（见 attribute.go 的映射
// 注释：integer→number、enum→select、string→text、boolean→bool）。
// spec 里的 `object` 没有落点，传了会得到 422 并指明允许值。
type attributeFieldInput struct {
	Key      string   `json:"key"`
	Type     string   `json:"type"`
	Required bool     `json:"required"`
	Default  *string  `json:"default"`
	Options  []string `json:"options"`
}

// toFields 把请求体转成领域字段定义。
//
// 这里**不做** `fields == nil` 的判断：那由 `AttributeSchemaService.Create`
// 统一处理（nil 与 `[]` 语义不同，判定只能有一处）。空数组会原样传下去，
// 表示「该类型确实没有可配置属性」。
//
// 字段级校验不在这里重复：`AttributeSchema` 的自洽规则（key 字符集、类型闭集、
// select 必须有选项、默认值合法）由 `NewAttributeSchemaSet` 在服务层统一执行，
// 且会带上「第 N 项」的序号——两处各写一份必然漂移。
func (req attributeSchemaWriteRequest) toFields() []AttributeSchema {
	if req.Fields == nil {
		return nil
	}
	fields := make([]AttributeSchema, 0, len(req.Fields))
	for _, f := range req.Fields {
		fields = append(fields, AttributeSchema{
			Key:      f.Key,
			Type:     AttributeType(strings.TrimSpace(f.Type)),
			Required: f.Required,
			Default:  f.Default,
			Options:  f.Options,
		})
	}
	return fields
}

// ── 体验模板 ──

// handleAdminListConsoleTemplates 列出控制台模板（kind 固定 console）。
func (h *AdminWriteHandler) handleAdminListConsoleTemplates(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items, err := h.templates.List(r.Context(), TemplateKindConsole)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	out := make([]experienceTemplateDTO, 0, len(items))
	for i := range items {
		out = append(out, newExperienceTemplateDTO(&items[i]))
	}
	// 直接传切片（理由见 handleAdminListAttributeSchemas 的注释）。
	httpx.WriteJSON(w, http.StatusOK, out)
}

// handleAdminCreateConsoleTemplate 注册控制台模板。
//
// 请求体是**真实列**：kind 固定为 console（由路径语义决定，请求体里的 kind
// 若与 console 不符则 422，而不是静默覆盖）。
func (h *AdminWriteHandler) handleAdminCreateConsoleTemplate(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	var req experienceTemplateWriteRequest
	if derr := httpx.DecodeJSON(w, r, &req, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	kind := TemplateKindConsole
	if req.Kind != nil {
		raw := strings.TrimSpace(*req.Kind)
		if raw != "" && raw != string(TemplateKindConsole) {
			errs.WriteProblem(w, r, errs.Newf(errs.CodePLTValidationFailed,
				"本端点只注册控制台模板，kind 必须为 console（收到 %q）", raw).
				WithFields(errs.FieldError{Field: "kind", Message: "必须为 console"}))
			return
		}
	}
	// version 缺省 1（与迁移列默认一致）。
	version := uint32(1)
	if req.Version != nil {
		version = *req.Version
	}
	tpl, err := h.templates.Create(r.Context(), CreateTemplateInput{
		Kind:               kind,
		TemplateKey:        req.TemplateKey,
		Name:               req.Name,
		Version:            version,
		Schema:             req.Schema,
		ComponentWhitelist: req.ComponentWhitelist,
		IsEnabled:          req.Enabled,
	})
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.Created(w, consoleTemplateLocationPrefix, newExperienceTemplateDTO(tpl))
}

// consoleTemplateLocationPrefix 是注册模板的 Location。
//
// 模板没有按 ID 读取的端点（列表已含全部字段），与 Schema 版本同一处理。
const consoleTemplateLocationPrefix = "/api/v1/admin/catalog/console_templates"

// experienceTemplateWriteRequest 是注册模板的请求体（**真实列**）。
type experienceTemplateWriteRequest struct {
	Kind               *string         `json:"kind"`
	TemplateKey        string          `json:"template_key"`
	Name               string          `json:"name"`
	Version            *uint32         `json:"version"`
	Schema             json.RawMessage `json:"schema"`
	ComponentWhitelist json.RawMessage `json:"component_whitelist"`
	Enabled            bool            `json:"enabled"`
}

// ── 鉴权 ──

// requireAdmin 校验管理端令牌（与 admin_extra.go 的第二道校验同口径）。
func (h *AdminWriteHandler) requireAdmin(ctx context.Context) error {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	return authz.RequireType(c, authz.TypAdmin)
}

// ── 请求解析 ──

// parseOptionalIDText 解析可选的正整数字符串 ID（nil / 空串 → nil）。
//
// 与 `parseOptionalIDField` 的区别：那个接收 query 字符串，本函数接收
// 请求体里已解码成 *string 的值。`"0"` 与非数字一律 422：
// 0 不是合法主键，而把 0 当「未设置」放过去会让商品静默失去分组。
func parseOptionalIDText(raw *string, field string) (*uint64, error) {
	if raw == nil {
		return nil, nil
	}
	text := strings.TrimSpace(*raw)
	if text == "" {
		return nil, nil
	}
	id, err := strconv.ParseUint(text, 10, 64)
	if err != nil || id == 0 {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"%s 必须是正整数（十进制字符串）", field).
			WithFields(errs.FieldError{Field: field, Message: "必须是正整数"})
	}
	return &id, nil
}

// ── 响应映射 ──

// attributeSchemaVersionDTO 是一个 Schema 版本。
//
// `fields` 输出**规范化后的形状**（key/type/required/default/options），
// 与写入时接受的形状一致，便于管理端「读回后在原表单上继续编辑」。
type attributeSchemaVersionDTO struct {
	ID              string                   `json:"id"`
	ProductTypeCode string                   `json:"product_type_code"`
	Version         uint32                   `json:"version"`
	Fields          []attributeFieldResponse `json:"fields"`
	Checksum        string                   `json:"checksum"`
	IsActive        bool                     `json:"is_active"`
	CreatedAt       *string                  `json:"created_at"`
	UpdatedAt       *string                  `json:"updated_at"`
}

// attributeFieldResponse 是单个字段定义的对外形状。
type attributeFieldResponse struct {
	Key      string   `json:"key"`
	Type     string   `json:"type"`
	Required bool     `json:"required"`
	Default  *string  `json:"default"`
	Options  []string `json:"options"`
}

// newAttributeSchemaVersionDTO 映射一个 Schema 版本。
//
// `Fields` 恒为非 nil 切片：JSON 里 `[]` 与 `null` 是两种形状，
// 前端对 null 调 `.map` 会崩，而「没有字段」是合法状态。
func newAttributeSchemaVersionDTO(v *AttributeSchemaVersion) (attributeSchemaVersionDTO, error) {
	if v == nil {
		return attributeSchemaVersionDTO{}, errs.New(errs.CodePLTInternal, "catalog: Schema 版本行为 nil（实现缺陷）")
	}
	fields := make([]attributeFieldResponse, 0, len(v.Fields))
	for _, f := range v.Fields {
		options := f.Options
		if options == nil {
			options = []string{}
		}
		fields = append(fields, attributeFieldResponse{
			Key:      f.Key,
			Type:     string(f.Type),
			Required: f.Required,
			Default:  f.Default,
			Options:  options,
		})
	}
	return attributeSchemaVersionDTO{
		ID:              formatID(v.ID),
		ProductTypeCode: v.ProductTypeCode,
		Version:         v.Version,
		Fields:          fields,
		Checksum:        v.Checksum,
		IsActive:        v.IsActive,
		CreatedAt:       formatTime(v.CreatedAt),
		UpdatedAt:       formatTime(v.UpdatedAt),
	}, nil
}

// experienceTemplateDTO 是体验模板的对外形状（**真实列集**）。
type experienceTemplateDTO struct {
	ID                 string          `json:"id"`
	Kind               string          `json:"kind"`
	TemplateKey        string          `json:"template_key"`
	Name               string          `json:"name"`
	Version            uint32          `json:"version"`
	Schema             json.RawMessage `json:"schema,omitempty"`
	ComponentWhitelist json.RawMessage `json:"component_whitelist,omitempty"`
	Checksum           string          `json:"checksum"`
	IsBuiltin          bool            `json:"is_builtin"`
	Enabled            bool            `json:"enabled"`
	CreatedAt          *string         `json:"created_at"`
	UpdatedAt          *string         `json:"updated_at"`
}

// newExperienceTemplateDTO 映射一个模板。
//
// Schema / ComponentWhitelist 经 `safeRawJSON` 过滤：非法 JSON 直接透传会让
// encoding/json 在写响应时失败（此时状态码已发出，客户端只拿到半截 body），
// 因此宁可不给该字段。
func newExperienceTemplateDTO(t *ExperienceTemplate) experienceTemplateDTO {
	var schema json.RawMessage
	if t.Schema != nil {
		schema = safeRawJSON(*t.Schema)
	}
	var whitelist json.RawMessage
	if t.ComponentWhitelist != nil {
		whitelist = safeRawJSON(*t.ComponentWhitelist)
	}
	return experienceTemplateDTO{
		ID:                 formatID(t.ID),
		Kind:               string(t.Kind),
		TemplateKey:        t.TemplateKey,
		Name:               t.Name,
		Version:            t.Version,
		Schema:             schema,
		ComponentWhitelist: whitelist,
		Checksum:           t.Checksum,
		IsBuiltin:          t.IsBuiltin,
		Enabled:            t.IsEnabled,
		CreatedAt:          formatTime(t.CreatedAt),
		UpdatedAt:          formatTime(t.UpdatedAt),
	}
}
