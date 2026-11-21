// identity_member_levels_admin_wiring.go —— 会员等级 / 实名 / 服务状态刷新
// 三组管理端端点的**装配入口**。
//
// # 为什么这个文件在 internal/identity
//
// `cmd/api/routes.go` 在本批次是**禁改**文件（与 `api/openapi.yaml` 同级）。
// 那三组端点的 handler 已全部实现并通过四类测试，但把它们接进生产路由
// 需要在 routes.go 里做四件事（本文件末尾的「装配清单」逐条列出），
// 其中三处属于 `buildHandlers`、一处属于 `probeCovered`。
//
// 为了让协调者的接线**只剩机械劳动**，本文件把「构造哪几个对象、
// 用哪些依赖、按什么顺序」全部封装成一个函数：调用方只需
// `identity.NewAdminExtensionHandler(deps)`，不必再理解每个 handler
// 各自的 fail-closed 条件。
//
// # 与 `cmd/adapter` 的边界
//
// 本文件**不** import `cmd/adapter`（域不依赖装配层，否则会形成环）。
// 仓储以接口形式接收，由 `cmd/api` 用 adapter 的构造器产出：
//
//	adapter.NewIdentityMemberLevelAdminRepo(db)      → MemberLevelAdminRepo
//	adapter.NewIdentityServiceStatusRefreshRepo(db)  → ServiceStatusRefreshStore
//	adapter.NewIdentityUserRepo(db)                  → VerificationUserReader
//	adapter.NewIdentityVerificationSessionRepo(db)   → VerificationSessionRepository
//	adapter.NewIdentityVerificationAdminRepo(db)     → VerificationAdminRepository
//
// # 装配清单（协调者在 routes.go 需要做的事）
//
//  1. 在 `apiHandlers` 结构体加一个字段：
//
//     identityAdminExt *identity.AdminExtensionHandler
//
//  2. 在 `buildHandlers` 里（identity 那一段之后）构造：
//
//     levelRepo, _  := adapter.NewIdentityMemberLevelAdminRepo(db)
//     refreshRepo,_ := adapter.NewIdentityServiceStatusRefreshRepo(db)
//     verifSessRepo,_ := adapter.NewIdentityVerificationSessionRepo(db)
//     verifAdminRepo,_ := adapter.NewIdentityVerificationAdminRepo(db)
//     h.identityAdminExt, err = identity.NewAdminExtensionHandler(identity.AdminExtensionDeps{
//     Base:                  h.identity,
//     MemberLevels:          levelRepo,
//     RefreshStore:          refreshRepo,
//     VerificationSessions:  verifSessRepo,
//     VerificationUsers:     userRepo,        // 已存在
//     VerificationAdmin:     verifAdminRepo,
//     Auditor:               serviceOpsRepo,  // 已存在（实现 AdminActionAuditor）
//     Limiter:               ratelimit.NewLimiter(nil),
//     })
//
//  3. 在**管理端**（`requireAuth(authMgr, authz.TypAdmin)`）分组里挂载：
//
//     if handlers.identityAdminExt != nil {
//     handlers.identityAdminExt.MountAdmin(adminRouter)
//     }
//
//  4. 在 `probeCovered` 里同样挂一次：
//
//     if h.identityAdminExt != nil {
//     h.identityAdminExt.MountAdmin(probe)
//     }
//
//  5. 在 `apiRoutes` 表里加 8 行（**缺一行 `verifyRouteTable` 启动期 panic**）：
//
//     {http.MethodGet,  "/admin/member_levels",                        authAdmin, "identity", true, ""},
//     {http.MethodPost, "/admin/member_levels",                        authAdmin, "identity", true, ""},
//     {http.MethodGet,  "/admin/marketing_groups",                     authAdmin, "catalog",  true, ""},
//     {http.MethodPost, "/admin/marketing_groups",                     authAdmin, "catalog",  true, ""},
//     {http.MethodGet,  "/admin/verifications",                        authAdmin, "identity", true, ""},
//     {http.MethodGet,  "/admin/verifications/{user_id}",              authAdmin, "identity", true, ""},
//     {http.MethodPost, "/admin/verifications/{user_id}/unbindings",   authAdmin, "identity", true, ""},
//     {http.MethodPost, "/admin/identity/users/{id}/services/refresh_statuses",
//     authAdmin, "identity", true, ""},
//
//  6. 把 `api/openapi.yaml` 里这 8 条的 `x-implemented: false` 改成 `true`
//     （**必须同批改**：spectest 双向比对，只改一边会失败）。
//
// # 营销组为什么不在本文件挂载
//
// 它的 handler 在 `internal/catalog`（`MarketingGroupHandler`），不属于
// identity 域。按「域之间不互相 import」，identity 不能替它挂载。
// 协调者需要在 routes.go 里对 catalog 侧各加一次
// `handlers.catalogMarketingGroups.MountAdminMarketingGroups(...)`。
// 登记进 coordinatorTodo（第 2 项）。
package identity

import (
	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/ratelimit"
)

// AdminExtensionDeps 是三组管理端端点的依赖集合。
//
// 全部非 nil（`Limiter` 除外）：缺任何一环都应启动失败，而不是运行时降级。
// 理由与各 handler 自己的 fail-closed 规则一致——装配缺口在启动期暴露，
// 比让某个端点在线上静默 500 便宜得多。
type AdminExtensionDeps struct {
	// Base 是 identity 的主 Handler（提供 claims 解析与错误映射口径）。
	Base *Handler
	// MemberLevels 是会员等级的持久化（adapter.NewIdentityMemberLevelAdminRepo）。
	MemberLevels MemberLevelAdminRepo
	// RefreshStore 是批量刷新的任务登记（adapter.NewIdentityServiceStatusRefreshRepo）。
	RefreshStore ServiceStatusRefreshStore
	// VerificationSessions / VerificationUsers / VerificationAdmin 支撑实名三端点。
	VerificationSessions VerificationSessionRepository
	VerificationUsers    VerificationUserReader
	VerificationAdmin    VerificationAdminRepository
	// Auditor 写管理端操作审计（解绑必须留痕）。
	Auditor AdminActionAuditor
	// Prober 是上游状态探测能力。
	//
	// **可为 nil**：本批次没有实现（见 `ServiceStatusProber` 的说明）。
	// nil 时刷新端点仍会挂载，但请求得到 503——这比「端点 404、运营
	// 无从知道有这个能力」更诚实，也比「假装成功」安全。
	Prober ServiceStatusProber
	// Limiter 是进程内限流器；nil 时刷新端点仍挂载但不限流（WARN 级别）。
	Limiter ratelimit.AllowChecker
}

// AdminExtensionHandler 把三组管理端端点聚成一个挂载点。
//
// 它的价值是**让 routes.go 的接线只剩一次调用**：协调者不需要知道
// 三组 handler 各自的构造顺序与 fail-closed 条件。
// 内部分别持有三个 handler，挂载时逐个注册到同一 router。
type AdminExtensionHandler struct {
	levels       *MemberLevelAdminHandler
	verification *VerificationAdminHandler
	refresh      *ServiceStatusRefreshHandler
}

// NewAdminExtensionHandler 构造三组 handler；任一必填依赖缺失即拒绝。
func NewAdminExtensionHandler(deps AdminExtensionDeps) (*AdminExtensionHandler, error) {
	if deps.Base == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: AdminExtensionDeps.Base 不能为 nil（否则无法解析身份）")
	}

	levelSvc, err := NewMemberLevelAdminService(deps.MemberLevels)
	if err != nil {
		return nil, err
	}
	levels, err := NewMemberLevelAdminHandler(MemberLevelAdminHandlerDeps{
		Service:    levelSvc,
		ClaimsFrom: deps.Base.claimsFrom,
	})
	if err != nil {
		return nil, err
	}

	verifSvc, err := NewVerificationAdminService(
		deps.VerificationUsers, deps.VerificationSessions, deps.VerificationAdmin)
	if err != nil {
		return nil, err
	}
	verification, err := NewVerificationAdminHandler(VerificationAdminHandlerDeps{
		Service:    verifSvc,
		Directory:  deps.Base.verificationDirectory,
		Auditor:    deps.Auditor,
		ClaimsFrom: deps.Base.claimsFrom,
	})
	if err != nil {
		return nil, err
	}

	refreshSvc, err := NewServiceStatusRefreshService(deps.RefreshStore, deps.Prober)
	if err != nil {
		return nil, err
	}
	refresh, err := NewServiceStatusRefreshHandler(ServiceStatusRefreshHandlerDeps{
		Base:    deps.Base,
		Service: refreshSvc,
		Limiter: deps.Limiter,
	})
	if err != nil {
		return nil, err
	}

	return &AdminExtensionHandler{
		levels: levels, verification: verification, refresh: refresh,
	}, nil
}

// MountAdmin 注册全部三组管理端路由。
//
// 装配层必须在**已套 requireAuth(manager, authz.TypAdmin)** 的分组上调用。
func (h *AdminExtensionHandler) MountAdmin(r chi.Router) {
	if h == nil {
		return
	}
	if h.levels != nil {
		h.levels.MountAdminMemberLevels(r)
	}
	if h.verification != nil {
		h.verification.MountAdmin(r)
	}
	if h.refresh != nil {
		h.refresh.MountAdminExtra(r)
	}
}

// AdminExtensionPaths 返回本扩展挂载的全部「方法 + 路径」（相对 /api/v1）。
//
// 供协调者在 routes.go 的 `apiRoutes` 表与 openapi 的 x-implemented 标记
// 之间做一次自检：这三处清单必须逐字一致，不一致时 spectest 会失败，
// 但失败信息指向的是「路由不在 spec 中」而不是「忘了加哪一行」。
// 有了本函数，接线时可以直接打印出来对照。
//
// **不**被生产路径调用（只给测试与装配期自检用）：它返回的清单若与
// 实际 MountAdmin 注册的内容不一致，那才是真正的 bug——因此有
// `TestAdminExtensionPathsMatchMount` 把两者对齐。
func AdminExtensionPaths() []string {
	return []string{
		"GET " + memberLevelAdminPath,
		"POST " + memberLevelAdminPath,
		"GET " + verificationAdminListPath,
		"GET " + verificationAdminDetailPath,
		"POST " + verificationAdminUnbindPath,
		"POST " + refreshServiceStatusesPath,
	}
}
