// admin_staff_http.go —— 管理端「员工账号」端点的 HTTP 适配层。
//
// 职责边界与 http.go 一致：**解析请求 → 调服务 → 写响应**。
// 这里不判「是不是最后一个超管」、不校验口令策略、不碰仓储——那些都在
// admin_staff.go 的 AdminStaffService 里，且只在事务内判定。
//
// # 与 Handler 的关系
//
// 与 api/openapi.yaml 的六个 operation 一一对应（adminListStaff 等）。
// 单独一个 Handler 类型而不是往 identity.Handler 里加方法：Handler 的依赖集合
// 由 HandlerDeps 固定，且那套依赖全部必填——新增一个「员工管理」依赖会让
// 未接线的部署整个 identity 域起不来。这与 apikey.go / verification_http.go
// 的先例一致（可独立开关的能力，用自己的构造器）。
//
// # 契约的六处不一致，按「契约优先」处理
//
//  1. status：契约是 active|disabled，库是 0/1 —— 映射在本文件（DTO ↔ 域枚举）。
//  2. 角色：契约是 role_ids[]，库是 role_id 主角色 + 关联表双轨 —— 域服务保证
//     两处一致（主角色取首个），本文件只做 []string ↔ []uint64 转换。
//  3. 口令下限：契约 12 位，会员侧共用校验是 8 位 —— 加严在域服务
//     （minAdminStaffPasswordRunes），**没有**改共用下限。
//  4. 字段名：契约 display_name ↔ 库 nickname，映射在本文件的 DTO。
//  5. 端点形状：契约 PUT /status {status} +204、POST /password_resets
//     {new_password} +204，按契约实现（旧库是 PATCH {enabled} / {password,
//     password_confirmation} +200）。
//  6. 契约缺 `GET /admin/staff/{id}` 与 `GET /admin/staff/roles`，而
//     frontend-admin-v4 正在调用。**本批不改 openapi.yaml**（不在允许的文件
//     范围内），因此这两个端点不挂载；详见交付说明。
package identity

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

const (
	// adminStaffBodyLimit 是员工写请求体的上限。
	//
	// 最大字段组合是「username 50 + password 128 + display_name 50 + email 100
	// + 若干 role_ids」，8KB 留足多字节余量；更大只可能是攻击流量。
	adminStaffBodyLimit = 8 << 10

	// adminStaffDefaultPageSize 对齐 API-DESIGN §1.2 的 admin 口径（20）。
	adminStaffDefaultPageSize = 20

	// adminStaffLocationPfx 是新建员工的 Location 前缀（契约 201 要求）。
	adminStaffLocationPfx = "/api/v1/admin/staff/"
)

// 路由路径（相对 /api/v1，与 openapi 路径逐字一致）。
const (
	adminStaffPath       = "/admin/staff"
	adminStaffByIDPath   = "/admin/staff/{id}"
	adminStaffStatusPath = "/admin/staff/{id}/status"
	adminStaffResetPath  = "/admin/staff/{id}/password_resets"
)

// AdminStaffHandlerDeps 是员工端点 HTTP 层的依赖集合。
type AdminStaffHandlerDeps struct {
	// Staff 是员工管理用例层。
	Staff *AdminStaffService
	// ClaimsFrom 读取中间件写入 context 的已校验 claims（装配层注入）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// AdminStaffHandler 是员工端点的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewAdminStaffHandler 构造。
type AdminStaffHandler struct {
	staff      *AdminStaffService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewAdminStaffHandler 构造处理器；任一依赖为 nil 即拒绝（fail-closed）。
func NewAdminStaffHandler(deps AdminStaffHandlerDeps) (*AdminStaffHandler, error) {
	switch {
	case deps.Staff == nil:
		return nil, errors.New("identity: AdminStaffHandlerDeps.Staff 不能为 nil（否则员工端点无实现）")
	case deps.ClaimsFrom == nil:
		return nil, errors.New("identity: AdminStaffHandlerDeps.ClaimsFrom 不能为 nil（否则无法取操作者）")
	}
	return &AdminStaffHandler{staff: deps.Staff, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdmin 注册员工端点。
//
// 装配层必须在**已套 requireAuth(manager, authz.TypAdmin)** 的分组上调用。
// 挂到公开组会让员工名单（含登录账号与邮箱）对匿名请求可读。
//
// # 接线由协调者完成（本批次不改 cmd/api/routes.go）
//
// `cmd/api` 的路由自检（`verifyRouteTable`）要求「handler 注册的路径」与
// `apiRoutes` 表逐条相等，而表在 `cmd/api/routes.go`（本批次禁止改）。
// 因此这里**不**把六个端点塞进 `Handler.MountAdmin`：那边一挂上，
// 路由自检就会因「已注册但不在表中」panic。
//
// 接线时需要同一提交里做三件事：
//  1. `buildHandlers` 构造本 handler（依赖 `identity.NewAdminStaffService` +
//     `adapter.NewIdentityAdminStaffRepo`）并存到 `apiHandlers`；
//  2. 管理端分组里调用 `staffHandler.MountAdmin(r)`，`probeCovered` 里同样调用；
//  3. `apiRoutes` 加 6 条（domain=identity, wired=true），并把 openapi.yaml 六个
//     operation 的 `x-implemented` 置 true。
func (h *AdminStaffHandler) MountAdmin(r chi.Router) {
	r.Get(adminStaffPath, h.handleListStaff)
	r.Post(adminStaffPath, h.handleCreateStaff)
	r.Patch(adminStaffByIDPath, h.handleUpdateStaff)
	r.Delete(adminStaffByIDPath, h.handleDeleteStaff)
	r.Put(adminStaffStatusPath, h.handleUpdateStaffStatus)
	r.Post(adminStaffResetPath, h.handleResetStaffPassword)
}

// ── DTO ─────────────────────────────────────────────────────────────────

// staffRoleDTO 对齐 openapi `StaffMember.roles[]`（required: [id, name]）。
type staffRoleDTO struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// staffMemberDTO 对齐 openapi `StaffMember`（required: id/username/status/roles）。
//
// 可选字段显式输出 null（不带 omitempty）：契约里 email 声明为 string、
// last_login_at 声明为 `['string','null']`，前端按「字段存在」判定。
// 缺省只会让前端把「未设置」显示成 undefined。
type staffMemberDTO struct {
	ID          string         `json:"id"`
	Username    string         `json:"username"`
	DisplayName string         `json:"display_name"`
	Email       *string        `json:"email"`
	Status      string         `json:"status"`
	Roles       []staffRoleDTO `json:"roles"`
	MFAEnabled  bool           `json:"mfa_enabled"`
	LastLoginAt *string        `json:"last_login_at"`
	CreatedAt   string         `json:"created_at"`
}

// newStaffMemberDTO 把域视图映射成契约形状。
//
// 角色只回 id 与显示名（Label 为空时退回 Name）：权限码数组**不下发**——
// 前端员工页不需要它，而它会泄露整个权限目录（含当前操作者无权知晓的部分）。
func newStaffMemberDTO(s *AdminStaff) staffMemberDTO {
	roles := make([]staffRoleDTO, 0, len(s.Roles))
	for i := range s.Roles {
		roles = append(roles, staffRoleDTO{
			ID:   idString(s.Roles[i].ID),
			Name: s.Roles[i].DisplayName(),
		})
	}
	return staffMemberDTO{
		ID:          idString(s.ID),
		Username:    s.Username,
		DisplayName: s.DisplayName,
		Email:       optText(s.Email),
		Status:      adminStatusLabel(s.Status),
		Roles:       roles,
		MFAEnabled:  s.MFAEnabled,
		LastLoginAt: optTimeValue(s.LastLoginAt),
		CreatedAt:   timeValue(s.CreatedAt),
	}
}

// adminStatusLabel 把库内 0/1 映射成契约枚举。
//
// 未知值返回 "unknown" 而不是 "active"：把脏数据当启用会让运营以为
// 「这个账号还能登录」。
func adminStatusLabel(s AdminStatus) string {
	switch s {
	case AdminEnabled:
		return statusParamActive
	case AdminDisabled:
		return statusParamDisabled
	default:
		return labelUnknown
	}
}

// parseAdminStatus 把契约枚举翻译成库内状态。
//
// 白名单而不是 `if v == "active"`：未知取值静默当成 disabled 会**直接禁用**
// 一个本该启用的账号——这是本文件里最危险的一次「宽容解析」。
func parseAdminStatus(raw string, field string) (AdminStatus, error) {
	switch strings.TrimSpace(raw) {
	case statusParamActive:
		return AdminEnabled, nil
	case statusParamDisabled:
		return AdminDisabled, nil
	default:
		return 0, invalidField(field, "只能是 active 或 disabled")
	}
}

// ── 请求体 ──────────────────────────────────────────────────────────────

// createStaffRequest 对齐 openapi `adminCreateStaff`（required: username/password/role_ids）。
type createStaffRequest struct {
	Username    string   `json:"username"`
	Password    string   `json:"password"`
	DisplayName *string  `json:"display_name,omitempty"`
	Email       *string  `json:"email,omitempty"`
	RoleIDs     []string `json:"role_ids"`
}

// updateStaffRequest 对齐 openapi `adminUpdateStaff`（全部可选）。
//
// 三个字段都用指针：契约的 PATCH 语义要求「不传 = 不改」。
type updateStaffRequest struct {
	DisplayName *string  `json:"display_name,omitempty"`
	Email       *string  `json:"email,omitempty"`
	RoleIDs     []string `json:"role_ids,omitempty"`
}

// updateStaffStatusRequest 对齐 openapi `adminUpdateStaffStatus`（required: status）。
type updateStaffStatusRequest struct {
	Status string `json:"status"`
}

// resetStaffPasswordRequest 对齐 openapi `adminResetStaffPassword`（required: new_password）。
type resetStaffPasswordRequest struct {
	NewPassword string `json:"new_password"`
}

// ── handlers ────────────────────────────────────────────────────────────

// handleListStaff 处理 GET /admin/staff。
func (h *AdminStaffHandler) handleListStaff(w http.ResponseWriter, r *http.Request) {
	if _, err := h.operator(r.Context()); err != nil {
		writeStaffError(w, r, err)
		return
	}
	preq, err := httpx.ParsePage(r, adminStaffDefaultPageSize, nil)
	if err != nil {
		writeStaffError(w, r, err)
		return
	}
	preq = clampPage(preq)

	q, err := parseStaffListQuery(r, preq)
	if err != nil {
		writeStaffError(w, r, err)
		return
	}
	rows, total, err := h.staff.List(r.Context(), q)
	if err != nil {
		writeStaffError(w, r, err)
		return
	}

	items := make([]staffMemberDTO, 0, len(rows))
	for i := range rows {
		items = append(items, newStaffMemberDTO(&rows[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, safeTotal(total), items, r))
}

// handleCreateStaff 处理 POST /admin/staff。
func (h *AdminStaffHandler) handleCreateStaff(w http.ResponseWriter, r *http.Request) {
	operator, err := h.operator(r.Context())
	if err != nil {
		writeStaffError(w, r, err)
		return
	}
	var body createStaffRequest
	if err := httpx.DecodeJSON(w, r, &body, adminStaffBodyLimit); err != nil {
		writeStaffError(w, r, err)
		return
	}
	roleIDs, err := parseRoleIDs(body.RoleIDs)
	if err != nil {
		writeStaffError(w, r, err)
		return
	}

	created, err := h.staff.Create(r.Context(), operator, AdminStaffCreate{
		Username:    body.Username,
		Password:    body.Password,
		DisplayName: body.DisplayName,
		Email:       body.Email,
		RoleIDs:     roleIDs,
	})
	if err != nil {
		writeStaffError(w, r, err)
		return
	}
	httpx.Created(w, adminStaffLocationPfx+idString(created.ID), newStaffMemberDTO(created))
}

// handleUpdateStaff 处理 PATCH /admin/staff/{id}。
func (h *AdminStaffHandler) handleUpdateStaff(w http.ResponseWriter, r *http.Request) {
	operator, err := h.operator(r.Context())
	if err != nil {
		writeStaffError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		writeStaffError(w, r, err)
		return
	}
	var body updateStaffRequest
	if err := httpx.DecodeJSON(w, r, &body, adminStaffBodyLimit); err != nil {
		writeStaffError(w, r, err)
		return
	}

	patch := AdminStaffPatch{
		DisplayNameSet: body.DisplayName != nil,
		EmailSet:       body.Email != nil,
	}
	if body.DisplayName != nil {
		patch.DisplayName = *body.DisplayName
	}
	patch.Email = body.Email
	if body.RoleIDs != nil {
		if patch.RoleIDs, err = parseRoleIDs(body.RoleIDs); err != nil {
			writeStaffError(w, r, err)
			return
		}
	}

	updated, err := h.staff.Update(r.Context(), operator, id, patch)
	if err != nil {
		writeStaffError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newStaffMemberDTO(updated))
}

// handleDeleteStaff 处理 DELETE /admin/staff/{id}。
func (h *AdminStaffHandler) handleDeleteStaff(w http.ResponseWriter, r *http.Request) {
	operator, err := h.operator(r.Context())
	if err != nil {
		writeStaffError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		writeStaffError(w, r, err)
		return
	}
	if err := h.staff.Delete(r.Context(), operator, id); err != nil {
		writeStaffError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// handleUpdateStaffStatus 处理 PUT /admin/staff/{id}/status。
func (h *AdminStaffHandler) handleUpdateStaffStatus(w http.ResponseWriter, r *http.Request) {
	operator, err := h.operator(r.Context())
	if err != nil {
		writeStaffError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		writeStaffError(w, r, err)
		return
	}
	var body updateStaffStatusRequest
	if err := httpx.DecodeJSON(w, r, &body, adminStaffBodyLimit); err != nil {
		writeStaffError(w, r, err)
		return
	}
	status, err := parseAdminStatus(body.Status, "status")
	if err != nil {
		writeStaffError(w, r, err)
		return
	}
	if err := h.staff.SetStatus(r.Context(), operator, id, status); err != nil {
		writeStaffError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// handleResetStaffPassword 处理 POST /admin/staff/{id}/password_resets。
func (h *AdminStaffHandler) handleResetStaffPassword(w http.ResponseWriter, r *http.Request) {
	operator, err := h.operator(r.Context())
	if err != nil {
		writeStaffError(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		writeStaffError(w, r, err)
		return
	}
	var body resetStaffPasswordRequest
	if err := httpx.DecodeJSON(w, r, &body, adminStaffBodyLimit); err != nil {
		writeStaffError(w, r, err)
		return
	}
	if err := h.staff.ResetPassword(r.Context(), operator, id, body.NewPassword); err != nil {
		writeStaffError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// ── 辅助 ────────────────────────────────────────────────────────────────

// operator 读取当前操作者的管理员 ID。
//
// **只从 claims 取**：绝不接受查询参数或请求体里的 admin_id（否则任何管理员
// 都能冒充他人执行「删除员工」「重置口令」）。令牌类型不是 admin 时 403。
func (h *AdminStaffHandler) operator(ctx context.Context) (uint64, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return 0, errs.New(errs.CodeIDNUnauthenticated, detailMissingAuth)
	}
	if terr := authz.RequireType(c, authz.TypAdmin); terr != nil {
		return 0, terr
	}
	return subjectID(c)
}

// parseStaffListQuery 解析员工列表的过滤条件。
//
// 枚举与 ID 全部走白名单：未知取值静默当成「不过滤」会让「筛选没生效」
// 看起来像「查到了全部员工」——最容易被当成「就是这么设计的」的一类错误。
func parseStaffListQuery(r *http.Request, preq httpx.PageRequest) (AdminStaffListQuery, error) {
	q := AdminStaffListQuery{
		Limit:  clampToInt32(preq.Limit()),
		Offset: clampToInt32(preq.Offset()),
	}
	values := r.URL.Query()

	if raw := strings.TrimSpace(values.Get("status")); raw != "" {
		status, err := parseAdminStatus(raw, "status")
		if err != nil {
			return AdminStaffListQuery{}, err
		}
		q.Status = &status
	}
	if raw := strings.TrimSpace(values.Get("role_id")); raw != "" {
		roleID, err := positiveUint64(raw, "role_id")
		if err != nil {
			return AdminStaffListQuery{}, err
		}
		q.RoleID = &roleID
	}
	if raw := strings.TrimSpace(values.Get("q")); raw != "" {
		if len([]rune(raw)) > maxSearchKeywordRunes {
			return AdminStaffListQuery{}, invalidField("q",
				"长度超出上限（最多 100 个字符）")
		}
		q.Keyword = raw
	}
	return q, nil
}

// parseRoleIDs 把契约的字符串 ID 数组转成 uint64。
//
// 拒绝 `0` 与无法解析的值（**不跳过**）：静默丢一个角色会让「保存成功但
// 权限少了一项」，是权限系统里最难查的故障形态。
func parseRoleIDs(raw []string) ([]uint64, error) {
	if len(raw) == 0 {
		return nil, invalidField("role_ids", "至少需要一个角色")
	}
	out := make([]uint64, 0, len(raw))
	for _, s := range raw {
		v, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
		if err != nil || v == 0 {
			return nil, invalidField("role_ids", "角色 ID 必须是正整数字符串")
		}
		out = append(out, v)
	}
	return out, nil
}

// writeStaffError 映射员工端点的错误。
//
// 在 identity 域通用的 writeError 之外补一条：「管理员/角色不存在」以外的
// 域哨兵 ErrRoleNotFound 也要映射成 404（新增角色时引用不存在的角色）。
// 业务错误（*errs.Error）原样交给 errs.WriteProblem，绝不手写错误 JSON。
func writeStaffError(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	switch {
	case errors.Is(err, ErrAdminNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "管理员不存在").WithCause(err))
	case errors.Is(err, ErrRoleNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed, "角色不存在").WithCause(err))
	default:
		errs.WriteProblem(w, r, errs.From(err))
	}
}
