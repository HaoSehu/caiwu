package finance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// OperationStatus 是财务写操作的状态。
type OperationStatus string

const (
	// OpProcessing 正在执行
	OpProcessing OperationStatus = "processing"
	// OpSucceeded 成功（可重放首次结果）
	OpSucceeded OperationStatus = "succeeded"
	// OpFailed 失败（允许同键重试）
	OpFailed OperationStatus = "failed"
	// OpAckPending **资金已提交但终态记录失败**，必须人工核销
	//
	// 这是旧系统最危险的缺口（P0 红队 B-1）：全仓没有任何解除路径，
	// 同一幂等键的后续请求**永远 409**，钱已扣、业务未完成、运营无法核销。
	OpAckPending OperationStatus = "ack_pending"
)

// Valid 报告状态是否合法。
func (s OperationStatus) Valid() bool {
	switch s {
	case OpProcessing, OpSucceeded, OpFailed, OpAckPending:
		return true
	}
	return false
}

// Operation 是一条财务幂等操作记录。
type Operation struct {
	ID           uint64
	Scope        string
	ActorType    string
	ActorID      uint64
	RequestKey   string
	RequestHash  string
	Status       OperationStatus
	ResultJSON   []byte
	ErrorMessage string
	TraceID      string
	CreatedAt    time.Time
	FinishedAt   *time.Time
}

// OperationRepository 是幂等表的持久化契约。
type OperationRepository interface {
	// Begin 尝试占用键。
	//
	// **原子语义**（同 platform/idempotency）：
	//   - key 不存在          → 写入 processing，acquired=true，existing=nil
	//   - 已存在 status=failed → 重新占用，acquired=true，**existing=原记录**
	//   - 已存在 status=ack_pending → acquired=false，existing=原记录
	//   - 已存在 status=succeeded  → acquired=false，existing=原记录（供重放）
	//   - 已存在 status=processing → acquired=false，existing=原记录（并发中）
	//
	// **acquired=true 时 existing 仍可能非 nil**（failed 重新占用的情况）。
	// 实现方必须回传原记录，否则调用方无法比对请求摘要——
	// 那会让「同 key 异内容」在失败重试路径上绕过 409 检查，
	// 从而执行一笔与首次完全不同的资金操作。
	Begin(ctx context.Context, op *Operation) (existing *Operation, acquired bool, err error)
	// Finish 写入终态。
	//
	// **必须实现为条件更新**：只有当前状态为 `processing` 时才写入，
	// 返回受影响行数（0 = 状态已被别人推进）。
	// 否则迟到的 worker 会把 `ack_pending`/`succeeded` 覆写回 `failed`，
	// 破坏人工核销记录，并让同键重试重复执行资金操作。
	Finish(ctx context.Context, id uint64, status OperationStatus, result []byte, errMsg string) (int64, error)
	// MarkAckPending 把操作标记为 ack_pending（资金已提交但终态记录失败）。
	//
	// **必须带 trace_id**：迁移文件的 CHECK 强制要求，否则人工无法核对。
	// 同样必须是条件更新（仅 processing → ack_pending），返回受影响行数。
	MarkAckPending(ctx context.Context, id uint64, traceID string) (int64, error)
	// ResolveAckPending 人工核销 ack_pending。
	//
	// 只能由管理员执行，必须记录 OperatorID 与理由（双人复核由上层保证）。
	// **必须是条件更新**（仅 ack_pending → failed），返回受影响行数，
	// 否则两个管理员并发核销会互相覆盖对方的处理意见。
	ResolveAckPending(ctx context.Context, id uint64, operatorID uint64, note string) (int64, error)
	// ListAckPending 列出待核销记录（运营查询）。
	ListAckPending(ctx context.Context, limit int) ([]Operation, error)
}

// HashRequest 计算请求摘要。
//
// 摘要必须包含 scope：否则「同一 key 用在不同业务场景」会被误判为同一次操作。
func HashRequest(scope string, payload []byte) string {
	h := sha256.New()
	h.Write([]byte(scope))
	h.Write([]byte{0})
	h.Write(payload)
	return hex.EncodeToString(h.Sum(nil))
}

// OperationService 是财务幂等服务。
//
// **硬约束**（DOMAIN-MODEL §2.1.3）：幂等外壳必须在业务事务**之外**。
// 若包在业务事务里，业务回滚会把幂等事实一起带走，退化成没有幂等。
type OperationService struct {
	repo OperationRepository
}

// NewOperationService 构造服务。
func NewOperationService(repo OperationRepository) (*OperationService, error) {
	if repo == nil {
		return nil, errors.New("finance: OperationRepository 不能为 nil")
	}
	return &OperationService{repo: repo}, nil
}

// BeginResult 是 Begin 的结果。
type BeginResult struct {
	// Proceed 为 true 表示调用方应执行业务逻辑。
	Proceed bool
	// Replay 非 nil 表示这是重放（直接返回首次结果）。
	Replay *Operation
	// ID 是本次操作记录的 ID（Proceed=true 时使用）。
	ID uint64
}

// Begin 开始一次财务写操作。
//
// 语义（与旧系统 `FinanceIdempotencyService` 对齐）：
//
//	| 场景 | 行为 |
//	| --- | --- |
//	| 首次（键不存在） | Proceed=true |
//	| 同键同 hash + succeeded | Replay=首次结果，Proceed=false |
//	| 同键同 hash + failed | Proceed=true（允许重试） |
//	| 同键**异** hash | 409 FIN_IDEMPOTENCY_CONFLICT（既不执行也不覆盖） |
//	| 同键 + processing | 409（并发中） |
//	| 同键 + ack_pending | 409 FIN_ACK_PENDING（**等人工核销，不重放不重试**） |
func (s *OperationService) Begin(ctx context.Context, op *Operation) (BeginResult, error) {
	if err := validateOperation(op); err != nil {
		return BeginResult{}, err
	}
	existing, acquired, err := s.repo.Begin(ctx, op)
	if err != nil {
		return BeginResult{}, fmt.Errorf("finance: 占用幂等键失败: %w", err)
	}

	// **摘要比对必须在任何分支之前**：不论是否 acquired，只要存在既有记录就要比对。
	//
	// 曾经的 bug：`if acquired { return Proceed }` 在比对之前返回，而
	// `repo.Begin` 对 failed 记录会「重新占用并返回 acquired=true」——
	// 于是「首次失败 → 用同一 key 提交不同内容」可以绕过 409 并执行另一笔资金操作。
	if existing != nil && existing.RequestHash != op.RequestHash {
		// **必须回退占用**：repo.Begin 可能已把 failed 记录原子改成了 processing。
		// 若不回退，这条记录会永久卡在 processing——连「同键同摘要」的合法重试
		// 也会被 OpProcessing 分支挡住，幂等键被一次错误请求永久锁死。
		//
		// 回退失败不影响返回冲突（冲突是真结论），但必须记录下来：
		// 它意味着需要一个「清理卡死 processing」的运维动作。
		if acquired && existing.ID != 0 {
			if _, ferr := s.repo.Finish(ctx, existing.ID, OpFailed, nil,
				"rejected: idempotency key reused with a different payload"); ferr != nil {
				return BeginResult{}, fmt.Errorf(
					"finance: 幂等键冲突且占用回退失败（记录 %d 卡在 processing，需运维清理）: %w",
					existing.ID, ferr)
			}
		}
		return BeginResult{}, errs.New(errs.CodeFINIdempotencyConflict,
			"同一 Idempotency-Key 被用于不同请求内容")
	}

	if acquired {
		// failed 重新占用时 existing 非 nil，ID 取既有记录
		id := op.ID
		if id == 0 && existing != nil {
			id = existing.ID
		}
		return BeginResult{Proceed: true, ID: id}, nil
	}
	if existing == nil {
		return BeginResult{}, errors.New("finance: 幂等存储未返回既有记录（实现缺陷）")
	}

	switch existing.Status {
	case OpSucceeded:
		return BeginResult{Replay: existing, Proceed: false}, nil
	case OpFailed:
		// 允许同键重试（repo.Begin 已重新占用）
		return BeginResult{Proceed: true, ID: existing.ID}, nil
	case OpAckPending:
		// **关键**：资金已提交但终态未确认，必须等人工核销。
		// 不重放、不重试、不执行——否则会造成重复扣款。
		return BeginResult{}, errs.New(errs.CodeFINAckPending,
			"该操作的资金已提交但终态未确认，需人工核对后才能继续")
	case OpProcessing:
		return BeginResult{}, errs.New(errs.CodeFINIdempotencyConflict,
			"同一 Idempotency-Key 的请求正在处理中，请稍后重试")
	default:
		// 状态字段被外部写坏：fail-closed，宁可拒绝也不放行
		return BeginResult{}, errs.New(errs.CodePLTInternal,
			"幂等记录状态异常，拒绝执行")
	}
}

// Succeed 标记操作成功并保存结果（供后续重放）。
//
// 若状态已不是 processing（例如已被 operator 核销为 failed），返回冲突而非静默成功。
func (s *OperationService) Succeed(ctx context.Context, id uint64, result []byte) error {
	affected, err := s.repo.Finish(ctx, id, OpSucceeded, result, "")
	if err != nil {
		return err
	}
	if affected == 0 {
		return errs.New(errs.CodeFINConcurrentModified,
			"幂等记录状态已被推进（可能已人工核销），拒绝覆盖")
	}
	return nil
}

// Fail 标记操作失败（允许同键重试）。
func (s *OperationService) Fail(ctx context.Context, id uint64, cause error) error {
	msg := ""
	if cause != nil {
		msg = cause.Error()
		// 截断到列宽 1000
		if len(msg) > 1000 {
			msg = msg[:1000]
		}
	}
	affected, err := s.repo.Finish(ctx, id, OpFailed, nil, msg)
	if err != nil {
		return err
	}
	if affected == 0 {
		return errs.New(errs.CodeFINConcurrentModified,
			"幂等记录状态已被推进，拒绝覆盖")
	}
	return nil
}

// AckPending 把操作标记为 ack_pending。
//
// 用于「资金已提交（如已扣款）但终态记录失败」的场景——此时绝不能重试，
// 必须转人工核对。traceID 是必填（迁移文件 CHECK 强制）。
func (s *OperationService) AckPending(ctx context.Context, id uint64, traceID string) error {
	if traceID == "" {
		return errs.New(errs.CodeFINAmountInvalid,
			"ack_pending 必须带 trace_id（否则人工无法核对）")
	}
	affected, err := s.repo.MarkAckPending(ctx, id, traceID)
	if err != nil {
		return err
	}
	if affected == 0 {
		return errs.New(errs.CodeFINConcurrentModified,
			"幂等记录状态已被推进，无法标记 ack_pending")
	}
	return nil
}

// Resolve 人工核销 ack_pending。
//
// 必须记录操作人；双人复核由上层（管理员 handler）保证——本层不重复实现权限。
func (s *OperationService) Resolve(ctx context.Context, id, operatorID uint64, note string) error {
	if operatorID == 0 {
		return errs.New(errs.CodeIDNForbidden, "核销 ack_pending 必须记录操作人")
	}
	if note == "" {
		return errs.New(errs.CodeFINAmountInvalid, "核销 ack_pending 必须写明依据（note 不能为空）")
	}
	affected, err := s.repo.ResolveAckPending(ctx, id, operatorID, note)
	if err != nil {
		return err
	}
	if affected == 0 {
		return errs.New(errs.CodeFINConcurrentModified,
			"该记录已被其他管理员核销，请刷新后确认")
	}
	return nil
}

// ListAckPending 返回待核销记录（运营查询用）。
func (s *OperationService) ListAckPending(ctx context.Context, limit int) ([]Operation, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	return s.repo.ListAckPending(ctx, limit)
}

// validateOperation 校验必填字段。
func validateOperation(op *Operation) error {
	if op == nil {
		return errors.New("finance: operation 不能为 nil")
	}
	if op.Scope == "" {
		return errs.New(errs.CodeFINAmountInvalid, "scope 不能为空")
	}
	if len(op.Scope) > 64 {
		return errs.New(errs.CodeFINAmountInvalid, "scope 超过 64 字符")
	}
	if op.ActorType == "" {
		return errs.New(errs.CodeFINAmountInvalid, "actor_type 不能为空")
	}
	if len(op.ActorType) > 16 {
		return errs.New(errs.CodeFINAmountInvalid, "actor_type 超过 16 字符")
	}
	if op.ActorID == 0 {
		return errs.New(errs.CodeFINAmountInvalid, "actor_id 不能为 0")
	}
	if op.RequestKey == "" {
		return errs.New(errs.CodePLTIdempotencyKeyInvalid, "缺少 Idempotency-Key")
	}
	if len(op.RequestKey) > 128 {
		return errs.New(errs.CodePLTIdempotencyKeyInvalid, "Idempotency-Key 超过 128 字符")
	}
	if op.RequestHash == "" {
		return errs.New(errs.CodeFINAmountInvalid, "request_hash 不能为空（用 HashRequest 计算）")
	}
	return nil
}
