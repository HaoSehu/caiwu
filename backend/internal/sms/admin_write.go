package sms

// sms 域**管理端写状态机**的 HTTP 层（第二批 14 个端点）。
//
// # 端点清单（相对 `/api/v1`，全部要求管理端令牌）
//
//	POST   /admin/sms/signatures/{id}/approve           200
//	POST   /admin/sms/signatures/{id}/reject            200
//	POST   /admin/sms/signatures/{id}/offline           204
//	POST   /admin/sms/templates/{id}/approve            200
//	POST   /admin/sms/templates/{id}/reject             200
//	POST   /admin/sms/channels                          201
//	PATCH  /admin/sms/channels/{id}                     200
//	DELETE /admin/sms/channels/{id}                     204
//	POST   /admin/sms/channel_routes                    201
//	PATCH  /admin/sms/channel_routes/{id}               200
//	DELETE /admin/sms/channel_routes/{id}               204
//	POST   /admin/sms/accounts/{user_id}/package_grants 201
//	PATCH  /admin/sms/accounts/{user_id}                200
//	PUT    /admin/sms/pricing                           200
//
// # 为什么与 write_http.go 分开
//
// 两者共用 `WriteHandler`（同一个服务、同一套错误出口），拆开的是**文件**
// 而不是类型：admin 端点的共性（全部要 `requireAdmin`、全部改别人的数据、
// 全部走状态机或全局配置）与 client 端点（改自己的数据、身份来自 claims）
// 完全不同。放一个文件里时，「这个 handler 该用哪种身份」要靠读函数体
// 才知道；分开后文件本身就是答案。
//
// # 状态码与 409 的语义（本文件最重要的一条）
//
// 状态机非法迁移一律 **409**，不是 422：
//
//	422 = 你的参数写错了，改参数重发
//	409 = 参数没问题，但对象现在这个状态做不了，先去改变状态
//
// 两者混用会让前端把「先等审核通过」误报成「字段格式错」。
// 删除仍被引用的通道同属 409（对象状态冲突，不是参数错）。
//
// # 成功响应一律 httpx 信封
//
// `httpx.WriteJSON` / `Created`（带 Location）/ `NoContent`；
// 失败一律 `errs.WriteProblem`。无例外。

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ─────────────────────────────────────────────────────────────
// 管理端审核
// ─────────────────────────────────────────────────────────────

// reviewBody 是审核动作的请求体（approve 的 note / reject 与 offline 的 reason）。
type reviewBody struct {
	Note   string `json:"note"`
	Reason string `json:"reason"`
	// ProviderSignID 是**上游签名 ID**（运营商审核通过后下发）。
	//
	// 只有把运营商的签名 ID 落库，审核通过的签名才真正可用于发送。
	// 旧 /v2 的管理端审核接口用同一个字段名，因此这里保持 `provider_sign_id`。
	// 空串表示本次审核不带该 ID（平台预留签名，或由上游同步稍后回填）。
	ProviderSignID string `json:"provider_sign_id"`
}

// providerSignIDFor 返回该动作要写入的上游签名 ID。
//
// 只有 approve 需要它：驳回/下线不涉及上游标识。
func (b reviewBody) providerSignIDFor(action string) string {
	if action != "approve" {
		return ""
	}
	return strings.TrimSpace(b.ProviderSignID)
}

// reason 返回用于留痕的文本：reject/offline 用 reason，approve 用 note。
func (b reviewBody) reasonFor(action string) string {
	if action == "approve" {
		return b.Note
	}
	return b.Reason
}

func (h *WriteHandler) handleApproveSignature(w http.ResponseWriter, r *http.Request) {
	h.decideSignature(w, r, "approve", http.StatusOK)
}

func (h *WriteHandler) handleRejectSignature(w http.ResponseWriter, r *http.Request) {
	h.decideSignature(w, r, "reject", http.StatusOK)
}

func (h *WriteHandler) handleAdminOfflineSignature(w http.ResponseWriter, r *http.Request) {
	h.decideSignature(w, r, "admin_offline", http.StatusNoContent)
}

// decideSignature 是签名三个审核动作的公共骨架。
//
// offline 返回 204（契约），因此成功时**不写 body**；其余写 DTO。
func (h *WriteHandler) decideSignature(w http.ResponseWriter, r *http.Request, action string, status int) {
	reviewerID, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	id, err := smsPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body reviewBody
	if err := httpx.DecodeJSON(w, r, &body, 32<<10); err != nil {
		h.writeError(w, r, err)
		return
	}
	sig, err := h.svc.AdminDecideSignature(r.Context(), id, action, body.reasonFor(action),
		body.providerSignIDFor(action), reviewerID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if status == http.StatusNoContent {
		httpx.NoContent(w)
		return
	}
	httpx.WriteJSON(w, status, newAdminSignatureDTO(&AdminSignatureRow{Signature: *sig}))
}

func (h *WriteHandler) handleApproveTemplate(w http.ResponseWriter, r *http.Request) {
	h.decideTemplate(w, r, "approve")
}

func (h *WriteHandler) handleRejectTemplate(w http.ResponseWriter, r *http.Request) {
	h.decideTemplate(w, r, "reject")
}

// handleAdminOfflineTemplate 处理 POST /admin/sms/templates/{id}/offline。
//
// 与签名同口径：强制下线是运营侧撤回，必须写明理由（5..500 字符）。
func (h *WriteHandler) handleAdminOfflineTemplate(w http.ResponseWriter, r *http.Request) {
	h.decideTemplate(w, r, "admin_offline")
}

// decideTemplate 是模板两个审核动作的公共骨架。
func (h *WriteHandler) decideTemplate(w http.ResponseWriter, r *http.Request, action string) {
	reviewerID, ok := h.requireAdmin(w, r)
	if !ok {
		return
	}
	id, err := smsPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body reviewBody
	if err := httpx.DecodeJSON(w, r, &body, 32<<10); err != nil {
		h.writeError(w, r, err)
		return
	}
	view, err := h.svc.AdminDecideTemplate(r.Context(), id, action, body.reasonFor(action), reviewerID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, view)
}

// ─────────────────────────────────────────────────────────────
// 通道
// ─────────────────────────────────────────────────────────────

// channelInputBody 是契约 `SmsChannelInput` 的 JSON 形状。
//
// `Credentials` 用 `*map[string]any` 而不是 `map[string]any`：必须区分
// 「字段没出现 / 显式为 null」（不修改凭据）与「提交了 `{}`」（清除凭据）。
// 用非指针时两者都得到 nil，`{}` 的清除意图会被静默吃掉。
//
// 内容本身**不解析**、不落库明文、不进日志。
type channelInputBody struct {
	Code        string          `json:"code"`
	Name        string          `json:"name"`
	Driver      string          `json:"driver"`
	Enabled     *bool           `json:"enabled"`
	Priority    *int            `json:"priority"`
	Credentials *map[string]any `json:"credentials"`
	Endpoint    *string         `json:"endpoint"`
}

// toInput 把 JSON 形状转成领域输入。
func (b channelInputBody) toInput() ChannelInput {
	in := ChannelInput{
		Code:     b.Code,
		Name:     b.Name,
		Driver:   b.Driver,
		Enabled:  b.Enabled,
		Priority: b.Priority,
		Endpoint: b.Endpoint,
	}
	if b.Credentials != nil {
		in.CredentialsPresent = true
		in.Credentials = *b.Credentials
	}
	return in
}

func (h *WriteHandler) handleCreateChannel(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	var body channelInputBody
	if err := httpx.DecodeJSON(w, r, &body, 64<<10); err != nil {
		h.writeError(w, r, err)
		return
	}
	ch, err := h.svc.CreateChannel(r.Context(), body.toInput())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.Created(w, "/api/v1/admin/sms/channels/"+smsFormatID(ch.ID), newChannelDTO(ch))
}

func (h *WriteHandler) handleUpdateChannel(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	id, err := smsPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body channelInputBody
	if err := httpx.DecodeJSON(w, r, &body, 64<<10); err != nil {
		h.writeError(w, r, err)
		return
	}
	ch, err := h.svc.UpdateChannel(r.Context(), id, body.toInput())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newChannelDTO(ch))
}

func (h *WriteHandler) handleDeleteChannel(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	id, err := smsPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if err := h.svc.DeleteChannel(r.Context(), id); err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// ─────────────────────────────────────────────────────────────
// 通道路由
// ─────────────────────────────────────────────────────────────

// routeInputBody 是契约 `SmsChannelRouteInput` 的 JSON 形状。
//
// 所有可选 ID 都是 `*string`（契约 `['string','null']`）：需要区分
// 「没传」与「传了 null」——两者对刷新语义不同（本批按「传了 null = 清空」处理，
// 因为 PATCH 的语义就是「请求体里出现的字段才更新」）。
type routeInputBody struct {
	Scope       string  `json:"scope"`
	UserID      *string `json:"user_id"`
	ChannelID   string  `json:"channel_id"`
	SignatureID *string `json:"signature_id"`
	TemplateID  *string `json:"template_id"`
	Category    *string `json:"category"`
	Priority    *int    `json:"priority"`
	Enabled     *bool   `json:"enabled"`
}

// toInput 把 JSON 形状转成领域输入。
func (b routeInputBody) toInput() (RouteInput, error) {
	in := RouteInput{Scope: b.Scope, Category: b.Category, Enabled: b.Enabled}
	if b.UserID != nil {
		id, err := smsPositiveUint64(*b.UserID, "user_id")
		if err != nil {
			return in, err
		}
		in.UserID = &id
	}
	chID, err := smsPositiveUint64(b.ChannelID, "channel_id")
	if err != nil {
		return in, err
	}
	in.ChannelID = chID
	if b.SignatureID != nil {
		id, err := smsPositiveUint64(*b.SignatureID, "signature_id")
		if err != nil {
			return in, err
		}
		in.SignatureID = &id
	}
	if b.TemplateID != nil {
		id, err := smsPositiveUint64(*b.TemplateID, "template_id")
		if err != nil {
			return in, err
		}
		in.TemplateID = &id
	}
	if b.Priority != nil {
		in.Priority = *b.Priority
	}
	return in, nil
}

func (h *WriteHandler) handleCreateRoute(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	var body routeInputBody
	if err := httpx.DecodeJSON(w, r, &body, 64<<10); err != nil {
		h.writeError(w, r, err)
		return
	}
	in, err := body.toInput()
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	route, err := h.svc.CreateRoute(r.Context(), in)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.Created(w, "/api/v1/admin/sms/channel_routes/"+smsFormatID(route.ID), newChannelRouteDTO(route))
}

func (h *WriteHandler) handleUpdateRoute(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	id, err := smsPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body routeInputBody
	if err := httpx.DecodeJSON(w, r, &body, 64<<10); err != nil {
		h.writeError(w, r, err)
		return
	}
	in, err := body.toInput()
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	route, err := h.svc.UpdateRoute(r.Context(), id, in)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newChannelRouteDTO(route))
}

func (h *WriteHandler) handleDeleteRoute(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	id, err := smsPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if err := h.svc.DeleteRoute(r.Context(), id); err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// ─────────────────────────────────────────────────────────────
// 资源包发放
// ─────────────────────────────────────────────────────────────

// grantBody 是契约 `adminGrantSmsPackage` 的 JSON 形状。
type grantBody struct {
	SKUID     string  `json:"sku_id"`
	Count     int64   `json:"count"`
	Reason    string  `json:"reason"`
	ExpiresAt *string `json:"expires_at"`
}

// adminPathUserID 解析 `/admin/sms/accounts/{user_id}` 的路径参数。
func adminPathUserID(r *http.Request) (uint64, error) {
	raw := strings.TrimSpace(chi.URLParam(r, "user_id"))
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 {
		return 0, errs.Newf(errs.CodePLTValidationFailed, "路径参数 user_id 必须是正整数：%q", raw).
			WithFields(errs.FieldError{Field: "user_id", Message: "必须是正整数"})
	}
	return id, nil
}

func (h *WriteHandler) handleGrantPackage(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	userID, err := adminPathUserID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body grantBody
	if err := httpx.DecodeJSON(w, r, &body, 32<<10); err != nil {
		h.writeError(w, r, err)
		return
	}
	in := GrantInput{SKUID: body.SKUID, Count: body.Count, Reason: body.Reason}
	if body.ExpiresAt != nil {
		t, perr := parseRFC3339Ptr(*body.ExpiresAt, "expires_at")
		if perr != nil {
			h.writeError(w, r, perr)
			return
		}
		in.ExpiresAt = t
	}
	pack, err := h.svc.GrantPackage(r.Context(), userID, in)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.Created(w,
		"/api/v1/admin/sms/accounts/"+smsFormatID(userID)+"/package_grants/"+smsFormatID(pack.ID),
		newPackageDTO(pack))
}

// ─────────────────────────────────────────────────────────────
// 账户调整
// ─────────────────────────────────────────────────────────────

// accountUpdateBody 是契约 `adminUpdateSmsAccount` 的 JSON 形状。
type accountUpdateBody struct {
	PaygEnabled          *bool   `json:"payg_enabled"`
	BillingStatus        *string `json:"billing_status"`
	PricePerMessageCents *int64  `json:"price_per_message_cents"`
	PreferredChannelID   *string `json:"preferred_channel_id"`
	Reason               string  `json:"reason"`
}

func (h *WriteHandler) handleUpdateAccount(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	userID, err := adminPathUserID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body accountUpdateBody
	if err := httpx.DecodeJSON(w, r, &body, 32<<10); err != nil {
		h.writeError(w, r, err)
		return
	}
	in := AccountUpdateInput{
		PaygEnabled:          body.PaygEnabled,
		BillingStatus:        body.BillingStatus,
		PricePerMessageCents: body.PricePerMessageCents,
		Reason:               body.Reason,
	}
	if body.PreferredChannelID != nil {
		id, perr := smsPositiveUint64(*body.PreferredChannelID, "preferred_channel_id")
		if perr != nil {
			h.writeError(w, r, perr)
			return
		}
		in.PreferredChannelID = &id
	}
	if err := h.svc.UpdateAccount(r.Context(), userID, in); err != nil {
		h.writeError(w, r, err)
		return
	}
	// 契约要求回 `AdminSmsAccount`：本批用只读服务的 GetAccount 回读。
	// 为避免写 handler 依赖只读服务，这里返回最小确认体（见 coordinatorTodo：
	// 协调者可把 AdminReadService.GetAccount 注入后替换为完整回读）。
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"user_id": smsFormatID(userID),
	})
}

// ─────────────────────────────────────────────────────────────
// 设置
// ─────────────────────────────────────────────────────────────

// antiAbuseBody 是契约 `SmsAntiAbuseSettings` 的 JSON 形状（**同时用于请求与响应**）。
//
// 三个可空列表/开关用指针：请求里 `nil` = 没传（PATCH 语义「保持原值」），
// 响应里 `nil` = 本实例不支持该字段（`per_signature_hourly_limit`，省略）。
type antiAbuseBody struct {
	Enabled                    *bool     `json:"enabled,omitempty"`
	PerPhoneDailyLimit         *int64    `json:"per_phone_daily_limit,omitempty"`
	PerPhoneMinIntervalSeconds *int64    `json:"per_phone_min_interval_seconds,omitempty"`
	PerSignatureHourlyLimit    *int64    `json:"per_signature_hourly_limit,omitempty"`
	Blocklist                  *[]string `json:"blocklist,omitempty"`
	// Source 是响应里的附加字段（platform / tenant）；请求里出现即 422
	// （`DecodeJSON` 开启 DisallowUnknownFields，非指针时会被静默接受——
	// 这里用字段显式拒绝，错误信息才说得清「这是只读字段」）。
	Source *string `json:"source,omitempty"`
}

// newAntiAbuseDTO 把领域设置映射为响应。
//
// # 脱敏（硬规则）
//
// `blocklist` 回显经 `MaskPhone`：完整号码属 PII，响应里一律不出现。
// 代价：前端不能把 GET 结果原地回填到 PATCH（掩码不是号码）。
//
// # per_signature_hourly_limit
//
// 恒省略（nil + omitempty）：`sms_accounts` 没有该列，返回一个假值会让
// 前端以为能改。
func newAntiAbuseDTO(s *AntiAbuseSettings) antiAbuseBody {
	blocklist := []string{}
	if s.Blocklist != nil {
		blocklist = maskBlocklist(*s.Blocklist)
	}
	enabled := false
	if s.Enabled != nil {
		enabled = *s.Enabled
	}
	source := s.Source
	if source == "" {
		source = SettingSourcePlatform
	}
	return antiAbuseBody{
		Enabled:                    &enabled,
		PerPhoneDailyLimit:         s.PerPhoneDailyLimit,
		PerPhoneMinIntervalSeconds: s.PerPhoneMinIntervalSeconds,
		PerSignatureHourlyLimit:    s.PerSignatureHourlyLimit,
		Blocklist:                  &blocklist,
		Source:                     &source,
	}
}

// toInput 把 JSON 形状转成领域输入（保留「没传」与「传空」的区别）。
func (b antiAbuseBody) toInput() (AntiAbuseSettings, error) {
	if b.Source != nil {
		return AntiAbuseSettings{}, errs.New(
			errs.CodePLTValidationFailed, "source 是只读字段，请求里不接受").
			WithFields(errs.FieldError{Field: "source", Message: "只读字段"})
	}
	return AntiAbuseSettings{
		Enabled:                    b.Enabled,
		PerPhoneDailyLimit:         b.PerPhoneDailyLimit,
		PerPhoneMinIntervalSeconds: b.PerPhoneMinIntervalSeconds,
		PerSignatureHourlyLimit:    b.PerSignatureHourlyLimit,
		Blocklist:                  b.Blocklist,
	}, nil
}

func (h *WriteHandler) handleGetAntiAbuse(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	settings, err := h.svc.GetAntiAbuseSettings(r.Context(), userID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAntiAbuseDTO(settings))
}

func (h *WriteHandler) handleUpdateAntiAbuse(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	var body antiAbuseBody
	if err := httpx.DecodeJSON(w, r, &body, 64<<10); err != nil {
		h.writeError(w, r, err)
		return
	}
	in, err := body.toInput()
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	settings, err := h.svc.UpdateAntiAbuseSettings(r.Context(), userID, in)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAntiAbuseDTO(settings))
}

// smartCheckBody 是契约 `SmsSmartCheckSettings` 的 JSON 形状（请求与响应同形）。
type smartCheckBody struct {
	Enabled                 *bool     `json:"enabled,omitempty"`
	DailyFailureRatePercent *int64    `json:"daily_failure_rate_percent,omitempty"`
	DailyVolumeSpikePercent *int64    `json:"daily_volume_spike_percent,omitempty"`
	NotifyEmails            *[]string `json:"notify_emails,omitempty"`
	// Source 同上：只读，请求里出现即 422。
	Source *string `json:"source,omitempty"`
}

// newSmartCheckDTO 把领域设置映射为响应。
//
// `notify_emails` 经 `maskEmail` 脱敏：完整邮箱属 PII（与 admin 写端点
// 「响应不含 @」的检查同一口径：脱敏后本地部分只剩首字符）。
func newSmartCheckDTO(s *SmartCheckSettings) smartCheckBody {
	emails := []string{}
	if s.NotifyEmails != nil {
		emails = maskEmails(*s.NotifyEmails)
	}
	enabled := false
	if s.Enabled != nil {
		enabled = *s.Enabled
	}
	source := s.Source
	if source == "" {
		source = SettingSourcePlatform
	}
	return smartCheckBody{
		Enabled:                 &enabled,
		DailyFailureRatePercent: s.DailyFailureRatePercent,
		DailyVolumeSpikePercent: s.DailyVolumeSpikePercent,
		NotifyEmails:            &emails,
		Source:                  &source,
	}
}

// toInput 把 JSON 形状转成领域输入。
func (b smartCheckBody) toInput() (SmartCheckSettings, error) {
	if b.Source != nil {
		return SmartCheckSettings{}, errs.New(
			errs.CodePLTValidationFailed, "source 是只读字段，请求里不接受").
			WithFields(errs.FieldError{Field: "source", Message: "只读字段"})
	}
	return SmartCheckSettings{
		Enabled:                 b.Enabled,
		DailyFailureRatePercent: b.DailyFailureRatePercent,
		DailyVolumeSpikePercent: b.DailyVolumeSpikePercent,
		NotifyEmails:            b.NotifyEmails,
	}, nil
}

func (h *WriteHandler) handleGetSmartCheck(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	settings, err := h.svc.GetSmartCheckSettings(r.Context(), userID)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newSmartCheckDTO(settings))
}

func (h *WriteHandler) handleUpdateSmartCheck(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}
	var body smartCheckBody
	if err := httpx.DecodeJSON(w, r, &body, 64<<10); err != nil {
		h.writeError(w, r, err)
		return
	}
	in, err := body.toInput()
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	settings, err := h.svc.UpdateSmartCheckSettings(r.Context(), userID, in)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newSmartCheckDTO(settings))
}

// ─────────────────────────────────────────────────────────────
// 定价
// ─────────────────────────────────────────────────────────────

// pricingBody 是契约 `SmsPricing` 的写入形状。
type pricingBody struct {
	DefaultPriceCents *int64 `json:"default_price_cents"`
	Rules             []struct {
		Category   string `json:"category"`
		PriceCents int64  `json:"price_cents"`
	} `json:"rules"`
	ObservationDays *int64 `json:"observation_days"`
}

func (h *WriteHandler) handleUpdatePricing(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requireAdmin(w, r); !ok {
		return
	}
	var body pricingBody
	if err := httpx.DecodeJSON(w, r, &body, 64<<10); err != nil {
		h.writeError(w, r, err)
		return
	}
	in := PricingUpdateInput{
		DefaultPriceCents: body.DefaultPriceCents,
		ObservationDays:   body.ObservationDays,
		HasRules:          len(body.Rules) > 0,
	}
	if err := h.svc.UpdatePricing(r.Context(), in); err != nil {
		h.writeError(w, r, err)
		return
	}
	// 契约要求回 `SmsPricing`：本批只回刚写入的字段，完整回读需
	// `AdminReadService.Pricing`（见 coordinatorTodo）。
	out := map[string]any{
		"rules": []any{},
	}
	if in.DefaultPriceCents != nil {
		out["default_price_cents"] = *in.DefaultPriceCents
	}
	if in.ObservationDays != nil {
		out["observation_days"] = *in.ObservationDays
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}
