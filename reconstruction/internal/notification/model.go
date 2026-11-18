// Package notification 是通知域：模板解析、事务 Outbox 投递与投递尝试。
//
// # 域边界
//
// 本域不得 import 其它业务域；只依赖标准库与 `internal/platform/errs`。
// 跨域的同步能力（如「该用户是否能收到该类通知」「站内信落库」）由消费方
// 定义接口、`cmd/` 注入，本域不反向依赖。跨域异步一律走 `platform/contract`
// 的领域事件（如 `message.delivery`）。
//
// 本包覆盖 `db/migrations/000015_notification.up.sql` 的 8 张表：
// 模板、消息流水、场景配置、场景↔模板关联、投递任务、逐次尝试日志、
// 旧口径尝试记录、公告已读。其中真正的**行为**只有三类：
// 模板解析/渲染、投递的租约状态机、尝试记录的状态迁移；其余表以结构体 +
// 校验表达约束（配置的乐观锁 revision、公告已读的幂等唯一键）。
//
// # 核心不变量
//
//  1. **投递幂等**：同一业务事件（`event_key` 为事件摘要）重复发布不得产生
//     第二次投递；同一「消息-接收人 + 渠道」只允许一条投递任务
//     （`uk_recipient_channel`）。幂等由「仓储返回已存在行」实现，
//     服务层不得把「已存在」当成错误，也不得复活已有终态。
//  2. **一次投递多次尝试**：`message_deliveries` 与 `message_delivery_attempt_logs`
//     是一对多；`attempt_no` 与 `deliveries.attempts` 对应，
//     **最后一次尝试决定终态**（成功 → accepted/delivered；失败且耗尽重试 → failed）。
//  3. **重试有界**：失败退回 pending 前必须检查尝试次数上限，超过即终态 failed。
//     无限重试会把一条永远失败的通知变成永不停止的日志与费用泄漏。
//  4. **unknown 是终态**：不可判定是否送达（如厂商超时）时不得自动重发，
//     否则可能给用户重复扣费/重复发码。需要重发必须人工显式重建投递。
//  5. **租约是栅栏（fencing）**：只有持有当前 `lease_key` 的 worker 才能写结果；
//     租约过期被回收后，旧 worker 的迟到结果必须被拒绝。
//  6. 本域**没有金额列**。将来若出现计费（如短信成本），一律 `int64` 分。
//     时间一律由注入时钟给出（UTC），便于测试推进与审计对齐。
//  7. `payload_encrypted` / `configuration_encrypted` 是**密文**：本域只透传，
//     不解密、不写日志、不进错误文案（P0 R-23：解密失败必须 fail-fast，
//     旧系统曾静默退化成明文）。
//
// # 错误码选择
//
// 本域已登记的错误码只有 `NTF_TEMPLATE_NOT_FOUND` 与 `NTF_DELIVERY_FAILED`。
// 模板缺失用前者；投递状态机/仓储语义异常用后者（502，表示投递链路失败）。
// 纯入参校验与非法状态转换复用 `PLT_VALIDATION_FAILED`（422），与 catalog 域
// 的校验口径一致。待专用码（如 `NTF_DELIVERY_NOT_FOUND`）登记后应替换
// 这里用 `PLT_NOT_FOUND` 的兜底。
package notification

import (
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// 校验上限，与 `000015_notification.up.sql` 的列宽一致。
//
// 在应用层复述一次列宽不是为了「双保险」，而是为了让非法输入在**进入事务前**
// 就以 422 拒绝：MySQL 在严格模式下会报 1406（数据过长），那条错误会带着
// SQL 语句进日志，既噪音大又难定位到具体字段。
const (
	// maxTokenLen 是所有「编码类」列的统一上限：模板 code、场景、业务类型、
	// 错误码、租约令牌在迁移里都是 VARCHAR(64)，因此共用一个常量，
	// 避免六份 64 的魔法数字各自漂移。
	maxTokenLen       = 64
	maxNameLen        = 120
	maxDescriptionLen = 500
	maxSubjectLen     = 255
	maxErrorMsgLen    = 500
	maxChannelNameLen = 128
	maxEventKeyLen    = 64
	maxVarNameLen     = 64
)

// Channel 是发送渠道。
//
// 取值来自迁移注释（email / sms / message），与旧库一致；
// 不做别名归一（如 "mail"→"email"），因为模板与场景关联都按该列做唯一键，
// 别名会让同一渠道出现两套模板却都「看起来」可用。
type Channel string

const (
	// ChannelMessage 站内信
	ChannelMessage Channel = "message"
	// ChannelEmail 邮件
	ChannelEmail Channel = "email"
	// ChannelSMS 短信
	ChannelSMS Channel = "sms"
)

// Valid 报告渠道是否合法。
func (c Channel) Valid() bool {
	switch c {
	case ChannelMessage, ChannelEmail, ChannelSMS:
		return true
	default:
		return false
	}
}

// Purpose 是消息用途（旧库 `messages.purpose` 的三种实测值）。
//
// verification 与 notification 混用会出事故（验证码被当成营销消息静网），
// 因此不是自由字符串。
type Purpose string

const (
	// PurposeNotification 业务通知
	PurposeNotification Purpose = "notification"
	// PurposeSystem 系统消息
	PurposeSystem Purpose = "system"
	// PurposeVerification 验证码/校验类
	PurposeVerification Purpose = "verification"
)

// Valid 报告用途是否合法。
func (p Purpose) Valid() bool {
	switch p {
	case PurposeNotification, PurposeSystem, PurposeVerification:
		return true
	default:
		return false
	}
}

// Audience 是模板受众。
//
// 旧库模板表存量值同时有 user / customer / admin（见迁移注释），
// 因此这里**不能**收紧成 customer/admin 两种——ETL 会失败。
// 场景配置与场景↔模板关联则只接受 customer/admin，
// 由 MessageConfiguration.Validate 与 SceneTemplate.Validate 单独约束。
type Audience string

const (
	// AudienceUser 会员（站内通知等面向 C 端的基础模板）
	AudienceUser Audience = "user"
	// AudienceCustomer 客户（用户中心场景）
	AudienceCustomer Audience = "customer"
	// AudienceAdmin 管理员（后台告警场景）
	AudienceAdmin Audience = "admin"
)

// Valid 报告受众是否合法（模板允许三种）。
func (a Audience) Valid() bool {
	switch a {
	case AudienceUser, AudienceCustomer, AudienceAdmin:
		return true
	default:
		return false
	}
}

// ValidForScene 报告受众能否出现在场景配置/关联里。
//
// `user` 是模板历史存量值，不是可配置的受众：场景公告只发给客户或管理员。
func (a Audience) ValidForScene() bool {
	return a == AudienceCustomer || a == AudienceAdmin
}

// DeliveryStatus 是投递任务状态（`ck_ntf_delivery_status`）。
//
// 迁移的状态机：
//
//	pending → processing → accepted / delivered / failed / unknown
//
// 只有 `failed` 且失败可重试时才回到 `pending`；`unknown` 一律终态。
type DeliveryStatus string

const (
	// DeliveryPending 待投递（可被 worker 领取）
	DeliveryPending DeliveryStatus = "pending"
	// DeliveryProcessing 已领取，持有租约
	DeliveryProcessing DeliveryStatus = "processing"
	// DeliveryAccepted 渠道已受理（异步送达，如短信网关返回受理成功）
	DeliveryAccepted DeliveryStatus = "accepted"
	// DeliveryDelivered 渠道确认送达
	DeliveryDelivered DeliveryStatus = "delivered"
	// DeliveryFailed 终态失败（重试耗尽或不可重试）
	DeliveryFailed DeliveryStatus = "failed"
	// DeliveryUnknown 结果不可判定（终态，不自动重发）
	DeliveryUnknown DeliveryStatus = "unknown"
)

// Valid 报告状态是否合法。
func (s DeliveryStatus) Valid() bool {
	switch s {
	case DeliveryPending, DeliveryProcessing, DeliveryAccepted,
		DeliveryDelivered, DeliveryFailed, DeliveryUnknown:
		return true
	default:
		return false
	}
}

// Terminal 报告状态是否为终态。
//
// pending 处于重试等待中，processing 正被投递，都不是终态。
func (s DeliveryStatus) Terminal() bool {
	switch s {
	case DeliveryAccepted, DeliveryDelivered, DeliveryFailed, DeliveryUnknown:
		return true
	case DeliveryPending, DeliveryProcessing:
		return false
	default:
		return false
	}
}

// Success 报告状态是否表示「已送达/已受理」。
func (s DeliveryStatus) Success() bool {
	return s == DeliveryAccepted || s == DeliveryDelivered
}

// AttemptStatus 是逐次尝试日志状态（`ck_ntf_attempt_log_status`）。
//
// 与 DeliveryStatus 分开：尝试是「一次发送动作」，它的 success 只说明
// 这一次尝试被渠道接受；投递任务是否能进 accepted/delivered 还取决于
// 渠道语义（本次 success 直接落 accepted/delivered，由服务层决定）。
type AttemptStatus string

const (
	// AttemptProcessing 尝试进行中（领取时写入，finished_at 为 NULL）
	AttemptProcessing AttemptStatus = "processing"
	// AttemptSuccess 尝试成功
	AttemptSuccess AttemptStatus = "success"
	// AttemptFailed 尝试失败
	AttemptFailed AttemptStatus = "failed"
	// AttemptUnknown 尝试结果不可判定
	AttemptUnknown AttemptStatus = "unknown"
)

// Valid 报告尝试状态是否合法。
func (s AttemptStatus) Valid() bool {
	switch s {
	case AttemptProcessing, AttemptSuccess, AttemptFailed, AttemptUnknown:
		return true
	default:
		return false
	}
}

// AttemptResult 是旧口径尝试记录的结果（`ck_ntf_attempt_status`）。
//
// 旧表只有 success / failed 两种；它服务于审计导出（全量 468 行），
// 不参与新状态机的重试判定。
type AttemptResult string

const (
	// ResultSuccess 成功
	ResultSuccess AttemptResult = "success"
	// ResultFailed 失败
	ResultFailed AttemptResult = "failed"
)

// Valid 报告结果是否合法。
func (r AttemptResult) Valid() bool {
	switch r {
	case ResultSuccess, ResultFailed:
		return true
	default:
		return false
	}
}

// Template 是通知模板（`notification_notification_templates` 的读模型）。
//
// 只暴露解析与渲染所需字段。`variables_json` 在适配器里解码成 Variables
// （模板声明了哪些变量），`provider_variables_json` 解码成映射
// （模板变量名 → 供应商变量名），本域只用前者做渲染校验。
type Template struct {
	ID          uint64
	Channel     Channel
	Code        string
	Name        string
	Description string
	Audience    Audience
	// SceneCode 是所属场景；未映射的旧模板为 "__unmapped"（迁移既有约定）。
	SceneCode *string
	// Subject 仅邮件渠道有值；其它渠道必须为空。
	Subject *string
	// Content 是管理员维护的公开正文（非密文），可含 {{变量}} 占位符。
	Content string
	// Variables 是模板声明的变量名（来自 variables_json 数组）。
	Variables []string
	// ProviderVariables 是模板变量 → 供应商变量名的映射。
	ProviderVariables map[string]string
	// ProviderTemplateID 是运营商/供应商模板号（短信必需，邮件/站内信为空）。
	ProviderTemplateID *string
	// Enabled 对应 is_enabled；解析只使用启用模板。
	Enabled bool
	// Custom 对应 is_custom（后台自定义或内置）。
	Custom bool
	// SortOrder 是同场景同渠道内的候选顺序。
	SortOrder uint32
}

// Validate 校验模板行。
//
// 这里**不校验 ID**：写入路径（管理端新建）在分配主键前也需要跑同一套校验，
// 把 ID 绑进来会让「先校验再插入」永远失败。读取路径由服务层另行要求 ID 非零。
func (t *Template) Validate() error {
	if t == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 模板不能为 nil")
	}
	if !t.Channel.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "模板渠道非法：%q（只允许 email/sms/message）", t.Channel)
	}
	if !validToken(t.Code) {
		return errs.Newf(errs.CodePLTValidationFailed,
			"模板 code %q 非法：非空、不超过 %d 字节，只允许字母数字与 _ . - :", t.Code, maxTokenLen)
	}
	if strings.TrimSpace(t.Name) == "" || utf8.RuneCountInString(t.Name) > maxNameLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"模板名称非法：非空且不超过 %d 字", maxNameLen)
	}
	if utf8.RuneCountInString(t.Description) > maxDescriptionLen {
		return errs.Newf(errs.CodePLTValidationFailed, "模板描述不超过 %d 字", maxDescriptionLen)
	}
	if !t.Audience.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "模板受众非法：%q", t.Audience)
	}
	if t.SceneCode != nil {
		if !validToken(*t.SceneCode) {
			return errs.Newf(errs.CodePLTValidationFailed, "模板场景编码非法：%q", *t.SceneCode)
		}
	}
	if strings.TrimSpace(t.Content) == "" {
		return errs.New(errs.CodePLTValidationFailed, "模板正文不能为空")
	}
	// 主题与渠道绑定：非邮件渠道留主题只会让人误以为「短信也会发标题」，
	// 更重要的是解析器按渠道选字段，残留主题会掩盖配置错误。
	switch t.Channel {
	case ChannelEmail:
		if t.Subject == nil || strings.TrimSpace(*t.Subject) == "" {
			return errs.New(errs.CodePLTValidationFailed, "邮件模板必须有非空主题")
		}
		if utf8.RuneCountInString(*t.Subject) > maxSubjectLen {
			return errs.Newf(errs.CodePLTValidationFailed, "邮件主题不超过 %d 字", maxSubjectLen)
		}
	case ChannelSMS, ChannelMessage:
		if t.Subject != nil && strings.TrimSpace(*t.Subject) != "" {
			return errs.Newf(errs.CodePLTValidationFailed,
				"%s 渠道不应有邮件主题", t.Channel)
		}
	default:
		// 渠道已在上面拒绝，这里只是让 exhaustive linter 看到显式 default。
	}
	seen := make(map[string]struct{}, len(t.Variables))
	for _, name := range t.Variables {
		if !validVarName(name) {
			return errs.Newf(errs.CodePLTValidationFailed,
				"模板变量名 %q 非法：只允许字母数字下划线，且不以数字开头", name)
		}
		if _, dup := seen[name]; dup {
			return errs.Newf(errs.CodePLTValidationFailed, "模板变量 %q 重复声明", name)
		}
		seen[name] = struct{}{}
	}
	for name := range t.ProviderVariables {
		if !validVarName(name) {
			return errs.Newf(errs.CodePLTValidationFailed,
				"供应商变量映射的模板变量名 %q 非法", name)
		}
	}
	return nil
}

// Message 是业务消息流水（`notification_messages`）。
//
// 一行 = 一个业务事件。`event_key` 是
// `sha256(eventKey:scene:businessType:businessId)` 的 64 位十六进制摘要
// （旧库实测格式），由发布方计算；本域只校验格式，不重算——
// 重算需要知道旧系统的拼接细节，把哈希算法搬进本域会让 ETL 与线上实现分叉。
type Message struct {
	ID           uint64
	EventKey     string
	Scene        string
	Purpose      Purpose
	BusinessType string
	BusinessID   uint64
	CreatedAt    time.Time
}

// Validate 校验消息流水。
func (m *Message) Validate() error {
	if m == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 消息不能为 nil")
	}
	if !validEventKey(m.EventKey) {
		return errs.Newf(errs.CodePLTValidationFailed,
			"event_key 必须是 %d 位十六进制摘要，实际 %q", maxEventKeyLen, m.EventKey)
	}
	if !validToken(m.Scene) {
		return errs.Newf(errs.CodePLTValidationFailed, "消息场景编码非法：%q", m.Scene)
	}
	if !m.Purpose.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "消息用途非法：%q", m.Purpose)
	}
	if !validToken(m.BusinessType) {
		return errs.Newf(errs.CodePLTValidationFailed, "业务对象类型非法：%q", m.BusinessType)
	}
	if m.BusinessID == 0 {
		// 跨域只存 ID，0 表示「没有业务对象」，那样的消息无法追溯来源。
		return errs.New(errs.CodePLTValidationFailed, "业务对象 ID 不能为 0")
	}
	if m.CreatedAt.IsZero() {
		return errs.New(errs.CodePLTValidationFailed, "消息创建时间不能为零值")
	}
	return nil
}

// Delivery 是投递任务（`notification_message_deliveries`）。
//
// `RecipientID` 指向 `notification_message_recipients`（消息-接收人行，
// 不是用户 ID）。该表尚未迁入本批迁移，因此本域不建外键、也不解释其内容。
type Delivery struct {
	ID uint64
	// RecipientID 是「消息-接收人」行主键；同一接收人同一渠道只有一条投递。
	RecipientID uint64
	// RequestKey 是固定发送请求 UUID，重试保持不变（供渠道侧幂等）。
	RequestKey string
	Channel    Channel
	// ChannelName 是发送通道名称快照（通道配置可能被改名，历史必须可读）。
	ChannelName string
	// PayloadEncrypted 是收件地址与渲染结果的密文；本域不解析、不日志。
	PayloadEncrypted string
	Status           DeliveryStatus
	// Attempts 是实际领取次数，与最后一次尝试日志的 attempt_no 对应。
	Attempts uint32
	// NextAttemptAt 是允许再次投递的时间（指数退避）。
	NextAttemptAt time.Time
	// QueueAfter 是队列补投租约到期时间，避免重复推送。
	QueueAfter time.Time
	// LeaseKey 是当前 worker 的领取令牌；空闲时为空串。
	LeaseKey string
	// LeaseUntil 是租约截止时间；空闲时为 nil。
	LeaseUntil *time.Time
	// ErrorCode 是不含厂商响应正文的安全错误编码。
	ErrorCode string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Validate 校验投递行的持久化形状。
//
// 状态与租约字段必须自洽：processing 一定持有租约，其它状态一定没有。
// 不自洽的行多半意味着「回收时只清了一半字段」，继续投递会让两个 worker
// 同时认为自己持有任务。
func (d *Delivery) Validate() error {
	if d == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 投递任务不能为 nil")
	}
	if d.ID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "投递任务 ID 不能为 0")
	}
	if d.RecipientID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "投递接收对象 ID 不能为 0")
	}
	if !validUUID36(d.RequestKey) {
		return errs.Newf(errs.CodePLTValidationFailed, "request_key 必须是 36 位 UUID，实际 %q", d.RequestKey)
	}
	if !d.Channel.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "投递渠道非法：%q", d.Channel)
	}
	if utf8.RuneCountInString(d.ChannelName) > maxChannelNameLen {
		return errs.Newf(errs.CodePLTValidationFailed, "通道名称不超过 %d 字", maxChannelNameLen)
	}
	if d.PayloadEncrypted == "" {
		return errs.New(errs.CodePLTValidationFailed, "投递归载荷密文不能为空")
	}
	if !d.Status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "投递状态非法：%q", d.Status)
	}
	if d.NextAttemptAt.IsZero() || d.QueueAfter.IsZero() {
		return errs.New(errs.CodePLTValidationFailed, "next_attempt_at / queue_after 不能为零值")
	}
	if d.ErrorCode != "" && !validSafeCode(d.ErrorCode) {
		return errs.Newf(errs.CodePLTValidationFailed, "错误编码 %q 非法", d.ErrorCode)
	}
	// 租约自洽：processing ⇔ 持有租约。
	if d.Status == DeliveryProcessing {
		if err := validateLeaseKey(d.LeaseKey); err != nil {
			return err
		}
		if d.LeaseUntil == nil {
			return errs.New(errs.CodePLTValidationFailed, "processing 投递必须有租约截止时间")
		}
	} else if d.LeaseKey != "" || d.LeaseUntil != nil {
		return errs.Newf(errs.CodePLTValidationFailed,
			"状态 %q 的投递不应持有租约（lease_key=%q）", d.Status, d.LeaseKey)
	}
	if d.Status.Terminal() && d.Attempts == 0 {
		return errs.Newf(errs.CodePLTValidationFailed, "终态 %q 的投递必须至少尝试过一次", d.Status)
	}
	if d.Status.Success() && d.ErrorCode != "" {
		return errs.Newf(errs.CodePLTValidationFailed, "成功状态 %q 不应带错误编码", d.Status)
	}
	if (d.Status == DeliveryFailed || d.Status == DeliveryUnknown) && d.ErrorCode == "" {
		return errs.Newf(errs.CodePLTValidationFailed, "状态 %q 必须带错误编码", d.Status)
	}
	return nil
}

// CanClaim 报告该投递在 now 时刻是否可被领取。
func (d *Delivery) CanClaim(now time.Time) bool {
	if d == nil || d.Status != DeliveryPending {
		return false
	}
	return !now.Before(d.NextAttemptAt) && !now.Before(d.QueueAfter)
}

// Claim 领取投递：pending → processing，attempts++，并写入租约。
//
// 这是状态机唯一的入口。只允许 pending 进入 processing——否则一个迟到的
// 调度器可以把已经 delivered 的任务拉回 processing 再发一次。
func (d *Delivery) Claim(leaseKey string, now time.Time, ttl time.Duration) error {
	if d == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 投递任务不能为 nil")
	}
	if err := validateLeaseKey(leaseKey); err != nil {
		return err
	}
	if ttl <= 0 {
		return errs.New(errs.CodePLTValidationFailed, "租约时长必须为正")
	}
	if d.Status != DeliveryPending {
		return errs.Newf(errs.CodePLTValidationFailed,
			"只有 pending 投递可被领取，当前状态 %q", d.Status)
	}
	if !d.CanClaim(now) {
		return errs.Newf(errs.CodePLTValidationFailed,
			"投递 %d 尚未到可投递时间（next_attempt_at=%s，queue_after=%s）",
			d.ID, d.NextAttemptAt.Format(time.RFC3339), d.QueueAfter.Format(time.RFC3339))
	}
	if d.Attempts == ^uint32(0) {
		// 理论不可达（有重试上限），但溢出回绕会让 attempts 归零从而绕过上限。
		return errs.Newf(errs.CodePLTValidationFailed, "投递 %d 的尝试次数已溢出", d.ID)
	}
	until := now.Add(ttl)
	d.Status = DeliveryProcessing
	d.Attempts++
	d.LeaseKey = leaseKey
	d.LeaseUntil = &until
	d.UpdatedAt = now
	return nil
}

// releaseLease 清除租约字段（状态迁移到非 processing 时调用）。
func (d *Delivery) releaseLease() {
	d.LeaseKey = ""
	d.LeaseUntil = nil
}

// FinishSuccess 把 processing 投递落为成功终态。
//
// 只接受 accepted / delivered：把 failed 当「成功」传给本方法会清空错误码，
// 让一次真实失败从审计里消失。
func (d *Delivery) FinishSuccess(final DeliveryStatus, now time.Time) error {
	if d == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 投递任务不能为 nil")
	}
	if d.Status != DeliveryProcessing {
		return errs.Newf(errs.CodePLTValidationFailed,
			"只有 processing 投递可完成，当前状态 %q", d.Status)
	}
	if !final.Success() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"成功完成只允许 accepted/delivered，实际 %q", final)
	}
	d.Status = final
	d.ErrorCode = ""
	d.releaseLease()
	d.UpdatedAt = now
	return nil
}

// FinishFailure 把 processing 投递落为「失败后重试」或「失败终态」。
//
// 返回值 retry 表示是否退回 pending。失败原因一律记录在 ErrorCode：
// 重试期间保留最后一次失败原因，排障时不必再翻尝试日志。
//
// **重试上限在这里强制**：调用方不能传入"无限次"的重试策略，
// 因为一旦上限失守，一条坏消息会持续产生费用并淹没告警。
func (d *Delivery) FinishFailure(
	errCode string,
	now time.Time,
	maxAttempts uint32,
	retryBase, retryMax time.Duration,
) (retry bool, err error) {
	if d == nil {
		return false, errs.New(errs.CodePLTValidationFailed, "notification: 投递任务不能为 nil")
	}
	if d.Status != DeliveryProcessing {
		return false, errs.Newf(errs.CodePLTValidationFailed,
			"只有 processing 投递可记录失败，当前状态 %q", d.Status)
	}
	if !validSafeCode(errCode) {
		return false, errs.Newf(errs.CodePLTValidationFailed,
			"失败编码 %q 非法：非空、不超过 %d 字节，且只含安全字符", errCode, maxTokenLen)
	}
	if maxAttempts == 0 {
		return false, errs.New(errs.CodePLTValidationFailed, "重试上限必须 ≥ 1")
	}
	if retryBase <= 0 || retryMax < retryBase {
		return false, errs.New(errs.CodePLTValidationFailed,
			"退避参数非法：base 必须为正且 max ≥ base")
	}
	d.ErrorCode = errCode
	d.releaseLease()
	if d.Attempts >= maxAttempts {
		d.Status = DeliveryFailed
		d.UpdatedAt = now
		return false, nil
	}
	d.Status = DeliveryPending
	d.NextAttemptAt = now.Add(RetryBackoff(d.Attempts, retryBase, retryMax))
	// 队列补投租约立即到期：下一轮调度可以按 next_attempt_at 重新领取。
	d.QueueAfter = now
	d.UpdatedAt = now
	return true, nil
}

// FailPermanently 把 processing 投递落为失败终态（不可重试）。
func (d *Delivery) FailPermanently(errCode string, now time.Time) error {
	if d == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 投递任务不能为 nil")
	}
	if d.Status != DeliveryProcessing {
		return errs.Newf(errs.CodePLTValidationFailed,
			"只有 processing 投递可标记失败，当前状态 %q", d.Status)
	}
	if !validSafeCode(errCode) {
		return errs.Newf(errs.CodePLTValidationFailed, "失败编码 %q 非法", errCode)
	}
	d.Status = DeliveryFailed
	d.ErrorCode = errCode
	d.releaseLease()
	d.UpdatedAt = now
	return nil
}

// MarkUnknown 把 processing 投递落为不可判定终态。
//
// unknown **不自动重发**：超时类错误无法证明消息没发出去，
// 重发可能让用户收到两条验证码、或让下游重复计费。
func (d *Delivery) MarkUnknown(errCode string, now time.Time) error {
	if d == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 投递任务不能为 nil")
	}
	if d.Status != DeliveryProcessing {
		return errs.Newf(errs.CodePLTValidationFailed,
			"只有 processing 投递可标记 unknown，当前状态 %q", d.Status)
	}
	if !validSafeCode(errCode) {
		return errs.Newf(errs.CodePLTValidationFailed, "错误编码 %q 非法", errCode)
	}
	d.Status = DeliveryUnknown
	d.ErrorCode = errCode
	d.releaseLease()
	d.UpdatedAt = now
	return nil
}

// RecoverExpiredLease 回收过期租约。
//
// 与 MarkUnknown 的区别：租约过期是**本进程死亡**（worker 崩了/被 kill），
// 不是「上游结果不可判定」。消息大概率没发出，因此允许在重试预算内重投；
// 预算耗尽则 failed 终态。代价是极端情况下可能重复发送一次，
// 由请求级幂等键 request_key 在渠道侧兜底（at-least-once 语义）。
func (d *Delivery) RecoverExpiredLease(
	now time.Time,
	maxAttempts uint32,
	retryBase, retryMax time.Duration,
) (retry bool, err error) {
	if d == nil {
		return false, errs.New(errs.CodePLTValidationFailed, "notification: 投递任务不能为 nil")
	}
	if d.Status != DeliveryProcessing {
		return false, errs.Newf(errs.CodePLTValidationFailed,
			"只有 processing 投递可回收租约，当前状态 %q", d.Status)
	}
	if d.LeaseUntil == nil {
		return false, errs.New(errs.CodePLTValidationFailed, "processing 投递缺少租约截止时间")
	}
	if now.Before(*d.LeaseUntil) {
		return false, errs.Newf(errs.CodePLTValidationFailed,
			"投递 %d 的租约尚未到期（until=%s）", d.ID, d.LeaseUntil.Format(time.RFC3339))
	}
	if d.Attempts == 0 {
		return false, errs.Newf(errs.CodePLTValidationFailed,
			"投递 %d 处于 processing 但 attempts=0（数据异常，需人工核查）", d.ID)
	}
	if maxAttempts == 0 {
		return false, errs.New(errs.CodePLTValidationFailed, "重试上限必须 ≥ 1")
	}
	if retryBase <= 0 || retryMax < retryBase {
		return false, errs.New(errs.CodePLTValidationFailed,
			"退避参数非法：base 必须为正且 max ≥ base")
	}
	d.ErrorCode = LeaseExpiredCode
	d.releaseLease()
	if d.Attempts >= maxAttempts {
		d.Status = DeliveryFailed
		d.UpdatedAt = now
		return false, nil
	}
	d.Status = DeliveryPending
	d.NextAttemptAt = now.Add(RetryBackoff(d.Attempts, retryBase, retryMax))
	d.QueueAfter = now
	d.UpdatedAt = now
	return true, nil
}

// RetryBackoff 计算第 attempt 次尝试失败后的退避时长。
//
// 指数退避：base、2×base、4×base……并以 ceiling 封顶。attempt 指**已发生的尝试次数**
// （从 1 开始），因此 attempt=1 时就是 base。纯整数运算、无抖动：
// 抖动由调度层按批加入，保持本函数可被单测精确断言。
func RetryBackoff(attempt uint32, base, ceiling time.Duration) time.Duration {
	if attempt == 0 || base <= 0 || ceiling <= 0 {
		return 0
	}
	d := base
	// 循环同时受 attempt 与 ceiling 限制：d 达到上限后立刻退出，
	// 因此调用方传入超大 attempt 也不会长时间自旋。
	for i := uint32(1); i < attempt && d < ceiling; i++ {
		if d > ceiling/2 {
			return ceiling
		}
		d *= 2
	}
	if d > ceiling {
		return ceiling
	}
	return d
}

// AttemptLog 是逐次尝试日志（`notification_message_delivery_attempt_logs`）。
//
// 一次投递的每次领取写一行；`processing` 期间 FinishedAt 为 nil，
// 关闭后必须是 success / failed / unknown。
type AttemptLog struct {
	DeliveryID uint64
	// AttemptNo 与 deliveries.attempts 对应（同一投递内唯一）。
	AttemptNo  uint32
	Status     AttemptStatus
	ErrorCode  string
	DurationMS uint32
	CreatedAt  time.Time
	FinishedAt *time.Time
}

// Validate 校验尝试日志的持久化形状。
func (l *AttemptLog) Validate() error {
	if l == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 尝试日志不能为 nil")
	}
	if l.DeliveryID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "尝试日志的投递 ID 不能为 0")
	}
	if l.AttemptNo == 0 {
		return errs.New(errs.CodePLTValidationFailed, "尝试序号从 1 开始")
	}
	if !l.Status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "尝试状态非法：%q", l.Status)
	}
	if l.ErrorCode != "" && !validSafeCode(l.ErrorCode) {
		return errs.Newf(errs.CodePLTValidationFailed, "尝试错误编码 %q 非法", l.ErrorCode)
	}
	if l.CreatedAt.IsZero() {
		return errs.New(errs.CodePLTValidationFailed, "尝试开始时间不能为零值")
	}
	if l.Status == AttemptProcessing {
		if l.FinishedAt != nil {
			return errs.New(errs.CodePLTValidationFailed, "processing 尝试不应有结束时间")
		}
		return nil
	}
	if l.FinishedAt == nil {
		return errs.Newf(errs.CodePLTValidationFailed, "已结束的尝试状态 %q 必须有结束时间", l.Status)
	}
	if l.FinishedAt.Before(l.CreatedAt) {
		return errs.New(errs.CodePLTValidationFailed, "尝试结束时间早于开始时间")
	}
	switch l.Status {
	case AttemptSuccess:
		if l.ErrorCode != "" {
			return errs.New(errs.CodePLTValidationFailed, "成功的尝试不应带错误编码")
		}
	case AttemptFailed, AttemptUnknown:
		if l.ErrorCode == "" {
			return errs.Newf(errs.CodePLTValidationFailed, "状态 %q 的尝试必须带错误编码", l.Status)
		}
	case AttemptProcessing:
		// 上面已因 processing 分支提前返回，走到这里说明分支顺序被改动了
		// （实现缺陷）。显式列出这个 case 而不是交给 default：
		// 新增状态时 exhaustive 会强制这里也更新。
		return errs.New(errs.CodePLTValidationFailed, "processing 尝试不应到达终态校验分支")
	}
	return nil
}

// Finish 关闭一次进行中的尝试。
//
// 只能从 processing 落到终态：重复关闭会掩盖「worker 重复上报」的 bug，
// 而「把已失败的尝试改成成功」会直接篡改审计事实。
func (l *AttemptLog) Finish(status AttemptStatus, errCode string, durationMS uint32, at time.Time) error {
	if l == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 尝试日志不能为 nil")
	}
	if l.Status != AttemptProcessing {
		return errs.Newf(errs.CodePLTValidationFailed,
			"只有 processing 尝试可关闭，当前状态 %q", l.Status)
	}
	switch status {
	case AttemptSuccess, AttemptFailed, AttemptUnknown:
	case AttemptProcessing:
		return errs.New(errs.CodePLTValidationFailed,
			"不能把尝试关闭为 processing（该状态表示仍在进行中）")
	default:
		return errs.Newf(errs.CodePLTValidationFailed, "非法关闭状态 %q", status)
	}
	if at.Before(l.CreatedAt) {
		return errs.New(errs.CodePLTValidationFailed, "尝试结束时间早于开始时间")
	}
	l.Status = status
	l.ErrorCode = errCode
	l.DurationMS = durationMS
	l.FinishedAt = &at
	return l.Validate()
}

// AttemptRecord 是旧口径尝试记录（`notification_message_delivery_attempts`）。
//
// 该表按 message_log_id 统计（服务于审计导出），不参与新状态机。
type AttemptRecord struct {
	MessageLogID uint64
	AttemptNo    uint32
	Result       AttemptResult
	ErrorCode    string
	ErrorMsg     string
	DurationMS   uint32
	CreatedAt    time.Time
	FinishedAt   time.Time
}

// Validate 校验旧口径尝试记录。
func (r *AttemptRecord) Validate() error {
	if r == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 尝试记录不能为 nil")
	}
	if r.MessageLogID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "尝试记录的消息日志 ID 不能为 0")
	}
	if r.AttemptNo == 0 {
		return errs.New(errs.CodePLTValidationFailed, "尝试序号从 1 开始")
	}
	if !r.Result.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "尝试结果非法：%q", r.Result)
	}
	if r.ErrorCode != "" && !validSafeCode(r.ErrorCode) {
		return errs.Newf(errs.CodePLTValidationFailed, "尝试错误编码 %q 非法", r.ErrorCode)
	}
	if utf8.RuneCountInString(r.ErrorMsg) > maxErrorMsgLen {
		return errs.Newf(errs.CodePLTValidationFailed, "失败摘要不超过 %d 字", maxErrorMsgLen)
	}
	if r.CreatedAt.IsZero() || r.FinishedAt.IsZero() {
		return errs.New(errs.CodePLTValidationFailed, "尝试开始/结束时间不能为零值")
	}
	if r.FinishedAt.Before(r.CreatedAt) {
		return errs.New(errs.CodePLTValidationFailed, "尝试结束时间早于开始时间")
	}
	if r.Result == ResultSuccess && (r.ErrorCode != "" || r.ErrorMsg != "") {
		return errs.New(errs.CodePLTValidationFailed, "成功的尝试不应带错误信息")
	}
	if r.Result == ResultFailed && r.ErrorCode == "" {
		return errs.New(errs.CodePLTValidationFailed, "失败的尝试必须带错误编码")
	}
	return nil
}

// MessageConfiguration 是消息场景配置（`notification_message_configurations`）。
//
// `ConfigurationEncrypted` 是整条配置的密文：本域不解密、不日志、不回显。
// `Revision` 是乐观锁：管理端并发保存同一场景时，后写者必须带**读到的**
// revision，服务端比对后再 +1，避免两个管理员互相覆盖对方刚保存的接收组。
type MessageConfiguration struct {
	Audience               Audience
	MessageType            string
	ConfigurationEncrypted string
	Revision               uint32
}

// Validate 校验场景配置。
func (c *MessageConfiguration) Validate() error {
	if c == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 场景配置不能为 nil")
	}
	if !c.Audience.ValidForScene() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"场景配置受众只能是 customer/admin，实际 %q", c.Audience)
	}
	if !validToken(c.MessageType) {
		return errs.Newf(errs.CodePLTValidationFailed, "消息场景编码非法：%q", c.MessageType)
	}
	if c.ConfigurationEncrypted == "" {
		return errs.New(errs.CodePLTValidationFailed, "场景配置密文不能为空")
	}
	if c.Revision == 0 {
		// 迁移 CHECK (revision >= 1)：0 会让乐观锁退化成「永远匹配不上」。
		return errs.New(errs.CodePLTValidationFailed, "场景配置 revision 必须 ≥ 1")
	}
	return nil
}

// NextRevision 校验乐观锁并返回下一版本号。
//
// expected 是调用方读到的 revision；为 0 说明调用方没有带版本（旧客户端
// 或错误实现），必须拒绝——否则相当于放弃并发保护。
//
// 注：并发冲突理想上应返回 409 专用码，本域暂无
// `NTF_CONFIG_REVISION_CONFLICT`，先用 422 表达并在文案里说明。
func (c *MessageConfiguration) NextRevision(expected uint32) (uint32, error) {
	if err := c.Validate(); err != nil {
		return 0, err
	}
	if expected == 0 {
		return 0, errs.New(errs.CodePLTValidationFailed,
			"保存场景配置必须携带当前 revision（不能为 0）")
	}
	if expected != c.Revision {
		return 0, errs.Newf(errs.CodePLTValidationFailed,
			"场景配置 revision 冲突：当前 %d，提交 %d（可能已被他人修改，请刷新后重试）",
			c.Revision, expected)
	}
	if c.Revision == ^uint32(0) {
		return 0, errs.New(errs.CodePLTValidationFailed, "场景配置 revision 已达上限")
	}
	return c.Revision + 1, nil
}

// SceneTemplate 是场景↔模板关联（`notification_message_scene_templates`）。
//
// 它决定「某受众的某场景在某渠道上有哪些候选模板」，候选顺序即 SortOrder。
type SceneTemplate struct {
	Audience     Audience
	SceneCode    string
	Channel      Channel
	TemplateCode string
	SortOrder    uint32
}

// Validate 校验场景模板关联。
func (s *SceneTemplate) Validate() error {
	if s == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 场景模板关联不能为 nil")
	}
	if !s.Audience.ValidForScene() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"场景模板关联受众只能是 customer/admin，实际 %q", s.Audience)
	}
	if !validToken(s.SceneCode) {
		return errs.Newf(errs.CodePLTValidationFailed, "场景编码非法：%q", s.SceneCode)
	}
	if !s.Channel.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "模板渠道非法：%q", s.Channel)
	}
	if !validToken(s.TemplateCode) {
		return errs.Newf(errs.CodePLTValidationFailed, "模板编码非法：%q", s.TemplateCode)
	}
	return nil
}

// NoticeRead 是公告已读（`notification_notice_reads`）。
//
// `(user_id, article_id)` 唯一，重复标记已读必须幂等（只保留最早一次时间，
// 否则「首次阅读时间」会被反复覆盖，运营统计的打开率失去意义）。
type NoticeRead struct {
	UserID    uint64
	ArticleID uint64
	ReadAt    time.Time
}

// Validate 校验公告已读行。
func (n *NoticeRead) Validate() error {
	if n == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 公告已读不能为 nil")
	}
	if n.UserID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "公告已读的 user_id 不能为 0")
	}
	if n.ArticleID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "公告已读的 article_id 不能为 0")
	}
	if n.ReadAt.IsZero() {
		return errs.New(errs.CodePLTValidationFailed, "公告阅读时间不能为零值")
	}
	return nil
}

// validToken 报告 s 是否为「非空、限长、只含字母数字与 _ . - :」的令牌。
//
// 用于编码类字段（模板 code、场景、业务类型、错误码）。不用正则：
// 这些校验在每次投递的校验路径上都会跑，手写扫描避免正则的分配与回溯。
func validToken(s string) bool {
	if s == "" || len(s) > maxTokenLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '_', c == '.', c == '-', c == ':':
		default:
			return false
		}
	}
	return true
}

// validSafeCode 报告错误编码是否安全（不含厂商正文、不含 PII）。
//
// 迁移注释要求错误码「不含厂商响应正文」。字符集放宽到 `:` 以兼容旧库存的
// 异常类名（如 `App\Exceptions\Xxx` 被归一后的 `App.Exceptions.Xxx`），
// 但拒绝空格、引号、换行等可能把响应正文带进审计的字符。
func validSafeCode(s string) bool {
	if s == "" || len(s) > maxTokenLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '_', c == '.', c == '-', c == ':':
		default:
			return false
		}
	}
	return true
}

// validVarName 报告模板变量名是否合法：字母或下划线开头，随后字母数字下划线。
//
// 变量名会被拼进 `{{name}}`，若允许空格/花括号，渲染器无法区分占位符边界。
func validVarName(s string) bool {
	if s == "" || len(s) > maxVarNameLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_':
		case i > 0 && c >= '0' && c <= '9':
		default:
			return false
		}
	}
	return true
}

// validEventKey 报告 event_key 是否为 64 位十六进制（大小写均可）。
func validEventKey(s string) bool {
	if len(s) != maxEventKeyLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}

// validUUID36 报告 s 是否符合 8-4-4-4-12 的 UUID 文本格式。
//
// 只校验形状不校验版本位：旧库的 request_key 来自 PHP `Str::uuid()`，
// 但历史数据里也可能有手工写入的 UUID；过度校验会让重试路径莫名失败。
func validUUID36(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch i {
		case 8, 13, 18, 23:
			if s[i] != '-' {
				return false
			}
		default:
			c := s[i]
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				return false
			}
		}
	}
	return true
}

// validateLeaseKey 校验租约令牌。
func validateLeaseKey(key string) error {
	if !validToken(key) {
		return errs.Newf(errs.CodePLTValidationFailed,
			"租约令牌 %q 非法：非空、不超过 %d 字节，只含安全字符", key, maxTokenLen)
	}
	return nil
}

// ParseTemplateVariables 把 `variables_json` 解成变量名数组。
//
// 供仓储适配器在读取模板时使用；放在本域而不是适配器里，是因为
// 「变量名合法性」属于模板的领域规则，适配器各自实现会分叉。
//
// 只接受字符串数组：旧库的列是 JSON，但类型没有被 CHECK 约束，
// 手工改成对象/数字时若静默忽略，模板会渲染出字面量 `{{name}}`。
func ParseTemplateVariables(raw []byte) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"variables_json 必须是字符串数组：%v", err)
	}
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if !validVarName(name) {
			return nil, errs.Newf(errs.CodePLTValidationFailed,
				"模板变量名 %q 非法：只允许字母数字下划线，且不以数字开头", name)
		}
		if _, dup := seen[name]; dup {
			return nil, errs.Newf(errs.CodePLTValidationFailed, "模板变量 %q 重复声明", name)
		}
		seen[name] = struct{}{}
	}
	return names, nil
}
