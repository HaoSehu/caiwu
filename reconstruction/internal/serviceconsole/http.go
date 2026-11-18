// 本文件是 serviceconsole 域的 HTTP 适配层。
//
// 职责边界（《重构任务文档》第二节）：**解析请求 → 调服务 → 写响应**。
// 菜单键的字符集、上限、重复项、空菜单、坏 JSON 的判定全部在域服务层
// （menu.go / model.go），本层不复制、也不提前「顺手修一下」其中任何一条。
//
// 契约依据：docs/API-DESIGN.md §1
//   - 路由挂载在 `/api/v1` 下：`/client/console/menu`、`/admin/serviceconsole/menu-profiles`
//   - 成功：直接返回数据；列表用 `{data, meta, links}`（httpx.NewPage）
//   - 错误：RFC 9457 application/problem+json（统一经 errs.WriteProblem）
//   - **不用 code=0 信封**
//   - ID 对外用字符串（避免 JS 精度丢失），内部仍是 uint64
//   - 本域没有金额列
//
// # 身份边界（本文件最重要的一条）
//
// client 端的客户分群**只**来自「claims 里的用户 ID + 注入的分群解析器」，
// 绝不接受 `customer_type` 或 `user_id` 查询参数。接受它们会让任何已登录用户
// 拿到别人的分群菜单——菜单只决定「显示哪些入口」、不是授权，但静默放行会让
// 「我的菜单为什么和同事不一样」变成无法定位的线上问题，也让缓存按错误的
// 维度命中。请求里出现这两个参数一律 422（明确拒绝，而不是静默忽略）。
//
// # 坏 JSON 必须暴露
//
// 读路径遇到库里损坏的 JSON 列时，域服务返回可定位的内部错误（见
// ParseMenuProfileRow / wrapCorrupt）；本层**不得**把它换成默认菜单或空数组
// 再回 200。静默降级会让「某分群的菜单被悄悄换掉」长期无人发现：前端侧栏
// 看起来正常，运营以为自己配置没生效。错误经 errs.WriteProblem 输出
// 500 + `PLT_INTERNAL`，具体是哪个客户类型的哪个字段由 cause 记进日志
// （内部 detail 不对外泄露）。
//
// # claims 的获取
//
// 鉴权由装配层的 requireAuth 中间件完成，claims 由它写入 context；
// 本层通过注入的 ClaimsFrom 只读获取（签名与 authz.ClaimsFrom 一致，
// 与 finance / catalog 的装配方式保持同构，也可用单测替身驱动）。
package serviceconsole

import (
	"context"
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

const (
	// pathParamCustomerType 是管理端保存路由里的客户类型参数名。
	pathParamCustomerType = "customerType"

	// adminMenuProfileDefaultPageSize 是管理端列表的默认每页条数
	// （API-DESIGN §1.2：admin 20）。
	adminMenuProfileDefaultPageSize = httpx.DefaultPageSize

	// putBodyLimit 是保存模板请求体的上限。
	//
	// 菜单与白名单会整份写入，域层已限制键数与长度；64KB 足够容纳
	// 「64 个菜单键 + 32 个动作键」且留足余量，超出说明请求本身有问题。
	putBodyLimit = 64 << 10

	// maxPageParam 是 page 的上界。
	//
	// Offset 是 `(page-1)*page_size` 的整数乘法，放任 page 取到上限会溢出成
	// 负数，切片下标随之 panic。取 (MaxInt32 / MaxPageSize) + 1，
	// 保证乘积不溢出 int32。
	maxPageParam = math.MaxInt32/httpx.MaxPageSize + 1

	// 查询参数名与字段名常量：统一拼写，避免同一概念在错误信息里漂移。
	fieldUserID       = "user_id"
	fieldCustomerType = "customer_type"
)

// MenuProfileService 是本层需要的**最小**服务能力子集。
//
// 单独定义接口而不是直接持有 *MenuService：
//   - 单测可用桩服务驱动，不必构造仓储；
//   - 暴露面只在本文件可见，域服务新增方法不会穿透到装配层。
type MenuProfileService interface {
	// List 返回全部客户类型模板（管理端列表）。
	List(ctx context.Context) ([]MenuProfile, error)
	// Resolve 求值某客户类型的客户端导航（无模板或未登记类型回落默认菜单）。
	Resolve(ctx context.Context, customerType CustomerType) (*ResolvedMenu, error)
	// Save 校验并原子 upsert 一份模板（管理端保存）。
	Save(ctx context.Context, in MenuProfileWrite) (*MenuProfile, error)
}

// 编译期断言：域服务满足本层定义的能力接口。
var _ MenuProfileService = (*MenuService)(nil)

// CustomerTypeResolver 把「已认证用户的 ID」解析为商业分群。
//
// 客户类型属于 identity 域（users.customer_type），本域不得 import 它；
// 由 `cmd/` 用 identity 的只读适配器注入。契约：
//   - 用户不存在 / 已删除：返回错误，由本层映射为 404 / 500，**不得**返回空值
//     并假装成功——那会让「已注销用户的菜单」被当成正常默认菜单；
//   - 分群未登记：返回 ("", nil) 或未登记的字符串均可，Resolve 会回落默认
//     菜单（升级期间 customer_type 尚未回填的老用户不能没有侧栏）。
type CustomerTypeResolver interface {
	CustomerTypeOf(ctx context.Context, userID uint64) (CustomerType, error)
}

// HandlerDeps 是 HTTP 层的依赖集合。
//
// 全部字段**必须非 nil**：缺任何一环都是装配错误，应在启动阶段失败，
// 而不是运行时降级（例如缺分群解析器时静默给所有人默认菜单）。
type HandlerDeps struct {
	// Menus 提供菜单模板的读取与保存。
	Menus MenuProfileService
	// CustomerTypes 解析客户端用户的分群（identity 域经 cmd/ 注入）。
	CustomerTypes CustomerTypeResolver
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是 serviceconsole 域的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewHandler 构造。
type Handler struct {
	menus         MenuProfileService
	customerTypes CustomerTypeResolver
	claimsFrom    func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 Handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewHandler(deps HandlerDeps) (*Handler, error) {
	switch {
	case deps.Menus == nil:
		return nil, errors.New("serviceconsole: HandlerDeps.Menus 不能为 nil（handler 装配缺失）")
	case deps.CustomerTypes == nil:
		return nil, errors.New("serviceconsole: HandlerDeps.CustomerTypes 不能为 nil（否则无法确定客户端分群）")
	case deps.ClaimsFrom == nil:
		return nil, errors.New("serviceconsole: HandlerDeps.ClaimsFrom 不能为 nil（否则无法取当前用户）")
	}
	return &Handler{
		menus:         deps.Menus,
		customerTypes: deps.CustomerTypes,
		claimsFrom:    deps.ClaimsFrom,
	}, nil
}

// MountClient 注册客户端路由（装配层负责套 requireAuth(manager, authz.TypClient)）。
//
// 路径相对 `/api/v1` 挂载点，即最终为 `/api/v1/client/console/menu`。
func (h *Handler) MountClient(r chi.Router) {
	r.Get("/client/console/menu", h.handleClientMenu)
}

// MountAdmin 注册管理端路由（装配层负责套 requireAuth(manager, authz.TypAdmin)）。
//
// 路径相对 `/api/v1` 挂载点，即最终为
// `/api/v1/admin/serviceconsole/menu-profiles`。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/serviceconsole/menu-profiles", h.handleAdminListMenuProfiles)
	r.Put("/admin/serviceconsole/menu-profiles/{customerType}", h.handleAdminSaveMenuProfile)
}

// ── 客户端 ──────────────────────────────────────────────────────────────

// handleClientMenu 处理 GET /client/console/menu。
//
// 身份只来自 claims；分群由注入的解析器按用户 ID 查出。未登记分群与无模板行
// 都由域服务回落默认菜单（IsDefault=true），这是升级期的正常状态，不是错误。
func (h *Handler) handleClientMenu(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, err := h.clientUserID(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if overErr := rejectClientMenuOverrides(r); overErr != nil {
		h.writeError(w, r, overErr)
		return
	}

	customerType, err := h.customerTypes.CustomerTypeOf(ctx, userID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	menu, err := h.menus.Resolve(ctx, customerType)
	if err != nil {
		// 这里可能是坏 JSON（域层返回 PLT_INTERNAL + cause），**绝不**回落默认菜单。
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newResolvedMenuDTO(menu))
}

// rejectClientMenuOverrides 拒绝客户端试图覆盖身份的查询参数。
//
// 明确 422 而不是静默忽略：静默忽略会让客户端以为「按 customer_type 取菜单」
// 已经生效，实际却拿到了自己的分群，排查时没有任何线索。
func rejectClientMenuOverrides(r *http.Request) error {
	query := r.URL.Query()
	if raw := strings.TrimSpace(query.Get(fieldUserID)); raw != "" {
		return errs.New(errs.CodePLTValidationFailed,
			"client 端不接受 user_id，用户身份由访问令牌确定").
			WithFields(errs.FieldError{Field: fieldUserID, Message: "该参数仅管理端可用"})
	}
	if raw := strings.TrimSpace(query.Get(fieldCustomerType)); raw != "" {
		return errs.New(errs.CodePLTValidationFailed,
			"client 端不接受 customer_type，客户分群由当前用户档案确定").
			WithFields(errs.FieldError{
				Field:   fieldCustomerType,
				Message: "分群由服务端按访问令牌中的用户解析",
			})
	}
	return nil
}

// ── 管理端 ──────────────────────────────────────────────────────────────

// handleAdminListMenuProfiles 处理 GET /admin/serviceconsole/menu-profiles。
//
// 域服务的 List 返回**全部**客户类型模板（闭集枚举，规模有界），这里按统一
// 分页契约做传输层窗口切片：响应形状对前端保持 `{data, meta, links}` 一致，
// 且 page 越界时返回空 data 而不是「假装全部数据都在第 2 页」。
func (h *Handler) handleAdminListMenuProfiles(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}
	page, err := httpx.ParsePage(r, adminMenuProfileDefaultPageSize, nil)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	page = clampPage(page)

	profiles, err := h.menus.List(ctx)
	if err != nil {
		// 列表里任何一行 JSON 损坏都会让 List 失败——这是刻意的：
		// 只展示「能解析的行」等于把坏数据永久藏起来。
		h.writeError(w, r, err)
		return
	}

	window := pageSlice(profiles, page)
	items := make([]menuProfileDTO, 0, len(window))
	for i := range window {
		items = append(items, newMenuProfileDTO(&window[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, len(profiles), items, r))
}

// menuProfilePutRequest 是保存菜单模板的请求体。
//
// 刻意**不含** customer_type：分群来自路径参数，body 里重复传入只会产生
// 「路径与 body 不一致」的二义性。httpx.DecodeJSON 拒绝未知字段，因此
// 多传 customer_type 会直接 422。
//
// ActionWhitelist 用指针区分两种语义：
//   - 字段缺省或为 null → nil → 落库 SQL NULL，表示「不额外限制」；
//   - `[]` → 指向空切片 → 落库 `[]`，表示「明确禁止全部动作」。
//
// 这层区别由域服务与适配器共同维护（见 MenuProfileWrite 注释），本层只搬运。
type menuProfilePutRequest struct {
	MenuKeys        []string  `json:"menu_keys"`
	ActionWhitelist *[]string `json:"action_whitelist"`
}

// handleAdminSaveMenuProfile 处理 PUT /admin/serviceconsole/menu-profiles/{customerType}。
//
// 语义是**整份替换**：请求里没出现的菜单键等于被删除。合法性由域服务在写库
// 之前完整校验（非法键、未登记动作、空菜单、重复项、超上限一律 422），
// 本层不预判这些规则，只把路径参数与 body 组装成写入载荷。
func (h *Handler) handleAdminSaveMenuProfile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}
	customerType, err := parseCustomerType(chi.URLParam(r, pathParamCustomerType))
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	var body menuProfilePutRequest
	if decErr := httpx.DecodeJSON(w, r, &body, putBodyLimit); decErr != nil {
		h.writeError(w, r, decErr)
		return
	}

	profile, err := h.menus.Save(ctx, MenuProfileWrite{
		CustomerType:    customerType,
		MenuKeys:        body.MenuKeys,
		ActionWhitelist: derefStrings(body.ActionWhitelist),
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newMenuProfileDTO(profile))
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

// clientUserID 返回 client 端当前用户 ID。
//
// 先校验令牌端（防止装配层漏套中间件时 admin 令牌混入），
// 再解析 subject。解析失败一律 403——**不得回退到 0**。
func (h *Handler) clientUserID(ctx context.Context) (uint64, error) {
	c, err := h.claims(ctx)
	if err != nil {
		return 0, err
	}
	if terr := authz.RequireType(c, authz.TypClient); terr != nil {
		return 0, terr
	}
	return subjectID(c)
}

// requireAdmin 校验管理端令牌；handler 不在响应里使用管理员 ID（无需审计主体）。
func (h *Handler) requireAdmin(ctx context.Context) error {
	c, err := h.claims(ctx)
	if err != nil {
		return err
	}
	return authz.RequireType(c, authz.TypAdmin)
}

// subjectID 把 claims.sub 解析为 uint64 用户 ID。
func subjectID(c *authz.Claims) (uint64, error) {
	id, err := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if err != nil || id == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的用户 ID")
	}
	return id, nil
}

// ── 请求解析 ────────────────────────────────────────────────────────────

// parseCustomerType 解析路径参数里的客户类型。
//
// 先按闭集校验再把错误定位到路径参数本身：交给域服务也能拿到 422，
// 但错误里不会说明是哪个参数错，管理端只能猜。
func parseCustomerType(raw string) (CustomerType, error) {
	ct := CustomerType(strings.TrimSpace(raw))
	if !ct.Valid() {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"客户类型非法：%q（仅支持 personal / enterprise / channel）", raw).
			WithFields(errs.FieldError{
				Field:   fieldCustomerType,
				Message: "仅支持 personal / enterprise / channel",
			})
	}
	return ct, nil
}

// derefStrings 把可空字符串切片指针还原为切片（nil 指针 → nil 切片）。
func derefStrings(v *[]string) []string {
	if v == nil {
		return nil
	}
	return *v
}

// clampPage 限制 page 上界，避免 `(page-1)*size` 溢出。
func clampPage(p httpx.PageRequest) httpx.PageRequest {
	if p.Page > maxPageParam {
		p.Page = maxPageParam
	}
	return p
}

// pageSlice 按分页参数截取窗口；越界返回空切片而不是 panic。
func pageSlice[T any](items []T, p httpx.PageRequest) []T {
	start := p.Offset()
	if start < 0 || start >= len(items) {
		return nil
	}
	end := start + p.PageSize
	if end > len(items) || end < start {
		end = len(items)
	}
	return items[start:end]
}

// ── 错误映射 ────────────────────────────────────────────────────────────

// writeError 把服务层错误映射为 RFC 9457 problem+json。
//
// 顺序：
//  1. 业务错误（errs.As 命中）按其错误码原样输出；
//  2. 其余一律交给 errs.From 归一为 PLT_INTERNAL（detail 不对外泄露）。
//
// 域的坏数据（ErrMenuProfileDuplicate / 坏 JSON）在服务层已被包装成
// PLT_INTERNAL，cause 保留定位信息，由 WriteProblem 写日志。
// 这里**没有**「按 ErrMenuProfileNotFound 回落默认菜单」的分支：
// 客户端导航的回落发生在域服务的 Resolve 内部，传输层不得再降级一次。
//
// 手写错误 JSON 是禁止的——所有出口都经 errs.WriteProblem。
func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	errs.WriteProblem(w, r, errs.From(err))
}

// ── 响应 DTO 与映射 ─────────────────────────────────────────────────────
//
// 与域模型分开，只暴露该暴露的字段：
//   - ID 对外是字符串（API-DESIGN §1.1：避免 JS 精度问题）
//   - 空字符串统一输出 null（API-DESIGN §1.1：空值用 null）
//   - action_whitelist 的 null 与 [] 语义不同，必须原样保留
//     （null = 不额外限制；[] = 禁止全部动作）

// resolvedMenuDTO 是客户端导航的对外表示。
type resolvedMenuDTO struct {
	// CustomerType 在「分群未登记」时为空 —— 输出 null 而不是 ""。
	CustomerType    *string   `json:"customer_type"`
	MenuKeys        []string  `json:"menu_keys"`
	ActionWhitelist *[]string `json:"action_whitelist"`
	Version         uint32    `json:"version"`
	IsDefault       bool      `json:"is_default"`
}

// menuProfileDTO 是管理端菜单模板的对外表示。
type menuProfileDTO struct {
	ID              string    `json:"id"`
	CustomerType    string    `json:"customer_type"`
	MenuKeys        []string  `json:"menu_keys"`
	ActionWhitelist *[]string `json:"action_whitelist"`
	Version         uint32    `json:"version"`
	CreatedAt       string    `json:"created_at"`
	UpdatedAt       string    `json:"updated_at"`
}

// newResolvedMenuDTO 映射客户端导航结果。
func newResolvedMenuDTO(m *ResolvedMenu) resolvedMenuDTO {
	return resolvedMenuDTO{
		CustomerType:    optString(string(m.CustomerType)),
		MenuKeys:        nonNilStrings(m.MenuKeys),
		ActionWhitelist: cloneWhitelist(m.ActionWhitelist),
		Version:         m.Version,
		IsDefault:       m.IsDefault,
	}
}

// newMenuProfileDTO 映射管理端菜单模板。
func newMenuProfileDTO(m *MenuProfile) menuProfileDTO {
	return menuProfileDTO{
		ID:              strconv.FormatUint(m.ID, 10),
		CustomerType:    string(m.CustomerType),
		MenuKeys:        nonNilStrings(m.MenuKeys),
		ActionWhitelist: cloneWhitelist(m.ActionWhitelist),
		Version:         m.Version,
		CreatedAt:       formatTime(m.CreatedAt),
		UpdatedAt:       formatTime(m.UpdatedAt),
	}
}

// nonNilStrings 复制切片并保证序列化为 `[]` 而不是 `null`。
func nonNilStrings(in []string) []string {
	out := CloneStrings(in)
	if out == nil {
		return []string{}
	}
	return out
}

// cloneWhitelist 保留 nil / 非 nil 空切片的区别（null ≠ []）。
func cloneWhitelist(in []string) *[]string {
	if in == nil {
		return nil
	}
	out := CloneStrings(in)
	return &out
}

// formatTime 以 RFC 3339（UTC）渲染时间（API-DESIGN §1.1）。
func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// optString 把空字符串渲染为 null。
func optString(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return &s
}
