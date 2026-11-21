// member_level_admin_http.go —— 管理端会员等级（/admin/member_levels）的 HTTP 层。
//
// 两个端点（与 openapi 路径逐字一致，相对 `/api/v1`）：
//
//	GET  /admin/member_levels   adminListMemberLevels
//	POST /admin/member_levels   adminCreateMemberLevel
//
// # 为什么单独一个 Handler
//
// 与 `admin_extra.go` / `role_http.go` / `verification_admin_http.go` 同一
// 先例：`Handler` 的 `HandlerDeps` 把依赖全部设成必填（fail-closed），
// 把等级管理塞进去会让「等级仓储未接线」变成「整个 identity 域起不来」。
// 独立的 `MemberLevelAdminHandler` 由装配层并列挂载，路径不重叠，chi 不冲突。
//
// # 响应形状
//
// 列表是 `{data: [...]}` 而**不是**分页信封——契约的
// `adminListMemberLevels` 只声明了 `properties.data.type: array`，没有 `links`。
// 这与 `adminListMarketingGroups` / `adminListProductTypes` 同类。
//
// 新建是 201 + `Location`（API-DESIGN §1.1）。契约没有「按 ID 取单个等级」
// 的端点，因此 Location 指向列表本身（与 `attributeSchemaLocationPrefix` /
// `marketingGroupLocationPrefix` 同一先例）。
//
// # 鉴权
//
// 两条都是管理端端点，装配层已套 `requireAuth(admin)`；handler 内的
// `requireAdmin` 是**第二道**校验，用于拒绝错误类型的令牌。
// 本组端点不写审计主体（等级配置不是对会员的直接操作），因此不解析
// claims.Subject——但**必须**校验 claims 存在，否则匿名请求会被当成管理员。
package identity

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

// 管理端会员等级的路由常量（相对 /api/v1）。
const (
	memberLevelAdminPath = "/admin/member_levels"
	// memberLevelLocationPrefix 是新建等级 201 响应的 Location。
	memberLevelLocationPrefix = "/api/v1" + memberLevelAdminPath
)

// memberLevelMaxBodyBytes 是新建等级的请求体上限。
//
// thresholds 上限 32 个键、name 50 字符、remark 255 字符，1 KiB 就够；
// 但 thresholds 的值是自由形状，取 64 KiB 留足余量，同时挡住把大对象
// 塞进配置的误用。
const memberLevelMaxBodyBytes = 64 << 10

// MemberLevelAdminHandlerDeps 是管理端会员等级的依赖集合。
//
// 全部非 nil：缺任何一环都应启动失败，而不是运行时降级。
type MemberLevelAdminHandlerDeps struct {
	// Service 是等级列表与新建用例层。
	Service *MemberLevelAdminService
	// ClaimsFrom 读取中间件写入 context 的已校验 claims（装配层注入）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// MemberLevelAdminHandler 是两条管理端等级端点的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以
// `NewMemberLevelAdminHandler` 构造。
type MemberLevelAdminHandler struct {
	svc        *MemberLevelAdminService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewMemberLevelAdminHandler 构造处理器；任一依赖为 nil 即拒绝（fail-closed）。
func NewMemberLevelAdminHandler(deps MemberLevelAdminHandlerDeps) (*MemberLevelAdminHandler, error) {
	switch {
	case deps.Service == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: MemberLevelAdminHandlerDeps.Service 不能为 nil（否则等级端点无实现）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: MemberLevelAdminHandlerDeps.ClaimsFrom 不能为 nil（否则无法取当前管理员）")
	}
	return &MemberLevelAdminHandler{svc: deps.Service, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdminMemberLevels 注册 2 条管理端等级路由。
//
// 装配层必须在**已套 requireAuth(manager, authz.TypAdmin)** 的分组上调用。
func (h *MemberLevelAdminHandler) MountAdminMemberLevels(r chi.Router) {
	r.Get(memberLevelAdminPath, h.handleAdminListMemberLevels)
	r.Post(memberLevelAdminPath, h.handleAdminCreateMemberLevel)
}

// ── DTO ─────────────────────────────────────────────────────────────────

// memberLevelInputDTO 是新建等级的请求体（契约 `MemberLevelInput`）。
//
// `DiscountBP` 用 `int` 而不是 int32：JSON 解码到 int32 会因超出范围失败，
// 而错误信息是「字段类型不匹配」——看不出是「值太大」。用 int 拿到原值，
// 再由领域层给出「必须在 1..10000 之间」的明确 422。
//
// `Thresholds` 用 `map[string]any` 承接任意形状（契约
// `additionalProperties: true`）；不声明具体结构是因为契约本身不约束。
type memberLevelInputDTO struct {
	Name       string         `json:"name"`
	DiscountBP int            `json:"discount_bp"`
	Thresholds map[string]any `json:"thresholds,omitempty"`
}

// memberLevelDTO 是等级响应（契约 `MemberLevel` = input + id + member_count）。
//
// `thresholds` 在**列表**里恒为 nil（库里没有这一列，见 member_level_admin.go
// 文件头）；新建回显时带上传入值，让客户端拿到它刚提交的形状。
type memberLevelDTO struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	DiscountBP  int32          `json:"discount_bp"`
	Thresholds  map[string]any `json:"thresholds,omitempty"`
	MemberCount int64          `json:"member_count"`
}

// ── Handlers ────────────────────────────────────────────────────────────

// handleAdminListMemberLevels 处理 GET /admin/member_levels。
func (h *MemberLevelAdminHandler) handleAdminListMemberLevels(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		h.writeError(w, r, err)
		return
	}
	rows, err := h.svc.List(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	items := make([]memberLevelDTO, 0, len(rows))
	for i := range rows {
		items = append(items, newMemberLevelDTO(&rows[i]))
	}
	// 直接传切片：WriteJSON 包成 `{"code":0,"message":"ok","data":[...]}`，
	// 与契约 `properties.data.type: array` 逐字对应。再套一层
	// `struct{ Data []T }` 会产生双层嵌套。
	httpx.WriteJSON(w, http.StatusOK, items)
}

// handleAdminCreateMemberLevel 处理 POST /admin/member_levels。
//
// 顺序：鉴权 → 解析 → 校验 → 新建（等级 + 折扣）→ 201 + Location。
func (h *MemberLevelAdminHandler) handleAdminCreateMemberLevel(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		h.writeError(w, r, err)
		return
	}
	var body memberLevelInputDTO
	if derr := httpx.DecodeJSON(w, r, &body, memberLevelMaxBodyBytes); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	in, verr := body.toInput()
	if verr != nil {
		h.writeError(w, r, verr)
		return
	}
	created, err := h.svc.Create(r.Context(), in)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	dto := newMemberLevelDTO(created)
	// 回显提交的 thresholds：库里不存它（见文件头），但客户端需要拿到
	// 与提交一致的形状做乐观更新。列表里该字段为 nil，差异是显式的。
	dto.Thresholds = in.Thresholds
	httpx.Created(w, memberLevelLocationPrefix+"/"+idString(created.ID), dto)
}

// ── 请求体与响应映射 ────────────────────────────────────────────────────

// toInput 把请求体转成领域输入，只做形状转换与「未传」的默认值。
//
// 业务校验（长度、范围、键数）全部交给 `MemberLevelCreateInput.Validate`：
// 两处各写一遍必然漂移，而域层的错误信息带 FieldError，能定位到具体字段。
func (body memberLevelInputDTO) toInput() (MemberLevelCreateInput, error) {
	// discount_bp 在 JSON 里是 int，可能超出 int32。先粗判范围再转换：
	// 直接用 int32(body.DiscountBP) 会静默截断，把 4294967296 变成 0。
	if body.DiscountBP < 0 || body.DiscountBP > memberLevelDiscountBPMax {
		return MemberLevelCreateInput{}, errs.Newf(errs.CodePLTValidationFailed,
			"discount_bp 必须在 %d..%d 之间（万分比，9000 = 九折）：%d",
			memberLevelDiscountBPMin, memberLevelDiscountBPMax, body.DiscountBP).
			WithFields(errs.FieldError{Field: "discount_bp", Message: "超出允许范围"})
	}
	return MemberLevelCreateInput{
		Name:       strings.TrimSpace(body.Name),
		DiscountBP: int32(body.DiscountBP), // 上面已钳进 0..10000
		Thresholds: body.Thresholds,
		// 契约的 `MemberLevelInput` 没有 status 字段，新建一律启用：
		// 新建一个停用等级是「建完就看不见、也没法用」的矛盾状态。
		Status: MemberLevelEnabled,
	}, nil
}

// newMemberLevelDTO 把领域视图映射为响应 DTO。
//
// `thresholds` 恒为 nil：库里没有该列（见 member_level_admin.go 文件头）。
// 字段保留是为了让前端按同一形状渲染，而不是在「字段不存在」与「值不可用」
// 之间再做一次分支。
func newMemberLevelDTO(v *MemberLevelWithCount) memberLevelDTO {
	return memberLevelDTO{
		ID:          idString(v.ID),
		Name:        v.Name,
		DiscountBP:  v.DiscountBP,
		Thresholds:  nil,
		MemberCount: v.MemberCount,
	}
}

// ── 身份与错误映射 ──────────────────────────────────────────────────────

// requireAdmin 校验管理端令牌。
//
// 与 `VerificationAdminHandler.adminID` 的区别：本组端点**不写审计主体**，
// 因此不需要解析 claims.Subject；但仍必须拒绝「有令牌但不是管理员」与
// 「没有令牌」，否则匿名请求会以 handler 默认行为执行。
func (h *MemberLevelAdminHandler) requireAdmin(ctx context.Context) error {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return errs.New(errs.CodeIDNUnauthenticated, detailMissingAuth)
	}
	return authz.RequireType(c, authz.TypAdmin)
}

// writeError 把服务层错误映射为 problem+json。
//
// 两个领域哨兵都已在服务层收敛成 `*errs.Error`（409 / 422），这里只需
// 处理「既不是 errs.Error 也不是已知哨兵」的兜底，委托 `errs.From`。
// 不复制一份映射表：口径必须与全域一致，复制迟早漂移。
func (h *MemberLevelAdminHandler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	if errors.Is(err, ErrMemberLevelNameConflict) {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNConflict,
			"等级名称已存在，请换一个名称").WithCause(err))
		return
	}
	errs.WriteProblem(w, r, errs.From(err))
}
