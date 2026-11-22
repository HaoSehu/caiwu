package finance

// 推荐提现的审核三态：通过 / 拒绝 / 打款失败。
//
// # 与 ConfirmPayment 的区别
//
// `ConfirmPayment`（打款确认）**只改单据状态**：钱在申请时已从
// `available` 进 `pending_withdrawal`，审核通过时再进 `withdrawn`，
// 确认打款只是回填凭证。而本文件的三个动作中：
//
//	approve  → 不动余额（钱已在 pending_withdrawal，只是解除打款限制）
//	reject   → pending_withdrawal 退回 available
//	fail     → pending_withdrawal 退回 available
//
// **approve 不动余额这一点最容易写错**：若审核也扣一次，同一笔钱会被扣两次。
//
// # 为什么三个动作共用一个执行器
//
// 它们的骨架完全相同（幂等键 → 行锁读单 → 校验来源状态 → CAS 改单 →
// 可选退余额 → 审计），差异只有「允许的来源状态」「目标状态」「是否退钱」。
// 写三份几乎相同的代码，迟早在「来源状态集合」这类细节上分叉——
// 而分叉在资金路径上意味着某个动作能处理它不该处理的状态。
//
// # 退余额必须在同一事务
//
// 「改单」与「退钱」要么都成功要么都回滚。分开做会出现「单已拒绝但钱还
// 挂在处理中」或「钱退回了但单还是待处理」——两者都需要人工对账才能修。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// maxReferralReasonRunes 是拒绝/失败原因的长度上限（契约 500）。
const maxReferralReasonRunes = 500

// 幂等作用域：三个动作各自独立，否则同一 key 打在不同动作上会被当成重放。
const (
	referralWithdrawApproveScope = "finance.referral_withdrawal.approve"
	referralWithdrawRejectScope  = "finance.referral_withdrawal.reject"
	referralWithdrawFailScope    = "finance.referral_withdrawal.fail_payment"
)

// ApproveRequest 是「审核通过」的入参。
type ApproveRequest struct {
	ID             uint64
	OperatorID     uint64
	IdempotencyKey string
}

// RejectRequest 是「拒绝」的入参。
type RejectRequest struct {
	ID             uint64
	OperatorID     uint64
	IdempotencyKey string
	Reason         string
}

// FailPaymentRequest 是「标记打款失败」的入参。
type FailPaymentRequest struct {
	ID             uint64
	OperatorID     uint64
	IdempotencyKey string
	Reason         string
}

// Approve 审核通过：pending → approved，并把金额从 pending_withdrawal 结转为 withdrawn。
//
// **只允许从 `pending` 迁入**（不再接受 `failed`）：
// 打款失败（FailPayment）已把钱从 pending_withdrawal 退回 available；若再对这张
// 失败单 approve，钱会「已退回可提现」又「线下再打一次」——用户双重得款。
// 失败后重发必须由会员重新发起一笔新提现（重新 available → pending）。
//
// **审核通过即结算**：pending_withdrawal → withdrawn。钱在申请时已冻结，通过即
// 视为已提现；ConfirmPayment（打款确认）只回填凭证、不再动余额。
func (s *ReferralWithdrawalActionService) Approve(ctx context.Context, req *ApproveRequest) error {
	if req == nil {
		return errors.New("finance: 审核通过入参不能为 nil")
	}
	if req.ID == 0 {
		return invalidField("id", "必须是正整数")
	}
	if req.OperatorID == 0 {
		return errs.New(errs.CodeIDNForbidden, "审核操作必须记录操作人")
	}
	key := strings.TrimSpace(req.IdempotencyKey)
	if key == "" {
		return errs.New(errs.CodePLTIdempotencyKeyInvalid, "审核通过必须提供 Idempotency-Key").
			WithFields(errs.FieldError{Field: "Idempotency-Key", Message: "缺失"})
	}
	operator, err := s.operatorName(ctx, req.OperatorID)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(struct {
		ID uint64 `json:"id"`
	}{ID: req.ID})
	if err != nil {
		return fmt.Errorf("finance: 序列化审核通过摘要失败: %w", err)
	}
	return s.runStatusAction(ctx, statusActionInput{
		Scope:      referralWithdrawApproveScope,
		Key:        key,
		Payload:    payload,
		OperatorID: req.OperatorID,
		Operator:   operator,
		ID:         req.ID,
		Action:     ReferralWithdrawalActionApproved,
		From:       []int8{referralWithdrawalStatusPendingDB},
		To:         referralWithdrawalStatusApprovedDB,
		Money:      moneySettle,
	})
}

// Reject 拒绝提现：pending/approved → rejected，并把钱退回可提现。
func (s *ReferralWithdrawalActionService) Reject(ctx context.Context, req *RejectRequest) error {
	if req == nil {
		return errors.New("finance: 拒绝入参不能为 nil")
	}
	if req.ID == 0 {
		return invalidField("id", "必须是正整数")
	}
	if req.OperatorID == 0 {
		return errs.New(errs.CodeIDNForbidden, "拒绝操作必须记录操作人")
	}
	reason, err := validReason(req.Reason)
	if err != nil {
		return err
	}
	key := strings.TrimSpace(req.IdempotencyKey)
	if key == "" {
		return errs.New(errs.CodePLTIdempotencyKeyInvalid, "拒绝必须提供 Idempotency-Key").
			WithFields(errs.FieldError{Field: "Idempotency-Key", Message: "缺失"})
	}
	operator, err := s.operatorName(ctx, req.OperatorID)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(struct {
		ID     uint64 `json:"id"`
		Reason string `json:"reason"`
	}{ID: req.ID, Reason: reason})
	if err != nil {
		return fmt.Errorf("finance: 序列化拒绝摘要失败: %w", err)
	}
	return s.runStatusAction(ctx, statusActionInput{
		Scope:      referralWithdrawRejectScope,
		Key:        key,
		Payload:    payload,
		OperatorID: req.OperatorID,
		Operator:   operator,
		ID:         req.ID,
		Action:     ReferralWithdrawalActionRejected,
		From:       []int8{referralWithdrawalStatusPendingDB, referralWithdrawalStatusApprovedDB},
		To:         referralWithdrawalStatusRejectedDB,
		Money:      moneyReturn,
		Reason:     reason,
	})
}

// FailPayment 标记打款失败：approved → failed，并把钱退回可提现。
//
// 只接受 `approved`：还没审核就宣布打款失败是运营误操作，应被挡住而不是
// 当成拒绝处理（两者的状态机位置不同，混用会让报表失真）。
func (s *ReferralWithdrawalActionService) FailPayment(ctx context.Context, req *FailPaymentRequest) error {
	if req == nil {
		return errors.New("finance: 标记打款失败入参不能为 nil")
	}
	if req.ID == 0 {
		return invalidField("id", "必须是正整数")
	}
	if req.OperatorID == 0 {
		return errs.New(errs.CodeIDNForbidden, "标记打款失败必须记录操作人")
	}
	reason, err := validReason(req.Reason)
	if err != nil {
		return err
	}
	key := strings.TrimSpace(req.IdempotencyKey)
	if key == "" {
		return errs.New(errs.CodePLTIdempotencyKeyInvalid, "标记打款失败必须提供 Idempotency-Key").
			WithFields(errs.FieldError{Field: "Idempotency-Key", Message: "缺失"})
	}
	operator, err := s.operatorName(ctx, req.OperatorID)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(struct {
		ID     uint64 `json:"id"`
		Reason string `json:"reason"`
	}{ID: req.ID, Reason: reason})
	if err != nil {
		return fmt.Errorf("finance: 序列化打款失败摘要失败: %w", err)
	}
	return s.runStatusAction(ctx, statusActionInput{
		Scope:      referralWithdrawFailScope,
		Key:        key,
		Payload:    payload,
		OperatorID: req.OperatorID,
		Operator:   operator,
		ID:         req.ID,
		Action:     ReferralWithdrawalActionFailed,
		From:       []int8{referralWithdrawalStatusApprovedDB},
		To:         referralWithdrawalStatusFailedDB,
		Money:      moneyReturn,
		Reason:     reason,
	})
}

// validReason 校验拒绝/失败原因（契约 5..500 字符）。
func validReason(raw string) (string, error) {
	reason := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(reason)
	if n < 5 || n > maxReferralReasonRunes {
		return "", invalidField("reason",
			fmt.Sprintf("长度必须在 5..%d 字符之间", maxReferralReasonRunes))
	}
	return reason, nil
}

// statusActionInput 是三个状态动作的公共入参。
type statusActionInput struct {
	Scope      string
	Key        string
	Payload    []byte
	OperatorID uint64
	Operator   string
	ID         uint64
	Action     string
	// From 是允许的来源状态；不在其中即 409（已被别人处理）。
	From []int8
	// To 是目标状态。
	To int8
	// Money 描述本动作对推荐账户余额的影响。三选一：
	//   - moneyNone：不动余额（如 approve 之外的纯状态动作）
	//   - moneyReturn：pending_withdrawal 退回 available（reject / fail）
	//   - moneySettle：pending_withdrawal 结转 withdrawn（approve）
	Money withdrawalMoneyEffect
	// Reason 是拒绝/失败原因，写进 remark。
	Reason string
}

// withdrawalMoneyEffect 是状态动作对余额的影响方式。
//
// 只描述「方向」，不描述「从哪一列扣」——来源列由改单前的单据状态决定：
//   - pending 态的单：钱在 pending_withdrawal；
//   - approved 态的单（已 approve 并结算）：钱在 withdrawn。
//
// approve 之外的退回动作，来源列必须按实际状态选，否则会扣错列
// （某列变负或凭空多钱）。
type withdrawalMoneyEffect int

const (
	// moneyNone 不动余额。
	moneyNone withdrawalMoneyEffect = iota
	// moneyReturn 把金额退回 available（reject / fail）。来源列按状态选：
	// pending → pending_withdrawal；approved → withdrawn。
	moneyReturn
	// moneySettle 把金额从 pending_withdrawal 结转为 withdrawn（approve）。
	moneySettle
)

// runStatusAction 执行「幂等 → 事务（锁单 → 校验 → 改单 → 退余额）→ 审计」。
func (s *ReferralWithdrawalActionService) runStatusAction(ctx context.Context, in statusActionInput) error {
	res, err := s.ops.Begin(ctx, &Operation{
		Scope:       in.Scope,
		ActorType:   "admin",
		ActorID:     in.OperatorID,
		RequestKey:  in.Key,
		RequestHash: HashRequest(in.Scope, in.Payload),
		Status:      OpProcessing,
	})
	if err != nil {
		return err
	}
	if res.Replay != nil {
		// 同键同摘要且已成功：首次已经处理过，直接返回成功（204）。
		return nil
	}

	wd, txErr := s.statusInTx(ctx, in)
	if txErr != nil {
		if ferr := s.ops.Fail(ctx, res.ID, txErr); ferr != nil {
			return errors.Join(txErr, fmt.Errorf("finance: 标记提现动作幂等失败: %w", ferr))
		}
		return txErr
	}

	if serr := s.ops.Succeed(ctx, res.ID, nil); serr != nil {
		trace := errs.RequestIDFromContext(ctx)
		if trace == "" {
			trace = fmt.Sprintf("referral-withdrawal-%s-%d", in.Action, in.ID)
		}
		if aerr := s.ops.AckPending(ctx, res.ID, trace); aerr != nil {
			return errors.Join(serr,
				fmt.Errorf("finance: 提现动作已提交但幂等终态与 ack_pending 均写入失败，需人工核对: %w", aerr))
		}
		return errs.New(errs.CodeFINConcurrentModified,
			"提现动作已提交，但幂等终态记录失败，已转人工核销")
	}

	detail := fmt.Sprintf("推荐提现%s：单号 %d，用户 %d，金额 %d 分，操作人 %s，原链路 %s",
		statusActionLabel(in.Action), wd.ID, wd.UserID, wd.AmountCents, in.Operator, wd.TraceID)
	if in.Reason != "" {
		detail += "，原因：" + in.Reason
	}
	s.audit(ctx, &ReferralWithdrawalAudit{
		ActorType: "admin",
		ActorID:   in.OperatorID,
		ActorName: in.Operator,
		Action:    in.Action,
		TargetID:  in.ID,
		Detail:    detail,
	})
	return nil
}

// statusInTx 是状态动作的事务体。
func (s *ReferralWithdrawalActionService) statusInTx(ctx context.Context, in statusActionInput) (*ReferralWithdrawalDetail, error) {
	var result *ReferralWithdrawalDetail
	err := s.repo.InTx(ctx, func(txCtx context.Context) error {
		wd, err := s.repo.GetForUpdate(txCtx, in.ID)
		if err != nil {
			return err
		}
		if !containsStatus(in.From, wd.StatusDB) {
			return errs.Newf(errs.CodeFINConcurrentModified,
				"当前状态（%s）不允许该操作，请刷新后重试",
				ReferralWithdrawalStatusFromDB(wd.StatusDB))
		}

		affected, merr := s.repo.MarkStatus(txCtx, &MarkWithdrawalStatus{
			ID:          wd.ID,
			From:        wd.StatusDB,
			To:          in.To,
			Reason:      in.Reason,
			Operator:    in.Operator,
			ProcessedAt: s.clock().UTC(),
		})
		if merr != nil {
			return merr
		}
		if affected == 0 {
			return errs.New(errs.CodeFINConcurrentModified,
				"该提现申请已被其他管理员处理，请刷新后重试")
		}

		// 余额影响必须与改单在同一事务内（已持有单据行锁）。
		// 来源列由「改单前的状态」决定：pending 的单钱在 pending_withdrawal，
		// approved 的单（已结算）钱在 withdrawn。
		switch in.Money {
		case moneySettle:
			// approve：pending_withdrawal → withdrawn。
			if serr := s.repo.SettlePendingToWithdrawn(txCtx, wd.UserID, wd.AmountCents); serr != nil {
				return serr
			}
		case moneyReturn:
			// reject / fail：把钱退回 available，来源列按改单前状态选。
			if wd.StatusDB == referralWithdrawalStatusApprovedDB {
				// 已结算（钱在 withdrawn）：withdrawn → available。
				if rerr := s.repo.ReturnWithdrawnToAvailable(txCtx, wd.UserID, wd.AmountCents); rerr != nil {
					return rerr
				}
			} else {
				// 未结算（钱在 pending_withdrawal）：pending_withdrawal → available。
				if rerr := s.repo.ReturnPendingToAvailable(txCtx, wd.UserID, wd.AmountCents); rerr != nil {
					return rerr
				}
			}
		case moneyNone:
			// 不动余额。
		}
		result = wd
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// containsStatus 报告 status 是否在集合内。
func containsStatus(set []int8, status int8) bool {
	for _, v := range set {
		if v == status {
			return true
		}
	}
	return false
}

// statusActionLabel 把动作常量翻成中文（只用于审计正文）。
func statusActionLabel(action string) string {
	switch action {
	case ReferralWithdrawalActionApproved:
		return "审核通过"
	case ReferralWithdrawalActionRejected:
		return "审核拒绝"
	case ReferralWithdrawalActionFailed:
		return "标记打款失败"
	default:
		return action
	}
}
