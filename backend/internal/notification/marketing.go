package notification

// 本文件是 notification 域内的「营销与场景配置」子域（并行批次，见 BATCH-PLAN.md 第四批）。
//
// # 覆盖端点（api/openapi.yaml 里 x-implemented: false 且归属本批）
//
//	GET  /api/v1/admin/message_scenes              adminListMessageScenes
//	POST /api/v1/admin/message_scenes              adminCreateMessageScene
//	GET  /api/v1/admin/coupon_campaigns            adminListCouponCampaigns
//	POST /api/v1/admin/coupon_campaigns            adminCreateCouponCampaign
//	GET  /api/v1/admin/promotion_ambassadors       adminListPromotionAmbassadors
//	POST /api/v1/admin/promotion_ambassadors       adminCreatePromotionAmbassador
//
// # 为什么这些端点落在 notification 域
//
// 本批任务把它们划给 notification/marketing：消息场景本就是本域的配置表
// （`notification_message_configurations` / `notification_message_scene_templates`），
// 发券活动与推广大使是营销配置、与通知的「触达人群」共用同一批受众口径。
//
// # 域边界（不 import 其它业务域）
//
// 三张表分属不同迁移文件（000015 通知、000010 计费、000020 营销），但**表只是
// 存储**：本文件只定义模型与校验，SQL 全部在 `cmd/adapter/`（手写参数化语句，
// 与 `db/queries/notification/marketing.sql` 逐字等价）。跨域读取
// （`billing_coupons` / `identity_users`）在适配器里完成，域层不感知——
// 与 `billing_admin_extra` 读 `identity_users`、`ServiceConsoleRepo` 读
// `catalog_services` 同一口径：只做形状转换，不做业务裁决。
//
// # 三条契约与 schema 的错配（必须显式记录，不静默编造）
//
//  1. **场景没有本体表**。`notification_message_configurations` 按
//     `(audience, message_type)` 存整条配置，`notification_message_scene_templates`
//     存场景↔模板关联；**没有一张「场景」表**。契约 `MessageScene.id` 与 `key`
//     因此无法都取自库：本实现令 `id = <audience>:<key>`（受众前缀避免
//     customer/admin 两侧同名场景在响应里撞车、变成两行同 id），`key` 是场景编码。
//  2. **场景的 name / recipient_group / variables 都在密文里**。旧系统整条配置
//     加密存放（`MessageConfigurationRepository::save` 用 `Crypt::encryptString`），
//     本域红线是「密文只透传、不解密」。因此：
//     - `name` 回落为场景编码（没有可读来源，编造名称比显示编码更糟）；
//     - `recipient_group` / `variables` 省略（omitempty）；
//     - `secrets_configured` 表示「配置行存在且密文非空」，不代表具体渠道。
//     需要真实名称与接收组时，应在场景表里加可读列（见 coordinatorTodo）。
//  3. **发券活动没有指向券模板的列**。`billing_coupon_campaigns` 只有
//     `last_coupon_id`（最近一次发放的结果），没有 `coupon_id`（要发哪一种券）。
//     本实现从「该活动已生成的券」反推 `coupon_id`（最近一张券的模板 ID）；
//     活动尚未发放过券时该字段为空串——创建后立即列表会看到空串，这是
//     schema 缺口，不是读取 bug（见 coordinatorTodo）。
//
// 另一处已知错配（涉及 identity 写权，本批不落）：
// `marketing_promotion_ambassadors` 是**档位**表（name + 新购/续费两个比率），
// 没有 `user_id` 列；契约的 `PromotionAmbassador.user` / `user_id` 需要
// 「用户 → 档位」的指派关系，而指派列在 identity 域（`identity_users.promotion_ambassador_id`）。
// 本批按只读投影反查该列（不写 identity 表），创建时用 `user_id` 做存在性校验
// 并把用户账号快照写进 `name`；未指派用户的档位在响应里 `user` 为零值
// （`{"id":"","account":""}`），表示「尚无用户被指派到此档位」。

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// 本子域的校验上限。取值来源逐条注明，不设「看起来差不多」的魔法数字。
const (
	// maxSceneNameLen 与契约 `MessageSceneInput.name.maxLength: 64` 一致。
	maxSceneNameLen = 64
	// maxSceneGroupLen 与契约 `MessageSceneInput.recipient_group.maxLength: 64` 一致。
	maxSceneGroupLen = 64
	// maxSceneVariables 是单个场景允许登记的变量数上限。
	//
	// 契约没写上限；取 64 是为了挡住「把整段模板正文当变量名列表上传」——
	// 变量名会在渲染期逐个查表，几千个变量等于一次可控的 CPU 放大。
	maxSceneVariables = 64
	// maxCampaignNameLen 与契约 `CouponCampaignInput.name.maxLength: 64` 一致
	// （库列是 VARCHAR(120)，按契约收紧）。
	maxCampaignNameLen = 64
	// maxAmbassadorNameLen 与列宽 `marketing_promotion_ambassadors.name VARCHAR(50)` 一致。
	maxAmbassadorNameLen = 50
	// maxRebateBp 是返利基点上限（10000 bp = 100%），与迁移的
	// `ck_ambassador_reward_rate CHECK (reward_rate_bp <= 10000)` 一致。
	maxRebateBp = 10000
	// maxReceiptReasonLen 与契约 `clientMessageReceipt` 的 `reason.maxLength: 255` 一致。
	maxReceiptReasonLen = 255
)

// ── 错误哨兵 ────────────────────────────────────────────────────────────

// 本子域的哨兵由 handler 映射成 problem+json；适配器负责把数据库语义
// （1062、0 行、sql.ErrNoRows）翻译成它们。
//
// 全部用 422 而不是新增错误码：`internal/platform/errs` 不在本批允许修改的
// 文件内，营销域专用码（`MKT_*`）尚未登记。状态码足够区分时，复用
// `PLT_VALIDATION_FAILED` / `IDN_CONFLICT` 并在 detail 里说明原因；
// 需要专用码是 coordinatorTodo 的一条。
var (
	// ErrSceneExists 表示同一受众下场景编码已存在（唯一键 uk_audience_type）。
	ErrSceneExists = errs.New(errs.CodeIDNConflict, "该受众下场景编码已存在")
	// ErrCouponTemplateNotFound 表示创建活动时引用的券模板不存在或已软删。
	ErrCouponTemplateNotFound = errs.New(errs.CodePLTValidationFailed,
		"coupon_id 指向的券模板不存在或已删除")
	// ErrAmbassadorUserNotFound 表示创建大使时引用的会员不存在或已软删。
	ErrAmbassadorUserNotFound = errs.New(errs.CodePLTValidationFailed,
		"user_id 指向的会员不存在或已删除")
	// ErrAmbassadorNameExists 表示档位名称重复。
	//
	// 库里**没有**名称唯一键（旧系统靠应用层判重），这里照旧在应用层判重：
	// 名称是运营识别档位的唯一手段，允许重名会让「给谁改比例」变成猜谜。
	ErrAmbassadorNameExists = errs.New(errs.CodeIDNConflict, "大使档位名称已存在")
)

// ── 场景渠道（契约口径）────────────────────────────────────────────────

// SceneChannel 是契约里场景的渠道枚举（`MessageSceneInput.channels`）。
//
// 与库列 `notification_message_scene_templates.channel` 的取值**不同名**：
// 契约对外用 `inapp`，库内用 `message`。两套词表的映射集中在
// `sceneChannelOf` / `channelOfScene` 两个函数里——散落在各处的
// `if ch == "inapp"` 会在下一次加渠道时漏改一处，表现为「配置成功但永远不发」。
type SceneChannel string

const (
	// SceneChannelInApp 站内信（库列值 message）。
	SceneChannelInApp SceneChannel = "inapp"
	// SceneChannelEmail 邮件。
	SceneChannelEmail SceneChannel = "email"
	// SceneChannelSMS 短信。
	SceneChannelSMS SceneChannel = "sms"
)

// Valid 报告契约渠道是否合法。
func (c SceneChannel) Valid() bool {
	switch c {
	case SceneChannelInApp, SceneChannelEmail, SceneChannelSMS:
		return true
	default:
		return false
	}
}

// sceneChannelOf 把库渠道映射为契约渠道。
//
// 未知库值返回 false：宁可让调用方按「数据异常」处理，也不要回落到某个
// 默认渠道——把 sms 静默显示成 inapp 会让运营以为短信已配置。
func sceneChannelOf(ch Channel) (SceneChannel, bool) {
	switch ch {
	case ChannelMessage:
		return SceneChannelInApp, true
	case ChannelEmail:
		return SceneChannelEmail, true
	case ChannelSMS:
		return SceneChannelSMS, true
	default:
		return "", false
	}
}

// channelOfScene 把契约渠道映射为库渠道。
func channelOfScene(sc SceneChannel) (Channel, bool) {
	switch sc {
	case SceneChannelInApp:
		return ChannelMessage, true
	case SceneChannelEmail:
		return ChannelEmail, true
	case SceneChannelSMS:
		return ChannelSMS, true
	default:
		return "", false
	}
}

// SceneChannelOf 把库渠道映射为契约渠道（导出给适配器复用）。
//
// 导出而非让适配器复制词表：两处各写一份会在加渠道时漏改，
// 表现为「某个渠道的模板配好了但场景列表里永远看不到」。
func SceneChannelOf(ch Channel) (SceneChannel, bool) { return sceneChannelOf(ch) }

// MarshalWeekdaysJSON 把星期集合序列化成库列 `weekdays` 的 JSON 字面量。
//
// 输出形态固定为 `[1,3,5]`（升序去重由调用方先经 NormalizeWeekdays 保证）：
// 同一配置两次写入的字面量一致，审计才能按字面比对。
func MarshalWeekdaysJSON(weekdays []uint8) (string, error) {
	if len(weekdays) == 0 {
		return "", errs.New(errs.CodePLTValidationFailed, "weekdays 不能为空")
	}
	values := make([]int, 0, len(weekdays))
	for _, d := range weekdays {
		if d > 6 {
			return "", errs.Newf(errs.CodePLTValidationFailed, "星期取值必须在 0..6，实际 %d", d)
		}
		values = append(values, int(d))
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return "", errs.New(errs.CodePLTInternal, "weekdays 序列化失败").WithCause(err)
	}
	return string(raw), nil
}

// ── 消息场景 ────────────────────────────────────────────────────────────

// MessageScene 是一条消息场景的对外视图（契约 `MessageScene`）。
//
// ID 是 `<audience>:<key>`：库里没有场景本体表（见文件头错配 1），
// 而同一场景编码在 customer 与 admin 两侧各自独立配置。只回 key 会让
// 前端两行同 id、勾选后不知道改的是哪一侧。
type MessageScene struct {
	// Audience 是配置所属受众（customer / admin）。
	Audience Audience
	// Key 是场景编码（库 `message_type` / `scene_code`）。
	Key string
	// Name 是展示名称。无从库内读取（密文），回落为 Key。
	Name string
	// Channels 是该场景已挂模板的渠道集合（升序、去重）。
	Channels []SceneChannel
	// RecipientGroup / Variables 只在本批创建的进程内视图里填充；
	// 从库里读回时为 nil（密文内，不解密）。
	RecipientGroup *string
	Variables      []string
	// SecretsConfigured 表示「配置行存在且密文非空」。
	SecretsConfigured bool
	// UpdatedAt 是配置行（无配置时取模板行）的最后更新时间。
	UpdatedAt time.Time
}

// ID 返回对外 ID（`<audience>:<key>`）。
func (s *MessageScene) ID() string {
	if s == nil {
		return ""
	}
	return string(s.Audience) + ":" + s.Key
}

// Validate 校验场景视图（主要防适配器填出半条脏数据）。
func (s *MessageScene) Validate() error {
	if s == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 消息场景不能为 nil")
	}
	if !s.Audience.ValidForScene() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"消息场景受众只能是 customer/admin，实际 %q", s.Audience)
	}
	if !validToken(s.Key) {
		return errs.Newf(errs.CodePLTValidationFailed, "场景编码非法：%q", s.Key)
	}
	return nil
}

// MessageSceneCreate 是创建场景配置的域输入。
//
// `ConfigurationEncrypted` 由 HTTP 层用注入的加密器产出：本域**不解密**
// 也不生成密钥，只搬运密文（与 `Delivery.PayloadEncrypted` 同一红线）。
type MessageSceneCreate struct {
	Audience Audience
	Key      string
	Name     string
	// Channels 是**库口径**渠道（message/email/sms）。
	Channels               []Channel
	RecipientGroup         *string
	Variables              []string
	ConfigurationEncrypted string
}

// Validate 校验创建入参的**可校验字段**（不含密文）。
//
// `ConfigurationEncrypted` **刻意不在这里校验**：它由用例层在加密之后填入，
// 而本方法在加密之前就会被调用一次。把密文校验塞进这里会让
// 「HTTP → 服务」的合法请求在加密前就 422（实测过：detail 是「密文不能为空」）。
// 密文的存在性由 `ValidateSealed` 在加密后单独检查。
func (c *MessageSceneCreate) Validate() error {
	if c == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 场景创建入参不能为 nil")
	}
	if !c.Audience.ValidForScene() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"场景受众只能是 customer/admin，实际 %q", c.Audience)
	}
	if !validToken(c.Key) {
		return errs.Newf(errs.CodePLTValidationFailed,
			"场景编码 %q 非法：非空、不超过 %d 字节，只含字母数字与 _ . - :", c.Key, maxTokenLen)
	}
	if strings.TrimSpace(c.Name) == "" || utf8.RuneCountInString(c.Name) > maxSceneNameLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"场景名称非法：非空且不超过 %d 字", maxSceneNameLen)
	}
	if len(c.Channels) == 0 {
		return errs.New(errs.CodePLTValidationFailed, "场景至少需要一个渠道")
	}
	seen := make(map[Channel]struct{}, len(c.Channels))
	for _, ch := range c.Channels {
		if !ch.Valid() {
			return errs.Newf(errs.CodePLTValidationFailed, "场景渠道非法：%q", ch)
		}
		if _, dup := seen[ch]; dup {
			return errs.Newf(errs.CodePLTValidationFailed, "场景渠道 %q 重复声明", ch)
		}
		seen[ch] = struct{}{}
	}
	if c.RecipientGroup != nil {
		group := strings.TrimSpace(*c.RecipientGroup)
		if group != "" && !validToken(group) {
			return errs.Newf(errs.CodePLTValidationFailed,
				"接收组 %q 非法：不超过 %d 字节，只含字母数字与 _ . - :", group, maxSceneGroupLen)
		}
	}
	if len(c.Variables) > maxSceneVariables {
		return errs.Newf(errs.CodePLTValidationFailed,
			"场景变量最多 %d 个（当前 %d）", maxSceneVariables, len(c.Variables))
	}
	vars := make(map[string]struct{}, len(c.Variables))
	for _, name := range c.Variables {
		if !validVarName(name) {
			return errs.Newf(errs.CodePLTValidationFailed,
				"场景变量名 %q 非法：只允许字母数字下划线，且不以数字开头", name)
		}
		if _, dup := vars[name]; dup {
			return errs.Newf(errs.CodePLTValidationFailed, "场景变量 %q 重复声明", name)
		}
		vars[name] = struct{}{}
	}
	return nil
}

// ValidateSealed 校验密文已就位（由用例层在加密后调用）。
//
// 与 Validate 分成两步而不是合成一次：加密前的入参**本来就没有密文**，
// 把它们塞进同一个方法只有在「调用方自己加密」的旧设计下才成立，
// 而本域的设计是「加密只在用例层发生」（域不持密钥）。
func (c *MessageSceneCreate) ValidateSealed() error {
	if c == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 场景创建入参不能为 nil")
	}
	if strings.TrimSpace(c.ConfigurationEncrypted) == "" {
		return errs.New(errs.CodePLTValidationFailed, "场景配置密文不能为空")
	}
	return nil
}

// SceneConfigurationPayload 是**加密前**的场景配置载荷。
//
// 字段命名与库口径一致（channel 用 message 而不是 inapp），因为解密方是
// 未来的投递链路与旧系统的兼容读取，它们都按库口径认值。
type SceneConfigurationPayload struct {
	Channels       []string `json:"channels"`
	RecipientGroup *string  `json:"recipient_group,omitempty"`
	Variables      []string `json:"variables,omitempty"`
}

// MarshalSceneConfiguration 把创建入参序列化成待加密的明文 JSON。
//
// 放在域层而不是 handler：明文结构属于本域的数据契约，散在 HTTP 层会
// 让「将来加字段时忘了同步加密侧」变成静默的数据丢失。
func MarshalSceneConfiguration(c *MessageSceneCreate) ([]byte, error) {
	if c == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "notification: 场景创建入参不能为 nil")
	}
	channels := make([]string, 0, len(c.Channels))
	for _, ch := range c.Channels {
		channels = append(channels, string(ch))
	}
	payload := SceneConfigurationPayload{
		Channels:       channels,
		RecipientGroup: c.RecipientGroup,
		Variables:      c.Variables,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, errs.New(errs.CodePLTInternal, "场景配置序列化失败").WithCause(err)
	}
	return raw, nil
}

// SceneQuery 是场景列表的查询条件。
//
// Audience 为 nil 表示不过滤（两侧都列）。
type SceneQuery struct {
	Audience *Audience
	Limit    int
	Offset   int
}

// ── 发券活动 ────────────────────────────────────────────────────────────

// CouponCampaign 是发券活动的对外视图（契约 `CouponCampaign`）。
type CouponCampaign struct {
	ID uint64
	// Name 是活动名称（库 VARCHAR(120)，接口按契约限 64 字）。
	Name string
	// CouponID 是活动要发放的券模板 ID。
	//
	// 库里没有这一列（见文件头错配 3）：适配器从该活动已生成的券反推。
	// 活动尚未发放过券时为 0（对外渲染为空串）。
	CouponID uint64
	// Weekdays 是生效星期（0=周日…6=周六，升序去重）。
	Weekdays []uint8
	// TriggerTime 统一为 `HH:mm`（库列 VARCHAR(8) 允许 `HH:MM:SS`）。
	TriggerTime string
	// Audience 恒为 `all`：库表没有人群定向列，创建时非 all 会被 422 拒绝。
	Audience string
	// Enabled 对应库 `status`（1=启用 0=禁用）。
	Enabled bool
	// DispatchedTotal 是该活动已生成券的张数（相关子查询 COUNT）。
	DispatchedTotal int64
	// LastDispatchedAt 为 nil 表示从未发放。
	LastDispatchedAt *time.Time
	CreatedAt        time.Time
}

// Validate 校验活动视图。
func (c *CouponCampaign) Validate() error {
	if c == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 发券活动不能为 nil")
	}
	if strings.TrimSpace(c.Name) == "" || utf8.RuneCountInString(c.Name) > maxCampaignNameLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"活动名称非法：非空且不超过 %d 字", maxCampaignNameLen)
	}
	if len(c.Weekdays) == 0 {
		return errs.New(errs.CodePLTValidationFailed, "活动至少需要一个生效星期")
	}
	for _, d := range c.Weekdays {
		if d > 6 {
			return errs.Newf(errs.CodePLTValidationFailed, "星期取值必须在 0..6，实际 %d", d)
		}
	}
	if !validTriggerTime(c.TriggerTime) {
		return errs.Newf(errs.CodePLTValidationFailed, "触发时刻 %q 非法（必须是 HH:mm）", c.TriggerTime)
	}
	return nil
}

// CouponCampaignCreate 是创建活动的域输入。
type CouponCampaignCreate struct {
	Name        string
	CouponID    uint64
	Weekdays    []uint8
	TriggerTime string
	Enabled     bool
}

// Validate 校验创建入参。
func (c *CouponCampaignCreate) Validate() error {
	if c == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 活动创建入参不能为 nil")
	}
	if strings.TrimSpace(c.Name) == "" || utf8.RuneCountInString(c.Name) > maxCampaignNameLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"活动名称非法：非空且不超过 %d 字", maxCampaignNameLen)
	}
	if c.CouponID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "coupon_id 必须为正整数")
	}
	if len(c.Weekdays) == 0 {
		return errs.New(errs.CodePLTValidationFailed, "活动至少需要一个生效星期")
	}
	for _, d := range c.Weekdays {
		if d > 6 {
			return errs.Newf(errs.CodePLTValidationFailed, "星期取值必须在 0..6，实际 %d", d)
		}
	}
	if !validTriggerTime(c.TriggerTime) {
		return errs.Newf(errs.CodePLTValidationFailed, "触发时刻 %q 非法（必须是 HH:mm）", c.TriggerTime)
	}
	return nil
}

// CouponCampaignQuery 是活动列表的查询条件。
type CouponCampaignQuery struct {
	Limit  int
	Offset int
}

// validTriggerTime 校验 `HH:mm`（契约 pattern `^[0-2][0-9]:[0-5][0-9]$` 的收紧版：
// 小时按 00..23 判定，否则 29:59 这类「形态合法但调度会抛异常」的值会进库）。
func validTriggerTime(s string) bool {
	if len(s) != 5 || s[2] != ':' {
		return false
	}
	if s[0] < '0' || s[0] > '2' || s[1] < '0' || s[1] > '9' {
		return false
	}
	if s[3] < '0' || s[3] > '5' || s[4] < '0' || s[4] > '9' {
		return false
	}
	hour := int(s[0]-'0')*10 + int(s[1]-'0')
	return hour <= 23
}

// NormalizeTriggerTime 把 `HH:mm` / `HH:mm:ss` 统一成 `HH:mm`。
//
// 旧前端提交 `HH:mm:ss`，新契约声明 `HH:mm`：两者都接受（服务端宽容），
// 但**输出统一为 HH:mm**，否则同一字段在列表里出现两种形态。
func NormalizeTriggerTime(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	switch len(s) {
	case 5:
		if !validTriggerTime(s) {
			return "", false
		}
		return s, true
	case 8:
		if s[5] != ':' {
			return "", false
		}
		hhmm := s[:5]
		if !validTriggerTime(hhmm) {
			return "", false
		}
		if s[6] < '0' || s[6] > '5' || s[7] < '0' || s[7] > '9' {
			return "", false
		}
		return hhmm, true
	default:
		return "", false
	}
}

// NormalizeWeekdays 把契约的 `[]int` 收敛为升序去重的 `[]uint8`。
//
// 排序不是美化：库列是 JSON，`[5,1,3]` 与 `[1,3,5]` 是不同字面量，
// 不归一的话「同一天配置」在两次保存后变成不同的历史值，审计无法比对。
func NormalizeWeekdays(raw []int) ([]uint8, error) {
	if len(raw) == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "weekdays 至少需要一个取值")
	}
	seen := make([]bool, 7)
	out := make([]uint8, 0, len(raw))
	for _, v := range raw {
		if v < 0 || v > 6 {
			return nil, errs.Newf(errs.CodePLTValidationFailed, "星期取值必须在 0..6，实际 %d", v)
		}
		if seen[v] {
			continue
		}
		seen[v] = true
		//nolint:gosec // G115: 上面已用 v<0 || v>6 把取值夹在 0..6，转换不会截断
		out = append(out, uint8(v))
	}
	// 插入排序：最多 7 个元素，比引入 sort 包的调用开销更直观。
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, nil
}

// ParseWeekdaysJSON 解析库里的 `weekdays` JSON 列。
//
// 接受 `[5,1]` 形态；空/`null` 返回空切片（不是错误：历史行允许 NULL）。
// 越界值一律报错而不是过滤：`[7]` 只可能来自脏数据，静默丢弃会让
// 「配置了周日」与「什么都没配」看起来一样。
func ParseWeekdaysJSON(raw []byte) ([]uint8, error) {
	if len(raw) == 0 {
		return []uint8{}, nil
	}
	var values []int
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "weekdays 必须是整数数组：%v", err)
	}
	if len(values) == 0 {
		return []uint8{}, nil
	}
	return NormalizeWeekdays(values)
}

// ── 推广大使 ────────────────────────────────────────────────────────────

// PromotionAmbassadorUser 是被指派到档位的会员摘要（PII 已脱敏）。
//
// 只取 `phone_masked`，**不取 phone**：列表接口不需要明文手机号，
// 多查一列就多一个泄露面（同 `billing_admin_extra` 的会员摘要口径）。
type PromotionAmbassadorUser struct {
	ID           uint64
	Account      string
	DisplayName  string
	PhoneMasked  string
	CustomerType string
}

// PromotionAmbassador 是推广大使档位的对外视图（契约 `PromotionAmbassador`）。
type PromotionAmbassador struct {
	ID                  uint64
	Name                string
	RewardRateBp        uint32
	RenewalRewardRateBp uint32
	Enabled             bool
	Remark              *string
	// User 是当前被指派到该档位的会员；nil 表示尚无指派。
	//
	// 指派关系存在 identity 域（`identity_users.promotion_ambassador_id`），
	// 本域只读投影，不写（见文件头错配说明）。
	User      *PromotionAmbassadorUser
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Validate 校验大使视图。
func (a *PromotionAmbassador) Validate() error {
	if a == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 推广大使不能为 nil")
	}
	if strings.TrimSpace(a.Name) == "" || utf8.RuneCountInString(a.Name) > maxAmbassadorNameLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"大使名称非法：非空且不超过 %d 字", maxAmbassadorNameLen)
	}
	if a.RewardRateBp > maxRebateBp {
		return errs.Newf(errs.CodePLTValidationFailed, "新购返利比例不能超过 %d 基点", maxRebateBp)
	}
	if a.RenewalRewardRateBp > maxRebateBp {
		return errs.Newf(errs.CodePLTValidationFailed, "续费返利比例不能超过 %d 基点", maxRebateBp)
	}
	return nil
}

// AmbassadorCreate 是创建档位的域输入。
type AmbassadorCreate struct {
	UserID   uint64
	RebateBp uint32
}

// Validate 校验创建入参。
func (a *AmbassadorCreate) Validate() error {
	if a == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 大使创建入参不能为 nil")
	}
	if a.UserID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "user_id 必须为正整数")
	}
	if a.RebateBp > maxRebateBp {
		return errs.Newf(errs.CodePLTValidationFailed, "rebate_bp 不能超过 %d（10000 = 100%%）", maxRebateBp)
	}
	return nil
}

// AmbassadorQuery 是档位列表的查询条件。
type AmbassadorQuery struct {
	Limit  int
	Offset int
}

// AmbassadorNameFromUser 从会员信息派生档位名称。
//
// 表里没有 user_id 列，名称是「这个档位属于谁」的唯一可读线索，因此优先用
// 显示名、回落账号；按列宽截断（多字节安全，按 rune 截）。
// 截断而不是拒绝：账号最长 191 字节，拒绝会让长账号用户完全无法建档位。
func AmbassadorNameFromUser(displayName, account string) string {
	name := strings.TrimSpace(displayName)
	if name == "" {
		name = strings.TrimSpace(account)
	}
	if name == "" {
		return ""
	}
	runes := []rune(name)
	if len(runes) > maxAmbassadorNameLen {
		runes = runes[:maxAmbassadorNameLen]
	}
	return string(runes)
}

// ── 渠道回执 ────────────────────────────────────────────────────────────

// ReceiptStatus 是渠道回执的状态（契约 `clientMessageReceipt` 的 status）。
type ReceiptStatus string

const (
	// ReceiptDelivered 渠道确认送达。
	ReceiptDelivered ReceiptStatus = "delivered"
	// ReceiptFailed 渠道报告失败。
	ReceiptFailed ReceiptStatus = "failed"
)

// Valid 报告回执状态是否合法。
func (s ReceiptStatus) Valid() bool {
	return s == ReceiptDelivered || s == ReceiptFailed
}

// ReceiptOutcome 是回执落库的结果分类。
//
// 契约只声明 204，因此三种结果都返回 204；区分它们是为了：
//   - 单测能断言「重复上报真的没改状态机」而不是只看到 204；
//   - 将来要加审计或指标时不必再改一次签名。
type ReceiptOutcome int

const (
	// ReceiptApplied 状态已迁移（本回执是第一条到达的事实）。
	ReceiptApplied ReceiptOutcome = iota
	// ReceiptDuplicate 任务已处于目标状态（重复上报的幂等命中）。
	ReceiptDuplicate
	// ReceiptIgnored 回执与既有终态冲突，保持原状（不倒退）。
	ReceiptIgnored
)

// String 便于日志与测试失败信息。
func (o ReceiptOutcome) String() string {
	switch o {
	case ReceiptApplied:
		return "applied"
	case ReceiptDuplicate:
		return "duplicate"
	case ReceiptIgnored:
		return "ignored"
	default:
		return "unknown"
	}
}

// ReceiptInput 是回执上报的域输入。
//
// UserID **必须**由 HMAC 鉴权身份得出，适配器不得信任其它来源：
// 任意一把开放 API 密钥都能枚举投递 ID，若不按归属过滤，回执端点会变成
// 「改别人投递状态」的写入口。
type ReceiptInput struct {
	DeliveryID uint64
	UserID     uint64
	Status     ReceiptStatus
	// Reason 是渠道给出的失败原因（自由文本，可为空）。
	//
	// **不落 error_code 列**：那一列的语义是「不含厂商响应正文的安全编码」
	// （见 000015 迁移注释），把自由文本写进去会把凭证/地址带进审计。
	// 本批只做长度校验后丢弃，见 coordinatorTodo（需要独立列或日志表）。
	Reason string
}

// Validate 校验回执入参。
func (r *ReceiptInput) Validate() error {
	if r == nil {
		return errs.New(errs.CodePLTValidationFailed, "notification: 回执入参不能为 nil")
	}
	if r.DeliveryID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "投递任务 ID 必须为正整数")
	}
	if r.UserID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "回执归属用户不能为 0")
	}
	if !r.Status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"回执状态只允许 delivered / failed，实际 %q", r.Status)
	}
	if utf8.RuneCountInString(r.Reason) > maxReceiptReasonLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"回执原因不超过 %d 字", maxReceiptReasonLen)
	}
	return nil
}

// ReceiptFailureCode 是回执失败写入 `error_code` 的固定安全码。
//
// 用固定码而不是渠道原文：列宽 64、语义是「安全编码」，且该列会进
// 管理端排障列表与告警聚合——自由文本会让聚合维度被用户输入污染。
const ReceiptFailureCode = "provider_reported_failure"

// ── 能力接口（由 cmd/adapter 实现并注入）────────────────────────────

// SceneStore 是消息场景的持久化契约。
type SceneStore interface {
	ListScenes(ctx context.Context, q *SceneQuery) ([]MessageScene, int64, error)
	CreateScene(ctx context.Context, in *MessageSceneCreate) (*MessageScene, error)
}

// CouponCampaignStore 是发券活动的持久化契约。
type CouponCampaignStore interface {
	ListCouponCampaigns(ctx context.Context, q *CouponCampaignQuery) ([]CouponCampaign, int64, error)
	CreateCouponCampaign(ctx context.Context, in *CouponCampaignCreate) (*CouponCampaign, error)
}

// AmbassadorStore 是推广大使档位的持久化契约。
type AmbassadorStore interface {
	ListPromotionAmbassadors(ctx context.Context, q *AmbassadorQuery) ([]PromotionAmbassador, int64, error)
	CreatePromotionAmbassador(ctx context.Context, in *AmbassadorCreate) (*PromotionAmbassador, error)
}

// ReceiptStore 是渠道回执的持久化契约。
//
// **契约（必须由实现保证）**：
//  1. 归属校验：投递任务必须属于 UserID（经接收人行 `audience='customer'`），
//     否则返回 `ErrDeliveryNotFound`（对外 404，与「不存在」同形，反枚举）；
//  2. 幂等：同一回执重复上报不得重复迁移状态，也不得报错；
//  3. 不倒退：`failed` 只能从非终态迁入；已 delivered / unknown 的任务收到
//     failed 回执保持原状（`ReceiptIgnored`）。`delivered` 是更强的渠道事实，
//     可从任何非 delivered 状态迁入（含 failed/unknown —— 用于修正我们侧
//     超时误判的失败），但**不清空审计所需的尝试日志**。
type ReceiptStore interface {
	ApplyReceipt(ctx context.Context, in *ReceiptInput) (ReceiptOutcome, error)
}
