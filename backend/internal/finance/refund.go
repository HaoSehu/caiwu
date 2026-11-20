package finance

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// RefundStatus 是退款单状态。
type RefundStatus string

const (
	// RefundCompleted 已完成（钱已回余额）
	RefundCompleted RefundStatus = "completed"
	// RefundProcessing 处理中
	RefundProcessing RefundStatus = "processing"
	// RefundFailed 失败
	RefundFailed RefundStatus = "failed"
)

// Valid 报告状态是否合法。
func (s RefundStatus) Valid() bool {
	switch s {
	case RefundCompleted, RefundProcessing, RefundFailed:
		return true
	}
	return false
}

// Refund 是一张退款单。
//
// **唯一入账通道**（DOMAIN-MODEL §2.1.1）：退款只能回到余额，
// 不允许直接退到银行卡/第三方——否则资金流向无法被台账追踪。
type Refund struct {
	ID             uint64
	IdempotencyKey string
	RefundNo       string
	UserID         uint64
	InvoiceID      *uint64
	AmountCents    int64
	Status         RefundStatus
	Reason         string
	OperatorID     *uint64
	CreatedAt      time.Time
}

// RefundAllocation 是退款的来源证据：这笔退款对应哪些原消费。
type RefundAllocation struct {
	ID            uint64
	RefundID      uint64
	ConsumptionID uint64
	AmountCents   int64
	CreatedAt     time.Time
}

// RefundRepository 是退款单的持久化契约。
type RefundRepository interface {
	// Insert 写入退款单。
	//
	// **实现方必须对 `(user_id, idempotency_key)` 建唯一约束**，
	// 冲突时**必须返回唯一键错误**，不得静默返回既有记录——
	// 调用方无法区分「新建」与「已存在」，会把重复退款当成功再次入账。
	Insert(ctx context.Context, r *Refund) (uint64, error)
	// InsertAllocation 写入来源证据（同一退款可有多条分摊）。
	//
	// **允许零条调用**（FIN-REFUND-2）：分摊行来自 `finance_consumptions`，
	// 而消费映射只在余额扣款时产生。第三方网关支付的账单没有这类行，
	// 此时「一笔退款零分摊」是真实事实。实现方不得为了凑数写入占位分摊，
	// 也不得把「零分摊」视为数据缺失而报错。
	InsertAllocation(ctx context.Context, a *RefundAllocation) (uint64, error)
	// SumAllocated 返回某退款已分摊的总额。
	//
	// **不能再用它判断「分摊是否完整」**：空分摊的合计恒为 0，
	// 而这正是网关支付退款的合法状态。只有调用方**已知**该退款应有分摊
	// （例如对账时按消费来源反查）才可拿它与退款额比较。
	SumAllocated(ctx context.Context, refundID uint64) (int64, error)
	// SumRefundedForInvoice 返回某账单**已完成**退款的累计金额（分）。
	//
	// 用于「累计退款不得超过账单金额」的校验。幂等键只能防「同一 key 重复提交」，
	// 防不住「换一个 key 再退一次」——后者必须靠这个累计值兜住。
	//
	// 实现必须只统计 status='completed' 的记录（failed 不应占用可退额度）。
	SumRefundedForInvoice(ctx context.Context, invoiceID uint64) (int64, error)
}

// EntitlementRevoker 是「退款后回收权益」的依赖倒置接口。
//
// 由 `cmd/` 注入具体实现（如 sms 域的「撤销短信资源包」）。
// **不注入即无法退款**：否则会出现「买包 → 退款 → 包还在」的套利
// （DOMAIN-MODEL R-26 / 红队 N-3）。
type EntitlementRevoker interface {
	// RevokeForInvoice 按账单回收相关权益；必须幂等（重复调用无副作用）。
	RevokeForInvoice(ctx context.Context, invoiceID uint64, reason string) error
}

// RefundService 是退款服务。
type RefundService struct {
	repo    RefundRepository
	revoker EntitlementRevoker
	clock   func() time.Time
}

// NewRefundService 构造退款服务。
//
// **revoker 不得为 nil**：没有权益回收能力时，「退款套利」无法阻止。
// 这是刻意的 fail-closed——宁可启动失败，也不要上线一个可被套利的退款通道。
func NewRefundService(repo RefundRepository, revoker EntitlementRevoker, clock func() time.Time) (*RefundService, error) {
	if repo == nil {
		return nil, errors.New("finance: RefundRepository 不能为 nil")
	}
	if revoker == nil {
		return nil, errors.New("finance: EntitlementRevoker 不能为 nil（否则退款可被套利）")
	}
	if clock == nil {
		clock = time.Now
	}
	return &RefundService{repo: repo, revoker: revoker, clock: clock}, nil
}

// RefundRequest 是发起退款的入参。
type RefundRequest struct {
	// IdempotencyKey **必填**：同一笔退款的重试必须复用同一个 key。
	//
	// 没有它，并发提交同一账单的退款会各自通过校验并各自落库 →
	// **重复退款**。域内必须有幂等外壳（不能只依赖 HTTP 层）。
	IdempotencyKey string
	UserID         uint64
	InvoiceID      *uint64
	AmountCents    int64
	Reason         string
	OperatorID     *uint64
	// Allocations 是来源证据（这笔退款对应哪些原消费），**可以为空**。
	//
	// 空与非空是两种不同的资金来源事实，校验口径也不同：
	//   - 空：该笔退款没有余额消费来源（账单由第三方网关支付，
	//     或手工调账）——`finance_consumptions` 只在余额扣款时产生，
	//     这类退款本就查不到消费记录；
	//   - 非空：必须**完整覆盖** AmountCents，否则资金来源说不清。
	// 详见 Create 内的分摊校验。
	Allocations []RefundAllocationInput
	// RefundableCents 是该账单**剩余可退**上限（分），由调用方（billing 域）提供。
	//
	// 有 InvoiceID 时**必填**：本域不知道账单原金额（那是 billing 的职责），
	// 但必须校验「累计退款 + 本次 <= 上限」，否则换个幂等键就能再退一次。
	// 为 0 表示调用方未提供——此时若有 InvoiceID 则拒绝（fail-closed）。
	RefundableCents int64
}

// RefundAllocationInput 是单条分摊输入。
type RefundAllocationInput struct {
	ConsumptionID uint64
	AmountCents   int64
}

// Create 创建退款单。
//
// 约束：
//  1. 金额必须 > 0（迁移文件 CHECK）
//  2. **分摊合计必须等于退款额**（否则资金来源不明）
//  3. 有账单时必须回收权益（防套利）
//
// 注意：本方法只写退款单与证据；「把钱退回余额」由调用方在同一事务内
// 通过 `AccountService.ApplyDelta` + `LedgerService.Write` 完成——
// 本域不在这里再写一遍余额逻辑，避免两套写口。
func (s *RefundService) Create(ctx context.Context, req *RefundRequest) (*Refund, error) {
	if req == nil {
		return nil, errors.New("finance: 退款请求不能为 nil")
	}
	if req.IdempotencyKey == "" {
		return nil, errs.New(errs.CodePLTIdempotencyKeyInvalid,
			"退款必须带 Idempotency-Key（否则并发提交会重复退款）")
	}
	if req.UserID == 0 {
		return nil, errs.New(errs.CodeFINAmountInvalid, "userID 不能为 0")
	}
	if req.AmountCents <= 0 {
		return nil, errs.New(errs.CodeFINAmountInvalid, "退款金额必须大于 0")
	}
	// 退款额上限：与安全整数（2^53）对齐，防止后续算术溢出
	const maxRefundCents = int64(1) << 53
	if req.AmountCents > maxRefundCents {
		return nil, errs.New(errs.CodeFINAmountInvalid, "退款金额超出允许范围")
	}
	if len(req.Reason) > 500 {
		return nil, errs.New(errs.CodeFINAmountInvalid, "reason 超过 500 字符")
	}

	// **累计退款上限**（复审发现）：幂等键只能防「同 key 重复提交」，
	// 防不住「换一个 key 再退一次」。必须用「已退累计 + 本次 <= 可退上限」兜住。
	if req.InvoiceID != nil {
		if req.RefundableCents <= 0 {
			return nil, errs.New(errs.CodeFINAmountInvalid,
				"退款必须带 RefundableCents（账单剩余可退上限，由 billing 域提供）")
		}
		alreadyRefunded, rerr := s.repo.SumRefundedForInvoice(ctx, *req.InvoiceID)
		if rerr != nil {
			return nil, fmt.Errorf("finance: 读取账单已退累计失败: %w", rerr)
		}
		next := alreadyRefunded + req.AmountCents
		if next < alreadyRefunded {
			return nil, errs.New(errs.CodeFINBalanceOverflow, "退款累计溢出")
		}
		if next > req.RefundableCents {
			return nil, errs.Newf(errs.CodeFINAmountInvalid,
				"累计退款 %d 超过可退上限 %d（已退 %d + 本次 %d）",
				next, req.RefundableCents, alreadyRefunded, req.AmountCents)
		}
	}

	// 分摊是来源证据，但**不是必填项**（FIN-REFUND-2）。
	//
	// 为什么允许为空：分摊行来自 `finance_consumptions`，而消费映射只在
	// **余额扣款**时产生。第三方网关支付的账单根本没有这类行，
	// 若强制要求「合计 == 退款额」，这类退款会永远卡在 422——
	// 不是资金有问题，而是校验口径把「没有来源」误判成了「来源不足」。
	//
	// 因此两种语义：
	//   - 空分摊 → 该笔退款没有余额消费来源（网关支付/手工调账），合法；
	//   - 非空分摊 → 必须**完全覆盖**退款额，否则资金来源不可说明。
	// 适配器不得为了过校验而伪造分摊：那会把「不知道」写成「知道」。
	//
	// **必须防溢出**：多条 MaxInt64 级别的分摊相加会回绕，
	// 回绕后的值可能恰好等于退款额，从而让「资金来源可说明」这道唯一闸门失效。
	var allocSum int64
	for _, a := range req.Allocations {
		if a.ConsumptionID == 0 {
			return nil, errs.New(errs.CodeFINAmountInvalid, "分摊必须带 consumption_id")
		}
		if a.AmountCents <= 0 {
			return nil, errs.New(errs.CodeFINAmountInvalid, "分摊金额必须大于 0")
		}
		// 单条分摊不得超过退款额本身：这同时避免了下溢/上溢，
		// 也让「分摊是退款额的一部分」这一语义成立。
		if a.AmountCents > req.AmountCents {
			return nil, errs.Newf(errs.CodeFINAmountInvalid,
				"单条分摊 %d 超过退款额 %d（分摊是退款额的一部分）", a.AmountCents, req.AmountCents)
		}
		next := allocSum + a.AmountCents
		if next < allocSum {
			return nil, errs.New(errs.CodeFINBalanceOverflow, "分摊合计溢出")
		}
		allocSum = next
	}
	// 分摊非空时必须**完全覆盖**退款额；空分摊表示「没有余额消费来源」。
	//
	// 这条判断不能用「合计 == 退款额」一刀切：空分摊的合计恒为 0，
	// 一刀切会把网关支付的退款（本就没有 finance_consumptions 行）
	// 全部判死。分摊一旦存在就必须自洽——部分覆盖说明来源不明，
	// 那才是真正需要拒绝的情况。
	if len(req.Allocations) > 0 && allocSum != req.AmountCents {
		return nil, errs.Newf(errs.CodeFINAmountInvalid,
			"分摊合计 %d 不等于退款额 %d（填了分摊就必须完全可说明）", allocSum, req.AmountCents)
	}

	// **权益回收先于退款单落库**：若回收失败，整笔退款不应发生。
	// 顺序理由：退款一旦落库就是「已退款」的事实；而此时权益未回收 → 套利窗口。
	if req.InvoiceID != nil {
		if err := s.revoker.RevokeForInvoice(ctx, *req.InvoiceID, req.Reason); err != nil {
			return nil, fmt.Errorf("finance: 退款前回收权益失败（拒绝退款，防套利）: %w", err)
		}
	}

	r := &Refund{
		IdempotencyKey: req.IdempotencyKey,
		RefundNo:       s.newRefundNo(),
		UserID:         req.UserID,
		InvoiceID:      req.InvoiceID,
		AmountCents:    req.AmountCents,
		Status:         RefundCompleted,
		Reason:         req.Reason,
		OperatorID:     req.OperatorID,
		CreatedAt:      s.clock(),
	}
	id, err := s.repo.Insert(ctx, r)
	if err != nil {
		// 唯一键冲突 = 同幂等键的退款已存在。这是**幂等重放**而非新退款：
		// 返回冲突，让上层决定是重放既有结果还是报错——绝不能继续入账。
		return nil, fmt.Errorf(
			"finance: 写入退款单失败（若为唯一键冲突，说明该 Idempotency-Key 已退款）: %w", err)
	}
	r.ID = id

	// 写来源证据
	for _, a := range req.Allocations {
		alloc := &RefundAllocation{
			RefundID: id, ConsumptionID: a.ConsumptionID,
			AmountCents: a.AmountCents, CreatedAt: s.clock(),
		}
		if _, aerr := s.repo.InsertAllocation(ctx, alloc); aerr != nil {
			return nil, fmt.Errorf("finance: 写入退款分摊失败: %w", aerr)
		}
	}
	return r, nil
}

// VerifyAllocationComplete 校验某退款的分摊是否完整（对账用）。
//
// **只对「有余额消费来源」的退款有意义**：空分摊是合法状态
// （网关支付/手工调账没有 `finance_consumptions` 行），本函数无法区分
// 「本来就没有分摊」与「分摊被误删」，因此调用方只能对已知应有分摊的
// 退款单使用它，不能拿它给所有退款做断言。
func (s *RefundService) VerifyAllocationComplete(ctx context.Context, r *Refund) error {
	if r == nil {
		return errors.New("finance: refund 不能为 nil")
	}
	sum, err := s.repo.SumAllocated(ctx, r.ID)
	if err != nil {
		return err
	}
	if sum != r.AmountCents {
		return errs.Newf(errs.CodeFINAmountInvalid,
			"退款单 %s 的分摊合计 %d != 退款额 %d", r.RefundNo, sum, r.AmountCents)
	}
	return nil
}

// newRefundNo 生成退款单号：`RF` + 毫秒时间戳 + 6 位随机。
func (s *RefundService) newRefundNo() string {
	now := s.clock().UTC()
	ts := now.Format("20060102150405") + fmt.Sprintf("%03d", now.Nanosecond()/1e6)
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "RF" + ts + fmt.Sprintf("%06d", now.Nanosecond()%1000000)
	}
	return "RF" + ts + strings.ToUpper(hexEncode(b[:]))
}
