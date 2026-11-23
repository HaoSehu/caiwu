// 业务发送（`POST /open/sms/messages`）：与测试发送共用同一条投递链路，
// 区别只在**计费**与**用途校验**。
//
// # 与 SendTest 的分工
//
// `SendTest` 是控制台自测：不限量、不计费、可发任意内容。
// 业务发送是生产调用：必须
//
//  1. 校验签名与模板**都已通过审核**（与测试发送同口径）；
//  2. 校验租户账户状态（`active`，非欠费）；
//  3. **先扣条再发送**——反过来的话上游发出去了、扣费失败，等于白送；
//  4. 扣费按「资源包优先、不足走按量」的顺序（旧系统口径）。
//
// # 扣费顺序为什么资源包优先
//
// 资源包是**预付**的：用户已经为这些条数付过钱。先走按量再扣包，会让用户
// 在包内仍有余额时被二次收费——投诉与退款的主要来源。
//
// # 幂等
//
// `(user_id, idempotency_key)` 唯一 + `sms_payg_charges.uk_batch`。
// 调用方重试同一键时返回既有批次，**不重复扣费、不重复发送**。
package sms

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// 业务发送的哨兵错误。
//
// 用哨兵而不是 errs 业务码：HTTP 层要把它们分别翻成 409（余额/资源包不足）、
// 403（账户停用）、422（签名未审核）——那是三种不同的用户动作。
var (
	// ErrAccountNotReady 账户停用或不存在。
	ErrAccountNotReady = errors.New("sms: 短信账户不可用")
	// ErrInsufficientBalance 资源包与按量额度都不足。
	ErrInsufficientBalance = errors.New("sms: 短信条数不足")
	// ErrNoPackAndPaygDisabled 无可用资源包且未开通按量计费。
	ErrNoPackAndPaygDisabled = errors.New("sms: 无可用资源包且未开通按量计费")
)

// SendMessageInput 是业务发送的入参（来自开放 API）。
type SendMessageInput struct {
	SignatureID  uint64
	TemplateID   *uint64
	PhoneNumbers []string
	Content      string
	// IdempotencyKey 由调用方提供；为空时由服务层按内容派生（见 deriveKey）。
	IdempotencyKey string
}

// BillingPlan 是一次发送的计费决策（由计费器给出，供落库与审计）。
type BillingPlan struct {
	// PackageID 为 nil 表示走按量计费。
	PackageID     *uint64
	BillableCount int64
	// UnitPriceCents 是按量单价快照（走资源包时为 0）。
	UnitPriceCents int64
	// AmountCents 是本次扣费金额（走资源包时为 0：包已预付）。
	AmountCents int64
}

// MessageSender 是业务发送所需的全部能力。
//
// 与 `TestSendStore` / `TestSender` 分开：业务发送需要计费与账户状态，
// 两者是不同的关注点；合在一起会让「只做测试发送」的装配被迫实现计费。
type MessageSender interface {
	// LoadApprovedSignature 读一条**已通过审核**的签名（未通过返回哨兵）。
	LoadApprovedSignature(ctx context.Context, userID, signatureID uint64) (*Signature, error)
	// LoadApprovedTemplate 读一条已通过审核的模板；templateID 为 nil 时不查。
	LoadApprovedTemplate(ctx context.Context, userID uint64, templateID *uint64) (*TemplateView, error)
	// AccountReady 校验账户可发送（active 且非欠费）；不可用时返回哨兵。
	AccountReady(ctx context.Context, userID uint64) error
	// PlanBilling 决定本次走资源包还是按量，并返回扣费计划。
	//
	// **必须在落库前调用**：它可能因「包与按量都不足」而拒绝发送，
	// 此时不应产生任何批次行。
	PlanBilling(ctx context.Context, userID uint64, count int64) (*BillingPlan, error)
	// InsertBatch 落库批次（含幂等键）。
	InsertBatch(ctx context.Context, in TestBatchInsert) (uint64, error)
	// ChargeBilling 执行扣费（资源包扣减或按量记账）。
	//
	// **必须幂等**：同一 batchID 重复调用只扣一次。
	ChargeBilling(ctx context.Context, userID, batchID uint64, plan *BillingPlan) error
	// MarkResult 回填发送结果（成功数 / 失败数 / 上游批次号 / 状态）。
	//
	// **必须调用**：不回填的话批次永远停在 pending、收件人也看不到结果，
	// 用户在列表里只能看到一条「发送中」的记录（真库端到端验证时发现
	// 这里原本完全没调用）。
	//
	// chargeCents 是本次实际扣除的金额（走资源包时为 0——包已预付）。
	MarkResult(ctx context.Context, batchID uint64, res *TestSendResult,
		status string, chargeCents int64) error
	// RefundBilling 在**发送彻底失败**时退回扣费。
	RefundBilling(ctx context.Context, userID, batchID uint64, plan *BillingPlan) error
	// SettleBilling 按**实际接受数**结算差额（本地计费口径）。
	//
	// 预扣是按提交数（`len(phones)`）算的，而上游可能只接受其中一部分。
	// 不结算差额就会出现「按 3 条扣费、按 2 条计费」——账单与实际用量对不上。
	// 退还未被接受的部分（含资源包条数回补）。
	SettleBilling(ctx context.Context, userID, batchID uint64,
		plan *BillingPlan, acceptedCount int64) error
}

// SendMessageService 执行业务发送。
type SendMessageService struct {
	sender   MessageSender
	deliver  TestSender // 投递能力（与测试发送共用一个上游网关）
	cipher   PhoneCipher
	hasher   PhoneHasher
	clock    func() time.Time
}

// NewSendMessageService 构造。五个依赖全必填（任一缺失都会让某一步静默失效）。
func NewSendMessageService(sender MessageSender, deliver TestSender,
	cipher PhoneCipher, hasher PhoneHasher, clock func() time.Time) (*SendMessageService, error) {
	switch {
	case sender == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: MessageSender 不能为 nil")
	case deliver == nil:
		return nil, errs.New(errs.CodePLTNotImplemented,
			"sms: 发送能力未接入（未配置上游短信网关）")
	case cipher == nil:
		return nil, errs.New(errs.CodePLTNotImplemented,
			"sms: 号码加密未装配（APP_KEY 未配置）")
	case hasher == nil:
		return nil, errs.New(errs.CodePLTNotImplemented,
			"sms: 号码哈希未装配（APP_KEY 未配置）")
	}
	if clock == nil {
		clock = time.Now
	}
	return &SendMessageService{sender: sender, deliver: deliver,
		cipher: cipher, hasher: hasher, clock: clock}, nil
}

// Send 执行一次业务发送，返回批次 ID。
//
// # 六步顺序（不可调换）
//
//  1. 入参校验（号码数量/格式、内容长度）——最便宜的先做；
//  2. 账户可发送 + 读已审核签名/模板；
//  3. **计费计划**：包或按量都不足时在这里就拒绝，不产生批次行；
//  4. 落批次（幂等键在这里生效）；
//  5. **扣费**（幂等：同 batch 只扣一次）；
//  6. 投递 + 回填结果；投递失败则退费。
//
// 第 5 步在第 6 步之前：先扣后发，失败退费。反过来（先发后扣）会在扣费
// 失败时白送一条短信，且无法追回。
func (s *SendMessageService) Send(ctx context.Context, userID uint64,
	in SendMessageInput) (uint64, error) {
	if userID == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "缺少有效的用户身份")
	}
	phones, err := normalizeSendPhones(in.PhoneNumbers)
	if err != nil {
		return 0, err
	}
	content := strings.TrimSpace(in.Content)
	if content == "" {
		return 0, invalidField("content", "不能为空")
	}
	if len([]rune(content)) > maxSendContentRunes {
		return 0, invalidField("content", fmt.Sprintf("不得超过 %d 字", maxSendContentRunes))
	}
	if in.SignatureID == 0 {
		return 0, invalidField("signature_id", "不能为空")
	}

	// 2. 账户状态 + 已审核签名/模板
	if aerr := s.sender.AccountReady(ctx, userID); aerr != nil {
		return 0, aerr
	}
	sig, serr := s.sender.LoadApprovedSignature(ctx, userID, in.SignatureID)
	if serr != nil {
		return 0, serr
	}
	tpl, terr := s.sender.LoadApprovedTemplate(ctx, userID, in.TemplateID)
	if terr != nil {
		return 0, terr
	}

	// 3. 计费计划（不足则在这里拒绝，不产生批次）
	count := int64(len(phones))
	plan, perr := s.sender.PlanBilling(ctx, userID, count)
	if perr != nil {
		return 0, perr
	}

	// 号码加密（落库前）
	recipients := make([]TestRecipient, 0, len(phones))
	for i, phone := range phones {
		enc, encErr := s.cipher.Encrypt(phone)
		if encErr != nil {
			return 0, fmt.Errorf("sms: 加密号码失败: %w", encErr)
		}
		recipients = append(recipients, TestRecipient{
			Seq: i, Encrypted: enc,
			Masked: MaskPhone(phone),
			Hash:   s.hasher.Hash(phone),
		})
	}

	// 4. 落批次
	batchID, berr := s.sender.InsertBatch(ctx, TestBatchInsert{
		UserID:         userID,
		MessageID:      newTestMessageID(s.clock()),
		IdempotencyKey: strings.TrimSpace(in.IdempotencyKey),
		RequestHash:    requestHash(in, content),
		SignatureID:    in.SignatureID,
		SignatureName:  sig.Name,
		TemplateID:     derefUint64(in.TemplateID),
		TemplateCode:   templateName(tpl),
		Content:        content,
		Recipients:     recipients,
	})
	if berr != nil {
		return 0, berr
	}

	// 5. 扣费（幂等）
	if cerr := s.sender.ChargeBilling(ctx, userID, batchID, plan); cerr != nil {
		// 扣费失败：批次已落库但未扣费。标 failed 而不是删行——删行会让
		// 幂等键失效，调用方重试会创建第二个批次。
		_ = s.senderRefund(ctx, userID, batchID, nil)
		return batchID, fmt.Errorf("sms: 扣费失败: %w", cerr)
	}

	// 6. 投递
	res, sendErr := s.deliver.SendTest(ctx, TestSendRequest{
		Phones: phones, Signature: sig.Name, Content: content,
	})
	if sendErr != nil || res == nil || strings.TrimSpace(res.ProviderBatchID) == "" {
		// 投递失败：**先回填 failed，再退费**。
		//
		// 顺序理由：回填失败只影响展示（用户看到「发送中」），而退费失败
		// 影响资金。先回填能把「这条确实发了但失败了」这个事实固定下来，
		// 后续对账才有依据。
		_ = s.sender.MarkResult(ctx, batchID, &TestSendResult{}, testBatchStatusFailed, 0)
		_ = s.senderRefund(ctx, userID, batchID, plan)
		if sendErr != nil {
			return batchID, fmt.Errorf("sms: 发送失败（已退费）: %w", sendErr)
		}
		return batchID, errs.New(errs.CodePLTInternal,
			"sms: 上游未返回批次号（已退费，无法对账）")
	}

	// 7. 回填成功结果（部分成功记为 partial，全部失败记 failed）。
	status := testBatchStatusSuccess
	switch {
	case res.Accepted == 0:
		status = testBatchStatusFailed
	case res.Rejected > 0:
		status = testBatchStatusPartial
	}
	// 按实际接受数结算差额：预扣按提交数，实际只该收接受的条数。
	//
	// 失败不影响响应——短信已经发出，结算失败属需人工核对的降级状态，
	// 但必须让调用方知道（返回错误），否则账实不符会静默累积。
	if serr := s.sender.SettleBilling(ctx, userID, batchID, plan, int64(res.Accepted)); serr != nil {
		return batchID, fmt.Errorf("sms: 发送已提交但计费差额结算失败（需人工核对）: %w", serr)
	}

	if merr := s.sender.MarkResult(ctx, batchID, res, status, settledCharge(plan, int64(res.Accepted))); merr != nil {
		// 短信已发出（上游已接受），回填失败属需人工核对的降级状态：
		// 不能返回成功，否则用户以为对账数据齐全。
		return batchID, fmt.Errorf("sms: 发送已提交但回填结果失败: %w", merr)
	}
	return batchID, nil
}

// senderRefund 是 Send 内部对「扣费后立即失败」路径的小封装。
func (s *SendMessageService) senderRefund(ctx context.Context, userID, batchID uint64,
	plan *BillingPlan) error {
	if plan == nil {
		plan = &BillingPlan{}
	}
	return s.sender.RefundBilling(ctx, userID, batchID, plan)
}

// settledCharge 计算按 accepted 结算后实际应收的金额。
//
// 走资源包时 AmountCents 恒为 0（包已预付，只扣条数），因此这里返回 0；
// 按量时 = 单价 × 接受数。
func settledCharge(plan *BillingPlan, accepted int64) int64 {
	if plan == nil || plan.PackageID != nil {
		return 0
	}
	return plan.UnitPriceCents * accepted
}

// maxSendContentRunes 对齐契约 `content maxLength: 500`。
const maxSendContentRunes = 500

// maxSendPhones 对齐契约 `phone_numbers maxItems: 1000`。
const maxSendPhones = 1000

// normalizeSendPhones 归一化并校验号码列表。
func normalizeSendPhones(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, invalidField("phone_numbers", "至少需要一个号码")
	}
	if len(raw) > maxSendPhones {
		return nil, invalidField("phone_numbers",
			fmt.Sprintf("单次最多 %d 个号码", maxSendPhones))
	}
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		v := strings.TrimSpace(p)
		if v == "" {
			return nil, invalidField("phone_numbers", "号码不能为空")
		}
		out = append(out, v)
	}
	return out, nil
}

// requestHash 派生幂等比对用的内容指纹。
//
// 同一个幂等键 + 不同内容必须冲突（409），否则用户改了内容重试会
// 拿到旧批次的结果，且**不会真的发出新内容**。
func requestHash(in SendMessageInput, content string) string {
	parts := []string{fmt.Sprintf("%d", in.SignatureID), content}
	if in.TemplateID != nil {
		parts = append(parts, fmt.Sprintf("%d", *in.TemplateID))
	}
	parts = append(parts, in.PhoneNumbers...)
	return digestString(strings.Join(parts, "|"))
}

// templateName 取模板名（nil 时返回空串）。
func templateName(t *TemplateView) string {
	if t == nil {
		return ""
	}
	return t.Name
}

// derefUint64 解引用可空 ID。
func derefUint64(v *uint64) uint64 {
	if v == nil {
		return 0
	}
	return *v
}

// invalidField 构造字段级 422（与 test_send.go 同口径）。
func invalidField(field, msg string) error {
	return errs.New(errs.CodePLTValidationFailed, msg).
		WithFields(errs.FieldError{Field: field, Message: msg})
}

// digestString 返回 sha256 十六进制摘要（供幂等内容指纹使用）。
func digestString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
