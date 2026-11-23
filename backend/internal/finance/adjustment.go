package finance

import (
	"context"
	"errors"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ManualAdjustment 是一笔手工调账。
//
// **双人复核**（DOMAIN-MODEL §2.1 / C-FIN-013）：
// 手工改余额是最危险的操作——旧系统仅一道权限码（`finance.manual_reversal`），
// 单人即可完成。新系统要求「申请人 + 复核人」两人，且都留痕。
type ManualAdjustment struct {
	ID     uint64
	UserID uint64
	// AmountCents 为正表示调增、为负表示调减；**禁止为 0**
	AmountCents int64
	// Reason 必填，且不得为占位文本
	Reason string
	// RequestedBy 申请人（管理员 ID）
	RequestedBy uint64
	// ApprovedBy 复核人（必须不同于申请人）
	ApprovedBy *uint64
	Status     AdjustmentStatus
	// LedgerEntryID 调账落库后对应的台账行（供追溯）
	LedgerEntryID *uint64
	CreatedAt     time.Time
	ApprovedAt    *time.Time
}

// AdjustmentStatus 是调账单状态。
type AdjustmentStatus string

const (
	// AdjPending 待复核
	AdjPending AdjustmentStatus = "pending"
	// AdjApproved 已复核待执行
	AdjApproved AdjustmentStatus = "approved"
	// AdjExecuted 已执行（已写台账）
	AdjExecuted AdjustmentStatus = "executed"
	// AdjRejected 已驳回
	AdjRejected AdjustmentStatus = "rejected"
)

// Valid 报告状态是否合法。
func (s AdjustmentStatus) Valid() bool {
	switch s {
	case AdjPending, AdjApproved, AdjExecuted, AdjRejected:
		return true
	}
	return false
}

// ErrAdjustmentNotFound 表示调账单不存在。
//
// 用哨兵而不是 errs 业务码：调用方（HTTP 层）要把它翻成 404，
// 而「找不到」不属于入参错误。
var ErrAdjustmentNotFound = errors.New("finance: 调账单不存在")

// ManualAdjustmentRepository 是调账单的持久化契约。
type ManualAdjustmentRepository interface {
	Insert(ctx context.Context, a *ManualAdjustment) (uint64, error)
	Get(ctx context.Context, id uint64) (*ManualAdjustment, error)
	// Approve 写入复核人并推进状态。
	//
	// **必须实现为 CAS**：`UPDATE … SET status='approved', approved_by=?
	// WHERE id=? AND status='pending'`，返回受影响行数（0 = 状态已变）。
	Approve(ctx context.Context, id, approverID uint64) (int64, error)
	// Reject 驳回。同样必须 CAS：`WHERE id=? AND status='pending'`。
	Reject(ctx context.Context, id, approverID uint64, reason string) (int64, error)
	// MarkExecuted 标记已执行。必须 CAS：`WHERE id=? AND status='approved'`。
	MarkExecuted(ctx context.Context, id, ledgerEntryID uint64) (int64, error)
}

// ManualAdjustmentService 是手工调账服务。
type ManualAdjustmentService struct {
	repo  ManualAdjustmentRepository
	clock func() time.Time
}

// NewManualAdjustmentService 构造服务。
func NewManualAdjustmentService(repo ManualAdjustmentRepository, clock func() time.Time) (*ManualAdjustmentService, error) {
	if repo == nil {
		return nil, errors.New("finance: ManualAdjustmentRepository 不能为 nil")
	}
	if clock == nil {
		clock = time.Now
	}
	return &ManualAdjustmentService{repo: repo, clock: clock}, nil
}

// 调账金额上限（单笔）。
//
// 超过此额度必须走「双人复核 + 上级审批」——本层只拦「明显异常」的量级，
// 具体审批流程由管理端编排。
const MaxManualAdjustmentCents = int64(10_000_000_00) // 1000 万元

// 占位理由黑名单（防止「测试」「aaa」这类无意义理由）。
var placeholderReasons = map[string]bool{
	"test": true, "testing": true, "测试": true, "aaa": true,
	"xxx": true, "todo": true, "1": true, "-": true,
}

// Request 提交一笔调账申请。
func (s *ManualAdjustmentService) Request(ctx context.Context, a *ManualAdjustment) (uint64, error) {
	if a == nil {
		return 0, errors.New("finance: 调账单不能为 nil")
	}
	if a.UserID == 0 {
		return 0, errs.New(errs.CodeFINAmountInvalid, "userID 不能为 0")
	}
	if a.AmountCents == 0 {
		return 0, errs.New(errs.CodeFINAmountInvalid, "调账金额不能为 0（无意义操作）")
	}
	if a.AmountCents > MaxManualAdjustmentCents || a.AmountCents < -MaxManualAdjustmentCents {
		return 0, errs.Newf(errs.CodeFINAmountInvalid,
			"单笔调账金额不得超过 %d 分（超出需上级审批流程）", MaxManualAdjustmentCents)
	}
	if a.RequestedBy == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "调账必须记录申请人")
	}
	if err := validateAdjustmentReason(a.Reason); err != nil {
		return 0, err
	}
	a.Status = AdjPending
	a.CreatedAt = s.clock()
	return s.repo.Insert(ctx, a)
}

// Approve 复核通过。
//
// **核心约束：复核人不得是申请人**（双人复核的实质）。
func (s *ManualAdjustmentService) Approve(ctx context.Context, id, approverID uint64) error {
	if id == 0 {
		return errs.New(errs.CodeFINAmountInvalid, "调账单 ID 不能为 0")
	}
	if approverID == 0 {
		return errs.New(errs.CodeIDNForbidden, "复核必须记录复核人")
	}
	a, err := s.repo.Get(ctx, id)
	if err != nil {
		return err
	}
	if a.RequestedBy == approverID {
		return errs.New(errs.CodeIDNForbidden,
			"复核人不得是申请人（双人复核的实质要求）")
	}
	if a.Status != AdjPending {
		return errs.Newf(errs.CodeFINConcurrentModified,
			"调账单状态为 %q，只有 pending 可复核", a.Status)
	}
	// 读后写之间有窗口：仓储必须再做一次状态 CAS，
	// 否则两个并发复核都能「看到 pending」并各自成功。
	affected, err := s.repo.Approve(ctx, id, approverID)
	if err != nil {
		return err
	}
	if affected == 0 {
		return errs.New(errs.CodeFINConcurrentModified,
			"调账单已被并发处理，请刷新后重试")
	}
	return nil
}

// Reject 驳回。
func (s *ManualAdjustmentService) Reject(ctx context.Context, id, approverID uint64, reason string) error {
	if id == 0 || approverID == 0 {
		return errs.New(errs.CodeFINAmountInvalid, "调账单 ID 与复核人不能为空")
	}
	if reason == "" {
		return errs.New(errs.CodeFINAmountInvalid, "驳回必须写明理由")
	}
	a, err := s.repo.Get(ctx, id)
	if err != nil {
		return err
	}
	if a.Status != AdjPending {
		return errs.Newf(errs.CodeFINConcurrentModified,
			"调账单状态为 %q，只有 pending 可驳回", a.Status)
	}
	affected, rerr := s.repo.Reject(ctx, id, approverID, reason)
	if rerr != nil {
		return rerr
	}
	if affected == 0 {
		return errs.New(errs.CodeFINConcurrentModified,
			"调账单已被并发处理，请刷新后重试")
	}
	return nil
}

// MarkExecuted 标记执行完成。
//
// 由调用方在**写完台账之后**调用，把 ledgerEntryID 关联回来供追溯。
func (s *ManualAdjustmentService) MarkExecuted(ctx context.Context, id, ledgerEntryID uint64) error {
	if id == 0 || ledgerEntryID == 0 {
		return errs.New(errs.CodeFINAmountInvalid, "调账单 ID 与台账行 ID 不能为空")
	}
	a, err := s.repo.Get(ctx, id)
	if err != nil {
		return err
	}
	if a.Status != AdjApproved {
		return errs.Newf(errs.CodeFINConcurrentModified,
			"调账单状态为 %q，只有 approved 可执行", a.Status)
	}
	// **关键**：两个并发 MarkExecuted 都成功 = 调用方可能写两次台账（重复加钱）。
	// 必须由仓储的状态 CAS 兜住。
	affected, merr := s.repo.MarkExecuted(ctx, id, ledgerEntryID)
	if merr != nil {
		return merr
	}
	if affected == 0 {
		return errs.New(errs.CodeFINConcurrentModified,
			"调账单已被并发执行，请勿重复落账")
	}
	return nil
}

// validateAdjustmentReason 校验调账理由。
//
// 理由是这个操作**唯一的事后解释**。占位文本等于没有理由。
func validateAdjustmentReason(reason string) error {
	if reason == "" {
		return errs.New(errs.CodeFINAmountInvalid, "调账必须写明理由")
	}
	if len(reason) > 500 {
		return errs.New(errs.CodeFINAmountInvalid, "理由超过 500 字符")
	}
	if placeholderReasons[reason] {
		return errs.Newf(errs.CodeFINAmountInvalid,
			"调账理由不能是占位文本（%q）——它是这笔操作唯一的事后解释", reason)
	}
	return nil
}
