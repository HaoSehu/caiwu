// 短信送达回执（上游 → 我们）。
//
// # 为什么需要这个入口（当前是**骨架**）
//
// 业务发送的计费口径目前是「上游接受数」（`billable_count = accepted`），
// 这不是「送达」：网关只返回聚合的 accepted/rejected，拿不到逐号码结果，
// 更拿不到送达。真正的送达计费要靠上游在投递完成后回调我们。
//
// 本文件把这个回调入口的**骨架**搭好：报文解析、状态映射、幂等与
// 计费重算的逻辑都已就位，缺的只有两件外部条件：
//
//  1. **上游网关支持送达回调**（多数厂商提供，需在控制台开启并配置回调地址）；
//  2. **回调验签**（与发短信一样需要共享密钥或公钥，需厂商文档）。
//
// 因此装配层在验签器未注入时，端点返回 501 + 明确的解除条件——
// 与 `webhooks.verification` 同一裁决：宁可 501 也不伪造成功。
//
// # 为什么回执必须能**重算计费**
//
// 送达是异步且可能乱序的：先收到「已送达 3 条」，再收到「第 4 条失败」。
// 若只做「更新状态」而不重算计费，用户会先按 3 条计费、后到的失败永远
// 退不回来。因此回执应用后必须重算该批次的 billable_count 并退差额。
package sms

import (
	"context"
	"errors"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ReceiptStatus 是上游给出的送达状态。
//
// **只用三态**：delivered / failed / unknown。
// 上游的细分状态（expired / rejected / undeliverable…）由适配器映射到这里，
// 本域不引入厂商词表。
type ReceiptStatus string

const (
	// ReceiptDelivered 已送达（计费）。
	ReceiptDelivered ReceiptStatus = "delivered"
	// ReceiptFailed 未送达（不计费）。
	ReceiptFailed ReceiptStatus = "failed"
	// ReceiptUnknown 上游给了无法识别的状态：**保持原状态不变**，
	// 绝不当作送达（那会凭空计费），也不当作失败（那会凭空退费）。
	ReceiptUnknown ReceiptStatus = "unknown"
)

// Valid 报告状态是否为本域认识的取值。
func (s ReceiptStatus) Valid() bool {
	switch s {
	case ReceiptDelivered, ReceiptFailed, ReceiptUnknown:
		return true
	}
	return false
}

// SmsReceiptInput 是一条回执。
type SmsReceiptInput struct {
	// UserID 来自 HMAC 身份（密钥归属用户），不从报文取——否则任意密钥
	// 都能改他人批次的计费。
	UserID uint64
	// BatchNo 是**我方批次号**（`sms_messages.message_id`）。
	//
	// 上游回执里通常既有自己的 message id，也有我们提交时给的批次号；
	// 后者是唯一能可靠关联回来的键（上游 id 可能被截断/改写）。
	BatchNo string
	// Seq 是号码在批次内的序号；nil 表示上游只给了聚合结果。
	Seq *int
	// ProviderCode 是上游的错误码（成功时为空）。
	ProviderCode string
	// Status 是映射后的送达状态。
	Status ReceiptStatus
	// OccurredAt 是上游给出的送达时刻；零值时用收到时刻。
	OccurredAt time.Time
}

// Validate 校验回执入参。
func (r *SmsReceiptInput) Validate() error {
	if r == nil {
		return errs.New(errs.CodePLTValidationFailed, "sms: 回执不能为 nil")
	}
	if r.UserID == 0 {
		return errs.New(errs.CodeIDNForbidden, "缺少有效的用户身份")
	}
	if r.BatchNo == "" {
		return errs.New(errs.CodePLTValidationFailed, "缺少批次号（batch_no）")
	}
	if len(r.BatchNo) > 24 {
		// 对齐 `sms_messages.message_id VARCHAR(24)`
		return errs.New(errs.CodePLTValidationFailed, "批次号过长")
	}
	if !r.Status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "未知的送达状态 %q", r.Status)
	}
	if r.Seq != nil && *r.Seq < 0 {
		return errs.New(errs.CodePLTValidationFailed, "seq 不能为负")
	}
	if len(r.ProviderCode) > 32 {
		// 对齐 `sms_message_recipients.provider_code VARCHAR(32)`
		return errs.New(errs.CodePLTValidationFailed, "上游错误码过长")
	}
	return nil
}

// ReceiptOutcome 是应用结果（供审计与单测断言；HTTP 层一律 204）。
type ReceiptOutcome string

const (
	// ReceiptApplied 状态已更新。
	ReceiptApplied ReceiptOutcome = "applied"
	// ReceiptIgnored 无需变更（重复回执 / 状态未变 / unknown）。
	ReceiptIgnored ReceiptOutcome = "ignored"
	// ReceiptNoBatch 批次不存在或不属于该用户。
	ReceiptNoBatch ReceiptOutcome = "no_batch"
)

// SmsReceiptStore 是回执的持久化契约。
//
// # 实现方必须保证的三件事
//
//  1. **归属**：`(user_id, batch_no)` 双条件定位批次，查不到返回
//     `ReceiptNoBatch`——不区分「不存在」与「不属于你」，避免探测他人批次。
//  2. **不倒退**：已 `success` 的收件人收到 `failed` 回执时不改状态
//     （送达是终态；迟到的失败回执通常是上游重试队列的旧消息）。
//  3. **重算计费**：更新收件人后必须重算该批次的 `billable_count`
//     与 `balance_cost_cents`，并把差额退回（按量改金额、资源包回补条数）。
//     只改状态不重算 = 迟到的回执永远退不回钱。
type SmsReceiptStore interface {
	ApplyReceipt(ctx context.Context, in *SmsReceiptInput) (ReceiptOutcome, error)
}

// SmsReceiptService 是回执用例层。
type SmsReceiptService struct {
	store SmsReceiptStore
}

// NewSmsReceiptService 构造。
func NewSmsReceiptService(store SmsReceiptStore) (*SmsReceiptService, error) {
	if store == nil {
		return nil, errors.New("sms: SmsReceiptStore 不能为 nil")
	}
	return &SmsReceiptService{store: store}, nil
}

// Apply 应用一条回执。
func (s *SmsReceiptService) Apply(ctx context.Context, in *SmsReceiptInput) (ReceiptOutcome, error) {
	if s == nil || s.store == nil {
		return ReceiptIgnored, errs.New(errs.CodePLTInternal, "sms: 回执服务未初始化")
	}
	if err := in.Validate(); err != nil {
		return ReceiptIgnored, err
	}
	// unknown 状态直接忽略，不落库：上游给了无法识别的值，
	// 任何一侧的推断都会造成错计费或错退费。
	if in.Status == ReceiptUnknown {
		return ReceiptIgnored, nil
	}
	return s.store.ApplyReceipt(ctx, in)
}
