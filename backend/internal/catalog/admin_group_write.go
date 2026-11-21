package catalog

// 商品分组写端点的 HTTP 层（新建 / 修改 / 删除）。
//
// # 路由（相对 `/api/v1`）
//
//	POST   /admin/product_groups       新建商品分组
//	PATCH  /admin/product_groups/{id}  修改商品分组
//	DELETE /admin/product_groups/{id}  删除商品分组
//
// # 鉴权
//
// 三条都是管理端端点，装配层已套 `requireAuth(admin)`；handler 内的
// `requireAdmin` 是**第二道**校验（与 `admin_extra.go` / `admin_write.go`
// 同口径），用于拒绝错误类型的令牌（client 令牌即便被中间件放行也 403）。
//
// # `level` 从哪来
//
// 见 `group_write.go` 文件头的契约缺口说明：spec 的请求体与路径都没有 level，
// 而三张分组表的主键各自自增、同号可跨层共存。因此本端点接受**可选**的
// `?level=1|2|3`：不带时按「三表解析，唯一命中才放行」处理，多处命中返回 422
// 并明确要求传 level。
//
// # PATCH 是部分更新（与旧实现一致）
//
// spec 把 POST 与 PATCH 指向同一个 `ProductGroupInput`（`required: [name]`），
// 但旧实现 `UpdateProductGroupRequest` 对 name 用的是 `sometimes`——即**允许**
// 只提交 sort/enabled。本实现按部分更新处理：
//
//   - 契约合规的客户端（每次都带 name）行为完全一致；
//   - 只改排序/可见性的调用不会因为缺 name 变成 422；
//   - 反向（把「必须带 name」收紧）会让「只拖排序」这类操作无法实现。

import (
	"bytes"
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

// adminGroupLocationPrefix 是新建分组的 201 Location 前缀。
const adminGroupLocationPrefix = "/api/v1/admin/product_groups/"

// AdminGroupWriteDeps 是分组写 handler 的依赖集合，任一为 nil 即拒绝构造。
type AdminGroupWriteDeps struct {
	Groups     *GroupWriteService
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// AdminGroupWriteHandler 是三条分组写端点的 HTTP 处理器。
//
// 零值不可用，必须以 `NewAdminGroupWriteHandler` 构造。
type AdminGroupWriteHandler struct {
	groups     *GroupWriteService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewAdminGroupWriteHandler 构造处理器；任一依赖为 nil 即拒绝（fail-closed）。
func NewAdminGroupWriteHandler(deps AdminGroupWriteDeps) (*AdminGroupWriteHandler, error) {
	switch {
	case deps.Groups == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: AdminGroupWriteDeps.Groups 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: AdminGroupWriteDeps.ClaimsFrom 不能为 nil（handler 装配缺失）")
	}
	return &AdminGroupWriteHandler{groups: deps.Groups, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdminGroupWrite 注册三条管理端分组写路由（装配层负责套 `requireAuth(admin)`）。
func (h *AdminGroupWriteHandler) MountAdminGroupWrite(r chi.Router) {
	r.Post("/admin/product_groups", h.handleAdminCreateProductGroup)
	r.Patch("/admin/product_groups/{id}", h.handleAdminUpdateProductGroup)
	r.Delete("/admin/product_groups/{id}", h.handleAdminDeleteProductGroup)
}

// handleAdminCreateProductGroup 新建分组（POST /admin/product_groups）。
func (h *AdminGroupWriteHandler) handleAdminCreateProductGroup(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	level, err := parseOptionalGroupLevel(r.URL.Query().Get("level"))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	var req productGroupInputRequest
	if derr := httpx.DecodeJSON(w, r, &req, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	in, err := req.toCreateInput(level)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	g, err := h.groups.Create(r.Context(), in)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.Created(w, adminGroupLocationPrefix+formatID(g.ID), newAdminGroupNode(g, int(g.Level)))
}

// handleAdminUpdateProductGroup 修改分组（PATCH /admin/product_groups/{id}）。
func (h *AdminGroupWriteHandler) handleAdminUpdateProductGroup(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	level, err := parseOptionalGroupLevel(r.URL.Query().Get("level"))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	var req productGroupInputRequest
	if derr := httpx.DecodeJSON(w, r, &req, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	in, err := req.toUpdateInput()
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	g, err := h.groups.Update(r.Context(), id, in, level)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAdminGroupNode(g, int(g.Level)))
}

// handleAdminDeleteProductGroup 删除分组（DELETE /admin/product_groups/{id}）。
func (h *AdminGroupWriteHandler) handleAdminDeleteProductGroup(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	level, err := parseOptionalGroupLevel(r.URL.Query().Get("level"))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	if err := h.groups.Delete(r.Context(), id, level); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// requireAdmin 校验管理端令牌（与 admin_extra.go 的第二道校验同口径）。
func (h *AdminGroupWriteHandler) requireAdmin(ctx context.Context) error {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	return authz.RequireType(c, authz.TypAdmin)
}

// productGroupInputRequest 是 `ProductGroupInput` 的请求体。
//
// 字段名按 spec：name / parent_id / sort / enabled。全部用指针以区分
// 「未提交」（nil）与「显式零值」（`sort: 0` 是合法值，`enabled: false` 同理）。
//
// `parent_id` 收 `*string` 而不是 `*uint64`：契约声明它是字符串 ID，
// 传 JSON number 会在 DecodeJSON 处被判成类型不匹配（422），
// 这与「ID 对外一律字符串」的全局约定一致。
//
// # 为什么还要一个 parentIDSet
//
// 契约里 `parent_id` 是 `type: ['string', 'null']`，而 `*string` 把
// **字段缺失**与**显式 null** 解码成同一个 nil。两者语义完全不同：
//
//   - 缺失 = 「不改动这个字段」（PATCH 的部分更新语义）；
//   - 显式 null = 「把它置空」。
//
// 若不区分，PATCH `{"parent_id": null}` 会回 200 而什么都没改——运营以为
// 已把分组移到根，实际分组还挂在原父下。本端点**不支持**跨层移动
// （要把二级/三级分组移到根就得换表），因此显式 null 必须 422 明确拒绝，
// 而不是回 200 假装成功。新建（POST）时 null 与缺失语义相同（都是「没有父」），
// 仍然合法。
//
// 用自定义 UnmarshalJSON 而不是 `**string`：后者虽然能区分，但会让
// `parseOptionalIDText` 的调用点全都多一层解引用，且 `**string` 在
// 本包其它请求体里没有先例，读代码的人要重新推一遍语义。
type productGroupInputRequest struct {
	Name     *string `json:"name"`
	ParentID *string `json:"parent_id"`
	Sort     *int32  `json:"sort"`
	Enabled  *bool   `json:"enabled"`

	// parentIDSet 记录请求体里是否出现了 parent_id 键（值是 null 也算出现）。
	parentIDSet bool
}

// UnmarshalJSON 在标准解码之外记下 `parent_id` 是否显式出现。
//
// 用别名类型避免递归调用自己；原始 map 只解一遍键集，字段值仍交给标准解码
// （类型不匹配的报错文案因此与其它字段一致）。
//
// **必须重新开 DisallowUnknownFields**：一旦类型实现了 UnmarshalJSON，
// encoding/json 就不再做未知字段检查——那样「拼错字段名」会从 422 退化成
// 「保存成功但设置没生效」，正是全仓统一拒绝未知字段要避免的事。
// 错误原样返回，`httpx.sanitizeJSONError` 仍能识别 "unknown field" 文案。
func (req *productGroupInputRequest) UnmarshalJSON(data []byte) error {
	type plain productGroupInputRequest
	var decoded plain
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&decoded); err != nil {
		return err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	*req = productGroupInputRequest(decoded)
	_, req.parentIDSet = keys["parent_id"]
	return nil
}

// toCreateInput 把请求体转成新建输入。
func (req productGroupInputRequest) toCreateInput(level uint8) (GroupCreateInput, error) {
	if req.Name == nil {
		return GroupCreateInput{}, errs.New(errs.CodePLTValidationFailed, "name 不能为空").
			WithFields(errs.FieldError{Field: "name", Message: "不能为空"})
	}
	parentID, err := parseOptionalIDText(req.ParentID, "parent_id")
	if err != nil {
		return GroupCreateInput{}, err
	}
	in := GroupCreateInput{Name: *req.Name, ParentID: parentID, Level: level, Enabled: req.Enabled}
	if req.Sort != nil {
		in.SortOrder = *req.Sort
	}
	return in, nil
}

// toUpdateInput 把请求体转成修改输入（未提交的字段保持 nil = 不改动）。
func (req productGroupInputRequest) toUpdateInput() (GroupUpdateInput, error) {
	// 显式 null 必须拒绝：本端点不支持「移到根」（那是跨层移动，要换表）。
	// 静默忽略会让调用方以为改成功了。
	if req.parentIDSet && req.ParentID == nil {
		return GroupUpdateInput{}, errs.New(errs.CodePLTValidationFailed,
			"parent_id 不能置空：把分组移到根是跨层移动（需要换表），不在本端点范围内").
			WithFields(errs.FieldError{Field: "parent_id", Message: "不支持置空（跨层移动）"})
	}
	parentID, err := parseOptionalIDText(req.ParentID, "parent_id")
	if err != nil {
		return GroupUpdateInput{}, err
	}
	return GroupUpdateInput{
		Name:      req.Name,
		ParentID:  parentID,
		SortOrder: req.Sort,
		Enabled:   req.Enabled,
	}, nil
}

// parseOptionalGroupLevel 解析可选的 level 查询参数（空串 → 0，表示未指定）。
//
// 与 `admin_extra.go` 的 `parseGroupLevel` 分开：那个把空串当 1（列表端点的
// 默认根层级），而写端点的「未指定」必须能与「显式 1」区分——把未指定当 1
// 会强制所有新建分组落到一级，正是本文件要避免的猜。
func parseOptionalGroupLevel(raw string) (uint8, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.ParseUint(raw, 10, 8)
	if err != nil || n < 1 || n > 3 {
		// 文案带上**原始输入**（解析失败时没有数值可展示），否则运营看到
		// 「level 非法：0」会以为是自己传了 0。
		return 0, errs.Newf(errs.CodePLTValidationFailed, "level 非法：%q（只允许 1/2/3）", raw).
			WithFields(errs.FieldError{Field: "level", Message: "只允许 1/2/3"})
	}
	return uint8(n), nil
}
