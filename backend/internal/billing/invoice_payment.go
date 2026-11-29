package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// BalanceCharger 是「余额扣减」能力的依赖倒置契约。
//
// finance 域的实现由 `cmd/` 注入；本域**不 import** `internal/finance`（域隔离硬规则）。
//
// `mix_payment.go` 的 BalanceOperator 直接嵌入本接口（见该处注释），
// 因此扣款方法**只在这里声明一次**：签名一旦漂移，两个消费方会同时编译失败，
// 而不是各自留着一份「看起来一样」的声明。
type BalanceCharger interface {
	// Deduct 从用户余额扣减 amountCents（**整数分**），返回本次扣减的资金流水号。
	//
	// invoiceID 是本次扣款归属的账单，**必填且必须为正**：
	//   - 它被写进扣款台账与消费映射的 `source_id`，让每一分钱都能回溯到具体账单；
	//   - 它参与确定性 ref 的派生，因此「同一用户、同一金额、同一幂等键」落在
	//     两张账单上必须是两笔独立扣款，而不是第二张命中第一张的幂等记录。
	//
	// idempotencyKey 由调用方提供：同一 key 的重复调用不得重复扣款
	// （资金写操作必须幂等，见项目硬约束）。返回的 ref 是回补时的凭据。
	//
	// **必须在事务内调用**：finance 的 `ApplyDeltaWithLock` 会拒绝没有活跃事务的
	// ctx（行锁拿不到、台账凭据不成立）。本服务用 TxRunner 保证这一点。
	Deduct(ctx context.Context, invoiceID, userID uint64, amountCents int64, idempotencyKey string) (ref string, err error)
}

// DeductCache 是 BalanceCharger 的**可选**扩展：让余额侧知道扣款所属事务的结局。
//
// 为什么必须有：`BalanceBridge` 用进程内 map 记住「这个幂等键已经扣过」，
// 跨请求重放靠它防重复扣款。但缓存写入发生在**事务提交之前**，于是有两个方向的风险：
//   - 事务回滚却留着缓存 → 同 key 重试**跳过扣款**却把账单置为已付（免费开通）；
//   - 把**已提交**扣款的缓存也一并删掉 → 滞留回补按 ref 找不到记录，钱回不来。
//
// 所以缓存要分「未确认 / 已确认」两态：事务成功调 CommitDeduct，
// 失败调 DiscardDeduct（只删未确认的）。未实现该接口表示实现方自己保证一致性。
type DeductCache interface {
	// CommitDeduct 确认 ref 对应的扣款已经随事务提交。
	CommitDeduct(ctx context.Context, ref string) error
	// DiscardDeduct 丢弃 ref 对应的**未确认**扣款缓存；已确认的调用应为无操作。
	DiscardDeduct(ctx context.Context, ref string) error
}

// InvoiceUpdater 是账单**状态推进**的持久化契约。
//
// 与 `InvoiceRepository`（只读）分开：读路径与管理端查询不需要写权限，
// 单独收窄接口可以避免查询服务被迫依赖写能力。
type InvoiceUpdater interface {
	// MarkPaid 把账单置为已付，并写入累计已付金额与支付时间。
	//
	// paidCents 是**扣款后的累计已付总额**（不是本次增量）：
	// 由服务端在锁内基于读到的快照计算，避免调用方传入与库中不一致的增量。
	MarkPaid(ctx context.Context, invoiceID uint64, paidCents int64, paidAt time.Time) error
}

// InvoiceLockedReader 是「事务内行锁读账单」的能力面。
//
// **为什么支付不能只用 `InvoiceRepository.Get`**：普通读不加行锁，
// 锁外读到的快照在事务内仍可能被并发事务改写。本项目同时持有 `LockManager`
// （进程内/Redis 互斥）与事务，但 `LockManager` 在**多实例 + Redis 不可用**
// 或**进程内实现**时只是单机互斥；行锁是数据库层的强串行化，是最后一道防线。
//
// 资金写操作铁律（任务卡）：行锁 + 事务 + 幂等键，三者缺一不可。
type InvoiceLockedReader interface {
	// GetForUpdate 在事务内以 `SELECT ... FOR UPDATE` 读账单。
	//
	// 实现必须在**无事务作用域**时拒绝调用：autocommit 下 `FOR UPDATE` 的锁
	// 在语句结束即释放，静默降级会让「读到 unpaid」与「写入 paid」之间出现窗口。
	GetForUpdate(ctx context.Context, invoiceID uint64) (*Invoice, error)
}

// InvoicePaymentService 是「以账单为入口」的余额支付用例（C-BIL-005）。
//
// 为什么支付必须走账单而不是订单：账单是资金域的唯一真源（C-BIL-002），
// 订单金额只是下单快照。余额支付直接推进账单状态，不再产生 `payments` 记录
// （余额不是真实第三方资金流入，C-BIL-003）。
type InvoicePaymentService struct {
	// repo 是**只读**账单仓储（`PartiallyPaid` 等无锁读路径用）。
	repo InvoiceRepository
	// locked 是事务内行锁读取能力（支付主路径必须用它）。
	//
	// 与 `repo` 分开而不是给 `InvoiceRepository` 加方法：读路径（详情/列表）
	// 不需要写权限与行锁，合并会让每个查询服务都被迫依赖锁能力。
	locked   InvoiceLockedReader
	balance  BalanceCharger
	invoices InvoiceUpdater
	locks    LockManager
	auditor  Auditor
	// tx 提供数据库事务边界（BE-PAY-1 / FIN-TX-1）。
	//
	// **为什么支付必须有事务**：余额扣减走 finance 的 `ApplyDeltaWithLock`，
	// 它要求 ctx 上带活跃事务（否则拿不到账户行锁、`LedgerService.Write`
	// 也会因凭据不活跃而拒绝）。`LockManager` 只负责同账单互斥，**不开事务**——
	// 把锁当事务用会让每次余额支付都以 PLT_INTERNAL 500 收场。
	tx TxRunner
	// afterPaid 是支付提交后的履约触发（可选，装配一次）。
	//
	// 只传 invoiceID：实现方（cmd/api）负责用 ActivateService 完成
	// 「重读账单 → 开通 → 清标记」。本层**不 import** provisioning，
	// 也不把开通失败当成支付失败——钱已经落账，开通失败走人工/兜底。
	afterPaid func(ctx context.Context, invoiceID uint64)
	// now 可在测试中替换，用于断言写入的支付时间；生产由构造函数设为 time.Now。
	now func() time.Time
}

// NewInvoicePaymentService 构造服务。
//
// 所有依赖**必须非 nil**（fail-closed）：支付链路缺任何一环都会导致
// 「钱扣了账没落」或「账落了没审计」，宁可在构造期炸掉，也不能在生产里静默降级。
//
// `repo` **必须同时实现 `InvoiceLockedReader`**（行锁读）。不用独立参数是因为
// 装配层对账单仓储只有一份实例：同一份仓储既能普通读又能行锁读时，
// 调用点选错会静默绕过行锁；这里在构造期断言，把「选错」变成启动期失败。
func NewInvoicePaymentService(
	repo InvoiceRepository,
	balance BalanceCharger,
	invoices InvoiceUpdater,
	locks LockManager,
	auditor Auditor,
	tx TxRunner,
) (*InvoicePaymentService, error) {
	if repo == nil {
		return nil, errors.New("billing: InvoiceRepository 不能为 nil")
	}
	locked, ok := repo.(InvoiceLockedReader)
	if !ok {
		// 缺行锁读取能力时退化成普通读 = 并发支付可能双扣余额。
		// CAS（`MarkPaid` 的 `status='unpaid'`）只在同一事务内兜底，
		// 跨实例必须靠数据库行锁。
		return nil, errors.New(
			"billing: InvoiceRepository 必须同时实现 InvoiceLockedReader（支付必须在 SELECT ... FOR UPDATE 内重读账单）")
	}
	if balance == nil {
		return nil, errors.New("billing: BalanceCharger 不能为 nil")
	}
	if invoices == nil {
		return nil, errors.New("billing: InvoiceUpdater 不能为 nil")
	}
	if locks == nil {
		// 同一账单的并发支付必须串行化（C-BIL-008），没有锁就可能双扣余额。
		return nil, errors.New("billing: LockManager 不能为 nil")
	}
	if auditor == nil {
		// 资金操作必须留痕，缺审计等于事后无法对账。
		return nil, errors.New("billing: Auditor 不能为 nil")
	}
	if tx == nil {
		// 余额扣减的 ApplyDeltaWithLock 要求活跃事务；没有 TxRunner 就必然 500，
		// 而不是「降级成一个更弱的支付」——宁可在装配期炸掉。
		return nil, errors.New("billing: TxRunner 不能为 nil（余额扣减与账单落账必须同事务）")
	}
	return &InvoicePaymentService{
		repo:     repo,
		locked:   locked,
		balance:  balance,
		invoices: invoices,
		locks:    locks,
		auditor:  auditor,
		tx:       tx,
		now:      time.Now,
	}, nil
}

// PayWithBalance 用余额支付整张账单的尚欠金额。
//
// 原子性策略：**账单级锁 + 同一个数据库事务**（BE-PAY-1 / FIN-TX-1）。
//  1. 先取账单锁，串行化同一账单的并发支付；
//  2. 再开事务并在事务内重读账单（避免用陈旧快照判断状态）；
//  3. 事务内完成「扣余额 + 标账单已付」——两者同提交或同回滚。
//
// 为什么锁和事务**缺一不可**：`LockManager` 只保证同账单互斥，它不开数据库事务；
// 而 finance 的 `ApplyDeltaWithLock` 要求 ctx 上带活跃事务（行锁与台账凭据都依赖它）。
// 只有锁没有事务，扣款那一步就会以 PLT_INTERNAL 直接失败。
//
// 为什么不再需要「失败回补」：扣款与落账在同一事务里，`MarkPaid` 失败时
// 余额变动随事务一起回滚。再调一次 Restore 会在回滚之外重复加钱。
//
// 为什么不是「先落账再扣款」：账单一旦置为已付，后续扣款失败就没有可回滚的业务事实，
// 只能把已付再改回未付，破坏资金凭证的单调性。先扣后落账在事务内等价，但语义更直观。
//
// 返回值是落账后的账单快照（已付、状态 paid、PaidAt 已填）。
func (s *InvoicePaymentService) PayWithBalance(
	ctx context.Context,
	invoiceID, userID uint64,
	idempotencyKey string,
) (*Invoice, error) {
	if invoiceID == 0 {
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "账单 ID 不能为 0")
	}
	if err := validateUserID(userID); err != nil {
		return nil, err
	}
	// 资金写操作必须幂等；空 key 会让重复请求变成重复扣款。
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if idempotencyKey == "" {
		// 这里刻意用平台幂等码而非 BIL_*：问题出在请求缺少幂等键，
		// 复用某个账单业务码会误导客户端去改账单而不是补 key。
		return nil, errs.New(errs.CodePLTIdempotencyKeyInvalid, "余额支付必须提供幂等键")
	}

	var (
		paid *Invoice
		// ref 记录 Deduct 返回的凭据：只有它非空才说明资金侧可能留下了痕迹
		// （幂等缓存），事务失败时才需要清理。
		ref string
		amt int64
	)
	// 锁必须在**读账单之前**获取：锁外读到的快照可能已被并发支付推进，
	// 拿它判断 unpaid / 计算尚欠金额会得出错误结果。
	err := s.locks.WithInvoiceLock(ctx, invoiceID, func(lockedCtx context.Context) error {
		// 锁内再开事务：锁负责互斥，事务负责原子性与行锁凭据，两者职责不同。
		return s.tx.RunInTx(lockedCtx, func(txCtx context.Context) error {
			// **行锁读**（`SELECT ... FOR UPDATE`）：`LockManager` 只保证同一进程/
			// Redis 租约内互斥，多实例或进程内实现失效时，行锁是数据库层最后一道
			// 串行化。支付铁律要求「行锁 + 事务 + 幂等」三者齐备。
			inv, err := s.locked.GetForUpdate(txCtx, invoiceID)
			if err != nil {
				return err
			}
			// 仓储返回的账单必须带主键。缺主键时下游既无法写血缘（source_id 为 0
			// 会被当成「无来源」），也不能保证扣款与被推进的账单是同一张——
			// 这是在**动钱之前**拒付的最后一道域内校验。
			if inv.ID == 0 {
				return errs.New(errs.CodeBILInvoiceStatusInvalid,
					"账单快照缺少主键，拒绝余额支付")
			}
			// 归属校验放在这里而不是 handler：任何调用方（含未来的内部批处理）
			// 都不能用别人的账单号扣自己的余额。错误用「状态不允许」而非「不存在」，
			// 避免把「这张账单属于别人」泄露成可枚举的信号。
			if inv.UserID != userID {
				return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
					"账单 %d 不属于用户 %d", invoiceID, userID)
			}
			switch inv.Status {
			case InvoicePaid:
				// 已付清是「重复支付」，与「状态非法」区分：客户端可据此停止重试。
				return errs.Newf(errs.CodeBILPaymentAlreadySucceeded,
					"账单 %s 已支付完成，不可重复支付", inv.InvoiceNo)
			case InvoiceUnpaid:
				// 唯一允许支付的入口状态。
			case InvoiceCancelled:
				return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
					"账单 %s 已取消，不允许支付", inv.InvoiceNo)
			case InvoiceRefunded:
				return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
					"账单 %s 已退款，不允许支付", inv.InvoiceNo)
			default:
				return errs.Newf(errs.CodeBILInvoiceStatusInvalid,
					"账单 %s 状态为 %q，不允许余额支付", inv.InvoiceNo, inv.Status)
			}

			// OutstandingCents 同时校验金额恒等式（payable = amount - discount - member），
			// 恒等式破损说明数据已坏，必须报错而不是算出一个「尚欠」。
			amount, err := inv.OutstandingCents()
			if err != nil {
				return err
			}
			// unpaid 但无可付金额：只有数据异常才会出现（如 payable <= 0），
			// 不能当成「0 元支付」静默成功。
			if amount <= 0 {
				return errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
					"账单 %s 尚欠金额为 %d，无可支付金额", inv.InvoiceNo, amount)
			}

			paidAt := s.now()
			// 传**锁内重读的账单 ID**（inv.ID），而不是 handler 传进来的参数：
			// 血缘来源必须是本次扣款实际对应的那张账单，不能让调用方提供。
			deductRef, err := s.balance.Deduct(txCtx, inv.ID, userID, amount, idempotencyKey)
			if err != nil {
				// 余额侧的错误（如余额不足）原样透传并保留下游错误码，
				// 不能包成 BIL_*，否则客户端看不到真正原因。
				// 失败在事务内发生，回滚后余额与幂等缓存都不应留下痕迹。
				return fmt.Errorf("billing: 账单 %d 余额扣减失败: %w", invoiceID, err)
			}
			ref, amt = deductRef, amount

			newPaid := inv.PaidCents + amount
			// 落账也必须落在**刚校验过的那张账单**上：用请求参数时，
			// 一旦仓储解析出的主键与请求号不同，扣款记在 A、置已付记在 B。
			if err := s.invoices.MarkPaid(txCtx, inv.ID, newPaid, paidAt); err != nil {
				// 无需补偿：本事务回滚会一并撤销余额变动与台账行。
				return fmt.Errorf("billing: 账单 %d 落账失败，余额扣减已随事务回滚: %w", invoiceID, err)
			}

			// 落账成功后才更新内存快照；事务提交前的任何失败都不能让调用方
			// 看到一个「已付」的账单对象。
			inv.PaidCents = newPaid
			inv.Status = InvoicePaid
			inv.PaidAt = &paidAt
			paid = inv
			return nil
		})
	})
	if err != nil {
		// 事务已回滚：资金侧若缓存了「这个幂等键已扣过」，必须丢弃，
		// 否则同一 key 的重试会跳过扣款却把账单置为已付（等于免费开通）。
		if ref != "" {
			if derr := discardBalanceCache(ctx, s.balance, ref); derr != nil {
				// 缓存清不掉意味着资金链路可能不一致：两个原因都保留，
				// 让上层按 500 告警而不是 4xx 无脑重试。
				return nil, fmt.Errorf(
					"billing: 账单 %d 事务失败且扣款幂等缓存清理失败（ref=%s），需人工核对: %w",
					invoiceID, ref, errors.Join(err, derr))
			}
		}
		return nil, err
	}

	// 事务已提交：把扣款缓存标记为「已确认」，此后它才可用于跨请求幂等
	// 与按 ref 回补。这一步失败必须暴露——否则后续同一幂等键的重试会重复扣款。
	if ref != "" {
		if cerr := commitBalanceCache(ctx, s.balance, ref); cerr != nil {
			return nil, fmt.Errorf(
				"billing: 账单 %d 已支付但扣款缓存确认失败（ref=%s），重试可能重复扣款: %w",
				invoiceID, ref, cerr)
		}
	}

	// 审计放在提交之后：票据已经生效，审计写失败只能告警补记，
	// 不能因此回滚已经成功的支付。
	if err := s.auditor.Record(ctx, "billing.invoice.pay_with_balance",
		"invoice", invoiceID,
		fmt.Sprintf("余额支付 %d 分，余额流水 %s", amt, ref)); err != nil {
		return nil, fmt.Errorf("billing: 账单 %d 已落账但审计写入失败，需补记: %w", invoiceID, err)
	}

	// 履约触发：支付已提交，开通失败不能回滚支付。
	// 用 WithoutCancel：客户端断开不能阻止「钱已收、服务未开」的补救。
	if s.afterPaid != nil {
		s.afterPaid(context.WithoutCancel(ctx), invoiceID)
	}
	return paid, nil
}

// discardBalanceCache 在事务回滚后清掉余额侧**未确认**的幂等缓存。
//
// 返回值非 nil 说明缓存与库里的余额可能不一致，调用方必须把错误上抛，
// 不能当成「已经清理干净」。
func discardBalanceCache(ctx context.Context, balance any, ref string) error {
	d, ok := balance.(DeductCache)
	if !ok {
		// 未实现该可选能力的余额侧自行保证缓存与事务一致，这里无需处理。
		return nil
	}
	if err := d.DiscardDeduct(ctx, ref); err != nil {
		return fmt.Errorf("billing: 丢弃扣款缓存 %q 失败: %w", ref, err)
	}
	return nil
}

// commitBalanceCache 在事务提交后把扣款缓存标记为已确认。
func commitBalanceCache(ctx context.Context, balance any, ref string) error {
	d, ok := balance.(DeductCache)
	if !ok {
		return nil
	}
	if err := d.CommitDeduct(ctx, ref); err != nil {
		return fmt.Errorf("billing: 确认扣款缓存 %q 失败: %w", ref, err)
	}
	return nil
}

// PartiallyPaid 判断账单是否处于「部分支付」。
//
// 任务卡里的名字是 MarkPartiallyPaid，但 `partially_paid` 是**派生状态**
// （`0 < paid < payable`），刻意不落库（SCHEMA-DESIGN §2.2）——
// 一旦落库就会出现 paid_cents 与状态互相矛盾的脏数据。
// 因此这里只做判断、不写任何字段，方法名也如实反映「读」的语义。
func (s *InvoicePaymentService) PartiallyPaid(ctx context.Context, invoiceID uint64) (bool, error) {
	if invoiceID == 0 {
		return false, errs.New(errs.CodeBILInvoiceStatusInvalid, "账单 ID 不能为 0")
	}
	inv, err := s.repo.Get(ctx, invoiceID)
	if err != nil {
		return false, err
	}
	return inv.PartiallyPaid(), nil
}

// SetAfterPaid 在构造后补装支付成功后的履约触发。
//
// 只允许装配一次：重复写入会让同一笔支付被两个开通用例处理（虽然
// Provisioner 幂等，但重复跑 Activate 会制造无意义的锁竞争与审计噪声）。
func (s *InvoicePaymentService) SetAfterPaid(fn func(ctx context.Context, invoiceID uint64)) error {
	if s == nil {
		return errors.New("billing: InvoicePaymentService 为 nil")
	}
	if fn == nil {
		return errors.New("billing: AfterPaid 不能为 nil")
	}
	if s.afterPaid != nil {
		return errors.New("billing: AfterPaid 已装配，不允许重复改写")
	}
	s.afterPaid = fn
	return nil
}
