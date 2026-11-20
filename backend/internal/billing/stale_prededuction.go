package billing

import (
	"context"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// 本文件处理「混决支付的悬挂预扣」——一个真实存在但容易被忽略的资金风险。
//
// # 问题
//
// 混合支付的流程是：
//
//	扣余额 → 建网关单 → 返回支付链接 → **等用户去付款**
//
// 如果用户建单后**不付款就离开**，余额已经扣了、账单仍是 unpaid，
// 而余额侧没有任何超时清理机制 —— 这笔钱就「悬挂」了：
// 用户看着余额少了，服务没开通，也没有人知道该退。
//
// # 为什么不能靠「取消订单」解决
//
// 账单的 `unpaid` 状态是中性的：可能是「刚创建还没付」，也可能是
// 「付了余额但网关部分放弃」。两者从账单本身分不出来，
// 所以必须**显式记录悬挂预扣**。

// StalePreDeduction 是一笔悬挂的预扣。
type StalePreDeduction struct {
	InvoiceID uint64
	UserID    uint64
	// AmountCents 是预扣的余额（分）
	AmountCents int64
	// DeductRef 是余额扣款凭证（用于回补）
	DeductRef string
	// GatewayPaymentID 是网关支付单号（可能为 0，表示建单失败前的悬挂）
	GatewayPaymentID uint64
	// CreatedAt 是预扣时刻，用于判定是否超时
	CreatedAt time.Time
}

// StalePreDeductionRepository 是悬挂预扣的持久化契约。
type StalePreDeductionRepository interface {
	// Insert 记录一笔悬挂预扣。
	//
	// **必须与余额扣减在同一事务** —— 否则「扣了钱但没记录」正是要避免的场景。
	Insert(ctx context.Context, d *StalePreDeduction) error
	// ListStale 返回超过 ttl 仍未结算的预扣。
	ListStale(ctx context.Context, before time.Time, limit int32) ([]StalePreDeduction, error)
	// Delete 删除记录（回补成功后）。
	Delete(ctx context.Context, invoiceID uint64) error
}

// StalePreDeductionService 扫描并释放悬挂预扣。
type StalePreDeductionService struct {
	repo     StalePreDeductionRepository
	invoices InvoiceRepository
	balance  BalanceOperator
	// locks 是账单级锁（审查第 2 轮补充）。
	//
	// **为什么必须有**：ReleaseStale 若不加锁，会与 PayWithBalance 竞态——
	// 后者在锁内把账单置 paid，而前者在锁外读到 unpaid 就去回补，
	// 结果「既付款又退回余额」。所有影响账单资金的路径必须用同一把锁。
	locks LockManager
	// tx 提供回补所需的事务边界。
	//
	// 回补走 finance 的 `ApplyDeltaWithLock`，它要求活跃事务；没有 TxRunner
	// 时每条悬挂预扣都会在回补这一步失败并被无限重试。
	tx    TxRunner
	clock func() time.Time
	// ttl 是预扣多久算悬挂。
	//
	// 取值需大于「用户完成网关付款的最长时间」。取 2 小时：
	// 常见的扫码/跳转支付在 30 分钟内完成，2 小时给了充分余量，
	// 又不至于让用户的余额被占一整天。
	ttl time.Duration
}

// DefaultStalePreDeductionTTL 是默认的悬挂判定时长。
const DefaultStalePreDeductionTTL = 2 * time.Hour

// NewStalePreDeductionService 构造服务。
func NewStalePreDeductionService(
	repo StalePreDeductionRepository,
	invoices InvoiceRepository,
	balance BalanceOperator,
	locks LockManager,
	tx TxRunner,
	ttl time.Duration,
	clock func() time.Time,
) (*StalePreDeductionService, error) {
	if repo == nil {
		return nil, errors.New("billing: StalePreDeductionRepository 不能为 nil")
	}
	if invoices == nil {
		return nil, errors.New("billing: InvoiceRepository 不能为 nil")
	}
	if balance == nil {
		return nil, errors.New("billing: BalanceOperator 不能为 nil")
	}
	// **locks 不得为 nil**：没有账单锁就会与支付路径竞态，
	// 可能给已支付的账单回补（双重得利）。
	if locks == nil {
		return nil, errors.New("billing: LockManager 不能为 nil（否则会与支付路径竞态）")
	}
	// **tx 不得为 nil**：回补必须持有账户行锁，事务缺失会让每条记录都失败。
	if tx == nil {
		return nil, errors.New("billing: TxRunner 不能为 nil（回补必须与台账同事务）")
	}
	if ttl <= 0 {
		ttl = DefaultStalePreDeductionTTL
	}
	if clock == nil {
		clock = time.Now
	}
	return &StalePreDeductionService{
		repo: repo, invoices: invoices, balance: balance,
		locks: locks, tx: tx, clock: clock, ttl: ttl,
	}, nil
}

// errSkipNotUnpaid 是内部哨兵：账单已不是 unpaid，跳过回补。
var errSkipNotUnpaid = errors.New("账单已不是 unpaid")

// ReleaseResult 是一次扫描的结果。
type ReleaseResult struct {
	Scanned  int
	Released int
	Failed   int
	Skipped  int
	// Details 记录失败原因（供告警）
	Details []string
}

// ReleaseStale 扫描并释放悬挂预扣。
//
// **判定逻辑**（三重保护，缺一不可）：
//
//  1. 预扣时间超过 ttl
//  2. 账单仍是 `unpaid` —— 若已 paid（用户其实付了）或已 refunded，不能回补
//  3. 回补必须成功；失败**保留记录**并计入 Failed，下次重试
//
// 第 2 条最重要：如果用户其实完成了网关付款、回调已把账单置为 paid，
// 此时回补预扣会造成「既付款又退回余额」的双重得利。
func (s *StalePreDeductionService) ReleaseStale(ctx context.Context, limit int32) (*ReleaseResult, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	cutoff := s.clock().Add(-s.ttl)

	stale, err := s.repo.ListStale(ctx, cutoff, limit)
	if err != nil {
		return nil, fmt.Errorf("billing: 查询悬挂预扣失败: %w", err)
	}

	res := &ReleaseResult{Scanned: len(stale)}
	for i := range stale {
		d := &stale[i]

		// **整段「读状态 → 回补 → 删记录」必须在账单锁内**（审查第 2 轮）。
		//
		// 否则：读到 unpaid 之后、Restore 之前，另一个线程的 PayWithBalance
		// 在锁内把账单置 paid —— 我们仍然回补，用户既付了钱又拿回余额。
		var released bool
		lerr := s.locks.WithInvoiceLock(ctx, d.InvoiceID, func(lockCtx context.Context) error {
			// 保护 2：账单状态必须仍是 unpaid
			inv, ierr := s.invoices.Get(lockCtx, d.InvoiceID)
			if ierr != nil {
				return fmt.Errorf("读取账单失败: %w", ierr)
			}
			if inv.Status != InvoiceUnpaid {
				// 已付款/已退款/已取消：不能回补
				return errSkipNotUnpaid
			}

			// 保护 3：回补。
			//
			// **必须走事务**：finance 的 `ApplyDeltaWithLock` 要求 ctx 带活跃事务
			// （行锁 + 台账凭据），无事务的 Restore 会以 PLT_INTERNAL 失败，
			// 本路径就永远释放不了悬挂预扣（与 BE-PAY-1 同源）。
			if rerr := s.tx.RunInTx(lockCtx, func(txCtx context.Context) error {
				return s.balance.Restore(txCtx, d.UserID, d.AmountCents, d.DeductRef)
			}); rerr != nil {
				return fmt.Errorf("回补失败（保留记录待重试）: %w", rerr)
			}
			// 回补成功才删记录
			if derr := s.repo.Delete(lockCtx, d.InvoiceID); derr != nil {
				return fmt.Errorf("已回补但删除记录失败: %w", derr)
			}
			released = true
			return nil
		})
		switch {
		case errors.Is(lerr, errSkipNotUnpaid):
			res.Skipped++
			res.Details = append(res.Details,
				fmt.Sprintf("账单 %d 已不是 unpaid，跳过（不回补）", d.InvoiceID))
		case lerr != nil:
			res.Failed++
			res.Details = append(res.Details,
				fmt.Sprintf("账单 %d: %v", d.InvoiceID, lerr))
		case released:
			res.Released++
		}
	}
	return res, nil
}

// Record 记录一笔悬挂预扣。
//
// 由 `MixPaymentService` 在扣款成功后立即调用（同一事务）。
func (s *StalePreDeductionService) Record(ctx context.Context, d *StalePreDeduction) error {
	if d == nil {
		return errors.New("billing: 悬挂预扣记录不能为 nil")
	}
	if d.InvoiceID == 0 || d.UserID == 0 {
		return errs.New(errs.CodeBILInvoiceStatusInvalid, "账单 ID 与用户 ID 不能为 0")
	}
	if d.AmountCents <= 0 {
		return errs.New(errs.CodeBILPaymentAmountOutOfRange, "预扣金额必须大于 0")
	}
	if d.DeductRef == "" {
		return errs.New(errs.CodeBILPaymentAmountOutOfRange,
			"预扣必须带扣款凭证（否则无法回补）")
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = s.clock()
	}
	return s.repo.Insert(ctx, d)
}
