package referral

// 会员提现申请（`POST /client/referral/withdrawals`）。
//
// # 为什么这条路径必须跨域协作而不是全在本域
//
// 提现要动两处**独立的资金事实**：
//
//  1. `referral_accounts` 的「可提现 → 提现处理中」搬移（归 finance 域
//     的 `ReferralService.RequestWithdrawal`，带行锁 + 乐观锁 + 审计）；
//  2. `referral_referral_withdrawals` 的建单（归本域）。
//
// 两者必须在**同一事务**内：只搬余额不建单，钱进了「处理中」却无人审批；
// 只建单不搬余额，可提现余额没减少，同一笔钱能重复申请。
//
// 因此本用例接收一个 `WithdrawalLedger` 能力接口（由 cmd/ 注入 finance 的
// 实现），并按「先锁余额 → 再建单」的顺序执行——反过来会让两个并发请求
// 都先建成单、再各自扣余额，第二个会因余额不足失败，但**单已经建了**，
// 需要额外补偿。先锁余额则第二个请求在余额判定处就失败，无残留。
//
// # 幂等
//
// 契约要求 `Idempotency-Key`。幂等由 `finance.OperationService` 在外层
// 承担（与其它资金写端点同口径）；本用例额外依赖 `uk_pending_user`：
// 同一会员最多一张待审单，重复提交撞 1062 → 409，而不是排出两张单。
//
// 两层不是冗余：幂等键防「同一请求重试」，唯一键防「用户连点两次生成
// 两个不同的幂等键」。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// WithdrawalLedger 是提现申请需要的 finance 侧能力。
//
// 由 `cmd/adapter` 用 `finance.ReferralService` 实现并注入。本域不 import
// finance（域隔离硬规则），因此定义自己的消费方接口。
type WithdrawalLedger interface {
	// MoveToPending 把 cents 从可提现搬到提现处理中，返回搬移后的账户。
	//
	// 余额不足返回 `ErrInsufficientReferralAvailable`。
	MoveToPending(ctx context.Context, userID uint64, cents int64) error
	// RollbackPending 把 cents 从处理中退回可提现（建单失败时补偿）。
	RollbackPending(ctx context.Context, userID uint64, cents int64) error
}

// ErrInsufficientReferralAvailable 表示可提现余额不足。
var ErrInsufficientReferralAvailable = errors.New("referral: 可提现余额不足")

// ErrWithdrawalPendingExists 表示该会员已有一张待审提现单。
var ErrWithdrawalPendingExists = errors.New("referral: 已有待审核的提现申请")

// WithdrawalWriteRepository 是提现单写入契约。
type WithdrawalWriteRepository interface {
	// CreateWithdrawal 建单并回填 ID；撞 uk_pending_user 返回
	// `ErrWithdrawalPendingExists`。
	CreateWithdrawal(ctx context.Context, in WithdrawalCreate) (*Withdrawal, error)
	// ReceiverSnapshot 读会员绑定的支付宝收款信息快照。
	//
	// 未绑定返回空串（由上层返回 422「请先绑定支付宝」）。
	ReceiverSnapshot(ctx context.Context, userID uint64) (accountName, accountNo string, err error)
	// InTx 在一个事务内执行 fn。
	InTx(ctx context.Context, fn func(context.Context) error) error
}

// WithdrawalCreate 是建单入参。
type WithdrawalCreate struct {
	UserID      uint64
	AmountCents int64
	Method      string
	AccountName string
	AccountNo   string
	TraceID     string
	Remark      string
}

// WithdrawalRequest 是提现申请入参（handler 从请求体构造）。
type WithdrawalRequest struct {
	AmountCents int64
	// Remark 是可选备注。
	Remark string
	// TraceID 由 handler 从幂等键派生：同一幂等键必得同一 trace_id，
	// 使「重试」在建单层也能被 uk_trace 挡住。
	TraceID string
}

// CreateWithdrawal 受理一笔提现申请。
//
// 执行顺序（顺序即正确性）：
//
//  1. 校验金额 > 0；
//  2. 读收款账户快照（未绑定 → 422，不消耗余额）；
//  3. 事务内：搬余额（行锁）→ 建单 → 提交；
//  4. 建单失败则回滚事务，余额搬移一并撤销。
//
// 步骤 2 必须在事务外：读快照是纯读，放进事务会扩大锁范围而无收益。
func (s *Service) CreateWithdrawal(ctx context.Context, userID uint64, req WithdrawalRequest) (*Withdrawal, error) {
	if s == nil || s.memberWrite == nil || s.withdrawLedger == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"referral: 提现写路径未接线（MemberOverviewRepository / WithdrawalLedger 为 nil）")
	}
	if userID == 0 {
		return nil, errs.New(errs.CodeIDNForbidden, "缺少有效的用户身份")
	}
	if req.AmountCents <= 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "提现金额必须大于 0")
	}
	if strings.TrimSpace(req.TraceID) == "" {
		return nil, errs.New(errs.CodePLTInternal, "提现缺少链路追踪号（由幂等键派生）")
	}

	accountName, accountNo, err := s.memberWrite.ReceiverSnapshot(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("referral: 读取收款账户失败: %w", err)
	}
	if accountNo == "" {
		return nil, errs.New(errs.CodePLTValidationFailed, "请先绑定支付宝账户后再申请提现").
			WithCause(errs.New(errs.CodePLTValidationFailed, ""))
	}
	if strings.TrimSpace(accountName) == "" {
		return nil, errs.New(errs.CodeREFReceiverNameMissing,
			"请先完成实名认证或补全收款人姓名后再申请提现")
	}

	var created *Withdrawal
	txErr := s.memberWrite.InTx(ctx, func(txCtx context.Context) error {
		// 先锁余额：并发请求在这里串行化，第二个会在余额判定处失败，
		// 而不是先建出一张单再回滚（后者需要补偿，容易漏）。
		if moveErr := s.withdrawLedger.MoveToPending(txCtx, userID, req.AmountCents); moveErr != nil {
			if errors.Is(moveErr, ErrInsufficientReferralAvailable) {
				return errs.New(errs.CodeREFInsufficientAvailable, "可提现余额不足")
			}
			return fmt.Errorf("referral: 搬移可提现余额失败: %w", moveErr)
		}
		w, createErr := s.memberWrite.CreateWithdrawal(txCtx, WithdrawalCreate{
			UserID:      userID,
			AmountCents: req.AmountCents,
			Method:      "alipay",
			AccountName: accountName,
			AccountNo:   accountNo,
			TraceID:     req.TraceID,
			Remark:      strings.TrimSpace(req.Remark),
		})
		if createErr != nil {
			// 事务会回滚，余额搬移一并撤销——无需显式补偿。
			if errors.Is(createErr, ErrWithdrawalPendingExists) {
				return errs.New(errs.CodeREFWithdrawalPending, "已有待审核的提现申请，请等待处理完成")
			}
			return fmt.Errorf("referral: 创建提现单失败: %w", createErr)
		}
		created = w
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}
	return created, nil
}

// minWithdrawalCents 是起提金额。
//
// 旧库 `ReferralService::MIN_WITHDRAW` 为 1000 分（¥10）；低于此值不值得
// 走一次人工打款。
const minWithdrawalCents = 1000

// ValidateWithdrawalAmount 校验起提金额，供 handler 在进入事务前使用。
func ValidateWithdrawalAmount(cents int64) error {
	if cents <= 0 {
		return errs.New(errs.CodePLTValidationFailed, "提现金额必须大于 0")
	}
	if cents < minWithdrawalCents {
		return errs.Newf(errs.CodeREFWithdrawalBelowMin,
			"提现金额低于起提额（最低 %d 分）", minWithdrawalCents)
	}
	return nil
}

// 编译期断言：time 在签名中出现，避免误删 import。
var _ = time.Time{}
