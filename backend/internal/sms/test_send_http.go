package sms

// 控制台测试发送的 HTTP 层（`POST /client/sms/test_sends`）。
//
// 契约：`Idempotency-Key` 必填（资金/触达类写操作）；响应 **202 Accepted**
// （上游受理即返回，不等投递结果——真实投递是异步的）。
//
// # 为什么是 202 而不是 201
//
// 201 意味着「资源已就绪」，而短信在返回时通常还没送达。202 表达
// 「已受理，结果稍后查」——语义上更准确，也避免客户端把 201 误读成
// 「已经发了」。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// testSendBody 是请求体。
type testSendBody struct {
	SignatureID string            `json:"signature_id"`
	TemplateID  string            `json:"template_id"`
	Phones      []string          `json:"phones"`
	Variables   map[string]string `json:"variables"`
}

// testSendResponse 是 202 的响应体。
//
// 返回 `message_id` 让客户端能马上去列表里查这一批——否则「已受理」
// 之后无从追踪。
type testSendResponse struct {
	MessageID string `json:"message_id"`
	BatchID   string `json:"batch_id"`
	Accepted  int    `json:"accepted"`
}

// MountTestSend 注册测试发送路由。
//
// 装配层负责套 `requireAuth(client)`。**单独一个 Mount**：它与
// `MountClient` 的写路径依赖不同的能力（TestSender vs Provider），
// 合在一起会让「没配上游网关」连带关掉签名/模板 CRUD。
func (h *WriteHandler) MountTestSend(r chi.Router) {
	r.Post("/client/sms/test_sends", h.handleTestSend)
}

// handleTestSend 处理 POST /client/sms/test_sends。
func (h *WriteHandler) handleTestSend(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTIdempotencyKeyInvalid,
			"测试发送必须提供 Idempotency-Key").
			WithFields(errs.FieldError{Field: "Idempotency-Key", Message: "缺失"}))
		return
	}

	var body testSendBody
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}
	sigID, err := parseUint64Field(body.SignatureID, "signature_id")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	tplID, err := parseUint64Field(body.TemplateID, "template_id")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	// 摘要用于「同键不同内容」判定：必须覆盖所有影响结果的字段。
	payload, merr := json.Marshal(body)
	if merr != nil {
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "无法计算请求摘要"))
		return
	}
	sum := sha256.Sum256(payload)

	batchID, serr := h.svc.SendTest(ctx, userID, TestSendInput{
		SignatureID:    sigID,
		TemplateID:     tplID,
		Phones:         body.Phones,
		Variables:      body.Variables,
		IdempotencyKey: key,
		RequestHash:    hex.EncodeToString(sum[:]),
	})
	if serr != nil {
		h.writeTestSendError(w, r, serr)
		return
	}
	httpx.WriteJSON(w, http.StatusAccepted, testSendResponse{
		MessageID: "", // 批次号在批次行上；这里用 ID 即可定位
		BatchID:   strconv.FormatUint(batchID, 10),
		Accepted:  len(body.Phones),
	})
}

// writeTestSendError 把域错误映射成 HTTP。
//
// 顺序：业务哨兵 → 其余交给 errs.WriteProblem（它按 *errs.Error 的码表映射）。
func (h *WriteHandler) writeTestSendError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrSignatureNotApproved), errors.Is(err, ErrTemplateNotApproved):
		// 用户该去提审，不是服务端故障。
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed, err.Error()))
	case errors.Is(err, ErrIdempotencyConflict):
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNConflict,
			"该 Idempotency-Key 已用于不同内容的请求"))
	case errors.Is(err, ErrSignatureNotFound), errors.Is(err, ErrTemplateNotFound):
		// 不存在与无权访问同形（反枚举）。
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "签名或模板不存在"))
	default:
		errs.WriteProblem(w, r, err)
	}
}

// parseUint64Field 解析十进制字符串形式的 ID。
func parseUint64Field(raw, field string) (uint64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errs.New(errs.CodePLTValidationFailed, field+" 不能为空").
			WithFields(errs.FieldError{Field: field, Message: "缺失"})
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil || v == 0 {
		return 0, errs.New(errs.CodePLTValidationFailed, field+" 必须是正整数").
			WithFields(errs.FieldError{Field: field, Message: "非法"})
	}
	return v, nil
}

// 编译期断言：context 在签名中出现，避免误删 import。
var _ = context.Background
