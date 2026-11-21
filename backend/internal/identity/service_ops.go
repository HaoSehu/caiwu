// service_ops.go —— 管理端「会员 × 服务」相关的六个补全端点。
//
// # 为什么要单独一个 Handler
//
// 这六个端点全部落在 `/admin/identity/users/{id}/...` 下，但其中四条的数据
// 归属别的域（服务实例、跟踪记录、履约证据链在 catalog/provisioning，
// 账户余额在 finance）。`HandlerDeps` 已经承载了登录 / 资料 / 审核等核心
// 能力，再往里塞六个跨域依赖会让「缺任一依赖即拒绝构造」的 fail-closed 规则
// 把整域启动绑死在最不稳定的几个投影上。
//
// 所以这里沿用 catalog.AdminExtraHandler / billing.AdminExtraHandler 的既有
// 先例：独立的 `ServiceOpsHandler`，由装配层在与 `Handler.MountAdmin` 并列的
// 位置追加挂载（路径不重叠，chi 不会冲突）。
//
// # 域隔离怎么守
//
// identity **不 import** catalog / provisioning / finance / billing。跨域能力
// 一律写成**消费方接口**（本文件上半部分），由 `cmd/adapter` 用只读/只写投影
// 实现。投影只读白名单列：
//   - 不读 `catalog_services.provision_data`（含加密凭据）
//   - 不读 `locked_pricing` / `renew_coupon_snapshot`（计费内部结构）
//   - 不读 `catalog_service_upstream_bindings.runtime_snapshot_json`（含凭据）
//
// # 六个端点与契约
//
//	PATCH /admin/identity/users/{id}/status                          adminUpdateUserStatus
//	GET   /admin/identity/users/{id}/finance_account                  adminGetUserFinanceAccount
//	POST  /admin/identity/users/{id}/services/{service_id}/transfers  adminTransferUserService
//	GET   /admin/identity/users/{id}/services/{service_id}/tracking_records
//	                                                                  adminListServiceTrackingRecords
//	POST  /admin/identity/users/{id}/services/{service_id}/tracking_records
//	                                                                  adminCreateServiceTrackingRecord
//	GET   /admin/identity/users/{id}/services/{service_id}/operation_logs
//	                                                                  adminListServiceOperationLogs
//
// # 路径参数名必须逐字是 `{service_id}`
//
// `cmd/spectest` 用 `method + " " + apiPrefix + path` 做**字符串精确比对**，
// 不做参数名归一化。写成 `{id}` 会让 spec 与运行期路由永远对不上。
// 因此这里新增 `servicePathID()` 而不是复用只读 `{id}` 的 `pathID()`。
package identity

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

const (
	// serviceOpsBodyLimit 是这组端点的请求体上限。
	//
	// 跟踪备注上限 4000 字符（UTF-8 最多 4 字节/字符 ≈ 16KB）+ 10 个附件 ID，
	// 取 64KB 留足余量，同时仍能挡住把大文件塞进 JSON 的误用。
	serviceOpsBodyLimit = 64 << 10

	// pathParamServiceID 是服务实例的路径参数名（必须与 spec 逐字一致）。
	pathParamServiceID = "service_id"

	// 服务操作日志与跟踪记录的分页默认值：与会员列表同口径（admin 20）。
	serviceOpsDefaultPageSize = 20

	// maxTrackingContentRunes 对齐 OpenAPI `adminCreateServiceTrackingRecord`
	// 的 `maxLength: 4000`。按 rune 计数：中文备注按字符算，否则 1300 个汉字
	// 就会被误拒。
	maxTrackingContentRunes = 4000

	// maxTrackingAttachments 对齐 OpenAPI 的 `maxItems: 10`。
	maxTrackingAttachments = 10

	// maxTransferReasonRunes / minTransferReasonRunes 对齐 OpenAPI 的
	// `minLength: 5 / maxLength: 500`。理由必填是业务硬要求：服务归属变更
	// 涉及资金归属与合同主体，没有理由的转移在审计上等于无据可查。
	maxTransferReasonRunes = 500
	minTransferReasonRunes = 5

	// maxStatusReasonRunes 对齐 OpenAPI `adminUpdateUserStatus` 的 `maxLength: 500`。
	maxStatusReasonRunes = 500
)

// 会员启用状态的查询/请求取值（与 `adminUpdateUserStatus` 的枚举一致）。
const (
	statusValueActive   = "active"
	statusValueDisabled = "disabled"
)

// 服务操作日志的状态与触发者枚举（OpenAPI `ServiceOperation`）。
const (
	operationStatusPending   = "pending"
	operationStatusRunning   = "running"
	operationStatusSucceeded = "succeeded"
	operationStatusFailed    = "failed"

	operationActorClient = "client"
	operationActorAdmin  = "admin"
	operationActorSystem = "system"
)

// ── 消费方接口（由 cmd/adapter 实现）──────────────────────────────────────

// ServiceOperationRow 是服务级操作日志的**行视图**。
//
// `FinishedAt` 当前恒为 nil：履约证据链只记录「尝试发生时刻」与结果，
// 没有独立的结束时刻列。契约里它是可选字段，返回 null 比伪造一个
// 与 StartedAt 相同的时间更诚实。
type ServiceOperationRow struct {
	ID         uint64
	Action     string
	Status     string
	Actor      string
	Message    *string
	StartedAt  *time.Time
	FinishedAt *time.Time
	CreatedAt  time.Time
}

// ServiceOperationLister 是「按服务列出操作日志」的消费方契约。
//
// `userID` 必须参与校验：路径是 `/users/{id}/services/{service_id}/...`，
// 服务不属于该会员时应按「不存在」返回（404），而不是把别人的服务日志
// 顺着错配的 URL 返回出去。
//
// 实现方要求：
//   - total 与 items 使用**逐字相同**的 WHERE（否则分页会出现空尾页）；
//   - 不读取任何含凭据的列（request_meta_json / response_meta_json 里可能有
//     上游实例标识，属运营内部数据，本端点不需要）。
type ServiceOperationLister interface {
	ListServiceOperations(ctx context.Context, userID, serviceID uint64,
		limit, offset int32) ([]ServiceOperationRow, int64, error)
}

// FinanceAccountSnapshot 是会员财务账户的只读快照。
//
// `LotsRemainingCents` 必须是**Σ 全部资金批次剩余**（含负数校准批次）：
// 用只含 `remaining_cents > 0` 的 FIFO 列表求和，带校准批次的账户会恒不等
// （finance.LotService.SumRemaining 的注释记录了这条口径）。
type FinanceAccountSnapshot struct {
	UserID             uint64
	Currency           string
	AvailableCents     int64
	FrozenCents        int64
	LotsRemainingCents int64
	Version            uint64
	// UpdatedAt 为 nil 表示账户行没有 updated_at（理论不可达：列有默认值）。
	UpdatedAt *time.Time
}

// FinanceAccountReader 是「读某会员现金账户」的消费方契约。
//
// 账户不存在返回 `ErrFinanceAccountNotFound`（映射 404），不得返回零值
// 账户——那会让「还没开户」看起来像「余额为 0」。
type FinanceAccountReader interface {
	GetUserFinanceAccount(ctx context.Context, userID uint64) (*FinanceAccountSnapshot, error)
}

// ServiceTrackingAttachment 是跟踪记录附件的对外形状。
//
// 与 OpenAPI `Attachment` 同形。历史数据（旧库 `images` 只有 `{url,name}`）
// 缺 `id` / `size_bytes` / `content_type`：读路径按「能用什么填什么」降级，
// 并在注释里写死哪几项是占位，绝不伪造可点开的 id。
type ServiceTrackingAttachment struct {
	ID          string
	URL         string
	Filename    string
	SizeBytes   int64
	ContentType string
}

// ServiceTrackingRow 是服务跟踪备注的行视图。
type ServiceTrackingRow struct {
	ID          uint64
	Content     string
	Author      string
	Attachments []ServiceTrackingAttachment
	CreatedAt   time.Time
}

// CreateTrackingInput 是新增跟踪备注的入参。
type CreateTrackingInput struct {
	ServiceID     uint64
	UserID        uint64
	Content       string
	AttachmentIDs []uint64
	OperatorID    uint64
	At            time.Time
}

// ServiceTrackingStore 是跟踪备注的读写契约。
//
// `userID` 必须参与校验（与 ServiceOperationLister 同理由）：服务不属于该
// 会员时应返回 `ErrServiceNotFound`（404），不得顺着错配的 URL 返回别人的记录。
//
// 写路径要求：`AttachmentIDs` 里**任何一个** ID 在 content_media_files 里
// 查不到都必须返回 `ErrAttachmentNotFound`，不得静默丢弃——静默丢弃会让运营
// 以为「图传上去了」。
type ServiceTrackingStore interface {
	ListTrackingRecords(ctx context.Context, userID, serviceID uint64,
		limit, offset int32) ([]ServiceTrackingRow, int64, error)
	CreateTrackingRecord(ctx context.Context, in CreateTrackingInput) (*ServiceTrackingRow, error)
}

// TransferServiceInput 是服务转移入参。
type TransferServiceInput struct {
	// FromUserID 是路径里的当前持有人；适配器必须在锁内复核它没有被改过。
	FromUserID   uint64
	ServiceID    uint64
	TargetUserID uint64
	Reason       string
	OperatorID   uint64
	At           time.Time
}

// ServiceTransferrer 是「改变服务持有人」的写契约。
//
// 实现方必须复刻旧库 `HandlesAdminUserServices::transferService` 的语义：
//  1. 事务内 `SELECT ... FOR UPDATE` 锁服务行；
//  2. 复核 `user_id` 仍是 FromUserID，否则返回 `ErrServiceOwnershipChanged`（409）；
//  3. 锁内复查该服务**没有**未结清账单（未支付，或已付但履约未完成），
//     否则返回 `ErrServiceUnsettledInvoices`（409）——否则新持有人查不到旧账单，
//     同一份服务会被重复收款；
//  4. `user_id` 改新主，`auto_renew` 置 0（新持有人不该在未同意的情况下被扣费）；
//  5. 审计与双方站内通知在同事务内写（strict）。
type ServiceTransferrer interface {
	TransferService(ctx context.Context, in TransferServiceInput) (*ServiceOperationRow, error)
}

// AdminActionEvent 是一条管理端操作审计（写 platform_activity_logs）。
type AdminActionEvent struct {
	Action     string
	ActorID    uint64
	TargetType string
	TargetID   uint64
	// Detail 是给人看的说明；实现方在写库前必须过 PII 脱敏
	// （platform/audit.Redact 的口径）。
	Detail string
	At     time.Time
}

// AdminActionAuditor 是管理端操作审计的写入能力。
type AdminActionAuditor interface {
	RecordAdminAction(ctx context.Context, e *AdminActionEvent) error
}

// ── 领域哨兵 ────────────────────────────────────────────────────────────

var (
	// ErrFinanceAccountNotFound 会员尚未开通现金账户。
	ErrFinanceAccountNotFound = errors.New("identity: 会员财务账户不存在")
	// ErrServiceNotFound 服务实例不存在（或不属于该会员）。
	ErrServiceNotFound = errors.New("identity: 服务实例不存在")
	// ErrServiceOwnershipChanged 服务归属已被并发变更。
	ErrServiceOwnershipChanged = errors.New("identity: 服务归属已被并发变更")
	// ErrServiceUnsettledInvoices 服务存在未结清账单，不允许转移。
	ErrServiceUnsettledInvoices = errors.New("identity: 服务存在未结清账单")
	// ErrAttachmentNotFound 附件 ID 不存在（错误文本带具体 ID）。
	ErrAttachmentNotFound = errors.New("identity: 附件不存在")
)

// ── Handler ─────────────────────────────────────────────────────────────

// ServiceOpsDeps 是补全端点的依赖集合。
//
// 全部字段必须非 nil：缺任一依赖都会让对应端点退化成 500 或静默返回空数据，
// 两类故障都比启动失败更难查。
type ServiceOpsDeps struct {
	// Base 提供 claims 解析、错误映射与会员详情（与 Handler 同一份口径）。
	Base *Handler
	// Operations 服务级操作日志（数据归 provisioning 证据链）。
	Operations ServiceOperationLister
	// Finance 会员现金账户（数据归 finance）。
	Finance FinanceAccountReader
	// Tracking 服务跟踪备注（数据归 catalog）。
	Tracking ServiceTrackingStore
	// Transfers 服务归属变更（写 catalog + 审计 + 通知）。
	Transfers ServiceTransferrer
	// Auditor 管理端操作审计（platform_activity_logs）。
	Auditor AdminActionAuditor
}

// ServiceOpsHandler 是六个补全端点的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewServiceOpsHandler 构造。
type ServiceOpsHandler struct {
	base       *Handler
	operations ServiceOperationLister
	finance    FinanceAccountReader
	tracking   ServiceTrackingStore
	transfers  ServiceTransferrer
	auditor    AdminActionAuditor
}

// NewServiceOpsHandler 构造处理器；任一依赖为 nil 即拒绝（fail-closed）。
func NewServiceOpsHandler(deps ServiceOpsDeps) (*ServiceOpsHandler, error) {
	switch {
	case deps.Base == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: ServiceOpsDeps.Base 不能为 nil（否则无法解析身份与映射错误）")
	case deps.Operations == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: ServiceOpsDeps.Operations 不能为 nil（否则服务操作日志无法取数）")
	case deps.Finance == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: ServiceOpsDeps.Finance 不能为 nil（否则财务账户无法取数）")
	case deps.Tracking == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: ServiceOpsDeps.Tracking 不能为 nil（否则跟踪备注无法读写）")
	case deps.Transfers == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: ServiceOpsDeps.Transfers 不能为 nil（否则服务转移无法执行）")
	case deps.Auditor == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: ServiceOpsDeps.Auditor 不能为 nil（状态变更必须留审计）")
	}
	return &ServiceOpsHandler{
		base:       deps.Base,
		operations: deps.Operations,
		finance:    deps.Finance,
		tracking:   deps.Tracking,
		transfers:  deps.Transfers,
		auditor:    deps.Auditor,
	}, nil
}

// MountAdminExtra 注册补全路由（装配层负责套 `requireAuth(admin)`）。
//
// **`{service_id}` 必须逐字保留**：spectest 按字符串精确比对路径。
func (h *ServiceOpsHandler) MountAdminExtra(r chi.Router) {
	r.Patch("/admin/identity/users/{id}/status", h.handleAdminUpdateUserStatus)
	r.Get("/admin/identity/users/{id}/finance_account", h.handleAdminGetUserFinanceAccount)
	r.Post("/admin/identity/users/{id}/services/{service_id}/transfers", h.handleAdminTransferUserService)
	r.Get("/admin/identity/users/{id}/services/{service_id}/tracking_records",
		h.handleAdminListServiceTrackingRecords)
	r.Post("/admin/identity/users/{id}/services/{service_id}/tracking_records",
		h.handleAdminCreateServiceTrackingRecord)
	r.Get("/admin/identity/users/{id}/services/{service_id}/operation_logs",
		h.handleAdminListServiceOperationLogs)
}

// ── handlers ────────────────────────────────────────────────────────────

// handleAdminUpdateUserStatus 处理 PATCH /admin/identity/users/{id}/status。
//
// 语义与既有的 `POST .../disable` / `POST .../enable` 一致（契约同时存在三条，
// 旧两条已标 `x-implemented: true`，**不得删除**——spectest 会因「spec 说 true
// 但无路由」失败）。区别只有两点：状态由请求体给出，`reason` 落审计。
//
// 顺序沿用服务层的硬要求：先落库、再吊销全部会话（由 `UserService.setStatus`
// 保证）。审计写在业务成功之后：它记录的是「已发生的事实」，写在之前会让
// 被结果否决的操作也留下痕迹。
func (h *ServiceOpsHandler) handleAdminUpdateUserStatus(w http.ResponseWriter, r *http.Request) {
	if err := h.base.requireAdmin(r.Context()); err != nil {
		h.writeError(w, r, err)
		return
	}
	adminID, err := h.adminID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	userID, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body adminUpdateUserStatusRequest
	if derr := httpx.DecodeJSON(w, r, &body, serviceOpsBodyLimit); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	status, reason, verr := parseUserStatusRequest(body)
	if verr != nil {
		h.writeError(w, r, verr)
		return
	}

	// 复用语域服务：禁用会吊销该会员全部会话（主体级水位），
	// 在 HTTP 层重写一遍状态机与吊销顺序必然漂移。
	var applyErr error
	switch status {
	case UserActive:
		applyErr = h.base.users.EnableUser(r.Context(), userID)
	case UserDisabled:
		applyErr = h.base.users.DisableUser(r.Context(), userID)
	default:
		// parseUserStatusRequest 已收敛枚举，这里只是让 switch 显式覆盖全部值。
		applyErr = invalidField("status", "只支持 active / disabled")
	}
	if applyErr != nil {
		h.writeError(w, r, applyErr)
		return
	}

	u, gerr := h.base.users.Get(r.Context(), userID)
	if gerr != nil {
		h.writeError(w, r, gerr)
		return
	}
	// 详情页运营字段（admin_note / promotion_ambassador_id）单独一次定点读，
	// 与 GET 详情的响应形状保持一致。
	detail, derr := h.base.userDetails.GetAdminUserDetail(r.Context(), userID)
	if derr != nil {
		h.writeError(w, r, derr)
		return
	}

	// 审计是**旁路**：状态已经落库并完成吊销，此时审计写失败若返回 500，
	// 运营会重试；重试是幂等的（setStatus 再写一次同值并再吊销一次），
	// 但用户会看到一次「失败」。沿用 `AuthSecurityAuditor` 的既有裁决：
	// 失败记 WARN 并如实告知运维，不改变业务结论（见下）。
	h.auditStatusChange(r, adminID, userID, status, reason)

	httpx.WriteJSON(w, http.StatusOK, newAdminUserDTOFromUser(u, detail))
}

// handleAdminGetUserFinanceAccount 处理 GET /admin/identity/users/{id}/finance_account。
//
// 先确认会员存在：对不存在的会员返回「账户未开户」会误导客服去开户，
// 而不是去核对用户 ID。
func (h *ServiceOpsHandler) handleAdminGetUserFinanceAccount(w http.ResponseWriter, r *http.Request) {
	if err := h.base.requireAdmin(r.Context()); err != nil {
		h.writeError(w, r, err)
		return
	}
	userID, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if _, gerr := h.base.users.Get(r.Context(), userID); gerr != nil {
		h.writeError(w, r, gerr)
		return
	}
	snap, ferr := h.finance.GetUserFinanceAccount(r.Context(), userID)
	if ferr != nil {
		h.writeError(w, r, ferr)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newFinanceAccountDTO(snap))
}

// handleAdminTransferUserService 处理
// POST /admin/identity/users/{id}/services/{service_id}/transfers。
//
// 契约是 202（异步受理），而旧库是**同步完成**后返回结果。这里选择
// 「同步完成后以 202 包装结果」：新库没有可承载「转移任务」的队列表，
// 伪造一个「已受理但永远不会完成」的任务状态更糟。响应体是完成了的
// ServiceOperation（status=succeeded），客户端据此刷新即可。
func (h *ServiceOpsHandler) handleAdminTransferUserService(w http.ResponseWriter, r *http.Request) {
	if err := h.base.requireAdmin(r.Context()); err != nil {
		h.writeError(w, r, err)
		return
	}
	adminID, err := h.adminID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	fromUserID, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	serviceID, err := servicePathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body adminTransferServiceRequest
	if derr := httpx.DecodeJSON(w, r, &body, serviceOpsBodyLimit); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	targetUserID, reason, verr := parseTransferRequest(body)
	if verr != nil {
		h.writeError(w, r, verr)
		return
	}
	if targetUserID == fromUserID {
		h.writeError(w, r, invalidField("target_user_id", "接收方与当前归属用户相同"))
		return
	}
	if _, gerr := h.base.users.Get(r.Context(), fromUserID); gerr != nil {
		h.writeError(w, r, gerr)
		return
	}
	// 接收方必须是**启用中**的会员：禁用账号仍可能被自动续费扣款，
	// 但不能承接新资产（旧库同口径）。
	target, terr := h.base.users.Get(r.Context(), targetUserID)
	if terr != nil {
		h.writeError(w, r, invalidField("target_user_id", "接收方会员不存在"))
		return
	}
	if target.Status != UserActive || target.IsDeleted() {
		h.writeError(w, r, invalidField("target_user_id", "接收方会员已被禁用"))
		return
	}

	op, xerr := h.transfers.TransferService(r.Context(), TransferServiceInput{
		FromUserID:   fromUserID,
		ServiceID:    serviceID,
		TargetUserID: targetUserID,
		Reason:       reason,
		OperatorID:   adminID,
		At:           time.Now(),
	})
	if xerr != nil {
		h.writeError(w, r, xerr)
		return
	}
	httpx.Accepted(w, newServiceOperationDTO(op))
}

// handleAdminListServiceTrackingRecords 处理
// GET /admin/identity/users/{id}/services/{service_id}/tracking_records。
func (h *ServiceOpsHandler) handleAdminListServiceTrackingRecords(w http.ResponseWriter, r *http.Request) {
	userID, preq, ok := h.beginServiceList(w, r)
	if !ok {
		return
	}
	serviceID, err := servicePathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	rows, total, lerr := h.tracking.ListTrackingRecords(r.Context(), userID, serviceID,
		clampToInt32(preq.PageSize), clampToInt32(preq.Offset()))
	if lerr != nil {
		h.writeError(w, r, lerr)
		return
	}
	items := make([]serviceTrackingRecordDTO, 0, len(rows))
	for i := range rows {
		items = append(items, newServiceTrackingRecordDTO(&rows[i]))
	}
	writeAdminListPage(w, r, preq, total, items)
}

// handleAdminCreateServiceTrackingRecord 处理
// POST /admin/identity/users/{id}/services/{service_id}/tracking_records。
func (h *ServiceOpsHandler) handleAdminCreateServiceTrackingRecord(w http.ResponseWriter, r *http.Request) {
	if err := h.base.requireAdmin(r.Context()); err != nil {
		h.writeError(w, r, err)
		return
	}
	adminID, err := h.adminID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	userID, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	serviceID, err := servicePathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body adminCreateTrackingRecordRequest
	if derr := httpx.DecodeJSON(w, r, &body, serviceOpsBodyLimit); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	content, attachmentIDs, verr := parseTrackingRequest(body)
	if verr != nil {
		h.writeError(w, r, verr)
		return
	}
	if _, gerr := h.base.users.Get(r.Context(), userID); gerr != nil {
		h.writeError(w, r, gerr)
		return
	}

	row, cerr := h.tracking.CreateTrackingRecord(r.Context(), CreateTrackingInput{
		ServiceID:     serviceID,
		UserID:        userID,
		Content:       content,
		AttachmentIDs: attachmentIDs,
		OperatorID:    adminID,
		At:            time.Now(),
	})
	if cerr != nil {
		h.writeError(w, r, cerr)
		return
	}
	location := "/api/v1/admin/identity/users/" + idString(userID) +
		"/services/" + idString(serviceID) + "/tracking_records/" + idString(row.ID)
	httpx.Created(w, location, newServiceTrackingRecordDTO(row))
}

// handleAdminListServiceOperationLogs 处理
// GET /admin/identity/users/{id}/services/{service_id}/operation_logs。
//
// 数据源是履约证据链（`provisioning_service_provision_attempts`）：它是全仓
// 唯一**已落地**的服务级操作留痕。管理端动作（建单、转移、状态变更）记在
// `platform_activity_logs`，二者尚未合并成统一时间线——这一点在响应里如实
// 呈现（只返回证据链），并在任务报告里列为契约债。
func (h *ServiceOpsHandler) handleAdminListServiceOperationLogs(w http.ResponseWriter, r *http.Request) {
	userID, preq, ok := h.beginServiceList(w, r)
	if !ok {
		return
	}
	serviceID, err := servicePathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	rows, total, lerr := h.operations.ListServiceOperations(r.Context(), userID, serviceID,
		clampToInt32(preq.PageSize), clampToInt32(preq.Offset()))
	if lerr != nil {
		h.writeError(w, r, lerr)
		return
	}
	items := make([]serviceOperationDTO, 0, len(rows))
	for i := range rows {
		items = append(items, newServiceOperationDTO(&rows[i]))
	}
	writeAdminListPage(w, r, preq, total, items)
}

// ── 解析与公共前置 ──────────────────────────────────────────────────────

// beginServiceList 是这组列表端点的公共前置：鉴权 + 会员 ID + 分页 + 存在性。
//
// 会员存在性检查对「跟踪备注」是必要的：对不存在的会员返回空列表会让人
// 误以为「这个没有备注」，而不是「用户 ID 写错了」。
// 返回的 userID 必须继续传给下游：服务级查询要按「该会员持有的服务」过滤，
// 否则错配的 URL 能读到别人的服务日志。
func (h *ServiceOpsHandler) beginServiceList(w http.ResponseWriter, r *http.Request) (uint64, httpx.PageRequest, bool) {
	if err := h.base.requireAdmin(r.Context()); err != nil {
		h.writeError(w, r, err)
		return 0, httpx.PageRequest{}, false
	}
	userID, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return 0, httpx.PageRequest{}, false
	}
	if _, gerr := h.base.users.Get(r.Context(), userID); gerr != nil {
		h.writeError(w, r, gerr)
		return 0, httpx.PageRequest{}, false
	}
	preq, perr := httpx.ParsePage(r, serviceOpsDefaultPageSize, nil)
	if perr != nil {
		h.writeError(w, r, perr)
		return 0, httpx.PageRequest{}, false
	}
	return userID, clampPage(preq), true
}

// adminID 读取当前管理员 ID（claims 主体）。
func (h *ServiceOpsHandler) adminID(ctx context.Context) (uint64, error) {
	c, err := h.base.claims(ctx)
	if err != nil {
		return 0, err
	}
	return subjectID(c)
}

// writeError 先处理本文件新增的领域哨兵，其余委托 base。
//
// 委托而不是复制：claims 缺失、角色不符、会员不存在等口径必须与全域一致，
// 复制一份映射表迟早漂移。
//
// 两个 409 都用 `IDN_CONFLICT` 而不是复用 422 或 finance 的并发码：
//   - 422 是「参数写错了，改参数重发」，而这里的参数完全正确，是对象状态不允许；
//   - 复用 finance 的 `FIN_CONCURRENT_MODIFIED` 会让客户端把「服务归属冲突」
//     归到财务问题上排查。
func (h *ServiceOpsHandler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrFinanceAccountNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "会员财务账户尚未开通").WithCause(err))
	case errors.Is(err, ErrServiceNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "服务实例不存在").WithCause(err))
	case errors.Is(err, ErrServiceOwnershipChanged):
		// 409：并发双提交时后到者必须刷新重试，不能静默覆盖先到者。
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNConflict,
			"服务归属已被其他操作变更，请刷新后重试").WithCause(err))
	case errors.Is(err, ErrServiceUnsettledInvoices):
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNConflict,
			"服务存在未结清账单，转移会造成重复收款，请先处理账单").WithCause(err))
	case errors.Is(err, ErrAttachmentNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed,
			"附件不存在或已删除").WithCause(err).
			WithFields(errs.FieldError{Field: "attachment_ids", Message: err.Error()}))
	default:
		h.base.writeError(w, r, err)
	}
}

// servicePathID 解析路径参数 `{service_id}`（正整数）。
func servicePathID(r *http.Request) (uint64, error) {
	return positiveUint64(chi.URLParam(r, pathParamServiceID), pathParamServiceID)
}

// parseUserStatusRequest 校验并归一 `adminUpdateUserStatus` 的请求体。
func parseUserStatusRequest(body adminUpdateUserStatusRequest) (UserStatus, string, error) {
	var status UserStatus
	switch strings.TrimSpace(body.Status) {
	case statusValueActive:
		status = UserActive
	case statusValueDisabled:
		status = UserDisabled
	default:
		return 0, "", invalidField("status", "只支持 active / disabled")
	}
	reason := ""
	if body.Reason != nil {
		reason = strings.TrimSpace(*body.Reason)
	}
	if utf8.RuneCountInString(reason) > maxStatusReasonRunes {
		return 0, "", invalidField("reason", "长度超出上限")
	}
	return status, reason, nil
}

// parseTransferRequest 校验 `adminTransferUserService` 的请求体。
func parseTransferRequest(body adminTransferServiceRequest) (uint64, string, error) {
	target, err := positiveUint64(body.TargetUserID, "target_user_id")
	if err != nil {
		return 0, "", err
	}
	reason := strings.TrimSpace(body.Reason)
	if n := utf8.RuneCountInString(reason); n < minTransferReasonRunes || n > maxTransferReasonRunes {
		return 0, "", invalidField("reason",
			"长度必须在 5..500 个字符之间（归属变更必须留原因）")
	}
	return target, reason, nil
}

// parseTrackingRequest 校验 `adminCreateServiceTrackingRecord` 的请求体。
func parseTrackingRequest(body adminCreateTrackingRecordRequest) (string, []uint64, error) {
	content := strings.TrimSpace(body.Content)
	if content == "" {
		return "", nil, invalidField("content", "不能为空")
	}
	if utf8.RuneCountInString(content) > maxTrackingContentRunes {
		return "", nil, invalidField("content", "长度超出上限")
	}
	if len(body.AttachmentIDs) > maxTrackingAttachments {
		return "", nil, invalidField("attachment_ids", "最多 10 个附件")
	}
	ids := make([]uint64, 0, len(body.AttachmentIDs))
	seen := make(map[uint64]struct{}, len(body.AttachmentIDs))
	for _, raw := range body.AttachmentIDs {
		id, err := positiveUint64(raw, "attachment_ids")
		if err != nil {
			return "", nil, err
		}
		// 去重但不静默：重复 ID 是调用方缺陷，静默去重会让「存了几个」无从解释。
		if _, dup := seen[id]; dup {
			return "", nil, invalidField("attachment_ids", "存在重复的附件 ID")
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return content, ids, nil
}

// auditStatusChange 写状态变更审计。
//
// 失败只记 WARN：状态已落库且会话已吊销，此时返回 500 会让运营重试并困惑；
// 而审计写入失败本身需要运维介入（DB 故障或迁移缺失），WARN 里带完整信息。
func (h *ServiceOpsHandler) auditStatusChange(r *http.Request, adminID, userID uint64,
	status UserStatus, reason string) {
	detail := "会员状态变更为 " + userStatusLabel(status)
	if reason != "" {
		detail += "；原因：" + reason
	}
	err := h.auditor.RecordAdminAction(r.Context(), &AdminActionEvent{
		Action:     "identity.user.status_changed",
		ActorID:    adminID,
		TargetType: "identity_user",
		TargetID:   userID,
		Detail:     detail,
		At:         time.Now(),
	})
	if err != nil {
		warnAuditFailure(r.Context(), "会员状态变更审计写入失败", adminID, userID, err)
	}
}

// warnAuditFailure 记一条「审计未落库」的告警。
//
// 用 Warn 而不是 Error：业务结果已经生效，这是**可观测性降级**而非功能故障；
// 但也不能静默——审计缺失的下一次事故里，「谁改的」会永久无法回溯。
// 日志里带 actor / target 与原始错误，便于运维定位是 DB 故障还是迁移缺失。
func warnAuditFailure(ctx context.Context, msg string, adminID, targetID uint64, err error) {
	slog.WarnContext(ctx, msg,
		slog.String("actor_type", "admin"),
		slog.Uint64("actor_id", adminID),
		slog.Uint64("target_id", targetID),
		slog.String("error", err.Error()))
}

// ── 请求体 ──────────────────────────────────────────────────────────────

// adminUpdateUserStatusRequest 是 PATCH .../status 的请求体。
type adminUpdateUserStatusRequest struct {
	Status string  `json:"status"`
	Reason *string `json:"reason,omitempty"`
}

// adminTransferServiceRequest 是 POST .../transfers 的请求体。
//
// `target_user_id` 用 string 接收：ID 对外恒为十进制字符串（API-DESIGN §1.1），
// 用 uint64 接收会让超过 2^53 的 ID 在前端已失真。
type adminTransferServiceRequest struct {
	TargetUserID string `json:"target_user_id"`
	Reason       string `json:"reason"`
}

// adminCreateTrackingRecordRequest 是 POST .../tracking_records 的请求体。
type adminCreateTrackingRecordRequest struct {
	Content       string   `json:"content"`
	AttachmentIDs []string `json:"attachment_ids,omitempty"`
}

// ── 响应 DTO ────────────────────────────────────────────────────────────
// financeAccountDTO 对齐 OpenAPI `FinanceAccount`。
//
// 金额全部是 int64 分（`Money` 是 INTEGER），不转字符串、不转 float。
type financeAccountDTO struct {
	UserID             string  `json:"user_id"`
	Currency           string  `json:"currency"`
	AvailableCents     int64   `json:"available_cents"`
	FrozenCents        int64   `json:"frozen_cents"`
	LotsRemainingCents int64   `json:"lots_remaining_cents"`
	Version            uint64  `json:"version"`
	UpdatedAt          *string `json:"updated_at"`
}

// newFinanceAccountDTO 映射账户快照。
func newFinanceAccountDTO(s *FinanceAccountSnapshot) financeAccountDTO {
	return financeAccountDTO{
		UserID:             idString(s.UserID),
		Currency:           s.Currency,
		AvailableCents:     s.AvailableCents,
		FrozenCents:        s.FrozenCents,
		LotsRemainingCents: s.LotsRemainingCents,
		Version:            s.Version,
		UpdatedAt:          optTimeValue(s.UpdatedAt),
	}
}

// serviceOperationDTO 对齐 OpenAPI `ServiceOperation`。
type serviceOperationDTO struct {
	ID         string  `json:"id"`
	Action     string  `json:"action"`
	Status     string  `json:"status"`
	Actor      string  `json:"actor"`
	Message    *string `json:"message"`
	StartedAt  *string `json:"started_at"`
	FinishedAt *string `json:"finished_at"`
	CreatedAt  string  `json:"created_at"`
}

// newServiceOperationDTO 映射操作日志行。
func newServiceOperationDTO(o *ServiceOperationRow) serviceOperationDTO {
	return serviceOperationDTO{
		ID:         idString(o.ID),
		Action:     o.Action,
		Status:     o.Status,
		Actor:      o.Actor,
		Message:    optText(o.Message),
		StartedAt:  optTimeValue(o.StartedAt),
		FinishedAt: optTimeValue(o.FinishedAt),
		CreatedAt:  timeValue(o.CreatedAt),
	}
}

// serviceTrackingRecordDTO 对齐 OpenAPI `ServiceTrackingRecord`。
type serviceTrackingRecordDTO struct {
	ID          string                         `json:"id"`
	Content     string                         `json:"content"`
	Author      string                         `json:"author"`
	Attachments []serviceTrackingAttachmentDTO `json:"attachments"`
	CreatedAt   string                         `json:"created_at"`
}

// serviceTrackingAttachmentDTO 对齐 OpenAPI `Attachment`。
type serviceTrackingAttachmentDTO struct {
	ID          string `json:"id"`
	URL         string `json:"url"`
	Filename    string `json:"filename"`
	SizeBytes   int64  `json:"size_bytes"`
	ContentType string `json:"content_type"`
}

// newServiceTrackingRecordDTO 映射跟踪备注行。
//
// Attachments 恒为非 nil 切片：`null` 与 `[]` 对前端是两种分支，
// 统一成 `[]` 省掉一次防御性判断。
func newServiceTrackingRecordDTO(t *ServiceTrackingRow) serviceTrackingRecordDTO {
	attachments := make([]serviceTrackingAttachmentDTO, 0, len(t.Attachments))
	for i := range t.Attachments {
		a := &t.Attachments[i]
		attachments = append(attachments, serviceTrackingAttachmentDTO{
			ID:          a.ID,
			URL:         a.URL,
			Filename:    a.Filename,
			SizeBytes:   a.SizeBytes,
			ContentType: a.ContentType,
		})
	}
	return serviceTrackingRecordDTO{
		ID:          idString(t.ID),
		Content:     t.Content,
		Author:      t.Author,
		Attachments: attachments,
		CreatedAt:   timeValue(t.CreatedAt),
	}
}
