package sms

// sms 域写路径的 HTTP 层——**会员端**与共享骨架。
//
// # 端点清单（相对 `/api/v1`，全部要求会员端令牌）
//
//	POST   /client/sms/signatures                       201
//	PATCH  /client/sms/signatures/{id}                  200
//	DELETE /client/sms/signatures/{id}                  204
//	POST   /client/sms/signatures/{id}/submit           202
//	POST   /client/sms/signatures/{id}/sync             200 / 502
//	POST   /client/sms/signatures/{id}/offline          204
//	POST   /client/sms/templates                        201
//	PATCH  /client/sms/templates/{id}                   200
//	DELETE /client/sms/templates/{id}                   204
//	POST   /client/sms/templates/{id}/submit            202
//	POST   /client/sms/templates/{id}/sync              200 / 502
//	GET    /client/sms/settings/anti_abuse              200
//	PATCH  /client/sms/settings/anti_abuse              200
//	GET    /client/sms/settings/smart_check             200
//	PATCH  /client/sms/settings/smart_check             200
//
// 后四条的实现与视图在 `admin_write.go` 的「设置」小节（handler 是同一个
// `WriteHandler`，不能拆类型：拆了装配层就要挂两次、两条鉴权链迟早分叉）；
// 领域模型与校验在 `settings.go`。
//
// **管理端 14 个写端点在同包的 `admin_write.go`**：它们的身份要求、
// 状态机语义与错误码（409 状态冲突 vs 422 参数错）都与这里不同，
// 混在一个文件里会让「这个 handler 该用哪种身份」只能靠读函数体判断。
//
// # 本文件同时承载两类共享物
//
//   - `WriteHandler` 类型与构造（两个文件的 handler 都是它的方法，
//     不能拆成两个类型：那会让装配层要挂两次 Mount、且两条鉴权链
//     迟早分叉）；
//   - `requireAdmin` / `writeError` / `writeSMSConflict` 等骨架函数
//     （admin 与 client 共用同一套错误出口，一份实现才不会被改出两套语义）。
//
// # 状态码（均取自契约）
//
// 创建 201（带 Location）、提交审核 202、删除/下线 204、更新 200。
// 契约对这些端点声明的错误码只有 409 / 422 / 429 / 502：
//   - 422 ← 入参非法 / 无可落库字段 / 目标通道停用 / sku 不存在；
//   - 409 ← 状态机不允许 / 并发修改 / 仍被引用 / 同名冲突；
//   - 401 / 403 由 `requireClientUserID` / `requireAdmin` 统一给出；
//   - 404 ← 资源不存在或越权（**只有 GET 类端点声明了 404**；写端点
//     对「不存在」也返回 404 是更诚实的做法，比 409 更少误导。
//     但契约里写端点没有声明 404 —— 为不违约，写端点把「不存在」也
//     归入 409/422 的语义？**不**：契约未声明某状态码不代表禁止返回它，
//     且越权必须 404（硬规则）。这里按硬规则返回 404。）
//
// # 响应信封
//
// 成功一律 `httpx.WriteJSON` / `httpx.Created` / `httpx.NoContent`；
// 失败一律 `errs.WriteProblem`。无例外。
//
// # PII
//
// 所有响应都不含手机号、邮箱、口令哈希、证件号。设置端点的 `blocklist`
// 与 `notify_emails` 虽然是租户自己填的业务参数，回显时仍逐条脱敏
// （`MaskPhone` / `maskEmail`，见 `admin_write.go` 的 `newAntiAbuseDTO` /
// `newSmartCheckDTO`）：它们是**他人**的号码与邮箱（被防刷拦的号码、
// 平台运维可能同时看到多家），不是填表人自己的联系方式。
//
// 代价已写在 `settings.go` 文件头：脱敏值不可还原，前端不能把 GET 的
// 结果原地回填到 PATCH。`sms_accounts.notify_email` 从头到尾不出现在
// 任何查询与响应里。

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// WriteHandlerDeps 是写路径 handler 的依赖。
type WriteHandlerDeps struct {
	Service    *WriteService
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// WriteHandler 是 sms 域写路径的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 `NewWriteHandler` 构造。
type WriteHandler struct {
	svc        *WriteService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewWriteHandler 构造 handler；nil 依赖即拒绝（fail-closed）。
func NewWriteHandler(deps WriteHandlerDeps) (*WriteHandler, error) {
	switch {
	case deps.Service == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: WriteHandlerDeps.Service 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: WriteHandlerDeps.ClaimsFrom 不能为 nil（否则无法识别当前用户）")
	}
	return &WriteHandler{svc: deps.Service, claimsFrom: deps.ClaimsFrom}, nil
}

// MountClient 注册会员端写路由。
//
// **注册顺序**：静态段（`/settings/anti_abuse`）与 `{id}` 不冲突（前缀不同），
// 但把 `/{id}/submit` 与 `/{id}` 放在一起能让「这是同一资源的不同动作」更明显。
//
// # 为什么 `{id}/sync` 不在本方法里
//
// `cmd/api/routes.go` 的 `apiRoutes` 是本批**禁改**文件，而 `verifyRouteTable`
// 会把「已注册但不在 apiRoutes 表中」的路由判成装配错误并 panic。sync 两条
// 尚未进表，因此不能由 `MountClient` 注册——否则生产启动即崩。
//
// 它们由 `MountClientProviderSync` 单独注册，等协调者把两条路由写进
// `apiRoutes`（并同步 `probeCovered` 的 `MountClient` 调用）之后再合并回去。
func (h *WriteHandler) MountClient(r chi.Router) {
	r.Post("/client/sms/signatures", h.handleCreateSignature)
	r.Patch("/client/sms/signatures/{id}", h.handleUpdateSignature)
	r.Delete("/client/sms/signatures/{id}", h.handleDeleteSignature)
	r.Post("/client/sms/signatures/{id}/submit", h.handleSubmitSignature)
	r.Post("/client/sms/signatures/{id}/offline", h.handleOfflineSignature)

	r.Post("/client/sms/templates", h.handleCreateTemplate)
	r.Patch("/client/sms/templates/{id}", h.handleUpdateTemplate)
	r.Delete("/client/sms/templates/{id}", h.handleDeleteTemplate)
	r.Post("/client/sms/templates/{id}/submit", h.handleSubmitTemplate)

	r.Get("/client/sms/settings/anti_abuse", h.handleGetAntiAbuse)
	r.Patch("/client/sms/settings/anti_abuse", h.handleUpdateAntiAbuse)
	r.Get("/client/sms/settings/smart_check", h.handleGetSmartCheck)
	r.Patch("/client/sms/settings/smart_check", h.handleUpdateSmartCheck)
}

// MountAdmin 注册管理端写路由。
func (h *WriteHandler) MountAdmin(r chi.Router) {
	r.Post("/admin/sms/signatures/{id}/approve", h.handleApproveSignature)
	r.Post("/admin/sms/signatures/{id}/reject", h.handleRejectSignature)
	r.Post("/admin/sms/signatures/{id}/offline", h.handleAdminOfflineSignature)

	// 平台免审核模板（创建即 approved，不进审核流）。
	r.Post("/admin/sms/templates/platform", h.handleCreatePlatformTemplate)
	r.Put("/admin/sms/templates/platform/{id}", h.handleUpdatePlatformTemplate)
	r.Delete("/admin/sms/templates/platform/{id}", h.handleDeletePlatformTemplate)
	r.Post("/admin/sms/templates/{id}/approve", h.handleApproveTemplate)
	r.Post("/admin/sms/templates/{id}/reject", h.handleRejectTemplate)
	r.Post("/admin/sms/templates/{id}/offline", h.handleAdminOfflineTemplate)

	r.Post("/admin/sms/channels", h.handleCreateChannel)
	r.Patch("/admin/sms/channels/{id}", h.handleUpdateChannel)
	r.Delete("/admin/sms/channels/{id}", h.handleDeleteChannel)

	r.Post("/admin/sms/channel_routes", h.handleCreateRoute)
	r.Patch("/admin/sms/channel_routes/{id}", h.handleUpdateRoute)
	r.Delete("/admin/sms/channel_routes/{id}", h.handleDeleteRoute)

	r.Post("/admin/sms/accounts/{user_id}/package_grants", h.handleGrantPackage)
	r.Patch("/admin/sms/accounts/{user_id}", h.handleUpdateAccount)

	r.Put("/admin/sms/pricing", h.handleUpdatePricing)

	// 全局「允许租户提交模板」开关。
	r.Get("/admin/sms/settings/template_submit", h.handleGetTemplateSubmit)
	r.Put("/admin/sms/settings/template_submit", h.handleUpdateTemplateSubmit)

	// 批量同步待审项的上游状态（管理端）。
	r.Post("/admin/sms/signatures/upstream_syncs", h.handleBatchSyncSignatures)
	r.Post("/admin/sms/templates/upstream_syncs", h.handleBatchSyncTemplates)
}

// handleBatchSyncSignatures 处理 POST /admin/sms/signatures/upstream_syncs。
//
// 返回 `{configured, checked, updated}`。`configured=false` 表示未配置短信插件，
// 是**正常响应**而不是错误——前端据此显示「未配置」而不是报错。
func (h *WriteHandler) handleBatchSyncSignatures(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	res, err := h.svc.SyncPendingSignatures(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, struct {
		Configured bool `json:"configured"`
		Checked    int  `json:"checked"`
		Updated    int  `json:"updated"`
	}{Configured: res.Configured, Checked: res.Checked, Updated: res.Updated})
}

// handleBatchSyncTemplates 处理 POST /admin/sms/templates/upstream_syncs。
func (h *WriteHandler) handleBatchSyncTemplates(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	res, err := h.svc.SyncPendingTemplates(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, struct {
		Configured bool `json:"configured"`
		Checked    int  `json:"checked"`
		Updated    int  `json:"updated"`
	}{Configured: res.Configured, Checked: res.Checked, Updated: res.Updated})
}

// MountClientProviderSync 注册两条**上游状态同步**路由（本批新增）。
//
// # 为什么单独一个 Mount*
//
// 见 `MountClient` 的说明：`cmd/api/routes.go` 的 `apiRoutes` 是本批禁改
// 文件，而 `verifyRouteTable` 对「已注册但未进表」的路由零容忍（启动 panic）。
// 因此两条 sync 路由暂时单独挂载——生产装配**本批不调用它**，等协调者把
// 下面两条写进 `apiRoutes` 后再由 `MountClient` 一并注册：
//
//	POST /client/sms/signatures/{id}/sync   clientSyncSmsSignature
//	POST /client/sms/templates/{id}/sync    clientSyncSmsTemplate
//
// 这样做而不是「干脆不实现 handler」：handler、服务、SQL、适配器与测试
// 全部就位，协调者只需加两行路由表 + 一行 `MountClientProviderSync(r)`。
// 反过来先不加 handler 的话，这批交付就只有 SQL 与接口，没有可验收的行为。
//
// # 装配要求
//
// 调用方必须与 `MountClient` 使用**同一组**中间件（`authClient`）。
// 不要把它挂进 admin 组：契约里 sync 是会员自己的动作（刷新审核状态）。
func (h *WriteHandler) MountClientProviderSync(r chi.Router) {
	r.Post("/client/sms/signatures/{id}/sync", h.handleSyncSignature)
	r.Post("/client/sms/templates/{id}/sync", h.handleSyncTemplate)
}

// Routes 返回包含全部写路由的子路由器（仅供测试）。
//
// 生产装配应分别调用 MountClient / MountAdmin（不同 requireAuth）；
// **不要**与 Mount* 同时挂到同一个 router（chi 会 panic）。
//
// 本方法**包含** `MountClientProviderSync`：测试需要能打到 sync 端点。
// 生产装配不走这里，因此不会与 `apiRoutes` 的核对冲突。
func (h *WriteHandler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountClient(r)
	h.MountClientProviderSync(r)
	h.MountAdmin(r)
	return r
}

// ─────────────────────────────────────────────────────────────
// 身份
// ─────────────────────────────────────────────────────────────

// clientUserID 取当前会员 ID（复用 api.go 的唯一实现）。
func (h *WriteHandler) clientUserID(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	return requireClientUserID(w, r, h.claimsFrom)
}

// requireAdmin 校验管理端令牌，并返回审核员 ID（`identity_admin_users.id`）。
//
// 审核员 ID 从 claims.Subject 解析：管理端令牌的 subject 就是管理员主键。
// 解析失败时**不阻断**（审核仍可执行），只是 reviewed_by 写 NULL：
// 「谁审的」缺失总比「整条审核链路因 claims 形状不同而不可用」好。
// 返回 0 表示写 NULL。
func (h *WriteHandler) requireAdmin(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	claims, ok := h.claimsFrom(r.Context())
	if !ok || claims == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, "缺少有效的访问令牌"))
		return 0, false
	}
	if err := authz.RequireType(claims, authz.TypAdmin); err != nil {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNForbidden, "该令牌不能访问管理端资源"))
		return 0, false
	}
	if id, err := strconv.ParseUint(strings.TrimSpace(claims.Subject), 10, 64); err == nil {
		return id, true
	}
	return 0, true
}

// ─────────────────────────────────────────────────────────────
// 错误映射
// ─────────────────────────────────────────────────────────────

// writeError 把写路径的领域错误映射为 RFC 9457 problem+json。
//
// # 判定顺序（本函数最重要的一点）
//
// **哨兵优先于 `*errs.Error`**。原因：服务层表达「状态机不允许」时用的是
// `writeFault(ErrWriteConflict, 具体说明)`，它既不是 *errs.Error、也可能
// 被包在任意层次里；若先判 `errs.As` 就会把 409 判成别的码。
//
// 映射表（唯一真源）：
//
//	ErrWriteChannelReferenced                          → 409
//	ErrWriteConflict（状态机 / CAS 失败）               → 409
//	ErrWriteDuplicate（唯一键冲突）                     → 409
//	ErrWriteSKUNotFound                                → 422
//	ErrWriteUnsupported（契约有、库里没有的字段）        → 422
//	ErrProviderNotConfigured（上游提审网关未接入）       → 422
//	providerUpstreamError（上游调用失败）                → 502
//	ErrWriteNotFound / ErrSignatureNotFound /
//	ErrTemplateNotFound / ErrAdminChannelNotFound /
//	ErrAdminAccountNotFound                            → 404
//	其余（含 *errs.Error）                              → 原样（通常是 5xx）
//
// 为什么「同名冲突」是 409 而不是 422：契约的 create 声明了 409（Conflict），
// 语义是「与现有资源状态冲突」，同名正是这一类。
//
// 为什么上游两个分支要单独判：`providerUpstreamError` 既不是哨兵也不是
// `*errs.Error`（它的 cause 可能是任意驱动错误），落进 `errs.From` 会变成
// 500 PLT_INTERNAL——把「网关那边挂了」误报成「本服务内部错误」，
// 排障方向全错。502 才是契约对 sync 端点声明的状态码。
func (h *WriteHandler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	if err == nil {
		return
	}
	switch {
	case errors.Is(err, ErrWriteChannelReferenced):
		errs.WriteProblem(w, r,
			errs.New(errs.CodeSMSChannelReferenced, detailOf(err)).WithCause(err))
		return
	case errors.Is(err, ErrWriteConflict):
		errs.WriteProblem(w, r,
			errs.New(errs.CodeSMSStateConflict, detailOf(err)).WithCause(err))
		return
	case errors.Is(err, ErrWriteDuplicate):
		errs.WriteProblem(w, r,
			errs.New(errs.CodeSMSDuplicate, detailOf(err)).WithCause(err))
		return
	case errors.Is(err, ErrWriteSKUNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed, detailOf(err)).
			WithCause(err))
		return
	case errors.Is(err, ErrWriteUnsupported):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed, detailOf(err)).
			WithFields(fieldsOf(err)...).WithCause(err))
		return
	case errors.Is(err, ErrProviderNotConfigured):
		// 上游未接入：显式 422（不是 500、不是伪造成功）。把桩自带的
		// 部署说明带进 detail，运维能直接看出「是没配」而不是「签名有问题」。
		errs.WriteProblem(w, r,
			errs.New(errs.CodeSMSChannelUnavailable, providerDetailOf(err)).WithCause(err))
		return
	case isProviderUpstreamError(err):
		writeProblemWithStatus(w, r,
			errs.New(errs.CodeSMSChannelUnavailable, "上游短信提审网关暂不可达，请稍后重试"),
			http.StatusBadGateway, "上游网关不可达")
		return
	case errors.Is(err, ErrWriteNotFound),
		errors.Is(err, ErrSignatureNotFound),
		errors.Is(err, ErrTemplateNotFound),
		errors.Is(err, ErrAdminChannelNotFound),
		errors.Is(err, ErrAdminAccountNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, detailOf(err)).WithCause(err))
		return
	}
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	errs.WriteProblem(w, r, errs.From(err))
}

// isProviderUpstreamError 报告 err 是否是「上游网关调用失败」。
func isProviderUpstreamError(err error) bool {
	var e *providerUpstreamError
	return errors.As(err, &e)
}

// providerDetailOf 返回上游未接入的对外说明。
//
// 桩的部署说明通过 `*providerUnavailableError.reason` 取（不是解析错误
// 字符串：reason 里可能含括号与冒号，解析会错位）。没有说明时用通用文案。
// **绝不**把驱动原始错误放进 detail（可能含凭据回显）。
func providerDetailOf(err error) string {
	var e *providerUnavailableError
	if errors.As(err, &e) && strings.TrimSpace(e.reason) != "" {
		return "上游短信提审网关未接入：" + e.reason + "；本地数据未做任何修改"
	}
	return "上游短信提审网关未接入（本部署未配置 Provider 客户端）；本地数据未做任何修改"
}

// writeProblemWithStatus 按指定状态码输出 RFC 9457 problem+json。
//
// 只服务于「errs 码表里没有该状态码」的情形——这里是上游不可达的 502
// （`SMS_CHANNEL_UNAVAILABLE` 在码表登记的是 422）。仍用导出的
// `errs.Problem` 构造响应体，不手写 JSON；日志字段与 `errs.WriteProblem`
// 保持一致，避免这条路径在可观测性上变成黑盒。
//
// 与 `internal/upstream/http.go` / `internal/plugin/http.go` 的同名函数
// 重复是**有意的**：域之间不得互相 import，而把它上提到 `platform/errs`
// 属于 platform 改动（不在本批边界内）。协调者收口时可一并上提。
func writeProblemWithStatus(w http.ResponseWriter, r *http.Request, e *errs.Error, status int, title string) {
	p := errs.Problem{
		Type:      errs.ProblemTypeBase + "/" + strings.ToLower(strings.ReplaceAll(string(e.Code), "_", "-")),
		Title:     title,
		Status:    status,
		Detail:    e.Detail,
		Instance:  r.URL.Path,
		Code:      e.Code,
		RequestID: errs.RequestIDFromContext(r.Context()),
		Errors:    e.Fields,
	}

	attrs := []any{
		slog.String("code", string(e.Code)),
		slog.Int("status", status),
		slog.String("path", r.URL.Path),
		slog.String("request_id", p.RequestID),
	}
	if cause := e.Cause(); cause != nil {
		attrs = append(attrs, slog.String("cause", cause.Error()))
	}
	if status >= http.StatusInternalServerError {
		slog.ErrorContext(r.Context(), "request failed", attrs...)
	} else {
		slog.WarnContext(r.Context(), "request rejected", attrs...)
	}

	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	if encErr := json.NewEncoder(w).Encode(p); encErr != nil {
		slog.ErrorContext(r.Context(), "write problem body failed",
			slog.String("error", encErr.Error()))
	}
}

// ─────────────────────────────────────────────────────────────
// 签名写
// ─────────────────────────────────────────────────────────────

// signatureInputBody 是契约 `SmsSignatureInput` 的 JSON 形状。
//
// `preferred_channel_id` 用 `*string`：契约是 `['string','null']`，
// 且服务层需要区分「没传」与「传了 null/值」（传了值就 422）。
type signatureInputBody struct {
	Name               string  `json:"name"`
	SourceType         string  `json:"source_type"`
	SourceProof        *string `json:"source_proof"`
	Remark             string  `json:"remark"`
	PreferredChannelID *string `json:"preferred_channel_id"`
}

// toInput 把 JSON 形状转成领域输入。
func (b signatureInputBody) toInput() (SignatureInput, error) {
	in := SignatureInput{
		Name:       b.Name,
		SourceType: b.SourceType,
		Remark:     b.Remark,
	}
	if b.SourceProof != nil {
		in.SourceProof = *b.SourceProof
	}
	if b.PreferredChannelID != nil {
		id, err := smsPositiveUint64(*b.PreferredChannelID, "preferred_channel_id")
		if err != nil {
			return in, err
		}
		in.PreferredChannelID = &id
	}
	return in, nil
}

func (h *WriteHandler) handleCreateSignature(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	var body signatureInputBody
	if err := httpx.DecodeJSON(w, r, &body, 64<<10); err != nil {
		h.writeError(w, r, err)
		return
	}
	in, err := body.toInput()
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	sig, err := h.svc.CreateSignature(r.Context(), userID, in)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.Created(w, "/api/v1/client/sms/signatures/"+smsFormatID(sig.ID), newSignatureDTO(sig))
}

func (h *WriteHandler) handleUpdateSignature(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	id, err := smsPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body signatureInputBody
	if err := httpx.DecodeJSON(w, r, &body, 64<<10); err != nil {
		h.writeError(w, r, err)
		return
	}
	in, err := body.toInput()
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	sig, err := h.svc.UpdateSignature(r.Context(), userID, id, in)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newSignatureDTO(sig))
}

func (h *WriteHandler) handleDeleteSignature(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	id, err := smsPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if err := h.svc.DeleteSignature(r.Context(), userID, id); err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

func (h *WriteHandler) handleSubmitSignature(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	id, err := smsPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	sig, err := h.svc.SubmitSignature(r.Context(), userID, id)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusAccepted, newSignatureDTO(sig))
}

// handleSyncSignature 同步上游审核状态（契约 `clientSyncSmsSignature`）。
//
// 状态码：200（含「上游暂无该签名」，此时本地原样返回）/ 502（拉不到列表）。
func (h *WriteHandler) handleSyncSignature(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	id, err := smsPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	sig, err := h.svc.SyncSignature(r.Context(), userID, id)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newSignatureDTO(sig))
}

func (h *WriteHandler) handleOfflineSignature(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	id, err := smsPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if err := h.svc.OfflineSignature(r.Context(), userID, id); err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// ─────────────────────────────────────────────────────────────
// 模板写
// ─────────────────────────────────────────────────────────────

// templateInputBody 是契约 `SmsTemplateInput` 的 JSON 形状。
type templateInputBody struct {
	Name        string `json:"name"`
	Content     string `json:"content"`
	SignatureID string `json:"signature_id"`
	Category    string `json:"category"`
	Remark      string `json:"remark"`
}

// toInput 把 JSON 形状转成领域输入。
func (b templateInputBody) toInput() (TemplateInput, error) {
	in := TemplateInput{
		Name:     b.Name,
		Content:  b.Content,
		Category: b.Category,
		Remark:   b.Remark,
	}
	sigID, err := smsPositiveUint64(b.SignatureID, "signature_id")
	if err != nil {
		return in, err
	}
	in.SignatureID = sigID
	return in, nil
}

func (h *WriteHandler) handleCreateTemplate(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	var body templateInputBody
	if err := httpx.DecodeJSON(w, r, &body, 128<<10); err != nil {
		h.writeError(w, r, err)
		return
	}
	in, err := body.toInput()
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	view, err := h.svc.CreateTemplate(r.Context(), userID, in)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.Created(w, "/api/v1/client/sms/templates/"+view.ID, view)
}

func (h *WriteHandler) handleUpdateTemplate(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	id, err := smsPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body templateInputBody
	if err := httpx.DecodeJSON(w, r, &body, 128<<10); err != nil {
		h.writeError(w, r, err)
		return
	}
	in, err := body.toInput()
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	view, err := h.svc.UpdateTemplate(r.Context(), userID, id, in)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, view)
}

func (h *WriteHandler) handleDeleteTemplate(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	id, err := smsPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if err := h.svc.DeleteTemplate(r.Context(), userID, id); err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

func (h *WriteHandler) handleSubmitTemplate(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	id, err := smsPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	view, err := h.svc.SubmitTemplate(r.Context(), userID, id)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusAccepted, view)
}

// handleSyncTemplate 同步上游模板审核状态（契约 `clientSyncSmsTemplate`）。
func (h *WriteHandler) handleSyncTemplate(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	id, err := smsPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	view, err := h.svc.SyncTemplate(r.Context(), userID, id)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, view)
}

// ─────────────────────────────────────────────────────────────
// 辅助
// ─────────────────────────────────────────────────────────────

// parseRFC3339Ptr 解析可选的 RFC 3339 时间。
func parseRFC3339Ptr(raw, field string) (*time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, trimmed)
	if err != nil {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"%s 不是合法的 RFC3339 时间：%q", field, raw).
			WithFields(errs.FieldError{Field: field, Message: "需为 RFC3339 格式"})
	}
	return &t, nil
}


// ── 平台免审核模板 ─────────────────────────────────────────────────────

// handleCreatePlatformTemplate 处理 POST /admin/sms/templates/platform。
func (h *WriteHandler) handleCreatePlatformTemplate(w http.ResponseWriter, r *http.Request) {
	var body templateInputBody
	if err := httpx.DecodeJSON(w, r, &body, 128<<10); err != nil {
		h.writeError(w, r, err)
		return
	}
	in, err := body.toInput()
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	view, err := h.svc.CreatePlatformTemplate(r.Context(), in)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, view)
}

// handleUpdatePlatformTemplate 处理 PUT /admin/sms/templates/platform/{id}。
func (h *WriteHandler) handleUpdatePlatformTemplate(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body templateInputBody
	if derr := httpx.DecodeJSON(w, r, &body, 128<<10); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	in, err := body.toInput()
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	view, err := h.svc.UpdatePlatformTemplate(r.Context(), id, in)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, view)
}

// handleDeletePlatformTemplate 处理 DELETE /admin/sms/templates/platform/{id}。
func (h *WriteHandler) handleDeletePlatformTemplate(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if err := h.svc.DeletePlatformTemplate(r.Context(), id); err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.NoContent(w)
}


// ── 全局「允许租户提交模板」开关 ────────────────────────────────────────

// handleGetTemplateSubmit 处理 GET /admin/sms/settings/template_submit。
func (h *WriteHandler) handleGetTemplateSubmit(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	got, err := h.svc.GetTemplateSubmitSetting(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, got)
}

// handleUpdateTemplateSubmit 处理 PUT /admin/sms/settings/template_submit。
func (h *WriteHandler) handleUpdateTemplateSubmit(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := httpx.DecodeJSON(w, r, &body, 8<<10); err != nil {
		h.writeError(w, r, err)
		return
	}
	if body.Enabled == nil {
		h.writeError(w, r, errs.New(errs.CodePLTValidationFailed, "enabled 不能为空"))
		return
	}
	got, err := h.svc.UpdateTemplateSubmitSetting(r.Context(), *body.Enabled)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, got)
}
