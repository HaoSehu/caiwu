package sms

// 本文件是 sms 域第五批：**上游提审网关**的驱动抽象、状态落库决策与四条
// 提审/同步用例。
//
// # 覆盖端点（api/openapi.yaml）
//
//	POST /client/sms/signatures/{id}/submit   clientSubmitSmsSignature   202
//	POST /client/sms/signatures/{id}/sync     clientSyncSmsSignature     200 / 502
//	POST /client/sms/templates/{id}/submit    clientSubmitSmsTemplate    202
//	POST /client/sms/templates/{id}/sync      clientSyncSmsTemplate      200 / 502
//
// # 为什么需要一层驱动抽象
//
// `internal/sms` 此前**没有任何上游客户端**：
//
//   - `internal/upstream` 只服务供应商域（插件绑定 / 供应商 CRUD），
//     它连「短信」这个词都不认识；
//   - `internal/notification/delivery.go` 是站内/邮件投递队列，
//     与运营商审核是两条完全不同的链路。
//
// 直接 import 任何一方都会让 sms 域反向依赖别的业务域（违反域隔离硬规则），
// 而「复制一份 HTTP 客户端进 sms 域」会把鉴权、重试、超时这些基础设施
// 在域内再造一遍。因此这里只定义**驱动契约**（`SmsProviderClient`），
// 由装配层注入具体实现（本批不提供真实实现，见下）。
//
// # 未注入时必须显式拒绝，绝不伪造成功
//
// 这是本文件最重要的一条。提审端点的语义是「我把这份签名递交给运营商了」；
// 如果上游客户端缺失却返回 202，租户会以为已经提审，实际什么都没发生——
// 等到几天后问「为什么还在审核中」，才发现平台根本没送出去。
//
// 所以：`WriteDeps.Provider` 与 `WriteDeps.ProviderStates` 同时缺失时，
// 四条端点全部返回 **422 `SMS_CHANNEL_UNAVAILABLE`**，本地不做任何写入。
// 显式桩 `UnavailableProviderClient` 走同一个出口（测试同时覆盖两者）。
//
// 为什么是 422 而不是 501：`internal/platform/errs` 的码表没有 501 条目，
// 而本批边界不允许改 `platform/`（错误必须经 `errs.WriteProblem` 出口，
// 硬规则）。422 + 明确 detail 是当前能给出的最诚实状态码；协调者收口时
// 应在 `platform/errs` 登记 `SMS_PROVIDER_NOT_CONFIGURED`（501 或 503），
// 然后删除这条绕行（见 coordinatorTodo）。
//
// # 与旧实现的差异（migration 规则要求显式记录）
//
// 旧库 `SmsSignatureUpstreamService::requestReview` 在上游插件未启用时
// **安全降级**：本地仍置 pending，交给平台人工审核，接口返回成功。
// 本实现**不降级**，改为 422 拒绝。理由：
//
//  1. 契约的 submit 端点没有「平台人工审核」这个语义位——响应体就是
//     `SmsSignature`，`status=pending_review` 无法区分「等运营商」与
//     「等平台管理员」，租户无法判断该等多久；
//  2. 降级路径下「点了提交」与「什么都没发生」在客户端完全同形，
//     正是本批要消除的那类静默失败；
//  3. 平台人工审核仍可通过管理端 `adminApproveSmsSignature` 完成，
//     只是不再由 client 端的 submit 端点触发。
//
// 第二处差异：上游调用失败时旧实现会写 `provider_status=failed` 再抛 502；
// 本实现**不写库**（返回 502，本地状态原样）。原因：契约的
// `SmsSignature` / `SmsTemplate` 都不暴露 provider_status_text / reason，
// 写了也看不见；而「请求失败了但状态变了」会让重试逻辑分叉。
//
// 第三处差异：旧实现提审前先拉一遍上游列表做同名去重（「不重复提审」）。
// 本实现不预拉：本地状态机已经把「同一份签名第二次提交」挡成 409，
// 且重新提交时会带上已知的 `provider_sign_id` / `provider_template_id`
// 让上游走「修改」而不是「新建」。省掉的那次调用是同步端点的事。
//
// # 条数与金额
//
// 本文件不涉及任何计数：提审不扣条、不产生金额。`usage_count` 是展示列，
// 不在这里更新。

import (
	"context"
	"errors"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ─────────────────────────────────────────────────────────────
// 上游审核状态词表
// ─────────────────────────────────────────────────────────────

// ProviderStatus 是上游侧审核状态（`provider_status` 列）。
//
// 词表逐字取自 `db/migrations/000019_sms.up.sql` 的列注释：
//
//	sms_signatures.provider_status  pending / approved / rejected / deleted / failed
//	sms_templates.provider_status   （空）/ not_required / pending / approved / rejected / deleted / failed
//
// 模板多出 `not_required`（平台免审核模板）与空串（从未提交）。
// 两者都按「上游没有结论」处理：**不据此改动本地状态**。
type ProviderStatus string

const (
	// ProviderStatusPending 上游审核中。
	ProviderStatusPending ProviderStatus = "pending"
	// ProviderStatusApproved 上游通过。
	ProviderStatusApproved ProviderStatus = "approved"
	// ProviderStatusRejected 上游驳回。
	ProviderStatusRejected ProviderStatus = "rejected"
	// ProviderStatusDeleted 上游已删除。
	ProviderStatusDeleted ProviderStatus = "deleted"
	// ProviderStatusFailed 提交上游失败。
	ProviderStatusFailed ProviderStatus = "failed"
	// ProviderStatusNotRequired 无需运营商审核（仅模板）。
	ProviderStatusNotRequired ProviderStatus = "not_required"
)

// Valid 报告该值是否是词表登记过的取值。
//
// 未知值**不折叠**：原样落库（与 `SignatureStatus.Valid` 同一策略），
// 只是不据此推进本地状态——把脏数据猜成 approved 会直接放开发送。
func (s ProviderStatus) Valid() bool {
	switch s {
	case ProviderStatusPending, ProviderStatusApproved, ProviderStatusRejected,
		ProviderStatusDeleted, ProviderStatusFailed, ProviderStatusNotRequired:
		return true
	default:
		return false
	}
}

// ─────────────────────────────────────────────────────────────
// 驱动契约
// ─────────────────────────────────────────────────────────────

// ErrProviderNotConfigured 表示上游提审网关未接入。
//
// 它不是「暂时不可用」（可重试），而是「这个部署没有这项能力」：
// 调用方应把它映射成面向用户的明确拒绝，而不是当成 5xx 重试。
var ErrProviderNotConfigured = errors.New("sms: 上游提审网关未接入")

// ProviderSignatureRequest 是提交签名审核的入参。
//
// 字段集合刻意最小：只放上游驳回时**必须**用来复核的信息。
// `credentials` / 通道密钥 / 任何租户 PII 都不在此结构里——驱动实现
// 无从把它们带去上游。
type ProviderSignatureRequest struct {
	// SignatureID 本地签名主键（仅用于上游侧的去重键，不代表语义）。
	SignatureID uint64
	// Name 归一化后的签名（上游审核的展示名）。
	Name string
	// ChannelType 通道类型：personal / enterprise；空 = 未填写。
	ChannelType string
	// SignType 签名类型：app / website / other；空 = 未填写。
	SignType string
	// Remark 申请说明（即资质说明）。
	Remark string
	// RemoteID 已存在的上游签名 ID：非空表示「修改」而非「新建」。
	RemoteID string
}

// ProviderSignature 是上游侧的一条签名（提交结果与列表项同形）。
//
// 用一个类型同时表达两者，是为了让「提交返回的结论」与「同步匹配到的结论」
// 走**同一套**落库决策（`planSignatureRemote`）——两套决策迟早会在
// 「上游 approved 要不要清 reject_reason」这类细节上分叉。
type ProviderSignature struct {
	// RemoteID 上游签名 ID。
	RemoteID string
	// Name 上游展示名（用于同名兜底匹配）。
	Name string
	// Status 上游审核状态。
	Status ProviderStatus
	// StatusText 上游状态原文（直接展示给租户，≤32 字符）。
	StatusText string
	// Reason 上游驳回/失败原因原文。
	Reason string
}

// ProviderTemplateRequest 是提交模板审核的入参。
type ProviderTemplateRequest struct {
	TemplateID uint64
	// Name 模板名（上游展示名）。
	Name string
	// Scene 库的 scene 词表：verify / notify / marketing。
	Scene string
	// Content 模板正文（`{name}` 占位语法）。
	Content string
	// Remark 申请说明。
	Remark string
	// RemoteID 已存在的上游模板 ID：非空表示「修改」。
	RemoteID string
}

// ProviderTemplate 是上游侧的一条模板（提交结果与列表项同形）。
type ProviderTemplate struct {
	RemoteID   string
	Name       string
	Status     ProviderStatus
	StatusText string
	Reason     string
}

// SmsProviderClient 是上游短信提审网关的驱动契约。
//
// 实现方必须保证：
//   - 方法返回的错误**不得**包含凭据、完整手机号、完整邮箱（会进
//     problem 的 cause 与日志）；
//   - `Fetch*` 返回空切片（不是 nil）表示「上游没有记录」，与错误严格区分：
//     nil + error 是「拉不到」，空切片是「拉到了但没有」——两者的本地
//     处理完全不同（前者 502 不改本地，后者保持本地原样）。
type SmsProviderClient interface {
	// ProviderKey 是落进 `provider_key` 列的上游标识（如 mcloud）。
	ProviderKey() string
	// SubmitSignature 提交/修改一条签名审核。
	SubmitSignature(ctx context.Context, req ProviderSignatureRequest) (*ProviderSignature, error)
	// FetchSignatures 拉取上游签名全量列表。
	FetchSignatures(ctx context.Context) ([]ProviderSignature, error)
	// SubmitTemplate 提交/修改一条模板审核。
	SubmitTemplate(ctx context.Context, req ProviderTemplateRequest) (*ProviderTemplate, error)
	// FetchTemplates 拉取上游模板全量列表。
	FetchTemplates(ctx context.Context) ([]ProviderTemplate, error)
}

// UnavailableProviderClient 是**显式拒绝桩**。
//
// 所有能力都返回 `ErrProviderNotConfigured`；它存在的意义是让「本部署没有
// 上游网关」这件事在类型系统里可见（而不是靠一个 nil 字段让读者猜），
// 并让拒绝行为可以被直接单测。
//
// 装配层既可以不注入（服务内部按同一个桩处理），也可以显式注入
// `UnavailableProviderClient{}`——两条路径的错误出口完全相同。
type UnavailableProviderClient struct {
	// Reason 追加到 detail 后面的部署说明（如「SMS_PROVIDER 未配置」）。
	Reason string
}

// ProviderKey 返回空串：桩没有上游标识。
func (UnavailableProviderClient) ProviderKey() string { return "" }

// SubmitSignature 显式拒绝。
func (c UnavailableProviderClient) SubmitSignature(context.Context, ProviderSignatureRequest) (*ProviderSignature, error) {
	return nil, c.reject()
}

// FetchSignatures 显式拒绝。
func (c UnavailableProviderClient) FetchSignatures(context.Context) ([]ProviderSignature, error) {
	return nil, c.reject()
}

// SubmitTemplate 显式拒绝。
func (c UnavailableProviderClient) SubmitTemplate(context.Context, ProviderTemplateRequest) (*ProviderTemplate, error) {
	return nil, c.reject()
}

// FetchTemplates 显式拒绝。
func (c UnavailableProviderClient) FetchTemplates(context.Context) ([]ProviderTemplate, error) {
	return nil, c.reject()
}

func (c UnavailableProviderClient) reject() error {
	return &providerUnavailableError{reason: strings.TrimSpace(c.Reason)}
}

// providerUnavailableError 是「本部署没有上游网关」的具体错误。
//
// 用带 `reason` 的类型而不是 `fmt.Errorf("%w（%s）")`：后者只能靠解析错误
// 字符串把部署说明取回来（字符串解析在 reason 含括号时会错位），
// 而 handler 需要用 reason 拼出面向运维的 detail。
//
// `Is` 让它与 `ErrProviderNotConfigured` 同形，因此 `errors.Is` 判定
// 与 `errors.As` 取详情可以同时成立。
type providerUnavailableError struct {
	reason string
}

func (e *providerUnavailableError) Error() string {
	if e.reason == "" {
		return ErrProviderNotConfigured.Error()
	}
	return ErrProviderNotConfigured.Error() + "：" + e.reason
}

// Is 让 `errors.Is(err, ErrProviderNotConfigured)` 成立。
func (e *providerUnavailableError) Is(target error) bool {
	return target == ErrProviderNotConfigured
}

// ─────────────────────────────────────────────────────────────
// 提审状态：读取投影与写回载荷
// ─────────────────────────────────────────────────────────────

// SignatureProviderState 是提审/同步所需的签名投影。
//
// 比 `SignatureWriteRecord` 多三类列，它们是**本批新增**的理由：
//
//   - `reviewed_by`：管理员人工驳回后，上游的「通过」不得覆盖人工结论；
//   - `provider_status_text` / `provider_reason`：判断「有无变化」的输入，
//     少了它们每次同步都会写成「无变化」，租户点刷新看不到反馈。
type SignatureProviderState struct {
	ID                 uint64
	UserID             uint64
	Name               string
	NormalizedName     string
	Status             SignatureStatus
	ChannelType        string
	SignType           string
	Remark             string
	RejectReason       string
	ProviderKey        string
	ProviderSignID     string
	ProviderSignName   string
	ProviderStatus     ProviderStatus
	ProviderStatusText string
	ProviderReason     string
	IsDefault          bool
	ReviewedBy         *uint64
	ReviewedAt         *time.Time
	SubmittedAt        *time.Time
}

// TemplateProviderState 是提审/同步所需的模板投影。
type TemplateProviderState struct {
	ID                 uint64
	UserID             uint64
	Name               string
	Scene              string
	Content            string
	Remark             string
	Status             SignatureStatus
	RejectReason       string
	ProviderKey        string
	ProviderTemplateID string
	ProviderStatus     ProviderStatus
	ProviderStatusText string
	ProviderReason     string
	ReviewedBy         *uint64
	ReviewedAt         *time.Time
	// SubmittedAt 最近一次提交审核时间（同步时用于「有无变化」判定的日志口径；
	// 同步本身不改它——见 planTemplateRemote）。
	SubmittedAt *time.Time
}

// SignatureProviderWrite 是一次提审状态写回的**完整**载荷。
//
// 所有 provider_* 列都无条件写（值由决策函数算好）。条件性字段用指针
// 表达「不改」：nil = 保留原值，非 nil = 覆盖（指向空串即清空）。
type SignatureProviderWrite struct {
	ProviderKey        string
	ProviderSignID     string
	ProviderSignName   string
	ProviderStatus     ProviderStatus
	ProviderStatusText string
	ProviderReason     string
	// SubmittedAt nil = 不更新（同步时）；非 nil = 本次提交时刻。
	SubmittedAt *time.Time
	// SyncedAt 本次同步时刻（必填）。
	SyncedAt time.Time
	// Status nil = 不改本地状态。
	Status *SignatureStatus
	// RejectReason nil = 不改；指向空串 = 清空。
	RejectReason *string
	// ResetIsDefault 为真时把 `is_default` 置 0（上游驳回/删除后不能再当默认）。
	ResetIsDefault bool
	// ClearReviewedBy 为真时把 `reviewed_by` 置 NULL（上游结论取代人工结论）。
	ClearReviewedBy bool
	// ReviewedAt nil = 不改。
	ReviewedAt *time.Time
}

// TemplateProviderWrite 是模板版的写回载荷（无 is_default）。
type TemplateProviderWrite struct {
	ProviderKey        string
	ProviderTemplateID string
	ProviderStatus     ProviderStatus
	ProviderStatusText string
	ProviderReason     string
	SubmittedAt        *time.Time
	SyncedAt           time.Time
	Status             *SignatureStatus
	RejectReason       *string
	ClearReviewedBy    bool
	ReviewedAt         *time.Time
}

// ProviderStateRepository 是提审状态读写的持久化契约。
//
// 与 `SignatureWriteRepository` / `TemplateWriteRepository` 分开实现
// （`cmd/adapter/sms_provider.go`），理由与第四批的 `ClientWriteGuards`
// 相同：往已发布的接口上加方法会强制前批适配器同步长出实现，
// 两批改动耦合在一起，回滚任何一批都要动另一批。
//
// 错误语义：
//   - 无行（不存在或不属于该租户）→ `ErrWriteNotFound`（handler 映射 404）；
//   - CAS 失败（RowsAffected=0）→ `ErrWriteConflict`（409）；
//   - 其余驱动错误原样冒泡（500）。
type ProviderStateRepository interface {
	GetSignatureProviderState(ctx context.Context, userID, id uint64) (*SignatureProviderState, error)
	SaveSignatureProviderState(ctx context.Context, userID, id uint64,
		expected SignatureStatus, next SignatureProviderWrite) error
	GetTemplateProviderState(ctx context.Context, userID, id uint64) (*TemplateProviderState, error)
	SaveTemplateProviderState(ctx context.Context, userID, id uint64,
		expected SignatureStatus, next TemplateProviderWrite) error
	// ListPendingSignatureStates 列出**待同步**的签名（跨租户，管理端批量用）。
	//
	// 「待同步」= 状态为 pending（还在等上游审核结果）。approved/rejected 是
	// 终态，再同步不会改变任何东西，把它们也扫一遍只是浪费上游调用配额。
	ListPendingSignatureStates(ctx context.Context, limit int) ([]SignatureProviderState, error)
	// ListPendingTemplateStates 同上，针对模板。
	ListPendingTemplateStates(ctx context.Context, limit int) ([]TemplateProviderState, error)
}

// BatchSyncResult 是批量同步的结果。
//
// `Configured=false` 表示上游客户端未装配（未配置短信插件）——此时**不报错**，
// 而是如实告诉前端「没配置」，因为「没接上游」与「同步失败」是两回事。
type BatchSyncResult struct {
	Configured bool
	Checked    int
	Updated    int
}

// ─────────────────────────────────────────────────────────────
// 能力装配（fail-closed）
// ─────────────────────────────────────────────────────────────

// providerNotConfigured 是「本部署没有上游网关」的对外错误。
//
// 用 `SMS_CHANNEL_UNAVAILABLE`（422）：errs 码表里没有 501/503 条目，
// 而本批不得改 platform/。detail 必须说清「没接入」而不是「无可用通道」，
// 否则排障会去查通道路由表（那里其实是正常的）。
func providerNotConfigured() error {
	return errs.New(errs.CodeSMSChannelUnavailable,
		"上游短信提审网关未接入（本部署未配置 Provider 客户端），签名/模板提审与同步暂不可用；本地数据未做任何修改")
}

// providerCapability 返回「客户端 + 状态仓储」，缺失时 fail-closed。
//
// 三种情形：
//   - 两者都缺：未接入 → 422（不写库、不伪造成功）；
//   - 只给一个：装配错误 → 500（必须在启动或首个请求时暴露，不能降级）；
//   - 都给了：正常。
func (s *WriteService) providerCapability() (SmsProviderClient, ProviderStateRepository, error) {
	switch {
	case s == nil || (s.provider == nil && s.providerStates == nil):
		return nil, nil, providerNotConfigured()
	case s.provider == nil || s.providerStates == nil:
		return nil, nil, errs.New(errs.CodePLTInternal,
			"sms: 上游提审能力半配（WriteDeps.Provider 与 WriteDeps.ProviderStates 必须同时提供或同时省略）")
	}
	return s.provider, s.providerStates, nil
}

// providerUpstreamFailure 把驱动错误归一为「上游调用失败」。
//
// 显式拒绝（`ErrProviderNotConfigured`）原样保留：它是 422，不是 502。
// 其余一律包成 502 —— 上游超时/500/协议不符都属于「网关那边的问题」，
// 不是本服务的内部错误，用 500 会把排障方向指向自己。
func providerUpstreamFailure(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrProviderNotConfigured) {
		return err
	}
	return &providerUpstreamError{cause: err}
}

// providerUpstreamError 是「上游网关调用失败」的错误载体。
//
// 不把原始错误文本放进 detail：驱动错误里可能带上游返回的原文
// （甚至凭据回显）。原文只进 cause（日志），响应只说「上游不可达」。
type providerUpstreamError struct {
	cause error
}

func (e *providerUpstreamError) Error() string {
	return "sms: 上游提审网关调用失败: " + e.cause.Error()
}

// Unwrap 暴露原因，供 errors.Is / 日志取用（不对外输出）。
func (e *providerUpstreamError) Unwrap() error { return e.cause }

// ─────────────────────────────────────────────────────────────
// 决策（纯函数）：把上游结论落到本地
// ─────────────────────────────────────────────────────────────

// providerStatusAction 是「上游结论 → 本地状态动作」的判定结果。
//
// 签名与模板同构（模板没有 is_default，忽略该字段即可），因此共用一份判定：
// 两份实现迟早会在「人工驳回要不要被上游覆盖」这类细节上分叉。
type providerStatusAction struct {
	Status          *SignatureStatus
	RejectReason    *string
	ResetIsDefault  bool
	ClearReviewedBy bool
	ReviewedAt      *time.Time
}

// decideProviderStatus 计算本地状态动作。
//
// 规则逐条对应旧库 `applyUpstreamSign` / `applyUpstreamTemplate`：
//
//  1. **offline 是终态**：只补上游信息，绝不把本地改回可发送。
//  2. **人工驳回优先**：本地 rejected 且 reviewed_by 非空 = 管理员手工驳回，
//     上游的 approved 不覆盖（否则管理员驳回一次、下次同步又放回可用集合）。
//  3. **上游 pending / 空 / not_required / 未知**：不改本地状态。
//     上游仍待审而本地已 approved，说明本地结论更新，不回退。
//  4. 上游 rejected → 本地 rejected，原因取上游（空则给默认文案）。
//  5. 上游 deleted → 本地 offline，原因固定文案。
//
// subject 是「签名」或「模板」，只用于默认文案（「上游审核未通过」与
// 「上游已删除该签名」这类句子）。它由调用方的**字面量**给出，不来自请求。
func decideProviderStatus(
	curStatus SignatureStatus,
	curReviewerID *uint64,
	curReviewedAt *time.Time,
	remote ProviderStatus,
	reason string,
	subject string,
	now time.Time,
) providerStatusAction {
	var act providerStatusAction
	if curStatus == SignatureOffline {
		return act
	}
	switch remote {
	case ProviderStatusApproved:
		if curStatus == SignatureRejected && curReviewerID != nil {
			// 人工驳回结论优先。
			return act
		}
		approved := SignatureApproved
		empty := ""
		reviewedAt := now
		if curReviewedAt != nil {
			reviewedAt = *curReviewedAt
		}
		act.Status = &approved
		act.RejectReason = &empty
		act.ClearReviewedBy = true
		act.ReviewedAt = &reviewedAt
	case ProviderStatusRejected:
		rejected := SignatureRejected
		text := providerClip(reason, 500)
		if text == "" {
			text = "上游审核未通过"
		}
		act.Status = &rejected
		act.RejectReason = &text
		act.ResetIsDefault = true
	case ProviderStatusDeleted:
		offline := SignatureOffline
		text := "上游已删除该" + subject
		act.Status = &offline
		act.RejectReason = &text
		act.ResetIsDefault = true
	default:
		// pending / failed / not_required / 空 / 未知：不动本地状态。
	}
	return act
}

// planSignatureRemote 计算签名的写回载荷。
//
// submit 为真（提交审核）时：写 `provider_submitted_at`，且本地状态**至少**
// 推进到 pending；若上游**即时**给出结论（approved / rejected / deleted），
// 以该结论为最终状态——一次 CAS 写完，不再补第二次 UPDATE。
//
// # 为什么「提交 + 即时通过」能一次写 approved（而不违反状态机）
//
// `signatureTransitions` 描述的是**本地动作**允许的迁移；上游结论是外部事实，
// 不是本地动作。执行前已用 `allowSignatureTransition(…, "submit", cur.Status)`
// 校验过「当前状态允许提交」（draft / rejected），因此一次写到 approved 的
// 语义是「提交后被上游立即审核通过」，而不是「绕过审核直接通过」。
//
// 拆成两次写（先 pending 再 approved）的唯一效果是多一个失败点：第二次写
// 失败会留下「本地 pending、上游 approved」，与一次写成功的可解释性相同
// 却多了一次写库。旧库用两次写是因为它在两次写之间还会刷新模型；
// 这里不需要。
//
// submit 为假（同步）时不改本地状态，除非上游结论要求（见 decideProviderStatus）。
func planSignatureRemote(
	cur *SignatureProviderState,
	remote *ProviderSignature,
	providerKey string,
	submit bool,
	now time.Time,
) SignatureProviderWrite {
	next := SignatureProviderWrite{
		ProviderKey:        providerKeyOf(cur.ProviderKey, providerKey),
		ProviderSignID:     strings.TrimSpace(remote.RemoteID),
		ProviderSignName:   providerClip(remote.Name, 64),
		ProviderStatus:     normalizeProviderStatus(remote.Status),
		ProviderStatusText: providerClip(remote.StatusText, 32),
		SyncedAt:           now,
	}
	if next.ProviderSignID == "" {
		next.ProviderSignID = cur.ProviderSignID
	}
	if next.ProviderSignName == "" {
		next.ProviderSignName = cur.ProviderSignName
	}
	if next.ProviderStatus == ProviderStatusRejected {
		next.ProviderReason = providerClip(remote.Reason, 500)
	}
	if submit {
		stamp := now
		next.SubmittedAt = &stamp
		pending := SignaturePending
		next.Status = &pending
		empty := ""
		next.RejectReason = &empty
	}
	act := decideProviderStatus(cur.Status, cur.ReviewedBy, cur.ReviewedAt,
		remote.Status, remote.Reason, "签名", now)
	// 上游结论覆盖 submit 的默认 pending：上游即时驳回/删除时停在 pending
	// 等于等一个永远不会来的平台审核。
	if act.Status != nil {
		next.Status = act.Status
		next.RejectReason = act.RejectReason
		next.ClearReviewedBy = act.ClearReviewedBy
		next.ReviewedAt = act.ReviewedAt
		next.ResetIsDefault = act.ResetIsDefault
	}
	return next
}

// planTemplateRemote 是模板版（无 is_default；语义与 planSignatureRemote 一致）。
func planTemplateRemote(
	cur *TemplateProviderState,
	remote *ProviderTemplate,
	providerKey string,
	submit bool,
	now time.Time,
) TemplateProviderWrite {
	next := TemplateProviderWrite{
		ProviderKey:        providerKeyOf(cur.ProviderKey, providerKey),
		ProviderTemplateID: strings.TrimSpace(remote.RemoteID),
		ProviderStatus:     normalizeProviderStatus(remote.Status),
		ProviderStatusText: providerClip(remote.StatusText, 32),
		SyncedAt:           now,
	}
	if next.ProviderTemplateID == "" {
		next.ProviderTemplateID = cur.ProviderTemplateID
	}
	if next.ProviderStatus == ProviderStatusRejected {
		next.ProviderReason = providerClip(remote.Reason, 500)
	}
	if submit {
		stamp := now
		next.SubmittedAt = &stamp
		pending := SignaturePending
		next.Status = &pending
		empty := ""
		next.RejectReason = &empty
	}
	act := decideProviderStatus(cur.Status, cur.ReviewedBy, cur.ReviewedAt,
		remote.Status, remote.Reason, "模板", now)
	if act.Status != nil {
		next.Status = act.Status
		next.RejectReason = act.RejectReason
		next.ClearReviewedBy = act.ClearReviewedBy
		next.ReviewedAt = act.ReviewedAt
	}
	return next
}

// signatureProviderWriteDiffers 报告写回载荷是否会真正改动数据。
//
// `ProviderSyncedAt` 刻意不参与比较：每次都写新时刻，把它算进去会让
// 「上游结论没变」的同步也写库，`provider_synced_at` 就变成全表刷新，
// 「更新 N 条」永远等于「检查 N 条」——那是旧库注释里明确反对的做法。
func signatureProviderWriteDiffers(cur *SignatureProviderState, next *SignatureProviderWrite) bool {
	if cur.ProviderKey != next.ProviderKey ||
		cur.ProviderSignID != next.ProviderSignID ||
		cur.ProviderSignName != next.ProviderSignName ||
		cur.ProviderStatus != next.ProviderStatus ||
		cur.ProviderStatusText != next.ProviderStatusText ||
		cur.ProviderReason != next.ProviderReason {
		return true
	}
	if next.SubmittedAt != nil && !sameTime(cur.SubmittedAt, next.SubmittedAt) {
		return true
	}
	if next.Status != nil && *next.Status != cur.Status {
		return true
	}
	if next.RejectReason != nil && *next.RejectReason != cur.RejectReason {
		return true
	}
	if next.ResetIsDefault && cur.IsDefault {
		return true
	}
	if next.ClearReviewedBy && cur.ReviewedBy != nil {
		return true
	}
	if next.ReviewedAt != nil && !sameTime(cur.ReviewedAt, next.ReviewedAt) {
		return true
	}
	return false
}

// templateProviderWriteDiffers 是模板版。
func templateProviderWriteDiffers(cur *TemplateProviderState, next *TemplateProviderWrite) bool {
	if cur.ProviderKey != next.ProviderKey ||
		cur.ProviderTemplateID != next.ProviderTemplateID ||
		cur.ProviderStatus != next.ProviderStatus ||
		cur.ProviderStatusText != next.ProviderStatusText ||
		cur.ProviderReason != next.ProviderReason {
		return true
	}
	if next.SubmittedAt != nil && !sameTime(cur.SubmittedAt, next.SubmittedAt) {
		return true
	}
	if next.Status != nil && *next.Status != cur.Status {
		return true
	}
	if next.RejectReason != nil && *next.RejectReason != cur.RejectReason {
		return true
	}
	if next.ClearReviewedBy && cur.ReviewedBy != nil {
		return true
	}
	if next.ReviewedAt != nil && !sameTime(cur.ReviewedAt, next.ReviewedAt) {
		return true
	}
	return false
}

// matchProviderSignature 在上游列表里找本地签名对应的那一条。
//
// 顺序：上游 ID 优先、归一化名称兜底（与旧库 `matchUpstreamSign` 一致）。
// 名称兜底存在的理由：首次提审时本地还没有 `provider_sign_id`，
// 若上游其实已经有同名记录（上一次提交成功但本地写回失败），
// 按 ID 匹配会永远找不到，同步就成了空转。
func matchProviderSignature(cur *SignatureProviderState, list []ProviderSignature) *ProviderSignature {
	remoteID := strings.TrimSpace(cur.ProviderSignID)
	if remoteID != "" {
		for i := range list {
			if strings.TrimSpace(list[i].RemoteID) == remoteID {
				return &list[i]
			}
		}
	}
	name := NormalizeSignatureName(cur.NormalizedName)
	if name == "" {
		return nil
	}
	for i := range list {
		if NormalizeSignatureName(list[i].Name) == name {
			return &list[i]
		}
	}
	return nil
}

// matchProviderTemplate 在上游列表里找本地模板对应的那一条。
func matchProviderTemplate(cur *TemplateProviderState, list []ProviderTemplate) *ProviderTemplate {
	remoteID := strings.TrimSpace(cur.ProviderTemplateID)
	if remoteID != "" {
		for i := range list {
			if strings.TrimSpace(list[i].RemoteID) == remoteID {
				return &list[i]
			}
		}
	}
	name := strings.TrimSpace(cur.Name)
	if name == "" {
		return nil
	}
	for i := range list {
		if strings.TrimSpace(list[i].Name) == name {
			return &list[i]
		}
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 小工具
// ─────────────────────────────────────────────────────────────

// providerKeyOf 选取要落库的 provider_key：已有值优先（不因换实现而漂移）。
func providerKeyOf(current, configured string) string {
	if v := strings.TrimSpace(current); v != "" {
		return v
	}
	return providerClip(configured, 64)
}

// normalizeProviderStatus 归一上游状态：空串按 pending（旧库同口径）。
//
// 未知值**原样保留**（不折叠成合法值）：`provider_status` 是排障线索，
// 把它改成 approved/pending 会让「上游到底回了什么」不可查。
func normalizeProviderStatus(s ProviderStatus) ProviderStatus {
	trimmed := ProviderStatus(strings.ToLower(strings.TrimSpace(string(s))))
	if trimmed == "" {
		return ProviderStatusPending
	}
	return trimmed
}

// providerClip 去空白并按**字符数**截断（库列宽是字符数，不是字节数）。
func providerClip(raw string, limit int) string {
	s := strings.TrimSpace(raw)
	if limit <= 0 {
		return ""
	}
	if r := []rune(s); len(r) > limit {
		return string(r[:limit])
	}
	return s
}

// sameTime 比较两个可空时刻（秒级精度即可：DATETIME(3) 的毫秒差不算变化）。
func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Truncate(time.Second).Equal(b.Truncate(time.Second))
}

// ─────────────────────────────────────────────────────────────
// 用例：提交签名 / 同步签名
// ─────────────────────────────────────────────────────────────

// SubmitSignature 提交签名审核。
//
// # 顺序（本函数最重要的一点）
//
//  1. 归属 404 —— 用 `GetOwnedForWrite`（不依赖提审能力，任何部署都可用）；
//  2. 状态机 409 —— 只有 draft / rejected 能提交；
//  3. 能力 422 —— 上游未接入时**在这里停下**，不读 provider 状态、不写库；
//  4. 调上游 —— 失败 502，本地零改动；
//  5. 写回 —— CAS（expected = 读到的状态）。
//
// 第 1 步必须在第 3 步之前：否则「上游未接入」的 422 会先于归属 404 返回，
// 攻击者可以拿一个别人的签名 ID 区分「这个 ID 存在吗」之外的信息面
// （虽然只是部署形态），更重要的是越权必须始终同形 404。
func (s *WriteService) SubmitSignature(ctx context.Context, userID, id uint64) (*Signature, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errInvalidOwner()
	}
	if id == 0 {
		return nil, errInvalidID("签名 ID")
	}
	owned, err := s.signatures.GetOwnedForWrite(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	if _, err := allowSignatureTransition(signatureTransitions, "submit", owned.Status); err != nil {
		return nil, err
	}
	client, states, err := s.providerCapability()
	if err != nil {
		return nil, err
	}
	cur, err := states.GetSignatureProviderState(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	// 两次读取之间状态可能已变（并发 submit）：以 provider 投影那次为准再判一次。
	if _, err := allowSignatureTransition(signatureTransitions, "submit", cur.Status); err != nil {
		return nil, err
	}
	now := s.clock()
	remote, err := client.SubmitSignature(ctx, ProviderSignatureRequest{
		SignatureID: cur.ID,
		Name:        cur.NormalizedName,
		ChannelType: cur.ChannelType,
		SignType:    cur.SignType,
		Remark:      cur.Remark,
		RemoteID:    strings.TrimSpace(cur.ProviderSignID),
	})
	if err != nil {
		return nil, providerUpstreamFailure(err)
	}
	if remote == nil {
		// (nil, nil) 是驱动实现缺陷：不能当成「上游已受理」。
		return nil, errs.New(errs.CodePLTInternal,
			"sms: 上游提审网关返回了空结果（驱动实现缺陷）")
	}
	next := planSignatureRemote(cur, remote, client.ProviderKey(), true, now)
	if err := states.SaveSignatureProviderState(ctx, userID, id, cur.Status, next); err != nil {
		return nil, err
	}
	return s.loadSignatureOwned(ctx, userID, id)
}

// SyncSignature 从上游拉取并回写签名审核状态。
//
// 契约只声明 200 / 502：上游没有该签名不是错误（返回 200 + 本地原样），
// 只有「拉不到列表」才是 502。把「暂无该签名」写成 409/404 会让前端把
// 正常等待误报成失败。
func (s *WriteService) SyncSignature(ctx context.Context, userID, id uint64) (*Signature, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errInvalidOwner()
	}
	if id == 0 {
		return nil, errInvalidID("签名 ID")
	}
	if _, err := s.signatures.GetOwnedForWrite(ctx, userID, id); err != nil {
		return nil, err
	}
	client, states, err := s.providerCapability()
	if err != nil {
		return nil, err
	}
	cur, err := states.GetSignatureProviderState(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	now := s.clock()
	list, err := client.FetchSignatures(ctx)
	if err != nil {
		return nil, providerUpstreamFailure(err)
	}
	remote := matchProviderSignature(cur, list)
	if remote == nil {
		// 上游暂无该签名：不改本地（旧实现同一裁决）。
		return s.loadSignatureOwned(ctx, userID, id)
	}
	next := planSignatureRemote(cur, remote, client.ProviderKey(), false, now)
	if !signatureProviderWriteDiffers(cur, &next) {
		return s.loadSignatureOwned(ctx, userID, id)
	}
	if err := states.SaveSignatureProviderState(ctx, userID, id, cur.Status, next); err != nil {
		return nil, err
	}
	return s.loadSignatureOwned(ctx, userID, id)
}

// ─────────────────────────────────────────────────────────────
// 用例：提交模板 / 同步模板
// ─────────────────────────────────────────────────────────────

// SubmitTemplate 提交模板审核（与 SubmitSignature 同序同语义）。
func (s *WriteService) SubmitTemplate(ctx context.Context, userID, id uint64) (*TemplateView, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errInvalidOwner()
	}
	if id == 0 {
		return nil, errInvalidID("模板 ID")
	}
	owned, err := s.templates.GetOwnedTemplateForWrite(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	if _, err := allowSignatureTransition(templateTransitions, "submit",
		SignatureStatus(owned.Status)); err != nil {
		return nil, err
	}
	client, states, err := s.providerCapability()
	if err != nil {
		return nil, err
	}
	cur, err := states.GetTemplateProviderState(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	if _, err := allowSignatureTransition(templateTransitions, "submit", cur.Status); err != nil {
		return nil, err
	}
	now := s.clock()
	remote, err := client.SubmitTemplate(ctx, ProviderTemplateRequest{
		TemplateID: cur.ID,
		Name:       cur.Name,
		Scene:      cur.Scene,
		Content:    cur.Content,
		Remark:     cur.Remark,
		RemoteID:   strings.TrimSpace(cur.ProviderTemplateID),
	})
	if err != nil {
		return nil, providerUpstreamFailure(err)
	}
	if remote == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"sms: 上游提审网关返回了空结果（驱动实现缺陷）")
	}
	next := planTemplateRemote(cur, remote, client.ProviderKey(), true, now)
	if err := states.SaveTemplateProviderState(ctx, userID, id, cur.Status, next); err != nil {
		return nil, err
	}
	return s.loadTemplateOwned(ctx, userID, id)
}

// SyncTemplate 从上游拉取并回写模板审核状态。
func (s *WriteService) SyncTemplate(ctx context.Context, userID, id uint64) (*TemplateView, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errInvalidOwner()
	}
	if id == 0 {
		return nil, errInvalidID("模板 ID")
	}
	if _, err := s.templates.GetOwnedTemplateForWrite(ctx, userID, id); err != nil {
		return nil, err
	}
	client, states, err := s.providerCapability()
	if err != nil {
		return nil, err
	}
	cur, err := states.GetTemplateProviderState(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	now := s.clock()
	list, err := client.FetchTemplates(ctx)
	if err != nil {
		return nil, providerUpstreamFailure(err)
	}
	remote := matchProviderTemplate(cur, list)
	if remote == nil {
		return s.loadTemplateOwned(ctx, userID, id)
	}
	next := planTemplateRemote(cur, remote, client.ProviderKey(), false, now)
	if !templateProviderWriteDiffers(cur, &next) {
		return s.loadTemplateOwned(ctx, userID, id)
	}
	if err := states.SaveTemplateProviderState(ctx, userID, id, cur.Status, next); err != nil {
		return nil, err
	}
	return s.loadTemplateOwned(ctx, userID, id)
}


// ── 批量同步（管理端）────────────────────────────────────────────────────

// SyncPendingSignatures 批量同步待审签名的上游状态。
//
// # 与单条同步的关键差别
//
// 单条同步每次都会 `FetchSignatures()` 拉全量列表再本地匹配。批量同步
// **只拉一次**，然后在本地对这 N 条做匹配——上游调用从 N 次降到 1 次，
// 这是「批量」的全部意义。
//
// # 未配置上游时的语义
//
// `providerCapability` 在未装配时返回 `ErrProviderNotConfigured`（422）。
// 批量端点把它翻译成 `Configured=false` 的**正常响应**而不是错误：
// 前端拿它显示「未配置短信插件」，这比一个 422 更能说明问题。
//
// # 单条失败不中断整批
//
// 回写是逐条的 CAS。某一条因为并发被改过（ErrWriteConflict）时跳过它、
// 继续处理其余——批量同步的目的就是「尽量多修一些」，中途整体回滚会让
// 已经成功的那些白做。
func (s *WriteService) SyncPendingSignatures(ctx context.Context) (BatchSyncResult, error) {
	if err := s.ready(); err != nil {
		return BatchSyncResult{}, err
	}
	client, states, err := s.providerCapability()
	if err != nil {
		if errors.Is(err, ErrProviderNotConfigured) {
			return BatchSyncResult{Configured: false}, nil
		}
		return BatchSyncResult{}, err
	}

	pending, err := states.ListPendingSignatureStates(ctx, 50)
	if err != nil {
		return BatchSyncResult{}, err
	}
	out := BatchSyncResult{Configured: true, Checked: len(pending)}
	if len(pending) == 0 {
		return out, nil
	}

	// 一次拉全量，本地逐条匹配。
	list, err := client.FetchSignatures(ctx)
	if err != nil {
		return BatchSyncResult{}, providerUpstreamFailure(err)
	}
	now := s.clock()
	for i := range pending {
		cur := &pending[i]
		remote := matchProviderSignature(cur, list)
		if remote == nil {
			continue
		}
		next := planSignatureRemote(cur, remote, client.ProviderKey(), false, now)
		if !signatureProviderWriteDiffers(cur, &next) {
			continue
		}
		// 单条失败（CAS 冲突等）跳过，继续其余。
		if serr := states.SaveSignatureProviderState(ctx, cur.UserID, cur.ID, cur.Status, next); serr == nil {
			out.Updated++
		}
	}
	return out, nil
}

// SyncPendingTemplates 批量同步待审模板的上游状态（与签名同构）。
func (s *WriteService) SyncPendingTemplates(ctx context.Context) (BatchSyncResult, error) {
	if err := s.ready(); err != nil {
		return BatchSyncResult{}, err
	}
	client, states, err := s.providerCapability()
	if err != nil {
		if errors.Is(err, ErrProviderNotConfigured) {
			return BatchSyncResult{Configured: false}, nil
		}
		return BatchSyncResult{}, err
	}

	pending, err := states.ListPendingTemplateStates(ctx, 50)
	if err != nil {
		return BatchSyncResult{}, err
	}
	out := BatchSyncResult{Configured: true, Checked: len(pending)}
	if len(pending) == 0 {
		return out, nil
	}

	list, err := client.FetchTemplates(ctx)
	if err != nil {
		return BatchSyncResult{}, providerUpstreamFailure(err)
	}
	now := s.clock()
	for i := range pending {
		cur := &pending[i]
		remote := matchProviderTemplate(cur, list)
		if remote == nil {
			continue
		}
		next := planTemplateRemote(cur, remote, client.ProviderKey(), false, now)
		if !templateProviderWriteDiffers(cur, &next) {
			continue
		}
		if serr := states.SaveTemplateProviderState(ctx, cur.UserID, cur.ID, cur.Status, next); serr == nil {
			out.Updated++
		}
	}
	return out, nil
}
