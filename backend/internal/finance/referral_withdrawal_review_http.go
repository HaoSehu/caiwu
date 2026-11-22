package finance

// 推荐提现审核三态的 HTTP 层。
//
//	POST /admin/referral_withdrawals/{id}/approve          → handleAdminApproveReferralWithdrawal
//	POST /admin/referral_withdrawals/{id}/reject           → handleAdminRejectReferralWithdrawal
//	POST /admin/referral_withdrawals/{id}/payment_failures → handleAdminFailReferralWithdrawalPayment
//
// 三者与 `payment_confirmations` 的分工见 `referral_withdrawal_review.go`。
// 成功一律返回 **204 No Content**（契约如此，不能走 200 信封）。
//
// # 为什么三个 handler 各自写而不是抽成公共函数
//
// 请求体不同（approve 无体、另两个要 reason），错误字段不同，
// 而且每个 handler 只有十几行。抽成带回调的公共函数会让「这个端点到底
// 校验了什么」需要在两个文件之间来回看——资金端点不值得为省 30 行这样做。

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// rejectOrFailBody 是 reject / payment_failures 的请求体。
type rejectOrFailBody struct {
	Reason string `json:"reason"`
}

// handleAdminApproveReferralWithdrawal 处理
// POST /admin/referral_withdrawals/{id}/approve。
func (h *Handler) handleAdminApproveReferralWithdrawal(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}
	if h.referralWithdrawalActions == nil {
		h.writeError(w, r, errs.New(errs.CodePLTNotFound, "推荐提现审核尚未接线"))
		return
	}
	if err := requireIdempotencyKey(r); err != nil {
		h.writeError(w, r, err)
		return
	}
	id, err := positiveUint64(chi.URLParam(r, "id"), "id")
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	operatorID, err := h.claimsSubjectID(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	// 契约里 approve 没有请求体；仍解码一次以拒绝「带了未知字段」的请求，
	// 避免调用方以为传了参数（例如误传 reason）而实际被忽略。
	if derr := httpx.DecodeJSON(w, r, &struct{}{}, 0); derr != nil {
		h.writeError(w, r, derr)
		return
	}

	if aerr := h.referralWithdrawalActions.Approve(ctx, &ApproveRequest{
		ID:             id,
		OperatorID:     operatorID,
		IdempotencyKey: strings.TrimSpace(r.Header.Get("Idempotency-Key")),
	}); aerr != nil {
		h.writeError(w, r, aerr)
		return
	}
	httpx.NoContent(w)
}

// handleAdminRejectReferralWithdrawal 处理
// POST /admin/referral_withdrawals/{id}/reject。
func (h *Handler) handleAdminRejectReferralWithdrawal(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}
	if h.referralWithdrawalActions == nil {
		h.writeError(w, r, errs.New(errs.CodePLTNotFound, "推荐提现审核尚未接线"))
		return
	}
	if err := requireIdempotencyKey(r); err != nil {
		h.writeError(w, r, err)
		return
	}
	id, err := positiveUint64(chi.URLParam(r, "id"), "id")
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	operatorID, err := h.claimsSubjectID(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	var body rejectOrFailBody
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		h.writeError(w, r, derr)
		return
	}

	if rerr := h.referralWithdrawalActions.Reject(ctx, &RejectRequest{
		ID:             id,
		OperatorID:     operatorID,
		IdempotencyKey: strings.TrimSpace(r.Header.Get("Idempotency-Key")),
		Reason:         body.Reason,
	}); rerr != nil {
		h.writeError(w, r, rerr)
		return
	}
	httpx.NoContent(w)
}

// handleAdminFailReferralWithdrawalPayment 处理
// POST /admin/referral_withdrawals/{id}/payment_failures。
func (h *Handler) handleAdminFailReferralWithdrawalPayment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}
	if h.referralWithdrawalActions == nil {
		h.writeError(w, r, errs.New(errs.CodePLTNotFound, "推荐提现审核尚未接线"))
		return
	}
	if err := requireIdempotencyKey(r); err != nil {
		h.writeError(w, r, err)
		return
	}
	id, err := positiveUint64(chi.URLParam(r, "id"), "id")
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	operatorID, err := h.claimsSubjectID(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	var body rejectOrFailBody
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		h.writeError(w, r, derr)
		return
	}

	if ferr := h.referralWithdrawalActions.FailPayment(ctx, &FailPaymentRequest{
		ID:             id,
		OperatorID:     operatorID,
		IdempotencyKey: strings.TrimSpace(r.Header.Get("Idempotency-Key")),
		Reason:         body.Reason,
	}); ferr != nil {
		h.writeError(w, r, ferr)
		return
	}
	httpx.NoContent(w)
}
