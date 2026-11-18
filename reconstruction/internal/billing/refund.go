package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// RefundRecord 是 **billing 视角**的退款单。
//
// 为什么本域不直接复用 finance.Refund：域隔离规则禁止 billing import finance。
// 本结构只描述「以账单为入口」的退款事实，由 `cmd/` 注入的适配器把它翻译成
// finance 域的退款入参与台账写入；两个域各自持有自己的持久化契约。
type RefundRecord struct {
	ID             uint64
	InvoiceID      uint64
	AmountCents    int64
	Reason         string
	OperatorID     uint64
	IdempotencyKey string
	// ClearRequiresRefundState 为 true 时，适配器必须**在插入退款单的同一事务里**
	// 把账单的 `requires_refund_state` 推进到 **`resolved`**（BILLING-LIFECYCLE D2）。
	//
	// 为什么是 `resolved` 而不是 `cleared`：
	//   - `resolved` = **已退款**（本路径的语义）
	//   - `cleared`  = 不需退款就解除（误打标、人工核实后撤销）
	//   两者混用会让「退款了」和「没退款只是撤销标记」在数据上无法区分。
	//   旧版此字段文案写的是 `cleared`，与 `RefundWorkflow` 期望的
	//   `in_progress → resolved` 矛盾——审查第 2 轮发现并修正。
	//
	// 为什么必须是同一事务：退款成功后若清除失败，`flagged` 会永久阻断续费
	// （旧系统 N-7 的根因就是「全仓 0 个复位写入点」）；分两次提交则留下
	// 「钱已退、续费仍被阻断」的中间态，只能靠人工发现。
	//
	// 为什么清状态而不是把布尔 `requires_refund` 写回 false：该布尔是
	// 「曾被打标」的审计痕迹，只增不减（ADR-007）；且 DB CHECK 要求
	// `state='none' ⇔ flag=0`，写 0 而不改 state 会直接破坏约束。
	ClearRequiresRefundState bool
	// StateFrom 是 CAS 的**前置状态**。
	//
	// 适配器应执行：
	//   UPDATE billing_invoices SET requires_refund_state = 'resolved'
	//   WHERE id = ? AND requires_refund_state = ?
	// 受影响 0 行 → 回滚事务（状态已变，退款不能单方面成立）。
	//
	// 为空时表示**不校验前置状态**（仅用于「账单从未打标」的普通退款）。
	StateFrom RequiresRefundState
	// MarkInvoiceRefunded 为 true 时，适配器必须在同一事务里把账单
	// `status` 推进到 `refunded` 并累加 `refund_cents`。
	//
	// 为什么需要：审查第 2 轮指出——**没有任何代码写 `InvoiceRefunded`**，
	// 于是「已退款」的账单在 `status` 上看起来仍是 `paid`，
	// 后续履约（`activate.go`）会把它当作可开通的账单，造成
	// 「退款后又开通」的免费服务。
	MarkInvoiceRefunded bool
	CreatedAt           time.Time
}

// RefundRepository 是退款单的持久化契约。
type RefundRepository interface {
	// SumRefundedForInvoice 返回某账单**已完成**退款的累计金额（分）。
	//
	// 幂等键只能防「同 key 重复提交」，防不住「换个 key 再退一次」——
	// 后者必须靠这个累计值兜住（BILLING-LIFECYCLE §5.1 A5）。
	// 实现必须只统计成功状态的退款，失败/处理中不占用可退额度。
	SumRefundedForInvoice(ctx context.Context, invoiceID uint64) (int64, error)
	// InsertRefund 写入退款单并返回新 ID。
	//
	// **实现必须对 `(invoice_id, idempotency_key)` 建唯一约束**，冲突时返回
	// 唯一键错误而不是静默返回既有记录：调用方无法区分「新建」与「已存在」，
	// 会把重复退款当成功再次入账。
	//
	// **分摊证据允许为空**（FIN-REFUND-2）：分摊行来自 `finance_consumptions`，
	// 而消费映射只在余额扣款时产生。第三方网关支付的账单没有这类行，
	// 实现若为了通过「分摊必须完整」的校验而伪造分摊，就是把「不知道」
	// 写成了「知道」——那比留空更糟。留空表示该笔退款没有余额消费来源，
	// 财务上合法；非空分摊才必须合计等于退款额。
	//
	// 当 `r.ClearRequiresRefundState` 为 true 时，实现必须在同一事务内
	// 把账单状态 CAS 到 `resolved`（前置状态取 `r.StateFrom`）；
	// 受影响 0 行时回滚整个事务（状态与退款必须同生共死）。
	//
	// 当 `r.MarkInvoiceRefunded` 为 true 时，实现还必须在同一事务内
	// 把账单 `status` 置为 `refunded`、累加 `refund_cents`——
	// 否则「已退款」的账单在 status 上仍显示 `paid`，会被履约逻辑重复开通。
	InsertRefund(ctx context.Context, r *RefundRecord) (uint64, error)
}

// EntitlementRevoker 是「退款前回收权益」的依赖倒置接口。
//
// 由 `cmd/` 注入具体实现（如 sms 域的「撤销短信资源包」）。
//
// **为什么回收必须在落退款单之前**：先退款后回收会留下「钱到账、包还在」的
// 窗口，用户可以在窗口内把权益消耗掉（C-BIL-031c 套利链）。
// 实现必须幂等：同 key 重放时本服务会再次调用（唯一键冲突在插入时才暴露）。
type EntitlementRevoker interface {
	RevokeForInvoice(ctx context.Context, invoiceID uint64, reason string) error
}

// RefundRequest 是退款入参。
type RefundRequest struct {
	InvoiceID uint64
	// AmountCents 是本次退款金额（整数分）。
	AmountCents int64
	Reason      string
	// OperatorID 是操作人；0 表示系统发起（如自动退款失败的补偿尝试）。
	OperatorID uint64
	// IdempotencyKey **必填**：同一笔退款的重试必须复用同一个 key。
	IdempotencyKey string
	// RefundableCents 是该账单**剩余可退**上限（分），由调用方按账单
	// `paid_cents - 已退累计` 计算后传入。
	//
	// 为什么由调用方提供：billing 的账单查询与退款写入可能是不同事务，
	// 本服务只负责在锁内用「累计退款 + 本次 <= 上限」兜底；上限本身的
	// 推导属于账单读取路径。为 0 时拒绝（fail-closed），避免「没传上限
	// 就等于无限可退」。
	RefundableCents int64
	// ClearRequiresRefundState 见 RefundRecord 的同名字段。
	// 普通退款（账单从未打标）应传 false。
	ClearRequiresRefundState bool
	// StateFrom 是状态 CAS 的前置状态（ClearRequiresRefundState 为 true 时有效）。
	StateFrom RequiresRefundState
	// MarkInvoiceRefunded 见 RefundRecord 的同名字段。
	MarkInvoiceRefunded bool
}

// refundReasonMaxLen 是退款原因的最大字节数（与 finance 域口径一致）。
const refundReasonMaxLen = 500

// refundAuditAction 是退款审计动作名。
const refundAuditAction = "billing.invoice.refund"

// RefundService 是退款与权益回收用例——**billing 视角**：以账单为入口，
// 资金动作委托给注入的实现完成。
type RefundService struct {
	repo    RefundRepository
	revoker EntitlementRevoker
	auditor Auditor
	locks   LockManager
}

// NewRefundService 构造退款服务。
//
// **revoker 不得为 nil**：没有权益回收能力时「买包 → 退款 → 包还在」无法阻止。
// 这是刻意的 fail-closed——宁可启动失败，也不要上线一条可被套利的退款通道。
// auditor / locks 同样拒绝 nil：资金操作必须有审计痕迹，且同一账单的退款
// 必须串行（C-BIL-008），缺任何一项都属于配置错误而非可选优化。
func NewRefundService(
	repo RefundRepository,
	revoker EntitlementRevoker,
	auditor Auditor,
	locks LockManager,
) (*RefundService, error) {
	if repo == nil {
		return nil, errors.New("billing: RefundRepository 不能为 nil")
	}
	if revoker == nil {
		return nil, errors.New("billing: EntitlementRevoker 不能为 nil（否则退款可被套利）")
	}
	if auditor == nil {
		return nil, errors.New("billing: Auditor 不能为 nil（退款必须有审计痕迹）")
	}
	if locks == nil {
		return nil, errors.New("billing: LockManager 不能为 nil（同一账单退款必须串行）")
	}
	return &RefundService{repo: repo, revoker: revoker, auditor: auditor, locks: locks}, nil
}

// Create 创建退款单：回收权益 → 落退款单（同事务清除 requires_refund）。
//
// 执行顺序是刻意的，不可调换：
//  1. 幂等键与金额入参校验（fail-closed）
//  2. 账单级锁内读累计退款并校验上限（防「换 key 再退一次」的并发窗口）
//  3. **先**回收权益：回收失败则整笔拒绝，绝不留下「钱退、权益在」的窗口
//  4. **再**写退款单；适配器在同一事务内把 requires_refund_state 置 cleared
//
// 注意：本方法不检查账单状态（PAID/REFUNDED）——那是入口 handler 的职责，
// 且退款单落库时需要账单快照一致性，由适配器在事务内复核。
func (s *RefundService) Create(ctx context.Context, req *RefundRequest) (*RefundRecord, error) {
	if req == nil {
		return nil, errors.New("billing: 退款请求不能为 nil")
	}
	// 幂等键用 trim 后的值判空：纯空白等价于没传，客户端生成器出错时
	// 不能让它退化成「每次请求都算新退款」。
	idempotencyKey := strings.TrimSpace(req.IdempotencyKey)
	if idempotencyKey == "" {
		return nil, errs.New(errs.CodePLTIdempotencyKeyInvalid,
			"退款必须带 Idempotency-Key（否则并发提交会重复退款）")
	}
	if req.InvoiceID == 0 {
		return nil, errs.New(errs.CodeBILInvoiceStatusInvalid, "退款必须关联账单")
	}
	if req.AmountCents <= 0 {
		return nil, errs.New(errs.CodeBILPaymentAmountOutOfRange, "退款金额必须大于 0")
	}
	if req.RefundableCents <= 0 {
		// 与 finance 域同口径：没给上限就拒绝，避免「不传上限 = 无限可退」。
		return nil, errs.New(errs.CodeBILPaymentAmountOutOfRange,
			"退款必须带可退上限 RefundableCents（由账单可退余额计算）")
	}
	if len(req.Reason) > refundReasonMaxLen {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"退款原因超过 %d 字符", refundReasonMaxLen)
	}

	var (
		out             *RefundRecord
		alreadyRefunded int64
	)

	// 账单级锁：Sum 与 Insert 之间必须没有其它退款插入，否则两个并发请求
	// 会各自读到相同的累计值、各自通过上限校验 → 超退。
	lockErr := s.locks.WithInvoiceLock(ctx, req.InvoiceID, func(ctx context.Context) error {
		already, err := s.repo.SumRefundedForInvoice(ctx, req.InvoiceID)
		if err != nil {
			return fmt.Errorf("billing: 读取账单已退累计失败: %w", err)
		}
		if already < 0 {
			// 负数累计只可能来自数据损坏；继续算会让上限校验形同虚设。
			return errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
				"账单 %d 的已退累计为负数（%d），拒绝退款", req.InvoiceID, already)
		}
		if already > req.RefundableCents {
			return errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
				"账单已退 %d 已超过可退上限 %d，拒绝退款", already, req.RefundableCents)
		}
		// 用减法而不是 `already + amount` 比较：两个接近 MaxInt64 的值相加会
		// 回绕成负数，让上限校验直接失效。
		if req.AmountCents > req.RefundableCents-already {
			// 错误详情不复述「已退 + 本次」的合计：该合计正是可能溢出的值。
			return errs.Newf(errs.CodeBILPaymentAmountOutOfRange,
				"退款 %d 超过剩余可退额度（可退上限 %d，已退 %d）",
				req.AmountCents, req.RefundableCents, already)
		}
		alreadyRefunded = already

		// **先回收权益再落退款单**（C-BIL-031c）：回收失败整笔拒绝。
		if rerr := s.revoker.RevokeForInvoice(ctx, req.InvoiceID, req.Reason); rerr != nil {
			// 若回收器返回的本身是业务错误，保留其错误码与语义；
			// 否则归一为「退款需先处理已开通权益」。
			if biz := errs.As(rerr); biz != nil {
				return rerr
			}
			return errs.New(errs.CodeBILRefundRequiresEntitlement,
				"退款前回收权益失败，已拒绝退款（防止「退款后权益仍在」的套利）").
				WithCause(rerr)
		}

		rec := &RefundRecord{
			InvoiceID:                req.InvoiceID,
			AmountCents:              req.AmountCents,
			Reason:                   req.Reason,
			OperatorID:               req.OperatorID,
			IdempotencyKey:           idempotencyKey,
			ClearRequiresRefundState: req.ClearRequiresRefundState,
			StateFrom:                req.StateFrom,
			MarkInvoiceRefunded:      req.MarkInvoiceRefunded,
			CreatedAt:                time.Now().UTC(),
		}
		id, ierr := s.repo.InsertRefund(ctx, rec)
		if ierr != nil {
			// 唯一键冲突 = 同幂等键的退款已存在，这是幂等重放而非新退款。
			// 绝不能继续返回成功——那会让上层误以为完成第二次退款。
			return errs.New(errs.CodeBILInvoiceStatusInvalid,
				"写入退款单失败（若为唯一键冲突，说明该 Idempotency-Key 已存在退款）").
				WithCause(ierr)
		}
		rec.ID = id
		out = rec
		return nil
	})
	if lockErr != nil {
		return nil, lockErr
	}

	// 审计放在锁外：资金事实已经落库，审计失败不应让并发退款被锁拖住；
	// 但必须如实报错，由上层标记「需人工补录」，而不是静默成功。
	detail := fmt.Sprintf(
		"refund_id=%d amount_cents=%d already_refunded_cents=%d refundable_cents=%d requires_refund_state=cleared",
		out.ID, out.AmountCents, alreadyRefunded, req.RefundableCents)
	if aerr := s.auditor.Record(ctx, refundAuditAction, "invoice", req.InvoiceID, detail); aerr != nil {
		return out, errs.New(errs.CodePLTInternal,
			"退款单已落库，但审计写入失败，需人工补录").WithCause(aerr)
	}
	return out, nil
}
