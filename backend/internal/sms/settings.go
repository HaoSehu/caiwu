package sms

// 本文件是 sms 域**租户设置**（防刷 / 智能检查）的领域模型、校验与用例实现。
//
// # 覆盖端点（api/openapi.yaml）
//
//	GET    /api/v1/client/sms/settings/anti_abuse         clientGetSmsAntiAbuseSettings
//	PATCH  /api/v1/client/sms/settings/anti_abuse         clientUpdateSmsAntiAbuseSettings
//	GET    /api/v1/client/sms/settings/smart_check        clientGetSmsSmartCheckSettings
//	PATCH  /api/v1/client/sms/settings/smart_check        clientUpdateSmsSmartCheckSettings
//	GET    /api/v1/client/sms/settings/anti_abuse/events  clientListSmsAntiAbuseEvents
//	GET    /api/v1/client/sms/settings/smart_check/events clientListSmsSmartCheckEvents
//
// 前四条在本文件（用例挂 `WriteService`，HTTP 在 `admin_write.go` 的设置小节）；
// 后两条是只读事件查询，见 `client_events.go`（它们不读 `sms_settings`）。
//
// # 为什么方法挂在 WriteService 而不是新服务
//
// 装配入口在 `cmd/api/routes.go`（本批禁改）。新建一个 handler/service 意味着
// 新的一条 Mount 链，而 `WriteHandler` 已经挂了这四条路由——两套挂载会在
// chi 里 panic（重复路由）。因此本批**只升级既有实现**，不新增装配点。
//
// # 两级设置：平台默认 + 租户覆盖
//
// `sms_settings` 的唯一键是 `(default_scope_key, setting_key)`，其中
// `default_scope_key = COALESCE(user_id, 0)`：`user_id IS NULL` 的行是**平台默认**，
// 非 NULL 的行是**租户覆盖**。
//
// 读取语义（本文件最需要钉死的一节）：
//
//  1. 有租户行 → 用租户值，`source = "tenant"`；
//  2. 没有租户行但有平台行 → 用平台值，`source = "platform"`；
//  3. 两行都没有 → 内置默认（空列表），`source = "platform"`。
//
// 「没有配置」与「配置成空」对防刷而言都是「没有额外限制」，区别只在
// `source`：前端据此提示「当前使用平台默认」。
//
// 写入只写**租户行**（upsert）。平台默认行由运营侧写入，本批无对应端点。
//
// # `source` 是响应里的新增字段
//
// 契约 `SmsAntiAbuseSettings` / `SmsSmartCheckSettings` 没有 `source`，
// 但任务要求「租户无覆盖时回平台默认值，响应里标明来源」。新增字段是
// 向后兼容扩展（客户端忽略未知字段即可），已登记 coordinatorTodo
// 等待契约补 `source: platform|tenant`。
//
// # PATCH 语义：未传 ≠ 传空（本批修掉的缺陷）
//
// `blocklist` / `notify_emails` 用**指针指向切片**，区分「没传」与「传了空」：
//
//	未传     → 不碰租户覆盖行（不回写、不新建，source 不变）
//	[]       → 写租户覆盖 `[]`（显式「我没有黑名单」，遮蔽平台默认）
//	含非法值 → 422，整条请求不落库
//
// 早期实现用 `[]string` 承载，导致「只改 enabled」的 PATCH 把黑名单静默
// 清空并顺手创建租户覆盖行（source 从 platform 变 tenant）。
//
// # blocklist 必须校验号码格式（本批硬规则）
//
// 黑名单是防刷的最后一道闸：库里存进一条 `1380000`，防刷不会报错，只会
// 「看起来配了但永远不命中」。因此逐条校验中国大陆手机号
// （`^1[3-9][0-9]{9}$`），不合法即 422 并指出第几项。
// 空串/纯空白项**跳过**（用户粘贴多行时的常见尾巴，不是号码错误）。
//
// # 响应脱敏（本批硬规则）
//
// 响应不得含完整手机号与完整邮箱：
//
//   - `blocklist` 回显经 `MaskPhone` 脱敏（`138****5678`）；
//   - `notify_emails` 回显经 `maskEmail` 脱敏（`o***@example.com`，保留域名）。
//
// 代价必须写明：脱敏值**不可还原**，前端不能把 GET 的结果原地回填到 PATCH；
// 修改黑名单/收件人需重新输入（或整体替换列表）。这是安全与可编辑性的取舍，
// 已登记 coordinatorTodo：若产品要求原地编辑，契约需区分回显值与写入值。
//
// # 量纲
//
// 本文件不涉及金额、也不涉及条数，**不存在两套量纲混算**；所有阈值都是
// 「次数 / 秒数 / 百分比」整数，按 int64 传递以与契约 `integer` 对齐，
// 落库时由适配器按列宽收敛（SMALLINT / INT UNSIGNED）。

import (
	"context"
	"encoding/json"
	"strings"

	"caiwu/reconstruction/internal/platform/errs"
)

// ─────────────────────────────────────────────────────────────
// 常量
// ─────────────────────────────────────────────────────────────

// 设置键（`sms_settings.setting_key`）。
//
// 键名是**存储契约的一部分**：改键名等于让所有已写入的租户覆盖失联，
// 因此新增键只加不改。
//
// `settingKeyObservationDays` 由定价写路径的适配器使用
// （`cmd/adapter/sms_write.go` 的 `SetObservationDays` 里以字面量出现），
// 域内不直接引用——保留在这里是为了让三个键在同一处可查。
const (
	settingKeyBlocklist         = "blocklist"
	settingKeySmartNotifyEmails = "smart_check_notify_emails"
	settingKeyObservationDays   = "observation_days"
)

// 设置来源（响应 `source` 字段的取值）。
const (
	// SettingSourcePlatform 表示该值来自平台默认（无租户覆盖）。
	SettingSourcePlatform = "platform"
	// SettingSourceTenant 表示该值来自该租户自己的覆盖行。
	SettingSourceTenant = "tenant"
)

// maxAntiAbuseIntervalSeconds 是「同一号码最小发送间隔」的上限（24 小时）。
//
// 取自旧后端 `UpdateSmsAntiAbuseRequest` 的同名上限：间隔 > 24h 等价于
// 永久封号，这不是配置错误而是手滑，直接 422 让用户看清。
const maxAntiAbuseIntervalSeconds int64 = 86400

// maxNotifyEmailLength 是单个收件邮箱的字节上限，对齐 `identity_users.email`
// 的 VARCHAR(191)（旧实现 `maxEmailRunes` 同一取值）。
const maxNotifyEmailLength = 191

// ─────────────────────────────────────────────────────────────
// 领域模型
// ─────────────────────────────────────────────────────────────

// AntiAbuseSettings 是契约 `SmsAntiAbuseSettings` 的领域投影。
//
// 字段落点（显式记录，避免「契约有、库里没有」被静默丢弃）：
//
//	enabled                       → sms_accounts.anti_abuse_enabled
//	per_phone_daily_limit         → sms_accounts.anti_abuse_phone_day_limit
//	per_phone_min_interval_seconds→ sms_accounts.anti_abuse_interval_seconds
//	blocklist                     → sms_settings(tenant, 'blocklist')
//	per_signature_hourly_limit    → **无列**（coordinatorTodo：需迁移补列）
//
// 账户列（enabled/limit）本来就是**该租户自己**的值（每租户一行），
// `Source` 描述的是 `sms_settings` 两级键（blocklist）的生效来源。
type AntiAbuseSettings struct {
	// Enabled 为 nil 表示「本次不修改开关」（PATCH 语义）。
	//
	// **不要**用 `bool`：Go 的零值 false 会让「显式关闭防刷」与
	// 「没传 enabled」无法区分，前者会被静默忽略。
	Enabled                    *bool
	PerPhoneDailyLimit         *int64
	PerPhoneMinIntervalSeconds *int64
	PerSignatureHourlyLimit    *int64
	// Blocklist 为 nil 表示「本次不修改黑名单」；指向空切片表示「清空」。
	Blocklist *[]string
	// Source 只在**响应**里出现：platform / tenant。
	Source string
}

// SmartCheckSettings 是契约 `SmsSmartCheckSettings` 的领域投影。
//
// 字段落点：
//
//	enabled                       → sms_accounts.smart_check_enabled
//	daily_failure_rate_percent    → sms_accounts.smart_check_overrides_json
//	daily_volume_spike_percent    → sms_accounts.smart_check_overrides_json
//	notify_emails                 → sms_settings(tenant, 'smart_check_notify_emails')
//
// `notify_emails` 不写 `sms_accounts.notify_email`：那是单值 VARCHAR(191) 的
// PII 列，改成数组会让「单值提醒邮箱」与「智能检查收件人列表」互相覆盖。
type SmartCheckSettings struct {
	// Enabled 为 nil 表示「本次不修改开关」（PATCH 语义，理由同 AntiAbuseSettings）。
	Enabled                 *bool
	DailyFailureRatePercent *int64
	DailyVolumeSpikePercent *int64
	// NotifyEmails 为 nil 表示「本次不修改收件人」；指向空切片表示「清空」。
	NotifyEmails *[]string
	// Source 在响应里出现：platform / tenant。
	//
	// 判定：`notify_emails` 有租户覆盖行，或 `smart_check_overrides_json` 非空
	// （租户覆盖了阈值）→ tenant；否则 platform。
	Source string
}

// ─────────────────────────────────────────────────────────────
// 校验
// ─────────────────────────────────────────────────────────────

// validateAntiAbuseSettings 校验防刷设置（契约范围 + 号码格式）。
//
// 范围取自 spec：per_phone_daily_limit 1..1000、per_phone_min_interval_seconds ≥ 0、
// per_signature_hourly_limit ≥ 1。空列表 blocklist 合法（= 清空黑名单）。
func validateAntiAbuseSettings(in AntiAbuseSettings) (AntiAbuseSettings, error) {
	if in.PerPhoneDailyLimit != nil {
		if *in.PerPhoneDailyLimit < 1 || *in.PerPhoneDailyLimit > 1000 {
			return in, errs.Newf(errs.CodePLTValidationFailed,
				"per_phone_daily_limit 必须在 1..1000 之间，实际 %d", *in.PerPhoneDailyLimit).
				WithFields(errs.FieldError{Field: "per_phone_daily_limit", Message: "取值范围 1..1000"})
		}
	}
	if in.PerPhoneMinIntervalSeconds != nil {
		v := *in.PerPhoneMinIntervalSeconds
		if v < 0 {
			return in, errs.New(errs.CodePLTValidationFailed,
				"per_phone_min_interval_seconds 不能为负数").
				WithFields(errs.FieldError{Field: "per_phone_min_interval_seconds", Message: "最小值为 0"})
		}
		// MySQL 列是 INT UNSIGNED；超上限会让驱动报错（变成 500），提前 422 更诚实。
		if v > maxAntiAbuseIntervalSeconds {
			return in, errs.Newf(errs.CodePLTValidationFailed,
				"per_phone_min_interval_seconds 不能超过 %d（否则等价于永久封禁）",
				maxAntiAbuseIntervalSeconds).
				WithFields(errs.FieldError{Field: "per_phone_min_interval_seconds", Message: "超过上限"})
		}
	}
	if in.PerSignatureHourlyLimit != nil && *in.PerSignatureHourlyLimit < 1 {
		return in, errs.New(errs.CodePLTValidationFailed, "per_signature_hourly_limit 最小值为 1").
			WithFields(errs.FieldError{Field: "per_signature_hourly_limit", Message: "最小值为 1"})
	}
	if in.Blocklist != nil {
		cleaned, err := validateBlocklist(*in.Blocklist)
		if err != nil {
			return in, err
		}
		in.Blocklist = &cleaned
	}
	return in, nil
}

// isBlocklistPhone 报告 v 是否是合法的中国大陆手机号（`^1[3-9][0-9]{9}$`）。
//
// **不复用 identity 的 validatePhoneNumber**：域之间不互相 import（硬规则），
// 一段 11 位判断比跨域依赖便宜。
func isBlocklistPhone(v string) bool {
	if len(v) != 11 {
		return false
	}
	if v[0] != '1' || v[1] < '3' || v[1] > '9' {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return false
		}
	}
	return true
}

// validateBlocklist 校验并归一化黑名单：去空白、去重、逐条校验号码格式。
//
// 空串/纯空白项**跳过**而不是报错：用户从表格粘贴时几乎总带一个尾随空行，
// 把它当错误会让「粘贴 50 个号码」变成 50 次手工删除。
// 非空但格式非法（少一位、带分隔符、带 +86）一律 422 并指出位置：
// 静默丢弃非法号码等于让用户以为「已经加进黑名单了」。
func validateBlocklist(raw []string) ([]string, error) {
	cleaned := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for i, item := range raw {
		v := strings.TrimSpace(item)
		if v == "" {
			continue
		}
		if !isBlocklistPhone(v) {
			// 掩码回填是最常见的误用：GET 返回 `138****5678`，前端原地回填后
			// PATCH 必然失败。单独给一句提示，比让用户对着「格式错误」猜半天有用。
			hint := "第 " + itoa(i+1) + " 项：需为 11 位手机号（1 开头，第二位 3-9）"
			if strings.Contains(v, "*") {
				hint = "第 " + itoa(i+1) + " 项是脱敏回显值（含 *），请填写完整号码"
			}
			return nil, errs.Newf(errs.CodePLTValidationFailed,
				"blocklist 第 %d 项不是合法的中国大陆手机号：%q", i+1, v).
				WithFields(errs.FieldError{Field: "blocklist", Message: hint})
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		cleaned = append(cleaned, v)
	}
	return cleaned, nil
}

// validateSmartCheckSettings 校验智能检查设置。
//
// 范围取自 spec：daily_failure_rate_percent 0..100、daily_volume_spike_percent 0..1000。
// 邮箱只做最基本的格式检查（含 `@` 与 `.`），不引入完整的 RFC 5322 解析器：
// 真正的投递会由邮件服务复核，这里只拦「明显不是邮箱」的输入。
func validateSmartCheckSettings(in SmartCheckSettings) (SmartCheckSettings, error) {
	if in.DailyFailureRatePercent != nil {
		if *in.DailyFailureRatePercent < 0 || *in.DailyFailureRatePercent > 100 {
			return in, errs.Newf(errs.CodePLTValidationFailed,
				"daily_failure_rate_percent 必须在 0..100 之间，实际 %d", *in.DailyFailureRatePercent).
				WithFields(errs.FieldError{Field: "daily_failure_rate_percent", Message: "取值范围 0..100"})
		}
	}
	if in.DailyVolumeSpikePercent != nil {
		if *in.DailyVolumeSpikePercent < 0 || *in.DailyVolumeSpikePercent > 1000 {
			return in, errs.Newf(errs.CodePLTValidationFailed,
				"daily_volume_spike_percent 必须在 0..1000 之间，实际 %d", *in.DailyVolumeSpikePercent).
				WithFields(errs.FieldError{Field: "daily_volume_spike_percent", Message: "取值范围 0..1000"})
		}
	}
	if in.NotifyEmails != nil {
		cleaned := make([]string, 0, len(*in.NotifyEmails))
		seen := make(map[string]struct{}, len(*in.NotifyEmails))
		for _, raw := range *in.NotifyEmails {
			v := strings.TrimSpace(raw)
			if v == "" {
				continue
			}
			if !looksLikeEmail(v) || strings.Contains(v, "*") {
				// 与 blocklist 同一理由：GET 返回 `o***@example.com`，
				// 原地回填必然失败，提示要指向「脱敏值」而不是「格式」。
				//
				// 含 `*` 的地址**必须拒绝**：`looksLikeEmail` 只看 `@` 与域名里的
				// `.`，`o***@example.com` 能通过形状检查——一旦写进库，真实收件人
				// 就被掩码值覆盖，智能检查的告警邮件会静默投递失败。
				hint := "邮箱格式非法"
				if strings.Contains(v, "*") {
					hint = "该项是脱敏回显值（含 *），请填写完整邮箱"
				}
				return in, errs.Newf(errs.CodePLTValidationFailed, "notify_emails 含非法邮箱：%q", v).
					WithFields(errs.FieldError{Field: "notify_emails", Message: hint})
			}
			// 长度按 `sms_settings.value_json` 的实际容量约束（JSON 列 4KB）：
			// 单个超长邮箱会让整份列表写不进去（500），提前 422 更诚实。
			if len(v) > maxNotifyEmailLength {
				return in, errs.Newf(errs.CodePLTValidationFailed,
					"notify_emails 含超长邮箱（%d 字节）：%q", len(v), v).
					WithFields(errs.FieldError{Field: "notify_emails", Message: "单个邮箱不能超过 191 字节"})
			}
			if _, ok := seen[v]; ok {
				continue
			}
			seen[v] = struct{}{}
			cleaned = append(cleaned, v)
		}
		in.NotifyEmails = &cleaned
	}
	return in, nil
}

// looksLikeEmail 做最基本的邮箱形状检查。
func looksLikeEmail(s string) bool {
	at := strings.LastIndex(s, "@")
	if at <= 0 || at == len(s)-1 {
		return false
	}
	domain := s[at+1:]
	return strings.Contains(domain, ".") && !strings.ContainsAny(domain, " \t")
}

// smartCheckOverrides 是 `smart_check_overrides_json` 的形状。
type smartCheckOverrides struct {
	DailyFailureRatePercent *int64 `json:"daily_failure_rate_percent,omitempty"`
	DailyVolumeSpikePercent *int64 `json:"daily_volume_spike_percent,omitempty"`
}

// decodeSmartCheckOverrides 解析覆盖 JSON；空串、非法 JSON 或 `{}` 返回 nil。
//
// 非法 JSON **不报错**：这是读取路径，脏数据不应该让整个设置页打不开。
// 写入路径会覆盖它（`UpdateSmartCheckSettings` 总会写一份新的）。
// `{}` 与 NULL 同义（全用平台默认），把它当成「没有覆盖」，
// 免得响应里的 source 被一个空对象误判成 tenant。
func decodeSmartCheckOverrides(raw string) *smartCheckOverrides {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out smartCheckOverrides
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	if out.DailyFailureRatePercent == nil && out.DailyVolumeSpikePercent == nil {
		return nil
	}
	return &out
}

// ─────────────────────────────────────────────────────────────
// 脱敏
// ─────────────────────────────────────────────────────────────

// maskEmails 对邮箱列表逐条脱敏（保留首字符与域名）。
//
// 保留域名是刻意的：租户需要能区分 `o***@example.com` 与 `o***@corp.cn`；
// 域名不是个人信息，本地部分是。
func maskEmails(in []string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		out = append(out, maskEmail(v))
	}
	return out
}

// maskEmail 脱敏单个邮箱。
func maskEmail(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return ""
	}
	at := strings.LastIndex(v, "@")
	if at <= 0 {
		// 不像邮箱（脏数据）：整体打码，保留「这里有个值」的线索。
		return strings.Repeat("*", len([]rune(v)))
	}
	local := []rune(v[:at])
	domain := v[at:]
	if len(local) <= 1 {
		return "*" + domain
	}
	return string(local[:1]) + "***" + domain
}

// maskBlocklist 对黑名单逐条脱敏（复用 `MaskPhone`；对已脱敏值幂等）。
func maskBlocklist(in []string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		out = append(out, MaskPhone(v))
	}
	return out
}

// ─────────────────────────────────────────────────────────────
// 用例
// ─────────────────────────────────────────────────────────────

// readSettingList 读一个两级设置的生效值与其来源。
//
// 两次查询是刻意的：先读**租户行**（决定 source），没有再读生效值
// （= 平台行）。一次查询拿不到「有没有租户行」这一事实——现有的
// `GetEffectiveSetting` 只返回值不返回来源，而改它的签名要动
// `cmd/adapter/sms_write.go`（超出本批边界）。
//
// 单次查询版本已登记在 `db/queries/sms/settings.sql`
// （`GetSmsSettingWithSource`）与 `cmd/adapter/sms_settings.go`，
// 待协调者切换装配后启用（coordinatorTodo）。
func (s *WriteService) readSettingList(
	ctx context.Context, userID uint64, key string,
) ([]string, string, error) {
	raw, ok, err := s.accounts.GetTenantSetting(ctx, userID, key)
	if err != nil {
		return nil, "", err
	}
	if ok {
		values, perr := decodeStringList(key, raw)
		if perr != nil {
			return nil, "", perr
		}
		return values, SettingSourceTenant, nil
	}
	raw, ok, err = s.accounts.GetEffectiveSetting(ctx, userID, key)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return []string{}, SettingSourcePlatform, nil
	}
	values, perr := decodeStringList(key, raw)
	if perr != nil {
		return nil, "", perr
	}
	return values, SettingSourcePlatform, nil
}

// decodeStringList 把 JSON 字符串数组解成切片；空串视为空列表。
//
// 脏 JSON **不静默成空列表**：那会让「黑名单失效」看起来像「没有黑名单」，
// 是防刷场景里最危险的一种降级。
func decodeStringList(key, raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return []string{}, nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, errs.Newf(errs.CodePLTInternal, "设置 %s 的值不是合法的字符串数组", key).WithCause(err)
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

// GetAntiAbuseSettings 读防刷设置（租户账户列 + 黑名单的两级生效值）。
//
// `per_signature_hourly_limit` **恒为 nil**：`sms_accounts` 没有该列，
// 000042 也没有补（coordinatorTodo）。返回 nil 而不是编一个 0，
// 让前端知道「本实例不支持该阈值」。
//
// 账户不存在（未开通短信账户）→ 适配器返回 `ErrAdminAccountNotFound`，
// handler 统一映射 404；「不存在」与「越权」同形。
func (s *WriteService) GetAntiAbuseSettings(
	ctx context.Context, userID uint64,
) (*AntiAbuseSettings, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errInvalidOwner()
	}
	row, err := s.accounts.AccountSettings(ctx, userID)
	if err != nil {
		return nil, err
	}
	blocklist, source, err := s.readSettingList(ctx, userID, settingKeyBlocklist)
	if err != nil {
		return nil, err
	}
	// 领域层保留**原文**（完整号码）：脱敏是响应层的事。用例层提前脱敏
	// 会让「读出来再写回去」把库里的号码替换成掩码。
	return &AntiAbuseSettings{
		Enabled:                    boolPtr(row.AntiAbuseEnabled),
		PerPhoneDailyLimit:         int64Ptr(row.AntiAbusePhoneDayLimit),
		PerPhoneMinIntervalSeconds: int64Ptr(row.AntiAbuseIntervalSeconds),
		Blocklist:                  &blocklist,
		Source:                     source,
	}, nil
}

// UpdateAntiAbuseSettings 更新防刷设置。
//
// # 字段落点
//
//   - `enabled` / `per_phone_daily_limit` / `per_phone_min_interval_seconds`
//     → sms_accounts 的三列（同一条 UPDATE）；
//   - `blocklist` → sms_settings（JSON 数组，仅当请求里带了该字段）；
//   - `per_signature_hourly_limit` → **无列**，非 nil 时 422 拒绝。
//
// # 顺序
//
// 先查账户（不存在 → 404，不写任何东西）→ 校验 → 写账户列 →
// 写黑名单（仅当带了 blocklist）。校验在校验之后的任何写之前完成：
// 非法号码的请求不得留下一半已生效的设置。
func (s *WriteService) UpdateAntiAbuseSettings(
	ctx context.Context, userID uint64, in AntiAbuseSettings,
) (*AntiAbuseSettings, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errInvalidOwner()
	}
	validated, err := validateAntiAbuseSettings(in)
	if err != nil {
		return nil, err
	}
	if validated.PerSignatureHourlyLimit != nil {
		return nil, unsupportedField("per_signature_hourly_limit",
			"sms_accounts 没有该列（需迁移补列后才能保存）")
	}
	row, err := s.accounts.AccountSettings(ctx, userID)
	if err != nil {
		return nil, err
	}
	// 未传的字段保持原值（PATCH 语义）。
	//
	// 用**指针**区分「没传」与「传了 false」：`bool` 的零值恰好是 false，
	// 用「与零值比较」推断是否传过，会把「显式关闭」误判成「没传」
	// （服务层收到的结构体里两者无法区分）。
	enabled := row.AntiAbuseEnabled
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	interval := row.AntiAbuseIntervalSeconds
	if validated.PerPhoneMinIntervalSeconds != nil {
		interval = *validated.PerPhoneMinIntervalSeconds
	}
	phoneDay := row.AntiAbusePhoneDayLimit
	if validated.PerPhoneDailyLimit != nil {
		phoneDay = *validated.PerPhoneDailyLimit
	}
	if err := s.accounts.UpdateAntiAbuseColumns(ctx, userID, enabled, interval, phoneDay); err != nil {
		return nil, err
	}
	if validated.Blocklist != nil {
		payload, merr := json.Marshal(*validated.Blocklist)
		if merr != nil {
			return nil, errs.New(errs.CodePLTInternal, "序列化 blocklist 失败").WithCause(merr)
		}
		if err := s.accounts.UpsertTenantSetting(
			ctx, userID, settingKeyBlocklist, string(payload)); err != nil {
			return nil, err
		}
	}
	return s.GetAntiAbuseSettings(ctx, userID)
}

// GetSmartCheckSettings 读智能检查设置。
//
// 阈值从 `smart_check_overrides_json` 解出；缺省字段为 nil（= 用平台默认）。
// `source` 的判定见 `SmartCheckSettings.Source`。
func (s *WriteService) GetSmartCheckSettings(
	ctx context.Context, userID uint64,
) (*SmartCheckSettings, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errInvalidOwner()
	}
	row, err := s.accounts.AccountSettings(ctx, userID)
	if err != nil {
		return nil, err
	}
	empty := []string{}
	out := &SmartCheckSettings{
		Enabled:      boolPtr(row.SmartCheckEnabled),
		NotifyEmails: &empty,
		Source:       SettingSourcePlatform,
	}
	if overrides := decodeSmartCheckOverrides(row.SmartCheckOverridesJSON); overrides != nil {
		out.DailyFailureRatePercent = overrides.DailyFailureRatePercent
		out.DailyVolumeSpikePercent = overrides.DailyVolumeSpikePercent
		out.Source = SettingSourceTenant
	}
	emails, emailSource, err := s.readSettingList(ctx, userID, settingKeySmartNotifyEmails)
	if err != nil {
		return nil, err
	}
	out.NotifyEmails = &emails
	if emailSource == SettingSourceTenant {
		out.Source = SettingSourceTenant
	}
	return out, nil
}

// UpdateSmartCheckSettings 更新智能检查设置。
//
// # PATCH 语义
//
//   - `enabled` 未传 → 保持原值；
//   - 两个阈值**分别合并**：未传的阈值保留库里已有的覆盖值，
//     两个都为空时写 NULL（「全用平台默认」）；
//   - `notify_emails` 未传 → 不碰租户覆盖行（不回写、不新建）。
func (s *WriteService) UpdateSmartCheckSettings(
	ctx context.Context, userID uint64, in SmartCheckSettings,
) (*SmartCheckSettings, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errInvalidOwner()
	}
	validated, err := validateSmartCheckSettings(in)
	if err != nil {
		return nil, err
	}
	row, err := s.accounts.AccountSettings(ctx, userID)
	if err != nil {
		return nil, err
	}
	enabled := row.SmartCheckEnabled
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	// 合并：库里的覆盖值是基线，请求里带了的字段覆盖它。
	merged := smartCheckOverrides{}
	if current := decodeSmartCheckOverrides(row.SmartCheckOverridesJSON); current != nil {
		merged = *current
	}
	if validated.DailyFailureRatePercent != nil {
		merged.DailyFailureRatePercent = validated.DailyFailureRatePercent
	}
	if validated.DailyVolumeSpikePercent != nil {
		merged.DailyVolumeSpikePercent = validated.DailyVolumeSpikePercent
	}
	if merged.DailyFailureRatePercent == nil && merged.DailyVolumeSpikePercent == nil {
		// 两个阈值都为空：写 NULL 而不是 `{}`——NULL 的语义是
		// 「全用平台默认」，空对象会让读取端以为「覆盖了、但覆盖成空」。
		err = s.accounts.UpdateSmartCheckColumns(ctx, userID, enabled, "")
	} else {
		raw, merr := json.Marshal(merged)
		if merr != nil {
			return nil, errs.New(errs.CodePLTInternal, "序列化智能检查阈值失败").WithCause(merr)
		}
		err = s.accounts.UpdateSmartCheckColumns(ctx, userID, enabled, string(raw))
	}
	if err != nil {
		return nil, err
	}
	if validated.NotifyEmails != nil {
		payload, merr := json.Marshal(*validated.NotifyEmails)
		if merr != nil {
			return nil, errs.New(errs.CodePLTInternal, "序列化 notify_emails 失败").WithCause(merr)
		}
		if err := s.accounts.UpsertTenantSetting(
			ctx, userID, settingKeySmartNotifyEmails, string(payload)); err != nil {
			return nil, err
		}
	}
	return s.GetSmartCheckSettings(ctx, userID)
}

// ─────────────────────────────────────────────────────────────
// 仓储契约
// ─────────────────────────────────────────────────────────────

// SettingsRepository 是租户设置的持久化契约。
//
// 方法集合与 `AccountWriteRepository` 的设置部分**逐字一致**（见
// write_model.go）：这样 `SmsWriteRepo`（账户 + 设置合集）与
// `SmsSettingsRepo`（`cmd/adapter/sms_settings.go`，仅设置）都能满足它，
// 编译期断言保证两份实现不会在签名上分叉。
type SettingsRepository interface {
	// AccountSettings 读设置所需的账户列（无行时返回 ErrAdminAccountNotFound）。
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

// 编译期守卫：账户写仓储必须同时满足设置仓储（两份实现签名不得分叉）。
var _ SettingsRepository = (AccountWriteRepository)(nil)

// ─────────────────────────────────────────────────────────────
// 小工具（本文件私有，避免与其它文件的重名）
// ─────────────────────────────────────────────────────────────

// itoa 把正整数转成十进制字符串（仅用于字段错误里的「第 N 项」）。
func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}


// ── 全局「允许租户提交模板」开关（admin 端）──────────────────────────────

// GlobalSettingsGateway 读写信箱域外的**平台级**设置（`platform_settings`）。
//
// 由 `cmd/adapter` 用 platform/settings 的能力实现——sms 域不 import settings 域
// （域间不互相 import 的硬规则）。
//
// 只开一个方法对：本域目前只需要一个全局开关，把整个 settings 能力搬进来
// 会让 sms 域意外获得改任意平台设置的能力。
type GlobalSettingsGateway interface {
	// GetSetting 读平台设置；不存在返回 ("", false, nil)。
	GetSetting(ctx context.Context, group, key string) (string, bool, error)
	// UpsertSetting 写平台设置。
	UpsertSetting(ctx context.Context, group, key, value string) error
}

// 全局开关用的分组与键（与 platform/settings 的白名单一致）。
const (
	TemplateSubmitGroup = "notification"
	TemplateSubmitKey   = "sms_allow_template_submit"
)

// TemplateSubmitSetting 是全局开关的对外形状。
type TemplateSubmitSetting struct {
	Enabled     bool   `json:"enabled"`
	Description string `json:"description"`
}

// templateSubmitDescription 是给运营商看的说明。
//
// 写死而不是从库里读：这条说明描述的是**这个开关本身的语义**，
// 不是可配置内容；让运营改它只会让「开关做什么」变得不可信。
const templateSubmitDescription = "关闭后所有租户都无法提交短信模板；" +
	"租户级 allow_template_submit 只能进一步收紧，不能放宽"

// GetTemplateSubmitSetting 读全局开关（未设置时默认**允许**提交）。
//
// 默认允许而不是禁止：这是既有系统的行为，改成默认禁止会让所有租户
// 在升级后突然无法提交模板，属于破坏性变更。
func (s *WriteService) GetTemplateSubmitSetting(ctx context.Context) (TemplateSubmitSetting, error) {
	out := TemplateSubmitSetting{Enabled: true, Description: templateSubmitDescription}
	if s == nil || s.globalSettings == nil {
		return out, nil
	}
	raw, ok, err := s.globalSettings.GetSetting(ctx, TemplateSubmitGroup, TemplateSubmitKey)
	if err != nil {
		return out, err
	}
	if ok {
		// 存的是 "0"/"1"（与平台设置的其它布尔键同口径）；其它值按「开」处理。
		out.Enabled = raw != "0"
	}
	return out, nil
}

// UpdateTemplateSubmitSetting 写全局开关。
func (s *WriteService) UpdateTemplateSubmitSetting(ctx context.Context, enabled bool) (TemplateSubmitSetting, error) {
	if s == nil || s.globalSettings == nil {
		return TemplateSubmitSetting{}, errs.New(errs.CodePLTInternal,
			"sms: 全局设置网关未接线（无法写平台设置）")
	}
	value := "0"
	if enabled {
		value = "1"
	}
	if err := s.globalSettings.UpsertSetting(ctx, TemplateSubmitGroup, TemplateSubmitKey, value); err != nil {
		return TemplateSubmitSetting{}, err
	}
	return TemplateSubmitSetting{Enabled: enabled, Description: templateSubmitDescription}, nil
}
