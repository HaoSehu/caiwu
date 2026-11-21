package catalog

// CPU 型号目录的管理端 HTTP 层（4 条端点）。
//
// # 路由（相对 `/api/v1`）
//
//	GET    /admin/cpu_models       型号列表（全量，含已下架）
//	POST   /admin/cpu_models       新增型号
//	PATCH  /admin/cpu_models/{id}  修改型号（部分更新）
//	DELETE /admin/cpu_models/{id}  删除型号（被商品引用 → 409）
//
// # 为什么单独一个文件与 handler
//
// 与 `admin_extra.go` / `admin_write.go` / `admin_group_write.go` 同一先例：
// `http.go` 的 `Deps` 不扩字段，写端点由独立的 `AdminCpuModelHandler` 承载，
// 装配层用 `MountAdminCpuModel` 挂到同一棵 chi 路由树上。后续批次可并入
// `Handler`，届时只搬方法、不改行为。
//
// # 列表**不分页**（如实说明）
//
// spec 的 `adminListCpuModels` 没有 page / page_size 参数，响应是
// `{data: [...]}` 而不是分页信封。型号目录是配置型小表（一个机房的 CPU
// 型号通常几十条），分页只会让前端多写一套翻页逻辑而没有收益。
// 因此这里**不接** `httpx.ParsePage`：接一个 spec 里不存在的参数只会
// 让「传了 page 却没翻页」成为新的迷惑点。
//
// # 响应是 spec 的超集
//
// `CpuModel` 的响应字段见 `cpuModelResponse`：spec 声明的 4 个（id/name/vendor/cores）
// 之外，补了 code / threads / 频率 / enabled / sort_order / remark / 时间戳。
// 理由见 `cpu_model.go` 文件头：库里有这些列，管理端要能编辑它们。
//
// # 鉴权
//
// 四条都是管理端端点，装配层已套 `requireAuth(admin)`；handler 内的
// `requireAdmin` 是**第二道**校验（与其它管理端 handler 同口径），
// 用于拒绝错误类型的令牌（client 令牌即便被中间件放行也在这里 403）。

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

// adminCpuModelLocationPrefix 是新建型号 201 Location 的前缀。
const adminCpuModelLocationPrefix = "/api/v1/admin/cpu_models/"

// AdminCpuModelDeps 是 CPU 型号 handler 的依赖集合，任一为 nil 即拒绝构造。
type AdminCpuModelDeps struct {
	Models     *CpuModelService
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// AdminCpuModelHandler 是 4 条 CPU 型号端点的 HTTP 处理器。
//
// 零值不可用，必须以 `NewAdminCpuModelHandler` 构造。
type AdminCpuModelHandler struct {
	models     *CpuModelService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewAdminCpuModelHandler 构造处理器；任一依赖为 nil 即拒绝（fail-closed）。
func NewAdminCpuModelHandler(deps AdminCpuModelDeps) (*AdminCpuModelHandler, error) {
	switch {
	case deps.Models == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: AdminCpuModelDeps.Models 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: AdminCpuModelDeps.ClaimsFrom 不能为 nil（handler 装配缺失）")
	}
	return &AdminCpuModelHandler{models: deps.Models, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdminCpuModel 注册 4 条管理端 CPU 型号路由（装配层负责套 `requireAuth(admin)`）。
func (h *AdminCpuModelHandler) MountAdminCpuModel(r chi.Router) {
	r.Get("/admin/cpu_models", h.handleAdminListCpuModels)
	r.Post("/admin/cpu_models", h.handleAdminCreateCpuModel)
	r.Patch("/admin/cpu_models/{id}", h.handleAdminUpdateCpuModel)
	r.Delete("/admin/cpu_models/{id}", h.handleAdminDeleteCpuModel)
}

// handleAdminListCpuModels 列出全部型号（含已下架）。
func (h *AdminCpuModelHandler) handleAdminListCpuModels(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	items, err := h.models.List(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	out := make([]cpuModelResponse, 0, len(items))
	for i := range items {
		out = append(out, newCpuModelResponse(&items[i]))
	}
	// 契约形状是 `{data: [...]}`：WriteJSON 会包成
	// `{"code":0,"message":"ok","data":[...]}`，与 schema 的
	// `properties.data.type: array` 逐字对应。
	//
	// **不要**再套一层 `{data: out}`：那会得到 `data.data`，与 spec 不符
	// （同 `sms.AdminReadHandler` 的列表端点）。
	httpx.WriteJSON(w, http.StatusOK, out)
}

// handleAdminCreateCpuModel 新增型号（POST /admin/cpu_models）。
func (h *AdminCpuModelHandler) handleAdminCreateCpuModel(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	var req cpuModelCreateRequest
	if derr := httpx.DecodeJSON(w, r, &req, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	in, err := req.toInput()
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	m, err := h.models.Create(r.Context(), in)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.Created(w, adminCpuModelLocationPrefix+formatID(m.ID), newCpuModelResponse(m))
}

// handleAdminUpdateCpuModel 修改型号（PATCH /admin/cpu_models/{id}）。
func (h *AdminCpuModelHandler) handleAdminUpdateCpuModel(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	var req cpuModelUpdateRequest
	if derr := httpx.DecodeJSON(w, r, &req, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	in, err := req.toInput()
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	m, err := h.models.Update(r.Context(), id, in)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newCpuModelResponse(m))
}

// handleAdminDeleteCpuModel 删除型号（DELETE /admin/cpu_models/{id}）。
func (h *AdminCpuModelHandler) handleAdminDeleteCpuModel(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	if err := h.models.Delete(r.Context(), id); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// requireAdmin 校验管理端令牌（与其它管理端 handler 的第二道校验同口径）。
func (h *AdminCpuModelHandler) requireAdmin(ctx context.Context) error {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	return authz.RequireType(c, authz.TypAdmin)
}

// ─────────────────────────────────────────────────────────────
// 请求体
// ─────────────────────────────────────────────────────────────

// cpuModelCreateRequest 是 `adminCreateCpuModel` 的请求体。
//
// 字段名按 spec 的三个（name / vendor / cores），其余是**附加可写字段**
// （spec 未声明，纯增量；理由见 `cpu_model.go` 文件头）。
//
// 数值字段收 `*uint16` / `*int16` 而不是 int：
//   - `cores: -1` 必须在这里被判成类型不匹配（422），而不是回绕成 65535；
//   - `threads` / 频率的「未提交」与「提交 0」需要区分（0 非法，未提交合法）。
type cpuModelCreateRequest struct {
	Name    *string `json:"name"`
	Vendor  *string `json:"vendor"`
	Cores   *uint16 `json:"cores"`
	Code    *string `json:"code"`
	Threads *uint16 `json:"threads"`
	// BaseClockMhz / BoostClockMhz 用 **值 + 存在标志**：encoding/json 对
	// `*int16` 的 `null` 与「未提交」都给出 nil，而新建时两者语义相同
	// （都不设置），因此这里直接收 `*int16` 即可，不需要三态。
	BaseClockMhz  *int16  `json:"base_clock_mhz"`
	BoostClockMhz *int16  `json:"boost_clock_mhz"`
	Enabled       *bool   `json:"enabled"`
	SortOrder     *int32  `json:"sort_order"`
	Remark        *string `json:"remark"`
}

// toInput 把请求体转成新建输入。
//
// **name 与 cores 必填**：spec 的 `required: [name]` 只列了 name，但 cores
// 在库里是 `NOT NULL` 且带 `CHECK (cores > 0)`——没有核数的 CPU 型号没有
// 任何展示与配置意义。缺 cores 在这里报 422 并指明字段，而不是落库时
// 被约束兜成 500。
func (req cpuModelCreateRequest) toInput() (CpuModelCreateInput, error) {
	if req.Name == nil {
		return CpuModelCreateInput{}, errs.New(errs.CodePLTValidationFailed, "name 不能为空").
			WithFields(errs.FieldError{Field: "name", Message: "不能为空"})
	}
	if req.Cores == nil {
		return CpuModelCreateInput{}, errs.New(errs.CodePLTValidationFailed, "cores 不能为空").
			WithFields(errs.FieldError{Field: "cores", Message: "不能为空"})
	}
	in := CpuModelCreateInput{
		Code:          req.Code,
		ModelName:     *req.Name,
		Cores:         *req.Cores,
		Threads:       req.Threads,
		BaseClockMhz:  req.BaseClockMhz,
		BoostClockMhz: req.BoostClockMhz,
		Enabled:       req.Enabled,
		Remark:        "",
	}
	if req.Vendor != nil {
		in.Vendor = *req.Vendor
	}
	if req.SortOrder != nil {
		in.SortOrder = *req.SortOrder
	}
	if req.Remark != nil {
		in.Remark = *req.Remark
	}
	return in, nil
}

// cpuModelUpdateRequest 是 `adminUpdateCpuModel` 的请求体（部分更新）。
//
// 全部字段可空：字段缺席 = 「不改动」。可空的可空列（两个频率）用
// `NullableInt16` 表达第三态：显式 `null` = 清空为 SQL NULL。
//
// 三态的判定靠「键是否存在」而不是「值是否为 nil」：`encoding/json` 对
// `*int16` 的 `null` 与「未提交」都给 nil，因此频率字段收 `json.RawMessage`
// 后自行判定（见 `toInput` 中的 parseNullableInt16）。
type cpuModelUpdateRequest struct {
	Name          *string         `json:"name"`
	Vendor        *string         `json:"vendor"`
	Cores         *uint16         `json:"cores"`
	Code          *string         `json:"code"`
	Threads       *uint16         `json:"threads"`
	BaseClockMhz  json.RawMessage `json:"base_clock_mhz"`
	BoostClockMhz json.RawMessage `json:"boost_clock_mhz"`
	Enabled       *bool           `json:"enabled"`
	SortOrder     *int32          `json:"sort_order"`
	Remark        *string         `json:"remark"`
}

// toInput 把请求体转成修改输入。
func (req cpuModelUpdateRequest) toInput() (CpuModelUpdateInput, error) {
	baseClock, err := parseNullableInt16(req.BaseClockMhz, "base_clock_mhz")
	if err != nil {
		return CpuModelUpdateInput{}, err
	}
	boostClock, err := parseNullableInt16(req.BoostClockMhz, "boost_clock_mhz")
	if err != nil {
		return CpuModelUpdateInput{}, err
	}
	return CpuModelUpdateInput{
		Code:          req.Code,
		Vendor:        req.Vendor,
		ModelName:     req.Name,
		Cores:         req.Cores,
		Threads:       req.Threads,
		BaseClockMhz:  baseClock,
		BoostClockMhz: boostClock,
		Enabled:       req.Enabled,
		SortOrder:     req.SortOrder,
		Remark:        req.Remark,
	}, nil
}

// parseNullableInt16 解析「未提交 / null / 数值」三态。
//
// 空 RawMessage（字段缺席）→ Set=false；
// 字面 `null`            → Set=true, Value=nil（显式清空）；
// JSON 整数             → Set=true, Value=&v（超出 int16 范围 → 422）。
func parseNullableInt16(raw json.RawMessage, field string) (NullableInt16, error) {
	if len(raw) == 0 {
		return NullableInt16{}, nil
	}
	text := strings.TrimSpace(string(raw))
	if text == "null" {
		return NullableInt16{Set: true, Value: nil}, nil
	}
	n, err := strconv.ParseInt(text, 10, 16)
	if err != nil {
		return NullableInt16{}, errs.Newf(errs.CodePLTValidationFailed,
			"%s 必须是整数（MHz）或 null", field).
			WithFields(errs.FieldError{Field: field, Message: "必须是整数（MHz）或 null"})
	}
	v := int16(n)
	return NullableInt16{Set: true, Value: &v}, nil
}

// ─────────────────────────────────────────────────────────────
// 响应
// ─────────────────────────────────────────────────────────────

// cpuModelResponse 是 CPU 型号的对外表示。
//
// spec 声明 `id / name / vendor / cores`；其余为附加字段（纯增量）。
// `id` 输出字符串（全局「ID 对外一律字符串」约定）。
// 两个频率为 null 表示未标注。
type cpuModelResponse struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	Vendor        string  `json:"vendor"`
	Cores         uint16  `json:"cores"`
	Code          string  `json:"code"`
	Threads       uint16  `json:"threads"`
	BaseClockMhz  *int16  `json:"base_clock_mhz"`
	BoostClockMhz *int16  `json:"boost_clock_mhz"`
	Enabled       bool    `json:"enabled"`
	SortOrder     int32   `json:"sort_order"`
	Remark        string  `json:"remark"`
	CreatedAt     *string `json:"created_at"`
	UpdatedAt     *string `json:"updated_at"`
}

// newCpuModelResponse 把领域模型映射为响应 DTO。
func newCpuModelResponse(m *CpuModel) cpuModelResponse {
	createdAt := m.CreatedAt
	updatedAt := m.UpdatedAt
	return cpuModelResponse{
		ID:            formatID(m.ID),
		Name:          m.ModelName,
		Vendor:        m.Vendor,
		Cores:         m.Cores,
		Code:          m.Code,
		Threads:       m.Threads,
		BaseClockMhz:  m.BaseClockMhz,
		BoostClockMhz: m.BoostClockMhz,
		Enabled:       m.Enabled,
		SortOrder:     m.SortOrder,
		Remark:        m.Remark,
		CreatedAt:     formatTime(&createdAt),
		UpdatedAt:     formatTime(&updatedAt),
	}
}
