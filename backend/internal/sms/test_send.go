package sms

// 控制台测试发送（`POST /client/sms/test_sends`）。
//
// # 与开放 API 发送的关系
//
// 两者都走「渲染 → 落库 → 调上游」，但**计费与来源不同**：
//
//	本文件（控制台测试）  source='console_test'，不扣资源包、不计费
//	开放 API 发送        source='open_api'，按条计费与扣包
//
// 因此本文件只做「发出去并记录结果」，不碰任何余额或包体。这不是偷懒：
// 测试发送的目的就是让用户确认签名/模板能到，如果它扣钱，用户就不敢点。
//
// # 上限
//
// 单次最多 10 个号码（契约 `maxItems: 10`，对应 C-SMS-002 的
// `CONSOLE_TEST_MAX_PHONES`）。超限 422 而不是截断——静默少发会让用户
// 以为「发成功了但对方没收到」。
//
// # 号码落库是密文
//
// `recipient` 列存密文、`recipient_masked` 存脱敏值、`recipient_hash` 存
// HMAC。本域的 `TextCipher` 负责前者，后两者由 `MaskPhone` 与调用方传入的
// `PhoneHasher` 生成。**列表只读脱敏值**，密文只有发送与合规查看时解密。

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// maxTestSendPhones 是单次测试发送的号码上限（契约 maxItems）。
const maxTestSendPhones = 10

// TestSender 是「把一批短信真正发出去」的能力。
//
// 由装配层注入（生产是上游网关客户端，未配置时是不返回成功的桩）。
// **与 `SmsProviderClient` 分开**：后者是签名/模板提审，本接口是发送，
// 两者的上游端点、错误语义、限流策略都不同，合成一个接口会让
// "只要提审" 的装配也被迫提供发送实现。
type TestSender interface {
	// SendTest 发送一条测试短信到 single 个号码，返回上游批次号。
	//
	// 实现必须：
	//   - 错误里**不得**包含完整手机号或凭据（会进日志）；
	//   - 成功时返回非空的上游批次号（空串视为违约）。
	SendTest(ctx context.Context, in TestSendRequest) (*TestSendResult, error)
}

// 测试发送的错误哨兵。
//
// 引用它们的是适配器（它判断 DB 状态），翻译成 HTTP 由 handler 负责：
// 「签名未通过审核」是 422（用户该去提审），「幂等冲突」是 409。
var (
	// ErrSignatureNotApproved 签名未通过审核，不能用于发送。
	ErrSignatureNotApproved = errors.New("sms: 签名未通过审核")
	// ErrTemplateNotApproved 模板未通过审核，不能用于发送。
	ErrTemplateNotApproved = errors.New("sms: 模板未通过审核")
	// ErrIdempotencyConflict 同一 Idempotency-Key 被用于了不同内容。
	ErrIdempotencyConflict = errors.New("sms: 幂等键已用于不同内容")
)

// TestSendRequest 是一次测试发送的入参。
type TestSendRequest struct {
	// Phones 是明文号码（发送用；落库前由本域加密）。
	Phones []string
	// Signature 是签名原文（已通过审核的签名内容）。
	Signature string
	// Content 是渲染后的正文。
	Content string
	// TemplateCode 是业务模板编码（可空）。
	TemplateCode string
}

// TestSendResult 是上游返回。
type TestSendResult struct {
	// ProviderBatchID 是上游批次号（必填）。
	ProviderBatchID string
	// Accepted 是被上游接受的号码数。
	Accepted int
	// Rejected 是被上游拒绝的号码数。
	Rejected int
}

// TestSendInput 是 HTTP 层传入的请求。
type TestSendInput struct {
	SignatureID uint64
	TemplateID  uint64
	Phones      []string
	Variables   map[string]string
	// IdempotencyKey 来自请求头。
	IdempotencyKey string
	// RequestHash 是请求内容摘要（同键不同内容 → 409）。
	RequestHash string
}

// TestSendStore 是测试发送的持久化契约。
type TestSendStore interface {
	// LoadSignature 读一条已通过审核的签名（未通过返回 ErrSignatureNotApproved）。
	LoadSignature(ctx context.Context, userID, signatureID uint64) (*Signature, error)
	// LoadTemplate 读一条已通过审核的模板（未通过返回 ErrTemplateNotApproved）。
	//
	// **必须带 userID**：模板与签名是两个独立 ID，签名处的归属校验覆盖不到模板；
	// 不带 userID 会让租户 A 用租户 B 的 template_id 读取并使用其模板正文。
	LoadTemplate(ctx context.Context, userID, templateID uint64) (*TemplateView, error)
	// InsertTestBatch 落库一个测试批次及其收件人，返回批次 ID。
	//
	// **(user_id, idempotency_key) 唯一**：重复提交返回已存在的批次（幂等）。
	// 同键不同 `request_hash` 返回 `ErrIdempotencyConflict`（409）。
	InsertTestBatch(ctx context.Context, in TestBatchInsert) (uint64, error)
	// MarkBatchResult 回填发送结果（成功/失败数、上游批次号、状态）。
	MarkBatchResult(ctx context.Context, batchID uint64, res *TestSendResult, status string) error
}

// TestBatchInsert 是落库入参。
type TestBatchInsert struct {
	UserID         uint64
	MessageID      string
	IdempotencyKey string
	RequestHash    string
	SignatureID    uint64
	SignatureName  string
	TemplateID     uint64
	TemplateCode   string
	Content        string
	Recipients     []TestRecipient
}

// TestRecipient 是一个收件人的落库形态。
type TestRecipient struct {
	Seq       int
	Encrypted string
	Masked    string
	Hash      string
}

// 测试发送的状态值（与 sms_messages.status 的 CHECK 闭集一致）。
const (
	testBatchStatusSuccess = "success"
	testBatchStatusPartial = "partial"
	testBatchStatusFailed  = "failed"
)

// SendTest 执行一次控制台测试发送。
//
// 顺序：
//
//  1. 校验号码数量与格式（先做便宜的，避免查库）；
//  2. 读签名与模板（都必须已通过审核）；
//  3. 渲染正文；
//  4. 落库批次（幂等键在这里生效）；
//  5. 调上游；
//  6. 回填结果。
//
// 第 4 步在第 5 步之前：**先落库再发送**。反过来的话，发出去但落库失败
// 会留下「用户收到短信、系统里查不到」的黑洞，且无法对账。先落库至少
// 保证有据可查；上游失败时回填 failed 而不是删行。
func (s *WriteService) SendTest(ctx context.Context, userID uint64, in TestSendInput) (uint64, error) {
	if s == nil || s.testStore == nil {
		return 0, errs.New(errs.CodePLTInternal,
			"sms: 测试发送未接线（TestSendStore 为 nil）")
	}
	if s.testSender == nil {
		return 0, errs.New(errs.CodePLTNotImplemented,
			"sms: 测试发送能力未接入（未配置上游短信网关）")
	}
	// **号码加密/哈希能力同样必须显式检查**。
	//
	// 二者分别来自 APP_KEY（phoneCipher）与 APP_KEY 派生的 HMAC 密钥
	// （phoneHasher）。APP_KEY 缺失或格式非法时装配层会把它们置 nil，
	// 而在下面 `phoneCipher.Encrypt` / `phoneHasher.Hash` 处直接解引用
	// 会 panic —— 被 httpx.Recover 兜成 500 + 栈，对会员是「点了就报错」，
	// 对运维是一条毫无指向性的 panic 日志。
	//
	// 为什么要两个分开检查而不是合并：它们的缺失原因不同（一个是加密器
	// 构造失败，一个是哈希器构造失败），提示分开才能让人知道该配什么。
	if s.phoneCipher == nil {
		return 0, errs.New(errs.CodePLTNotImplemented,
			"sms: 测试发送不可用（APP_KEY 未配置，号码无法加密落库）")
	}
	if s.phoneHasher == nil {
		return 0, errs.New(errs.CodePLTNotImplemented,
			"sms: 测试发送不可用（APP_KEY 未配置，号码无法计算哈希）")
	}
	if userID == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "缺少有效的用户身份")
	}
	if len(in.Phones) == 0 {
		return 0, errs.New(errs.CodePLTValidationFailed, "至少需要一个手机号")
	}
	if len(in.Phones) > maxTestSendPhones {
		// 超限拒绝而不是截断：静默少发会让用户以为「发成功了但对方没收到」。
		return 0, errs.Newf(errs.CodePLTValidationFailed,
			"单次测试发送最多 %d 个号码（当前 %d 个）", maxTestSendPhones, len(in.Phones))
	}
	phones, err := normalizeTestPhones(in.Phones)
	if err != nil {
		return 0, err
	}

	sig, err := s.testStore.LoadSignature(ctx, userID, in.SignatureID)
	if err != nil {
		return 0, err
	}
	tpl, err := s.testStore.LoadTemplate(ctx, userID, in.TemplateID)
	if err != nil {
		return 0, err
	}

	content, err := renderTestContent(tpl, in.Variables)
	if err != nil {
		return 0, err
	}

	recipients := make([]TestRecipient, 0, len(phones))
	for i, phone := range phones {
		enc, encErr := s.phoneCipher.Encrypt(phone)
		if encErr != nil {
			// 加密失败不能继续：明文落库是不可接受的降级。
			return 0, fmt.Errorf("sms: 加密号码失败: %w", encErr)
		}
		recipients = append(recipients, TestRecipient{
			Seq:       i,
			Encrypted: enc,
			Masked:    MaskPhone(phone),
			Hash:      s.phoneHasher.Hash(phone),
		})
	}

	batchID, err := s.testStore.InsertTestBatch(ctx, TestBatchInsert{
		UserID:         userID,
		MessageID:      newTestMessageID(time.Now()),
		IdempotencyKey: in.IdempotencyKey,
		RequestHash:    in.RequestHash,
		SignatureID:    in.SignatureID,
		SignatureName:  sig.Name,
		TemplateID:     in.TemplateID,
		TemplateCode:   tpl.Name,
		Content:        content,
		Recipients:     recipients,
	})
	if err != nil {
		return 0, err
	}

	res, sendErr := s.testSender.SendTest(ctx, TestSendRequest{
		Phones:       phones,
		Signature:    sig.Name,
		Content:      content,
		TemplateCode: tpl.Name,
	})
	if sendErr != nil {
		// 上游失败必须回填 failed：行已在库里，静默留着 pending 会让
		// 用户在列表里看到一条永远「发送中」的记录。
		status := testBatchStatusFailed
		if mErr := s.testStore.MarkBatchResult(ctx, batchID, &TestSendResult{}, status); mErr != nil {
			return batchID, errors.Join(sendErr,
				fmt.Errorf("sms: 回填发送失败状态失败: %w", mErr))
		}
		return batchID, fmt.Errorf("sms: 发送失败: %w", sendErr)
	}
	if res == nil || strings.TrimSpace(res.ProviderBatchID) == "" {
		// 上游返回空批次号是违约：拿不到它就无法在回调里对账。
		if mErr := s.testStore.MarkBatchResult(ctx, batchID, &TestSendResult{},
			testBatchStatusFailed); mErr != nil {
			return batchID, fmt.Errorf("sms: 上游未返回批次号且回填失败: %w", mErr)
		}
		return batchID, errs.New(errs.CodePLTInternal,
			"sms: 上游未返回批次号（无法对账）")
	}

	status := testBatchStatusSuccess
	if res.Rejected > 0 && res.Accepted > 0 {
		status = testBatchStatusPartial
	} else if res.Accepted == 0 {
		status = testBatchStatusFailed
	}
	if mErr := s.testStore.MarkBatchResult(ctx, batchID, res, status); mErr != nil {
		// 短信已发出（上游已接受），回填失败属于需人工核对的降级状态。
		return batchID, fmt.Errorf("sms: 发送已提交但回填结果失败: %w", mErr)
	}
	return batchID, nil
}

// normalizeTestPhones 校验并去重手机号。
//
// 去重是必须的：同一号码重复两次会让用户收到两条，而计费按条算。
func normalizeTestPhones(raw []string) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		phone := strings.TrimSpace(p)
		if !isMainlandMobile(phone) {
			return nil, errs.Newf(errs.CodePLTValidationFailed,
				"手机号格式非法：%q（需为 1[3-9] 开头的 11 位）", maskPhoneForError(phone))
		}
		if _, dup := seen[phone]; dup {
			continue
		}
		seen[phone] = struct{}{}
		out = append(out, phone)
	}
	if len(out) == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "去重后没有有效号码")
	}
	return out, nil
}

// isMainlandMobile 校验中国大陆手机号格式（与契约的 pattern 一致）。
func isMainlandMobile(phone string) bool {
	if len(phone) != 11 {
		return false
	}
	if phone[0] != '1' {
		return false
	}
	if phone[1] < '3' || phone[1] > '9' {
		return false
	}
	for i := 2; i < 11; i++ {
		if phone[i] < '0' || phone[i] > '9' {
			return false
		}
	}
	return true
}

// maskPhoneForError 在错误信息里脱敏号码。
//
// 错误会进日志与 problem 的 cause，明文手机号是 PII。
func maskPhoneForError(phone string) string {
	if len(phone) <= 7 {
		return "***"
	}
	return phone[:3] + "****" + phone[len(phone)-4:]
}

// renderTestContent 渲染模板正文。
//
// 变量替换只做字面替换，**不执行任何模板语法**：`{{var}}` 之外的内容原样保留。
// 用模板引擎会让模板作者能调用方法（那是代码执行面）。
func renderTestContent(tpl *TemplateView, vars map[string]string) (string, error) {
	if tpl == nil {
		return "", errors.New("sms: 模板不能为 nil")
	}
	content := tpl.Content
	for k, v := range vars {
		content = strings.ReplaceAll(content, "{{"+k+"}}", v)
	}
	// 仍有未替换的占位符说明变量没给全：上游会以「变量缺失」拒发，
	// 在这里挡住更早、信息更明确。
	if idx := strings.Index(content, "{{"); idx >= 0 {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"模板变量未全部提供（正文第 %d 字符处仍有占位符）", idx)
	}
	return content, nil
}

// newTestMessageID 生成平台批次号：SMS + YYMMDD + 8 位序列。
//
// 序列来自纳秒时间戳的后 8 位——单实例下足够避免碰撞；多实例下
// `uk_message_id` 会兜住（撞了就是 500，可重试）。取时间戳而不是随机数，
// 是为了让批次号在列表里天然按时间排序。
func newTestMessageID(now time.Time) string {
	seq := now.UnixNano() % 100000000
	return "SMS" + now.Format("060102") + fmt.Sprintf("%08d", seq)
}

// 编译期断言：strconv 在签名中出现，避免误删 import。
var _ = strconv.Itoa

// PhoneHasher 生成号码的 HMAC（落 `sms_message_recipients.recipient_hash`）。
//
// 用 HMAC 而不是明文哈希：号码空间只有约 1e11，裸 SHA256 可被穷举还原。
type PhoneHasher interface {
	Hash(phone string) string
}

// PhoneCipher 加密收件人号码（落 `sms_message_recipients.recipient`）。
//
// 与 `CredentialCipher` 分开：后者加密的是**通道凭据**（一段配置 JSON），
// 前者加密单个号码。共用接口会让「加密号码」不得不构造通道凭据的形状。
type PhoneCipher interface {
	Encrypt(plaintext string) (string, error)
}
