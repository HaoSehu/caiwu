// admin_ops.go —— 管理端的两个缺口能力：会员服务实例列表、实名审核。
//
// # 为什么单独一个文件
//
// http.go 已经承载登录/自助资料/会员列表/详情/启停，再塞进「跨域服务列表」与
// 「实名审核状态机」会让该文件的职责边界（解析请求 → 调服务 → 写响应）
// 被两类新依赖淹没。这里只放：
//
//  1. 两个**消费方接口**（同一先例：UserDirectory / ProfileUpdater）：
//     `UserServiceLister` 与 `VerificationDirectory`；
//  2. 两个查询条件类型与两个脱敏行视图；
//  3. 四个管理端 handler 与它们的响应 DTO。
//
// # 实名审核的状态机为什么不在本层
//
// approve/reject 只是把「目标状态 + 说明」交给 `VerificationService.Transition`。
// 「只有 pending 可操作」「已认证是终态」「并发回调以当前状态为 CAS 条件」
// 全部由域服务与仓储 SQL 判定（levels.go / identityTransitionVerificationSQL）。
// 在 HTTP 层再写一遍 `if status != pending` 只会产生第二份会漂移的真源，
// 而且状态判定与写库不在同一个原子操作里，正是并发下会被穿透的写法。
//
// # 证件号为什么恒为 null
//
// `identity_users.id_card_encrypted` 是**密文**。本批次没有任何解密设施
// （平台层无 KMS/加解密实现），因此：
//   - 绝不把密文当「证件号」回显（LegacyEncrypted 的经典坑：密文形似 Base64，
//     前端会把它当身份证号展示，既不报错也不为空）；
//   - 也不试图从密文「推导」掩码——那仍然是泄露密文前缀。
//
// 所以 `id_card_masked` 字段保留形状但恒为 null，并在注释里写死原因。
// 后续接入解密后，只需要在这里把明文按「前 6 后 4」掩码，**不得**回明文。
package identity

import (
	"context"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/httpx"
)

// maxAdminOpBodyLimit 是审核接口请求体上限（一个说明字段）。
const maxAdminOpBodyLimit = 8 << 10

// maxRejectReasonRunes 对齐 identity_users.verification_message 的 VARCHAR(255)。
// 用 rune 而不是 byte：中文原因按字符计，否则 85 个汉字就会被误拒。
const maxRejectReasonRunes = maxVerificationMessage

// 审核结果的默认说明（请求体未提供时使用）。
const (
	defaultApproveMessage = "审核通过"
)

// 实名列表的状态查询参数（openapi `adminListIdentityVerifications`）。
const (
	verificationParamPending  = "pending"
	verificationParamApproved = "approved"
	verificationParamRejected = "rejected"
)

// 服务列表的状态查询参数（openapi `adminListUserServices`）。
//
// 取值与 catalog 域 `ServiceStatus` 逐字一致（provisioning / active /
// suspended / terminated / failed），外加派生值 `expired`（已过期未终止）。
// 不能写成 `pending`：同一实例在客户端服务列表显示 provisioning，
// 管理端显示 pending 会让客服以为是两种状态。
const (
	serviceParamProvisioning = "provisioning"
	serviceParamActive       = "active"
	serviceParamSuspended    = "suspended"
	serviceParamExpired      = "expired"
	serviceParamTerminated   = "terminated"
	serviceParamFailed       = "failed"
)

// UserServiceQuery 是「某会员的服务实例」查询条件。
//
// Status 为空表示不过滤；取值由 HTTP 层白名单归一，适配器不得再解释未知值。
type UserServiceQuery struct {
	Status string
	Limit  int32
	Offset int32
}

// UserServiceSummary 是服务实例的**管理端脱敏视图**。
//
// 刻意不含 provision_data / locked_pricing / renew_coupon_snapshot：
// 前者含加密凭据，后两者是计费内部结构，列表页都不需要。
// 跨域字段只保留 ID（ProductID）：catalog 域的数据由 catalog 侧查询给出，
// identity 不持有第二份「商品/上游」真源。
type UserServiceSummary struct {
	ID              uint64
	ProductID       uint64
	Name            string
	Domain          string
	BillingCycle    string
	AmountCents     int64
	Status          string
	ExpiresAt       *time.Time
	AutoRenew       bool
	SuspendedReason *string
	CreatedAt       *time.Time
}

// UserServiceLister 是「按会员列出服务实例」的消费方契约。
//
// 实现由 cmd/ 注入：数据来自 catalog 域（`catalog_services`），identity
// **不得**直接查 catalog 表。实现方要求：
//   - 真正应用 Status 过滤，做不到就报错，不得静默返回全集；
//   - total 与 items 使用**逐字相同**的 WHERE（否则分页会出现空尾页）；
//   - 不读取 provision_data（含加密凭据）。
type UserServiceLister interface {
	ListUserServices(ctx context.Context, userID uint64, q UserServiceQuery) ([]UserServiceSummary, int64, error)
}

// VerificationListQuery 是实名审核列表的查询条件。
//
// Status 为 nil 表示「全部已提交记录」（不含从未提交的 none）。
type VerificationListQuery struct {
	Status *VerificationStatus
	Limit  int32
	Offset int32
}

// VerificationSummary 是实名审核列表的**脱敏**行视图。
//
// 不含 account / email / phone / id_card_encrypted：审核列表只需要
// 「谁、叫什么、什么状态、什么时候提交」，账号与证件号都属额外泄露面。
// 展示用的手机号只取 phone_masked（已由迁移保证是脱敏列）。
type VerificationSummary struct {
	UserID              uint64
	DisplayName         string
	RealName            string
	PhoneMasked         *string
	VerificationStatus  VerificationStatus
	VerificationMessage string
	VerifiedAt          *time.Time
	CreatedAt           time.Time
}

// VerificationDirectory 是实名审核列表的读取能力。
//
// 与 `VerificationRepository`（域服务用的 CAS 写）分开：本接口只读列表，
// 由 cmd/adapter 用一条定点查询实现，不参与状态机的任何判定。
type VerificationDirectory interface {
	ListVerifications(ctx context.Context, q VerificationListQuery) ([]VerificationSummary, int64, error)
}

// AdminUserDetail 是管理端详情页需要的**额外**运营字段。
//
// 为什么不并入 `User`：`User` 的 25 列扫描由 `identityUserColumns` 与
// sqlc 生成行**逐字对齐**（identity_test.go 用反射钉死），加两列会让那条
// 契约与生成物漂移。这两列只在详情页用，单独一次定点读更清晰，也避免
// 登录路径多读它们。
//
// AdminNote 是运营备注（identity_users.admin_note）；
// PromotionAmbassadorID 是 marketing 域的推广大使档位（跨域只存 ID）。
type AdminUserDetail struct {
	AdminNote             *string
	PromotionAmbassadorID *uint64
}

// AdminUserDetailReader 是详情页补充字段的读取能力。
//
// 不存在时返回 `ErrUserNotFound`（由写错误路径映射为 404），不得返回零值
// 让「用户不存在」看起来像「没有备注」。
type AdminUserDetailReader interface {
	GetAdminUserDetail(ctx context.Context, userID uint64) (*AdminUserDetail, error)
}

// ── 管理端 handler ──────────────────────────────────────────────────────

// handleAdminListUserServices 处理 GET /admin/identity/users/{id}/services。
//
// 先确认会员存在：对不存在的会员返回空列表会让人误以为「这个用户没有服务」，
// 而不是「用户 ID 写错了」。
func (h *Handler) handleAdminListUserServices(w http.ResponseWriter, r *http.Request) {
	preq, ok := h.beginAdminList(w, r)
	if !ok {
		return
	}
	userID, userErr := pathID(r)
	if userErr != nil {
		h.writeError(w, r, userErr)
		return
	}
	// 存在性检查走域服务：它会过滤软删行，且错误已有 404 口径。
	if _, getErr := h.users.Get(r.Context(), userID); getErr != nil {
		h.writeError(w, r, getErr)
		return
	}

	q, err := parseUserServiceQuery(r, preq)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	rows, total, err := h.userServices.ListUserServices(r.Context(), userID, q)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	items := make([]adminUserServiceDTO, 0, len(rows))
	for i := range rows {
		items = append(items, newAdminUserServiceDTO(&rows[i]))
	}
	writeAdminListPage(w, r, preq, total, items)
}

// handleAdminListVerifications 处理 GET /admin/identity/verifications。
//
// 只列「提交过实名」的记录（status 1/2/3）。从未提交（0）的会员不属于审核
// 队列，混进来只会淹没真正待处理的条目。
func (h *Handler) handleAdminListVerifications(w http.ResponseWriter, r *http.Request) {
	preq, ok := h.beginAdminList(w, r)
	if !ok {
		return
	}
	q, err := parseVerificationListQuery(r, preq)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	rows, total, err := h.verificationDirectory.ListVerifications(r.Context(), q)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	items := make([]adminVerificationDTO, 0, len(rows))
	for i := range rows {
		items = append(items, newAdminVerificationDTO(&rows[i]))
	}
	writeAdminListPage(w, r, preq, total, items)
}

// handleAdminApproveVerification 处理 POST /admin/identity/verifications/{id}/approve。
//
// 路径里的 id 是**会员 ID**（实名状态挂在 identity_users 上，没有独立主键）。
// 状态迁移由域服务做 CAS：只有 pending 能进入 verified，重复审核返回 422。
func (h *Handler) handleAdminApproveVerification(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		h.writeError(w, r, err)
		return
	}
	userID, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body adminVerificationDecisionRequest
	if derr := decodeOptionalJSON(w, r, &body, maxAdminOpBodyLimit); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	msg, err := normalizeDecisionMessage(body.Message, defaultApproveMessage)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if err := h.verifications.Transition(r.Context(), userID, VerificationVerified, msg); err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// handleAdminRejectVerification 处理 POST /admin/identity/verifications/{id}/reject。
//
// 驳回**必须**给出原因：它会写进 verification_message 并展示给用户，
// 空原因等于让用户面对一个「被拒绝但不知道为什么」的状态。
func (h *Handler) handleAdminRejectVerification(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		h.writeError(w, r, err)
		return
	}
	userID, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body adminVerificationDecisionRequest
	if derr := decodeOptionalJSON(w, r, &body, maxAdminOpBodyLimit); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	msg, err := normalizeDecisionMessage(body.Message, "")
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if msg == "" {
		h.writeError(w, r, invalidField("message", "驳回必须填写原因"))
		return
	}
	if err := h.verifications.Transition(r.Context(), userID, VerificationFailed, msg); err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// ── 请求解析 ────────────────────────────────────────────────────────────

// adminVerificationDecisionRequest 是 approve / reject 的请求体。
//
// 两个端点共用：approve 可省略（落默认说明），reject 必填。
type adminVerificationDecisionRequest struct {
	Message string `json:"message,omitempty"`
}

// decodeOptionalJSON 在请求体为空时返回零值，其余情况按严格 JSON 解析。
//
// 为什么允许空体：审核通过没有必填字段，要求客户端为「通过」伪造一个空 JSON
// 只会制造无意义的契约噪声。`ContentLength == 0` 是 net/http 对
// `http.NoBody` 与无 body 请求的可靠标记；分块传输（-1）仍按严格解析，
// 客户端应显式发送 `{"message":"..."}` 或 `{}`。
func decodeOptionalJSON(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) error {
	if r.Body == nil || r.ContentLength == 0 {
		return nil
	}
	return httpx.DecodeJSON(w, r, dst, maxBytes)
}

// normalizeDecisionMessage 去空白并校验长度；空消息时返回 fallback。
func normalizeDecisionMessage(raw, fallback string) (string, error) {
	msg := strings.TrimSpace(raw)
	if msg == "" {
		return fallback, nil
	}
	if utf8.RuneCountInString(msg) > maxRejectReasonRunes {
		return "", invalidField("message", "长度超出上限")
	}
	return msg, nil
}

// parseVerificationListQuery 解析实名列表的 status 与分页。
//
// 白名单而不是透传：未知取值多半是前端拼错或新枚举未同步，静默当成
// 「不过滤」会把整个会员表当成审核队列返回。
func parseVerificationListQuery(r *http.Request, preq httpx.PageRequest) (VerificationListQuery, error) {
	q := VerificationListQuery{
		Limit:  clampToInt32(preq.PageSize),
		Offset: clampToInt32(preq.Offset()),
	}
	switch raw := strings.TrimSpace(r.URL.Query().Get("status")); raw {
	case "":
		// 不过滤：列出全部「提交过实名」的记录
	case verificationParamPending:
		s := VerificationPending
		q.Status = &s
	case verificationParamApproved:
		s := VerificationVerified
		q.Status = &s
	case verificationParamRejected:
		s := VerificationFailed
		q.Status = &s
	default:
		return VerificationListQuery{}, invalidField("status", "只支持 pending / approved / rejected")
	}
	return q, nil
}

// parseUserServiceQuery 解析服务列表的 status 与分页。
func parseUserServiceQuery(r *http.Request, preq httpx.PageRequest) (UserServiceQuery, error) {
	q := UserServiceQuery{
		Limit:  clampToInt32(preq.PageSize),
		Offset: clampToInt32(preq.Offset()),
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	switch status {
	case "", serviceParamProvisioning, serviceParamActive, serviceParamSuspended,
		serviceParamExpired, serviceParamTerminated, serviceParamFailed:
		q.Status = status
	default:
		return UserServiceQuery{}, invalidField("status",
			"只支持 provisioning / active / suspended / expired / terminated / failed")
	}
	return q, nil
}

// ── 响应 DTO 与映射 ─────────────────────────────────────────────────────

// adminUserServiceDTO 是管理端服务实例视图。
//
// 状态字符串按契约枚举收敛（pending/active/suspended/expired/terminated/failed），
// 与库里的 0..4 对应对照见 adapter 的映射函数。
type adminUserServiceDTO struct {
	ID              string  `json:"id"`
	ProductID       string  `json:"product_id"`
	Name            string  `json:"name"`
	Domain          string  `json:"domain"`
	BillingCycle    string  `json:"billing_cycle"`
	AmountCents     int64   `json:"amount_cents"`
	Status          string  `json:"status"`
	ExpiresAt       *string `json:"expires_at"`
	AutoRenew       bool    `json:"auto_renew"`
	SuspendedReason *string `json:"suspended_reason"`
	CreatedAt       *string `json:"created_at"`
}

// newAdminUserServiceDTO 映射服务行（金额保持整数分）。
func newAdminUserServiceDTO(s *UserServiceSummary) adminUserServiceDTO {
	return adminUserServiceDTO{
		ID:              idString(s.ID),
		ProductID:       idString(s.ProductID),
		Name:            s.Name,
		Domain:          s.Domain,
		BillingCycle:    s.BillingCycle,
		AmountCents:     s.AmountCents,
		Status:          s.Status,
		ExpiresAt:       optTimeValue(s.ExpiresAt),
		AutoRenew:       s.AutoRenew,
		SuspendedReason: optText(s.SuspendedReason),
		CreatedAt:       optTimeValue(s.CreatedAt),
	}
}

// adminVerificationDTO 是实名审核列表行。
//
// IDCardMasked 恒为 null（原因见文件头）：字段保留是为了让前端按同一形状
// 渲染，而不是在「字段不存在」与「值不可用」之间再做一次分支。
type adminVerificationDTO struct {
	ID                  string  `json:"id"`
	DisplayName         string  `json:"display_name"`
	PhoneMasked         *string `json:"phone_masked"`
	RealName            string  `json:"real_name"`
	VerificationStatus  string  `json:"verification_status"`
	VerificationMessage string  `json:"verification_message"`
	VerifiedAt          *string `json:"verified_at"`
	IDCardMasked        *string `json:"id_card_masked"`
	CreatedAt           string  `json:"created_at"`
}

// newAdminVerificationDTO 映射实名行。
func newAdminVerificationDTO(v *VerificationSummary) adminVerificationDTO {
	return adminVerificationDTO{
		ID:                  idString(v.UserID),
		DisplayName:         v.DisplayName,
		PhoneMasked:         optText(v.PhoneMasked),
		RealName:            v.RealName,
		VerificationStatus:  adminVerificationLabel(v.VerificationStatus),
		VerificationMessage: v.VerificationMessage,
		VerifiedAt:          optTimeValue(v.VerifiedAt),
		// 不返回任何证件号内容（密文不可逆，解密不在本批次）。
		IDCardMasked: nil,
		CreatedAt:    timeValue(v.CreatedAt),
	}
}

// adminVerificationLabel 把实名状态映射为审核列表的稳定字符串。
//
// 与会员视图的 verificationLabel 不同：审核语境用 approved/rejected
// （对齐 openapi `adminListIdentityVerifications` 的枚举），
// 两者不能混用，否则前端筛选会匹配不上。
func adminVerificationLabel(s VerificationStatus) string {
	switch s {
	case VerificationNone:
		return labelNone
	case VerificationPending:
		return verificationParamPending
	case VerificationVerified:
		return verificationParamApproved
	case VerificationFailed:
		return verificationParamRejected
	default:
		return labelUnknown
	}
}



// ── 实名概览（adminGetVerificationSummary）────────────────────────────

// VerificationStats 是管理端实名列表的头部计数。
//
// 五个计数对应 `identity_users.verification_status` 的取值（000014 建表）：
// 0 未认证 / 1 认证中 / 2 已认证 / 3 认证失败。
//
// 旧后台的 `unbound` 在本库里等价于 `verification_status = 0`
// ——**没有**独立的「未绑定」状态（旧 PHP 常量的 5 在库里不存在）。
//
// 命名用 Stats 而不是 Summary：`VerificationSummary` 已被「单条实名记录」
// 占用（见上方定义），同名会让读者以为是同一个东西。
type VerificationStats struct {
	Total    int64
	Verified int64
	Pending  int64
	Failed   int64
	Unbound  int64
}

// AdminVerificationStatsReader 是实名概览的只读能力。
type AdminVerificationStatsReader interface {
	VerificationStats(ctx context.Context) (VerificationStats, error)
}
