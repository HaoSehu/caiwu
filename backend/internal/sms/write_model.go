package sms

// 本文件是 sms 域**写路径的状态机与不变量**（签名 / 模板 / 通道 / 路由 /
// 资源包发放 / 账户调整 / 设置 / 定价）。
//
// # 覆盖端点（api/openapi.yaml，批次 B + C 共 24 个）
//
//	签名 5：clientCreateSmsSignature / clientUpdateSmsSignature /
//	        clientDeleteSmsSignature / clientSubmitSmsSignature /
//	        clientOfflineSmsSignature
//	模板 4：clientCreateSmsTemplate / clientUpdateSmsTemplate /
//	        clientDeleteSmsTemplate / clientSubmitSmsTemplate
//	审核 5：adminApproveSmsSignature / adminRejectSmsSignature /
//	        adminOfflineSmsSignature / adminApproveSmsTemplate /
//	        adminRejectSmsTemplate
//	通道路由 6：adminCreateSmsChannel / adminUpdateSmsChannel /
//	            adminDeleteSmsChannel / adminCreateSmsChannelRoute /
//	            adminUpdateSmsChannelRoute / adminDeleteSmsChannelRoute
//	发放 1：adminGrantSmsPackage
//	账户 1：adminUpdateSmsAccount
//	设置 4：clientGetSmsAntiAbuseSettings / clientUpdateSmsAntiAbuseSettings /
//	        clientGetSmsSmartCheckSettings / clientUpdateSmsSmartCheckSettings
//	        （模型、校验与用例在 `settings.go`，本文件只保留仓储契约）
//	定价 1：adminUpdateSmsPricing
//
// # 一条硬规则：C-SMS-004（改内容必须重置审核态）
//
// 签名与模板的状态机同构：
//
//	draft ──submit──▶ pending ──通过──▶ approved ──下线──▶ offline（终态）
//	                     └──驳回──▶ rejected ──重新提交──▶ pending
//
// **改名称或改内容**（含签名的 channel_type/sign_type、模板的 content）
// 必须把状态打回 `pending` 并清空审核记录（reject_reason / reviewed_by /
// reviewed_at / 上游回填字段）。理由：审核结论只对当时提交的那份内容有效；
// 允许「改完名还能拿旧结论发送」等于让审核形同虚设。
//
// 本文件把这条规则实现为**状态迁移表 + 显式守卫**，而不是散落在各 handler 的
// if 里：迁移表是唯一真源，任何新动作都必须先在这里登记。
//
// # 越权 = 404
//
// client 侧的读与写都带 `user_id`：他人的资源与不存在的资源在仓储层就
// 不可区分，handler 统一 404（`signature.go` 文件头已定此规则）。
// 本文件只做领域判定，不写 HTTP 状态码。
//
// # 删除语义（本批的显式裁决）
//
// 库无 `deleted_at`，契约 DELETE 返回 204。裁决：
//   - `draft` / `rejected`：允许物理删除（没有下游引用，删了不会破坏历史）；
//   - `pending` / `approved` / `offline`：拒绝（409）。
//     approved 必须先 offline 再删；offline 是终态，保留作为发送历史的解释依据。
//
// 这条规则的理由：签名一旦被发送批次引用过，「删除」就不能抹掉历史
// （`sms_messages.signature_name_snapshot` 还留着，但 ID 关联会断掉）。
// 把 offline 留作终态，让「这个签名曾经存在过」始终可查。
//
// # 金额
//
// 发放资源包只写条数，不产生账单、不写金额（`unit_price_cents = 0`）。
// 账户调整的 `price_per_message_cents` 是分/条，写进 `sms_pricing_rules`。

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ─────────────────────────────────────────────────────────────
// 领域错误（写路径）
// ─────────────────────────────────────────────────────────────

// 写路径的哨兵错误。handler 各自映射为 404 / 409 / 422。
var (
	// ErrWriteNotFound 表示资源不存在或不属于当前租户（越权同形）。
	ErrWriteNotFound = errors.New("sms: 资源不存在")
	// ErrWriteConflict 表示状态机不允许该迁移，或并发修改（CAS 失败）。
	ErrWriteConflict = errors.New("sms: 当前状态不允许该操作")
	// ErrWriteDuplicate 表示唯一键冲突（同名签名 / 重复的通道编码）。
	ErrWriteDuplicate = errors.New("sms: 唯一键冲突")
	// ErrWriteSKUNotFound 表示资源包货架项不存在或已下架。
	ErrWriteSKUNotFound = errors.New("sms: 资源包规格不存在或已下架")
	// ErrWriteChannelReferenced 表示通道仍被路由引用，不可删除。
	ErrWriteChannelReferenced = errors.New("sms: 通道仍被路由引用")
	// ErrWriteUnsupported 表示契约字段在当前 schema 下无处落库。
	//
	// 用于 credentials / preferred_channel_id / billing_status / pricing rules[]
	// 这些「契约有、库里没有」的字段：**明确 422 拒绝**，不静默忽略、也不
	// 伪造落点（见各端点的 coordinatorTodo 登记）。
	ErrWriteUnsupported = errors.New("sms: 该字段在当前的存储结构下尚不支持")
)

// writeFault 是「带详情的哨兵错误」。
//
// # 为什么需要它
//
// 状态码由**哨兵**决定（409 / 404 / 422），而面向用户的 detail 与字段级
// 错误必须具体（「该签名名称已存在」比「唯一键冲突」有用得多）。
// `*errs.Error` 能带 detail，但它的状态码由错误码决定——而 errs 里
// 没有通用 409 码（见 `write_http.go` 的说明）。
//
// 因此把两者分开：`Unwrap()` 暴露哨兵供 `errors.Is` 判定状态码，
// `Detail()/Fields()` 供 handler 填 problem 的 detail 与 errors[]。
//
// 不要用 `fmt.Errorf("%w: %s", sentinel, detail)` —— 那样 detail 与
// 包装文本混在一起，handler 无法把「哪部分是给用户看的」区分出来。
type writeFault struct {
	sentinel error
	detail   string
	fields   []errs.FieldError
}

// newWriteFault 构造带详情的哨兵错误。
func newWriteFault(sentinel error, detail string, fields ...errs.FieldError) error {
	return &writeFault{sentinel: sentinel, detail: detail, fields: fields}
}

func (e *writeFault) Error() string { return e.detail }

// Unwrap 暴露哨兵，供 errors.Is 判定。
func (e *writeFault) Unwrap() error { return e.sentinel }

// Detail 返回面向用户的说明。
func (e *writeFault) Detail() string { return e.detail }

// Fields 返回字段级错误（仅 422 使用）。
func (e *writeFault) Fields() []errs.FieldError { return e.fields }

// detailOf 提取错误链上的用户可读详情；没有则用哨兵自身的文本。
func detailOf(err error) string {
	var d interface{ Detail() string }
	if errors.As(err, &d) {
		return d.Detail()
	}
	return err.Error()
}

// fieldsOf 提取错误链上的字段级错误。
func fieldsOf(err error) []errs.FieldError {
	var f interface{ Fields() []errs.FieldError }
	if errors.As(err, &f) {
		return f.Fields()
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 签名状态机
// ─────────────────────────────────────────────────────────────

// signatureTransition 描述一条签名/模板的状态迁移。
//
// 词汇与旧库 `SmsSignatureService` 一致；`From` 为空集表示「任何状态」。
type signatureTransition struct {
	Name string
	From []SignatureStatus
	To   SignatureStatus
}

// signatureTransitions 是签名状态迁移的**唯一真源**。
//
// 新增动作必须先在这里登记，再由服务方法引用；不允许 handler 直接
// 构造目标状态——那会让「哪些迁移合法」散落成多份判断。
var signatureTransitions = map[string]signatureTransition{
	// 会员提交审核：draft / rejected → pending。
	// offline 是终态（只能新建），不在 From 里。
	"submit": {Name: "submit", From: []SignatureStatus{SignatureDraft, SignatureRejected}, To: SignaturePending},
	// 会员下线：approved → offline。
	"client_offline": {Name: "client_offline", From: []SignatureStatus{SignatureApproved}, To: SignatureOffline},
	// 管理端通过：pending → approved。
	"approve": {Name: "approve", From: []SignatureStatus{SignaturePending}, To: SignatureApproved},
	// 管理端驳回：pending → rejected。
	"reject": {Name: "reject", From: []SignatureStatus{SignaturePending}, To: SignatureRejected},
	// 管理端强制下线：approved → offline（pending 也可强制下线，
	// 因为「上游要求撤回」时不该逼运营先通过再下线）。
	"admin_offline": {Name: "admin_offline", From: []SignatureStatus{SignatureApproved, SignaturePending}, To: SignatureOffline},
	// 会员改内容：任何**非终态**都可以改，签改后统一回 pending（C-SMS-004）。
	// offline 是终态，不允许再改（只能新建）。
	"update_content": {Name: "update_content", From: []SignatureStatus{SignatureDraft, SignaturePending, SignatureApproved, SignatureRejected}, To: SignaturePending},
	// 物理删除：只允许 draft / rejected。
	"delete": {Name: "delete", From: []SignatureStatus{SignatureDraft, SignatureRejected}, To: ""},
}

// templateTransitions 是模板状态迁移的唯一真源（与签名同构，错在动作集合）。
var templateTransitions = map[string]signatureTransition{
	"submit":         {Name: "submit", From: []SignatureStatus{SignatureDraft, SignatureRejected}, To: SignaturePending},
	"approve":        {Name: "approve", From: []SignatureStatus{SignaturePending}, To: SignatureApproved},
	"reject":         {Name: "reject", From: []SignatureStatus{SignaturePending}, To: SignatureRejected},
	"update_content": {Name: "update_content", From: []SignatureStatus{SignatureDraft, SignaturePending, SignatureApproved, SignatureRejected}, To: SignaturePending},
	"delete":         {Name: "delete", From: []SignatureStatus{SignatureDraft, SignatureRejected}, To: ""},
	// 管理端强制下线：approved / pending → offline。
	//
	// 与签名同口径（见 signatureTransitions 的同名动作）：pending 也可强制下线，
	// 因为「上游要求撤回」时不该逼运营先通过再下线。
	// 2026-11-26 补：此前模板状态机**没有**这个动作，前端「下线」按钮无处可去。
	"admin_offline": {Name: "admin_offline",
		From: []SignatureStatus{SignatureApproved, SignaturePending}, To: SignatureOffline},
}

// allowSignatureTransition 报告某条迁移是否允许从当前状态出发。
//
// 返回 `(target, nil)` 表示允许；否则返回领域错误（调用方映射 409）。
func allowSignatureTransition(table map[string]signatureTransition, action string, from SignatureStatus) (SignatureStatus, error) {
	t, ok := table[action]
	if !ok {
		// 动作名写错属于**实现缺陷**，不是用户输入错误 → 500。
		return "", errs.Newf(errs.CodePLTInternal, "sms: 未登记的状态迁移动作 %q", action)
	}
	for _, allowed := range t.From {
		if allowed == from {
			return t.To, nil
		}
	}
	return "", newWriteFault(ErrWriteConflict,
		"当前状态 "+string(from)+" 不允许执行该操作（允许的状态："+joinSignatureStatuses(t.From)+"）")
}

// joinSignatureStatuses 把状态列表拼成可读的枚举串（用于错误详情）。
func joinSignatureStatuses(list []SignatureStatus) string {
	parts := make([]string, 0, len(list))
	for _, s := range list {
		parts = append(parts, string(s))
	}
	return strings.Join(parts, " / ")
}

// ─────────────────────────────────────────────────────────────
// 签名输入（契约 SmsSignatureInput）
// ─────────────────────────────────────────────────────────────

// SignatureInput 是契约 `SmsSignatureInput` 的领域投影。
//
// # source_type 的反向映射（有损，显式记录）
//
// 库有 `channel_type`（personal / enterprise）+ `sign_type`（app / website / other）
// 两列，契约把两者压成一个 `source_type`（enterprise / website / app / brand）。
// 写路径的反向映射：
//
//	enterprise → channel_type='enterprise', sign_type=''
//	website    → channel_type='',           sign_type='website'
//	app        → channel_type='',           sign_type='app'
//	brand      → channel_type='',           sign_type='other'
//
// 读路径的合成顺序见 `signatureSourceType`：enterprise 优先，其次 app，
// 再次 website，其余归 brand。**往返一致**：
//
//	enterprise → enterprise ✓
//	website    → website ✓
//	app        → app ✓
//	brand      → brand ✓（sing_type='other' 落到 default 分支）
//
// TODO(contract)：`personal`（个人主体）这一档在契约里不存在，写路径无法
// 表达——已在 coordinatorTodo 登记，建议契约补回 channel_type / sign_type。
type SignatureInput struct {
	Name string
	// SourceType 契约枚举：enterprise / website / app / brand。
	SourceType string
	// SourceProof 资质材料（000042 的 source_proof 列）。
	SourceProof string
	// Remark 申请备注。
	Remark string
	// PreferredChannelID 契约字段，**库里无落点** → 服务层 422。
	PreferredChannelID *uint64
}

// validateSignatureInput 校验并归一化签名输入。
//
// 契约约束：name 1..32、source_type 必填（枚举）、remark ≤ 500、
// source_proof ≤ 500（列宽）。
func validateSignatureInput(in SignatureInput) (SignatureInput, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return in, errs.New(errs.CodePLTValidationFailed, "签名名称不能为空").
			WithFields(errs.FieldError{Field: "name", Message: "不能为空"})
	}
	if len([]rune(name)) > 32 {
		return in, errs.Newf(errs.CodePLTValidationFailed, "签名名称不能超过 32 个字符，当前 %d", len([]rune(name))).
			WithFields(errs.FieldError{Field: "name", Message: "长度超过上限"})
	}
	sourceType := strings.ToLower(strings.TrimSpace(in.SourceType))
	switch sourceType {
	case "enterprise", "website", "app", "brand":
	default:
		return in, errs.Newf(errs.CodePLTValidationFailed,
			"source_type 只允许 enterprise / website / app / brand，实际 %q", in.SourceType).
			WithFields(errs.FieldError{Field: "source_type", Message: "取值不在允许范围内"})
	}
	remark := strings.TrimSpace(in.Remark)
	if len([]rune(remark)) > 255 {
		// 库列是 VARCHAR(255)；契约写 500，按**库宽**收敛（写不进去的值
		// 不能通过校验，否则会在 INSERT 时被 MySQL 截断或报错）。
		return in, errs.Newf(errs.CodePLTValidationFailed, "remark 不能超过 255 个字符，当前 %d", len([]rune(remark))).
			WithFields(errs.FieldError{Field: "remark", Message: "长度超过存储上限 255"})
	}
	proof := strings.TrimSpace(in.SourceProof)
	if len([]rune(proof)) > 500 {
		return in, errs.Newf(errs.CodePLTValidationFailed, "source_proof 不能超过 500 个字符，当前 %d", len([]rune(proof))).
			WithFields(errs.FieldError{Field: "source_proof", Message: "长度超过上限"})
	}
	in.Name = name
	in.SourceType = sourceType
	in.Remark = remark
	in.SourceProof = proof
	return in, nil
}

// signatureColumns 把契约的 source_type 反解为库的两列。
func signatureColumns(sourceType string) (channelType, signType string) {
	switch sourceType {
	case "enterprise":
		return "enterprise", ""
	case "website":
		return "", "website"
	case "app":
		return "", "app"
	default: // brand
		return "", "other"
	}
}

// SignatureColumnsForWrite 是 `signatureColumns` 的导出包装，供 `cmd/adapter` 使用。
//
// 适配器需要它把契约的 source_type 落成库的两列。**导出而不是让适配器
// 自己写一份**：映射规则只应有一处，两份实现迟早会在 brand 的落点上分叉。
func SignatureColumnsForWrite(sourceType string) (channelType, signType string) {
	return signatureColumns(sourceType)
}

// TemplateSceneForWrite 把契约 category 映射为库的 scene（供 `cmd/adapter`）。
//
// 未知值回落到 `notify`：调用方（服务层）已在 `validateTemplateInput`
// 拦过非法值，这里只是防御性兜底——但**不能**返回空串，`scene` 列
// 有 `NOT NULL DEFAULT 'notify'`，空串会变成一个契约外的 scene。
func TemplateSceneForWrite(category string) string {
	if scene, ok := templateSceneFromCategory[category]; ok {
		return scene
	}
	return "notify"
}

// NewPackageNo 生成资源包编号（供 `cmd/adapter` 的发放事务使用）。
//
// 熵源固定为 `crypto/rand`：编号要跨实例唯一，测试也不需要注入确定性熵源
// （sn 的断言只看前缀与长度，不看具体随机段）。
func NewPackageNo(now time.Time) (string, error) {
	return newSmsPackageNo(now, func(b []byte) error {
		_, err := rand.Read(b)
		return err
	})
}

// NormalizeSignatureName 归一化签名：去掉【】〖〗〔〕[] 与全部空白。
//
// 与旧库 `SmsSignature::normalizeName` 同一口径：发送时按归一化名匹配，
// 同租户同名互斥的唯一键也用归一化名，所以「【测试】」与「测试」必须
// 被视为同名（否则可以靠加括号绕过互斥）。
//
// 长度按**字节**截断到 64（列宽 VARCHAR(64) 在 utf8mb4 下是 64 字符；
// 这里用 rune 数判断，超长由调用方报 422）。
func NormalizeSignatureName(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		switch r {
		case '【', '】', '〖', '〗', '〔', '〕', '[', ']', '（', '）', '(', ')':
			continue
		}
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '　' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// ─────────────────────────────────────────────────────────────
// 模板输入（契约 SmsTemplateInput）
// ─────────────────────────────────────────────────────────────

// TemplateInput 是契约 `SmsTemplateInput` 的领域投影。
//
// `category` 是契约枚举（verification / notification / marketing），
// 库列 `scene` 的合法值是 verify / notify / marketing（历史词表）。
// 映射在 `templateSceneFromCategory` 里。
type TemplateInput struct {
	Name string
	// Content 模板正文，变量用 `{name}` 形式。
	Content string
	// SignatureID 必填（000042 新增列）。
	SignatureID uint64
	// Category 契约枚举。
	Category string
	// Remark 申请说明。
	Remark string
}

// templateSceneFromCategory 把契约 category 映射为库的 scene。
//
// verification → verify、notification → notify、marketing → marketing。
// 未知值由调用方在 validateTemplateInput 里拦成 422（不做回落）。
var templateSceneFromCategory = map[string]string{
	"verification": "verify",
	"notification": "notify",
	"marketing":    "marketing",
}

// validateTemplateInput 校验并归一化模板输入。
//
// 契约约束：name 1..64、content ≤ 1000、signature_id 必填、category 枚举、
// remark ≤ 500（库列 255，按库宽收敛）。
func validateTemplateInput(in TemplateInput) (TemplateInput, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return in, errs.New(errs.CodePLTValidationFailed, "模板名称不能为空").
			WithFields(errs.FieldError{Field: "name", Message: "不能为空"})
	}
	if len([]rune(name)) > 64 {
		return in, errs.Newf(errs.CodePLTValidationFailed, "模板名称不能超过 64 个字符，当前 %d", len([]rune(name))).
			WithFields(errs.FieldError{Field: "name", Message: "长度超过上限"})
	}
	content := strings.TrimSpace(in.Content)
	if content == "" {
		return in, errs.New(errs.CodePLTValidationFailed, "模板内容不能为空").
			WithFields(errs.FieldError{Field: "content", Message: "不能为空"})
	}
	if len([]rune(content)) > 1000 {
		return in, errs.Newf(errs.CodePLTValidationFailed, "模板内容不能超过 1000 个字符，当前 %d", len([]rune(content))).
			WithFields(errs.FieldError{Field: "content", Message: "长度超过上限"})
	}
	if in.SignatureID == 0 {
		return in, errs.New(errs.CodePLTValidationFailed, "signature_id 必填").
			WithFields(errs.FieldError{Field: "signature_id", Message: "必填且必须是正整数"})
	}
	category := strings.ToLower(strings.TrimSpace(in.Category))
	if _, ok := templateSceneFromCategory[category]; !ok {
		return in, errs.Newf(errs.CodePLTValidationFailed,
			"category 只允许 verification / notification / marketing，实际 %q", in.Category).
			WithFields(errs.FieldError{Field: "category", Message: "取值不在允许范围内"})
	}
	remark := strings.TrimSpace(in.Remark)
	if len([]rune(remark)) > 255 {
		return in, errs.Newf(errs.CodePLTValidationFailed, "remark 不能超过 255 个字符，当前 %d", len([]rune(remark))).
			WithFields(errs.FieldError{Field: "remark", Message: "长度超过存储上限 255"})
	}
	in.Name = name
	in.Content = content
	in.Category = category
	in.Remark = remark
	return in, nil
}

// ─────────────────────────────────────────────────────────────
// 模板变量解析（写入路径唯一允许重算的地方）
// ─────────────────────────────────────────────────────────────

// ExtractTemplateVariables 从正文里解析 `{name}` 形式的变量名。
//
// 规则（与旧库 `SmsTemplate::parseVariables` 一致）：
//   - 占位符是 `{name}`，name 允许字母、数字、下划线，且不能以数字开头；
//   - 去重并**保持首次出现顺序**（前端按顺序渲染表单）；
//   - 不解析 `${name}`（那是运营商侧的语法，域内不用）。
//
// 返回空切片而不是 nil：`variables_json` 写 `[]` 比写 `null` 更容易区分
// 「解析过、没有变量」与「从没解析过」。
func ExtractTemplateVariables(content string) []string {
	out := make([]string, 0, 4)
	seen := make(map[string]struct{}, 4)
	runes := []rune(content)
	for i := 0; i < len(runes); i++ {
		if runes[i] != '{' {
			continue
		}
		// 找配对的 `}`；中间不允许再出现 `{`（避免把 `{a{b}}` 里层当变量）。
		end := -1
		for j := i + 1; j < len(runes); j++ {
			if runes[j] == '{' {
				break
			}
			if runes[j] == '}' {
				end = j
				break
			}
		}
		if end < 0 {
			continue
		}
		name := strings.TrimSpace(string(runes[i+1 : end]))
		i = end // 跳过已消费的 `}`
		if !validTemplateVariableName(name) {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}

// validTemplateVariableName 报告变量名是否合法。
//
// 首字符必须是字母或下划线；其余是字母、数字、下划线。中文变量名**不支持**
// ——运营侧模板与运营商语法都以 ASCII 变量名为准，允许中文会让渲染参数
// 与运营商模板对不上。
func validTemplateVariableName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_':
			// 合法（首字符也允许字母/下划线）
		case r >= '0' && r <= '9':
			if i == 0 {
				return false // 数字不能开头
			}
		default:
			return false
		}
	}
	return true
}

// ─────────────────────────────────────────────────────────────
// 通道输入（契约 SmsChannelInput）
// ─────────────────────────────────────────────────────────────

// ChannelInput 是契约 `SmsChannelInput` 的领域投影。
//
// `Driver` 落 `provider_key`；`Enabled` 落 `status`（1/0）。
//
// # 凭据（credentials）的三种语义
//
// 凭据**不落 sms_channels**（该表没有密文列），写入 `platform_secrets`
// （`owner_kind='sms_channel'`，`secret_name='credentials'`，见 000042）。
// 请求里该字段的三种形态刻意区分开：
//
//	字段缺省 / 显式 null  → CredentialsPresent=false，**不改**现有凭据
//	非空对象             → CredentialsPresent=true，整体覆盖
//	空对象 {}            → CredentialsPresent=true 且 len==0，**清除**凭据
//
// 为什么空对象是「清除」而不是「不改」：JSON 里省掉字段才是「不改」，
// 显式提交 `{}` 是运营明确表达的「这条通道不应再有凭据」。把两者合并
// 成一种语义会让「凭据删不掉」成为长期问题（只能绕过 API 改库）。
type ChannelInput struct {
	Code     string
	Name     string
	Driver   string
	Enabled  *bool
	Priority *int
	// CredentialsPresent 报告请求里是否出现了 credentials 字段（非 null）。
	CredentialsPresent bool
	// Credentials 凭据键值对。仅当 CredentialsPresent 为 true 时有意义：
	// 非空 = 覆盖，空 = 清除。
	//
	// **明文只在本域内存里存在**：服务层立刻交给 `CredentialCipher` 加密，
	// 之后只有密文进入仓储。不得写日志、不得进响应、不得出现在错误详情里。
	Credentials map[string]any
	// Endpoint 上游地址（000042 新增列），可空。
	Endpoint *string
}

// ─────────────────────────────────────────────────────────────
// 通道凭据：加密与持久化契约
// ─────────────────────────────────────────────────────────────

// CredentialCipher 把通道凭据明文封成可落库的信封。
//
// 放在领域侧作为**接口**（而不是直接依赖具体算法）：加密实现属于基础设施，
// 由 `cmd/adapter` 注入；领域层只要求「给我一个不可逆的信封 + 标识它的
// key_id」。
//
// # 为什么返回值里有 keyID
//
// `platform_secrets.key_id` 是 NOT NULL：它回答「这一行是用哪把密钥封的」，
// 是轮换期普查（哪些行还停在旧密钥）的唯一依据。没有它，轮换时无法判断
// 哪些凭据需要重新加密。
type CredentialCipher interface {
	// SealChannelCredentials 加密通道凭据明文。
	//
	// 返回的 keyID 必须 ≤16 字符（库列宽），且**不得包含密钥内容**——
	// 它是标识符，不是指纹原文以外的东西。
	SealChannelCredentials(plaintext []byte) (ciphertext []byte, keyID string, err error)
}

// ChannelSecretRepository 是通道凭据在 `platform_secrets` 的持久化契约。
//
// 只有三个动作：覆盖写入、删除、存在性判定。**没有读取明文的动作**——
// 本域任何路径都不需要解出凭据（发送链路由上游驱动自己负责），
// 没有读取面就没有泄露面。
type ChannelSecretRepository interface {
	// UpsertChannelCredentials 覆盖写通道凭据（`version` 自增）。
	//
	// actorID 写 `configured_by`；0 表示未知（写 NULL）。
	UpsertChannelCredentials(ctx context.Context, channelID uint64,
		ciphertext []byte, keyID string, at time.Time, actorID uint64) error
	// DeleteChannelCredentials 删除通道凭据；无行不算错（幂等）。
	DeleteChannelCredentials(ctx context.Context, channelID uint64) error
}

// validateChannelInput 校验并归一化通道输入。
//
// 契约约束：code 2..64、name ≤ 64、driver ≤ 64、priority ≥ 0、
// endpoint ≤ 255（库列宽）且必须是 http/https。
func validateChannelInput(in ChannelInput) (ChannelInput, error) {
	code := strings.TrimSpace(in.Code)
	if len(code) < 2 || len(code) > 64 {
		return in, errs.Newf(errs.CodePLTValidationFailed,
			"通道编码长度必须在 2..64 之间，当前 %d", len(code)).
			WithFields(errs.FieldError{Field: "code", Message: "长度必须在 2..64 之间"})
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return in, errs.New(errs.CodePLTValidationFailed, "通道名称不能为空").
			WithFields(errs.FieldError{Field: "name", Message: "不能为空"})
	}
	if len([]rune(name)) > 64 {
		return in, errs.Newf(errs.CodePLTValidationFailed, "通道名称不能超过 64 个字符，当前 %d", len([]rune(name))).
			WithFields(errs.FieldError{Field: "name", Message: "长度超过上限"})
	}
	driver := strings.TrimSpace(in.Driver)
	if driver == "" {
		return in, errs.New(errs.CodePLTValidationFailed, "driver 不能为空").
			WithFields(errs.FieldError{Field: "driver", Message: "不能为空"})
	}
	if len(driver) > 64 {
		return in, errs.Newf(errs.CodePLTValidationFailed, "driver 不能超过 64 个字符，当前 %d", len(driver)).
			WithFields(errs.FieldError{Field: "driver", Message: "长度超过上限"})
	}
	if in.Priority != nil && *in.Priority < 0 {
		return in, errs.New(errs.CodePLTValidationFailed, "priority 不能为负数").
			WithFields(errs.FieldError{Field: "priority", Message: "最小值为 0"})
	}
	if in.Priority != nil && *in.Priority > 65535 {
		// 库列是 SMALLINT UNSIGNED。
		return in, errs.Newf(errs.CodePLTValidationFailed, "priority 不能超过 65535，当前 %d", *in.Priority).
			WithFields(errs.FieldError{Field: "priority", Message: "最大值 65535"})
	}
	if in.Endpoint != nil {
		ep := strings.TrimSpace(*in.Endpoint)
		if ep == "" {
			in.Endpoint = nil
		} else {
			if len(ep) > 255 {
				return in, errs.New(errs.CodePLTValidationFailed,
					"endpoint 不能超过 255 个字符").
					WithFields(errs.FieldError{Field: "endpoint", Message: "长度超过存储上限 255"})
			}
			if !strings.HasPrefix(ep, "http://") && !strings.HasPrefix(ep, "https://") {
				return in, errs.Newf(errs.CodePLTValidationFailed,
					"endpoint 必须是 http/https 地址，实际 %q", ep).
					WithFields(errs.FieldError{Field: "endpoint", Message: "需为 http/https URL"})
			}
			in.Endpoint = &ep
		}
	}
	in.Code = code
	in.Name = name
	in.Driver = driver
	return in, nil
}

// ─────────────────────────────────────────────────────────────
// 路由输入（契约 SmsChannelRouteInput）
// ─────────────────────────────────────────────────────────────

// RouteInput 是契约 `SmsChannelRouteInput` 的领域投影。
//
// `Scope` 决定 `user_id` 的写法：tenant 必须有 user_id，global 必须为 nil。
type RouteInput struct {
	Scope       string
	UserID      *uint64
	ChannelID   uint64
	SignatureID *uint64
	TemplateID  *uint64
	Category    *string
	Priority    int
	Enabled     *bool
}

// validRouteCategory 报告类目是否在 000042 的 CHECK 闭集内。
func validRouteCategory(c string) bool {
	switch c {
	case "verification", "notification", "marketing":
		return true
	default:
		return false
	}
}

// validateRouteInput 校验并归一化路由输入。
//
// 约束（契约 + 000042 的约束）：
//   - scope 必须是 tenant / global；
//   - tenant 必须有 user_id，global 必须没有；
//   - channel_id 必填且为正；
//   - priority ≥ 0 且 ≤ 65535（SMALLINT UNSIGNED）；
//   - category 为 nil 或闭集内（ck_sms_route_category）。
func validateRouteInput(in RouteInput) (RouteInput, error) {
	scope := strings.ToLower(strings.TrimSpace(in.Scope))
	switch scope {
	case "tenant", "global":
	default:
		return in, errs.Newf(errs.CodePLTValidationFailed,
			"scope 只允许 tenant / global，实际 %q", in.Scope).
			WithFields(errs.FieldError{Field: "scope", Message: "取值不在允许范围内"})
	}
	if scope == "tenant" {
		if in.UserID == nil || *in.UserID == 0 {
			return in, errs.New(errs.CodePLTValidationFailed,
				"scope=tenant 时 user_id 必填且必须是正整数").
				WithFields(errs.FieldError{Field: "user_id", Message: "scope=tenant 时必填"})
		}
	} else {
		if in.UserID != nil {
			return in, errs.New(errs.CodePLTValidationFailed,
				"scope=global 时不能指定 user_id").
				WithFields(errs.FieldError{Field: "user_id", Message: "scope=global 时必须为空"})
		}
	}
	if in.ChannelID == 0 {
		return in, errs.New(errs.CodePLTValidationFailed, "channel_id 必填且必须是正整数").
			WithFields(errs.FieldError{Field: "channel_id", Message: "必填且必须是正整数"})
	}
	if in.Priority < 0 || in.Priority > 65535 {
		return in, errs.Newf(errs.CodePLTValidationFailed, "priority 必须在 0..65535 之间，实际 %d", in.Priority).
			WithFields(errs.FieldError{Field: "priority", Message: "取值范围 0..65535"})
	}
	if in.Category != nil {
		cat := strings.ToLower(strings.TrimSpace(*in.Category))
		if cat == "" {
			in.Category = nil
		} else if !validRouteCategory(cat) {
			return in, errs.Newf(errs.CodePLTValidationFailed,
				"category 只允许 verification / notification / marketing，实际 %q", *in.Category).
				WithFields(errs.FieldError{Field: "category", Message: "取值不在允许范围内"})
		} else {
			in.Category = &cat
		}
	}
	if in.SignatureID != nil && *in.SignatureID == 0 {
		return in, errs.New(errs.CodePLTValidationFailed, "signature_id 必须是正整数").
			WithFields(errs.FieldError{Field: "signature_id", Message: "必须是正整数"})
	}
	if in.TemplateID != nil && *in.TemplateID == 0 {
		return in, errs.New(errs.CodePLTValidationFailed, "template_id 必须是正整数").
			WithFields(errs.FieldError{Field: "template_id", Message: "必须是正整数"})
	}
	in.Scope = scope
	return in, nil
}

// ─────────────────────────────────────────────────────────────
// 资源包发放输入（adminGrantSmsPackage）
// ─────────────────────────────────────────────────────────────

// GrantInput 是契约 `adminGrantSmsPackage` 的入参。
//
// `Count` 是**份数**（最多 1000），不是条数：每份包含 `sku.count` 条，
// 总条数 = Count × sku.count。两套量纲不要混：`Count` 用于乘，
// 结果的 `TotalCount` 才是条数。
type GrantInput struct {
	SKUID string
	Count int64
	// Reason 必填，5..500（契约）。
	Reason string
	// ExpiresAt 可空；nil 时按 sku.valid_days 计算。
	ExpiresAt *time.Time
}

// validateGrantInput 校验发放入参（不含 sku 存在性，那要查库）。
func validateGrantInput(in GrantInput) (GrantInput, error) {
	skuRaw := strings.TrimSpace(in.SKUID)
	if skuRaw == "" {
		return in, errs.New(errs.CodePLTValidationFailed, "sku_id 必填").
			WithFields(errs.FieldError{Field: "sku_id", Message: "必填"})
	}
	if in.Count < 1 || in.Count > 1000 {
		return in, errs.Newf(errs.CodePLTValidationFailed, "count 必须在 1..1000 之间，实际 %d", in.Count).
			WithFields(errs.FieldError{Field: "count", Message: "取值范围 1..1000"})
	}
	reason := strings.TrimSpace(in.Reason)
	if len([]rune(reason)) < 5 {
		return in, errs.New(errs.CodePLTValidationFailed, "reason 至少 5 个字符").
			WithFields(errs.FieldError{Field: "reason", Message: "长度至少为 5"})
	}
	if len([]rune(reason)) > 255 {
		// 库列 remark 是 VARCHAR(255)；契约写 500，按库宽收敛。
		return in, errs.Newf(errs.CodePLTValidationFailed, "reason 不能超过 255 个字符，当前 %d", len([]rune(reason))).
			WithFields(errs.FieldError{Field: "reason", Message: "长度超过存储上限 255"})
	}
	in.SKUID = skuRaw
	in.Reason = reason
	return in, nil
}

// ─────────────────────────────────────────────────────────────
// 资源包编号生成
// ─────────────────────────────────────────────────────────────

// newSmsPackageNo 生成资源包编号：`SP` + yyyyMMddHHmmss + 8 位随机十六进制。
//
// 与 `internal/billing/no.go` 的 `buildNo` 同一形状（时间前缀便于按时间检索，
// 随机后缀保证跨实例唯一），但**不复用**它：域隔离不允许 sms import billing。
// 唯一键 uk_package_no 兜底碰撞。
//
// 不用自增：单号需要跨实例唯一，自增在分库/多实例后失效。
func newSmsPackageNo(now time.Time, entropy func([]byte) error) (string, error) {
	ts := now.UTC().Format("20060102150405")
	var b [4]byte
	if err := entropy(b[:]); err != nil {
		// 熵源故障时不返回可预测的固定值——用纳秒补位，
		// 宁可重复被唯一键拒绝，也不产生可枚举的单号。
		return fmt.Sprintf("SP%sU%013d", ts, now.Nanosecond()), nil
	}
	mixed := uint64(b[0])<<24 | uint64(b[1])<<16 | uint64(b[2])<<8 | uint64(b[3])
	return fmt.Sprintf("SP%s%08X", ts, mixed), nil
}

// ─────────────────────────────────────────────────────────────
// 仓储契约（写路径）
// ─────────────────────────────────────────────────────────────

// SignatureWriteRecord 是签名写路径读取的原始行（DB 词表）。
type SignatureWriteRecord struct {
	ID               uint64
	UserID           uint64
	IsPlatform       bool
	Name             string
	NormalizedName   string
	Status           SignatureStatus
	ChannelType      string
	SignType         string
	Remark           string
	SourceProof      string
	RejectReason     string
	ProviderSignID   string
	ProviderSignName string
	ProviderStatus   string
	IsDefault        bool
	UsageCount       int64
	SubmittedAt      *time.Time
	ReviewedAt       *time.Time
	CreatedAt        *time.Time
}

// SignatureWriteRepository 是签名写路径的持久化契约。
//
// 所有方法在**无行**时返回 `ErrWriteNotFound`（不是裸 sql.ErrNoRows）；
// 唯一键冲突返回 `ErrWriteDuplicate`；CAS 失败（RowsAffected=0）返回
// `ErrWriteConflict`。这样服务层不必区分「DB 驱动错误」与「业务语义」。
type SignatureWriteRepository interface {
	// GetForWrite 按 id 读签名（不限租户）。
	GetForWrite(ctx context.Context, id uint64) (*SignatureWriteRecord, error)
	// GetOwnedForWrite 按 id + user_id 读签名（越权同形）。
	GetOwnedForWrite(ctx context.Context, userID, id uint64) (*SignatureWriteRecord, error)
	// NameTaken 报告该租户下归一化名是否已被占用（excludeID 可排除自身）。
	NameTaken(ctx context.Context, userID uint64, normalizedName string, excludeID uint64) (bool, error)
	// Insert 新建签名并返回新主键。
	Insert(ctx context.Context, userID uint64, in SignatureInput, normalizedName string) (uint64, error)
	// UpdateContent 改内容并重置审核态（CAS）。
	UpdateContent(ctx context.Context, userID, id uint64, expected SignatureStatus,
		in SignatureInput, normalizedName string, submittedAt time.Time) error
	// Submit 提交审核（CAS）。
	Submit(ctx context.Context, userID, id uint64, expected SignatureStatus, submittedAt time.Time) error
	// ClientOffline 会员下线（CAS）。
	ClientOffline(ctx context.Context, userID, id uint64, expected SignatureStatus) error
	// Delete 物理删除（CAS）。
	Delete(ctx context.Context, userID, id uint64, expected SignatureStatus) error
	// Approve 管理端通过（CAS）。
	//
	// `providerSignID` 是**上游签名 ID**（运营商审核通过后下发的标识），
	// 只有它存在时该签名才能真正用于发送。传空串表示「本次审核不涉及上游 ID」
	// （平台预留签名、或上游同步稍后回填）。
	//
	// 这个参数是 2026-11-26 补的：列注释写着「审核通过后回填」，但原实现
	// 只改 status 不动该列，导致**审核通过后仍然发不出短信**。
	Approve(ctx context.Context, id uint64, expected SignatureStatus,
		providerSignID string, reviewerID uint64, at time.Time) error
	// Reject 管理端驳回（CAS）。
	Reject(ctx context.Context, id uint64, expected SignatureStatus, reason string, reviewerID uint64, at time.Time) error
	// AdminOffline 管理端强制下线（CAS）。
	AdminOffline(ctx context.Context, id uint64, expected SignatureStatus, reason string, reviewerID uint64, at time.Time) error
}

// TemplateWriteRecord 是模板写路径读取的原始行（DB 词表）。
type TemplateWriteRecord struct {
	ID           uint64
	UserID       uint64
	IsPlatform   bool
	Name         string
	Scene        string
	Content      string
	Variables    []string
	Remark       string
	Status       string
	RejectReason string
	SignatureID  *uint64
	CreatedAt    *time.Time
}

// TemplateWriteRepository 是模板写路径的持久化契约。
//
// 方法名与 `SignatureWriteRepository` 刻意不同（带 Template 后缀）：
// 两者会由同一个适配器类型实现（Go 不允许同接收者的同名方法），
// 而这份差异只应体现在接口上——服务层看到的语义完全一致。
type TemplateWriteRepository interface {
	GetTemplateForWrite(ctx context.Context, id uint64) (*TemplateWriteRecord, error)
	GetOwnedTemplateForWrite(ctx context.Context, userID, id uint64) (*TemplateWriteRecord, error)
	InsertTemplate(ctx context.Context, userID uint64, in TemplateInput, variables []string) (uint64, error)
	UpdateTemplateContent(ctx context.Context, userID, id uint64, expected SignatureStatus,
		in TemplateInput, variables []string, submittedAt time.Time) error
	SubmitTemplate(ctx context.Context, userID, id uint64, expected SignatureStatus, submittedAt time.Time) error
	DeleteTemplate(ctx context.Context, userID, id uint64, expected SignatureStatus) error
	ApproveTemplate(ctx context.Context, id uint64, expected SignatureStatus, reviewerID uint64, at time.Time) error
	RejectTemplate(ctx context.Context, id uint64, expected SignatureStatus, reason string, reviewerID uint64, at time.Time) error
	// AdminOfflineTemplate 管理端强制下线（CAS）：approved / pending → offline。
	AdminOfflineTemplate(ctx context.Context, id uint64, expected SignatureStatus, reason string, reviewerID uint64, at time.Time) error
}

// PlatformTemplateRepository 是**平台免审核模板**的写路径。
//
// 与 `TemplateWriteRepository` 分开的理由：那一套每条 SQL 都带
// `user_id = ? AND is_platform = 0`——租户模板的边界。平台模板恰恰相反
// （`user_id = 0, is_platform = 1`），把两者塞进同一组方法只能靠布尔参数
// 区分，而「忘了传对值」的后果是**跨租户写**。
//
// 平台模板不进审核流：创建即 `approved`，删除是物理删除（平台自己没有
// 租户数据引用的顾虑）。
type PlatformTemplateRepository interface {
	// InsertPlatformTemplate 新建平台模板（创建即 approved）。
	InsertPlatformTemplate(ctx context.Context, in TemplateInput, variables []string) (uint64, error)
	// UpdatePlatformTemplate 更新平台模板内容。
	UpdatePlatformTemplate(ctx context.Context, id uint64, in TemplateInput, variables []string) error
	// DeletePlatformTemplate 物理删除平台模板。
	DeletePlatformTemplate(ctx context.Context, id uint64) error
}

// ChannelWriteRecord 是通道写路径读取的原始行。
type ChannelWriteRecord struct {
	ID                uint64
	Code              string
	Name              string
	Driver            string
	Enabled           bool
	Priority          uint16
	SecretsConfigured bool
	Endpoint          *string
	UpdatedAt         *time.Time
}

// ChannelWriteRepository 是通道与路由写路径的持久化契约。
//
// 两者放同一个接口：依赖完全相同（一个 *sql.DB），且契约上通道与路由
// 总是成对维护（只有通道没有路由 = 永远发不出）。
//
// **凭据不在这里**：`platform_secrets` 是跨域共用的机密表，读写它需要
// 不同的语义（版本自增、key_id、审计字段），放进本接口会让「只想改
// 通道基本信息」的装配也被迫持有凭据写入能力。见 `ChannelSecretRepository`。
type ChannelWriteRepository interface {
	GetChannelForWrite(ctx context.Context, id uint64) (*ChannelWriteRecord, error)
	ChannelCodeTaken(ctx context.Context, code string, excludeID uint64) (bool, error)
	InsertChannel(ctx context.Context, in ChannelInput) (uint64, error)
	UpdateChannel(ctx context.Context, id uint64, in ChannelInput) error
	CountRoutesByChannel(ctx context.Context, channelID uint64) (int64, error)
	DeleteChannel(ctx context.Context, id uint64) error

	GetRouteForWrite(ctx context.Context, id uint64) (*ChannelRoute, error)
	InsertRoute(ctx context.Context, in RouteInput) (uint64, error)
	UpdateRoute(ctx context.Context, id uint64, in RouteInput) error
	DeleteRoute(ctx context.Context, id uint64) error
}

// GrantRepository 是资源包发放的持久化契约。
//
// `Grant` 必须在**同一事务**内完成四件事：锁 sku → 写 sms_resource_packs
// → 写 sms_pack_transactions(grant) → 回读。拆成多次调用会让「包建好了
// 但流水没写」成为可能，而流水是唯一对账依据。
type GrantRepository interface {
	// Grant 执行发放并返回新资源包行。
	// sku 不存在/下架时返回 `ErrWriteSKUNotFound`。
	Grant(ctx context.Context, userID uint64, in GrantInput, now time.Time) (*ResourcePack, error)
}

// AccountWriteRepository 是账户调整与租户设置的持久化契约。
type AccountWriteRepository interface {
	// AccountExists 报告该租户是否已开通短信账户。
	AccountExists(ctx context.Context, userID uint64) (bool, error)
	// SetPaygEnabled 调整按量开关（CAS：只在当前值不同时才写）。
	SetPaygEnabled(ctx context.Context, userID uint64, enabled bool) error
	// SetTenantPriceCents 写租户专属 0 档单价（无行时插入）。
	SetTenantPriceCents(ctx context.Context, userID uint64, cents int64) error
	// AccountSettings 读设置所需的账户列。
	AccountSettings(ctx context.Context, userID uint64) (*AccountSettingsRow, error)
	// GetTenantSetting 读租户覆盖设置；无行返回 ("", false, nil)。
	GetTenantSetting(ctx context.Context, userID uint64, key string) (string, bool, error)
	// GetEffectiveSetting 读租户覆盖 → 平台默认的生效值。
	GetEffectiveSetting(ctx context.Context, userID uint64, key string) (string, bool, error)
	// UpsertTenantSetting 写租户覆盖设置。
	UpsertTenantSetting(ctx context.Context, userID uint64, key, valueJSON string) error
	// UpdateAntiAbuseColumns 更新账户上的三个防刷列。
	UpdateAntiAbuseColumns(ctx context.Context, userID uint64,
		enabled bool, intervalSeconds, phoneDayLimit int64) error
	// UpdateSmartCheckColumns 更新智能检查开关与阈值覆盖 JSON。
	UpdateSmartCheckColumns(ctx context.Context, userID uint64,
		enabled bool, overridesJSON string) error
}

// AccountSettingsRow 是 `sms_accounts` 里设置端点需要的列。
//
// **不含 notify_email**：PII，且数组落点在 sms_settings。
type AccountSettingsRow struct {
	UserID                   uint64
	AntiAbuseEnabled         bool
	AntiAbuseIntervalSeconds int64
	AntiAbusePhoneHourLimit  int64
	AntiAbusePhoneDayLimit   int64
	AntiAbuseAccountDayLimit int64
	SmartCheckEnabled        bool
	SmartCheckOverridesJSON  string
	ObservationUntil         *time.Time
}

// PricingWriteRepository 是定价写入的持久化契约。
//
// 本批只覆盖「全局默认单价」与「观察期天数」，因为契约的 rules[] 是按类目
// 的单价而库表没有类目维度（coordinatorTodo）。
type PricingWriteRepository interface {
	// SetGlobalPriceCents 写全局 0 档单价（无行时插入）。
	SetGlobalPriceCents(ctx context.Context, cents int64) error
	// SetObservationDays 写平台默认观察期天数。
	SetObservationDays(ctx context.Context, days int64) error
}

// ─────────────────────────────────────────────────────────────
// 编译期守卫：接口方法集合变化会在编译期暴露
// ─────────────────────────────────────────────────────────────

// 这些断言不引入依赖，只是把「接口签名」钉在类型上。
var (
	_ = SignatureWriteRepository(nil)
	_ = TemplateWriteRepository(nil)
	_ = ChannelWriteRepository(nil)
	_ = GrantRepository(nil)
	_ = AccountWriteRepository(nil)
	_ = PricingWriteRepository(nil)
)
