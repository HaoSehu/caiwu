// verification_admin_http.go —— 管理端实名记录（/admin/verifications）的 HTTP 层。
//
// 三个端点（与 openapi 路径逐字一致，相对 `/api/v1`）：
//
//	GET  /admin/verifications                       adminListVerifications
//	GET  /admin/verifications/{user_id}             adminGetVerification
//	POST /admin/verifications/{user_id}/unbindings  adminUnbindVerification
//
// # 为什么路径参数是 `{user_id}` 而不是 `{id}`
//
// `cmd/spectest` 用 `method + " " + apiPrefix + path` 做**字符串精确比对**，
// 不做参数名归一化。「实名状态挂在 identity_users，没有独立主键」这件事
// 在 spec 里就是用 `{user_id}` 表达的，写成 `{id}` 会让 spec 与运行期路由
// 永远对不上。因此本文件自带一个 `verificationAdminUserID()`，
// 而不是复用 `{id}` 口径的 `pathID()`。
//
// # PII 的三层口径
//
//  1. **列表**：不回账号 / 邮箱 / 完整手机号；姓名取库里已有的脱敏值
//     （`VerificationSummary.RealName` 来自只读投影），手机号只给
//     `phone_masked` 列。
//  2. **详情**：姓名按 `MaskRealName` 再脱敏一次（列表投影给的是库里原值，
//     详情页不应比列表页更宽松），证件号只给会话算好的掩码；
//     **明文证件号在任何权限下都不返回**——库里只有密文，而平台没有解密设施。
//  3. **解绑审计**：说明里只写脱敏姓名与长度受限的原因，`audit.Redact`
//     会在落库前再过一遍手机号/邮箱/证件号/银行卡。
//
// `privacy.view_raw`（旧库的「原始隐私查看」权限）在 Go 侧**未被读取**：
// 那个权限解锁的是「明文证件号」，而明文在本批根本不存在。等解密设施接线后，
// 应当在本文件加一条受该权限保护的分支，而不是现在就把密文当作「原始值」返回。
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

// 实名记录管理端的路由常量（相对 /api/v1）。
const (
	verificationAdminListPath   = "/admin/verifications"
	verificationAdminDetailPath = "/admin/verifications/{user_id}"
	verificationAdminUnbindPath = "/admin/verifications/{user_id}/unbindings"
	// pathParamUserID 是路径参数名（必须与 spec 逐字一致）。
	pathParamUserID = "user_id"
)

// maxVerificationUnbindBodyLimit 是解绑请求体的上限。
//
// 只有一个原因字段（上限 500 字 ≈ 2KB UTF-8），4KB 留足余量；
// 更大的体积只可能是攻击流量。
const maxVerificationUnbindBodyLimit = 4 << 10

// 解绑审计的动作标识（`domain.verb`，与 platform/audit 的 Action 约定一致）。
//
// 与旧库 `operationLogService->write(action: 'verification.unbind')` 逐字一致：
// 审计是跨系统对账的依据，换一套动词会让新旧两段历史无法放在一起查。
const actionVerificationUnbind = "verification.unbind"

// VerificationAdminHandlerDeps 是管理端实名记录的依赖集合。
//
// 全部非 nil：缺任何一环都应启动失败，而不是运行时降级。
type VerificationAdminHandlerDeps struct {
	// Service 是详情与解绑用例层。
	Service *VerificationAdminService
	// Directory 提供列表（复用新契约的只读投影，见 verification_admin.go 文件头）。
	Directory VerificationDirectory
	// Auditor 管理端操作审计（platform_activity_logs）。
	//
	// **必须非 nil**：解绑是不可逆的状态清除，没有审计就无法回答
	// 「谁在什么时候为什么解绑了这个用户」。宁可起不来，也不要静默无痕。
	Auditor AdminActionAuditor
	// ClaimsFrom 读取中间件写入 context 的已校验 claims（装配层注入）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// VerificationAdminHandler 是三个管理端实名端点的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewVerificationAdminHandler 构造。
type VerificationAdminHandler struct {
	svc        *VerificationAdminService
	directory  VerificationDirectory
	auditor    AdminActionAuditor
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewVerificationAdminHandler 构造处理器；任一依赖为 nil 即拒绝（fail-closed）。
func NewVerificationAdminHandler(deps VerificationAdminHandlerDeps) (*VerificationAdminHandler, error) {
	switch {
	case deps.Service == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: VerificationAdminHandlerDeps.Service 不能为 nil（否则实名详情/解绑无实现）")
	case deps.Directory == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: VerificationAdminHandlerDeps.Directory 不能为 nil（否则实名列表无法取数）")
	case deps.Auditor == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: VerificationAdminHandlerDeps.Auditor 不能为 nil（解绑必须留审计）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: VerificationAdminHandlerDeps.ClaimsFrom 不能为 nil（否则无法取当前管理员）")
	}
	return &VerificationAdminHandler{
		svc:        deps.Service,
		directory:  deps.Directory,
		auditor:    deps.Auditor,
		claimsFrom: deps.ClaimsFrom,
	}, nil
}

// MountAdmin 注册管理端实名记录路由。
//
// 装配层必须在**已套 requireAuth(manager, authz.TypAdmin)** 的分组上调用。
func (h *VerificationAdminHandler) MountAdmin(r chi.Router) {
	r.Get(verificationAdminListPath, h.handleAdminListVerifications)
	r.Get(verificationAdminDetailPath, h.handleAdminGetVerification)
	r.Post(verificationAdminUnbindPath, h.handleAdminUnbindVerification)
}

// ── DTO ─────────────────────────────────────────────────────────────────

// verificationAdminListDTO 是实名记录列表行。
//
// 字段形状沿用 `AdminVerificationRecord`（ADR-013：形状以 handler DTO 为准），
// 并补上旧契约里的 `verification_status_label` 与 `id_card_masked`。
// 注意 `verification_status` 是机器枚举（approved），`verification_status_label`
// 是给运营看的中文文案（已认证）——两者**有意不同值**，见
// `verificationStatusDisplayLabel` 的说明。
//
// 不含 account / email / 完整手机号：列表页没有任何展示这些字段的需求，
// 多回一列就多一份泄露面。
type verificationAdminListDTO struct {
	ID                      string  `json:"id"`
	DisplayName             string  `json:"display_name"`
	PhoneMasked             *string `json:"phone_masked"`
	RealName                string  `json:"real_name"`
	VerificationStatus      string  `json:"verification_status"`
	VerificationStatusLabel string  `json:"verification_status_label"`
	VerificationMessage     string  `json:"verification_message"`
	VerifiedAt              *string `json:"verified_at"`
	IDCardMasked            *string `json:"id_card_masked"`
	CreatedAt               string  `json:"created_at"`
}

// verificationAdminDetailDTO 是实名详情。
//
// `id_card_masked` 来自最近一次认证会话算好的掩码；`id_card` 恒为 null
// （库里只有密文，平台无解密设施）。两个字段都保留形状，让前端按同一份
// 渲染逻辑处理「有掩码」与「从未认证」两种情况。
type verificationAdminDetailDTO struct {
	ID                      string  `json:"id"`
	DisplayName             string  `json:"display_name"`
	PhoneMasked             *string `json:"phone_masked"`
	RealName                string  `json:"real_name"`
	IDCard                  *string `json:"id_card"`
	IDCardMasked            *string `json:"id_card_masked"`
	CompanyName             *string `json:"company_name"`
	VerificationStatus      string  `json:"verification_status"`
	VerificationStatusLabel string  `json:"verification_status_label"`
	VerificationMessage     string  `json:"verification_message"`
	CustomerType            string  `json:"customer_type"`
	// VerificationCertifyID 是渠道会话 ID，排障用；不返回给前端时前端无法
	// 把用户报障的「我卡在认证页」对上渠道工单。
	VerificationCertifyID *string `json:"verification_certify_id"`
	LatestSessionID       *string `json:"latest_session_id"`
	LatestSessionStatus   *string `json:"latest_session_status"`
	VerifiedAt            *string `json:"verified_at"`
	CreatedAt             string  `json:"created_at"`
	UpdatedAt             string  `json:"updated_at"`
}

// verificationAdminUnbindRequest 是解绑请求体（openapi 要求 `reason` 必填）。
type verificationAdminUnbindRequest struct {
	Reason string `json:"reason"`
}

// ── Handlers ────────────────────────────────────────────────────────────

// handleAdminListVerifications 处理 GET /admin/verifications。
//
// 只列「提交过实名」的记录（status 1/2/3）：从未提交（0）的会员不属于审核
// 队列。过滤与分页条件交给 `parseVerificationListQuery`（与
// `adminListIdentityVerifications` 共用同一份白名单）。
func (h *VerificationAdminHandler) handleAdminListVerifications(w http.ResponseWriter, r *http.Request) {
	if _, err := h.adminID(r.Context()); err != nil {
		h.writeError(w, r, err)
		return
	}
	preq, err := httpx.ParsePage(r, adminUsersDefaultPageSize, nil)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	preq = clampPage(preq)
	q, err := parseVerificationListQuery(r, preq)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	rows, total, err := h.directory.ListVerifications(r.Context(), q)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	items := make([]verificationAdminListDTO, 0, len(rows))
	for i := range rows {
		items = append(items, newVerificationAdminListDTO(&rows[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, safeTotal(total), items, r))
}

// handleAdminGetVerification 处理 GET /admin/verifications/{user_id}。
func (h *VerificationAdminHandler) handleAdminGetVerification(w http.ResponseWriter, r *http.Request) {
	if _, err := h.adminID(r.Context()); err != nil {
		h.writeError(w, r, err)
		return
	}
	userID, err := verificationAdminUserID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	detail, err := h.svc.Detail(r.Context(), userID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newVerificationAdminDetailDTO(detail))
}

// handleAdminUnbindVerification 处理 POST /admin/verifications/{user_id}/unbindings。
//
// 顺序：鉴权 → 解析 → 解绑（CAS）→ 审计 → 204。
//
// 审计写在业务成功**之后**：它记录的是「已发生的事实」，写在之前会让被
// 结果否决的操作也留下痕迹。审计失败记 WARN 而不改变业务结论——与
// `ServiceOpsHandler.auditStatusChange` 同一裁决（状态已落库，返回 500 会让
// 运营重试并困惑；但也不能静默，WARN 里带完整信息）。
func (h *VerificationAdminHandler) handleAdminUnbindVerification(w http.ResponseWriter, r *http.Request) {
	adminID, err := h.adminID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	userID, err := verificationAdminUserID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body verificationAdminUnbindRequest
	if derr := httpx.DecodeJSON(w, r, &body, maxVerificationUnbindBodyLimit); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	res, err := h.svc.Unbind(r.Context(), userID, body.Reason)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	h.auditUnbind(r, adminID, res)
	httpx.NoContent(w)
}

// ── 审计 ────────────────────────────────────────────────────────────────

// auditUnbind 写一条解绑审计。
//
// 说明里**只有脱敏姓名与原因**：姓名来自 `MaskRealName`，原因由管理员填写、
// 长度受限；`RecordAdminAction` 的实现会在落库前再过一遍 `audit.Redact`。
func (h *VerificationAdminHandler) auditUnbind(r *http.Request, adminID uint64, res *VerificationUnbindResult) {
	if res == nil {
		return
	}
	detail := "解绑实名认证"
	if res.RealNameMasked != "" {
		detail += "；姓名：" + res.RealNameMasked
	}
	detail += "；原因：" + res.Reason
	err := h.auditor.RecordAdminAction(r.Context(), &AdminActionEvent{
		Action:     actionVerificationUnbind,
		ActorID:    adminID,
		TargetType: "identity_user",
		TargetID:   res.UserID,
		Detail:     detail,
		At:         res.UnboundAt,
	})
	if err != nil {
		// 业务结果已经生效（状态已回落到未认证）。这里是**可观测性降级**，
		// 不是功能故障：记 WARN 让运维介入，但不推翻已经发生的事实。
		warnAuditFailure(r.Context(), "实名解绑审计写入失败", adminID, res.UserID, err)
	}
}

// ── 身份与错误映射 ──────────────────────────────────────────────────────

// adminID 返回管理端当前管理员 ID。
//
// 与 `Handler.requireAdmin` 同语义（缺失 claims → 401；角色不符 → 403；
// 主体非法 → 403），额外要求 claims 存在——三个端点都必须能回答「谁做的」。
func (h *VerificationAdminHandler) adminID(ctx context.Context) (uint64, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return 0, errs.New(errs.CodeIDNUnauthenticated, detailMissingAuth)
	}
	if terr := authz.RequireType(c, authz.TypAdmin); terr != nil {
		return 0, terr
	}
	return subjectID(c)
}

// writeError 把服务层错误映射为 problem+json。
//
// 两个领域哨兵在这里收敛成形：
//   - 「未认证 / CAS 冲突」已经是 `IDN_CONFLICT`（409），由服务层直接给出；
//   - 其余（含会员不存在）委托 `Handler.writeError` 的口径，避免第二份映射表漂移。
func (h *VerificationAdminHandler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	switch {
	case errors.Is(err, ErrUserNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "会员不存在").WithCause(err))
	case errors.Is(err, ErrVerificationUnbindNotVerified):
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNConflict,
			"该会员未通过实名认证，无法解绑").WithCause(err))
	case errors.Is(err, ErrVerificationUnbindConflict):
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNConflict,
			"实名状态已被并发修改，请刷新后重试").WithCause(err))
	default:
		errs.WriteProblem(w, r, errs.From(err))
	}
}

// verificationAdminUserID 解析路径参数 `{user_id}`（正整数）。
func verificationAdminUserID(r *http.Request) (uint64, error) {
	return positiveUint64(chi.URLParam(r, pathParamUserID), pathParamUserID)
}

// ── 辅助 ────────────────────────────────────────────────────────────────

// verificationStatusDisplayLabel 把实名状态映射为**给人看的中文标签**。
//
// # 为什么它与 `verification_status` 不是同一个值
//
// `verification_status` 是机器可读的稳定枚举（none / pending / approved /
// rejected，与 `adminListIdentityVerifications` 同一套词汇，前端按它做筛选与
// 分支）；`verification_status_label` 是旧契约里给运营直接显示的文案，旧库
// `User::verificationStatusLabel()` 返回「未认证 / 待认证 / 已认证 / 认证失败」。
//
// 两个字段若返回同一个字符串，`_label` 就毫无意义——更糟的是，它会让「旧路径
// 与旧后端行为一致」这条迁移要求被**静默**破坏：从旧系统切过来的页面会把
// 「approved」当文案直接渲染。因此这里显式维护一张中文标签表，与旧库逐字一致。
//
// 未知状态返回「未知」而不是数字：数字会让前端把它当状态码再解析一次，
// 而 `verification_status` 已经把这个事实表达为 `unknown`。
func verificationStatusDisplayLabel(s VerificationStatus) string {
	switch s {
	case VerificationNone:
		return "未认证"
	case VerificationPending:
		return "待认证"
	case VerificationVerified:
		return "已认证"
	case VerificationFailed:
		return "认证失败"
	default:
		return "未知"
	}
}

// newVerificationAdminListDTO 映射列表行。
//
// 姓名与详情**同一口径**（`MaskRealName`）：旧库列表与详情都对 `real_name`
// 调 `AdminPrivacy::name()`，两处都脱敏。若列表直接回投影原值、详情才脱敏，
// 就会出现「列表比详情更宽松」的倒挂——管理员不需要在列表就能看到全名。
//
// 与旧库的**已知差异**（必须显式记录）：旧库 `AdminPrivacy::name` 是
// 「保留首字 + 其余全部 `*`」（王某某 → 王**），本实现用域内唯一的
// `MaskRealName`（首尾各留 1 字，王某某 → 王*某）。选择复用而不是新写一份：
// 同一份脱敏逻辑出现两处实现，迟早漂移成两种泄露强度。
func newVerificationAdminListDTO(v *VerificationSummary) verificationAdminListDTO {
	status := adminVerificationLabel(v.VerificationStatus)
	return verificationAdminListDTO{
		ID: idString(v.UserID),
		// 列表投影只有 phone_masked（掩码值），拿不到原手机号/邮箱，
		// 因此这里只判「展示名 == 实名」这一种；详情页三值齐全，判定更完整。
		DisplayName:             maskAdminDisplayName(v.DisplayName, v.RealName, nil, nil),
		PhoneMasked:             optText(v.PhoneMasked),
		RealName:                MaskRealName(v.RealName),
		VerificationStatus:      status,
		VerificationStatusLabel: verificationStatusDisplayLabel(v.VerificationStatus),
		VerificationMessage:     v.VerificationMessage,
		VerifiedAt:              optTimeValue(v.VerifiedAt),
		// 列表投影不读证件号（明文不存在，掩码在会话表），恒为 null。
		IDCardMasked: nil,
		CreatedAt:    timeValue(v.CreatedAt),
	}
}

// newVerificationAdminDetailDTO 映射详情。
//
// 姓名走 `MaskRealName`：详情页比列表页看到**更多**字段（公司、渠道会话 ID），
// 但姓名的脱敏强度不能因此降低——列表给的是投影里的展示值，详情给的是
// `identity_users.real_name` 原值，不掩码等于「详情比列表更宽松」。
func newVerificationAdminDetailDTO(d *VerificationAdminDetail) verificationAdminDetailDTO {
	u := d.User
	dto := verificationAdminDetailDTO{
		ID: idString(u.ID),
		// 详情页三值齐全（email / phone 原值都在 User 上），按旧库口径判定：
		// 展示名若等于实名 / 邮箱 / 手机号，套对应掩码。
		DisplayName:             maskAdminDisplayName(u.DisplayName, u.RealName, u.Email, u.Phone),
		PhoneMasked:             optText(u.PhoneMasked),
		RealName:                MaskRealName(u.RealName),
		IDCard:                  nil, // 密文不可逆，见文件头
		CompanyName:             optTextStr(u.Company),
		VerificationStatus:      adminVerificationLabel(u.VerificationStatus),
		VerificationStatusLabel: verificationStatusDisplayLabel(u.VerificationStatus),
		VerificationMessage:     u.VerificationMessage,
		CustomerType:            string(u.CustomerType),
		VerifiedAt:              optTimeValue(u.VerifiedAt),
		CreatedAt:               timeValue(u.CreatedAt),
		UpdatedAt:               timeValue(u.UpdatedAt),
	}
	if d.Session != nil {
		sessID := idString(d.Session.ID)
		dto.LatestSessionID = &sessID
		status := string(d.Session.Status)
		dto.LatestSessionStatus = &status
		dto.VerificationCertifyID = optText(d.Session.ProviderRef)
		if strings.TrimSpace(d.Session.IDNumberMasked) != "" {
			masked := d.Session.IDNumberMasked
			dto.IDCardMasked = &masked
		}
		// 会话里的公司名是提交时快照：会员资料被改空时仍能反映当时填的内容。
		if dto.CompanyName == nil && strings.TrimSpace(d.Session.CompanyName) != "" {
			company := d.Session.CompanyName
			dto.CompanyName = &company
		}
	}
	return dto
}

// optTextStr 把空字符串渲染为 null（非指针入参的版本）。
func optTextStr(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	v := s
	return &v
}
