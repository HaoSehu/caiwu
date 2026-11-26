package sms

// 本文件是 sms 域写路径的**用例层**（签名 / 模板 / 通道 / 路由 / 发放 /
// 账户 / 定价）。状态机与输入校验在 `write_model.go`，HTTP 在
// `write_http.go`。
//
// **上游提审（签名的提交审核 / 同步上游）在 `provider.go`**：它要回答
// 「上游受理了吗」，并在网关未接入时显式拒绝而不是伪造成功——那套判定
// 与单纯的「改本地状态」不是同一件事，混在这里会让「改签名状态机」的人
// 无意间碰坏提审链路。
//
// **租户设置（防刷 / 智能检查）的模型、校验与用例在 `settings.go`**：
// 它们的两级读取语义（平台默认 → 租户覆盖）与 PATCH「未传 ≠ 传空」
// 的不变量值得单独一个文件，混在这里会让「改签名状态机」的人
// 无意间动到防刷配置。
//
// # 与只读层的关系
//
// 只读端点各有自己的服务（`AccountService` / `SignatureService` /
// `TemplateReadService` / `AdminReadService`）。写路径独立成 `WriteService`
// 是刻意的：写端点的依赖集合与只读完全不同（要写仓储、要时钟、要生成器），
// 把它们塞进只读服务会让「只想读」的装配也必须构造写仓储。
//
// # 事务边界
//
// 每个用例方法内部只调用**一个**仓储方法（除发放外），事务由适配器负责：
//   - 单条 UPDATE/DELETE 天然原子；
//   - 发放（`Grant`）在适配器里开事务，因为要原子地写包 + 流水。
//
// 服务层不持有 `*sql.Tx`——那会让领域层依赖 `database/sql`（分层禁则）。
//
// # CAS 与 409
//
// 所有状态迁移都带「期望旧状态」。仓储在 `RowsAffected == 0` 时返回
// `ErrWriteConflict`，服务层原样冒泡，handler 映射 409。
// 这条链路的价值：两个并发的 approve 不会都成功（第二个看到 0 行）。

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ─────────────────────────────────────────────────────────────
// 服务
// ─────────────────────────────────────────────────────────────

// WriteService 是 sms 域写路径的用例层。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 `NewWriteService` 构造。
type WriteService struct {
	signatures SignatureWriteRepository
	templates  TemplateWriteRepository
	channels   ChannelWriteRepository
	// secrets 写 `platform_secrets` 里的通道凭据（可空，见 NewWriteService）。
	secrets ChannelSecretRepository
	// cipher 加密通道凭据（可空，与 secrets 成对）。
	cipher   CredentialCipher
	grants   GrantRepository
	accounts AccountWriteRepository
	pricing  PricingWriteRepository
	// guards 是签名/模板 CRUD 的守卫（可空，见 client_write.go 文件头）。
	// 漏装配时依赖它的两条端点返回 500，而不是静默跳过归属校验。
	guards ClientWriteGuards
	// platformTemplates 是平台免审核模板写路径（可空）。
	platformTemplates PlatformTemplateRepository
	// globalSettings 读写平台级设置（可空；未接线时全局开关读默认值、写报 500）。
	globalSettings GlobalSettingsGateway
	// provider 是上游提审网关的驱动（可空，见 provider.go）。
	// 与 providerStates 成对：两者都没有 → 提审/同步端点 422「上游未接入」。
	provider SmsProviderClient
	// providerStates 是提审状态的读写仓储（可空，与 provider 成对）。
	providerStates ProviderStateRepository
	clock          func() time.Time
	entropy        func([]byte) error
	// testStore / testSender / phoneHasher 支撑控制台测试发送（`SendTest`）。
	//
	// 三者**成对**可空：任一缺失时该端点 501「能力未接入」，
	// 其余 40+ 条短信端点照常工作（见 test_send.go 文件头）。
	testStore   TestSendStore
	testSender  TestSender
	phoneHasher PhoneHasher
	// phoneCipher 加密收件人号码（与 cipher 分开：后者是通道凭据）。
	phoneCipher PhoneCipher
}

// WriteDeps 是 `WriteService` 的依赖集合。
//
// # 哪些必须非 nil
//
// 仓储与定价必须全部非 nil（fail-closed）：写路径缺任何一个仓储都意味着
// 某类端点会在运行时 panic（被兜底成 500，把装配问题伪装成服务端 bug）。
//
// # 为什么 Secrets / Cipher 允许为 nil
//
// 它们是**成对的可选能力**：一对都没有时，带 credentials 的请求返回
// 明确的 422「本实例未配置凭据加密」（见 `applyChannelCredentials`），
// 不带 credentials 的通道维护照常可用。
//
// 这与「静默忽略凭据」有本质区别：后者让运营以为配好了、发信时才失败。
// 之所以允许缺省：凭据加密需要一把 keyring 密钥，而通道基本信息维护
// （改优先级、停用、建路由）不需要它——把它们绑死会让「密钥没配好”
// 连排障入口都关掉。
type WriteDeps struct {
	Signatures SignatureWriteRepository
	Templates  TemplateWriteRepository
	Channels   ChannelWriteRepository
	// Secrets 通道凭据仓储（`platform_secrets`）；与 Cipher 必须同时给或同时缺。
	Secrets ChannelSecretRepository
	// Cipher 通道凭据加密器；与 Secrets 必须同时给或同时缺。
	Cipher   CredentialCipher
	Grants   GrantRepository
	Accounts AccountWriteRepository
	Pricing  PricingWriteRepository
	// Guards 签名/模板 CRUD 的守卫（可空）。
	//
	// **可空但不可静默降级**：缺失时「删签名」与「模板绑定签名」两条端点
	// 返回 500「守卫未装配」；其余端点照常可用。详见 client_write.go 文件头。
	//
	// 之所以不在构造期拒绝：`WriteDeps` 是前批已发布的入口，变成必填会让
	// 所有未同步的装配（含 20 余处测试 fixture）构造失败；而调用期拒绝
	// 保证任何一次真实请求都不会跳过归属校验——安全属性没有打折。
	Guards ClientWriteGuards
	// PlatformTemplates 平台免审核模板写路径（可空）。
	PlatformTemplates PlatformTemplateRepository
	// GlobalSettings 读写平台级设置（可空）。
	GlobalSettings GlobalSettingsGateway
	// Provider 是上游提审网关的驱动（可空，与 ProviderStates 成对）。
	//
	// **缺失时不降级、不伪造成功**：签名/模板的「提交审核」与「同步上游」
	// 四条端点返回 422 `SMS_CHANNEL_UNAVAILABLE`，本地零写入。详见
	// provider.go 文件头。
	Provider SmsProviderClient
	// ProviderStates 是提审状态的读写仓储（可空，与 Provider 成对）。
	ProviderStates ProviderStateRepository
	// Clock 可空（默认 time.Now）；测试注入固定时钟。
	Clock func() time.Time
	// Entropy 可空（默认 crypto/rand.Read）；测试注入确定性熵源。
	Entropy func([]byte) error
	// TestStore / TestSender / PhoneHasher 支撑控制台测试发送。
	//
	// 三者可空：任一缺失时 `POST /client/sms/test_sends` 返回 501
	// 「测试发送能力未接入」，其余端点不受影响。
	TestStore   TestSendStore
	TestSender  TestSender
	PhoneHasher PhoneHasher
	PhoneCipher PhoneCipher
}

// NewWriteService 构造写服务；nil 依赖即拒绝。
func NewWriteService(deps WriteDeps) (*WriteService, error) {
	switch {
	case deps.Signatures == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: WriteDeps.Signatures 不能为 nil（装配缺失）")
	case deps.Templates == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: WriteDeps.Templates 不能为 nil（装配缺失）")
	case deps.Channels == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: WriteDeps.Channels 不能为 nil（装配缺失）")
	case deps.Grants == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: WriteDeps.Grants 不能为 nil（装配缺失）")
	case deps.Accounts == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: WriteDeps.Accounts 不能为 nil（装配缺失）")
	case deps.Pricing == nil:
		return nil, errs.New(errs.CodePLTInternal, "sms: WriteDeps.Pricing 不能为 nil（装配缺失）")
	case (deps.Secrets == nil) != (deps.Cipher == nil):
		// 半配：只给加密器没给仓储（或反之）是装配错误，不是「不支持凭据」。
		// 这种情况必须启动失败——否则运行时会在写了一半之后才发现写不了。
		return nil, errs.New(errs.CodePLTInternal,
			"sms: WriteDeps.Secrets 与 WriteDeps.Cipher 必须同时提供或同时省略（凭据能力半配）")
	case (deps.Provider == nil) != (deps.ProviderStates == nil):
		// 提审能力半配：只给客户端没有状态仓储（或反之）会让「问了上游
		// 却写不回本地」，比完全没接入更糟——上游侧堆出一堆本地无记录
		// 的签名。构造期拒绝，让装配错误在启动时暴露。
		return nil, errs.New(errs.CodePLTInternal,
			"sms: WriteDeps.Provider 与 WriteDeps.ProviderStates 必须同时提供或同时省略（提审能力半配）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	entropy := deps.Entropy
	if entropy == nil {
		entropy = func(b []byte) error { _, err := rand.Read(b); return err }
	}
	svc := &WriteService{
		signatures:        deps.Signatures,
		templates:         deps.Templates,
		channels:          deps.Channels,
		secrets:           deps.Secrets,
		cipher:            deps.Cipher,
		grants:            deps.Grants,
		accounts:          deps.Accounts,
		pricing:           deps.Pricing,
		guards:            deps.Guards,
		provider:          deps.Provider,
		providerStates:    deps.ProviderStates,
		platformTemplates: deps.PlatformTemplates,
		globalSettings:    deps.GlobalSettings,
		clock:             clock,
		entropy:           entropy,
		testStore:         deps.TestStore,
		testSender:        deps.TestSender,
		phoneHasher:       deps.PhoneHasher,
		phoneCipher:       deps.PhoneCipher,
	}
	return svc, nil
}

// ready 报告服务是否已构造。
func (s *WriteService) ready() error {
	if s == nil || s.signatures == nil || s.templates == nil || s.channels == nil ||
		s.grants == nil || s.accounts == nil || s.pricing == nil {
		return errs.New(errs.CodePLTInternal, "sms: WriteService 未初始化（请用 NewWriteService 构造）")
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 签名写
// ─────────────────────────────────────────────────────────────

// CreateSignature 新建签名（状态 draft）。
//
// 校验顺序：入参形状 → preferred_channel_id（无处落库）→ 同名互斥 → 写库。
// 同名互斥先查再插，但**不依赖**这次查询保证正确性：`uk_user_name` 是
// 真正的底线，并发下 1062 会被适配器翻译成 `ErrWriteDuplicate`。
func (s *WriteService) CreateSignature(ctx context.Context, userID uint64, in SignatureInput) (*Signature, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errInvalidOwner()
	}
	validated, err := validateSignatureInput(in)
	if err != nil {
		return nil, err
	}
	if validated.PreferredChannelID != nil {
		return nil, unsupportedField("preferred_channel_id",
			"sms_signatures 没有该列，指定默认通道请改用 channel_routes")
	}
	normalized := NormalizeSignatureName(validated.Name)
	if normalized == "" {
		return nil, errs.New(errs.CodePLTValidationFailed, "签名名称不能只由括号与空白组成").
			WithFields(errs.FieldError{Field: "name", Message: "归一化后为空"})
	}
	if len([]rune(normalized)) > 64 {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "签名名称归一化后不能超过 64 个字符，当前 %d", len([]rune(normalized))).
			WithFields(errs.FieldError{Field: "name", Message: "归一化后长度超过上限"})
	}

	taken, err := s.signatures.NameTaken(ctx, userID, normalized, 0)
	if err != nil {
		return nil, err
	}
	if taken {
		return nil, newWriteFault(ErrWriteDuplicate, "该签名名称已存在（忽略括号与空白后同名）",
			errs.FieldError{Field: "name", Message: "同租户下签名名称必须唯一"})
	}

	id, err := s.signatures.Insert(ctx, userID, validated, normalized)
	if err != nil {
		return nil, err
	}
	return s.loadSignatureOwned(ctx, userID, id)
}

// UpdateSignature 修改签名内容（C-SMS-004：状态重置为 pending）。
func (s *WriteService) UpdateSignature(ctx context.Context, userID, id uint64, in SignatureInput) (*Signature, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errInvalidOwner()
	}
	if id == 0 {
		return nil, errInvalidID("签名 ID")
	}
	validated, err := validateSignatureInput(in)
	if err != nil {
		return nil, err
	}
	if validated.PreferredChannelID != nil {
		return nil, unsupportedField("preferred_channel_id",
			"sms_signatures 没有该列，指定默认通道请改用 channel_routes")
	}
	normalized := NormalizeSignatureName(validated.Name)
	if normalized == "" {
		return nil, errs.New(errs.CodePLTValidationFailed, "签名名称不能只由括号与空白组成").
			WithFields(errs.FieldError{Field: "name", Message: "归一化后为空"})
	}
	if len([]rune(normalized)) > 64 {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "签名名称归一化后不能超过 64 个字符，当前 %d", len([]rune(normalized))).
			WithFields(errs.FieldError{Field: "name", Message: "归一化后长度超过上限"})
	}

	current, err := s.signatures.GetOwnedForWrite(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	if _, err := allowSignatureTransition(signatureTransitions, "update_content", current.Status); err != nil {
		return nil, err
	}
	taken, err := s.signatures.NameTaken(ctx, userID, normalized, id)
	if err != nil {
		return nil, err
	}
	if taken {
		return nil, newWriteFault(ErrWriteDuplicate, "该签名名称已存在（忽略括号与空白后同名）",
			errs.FieldError{Field: "name", Message: "同租户下签名名称必须唯一"})
	}

	now := s.clock()
	if err := s.signatures.UpdateContent(ctx, userID, id, current.Status, validated, normalized, now); err != nil {
		return nil, err
	}
	return s.loadSignatureOwned(ctx, userID, id)
}

// SubmitSignature 提交签名审核 —— **实现已迁至 `provider.go`**（第五批）。
//
// 提审不只是状态机推进：它要先问上游网关「受理了吗」，并在网关未接入时
// 显式拒绝而不是伪造成功。那套判定与 `SyncSignature` 共用同一份落库决策，
// 因此两者一起放 `provider.go`。本文件不再保留一份只推进状态的旧实现——
// 留着的唯一效果是「有人改错文件、线上行为没变」。

// OfflineSignature 会员下线签名。
func (s *WriteService) OfflineSignature(ctx context.Context, userID, id uint64) error {
	if err := s.ready(); err != nil {
		return err
	}
	if userID == 0 {
		return errInvalidOwner()
	}
	if id == 0 {
		return errInvalidID("签名 ID")
	}
	current, err := s.signatures.GetOwnedForWrite(ctx, userID, id)
	if err != nil {
		return err
	}
	if _, err := allowSignatureTransition(signatureTransitions, "client_offline", current.Status); err != nil {
		return err
	}
	return s.signatures.ClientOffline(ctx, userID, id, current.Status)
}

// DeleteSignature 物理删除签名（只允许 draft / rejected）。
//
// 删除前必须确认没有被模板引用（本批新增，见 client_write.go）：
// `sms_templates.signature_id` 是普通索引列、没有外键，删掉签名会让模板
// 指向一个不存在的 ID——列表照常显示、发送时才失败。
//
// 引用检查在状态机之后、删除之前：先告诉用户「这个状态不能删」，
// 比先说「还被引用」更贴近他接下来要做的事。
func (s *WriteService) DeleteSignature(ctx context.Context, userID, id uint64) error {
	if err := s.ready(); err != nil {
		return err
	}
	if userID == 0 {
		return errInvalidOwner()
	}
	if id == 0 {
		return errInvalidID("签名 ID")
	}
	current, err := s.signatures.GetOwnedForWrite(ctx, userID, id)
	if err != nil {
		return err
	}
	if _, err := allowSignatureTransition(signatureTransitions, "delete", current.Status); err != nil {
		return err
	}
	if err := s.assertSignatureDeletable(ctx, id); err != nil {
		return err
	}
	return s.signatures.Delete(ctx, userID, id, current.Status)
}

// AdminDecideSignature 是管理端三个审核动作的统一入口。
//
// action ∈ approve / reject / admin_offline。reason 对 reject 与 admin_offline
// 必填（5..500，按库宽收敛到 255）。
// providerSignID 只在 approve 时使用（上游签名 ID）；其余动作为空串。
func (s *WriteService) AdminDecideSignature(
	ctx context.Context, id uint64, action, reason, providerSignID string, reviewerID uint64,
) (*Signature, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, errInvalidID("签名 ID")
	}
	current, err := s.signatures.GetForWrite(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := allowSignatureTransition(signatureTransitions, action, current.Status); err != nil {
		return nil, err
	}
	note, err := validateReviewReason(action, reason)
	if err != nil {
		return nil, err
	}
	now := s.clock()
	switch action {
	case "approve":
		err = s.signatures.Approve(ctx, id, current.Status, providerSignID, reviewerID, now)
	case "reject":
		err = s.signatures.Reject(ctx, id, current.Status, note, reviewerID, now)
	case "admin_offline":
		err = s.signatures.AdminOffline(ctx, id, current.Status, note, reviewerID, now)
	default:
		return nil, errs.Newf(errs.CodePLTInternal, "sms: 未登记的审核动作 %q", action)
	}
	if err != nil {
		return nil, err
	}
	return s.loadSignatureByID(ctx, id)
}

// ─────────────────────────────────────────────────────────────
// 模板写
// ─────────────────────────────────────────────────────────────

// CreateTemplate 新建模板（状态 draft）。
//
// `signature_id` 必须指向**该租户自己的、未下线的**签名或平台预留签名。
//
// 本批新增的归属校验（见 client_write.go）：原实现把 `signature_id` 直接
// 落库，不校验归属——A 租户可以绑定 B 租户的签名，然后用 B 的企业签名
// 发信。校验放在写库之前；守卫未装配时返回 500（不静默跳过）。
func (s *WriteService) CreateTemplate(ctx context.Context, userID uint64, in TemplateInput) (*TemplateView, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errInvalidOwner()
	}
	validated, err := validateTemplateInput(in)
	if err != nil {
		return nil, err
	}
	if err := s.assertSignatureBindable(ctx, userID, validated.SignatureID); err != nil {
		return nil, err
	}
	variables := ExtractTemplateVariables(validated.Content)
	id, err := s.templates.InsertTemplate(ctx, userID, validated, variables)
	if err != nil {
		return nil, err
	}
	return s.loadTemplateOwned(ctx, userID, id)
}

// UpdateTemplate 修改模板内容（重置审核态）。
func (s *WriteService) UpdateTemplate(ctx context.Context, userID, id uint64, in TemplateInput) (*TemplateView, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errInvalidOwner()
	}
	if id == 0 {
		return nil, errInvalidID("模板 ID")
	}
	validated, err := validateTemplateInput(in)
	if err != nil {
		return nil, err
	}
	current, err := s.templates.GetOwnedTemplateForWrite(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	expected, err := allowSignatureTransition(templateTransitions, "update_content",
		SignatureStatus(current.Status))
	if err != nil {
		return nil, err
	}
	_ = expected // 目标状态由 SQL 固定为 pending（与签名同构）
	// 归属校验放在状态机之后：状态不允许改时先说「当前状态不允许」，
	// 而不是让用户以为「换个签名就行」。顺序对外表现为错误详情，
	// 两种都返回 4xx，不构成信息泄露。
	if err := s.assertSignatureBindable(ctx, userID, validated.SignatureID); err != nil {
		return nil, err
	}
	variables := ExtractTemplateVariables(validated.Content)
	if err := s.templates.UpdateTemplateContent(ctx, userID, id, SignatureStatus(current.Status),
		validated, variables, s.clock()); err != nil {
		return nil, err
	}
	return s.loadTemplateOwned(ctx, userID, id)
}

// SubmitTemplate 提交模板审核 —— **实现已迁至 `provider.go`**（第五批）。
//
// 与 `SubmitSignature` 同构：归属 404 → 状态机 409 → 能力 422 → 上游 502
// → CAS 写回。理由见 provider.go 文件头。

// DeleteTemplate 物理删除模板（只允许 draft / rejected）。
func (s *WriteService) DeleteTemplate(ctx context.Context, userID, id uint64) error {
	if err := s.ready(); err != nil {
		return err
	}
	if userID == 0 {
		return errInvalidOwner()
	}
	if id == 0 {
		return errInvalidID("模板 ID")
	}
	current, err := s.templates.GetOwnedTemplateForWrite(ctx, userID, id)
	if err != nil {
		return err
	}
	if _, err := allowSignatureTransition(templateTransitions, "delete",
		SignatureStatus(current.Status)); err != nil {
		return err
	}
	return s.templates.DeleteTemplate(ctx, userID, id, SignatureStatus(current.Status))
}

// AdminDecideTemplate 是管理端两个审核动作的统一入口。
func (s *WriteService) AdminDecideTemplate(
	ctx context.Context, id uint64, action, reason string, reviewerID uint64,
) (*TemplateView, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, errInvalidID("模板 ID")
	}
	current, err := s.templates.GetTemplateForWrite(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := allowSignatureTransition(templateTransitions, action,
		SignatureStatus(current.Status)); err != nil {
		return nil, err
	}
	note, err := validateReviewReason(action, reason)
	if err != nil {
		return nil, err
	}
	now := s.clock()
	switch action {
	case "approve":
		err = s.templates.ApproveTemplate(ctx, id, SignatureStatus(current.Status), reviewerID, now)
	case "reject":
		err = s.templates.RejectTemplate(ctx, id, SignatureStatus(current.Status), note, reviewerID, now)
	case "admin_offline":
		err = s.templates.AdminOfflineTemplate(ctx, id, SignatureStatus(current.Status), note, reviewerID, now)
	default:
		return nil, errs.Newf(errs.CodePLTInternal, "sms: 未登记的模板审核动作 %q", action)
	}
	if err != nil {
		return nil, err
	}
	rec, err := s.templates.GetTemplateForWrite(ctx, id)
	if err != nil {
		return nil, err
	}
	view := newTemplateViewFromWrite(rec)
	return &view, nil
}

// ─────────────────────────────────────────────────────────────
// 通道写
// ─────────────────────────────────────────────────────────────

// CreateChannel 新建发信通道。
//
// 凭据写 `platform_secrets`（见 `applyChannelCredentials`）。本实例未配
// 凭据加密能力时，带 credentials 的请求返回 422 而不是静默丢弃。
func (s *WriteService) CreateChannel(ctx context.Context, in ChannelInput) (*Channel, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	validated, err := validateChannelInput(in)
	if err != nil {
		return nil, err
	}
	if validated.CredentialsPresent && !s.secretsReady() {
		return nil, unsupportedField("credentials",
			"本实例未配置凭据加密能力（platform_secrets keyring），请先只配通道基本信息")
	}
	taken, err := s.channels.ChannelCodeTaken(ctx, validated.Code, 0)
	if err != nil {
		return nil, err
	}
	if taken {
		return nil, newWriteFault(ErrWriteDuplicate,
			"通道编码 "+validated.Code+" 已存在",
			errs.FieldError{Field: "code", Message: "通道编码平台内必须唯一"})
	}
	id, err := s.channels.InsertChannel(ctx, validated)
	if err != nil {
		return nil, err
	}
	if err := s.applyChannelCredentials(ctx, id, validated); err != nil {
		// 通道行已经建好但凭据没写成：删掉通道行再返回错误。
		//
		// 不这么做会留下「配了一半」的通道——运营看到 500 以为没建成，
		// 重试时撞上 uk_code 冲突，而那条半成品通道还在参与解析链。
		// 删除本身失败时把两个错误一起返回（errors.Join）：通道清理不掉
		// 是运维必须知道的事实，不能被原始错误盖住。
		if delErr := s.channels.DeleteChannel(ctx, id); delErr != nil {
			return nil, errors.Join(err, delErr)
		}
		return nil, err
	}
	return s.loadChannel(ctx, id)
}

// UpdateChannel 修改通道。
//
// 与创建同一套校验。凭据的三种语义见 `ChannelInput`：缺省不改、
// 非空覆盖、空对象清除。
func (s *WriteService) UpdateChannel(ctx context.Context, id uint64, in ChannelInput) (*Channel, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, errInvalidID("通道 ID")
	}
	validated, err := validateChannelInput(in)
	if err != nil {
		return nil, err
	}
	if validated.CredentialsPresent && !s.secretsReady() {
		return nil, unsupportedField("credentials",
			"本实例未配置凭据加密能力（platform_secrets keyring），请先只配通道基本信息")
	}
	if _, err := s.channels.GetChannelForWrite(ctx, id); err != nil {
		return nil, err
	}
	taken, err := s.channels.ChannelCodeTaken(ctx, validated.Code, id)
	if err != nil {
		return nil, err
	}
	if taken {
		return nil, newWriteFault(ErrWriteDuplicate,
			"通道编码 "+validated.Code+" 已存在",
			errs.FieldError{Field: "code", Message: "通道编码平台内必须唯一"})
	}
	if err := s.channels.UpdateChannel(ctx, id, validated); err != nil {
		return nil, err
	}
	if err := s.applyChannelCredentials(ctx, id, validated); err != nil {
		return nil, err
	}
	return s.loadChannel(ctx, id)
}

// secretsReady 报告凭据写入能力是否已装配。
func (s *WriteService) secretsReady() bool {
	return s != nil && s.secrets != nil && s.cipher != nil
}

// applyChannelCredentials 按请求里的凭据字段写 `platform_secrets`。
//
//   - 字段缺省：什么都不做（保留现有凭据）；
//   - 空对象：删除该通道的凭据行（幂等）；
//   - 非空对象：序列化 → 加密 → 覆盖写。
//
// # 为什么在服务层序列化而不是交给加密器
//
// 序列化决定了「哪些键会进密文」。放在这里，键的集合与顺序只在一处
// 受控；交给基础设施层会让「凭据 JSON 的形状」变成实现细节，
// 将来换加密实现时可能悄悄改变落库结构。
//
// # 错误里绝不带明文
//
// 所有错误详情只写「哪个键序列化失败」这类元信息；`%v` 一个 credentials
// map 会把密钥原样写进日志与 problem 响应。
func (s *WriteService) applyChannelCredentials(ctx context.Context, channelID uint64, in ChannelInput) error {
	if !in.CredentialsPresent {
		return nil
	}
	if len(in.Credentials) == 0 {
		return s.secrets.DeleteChannelCredentials(ctx, channelID)
	}
	payload, err := json.Marshal(in.Credentials)
	if err != nil {
		return errs.New(errs.CodePLTValidationFailed,
			"credentials 不是可序列化的 JSON 对象").
			WithFields(errs.FieldError{Field: "credentials", Message: "必须是 JSON 对象"}).
			WithCause(err)
	}
	ciphertext, keyID, err := s.cipher.SealChannelCredentials(payload)
	if err != nil {
		return errs.New(errs.CodePLTInternal, "通道凭据加密失败").WithCause(err)
	}
	if len(ciphertext) == 0 {
		// 加密器返回空密文是**实现缺陷**：`platform_secrets` 的 CHECK
		// （OCTET_LENGTH >= 40）会拒绝，但那时错误信息会指向 SQL 而不是
		// 加密器。在这里fail-fast，定位直接落在加密实现上。
		return errs.New(errs.CodePLTInternal, "通道凭据加密返回了空密文（加密器实现缺陷）")
	}
	if strings.TrimSpace(keyID) == "" || len(keyID) > 16 {
		return errs.Newf(errs.CodePLTInternal,
			"通道凭据的 key_id 非法（长度 %d，要求 1..16）", len(keyID))
	}
	return s.secrets.UpsertChannelCredentials(ctx, channelID, ciphertext, keyID, s.clock(), 0)
}

// DeleteChannel 删除通道；仍被路由引用时返回 409。
func (s *WriteService) DeleteChannel(ctx context.Context, id uint64) error {
	if err := s.ready(); err != nil {
		return err
	}
	if id == 0 {
		return errInvalidID("通道 ID")
	}
	if _, err := s.channels.GetChannelForWrite(ctx, id); err != nil {
		return err
	}
	refs, err := s.channels.CountRoutesByChannel(ctx, id)
	if err != nil {
		return err
	}
	if refs > 0 {
		return newWriteFault(ErrWriteChannelReferenced,
			fmt.Sprintf("该通道仍被 %d 条路由引用，请先删除或改指向", refs))
	}
	if err := s.channels.DeleteChannel(ctx, id); err != nil {
		return err
	}
	// 通道行删掉后，`platform_secrets` 里以它为 owner 的凭据行会成为孤儿：
	// `owner_id` 指向一个不再存在的通道，任何按通道普查的脚本都会把它
	// 算成「某个已删通道的残留」。删除失败不影响已成功的通道删除
	// （对客户端而言通道确实没了），但必须冒泡——残留密文是需要处理的。
	if s.secretsReady() {
		if err := s.secrets.DeleteChannelCredentials(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// CreateRoute 新建通道路由。
//
// 创建前校验目标通道存在且启用（契约明写）：指向停用通道的路由会让
// 解析链在「路由命中」之后才发现通道不可用，报错位置离配置错误太远。
func (s *WriteService) CreateRoute(ctx context.Context, in RouteInput) (*ChannelRoute, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	validated, err := validateRouteInput(in)
	if err != nil {
		return nil, err
	}
	if err := s.requireEnabledChannel(ctx, validated.ChannelID); err != nil {
		return nil, err
	}
	id, err := s.channels.InsertRoute(ctx, validated)
	if err != nil {
		return nil, err
	}
	return s.loadRoute(ctx, id)
}

// UpdateRoute 修改通道路由。
func (s *WriteService) UpdateRoute(ctx context.Context, id uint64, in RouteInput) (*ChannelRoute, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, errInvalidID("路由 ID")
	}
	validated, err := validateRouteInput(in)
	if err != nil {
		return nil, err
	}
	if _, err := s.channels.GetRouteForWrite(ctx, id); err != nil {
		return nil, err
	}
	if err := s.requireEnabledChannel(ctx, validated.ChannelID); err != nil {
		return nil, err
	}
	if err := s.channels.UpdateRoute(ctx, id, validated); err != nil {
		return nil, err
	}
	return s.loadRoute(ctx, id)
}

// DeleteRoute 删除通道路由。
func (s *WriteService) DeleteRoute(ctx context.Context, id uint64) error {
	if err := s.ready(); err != nil {
		return err
	}
	if id == 0 {
		return errInvalidID("路由 ID")
	}
	if _, err := s.channels.GetRouteForWrite(ctx, id); err != nil {
		return err
	}
	return s.channels.DeleteRoute(ctx, id)
}

// requireEnabledChannel 校验通道存在且启用。
func (s *WriteService) requireEnabledChannel(ctx context.Context, channelID uint64) error {
	ch, err := s.channels.GetChannelForWrite(ctx, channelID)
	if err != nil {
		return err
	}
	if !ch.Enabled {
		return errs.Newf(errs.CodePLTValidationFailed,
			"目标通道 %d 已停用，不能把路由指向它", channelID).
			WithFields(errs.FieldError{Field: "channel_id", Message: "通道已停用"})
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 资源包发放
// ─────────────────────────────────────────────────────────────

// GrantPackage 给租户发放资源包（不产生账单）。
//
// 返回值是发放后的资源包（契约 `SmsPackage`）。
func (s *WriteService) GrantPackage(ctx context.Context, userID uint64, in GrantInput) (*ResourcePack, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errInvalidOwner()
	}
	validated, err := validateGrantInput(in)
	if err != nil {
		return nil, err
	}
	// sku_id 是**字符串 ID**，先解析成正整数。
	skuID, err := parsePositiveID(validated.SKUID, "sku_id")
	if err != nil {
		return nil, err
	}
	_ = skuID
	return s.grants.Grant(ctx, userID, validated, s.clock())
}

// ─────────────────────────────────────────────────────────────
// 账户调整
// ─────────────────────────────────────────────────────────────

// AccountUpdateInput 是 `adminUpdateSmsAccount` 的领域入参。
//
// 三个字段都可空（= 不改）。`BillingStatus` 与 `PreferredChannelID` 出现时
// **422 拒绝**（无落点，见函数注释）。
type AccountUpdateInput struct {
	PaygEnabled          *bool
	BillingStatus        *string
	PricePerMessageCents *int64
	PreferredChannelID   *uint64
	Reason               string
}

// UpdateAccount 调整租户短信账户。
//
// # 本批接受的字段
//
//   - `payg_enabled` → `sms_accounts.payg_enabled`
//   - `price_per_message_cents` → `sms_pricing_rules`（scope=tenant, min_count=0）
//   - `reason` → 仅用于审计与日志（本批无审计表接线，见 coordinatorTodo）
//
// # 明确拒绝的字段
//
//   - `billing_status`：契约枚举 active/suspended/observation 与库值
//     ok/insufficient 不是同一语义（model.go 的 TODO(contract)）。
//     写入会创造「库里出现契约外值」或「语义被偷换」两种坏结局，
//     因此 422 并说明。
//   - `preferred_channel_id`：`sms_accounts` 无此列（coordinatorTodo）。
func (s *WriteService) UpdateAccount(ctx context.Context, userID uint64, in AccountUpdateInput) error {
	if err := s.ready(); err != nil {
		return err
	}
	if userID == 0 {
		return errInvalidOwner()
	}
	if in.BillingStatus != nil {
		return unsupportedField("billing_status",
			"契约枚举 active/suspended/observation 与库列 ok/insufficient 语义不同，待契约对齐后再开放写入")
	}
	if in.PreferredChannelID != nil {
		return unsupportedField("preferred_channel_id",
			"sms_accounts 没有该列，请改用 channel_routes")
	}
	if in.PricePerMessageCents != nil && *in.PricePerMessageCents < 0 {
		return errs.New(errs.CodePLTValidationFailed, "price_per_message_cents 不能为负数").
			WithFields(errs.FieldError{Field: "price_per_message_cents", Message: "最小值为 0"})
	}
	if len([]rune(strings.TrimSpace(in.Reason))) > 500 {
		return errs.New(errs.CodePLTValidationFailed, "reason 不能超过 500 个字符").
			WithFields(errs.FieldError{Field: "reason", Message: "长度超过上限"})
	}
	exists, err := s.accounts.AccountExists(ctx, userID)
	if err != nil {
		return err
	}
	if !exists {
		return newWriteFault(ErrWriteNotFound, "该租户尚未开通短信账户")
	}
	if in.PaygEnabled != nil {
		if err := s.accounts.SetPaygEnabled(ctx, userID, *in.PaygEnabled); err != nil {
			return err
		}
	}
	if in.PricePerMessageCents != nil {
		if err := s.accounts.SetTenantPriceCents(ctx, userID, *in.PricePerMessageCents); err != nil {
			return err
		}
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 定价写
// ─────────────────────────────────────────────────────────────

// PricingUpdateInput 是 `adminUpdateSmsPricing` 的领域入参。
type PricingUpdateInput struct {
	// DefaultPriceCents 可空（nil = 不改）。
	DefaultPriceCents *int64
	// ObservationDays 可空（nil = 不改）。
	ObservationDays *int64
	// HasRules 报告请求里是否带了非空 rules[]；带了一律 422
	// （库表没有类目维度，写进去会伪造类目差价）。
	HasRules bool
}

// UpdatePricing 更新全局定价。
func (s *WriteService) UpdatePricing(ctx context.Context, in PricingUpdateInput) error {
	if err := s.ready(); err != nil {
		return err
	}
	if in.HasRules {
		return unsupportedField("rules",
			"sms_pricing_rules 没有类目维度（verification/notification/marketing），"+
				"按类目定价需先迁移补列；当前只能设置 default_price_cents")
	}
	if in.DefaultPriceCents == nil && in.ObservationDays == nil {
		return errs.New(errs.CodePLTValidationFailed, "至少要提供一个可更新的字段").
			WithFields(errs.FieldError{Field: "default_price_cents", Message: "default_price_cents 与 observation_days 至少填一个"})
	}
	if in.DefaultPriceCents != nil && *in.DefaultPriceCents < 0 {
		return errs.New(errs.CodePLTValidationFailed, "default_price_cents 不能为负数").
			WithFields(errs.FieldError{Field: "default_price_cents", Message: "最小值为 0"})
	}
	if in.ObservationDays != nil && *in.ObservationDays < 0 {
		return errs.New(errs.CodePLTValidationFailed, "observation_days 不能为负数").
			WithFields(errs.FieldError{Field: "observation_days", Message: "最小值为 0"})
	}
	if in.DefaultPriceCents != nil {
		if err := s.pricing.SetGlobalPriceCents(ctx, *in.DefaultPriceCents); err != nil {
			return err
		}
	}
	if in.ObservationDays != nil {
		if err := s.pricing.SetObservationDays(ctx, *in.ObservationDays); err != nil {
			return err
		}
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 内部辅助
// ─────────────────────────────────────────────────────────────

// loadSignatureOwned 读回会员端签名（越权同形）。
func (s *WriteService) loadSignatureOwned(ctx context.Context, userID, id uint64) (*Signature, error) {
	rec, err := s.signatures.GetOwnedForWrite(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	return signatureFromWriteRecord(rec), nil
}

// loadSignatureByID 读回签名（管理端，不限租户）。
func (s *WriteService) loadSignatureByID(ctx context.Context, id uint64) (*Signature, error) {
	rec, err := s.signatures.GetForWrite(ctx, id)
	if err != nil {
		return nil, err
	}
	return signatureFromWriteRecord(rec), nil
}

// loadTemplateOwned 读回会员端模板。
func (s *WriteService) loadTemplateOwned(ctx context.Context, userID, id uint64) (*TemplateView, error) {
	rec, err := s.templates.GetOwnedTemplateForWrite(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	view := newTemplateViewFromWrite(rec)
	return &view, nil
}

// loadChannel 读回通道（复用只读 DTO 的领域形状）。
func (s *WriteService) loadChannel(ctx context.Context, id uint64) (*Channel, error) {
	rec, err := s.channels.GetChannelForWrite(ctx, id)
	if err != nil {
		return nil, err
	}
	return &Channel{
		ID:                rec.ID,
		Code:              rec.Code,
		Name:              rec.Name,
		Driver:            rec.Driver,
		Enabled:           rec.Enabled,
		Priority:          rec.Priority,
		SecretsConfigured: rec.SecretsConfigured,
		Endpoint:          rec.Endpoint,
		UpdatedAt:         rec.UpdatedAt,
	}, nil
}

// loadRoute 读回路由。
func (s *WriteService) loadRoute(ctx context.Context, id uint64) (*ChannelRoute, error) {
	return s.channels.GetRouteForWrite(ctx, id)
}

// signatureFromWriteRecord 把写路径记录映射为领域签名。
func signatureFromWriteRecord(rec *SignatureWriteRecord) *Signature {
	return &Signature{
		ID:             rec.ID,
		UserID:         rec.UserID,
		IsPlatform:     rec.IsPlatform,
		Name:           rec.Name,
		NormalizedName: rec.NormalizedName,
		Status:         rec.Status,
		ChannelType:    rec.ChannelType,
		SignType:       rec.SignType,
		Remark:         rec.Remark,
		RejectReason:   rec.RejectReason,
		ProviderSignID: rec.ProviderSignID,
		ProviderStatus: rec.ProviderStatus,
		IsDefault:      rec.IsDefault,
		UsageCount:     rec.UsageCount,
		SubmittedAt:    rec.SubmittedAt,
		ReviewedAt:     rec.ReviewedAt,
		CreatedAt:      rec.CreatedAt,
	}
}

// newTemplateViewFromWrite 把写路径记录映射为契约 `SmsTemplate`。
//
// 与只读路径的 `newTemplateView` 同一形状；不复用它是因为两者的输入类型
// 不同（`TemplateRecord` vs `TemplateWriteRecord`），而把两个 record 合成
// 一个会让只读端点也背上 `signature_id` 这些它不用的字段。
func newTemplateViewFromWrite(rec *TemplateWriteRecord) TemplateView {
	view := TemplateView{
		ID:         smsReadFormatID(rec.ID),
		Name:       rec.Name,
		Content:    rec.Content,
		Category:   toAPIStatus(templateCategoryFromScene, rec.Scene),
		Status:     toAPIStatus(templateStatusToAPI, rec.Status),
		IsPlatform: rec.IsPlatform,
		Variables:  rec.Variables,
		CreatedAt:  smsReadFormatTime(rec.CreatedAt),
	}
	if rec.SignatureID != nil {
		v := smsReadFormatID(*rec.SignatureID)
		view.SignatureID = &v
	}
	if rec.RejectReason != "" {
		v := rec.RejectReason
		view.RejectReason = &v
	}
	if view.Variables == nil {
		view.Variables = []string{}
	}
	return view
}

// validateReviewReason 校验审核动作的原因/备注。
//
//   - reject / admin_offline：必填，5..255（契约写 5..500，按库宽 255 收敛）；
//   - approve：可空，≤ 255（契约的 `note` 是可选备注，本批不落库——
//     库里没有审核备注列，只做长度校验以免客户端以为被保存了长文本）。
func validateReviewReason(action, reason string) (string, error) {
	note := strings.TrimSpace(reason)
	switch action {
	case "reject", "admin_offline":
		if len([]rune(note)) < 5 {
			return "", errs.New(errs.CodePLTValidationFailed, "reason 至少 5 个字符").
				WithFields(errs.FieldError{Field: "reason", Message: "长度至少为 5"})
		}
	case "approve":
		// note 可选
	default:
		return "", errs.Newf(errs.CodePLTInternal, "sms: 未登记的审核动作 %q", action)
	}
	if len([]rune(note)) > 255 {
		return "", errs.Newf(errs.CodePLTValidationFailed, "reason 不能超过 255 个字符，当前 %d", len([]rune(note))).
			WithFields(errs.FieldError{Field: "reason", Message: "长度超过存储上限 255"})
	}
	return note, nil
}

// unsupportedField 构造「契约有、库里没有」字段的 422。
//
// 用 422 而不是 501：这是**入参不被支持**（客户端应改用别的字段），
// 不是「服务端没实现该端点」。501 会让客户端以为整个端点不可用。
func unsupportedField(field, detail string) error {
	return newWriteFault(ErrWriteUnsupported, detail,
		errs.FieldError{Field: field, Message: detail})
}

// errInvalidOwner 是 userID = 0 的统一错误（0 是「系统」身份，会命中平台预留行）。
func errInvalidOwner() error {
	return errs.New(errs.CodePLTValidationFailed, "用户 ID 不能为 0").
		WithFields(errs.FieldError{Field: "user_id", Message: "必须是正整数"})
}

// errInvalidID 是路径参数非法时的统一错误。
func errInvalidID(label string) error {
	return errs.Newf(errs.CodePLTValidationFailed, "%s 必须是正整数", label).
		WithFields(errs.FieldError{Field: "id", Message: "必须是正整数"})
}

// parsePositiveID 解析十进制正整数 ID（对外 ID 一律字符串）。
func parsePositiveID(raw, field string) (uint64, error) {
	var v uint64
	if _, err := fmt.Sscanf(strings.TrimSpace(raw), "%d", &v); err != nil || v == 0 {
		return 0, errs.Newf(errs.CodePLTValidationFailed, "%s 必须是正整数：%q", field, raw).
			WithFields(errs.FieldError{Field: field, Message: "必须是正整数"})
	}
	return v, nil
}

// boolPtr 返回一个指向 v 的新指针。
func boolPtr(v bool) *bool {
	out := v
	return &out
}

// int64Ptr 返回一个指向 v 的新指针（避免共享可变值）。
func int64Ptr(v int64) *int64 {
	out := v
	return &out
}

// ── 平台免审核模板（adminCreate/Update/DeleteSmsPlatformTemplate）────────

// CreatePlatformTemplate 新建平台模板（创建即 approved，不进审核流）。
func (s *WriteService) CreatePlatformTemplate(
	ctx context.Context, in TemplateInput,
) (*TemplateView, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if s.platformTemplates == nil {
		return nil, errs.New(errs.CodePLTInternal, "平台模板写路径未接线")
	}
	validated, err := validateTemplateInput(in)
	if err != nil {
		return nil, err
	}
	variables := ExtractTemplateVariables(validated.Content)
	id, err := s.platformTemplates.InsertPlatformTemplate(ctx, validated, variables)
	if err != nil {
		return nil, err
	}
	return s.loadTemplateForWrite(ctx, id)
}

// UpdatePlatformTemplate 更新平台模板。
func (s *WriteService) UpdatePlatformTemplate(
	ctx context.Context, id uint64, in TemplateInput,
) (*TemplateView, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if s.platformTemplates == nil {
		return nil, errs.New(errs.CodePLTInternal, "平台模板写路径未接线")
	}
	if id == 0 {
		return nil, errInvalidID("模板 ID")
	}
	validated, err := validateTemplateInput(in)
	if err != nil {
		return nil, err
	}
	variables := ExtractTemplateVariables(validated.Content)
	if err := s.platformTemplates.UpdatePlatformTemplate(ctx, id, validated, variables); err != nil {
		return nil, err
	}
	return s.loadTemplateForWrite(ctx, id)
}

// DeletePlatformTemplate 物理删除平台模板。
func (s *WriteService) DeletePlatformTemplate(ctx context.Context, id uint64) error {
	if err := s.ready(); err != nil {
		return err
	}
	if s.platformTemplates == nil {
		return errs.New(errs.CodePLTInternal, "平台模板写路径未接线")
	}
	if id == 0 {
		return errInvalidID("模板 ID")
	}
	return s.platformTemplates.DeletePlatformTemplate(ctx, id)
}

// loadTemplateForWrite 按 ID 读模板（**不按租户过滤**，平台模板用）。
//
// 与 `loadTemplateOwned` 的区别：那个强制 `user_id`，平台模板的
// `user_id = 0` 会被判成「不属于任何租户」而 404。
func (s *WriteService) loadTemplateForWrite(ctx context.Context, id uint64) (*TemplateView, error) {
	rec, err := s.templates.GetTemplateForWrite(ctx, id)
	if err != nil {
		return nil, err
	}
	view := newTemplateViewFromWrite(rec)
	return &view, nil
}
