// role_http.go —— 管理端角色 CRUD 的传输层。
//
// # 与契约的对应
//
//	GET    /admin/roles              adminListRoles
//	POST   /admin/roles              adminCreateRole
//	PATCH  /admin/roles/{id}         adminUpdateRole
//	DELETE /admin/roles/{id}         adminDeleteRole
//	POST   /admin/roles/{id}/copies  adminCopyRole
//
// # 契约外的补充端点：GET /admin/roles/{id}
//
// 契约里**没有**这个端点，但 `frontend-admin-v4/src/api/admin/roles.ts` 的
// `detail` 在用它（编辑页打开时先拉一次详情）。若不提供，前端会拿到 404。
//
// 本批的取舍：**不注册**这条路由（路由表由装配层维护，本批不得改
// `cmd/api/routes.go`），改为在前端继续使用列表数据（角色总量极小，列表页
// 已经把所有字段都返回了）。是否补契约由契约批次决定——已登记在 coordinatorTodo。
// 服务层的 `RoleService.Get` 仍然实现，为的是让「补契约」只需加一条路由。
//
// # 状态码与错误码
//
// 契约在 POST / DELETE 上声明了 409（标识冲突 / 仍在使用），本域统一用
// `IDN_CONFLICT`（409）表达三类「当前状态不允许该操作」：
//
//	ErrRoleNameTaken  → 409  角色标识已被占用
//	ErrRoleInUse      → 409  仍有员工使用，不能删除
//	ErrRoleLocked     → 409  内置角色不可编辑 / 删除
//
// 越权（`ErrRolePermissionDenied`）用 403 `IDN_FORBIDDEN`：那是「你没资格」，
// 与「对象状态不允许」是两件事，混成同一个码会让前端给出错误的处置提示。
//
// 错误响应一律经 `errs.WriteProblem` 出口，不手写 problem JSON。
//
// # 为什么本层不做授权判定
//
// 「`*` 能不能授予」「非超管只能授予自己的权限子集」全部由 RoleService 判定。
// 本层只做一件事：把 claims 里的 scopes 原样交给服务层。若在这里再写一遍，
// 两处判定漂移时**以谁为准**会变成无法回答的问题，而漏掉一处就是提权漏洞。
package identity

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

const (
	// maxRoleBodyLimit 是角色写请求体的上限。
	//
	// 128 个权限码 × 最长 64 字节 ≈ 8KB，加上 name/description 与 JSON 结构，
	// 16KB 足够；再大只可能是攻击流量（权限码数量本就受 maxRolePermissions 约束）。
	maxRoleBodyLimit = 16 << 10

	// adminRoleLocationPrefix 是创建成功时 Location 头的前缀。
	adminRoleLocationPrefix = "/api/v1/admin/roles/"
)

// ── 路由 ────────────────────────────────────────────────────────────────

// mountRoleRoutes 注册管理端角色路由。
//
// 独立函数而不是直接塞进 MountAdmin：与 apikey.go 的 mountAPIKeyRoutes 同形，
// 让「角色写路径」的挂载点集中在一处，便于装配层核对。
//
// **不注册 GET /admin/roles/{id}**：契约里没有它，见文件头的说明。
func (h *Handler) mountRoleRoutes(r chi.Router) {
	if h.roles == nil {
		return
	}
	r.Get("/admin/roles", h.handleAdminListRoles)
	r.Post("/admin/roles", h.handleAdminCreateRole)
	r.Patch("/admin/roles/{id}", h.handleAdminUpdateRole)
	r.Delete("/admin/roles/{id}", h.handleAdminDeleteRole)
	r.Post("/admin/roles/{id}/copies", h.handleAdminCopyRole)
}

// ── DTO ─────────────────────────────────────────────────────────────────

// adminRoleInputDTO 是角色写请求体（契约 RoleInput）。
//
// PermissionCodes 用指针区分「字段缺失」与「空数组」：
// 契约把 permission_codes 标为 required，缺失应当 422 而不是静默当成空权限。
type adminRoleInputDTO struct {
	Name            string    `json:"name"`
	Description     string    `json:"description"`
	PermissionCodes *[]string `json:"permission_codes"`
}

// adminRoleDTO 是角色响应体（契约 Role）。
//
// ID 是十进制字符串（API 契约规则：前端不得转 Number）。
// description 空值输出 null（与全仓「空字符串统一 null」一致）。
type adminRoleDTO struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Description     *string  `json:"description"`
	PermissionCodes []string `json:"permission_codes"`
	IsSystem        bool     `json:"is_system"`
	StaffCount      int64    `json:"staff_count"`
	CreatedAt       string   `json:"created_at"`
}

// newAdminRoleDTO 把域模型搬成响应体。
//
// permission_codes **原序返回**（JSON 列原样存取，不排序、不去重）：
// 顺序变化会让前端 diff 出无意义的差异，也会让「保存后权限列表变了」难以解释。
func newAdminRoleDTO(r *Role) adminRoleDTO {
	perms := r.Permissions
	if perms == nil {
		perms = []string{}
	}
	var desc *string
	if strings.TrimSpace(r.Description) != "" {
		d := r.Description
		desc = &d
	}
	return adminRoleDTO{
		ID:              idString(r.ID),
		Name:            r.Name,
		Description:     desc,
		PermissionCodes: perms,
		IsSystem:        r.IsSystem(),
		StaffCount:      r.StaffCount,
		CreatedAt:       timeValue(r.CreatedAt),
	}
}

// ── handler ─────────────────────────────────────────────────────────────

// handleAdminListRoles 处理 GET /admin/roles。
//
// 复用 beginAdminList：鉴权、分页解析、page 上界收敛三件事与其它管理端列表
// 走**同一份**口径。另写一套会在 page 溢出或 claims 缺失时产生不同行为。
func (h *Handler) handleAdminListRoles(w http.ResponseWriter, r *http.Request) {
	preq, ok := h.beginAdminList(w, r)
	if !ok {
		return
	}
	if h.roles == nil {
		h.writeError(w, r, errs.New(errs.CodePLTInternal, "角色服务未接线"))
		return
	}
	rows, total, err := h.roles.List(r.Context(), RoleListQuery{
		Limit:  clampToInt32(preq.PageSize),
		Offset: clampToInt32(preq.Offset()),
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	items := make([]adminRoleDTO, 0, len(rows))
	for i := range rows {
		items = append(items, newAdminRoleDTO(&rows[i]))
	}
	writeAdminListPage(w, r, preq, total, items)
}

// handleAdminCreateRole 处理 POST /admin/roles。
func (h *Handler) handleAdminCreateRole(w http.ResponseWriter, r *http.Request) {
	op, ok := h.beginRoleWrite(w, r)
	if !ok {
		return
	}
	in, ok := h.decodeRoleInput(w, r)
	if !ok {
		return
	}
	role, err := h.roles.Create(r.Context(), in, op)
	if err != nil {
		h.writeRoleError(w, r, err)
		return
	}
	httpx.Created(w, adminRoleLocationPrefix+idString(role.ID), newAdminRoleDTO(role))
}

// handleAdminUpdateRole 处理 PATCH /admin/roles/{id}。
func (h *Handler) handleAdminUpdateRole(w http.ResponseWriter, r *http.Request) {
	op, ok := h.beginRoleWrite(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	in, ok := h.decodeRoleInput(w, r)
	if !ok {
		return
	}
	role, err := h.roles.Update(r.Context(), id, in, op)
	if err != nil {
		h.writeRoleError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAdminRoleDTO(role))
}

// handleAdminDeleteRole 处理 DELETE /admin/roles/{id}。
//
// 不取操作者权限快照：删除不需要它——「内置角色不可删」由角色名判定，
// 「仍有人使用」由绑定关系判定，两者都与操作者是谁无关。
func (h *Handler) handleAdminDeleteRole(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.beginRoleWrite(w, r); !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if err := h.roles.Delete(r.Context(), id); err != nil {
		h.writeRoleError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// adminRoleCopyDTO 是复制请求体（契约：只收 name）。
type adminRoleCopyDTO struct {
	Name string `json:"name"`
}

// handleAdminCopyRole 处理 POST /admin/roles/{id}/copies。
//
// 契约要求请求体带 name（旧库不收 body、自动 `<name>_copy`）：以契约为准。
// 冲突返回 409 而**不**自动加后缀，见 RoleService.Copy 的注释。
func (h *Handler) handleAdminCopyRole(w http.ResponseWriter, r *http.Request) {
	op, ok := h.beginRoleWrite(w, r)
	if !ok {
		return
	}
	id, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body adminRoleCopyDTO
	if derr := httpx.DecodeJSON(w, r, &body, maxRoleBodyLimit); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	if strings.TrimSpace(body.Name) == "" {
		h.writeError(w, r, invalidField("name", "不能为空"))
		return
	}
	role, cerr := h.roles.Copy(r.Context(), id, body.Name, op)
	if cerr != nil {
		h.writeRoleError(w, r, cerr)
		return
	}
	httpx.Created(w, adminRoleLocationPrefix+idString(role.ID), newAdminRoleDTO(role))
}

// ── 公共前置 ────────────────────────────────────────────────────────────

// beginRoleWrite 是角色写操作的公共前置：鉴权 + 角色服务存在性 + 操作者快照。
//
// 返回 false 表示响应已写出，调用方直接 return。
//
// **主体解析失败一律拒绝**（即使某个 handler 用不到 scopes）：一条 `typ=admin`
// 但 `sub` 非数字的令牌不是合法的管理员身份，放它进写路径等于让「令牌主体
// 不合法」变成「可以删角色」。DELETE 不消费 scopes，但同样必须过这一关。
func (h *Handler) beginRoleWrite(w http.ResponseWriter, r *http.Request) (OperatorScopes, bool) {
	if err := h.requireAdmin(r.Context()); err != nil {
		h.writeError(w, r, err)
		return OperatorScopes{}, false
	}
	if h.roles == nil {
		h.writeError(w, r, errs.New(errs.CodePLTInternal, "角色服务未接线"))
		return OperatorScopes{}, false
	}
	c, err := h.claims(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return OperatorScopes{}, false
	}
	id, err := subjectID(c)
	if err != nil {
		h.writeError(w, r, err)
		return OperatorScopes{}, false
	}
	return OperatorScopes{AdminID: id, Scopes: append([]string(nil), c.Scopes...)}, true
}

// decodeRoleInput 解析并做**传输层**校验（JSON 形状、必填字段）。
//
// 长度与权限码格式的校验放在服务层：那是「可以保存成什么样」的业务规则，
// HTTP 层重复一遍会造出两份会漂移的真源。
func (h *Handler) decodeRoleInput(w http.ResponseWriter, r *http.Request) (RoleInput, bool) {
	var body adminRoleInputDTO
	if err := httpx.DecodeJSON(w, r, &body, maxRoleBodyLimit); err != nil {
		h.writeError(w, r, err)
		return RoleInput{}, false
	}
	if strings.TrimSpace(body.Name) == "" {
		h.writeError(w, r, invalidField("name", "不能为空"))
		return RoleInput{}, false
	}
	if body.PermissionCodes == nil {
		h.writeError(w, r, invalidField("permission_codes", "不能为空"))
		return RoleInput{}, false
	}
	return RoleInput{
		Name:        body.Name,
		Description: body.Description,
		Permissions: *body.PermissionCodes,
	}, true
}

// writeRoleError 把角色写路径的错误映射为 problem+json。
//
// 映射表（顺序即优先级）：
//
//	ErrRoleNameTaken        → 409 IDN_CONFLICT（契约的 POST/COPY 409）
//	ErrRoleInUse            → 409 IDN_CONFLICT（契约的 DELETE 409）
//	ErrRoleLocked           → 409 IDN_CONFLICT（内置角色：改不了也删不了）
//	ErrRolePermissionDenied → 403 IDN_FORBIDDEN
//	其余                    → 交给 h.writeError（ErrRoleNotFound → 404）
//
// 冲突类用 **409** 而不是 422：参数本身没问题，是对象当前的状态不允许该操作。
// 复用一个「参数校验失败」的 422 会让前端把「这个角色仍有人在用，请先解绑」
// 误报成「你的角色名格式错了」——两者的处理动作完全不同。
func (h *Handler) writeRoleError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrRoleNameTaken):
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNConflict,
			"角色标识已被占用（角色标识全局唯一）").WithCause(err))
	case errors.Is(err, ErrRoleInUse):
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNConflict,
			"当前角色仍有员工使用，无法删除").WithCause(err))
	case errors.Is(err, ErrRoleLocked):
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNConflict,
			"系统默认角色不可编辑或删除").WithCause(err))
	case errors.Is(err, ErrRolePermissionDenied):
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNForbidden, err.Error()).WithCause(err))
	default:
		// 含 ErrRoleNotFound（→ 404）与各类仓储故障（→ 500）。
		h.writeError(w, r, err)
	}
}
