package catalog

// 商品发布审批的决策路径（通过 / 驳回）——`admin/product_approvals`。
//
// # 为什么单独一个文件
//
// 审批是**审批队列**上的动作，不是发布包本体的写路径：`release_write.go` 负责
// 发布包的创建/发布/回滚，本文件负责「把一条待审请求判成通过或驳回，并连带
// 推进它指向的发布包状态」。两者共享的只有 `ProductReleaseSummary` 的读模型，
// 状态机不同、权限规则不同（审批有「不得自审」），混在一个文件里会让
// 「谁能改发布包状态」变得难以审计。
//
// # 为什么审批记录与本文件用 `catalog_approval_requests`
//
// 该表在 `000037_missing_business_tables.up.sql` 建立，注释已明确它服务
// `admin/product_approvals`。它是 **append-only 证据链**：本文件不改
// `subject_type/subject_id/action/payload_hash/requested_by`，只允许
// 「pending → approved/rejected」一次状态推进，并写 `decided_by/decided_at/reason`
// 三列（表注释：`状态推进只写新行或更新 decided_* 三列`）。
//
// # 三条决策不变量
//
//  1. **只能决策一次**：只有 `pending` 可被决策。已决策的行再次提交返回 409，
//     而不是「再写一次 decided_*」——后者会覆盖第一个决策人的记录，让证据链
//     失去「谁先判的」这一信息；
//  2. **审批人不得为提交人**：契约描述「决策 append-only；审批人不得为提交人」。
//     与旧实现的差异见 `normalizeApprovalApprover` 的注释；
//  3. **内容必须仍是提交时那份**：审批行记录 `payload_hash`（提交时的 release
//     checksum）。决策前必须比对发布包当前 checksum，不一致即拒绝——否则
//     「审批时看到的是轻量改动、通过后被追加了价格变更」这类篡改无法被发现。
//
// # 与发布包状态的联动
//
// 落库状态（draft/reviewing/approved/scheduled/published/offline/superseded）
// 与契约状态（draft/pending_approval/approved/published/rolled_back）的映射只在
// 适配器边界做一次（`ProductReleaseStatusFromDB` / `DBLabels`）。本文件只谈
// 落库的 `reviewing`：它是「正在等待审批」的唯一状态，通过 → `approved`，
// 驳回 → `draft`（退回可编辑）。

import (
	"context"
	"errors"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// 审批决策的哨兵错误。
//
// 用哨兵而不是直接构造业务码：适配器（`cmd/adapter`）只依赖本包的模型与哨兵
// 就能表达「已处理」「内容已变」「不得自审」，不必 import `platform/errs`；
// 业务码的翻译集中在本文件的 `classifyApprovalError` 一处。
var (
	// ErrApprovalNotFound 表示审批请求不存在（对外 404）。
	ErrApprovalNotFound = errors.New("catalog: 审批请求不存在")
	// ErrApprovalAlreadyDecided 表示该审批已被决策过（对外 409）。
	ErrApprovalAlreadyDecided = errors.New("catalog: 该审批已处理")
	// ErrApprovalSubjectNotRelease 表示审批对象不是发布包。
	//
	// `catalog_approval_requests.subject_type` 还允许 template / product，
	// 但「发布审批」端点只处理 product_release：对其它类型静默当成发布包
	// 处理会把 `subject_id` 当成 release.id 去改，命中一张无关的表。
	ErrApprovalSubjectNotRelease = errors.New("catalog: 该审批对象不是发布包，不能走发布审批端点")
	// ErrApprovalPayloadChanged 表示发布包内容在提交审批后被改动（对外 409）。
	ErrApprovalPayloadChanged = errors.New("catalog: 发布内容在提交后已变更，请重新提交审核")
	// ErrApprovalSelfDecision 表示审批人与提交人是同一人（对外 409）。
	ErrApprovalSelfDecision = errors.New("catalog: 审批人不得为提交人")
	// ErrApprovalReleaseMissing 表示审批指向的发布包已不存在（对外 409）。
	//
	// 不是 404：404 表达的是「审批请求不存在」，而这条请求存在、只是它指向的
	// 发布包没了。两者的处置完全不同——前者是客户端记错了 ID，后者需要运营
	// 去查是谁删了发布包。
	ErrApprovalReleaseMissing = errors.New("catalog: 审批关联的发布包不存在")
	// ErrApprovalReleaseNotReviewing 表示发布包当前状态已不再是「待审」。
	ErrApprovalReleaseNotReviewing = errors.New("catalog: 发布包当前状态不在待审中")
)

// 审批决策的长度上限。
const (
	// ApprovalCommentMaxRunes 是决策意见的应用层上限，
	// 取 `catalog_approval_requests.reason VARCHAR(255)` 的**列宽**。
	//
	// 契约把 `comment` 声明为 maxLength 1000，而列只有 255。与
	// `releaseNoteMaxLen` 同一先例：**按列宽收紧而不是按契约放宽**——
	// 放宽会让 256..1000 字符的意见在 SQL 层以 1406 变成 500，而运营在界面上
	// 只看到「服务器错误」；按列宽拒绝则给出明确的「超过长度上限」422。
	//
	// 按**字符**而非字节计：契约的 maxLength 在 OpenAPI 语义里是字符数，
	// 而中文一个字占 3 字节，按字节算会把 85 个汉字的正常意见判成超限。
	//
	// 导出是因为适配器写 SQL 时需要同一个上限做最后一道截断——
	// 两处各写一个字面量，改列宽时必然漏一处。
	//
	// 已登记 coordinatorTodo：协调者沿契约放宽列宽（`VARCHAR(1000)`）后，
	// 只需把这里改成 1000，其余不变。
	ApprovalCommentMaxRunes = 255
	// approvalRejectCommentMinRunes 是驳回意见的最小长度（契约 minLength 5）。
	//
	// 不放松：驳回会把发布包退回草稿、打断一次上线，事后必须能读懂为什么被拒。
	approvalRejectCommentMinRunes = 5
)

// ApprovalDecision 是决策动作在域内的枚举。
//
// 与落库 `status` 的 approved/rejected 一一对应，单独建模是为了让
// 「决策动作」与「审批状态」在类型上分开：状态还包含 pending/expired，
// 那两个不是任何端点能写入的值。
type ApprovalDecision string

const (
	// DecisionApprove 审批通过。
	DecisionApprove ApprovalDecision = "approved"
	// DecisionReject 审批驳回。
	DecisionReject ApprovalDecision = "rejected"
)

// ProductApproval 是审批请求的领域视图（只读部分 + 决策结果）。
//
// 不暴露 `configuration` 之类的敏感内容：本表只有元信息与哈希，没有载荷正文。
type ProductApproval struct {
	ID          uint64
	SubjectType string
	SubjectID   uint64
	Action      string
	RiskLevel   string
	PayloadHash string
	Status      string
	// RequestedBy 为 nil 表示提交人未知（历史数据 / 系统提交）。
	RequestedBy *uint64
	// DecidedBy 为 nil 表示尚未决策。
	DecidedBy *uint64
	Reason    string
	DecidedAt *time.Time
	CreatedAt time.Time
}

// ApprovalDecideInput 是一次决策的输入。
type ApprovalDecideInput struct {
	// ApprovalID 必填，来自路径参数。
	ApprovalID uint64
	// ActorID 必填，从 claims 的 Subject 解析；**不得为 0**。
	ActorID uint64
	// Comment 是决策意见。approve 时可为空串（契约无 minLength），
	// reject 时至少 5 个字符（契约 minLength 5）。
	Comment string
}

// ProductApprovalWriter 是审批决策的持久化契约。
//
// 每个方法都是**一个事务**，事务内的步骤顺序写进适配器注释：
// 行锁审批 → 校验对象类型/状态 → 校验审批人 → 行锁发布包 → 校验内容哈希 →
// 推进审批状态 → 推进发布包状态 → 追加发布事件。
type ProductApprovalWriter interface {
	// Decide 执行一次审批决策（通过或驳回）并返回决策后的审批行。
	//
	// 错误契约：
	//   - 审批不存在 → ErrApprovalNotFound
	//   - 已决策 → ErrApprovalAlreadyDecided
	//   - 对象非发布包 → ErrApprovalSubjectNotRelease
	//   - 内容已变 → ErrApprovalPayloadChanged
	//   - 自审 → ErrApprovalSelfDecision
	//   - 发布包不存在 → ErrApprovalReleaseMissing
	//   - 发布包不在待审 → ErrApprovalReleaseNotReviewing
	//   - 其余原样返回（带内部原因），由 HTTP 层归一成 500
	Decide(ctx context.Context, decision ApprovalDecision, in ApprovalDecideInput) (*ProductApproval, error)
}

// ProductApprovalService 是审批决策的用例层。
type ProductApprovalService struct {
	repo ProductApprovalWriter
}

// NewProductApprovalService 构造服务。
//
// **fail-closed**：repo 为 nil 直接拒绝构造，而不是等第一次调用才 panic。
// 漏注入属于装配错误，必须在 `cmd/` 启动阶段暴露。
func NewProductApprovalService(repo ProductApprovalWriter) (*ProductApprovalService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: ProductApprovalWriter 不能为 nil（服务装配缺失）")
	}
	return &ProductApprovalService{repo: repo}, nil
}

// Approve 审批通过。
//
// 契约 `adminApproveProductRelease`：body 必填 `comment`（无 minLength，
// maxLength 1000），成功 204。
func (s *ProductApprovalService) Approve(ctx context.Context, in ApprovalDecideInput) (*ProductApproval, error) {
	return s.decide(ctx, DecisionApprove, in)
}

// Reject 审批驳回。
//
// 契约 `adminRejectProductRelease`：body 必填 `comment`（minLength 5，
// maxLength 1000），成功 204。
func (s *ProductApprovalService) Reject(ctx context.Context, in ApprovalDecideInput) (*ProductApproval, error) {
	return s.decide(ctx, DecisionReject, in)
}

// decide 是两条端点的共用实现。
func (s *ProductApprovalService) decide(ctx context.Context, decision ApprovalDecision, in ApprovalDecideInput) (*ProductApproval, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: ProductApprovalService 未初始化（必须用 NewProductApprovalService 构造）")
	}
	normalized, err := normalizeApprovalDecision(decision, in)
	if err != nil {
		return nil, err
	}
	row, err := s.repo.Decide(ctx, decision, normalized)
	if err != nil {
		return nil, classifyApprovalError(err)
	}
	if row == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: 审批决策后未返回审批行（适配器实现缺陷）")
	}
	return row, nil
}

// normalizeApprovalDecision 校验决策输入。
//
// 决策枚举非法属于**编程错误**（不是客户端输入错误）：两个端点各自硬编码
// 一个合法枚举，走到 default 说明调用方绕过了 Approve/Reject。
func normalizeApprovalDecision(decision ApprovalDecision, in ApprovalDecideInput) (ApprovalDecideInput, error) {
	switch decision {
	case DecisionApprove, DecisionReject:
	default:
		return in, errs.Newf(errs.CodePLTInternal,
			"catalog: 未知的审批决策 %q（只允许 approved / rejected）", string(decision))
	}
	if err := validateApprovalID(in.ApprovalID); err != nil {
		return in, err
	}
	normalizedActor, err := normalizeApprovalApprover(in.ActorID)
	if err != nil {
		return in, err
	}
	in.ActorID = normalizedActor

	comment := strings.TrimSpace(in.Comment)
	length := len([]rune(comment))
	if length > ApprovalCommentMaxRunes {
		return in, errs.Newf(errs.CodePLTValidationFailed,
			"comment 不得超过 %d 个字符（当前 %d）", ApprovalCommentMaxRunes, length).
			WithFields(errs.FieldError{Field: "comment", Message: "超过长度上限"})
	}
	if decision == DecisionReject && length < approvalRejectCommentMinRunes {
		return in, errs.Newf(errs.CodePLTValidationFailed,
			"驳回意见至少 %d 个字符（驳回会把发布包退回草稿，必须留下可审计的原因）",
			approvalRejectCommentMinRunes).
			WithFields(errs.FieldError{Field: "comment", Message: "长度不足"})
	}
	in.Comment = comment
	return in, nil
}

// validateApprovalID 校验审批 ID。
func validateApprovalID(id uint64) error {
	if id == 0 {
		return errs.New(errs.CodePLTValidationFailed, "审批 ID 不能为 0").
			WithFields(errs.FieldError{Field: pathParamID, Message: "必须是正整数"})
	}
	return nil
}

// normalizeApprovalApprover 校验操作人。
//
// **0 一律拒绝**：`catalog_approval_requests.decided_by` 为 NULL 的语义是
// 「尚未决策」，而 `decided_by = 0` 在审计里会被读成「一个不存在的管理员」。
// 解析不到主体只能是令牌异常，按 403 处理而不是回退到 0 或系统账号。
//
// # 与旧实现的差异（显式记录）
//
// 旧实现 `ProductReleaseService::approve` 只对 `risk_level = high` 抛错，
// medium 走了同一个 if 却没有 else，等于**放行中风险自审**（旧代码注释已把
// 这写成 bug）。本文件按契约描述「审批人不得为提交人」**无条件**执行该规则，
// 不区分风险等级：风险分级只影响是否需要第二人复核的口径，而「提交人自己
// 批准自己」在任何等级下都不构成独立复核。该规则在适配器内执行——它需要
// 读到 `requested_by` 才能比对。
func normalizeApprovalApprover(actorID uint64) (uint64, error) {
	if actorID == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "令牌主体无法识别")
	}
	return actorID, nil
}

// TruncateApprovalReason 按 `reason` 列宽截断决策意见。
//
// 域层已按 `ApprovalCommentMaxRunes`（等于列宽）校验过，走到这里说明
// 适配器被绕过；截断作为最后一道防线而不是报错——见 `ApprovalCommentMaxRunes`。
func TruncateApprovalReason(reason string) string {
	runes := []rune(reason)
	if len(runes) <= ApprovalCommentMaxRunes {
		return reason
	}
	return string(runes[:ApprovalCommentMaxRunes])
}

// classifyApprovalError 把哨兵错误翻译成对外业务码。
//
// # 为什么全部用 409 而不是 404/422
//
// 除「审批不存在」是 404 外，其余六种都是 **409 Conflict**：「参数没问题，
// 但对象现在这个状态做不了」。退回 422 会让客户端以为是参数错误而无脑重试；
// 退回 500 会让监控淹没在「有人重复点了审批按钮」的噪声里。
//
// 复用 `CodeIDNConflict`（标题「当前状态不允许该操作」）：本批的文件边界
// 不允许改 `internal/platform/errs`（没有 CAT 域的冲突码），与
// `release_write.go` / `group_write.go` 同一先例。协调者补
// `CAT_APPROVAL_STATE_CONFLICT` 后只需改这一处。已登记进 coordinatorTodo。
func classifyApprovalError(err error) error {
	switch {
	case errors.Is(err, ErrApprovalNotFound):
		return errs.New(errs.CodePLTNotFound, "审批请求不存在")
	case errors.Is(err, ErrApprovalAlreadyDecided):
		return errs.New(errs.CodeIDNConflict, "该审批已处理，不能重复决策")
	case errors.Is(err, ErrApprovalSubjectNotRelease):
		return errs.New(errs.CodeIDNConflict,
			"该审批对象不是发布包，不能通过发布审批端点处理")
	case errors.Is(err, ErrApprovalPayloadChanged):
		return errs.New(errs.CodeIDNConflict,
			"发布内容在提交审批后已被改动，请让提交人重新提交审核")
	case errors.Is(err, ErrApprovalSelfDecision):
		return errs.New(errs.CodeIDNConflict,
			"审批人不得为提交人，请由其他管理员审批")
	case errors.Is(err, ErrApprovalReleaseMissing):
		return errs.New(errs.CodeIDNConflict,
			"审批关联的发布包已不存在（可能已被删除），请核查后重新提交")
	case errors.Is(err, ErrApprovalReleaseNotReviewing):
		return errs.New(errs.CodeIDNConflict,
			"发布包当前状态不在待审中，审批已失去意义")
	default:
		// 未识别的错误一律 500：连接断开/死锁/磁盘满若被翻成 4xx，
		// 客户端会以为是参数错而无脑重试，监控也看不到 5xx。
		return errs.Newf(errs.CodePLTInternal, "审批决策失败（内部错误，已记录原因）").
			WithCause(err)
	}
}
