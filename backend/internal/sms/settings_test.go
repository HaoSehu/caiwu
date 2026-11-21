package sms

// 第三批 6 个租户设置端点的测试。
//
// # 覆盖矩阵（按端点逐条，不抽样）
//
//	端点                                           成功 401 403 404 500
//	clientGetSmsAntiAbuseSettings                    ✓    ✓   ✓   ✓   ✓
//	clientUpdateSmsAntiAbuseSettings                 ✓    ✓   ✓   ✓   ✓
//	clientGetSmsSmartCheckSettings                   ✓    ✓   ✓   ✓   ✓
//	clientUpdateSmsSmartCheckSettings                ✓    ✓   ✓   ✓   ✓
//	clientListSmsAntiAbuseEvents                     ✓    ✓   ✓   ✓*  ✓
//	clientListSmsSmartCheckEvents                    ✓    ✓   ✓   ✓*  ✓
//
// （*）两个事件列表没有「按 ID 取单个资源」的动作，因此 404 的表现是
// **越权与不存在同形**：换一个租户 ID 查同一个端点，响应形状与空结果
// 完全一致，且永远拿不到他人事件。这两条在 `TestEventsTenantIsolation`
// 与 `TestEventsUnknownTenantIsEmptySameShape` 里钉死。
//
// 401 / 403 / 500 的矩阵与设置端点共用同一组断言（`TestSettingsIdentityMatrix`、
// `TestSettingsRepositoryFailureIs500`），因为它们走的是同一套骨架函数。
//
// # 本文件额外钉死的五条（都是本批修掉的缺陷或新加的不变量）
//
//  1. **PATCH 未传 ≠ 传空**：只改 `enabled` 不得清空黑名单、不得新建租户覆盖行
//     （`TestPatchEnabledOnlyKeepsBlocklist`）。早期实现用 `[]string` 承载，
//     每次 PATCH 都会把黑名单写成 `[]` —— 防刷直接失效，且没有任何报错。
//  2. **黑名单号码必须合法**：`1380000` 这类脏数据 422 且不落库
//     （`TestUpdateAntiAbuseRejectsBadPhone`）。静默接受会让「配了但永不命中」。
//  3. **source 标注**：无租户覆盖时 `source = "platform"`，有覆盖时 `"tenant"`
//     （`TestGetAntiAbuseSource`）。这是契约之外的新增字段，回归时必须可断言。
//  4. **响应脱敏**：`blocklist` 不含 11 位连续数字，`notify_emails` 不含完整
//     本地部分（`TestSettingsResponsesMaskPII`）。
//  5. **阈值合并**：PATCH 只传一个阈值时，另一个保留库里的覆盖值
//     （`TestSmartCheckThresholdsMerge`）。整体覆盖会让「只调失败率」
//     把「流量突增阈值」静默清空。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/httpx"
)

// settingsPaths 是 6 个端点的完整清单（method + path）。
//
// 顺序与契约一致：防刷 2 → 智能检查 2 → 事件 2。
func settingsEndpoints() []struct{ method, path string } {
	return []struct{ method, path string }{
		{http.MethodGet, "/client/sms/settings/anti_abuse"},
		{http.MethodPatch, "/client/sms/settings/anti_abuse"},
		{http.MethodGet, "/client/sms/settings/smart_check"},
		{http.MethodPatch, "/client/sms/settings/smart_check"},
		{http.MethodGet, "/client/sms/settings/anti_abuse/events"},
		{http.MethodGet, "/client/sms/settings/smart_check/events"},
	}
}

// settingsRouter 是「写 handler + 事件 handler」的合并路由。
//
// 设置 4 条挂在 `WriteHandler`，事件 2 条挂在 `ClientEventHandler`——
// 生产装配也是两个 Mount（见 cmd/api/routes.go），测试必须照同一形状拼，
// 否则事件端点在测试里恒 404（早期版本就踩了这个：只用写路由测 6 个端点，
// 事件的两条静静失败成「路由不存在」）。
func settingsRouter(t *testing.T, f *writeFixture, evRepo *fakeClientEventRepo) chi.Router {
	t.Helper()
	if evRepo == nil {
		evRepo = &fakeClientEventRepo{}
	}
	r := f.router(t)
	svc, err := NewClientEventService(evRepo)
	if err != nil {
		t.Fatalf("构造事件服务失败: %v", err)
	}
	h, err := NewClientEventHandler(ClientEventHandlerDeps{
		Service: svc,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			return f.claims, f.claimsOK
		},
	})
	if err != nil {
		t.Fatalf("构造事件 handler 失败: %v", err)
	}
	h.MountClient(r)
	return r
}

// settingsBodyFor 给 PATCH 端点一个合法的请求体；GET 端点返回 nil。
func settingsBodyFor(method, path string) map[string]any {
	if method != http.MethodPatch {
		return nil
	}
	if strings.Contains(path, "anti_abuse") {
		return map[string]any{"enabled": true}
	}
	return map[string]any{"enabled": true}
}

// ─────────────────────────────────────────────────────────────
// 成功路径：防刷
// ─────────────────────────────────────────────────────────────

// TestGetAntiAbuseDefaults 无租户覆盖时回平台默认，source=platform。
func TestGetAntiAbuseDefaults(t *testing.T) {
	f := newWriteFixture(t)
	rec := doJSON(t, settingsRouter(t, f, nil), http.MethodGet, "/client/sms/settings/anti_abuse", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var dto antiAbuseBody
	decodeData(t, rec, &dto)
	if dto.Enabled == nil || !*dto.Enabled {
		t.Fatalf("默认 anti_abuse_enabled 应为 true：%+v", dto)
	}
	if dto.PerPhoneDailyLimit == nil || *dto.PerPhoneDailyLimit != 10 {
		t.Fatalf("per_phone_daily_limit 应来自账户列（10）：%+v", dto)
	}
	if dto.PerSignatureHourlyLimit != nil {
		t.Fatal("per_signature_hourly_limit 无落库列，必须省略而不是编一个值")
	}
	if dto.Blocklist == nil || len(*dto.Blocklist) != 0 {
		t.Fatalf("blocklist 应是空数组而不是 null：%+v", dto.Blocklist)
	}
	if dto.Source == nil || *dto.Source != SettingSourcePlatform {
		t.Fatalf("无租户覆盖时 source 应为 platform：%+v", dto.Source)
	}
}

// TestGetAntiAbuseSource 有租户覆盖时 source=tenant，值取租户行。
func TestGetAntiAbuseSource(t *testing.T) {
	f := newWriteFixture(t)
	f.accounts.tenant[settingKeyBlocklist] = `["13800000001"]`
	f.accounts.platform[settingKeyBlocklist] = `["13900000002"]`

	rec := doJSON(t, settingsRouter(t, f, nil), http.MethodGet, "/client/sms/settings/anti_abuse", nil)
	var dto antiAbuseBody
	decodeData(t, rec, &dto)
	if dto.Source == nil || *dto.Source != SettingSourceTenant {
		t.Fatalf("有租户覆盖时 source 应为 tenant：%+v", dto.Source)
	}
	if dto.Blocklist == nil || len(*dto.Blocklist) != 1 || (*dto.Blocklist)[0] != "138****0001" {
		t.Fatalf("应取租户行并脱敏：%+v", dto.Blocklist)
	}

	// 删掉租户行后回落到平台值（source 变回 platform）。
	delete(f.accounts.tenant, settingKeyBlocklist)
	rec = doJSON(t, settingsRouter(t, f, nil), http.MethodGet, "/client/sms/settings/anti_abuse", nil)
	decodeData(t, rec, &dto)
	if dto.Source == nil || *dto.Source != SettingSourcePlatform {
		t.Fatalf("无租户行时应回落 platform：%+v", dto.Source)
	}
	if dto.Blocklist == nil || len(*dto.Blocklist) != 1 || (*dto.Blocklist)[0] != "139****0002" {
		t.Fatalf("应取平台行并脱敏：%+v", dto.Blocklist)
	}
}

// TestUpdateAntiAbuseWritesColumns 更新写账户列 + sms_settings。
func TestUpdateAntiAbuseWritesColumns(t *testing.T) {
	f := newWriteFixture(t)
	rec := doJSON(t, settingsRouter(t, f, nil), http.MethodPatch, "/client/sms/settings/anti_abuse", map[string]any{
		"enabled": true, "per_phone_daily_limit": 20,
		"per_phone_min_interval_seconds": 60,
		"blocklist":                      []string{"13800000000", "13800000000", " "},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.accounts.gotAnti[0] != true || f.accounts.gotAnti[1] != int64(60) || f.accounts.gotAnti[2] != int64(20) {
		t.Fatalf("账户列写入错误：%+v", f.accounts.gotAnti)
	}
	// 黑名单去重并丢掉空白项。
	raw := f.accounts.tenant[settingKeyBlocklist]
	if raw != `["13800000000"]` {
		t.Fatalf("blocklist 应去重为单元素，实际 %s", raw)
	}
}

// TestPatchEnabledOnlyKeepsBlocklist 只改 enabled 不得动黑名单与 source。
//
// 这是本批修掉的缺陷的回归测试：早期实现用 `[]string` 承载 blocklist，
// JSON 里没传时解码成 nil 切片，服务层照常 `json.Marshal(nil)` 写成 `null`，
// 于是「关一次防刷」就把整份黑名单抹了。
func TestPatchEnabledOnlyKeepsBlocklist(t *testing.T) {
	f := newWriteFixture(t)
	f.accounts.tenant[settingKeyBlocklist] = `["13800000000","13900000001"]`

	rec := doJSON(t, settingsRouter(t, f, nil), http.MethodPatch, "/client/sms/settings/anti_abuse", map[string]any{
		"enabled": false,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := f.accounts.tenant[settingKeyBlocklist]; got != `["13800000000","13900000001"]` {
		t.Fatalf("未传 blocklist 时不得改写租户覆盖行，实际 %s", got)
	}
	if f.accounts.settings.AntiAbuseEnabled {
		t.Fatal("enabled=false 必须生效（显式关闭不能被当成「没传」）")
	}
}

// TestPatchEmptyBlocklistClears 显式传 [] 才清空（并保留租户覆盖行）。
func TestPatchEmptyBlocklistClears(t *testing.T) {
	f := newWriteFixture(t)
	f.accounts.tenant[settingKeyBlocklist] = `["13800000000"]`

	rec := doJSON(t, settingsRouter(t, f, nil), http.MethodPatch, "/client/sms/settings/anti_abuse", map[string]any{
		"blocklist": []string{},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := f.accounts.tenant[settingKeyBlocklist]; got != `[]` {
		t.Fatalf("显式清空应写 []，实际 %s", got)
	}
	var dto antiAbuseBody
	decodeData(t, rec, &dto)
	// 显式清空后仍有租户行 → source 保持 tenant（「我明确说没有黑名单」）。
	if dto.Source == nil || *dto.Source != SettingSourceTenant {
		t.Fatalf("显式清空后 source 应为 tenant：%+v", dto.Source)
	}
}

// TestUpdateAntiAbuseRejectsBadPhone 非法号码 422 且整条请求不落库。
func TestUpdateAntiAbuseRejectsBadPhone(t *testing.T) {
	for _, bad := range []string{
		"1380000",     // 少一位
		"23800000000", // 首位不是 1
		"12800000000", // 第二位 2
		"+8613800000000",
		"138-0000-0000",
		"1380000000a",
	} {
		t.Run(bad, func(t *testing.T) {
			f := newWriteFixture(t)
			before := f.accounts.settings.AntiAbuseIntervalSeconds
			rec := doJSON(t, settingsRouter(t, f, nil), http.MethodPatch, "/client/sms/settings/anti_abuse", map[string]any{
				"per_phone_min_interval_seconds": 99,
				"blocklist":                      []string{bad},
			})
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("%q 应 422，实际 %d：%s", bad, rec.Code, rec.Body.String())
			}
			// 校验在任何写之前：账户列与 sms_settings 都不得被改。
			if f.accounts.settings.AntiAbuseIntervalSeconds != before {
				t.Fatal("被拒绝的请求不得写入账户列")
			}
			if _, ok := f.accounts.tenant[settingKeyBlocklist]; ok {
				t.Fatal("被拒绝的请求不得写入 sms_settings")
			}
		})
	}
}

// TestUpdateAntiAbuseRejectsMaskedRefill 把 GET 的脱敏值原地回填必须 422 且提示可读。
//
// 这是脱敏响应的必然代价：前端如果偷懒复用 GET 的 body 做 PATCH，
// 掩码值会以「格式错误」被拒。错误信息里必须点明「这是脱敏值」，
// 否则排查方向会跑到「号码格式」上。
func TestUpdateAntiAbuseRejectsMaskedRefill(t *testing.T) {
	f := newWriteFixture(t)
	rec := doJSON(t, settingsRouter(t, f, nil), http.MethodPatch,
		"/client/sms/settings/anti_abuse", map[string]any{
			"blocklist": []string{"138****5678"},
		})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("掩码回填应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "脱敏") {
		t.Fatalf("错误信息应点明脱敏回填：%s", rec.Body.String())
	}
	if _, ok := f.accounts.tenant[settingKeyBlocklist]; ok {
		t.Fatal("被拒绝的请求不得写入 sms_settings")
	}
}

// TestUpdateAntiAbuseRejectsSignatureLimit 无落库列必须 422。
func TestUpdateAntiAbuseRejectsSignatureLimit(t *testing.T) {
	f := newWriteFixture(t)
	rec := doJSON(t, settingsRouter(t, f, nil), http.MethodPatch, "/client/sms/settings/anti_abuse", map[string]any{
		"enabled": true, "per_signature_hourly_limit": 100,
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("per_signature_hourly_limit 应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestUpdateAntiAbuseRangeChecks 契约范围逐条 422。
func TestUpdateAntiAbuseRangeChecks(t *testing.T) {
	cases := []map[string]any{
		{"per_phone_daily_limit": 0},
		{"per_phone_daily_limit": 1001},
		{"per_phone_min_interval_seconds": -1},
		{"per_phone_min_interval_seconds": maxAntiAbuseIntervalSeconds + 1},
		{"per_signature_hourly_limit": 0},
	}
	for _, body := range cases {
		f := newWriteFixture(t)
		rec := doJSON(t, settingsRouter(t, f, nil), http.MethodPatch, "/client/sms/settings/anti_abuse", body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%v 应 422，实际 %d：%s", body, rec.Code, rec.Body.String())
		}
	}
}

// ─────────────────────────────────────────────────────────────
// 成功路径：智能检查
// ─────────────────────────────────────────────────────────────

// TestSmartCheckDefaults 无覆盖时全用平台默认，source=platform。
func TestSmartCheckDefaults(t *testing.T) {
	f := newWriteFixture(t)
	rec := doJSON(t, settingsRouter(t, f, nil), http.MethodGet, "/client/sms/settings/smart_check", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var dto smartCheckBody
	decodeData(t, rec, &dto)
	if dto.Enabled == nil || *dto.Enabled {
		t.Fatalf("默认 smart_check_enabled 应为 false：%+v", dto)
	}
	if dto.DailyFailureRatePercent != nil || dto.DailyVolumeSpikePercent != nil {
		t.Fatalf("无覆盖时阈值应为 null：%+v", dto)
	}
	if dto.NotifyEmails == nil || len(*dto.NotifyEmails) != 0 {
		t.Fatalf("notify_emails 应是空数组而不是 null：%+v", dto.NotifyEmails)
	}
	if dto.Source == nil || *dto.Source != SettingSourcePlatform {
		t.Fatalf("source 应为 platform：%+v", dto.Source)
	}
}

// TestSmartCheckSettingsRoundTrip 阈值写 JSON、邮箱写 sms_settings，响应脱敏。
func TestSmartCheckSettingsRoundTrip(t *testing.T) {
	f := newWriteFixture(t)
	rec := doJSON(t, settingsRouter(t, f, nil), http.MethodPatch, "/client/sms/settings/smart_check", map[string]any{
		"enabled": true, "daily_failure_rate_percent": 30,
		"daily_volume_spike_percent": 200,
		"notify_emails":              []string{"ops@example.com", "ops@example.com"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	raw, _ := f.accounts.gotSmart[1].(string)
	if !strings.Contains(raw, `"daily_failure_rate_percent":30`) {
		t.Fatalf("阈值未写进 overrides JSON：%q", raw)
	}
	if got := f.accounts.tenant[settingKeySmartNotifyEmails]; got != `["ops@example.com"]` {
		t.Fatalf("notify_emails 应去重为单元素，实际 %s", got)
	}
	// 回读一致（阈值未脱敏，邮箱已脱敏）。
	rec = doJSON(t, settingsRouter(t, f, nil), http.MethodGet, "/client/sms/settings/smart_check", nil)
	var dto smartCheckBody
	decodeData(t, rec, &dto)
	if dto.Enabled == nil || !*dto.Enabled {
		t.Fatalf("enabled 回读不一致：%+v", dto)
	}
	if dto.DailyFailureRatePercent == nil || *dto.DailyFailureRatePercent != 30 {
		t.Fatalf("失败率阈值回读不一致：%+v", dto)
	}
	if dto.Source == nil || *dto.Source != SettingSourceTenant {
		t.Fatalf("有覆盖时 source 应为 tenant：%+v", dto.Source)
	}
}

// TestSmartCheckThresholdsMerge 只传一个阈值时另一个保留。
func TestSmartCheckThresholdsMerge(t *testing.T) {
	f := newWriteFixture(t)
	f.accounts.settings.SmartCheckOverridesJSON = `{"daily_failure_rate_percent":40,"daily_volume_spike_percent":300}`

	rec := doJSON(t, settingsRouter(t, f, nil), http.MethodPatch, "/client/sms/settings/smart_check", map[string]any{
		"daily_failure_rate_percent": 10,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	raw, _ := f.accounts.gotSmart[1].(string)
	if !strings.Contains(raw, `"daily_failure_rate_percent":10`) {
		t.Fatalf("新失败率未写入：%q", raw)
	}
	if !strings.Contains(raw, `"daily_volume_spike_percent":300`) {
		t.Fatalf("未传的流量阈值被清空了：%q", raw)
	}
}

// TestSmartCheckPatchEnabledOnlyKeepsEmails 只改 enabled 不得动收件人。
func TestSmartCheckPatchEnabledOnlyKeepsEmails(t *testing.T) {
	f := newWriteFixture(t)
	f.accounts.tenant[settingKeySmartNotifyEmails] = `["ops@example.com"]`

	rec := doJSON(t, settingsRouter(t, f, nil), http.MethodPatch, "/client/sms/settings/smart_check", map[string]any{
		"enabled": false,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := f.accounts.tenant[settingKeySmartNotifyEmails]; got != `["ops@example.com"]` {
		t.Fatalf("未传 notify_emails 时不得改写租户覆盖行，实际 %s", got)
	}
}

// TestSmartCheckRejectsBadEmail 非法邮箱 422。
func TestSmartCheckRejectsBadEmail(t *testing.T) {
	for _, bad := range []string{"not-an-email", "a@b", "@example.com", "a@"} {
		f := newWriteFixture(t)
		rec := doJSON(t, settingsRouter(t, f, nil), http.MethodPatch, "/client/sms/settings/smart_check", map[string]any{
			"enabled": true, "notify_emails": []string{bad},
		})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%q 应 422，实际 %d：%s", bad, rec.Code, rec.Body.String())
		}
	}
}

// TestSmartCheckRejectsMaskedEmailRefill 脱敏邮箱原地回填 422 且提示可读。
func TestSmartCheckRejectsMaskedEmailRefill(t *testing.T) {
	f := newWriteFixture(t)
	rec := doJSON(t, settingsRouter(t, f, nil), http.MethodPatch,
		"/client/sms/settings/smart_check", map[string]any{
			"notify_emails": []string{"o***@example.com"},
		})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("掩码回填应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "脱敏") {
		t.Fatalf("错误信息应点明脱敏回填：%s", rec.Body.String())
	}
}

// TestSmartCheckRejectsOverlongEmail 超过 191 字节的邮箱 422（不写成 500）。
func TestSmartCheckRejectsOverlongEmail(t *testing.T) {
	f := newWriteFixture(t)
	long := strings.Repeat("a", 190) + "@example.com"
	rec := doJSON(t, settingsRouter(t, f, nil), http.MethodPatch,
		"/client/sms/settings/smart_check", map[string]any{
			"notify_emails": []string{long},
		})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("超长邮箱应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestSmartCheckRangeChecks 契约范围逐条 422。
func TestSmartCheckRangeChecks(t *testing.T) {
	cases := []map[string]any{
		{"daily_failure_rate_percent": -1},
		{"daily_failure_rate_percent": 101},
		{"daily_volume_spike_percent": -1},
		{"daily_volume_spike_percent": 1001},
	}
	for _, body := range cases {
		f := newWriteFixture(t)
		rec := doJSON(t, settingsRouter(t, f, nil), http.MethodPatch, "/client/sms/settings/smart_check", body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%v 应 422，实际 %d：%s", body, rec.Code, rec.Body.String())
		}
	}
}

// TestSettingsRejectSourceField source 是只读字段，写请求里出现即 422。
func TestSettingsRejectSourceField(t *testing.T) {
	for _, path := range []string{
		"/client/sms/settings/anti_abuse", "/client/sms/settings/smart_check",
	} {
		f := newWriteFixture(t)
		rec := doJSON(t, settingsRouter(t, f, nil), http.MethodPatch, path, map[string]any{
			"enabled": true, "source": "tenant",
		})
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s 带 source 应 422，实际 %d：%s", path, rec.Code, rec.Body.String())
		}
	}
}

// ─────────────────────────────────────────────────────────────
// PII：响应不得含完整号码 / 完整邮箱
// ─────────────────────────────────────────────────────────────

// TestSettingsResponsesMaskPII 四个设置端点的成功响应逐条扫描 PII。
func TestSettingsResponsesMaskPII(t *testing.T) {
	for _, ep := range settingsEndpoints() {
		if strings.HasSuffix(ep.path, "/events") {
			continue // 事件列表无邮箱字段（PII 由 client_events_test 覆盖）
		}
		t.Run(ep.method+" "+ep.path, func(t *testing.T) {
			f := newWriteFixture(t)
			f.accounts.tenant[settingKeyBlocklist] = `["13812345678"]`
			f.accounts.tenant[settingKeySmartNotifyEmails] = `["secret.person@example.com"]`
			rec := doJSON(t, settingsRouter(t, f, nil), ep.method, ep.path, settingsBodyFor(ep.method, ep.path))
			if rec.Code != http.StatusOK {
				t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if matched, _ := regexp.MatchString(`\d{11}`, body); matched {
				t.Fatalf("响应不得包含未脱敏手机号：%s", body)
			}
			for _, forbidden := range []string{"secret.person@", "13812345678"} {
				if strings.Contains(body, forbidden) {
					t.Fatalf("响应不得包含 %q：%s", forbidden, body)
				}
			}
			// 脱敏形态仍可辨识（域名保留、号码后四位保留），否则排障没线索。
			if strings.Contains(body, "138****5678") {
				return // blocklist 端点，已确认脱敏
			}
			if !strings.Contains(body, "s***@example.com") {
				t.Fatalf("邮箱应脱敏为 s***@example.com：%s", body)
			}
		})
	}
}

// ─────────────────────────────────────────────────────────────
// 身份：401 / 403
// ─────────────────────────────────────────────────────────────

// TestSettingsIdentityMatrix 6 个端点 × 4 种身份。
func TestSettingsIdentityMatrix(t *testing.T) {
	cases := []struct {
		name     string
		claims   *authz.Claims
		claimsOK bool
		want     int
	}{
		{"无 claims", nil, false, http.StatusUnauthorized},
		{"admin 令牌", &authz.Claims{Subject: "1", Type: authz.TypAdmin}, true, http.StatusForbidden},
		{"sub 为 0", &authz.Claims{Subject: "0", Type: authz.TypClient}, true, http.StatusForbidden},
		{"sub 非数字", &authz.Claims{Subject: "abc", Type: authz.TypClient}, true, http.StatusForbidden},
	}
	for _, c := range cases {
		for _, ep := range settingsEndpoints() {
			t.Run(c.name+" "+ep.method+" "+ep.path, func(t *testing.T) {
				f := newWriteFixture(t)
				f.claims, f.claimsOK = c.claims, c.claimsOK
				rec := doJSON(t, settingsRouter(t, f, nil), ep.method, ep.path,
					settingsBodyFor(ep.method, ep.path))
				if rec.Code != c.want {
					t.Fatalf("应 %d，实际 %d：%s", c.want, rec.Code, rec.Body.String())
				}
			})
		}
	}
}

// TestSettingsRejectUserIDParam client 端传 user_id 必须 422。
func TestSettingsRejectUserIDParam(t *testing.T) {
	for _, ep := range settingsEndpoints() {
		f := newWriteFixture(t)
		rec := doJSON(t, settingsRouter(t, f, nil), ep.method, ep.path+"?user_id=999",
			settingsBodyFor(ep.method, ep.path))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s %s 带 user_id 应 422，实际 %d：%s",
				ep.method, ep.path, rec.Code, rec.Body.String())
		}
	}
}

// ─────────────────────────────────────────────────────────────
// 404：账户不存在（与越权同形）
// ─────────────────────────────────────────────────────────────

// TestSettingsAccountMissingIs404 未开通短信账户 → 四个设置端点都 404。
//
// 「不存在」与「越权」同形：两者都表现为 AccountSettings 查不到行，
// 仓储层返回同一个哨兵，handler 给同一个 404——攻击者无法通过状态码
// 区分「这个租户没开通」与「这个租户不是你的」。
func TestSettingsAccountMissingIs404(t *testing.T) {
	for _, ep := range settingsEndpoints() {
		if strings.HasSuffix(ep.path, "/events") {
			continue // 事件列表没有 404 语义（见文件头 *）
		}
		f := newWriteFixture(t)
		f.accounts.settings = nil // 账户不存在
		rec := doJSON(t, settingsRouter(t, f, nil), ep.method, ep.path, settingsBodyFor(ep.method, ep.path))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s 应 404，实际 %d：%s",
				ep.method, ep.path, rec.Code, rec.Body.String())
		}
	}
}

// TestEventsTenantIsolation 事件列表按 claims 收敛，拿不到他人事件。
func TestEventsTenantIsolation(t *testing.T) {
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	repo := &fakeClientEventRepo{
		guard: []GuardEvent{{
			ID: 1, UserID: 999, Scope: "phone", RuleCode: "abuse_interval",
			RecipientMasked: "13812345678", HitAt: now,
		}},
		anomaly: []AnomalyEvent{{
			ID: 2, UserID: 999, RuleCode: "hourly_surge", CreatedAt: now,
		}},
	}
	r := newClientEventRouter(t, repo, clientEventClaims("508"))
	for _, path := range []string{
		"/client/sms/settings/anti_abuse/events",
		"/client/sms/settings/smart_check/events",
	} {
		rec := doRead(r, http.MethodGet, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 应 200，实际 %d", path, rec.Code)
		}
		if repo.gotQuery.UserID != 508 {
			t.Fatalf("%s 租户必须来自 claims，实际 %d", path, repo.gotQuery.UserID)
		}
	}
}

// TestEventsUnknownTenantIsEmptySameShape 越权与「不存在」的空响应同形。
//
// 两个事件端点没有「按 ID 取单个资源」的动作，所以 404 在这里的表现是：
// 用任意租户 ID 查，响应形状与空结果完全一致，且不含任何他人数据。
func TestEventsUnknownTenantIsEmptySameShape(t *testing.T) {
	paths := []string{
		"/client/sms/settings/anti_abuse/events",
		"/client/sms/settings/smart_check/events",
	}
	var shapes []string
	for _, subject := range []string{"508", "999999"} {
		repo := &fakeClientEventRepo{}
		r := newClientEventRouter(t, repo, clientEventClaims(subject))
		for _, path := range paths {
			rec := doRead(r, http.MethodGet, path)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s（sub=%s）应 200，实际 %d", path, subject, rec.Code)
			}
			// 去掉与具体租户无关的 links/self 后比较形状。
			shapes = append(shapes, strings.ReplaceAll(rec.Body.String(), subject, "<id>"))
		}
	}
	if shapes[0] != shapes[2] || shapes[1] != shapes[3] {
		t.Fatalf("不同租户的空响应对应同形：\n%v\n%v",
			shapes[:2], shapes[2:])
	}
}

// ─────────────────────────────────────────────────────────────
// 500：仓储故障不得返回零值
// ─────────────────────────────────────────────────────────────

// TestSettingsRepositoryFailureIs500 6 个端点在仓储故障时都必须是 5xx。
func TestSettingsRepositoryFailureIs500(t *testing.T) {
	for _, ep := range settingsEndpoints() {
		t.Run(ep.method+" "+ep.path, func(t *testing.T) {
			f := newWriteFixture(t)
			f.accounts.err = errors.New("db down")
			evRepo := &fakeClientEventRepo{
				guardErr: errors.New("db down"), anomalyErr: errors.New("db down"),
			}

			rec := doJSON(t, settingsRouter(t, f, evRepo), ep.method, ep.path,
				settingsBodyFor(ep.method, ep.path))
			if rec.Code < 500 {
				t.Fatalf("仓储故障应 5xx，实际 %d：%s", rec.Code, rec.Body.String())
			}
			var env struct {
				Code int `json:"code"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err == nil && env.Code == 0 {
				t.Fatalf("5xx 响应不得是成功信封：%s", rec.Body.String())
			}
		})
	}
}

// TestEventsRepositoryFailureIs500 事件仓储故障（与设置共用同一套断言）。
func TestEventsRepositoryFailureIs500(t *testing.T) {
	repo := &fakeClientEventRepo{
		guardErr:   errors.New("db down"),
		anomalyErr: errors.New("db down"),
	}
	r := newClientEventRouter(t, repo, clientEventClaims("508"))
	for _, path := range []string{
		"/client/sms/settings/anti_abuse/events",
		"/client/sms/settings/smart_check/events",
	} {
		rec := doRead(r, http.MethodGet, path)
		if rec.Code < 500 {
			t.Errorf("%s 仓储故障应 5xx，实际 %d", path, rec.Code)
		}
	}
}

// ─────────────────────────────────────────────────────────────
// 纯函数
// ─────────────────────────────────────────────────────────────

// TestIsBlocklistPhone 号码格式的逐条判定。
func TestIsBlocklistPhone(t *testing.T) {
	ok := []string{"13000000000", "13812345678", "19999999999", "15012345678"}
	for _, v := range ok {
		if !isBlocklistPhone(v) {
			t.Errorf("%q 应合法", v)
		}
	}
	bad := []string{
		"", "1380000000", "138000000000", "12812345678", "10012345678",
		"1381234567a", "+8613812345678", "138 1234 5678", "138-1234-5678",
	}
	for _, v := range bad {
		if isBlocklistPhone(v) {
			t.Errorf("%q 应非法", v)
		}
	}
}

// TestValidateBlocklist 去空白、去重、跳过空项、拒绝非法号码。
func TestValidateBlocklist(t *testing.T) {
	got, err := validateBlocklist([]string{
		" 13800000000 ", "", "  ", "13800000000", "13900000001",
	})
	if err != nil {
		t.Fatalf("合法输入不应报错：%v", err)
	}
	if len(got) != 2 || got[0] != "13800000000" || got[1] != "13900000001" {
		t.Fatalf("归一化结果错误：%+v", got)
	}
	if _, err := validateBlocklist([]string{"13800000000", "oops"}); err == nil {
		t.Fatal("非法号码必须报错")
	}
	// 全空白 → 空列表（不是 nil），保证写库是 `[]` 而不是 `null`。
	empty, err := validateBlocklist([]string{"", "  "})
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("全空白应得到空切片：%+v err=%v", empty, err)
	}
}

// TestMaskEmail 邮箱脱敏的形状。
func TestMaskEmail(t *testing.T) {
	cases := map[string]string{
		"ops@example.com":       "o***@example.com",
		"a@example.com":         "*@example.com",
		"":                      "",
		"not-an-email":          strings.Repeat("*", len("not-an-email")),
		"  ops@example.com  ":   "o***@example.com",
		"verylonglocal@corp.cn": "v***@corp.cn",
	}
	for in, want := range cases {
		if got := maskEmail(in); got != want {
			t.Errorf("maskEmail(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// TestMaskBlocklistIdempotent 对已脱敏值再脱敏结果不变。
func TestMaskBlocklistIdempotent(t *testing.T) {
	got := maskBlocklist([]string{"13812345678", "138****5678"})
	for _, v := range got {
		if v != "138****5678" {
			t.Errorf("脱敏结果应统一为 138****5678，实际 %q", v)
		}
	}
}

// TestDecodeSmartCheckOverrides 空串 / `{}` / 半覆盖 / 非法 JSON。
func TestDecodeSmartCheckOverrides(t *testing.T) {
	if decodeSmartCheckOverrides("") != nil {
		t.Error("空串应返回 nil")
	}
	if decodeSmartCheckOverrides("{}") != nil {
		t.Error("`{}` 与 NULL 同义，应返回 nil")
	}
	if decodeSmartCheckOverrides("not-json") != nil {
		t.Error("非法 JSON 应返回 nil（读取路径不因脏数据打不开页面）")
	}
	got := decodeSmartCheckOverrides(`{"daily_failure_rate_percent":30}`)
	if got == nil || got.DailyFailureRatePercent == nil || *got.DailyFailureRatePercent != 30 {
		t.Fatalf("半覆盖解析错误：%+v", got)
	}
	if got.DailyVolumeSpikePercent != nil {
		t.Errorf("未覆盖的阈值应保持 nil：%+v", got.DailyVolumeSpikePercent)
	}
}

// TestDecodeStringListRejectsDirtyJSON 脏 JSON 不得静默成空列表。
func TestDecodeStringListRejectsDirtyJSON(t *testing.T) {
	if _, err := decodeStringList(settingKeyBlocklist, "not-json"); err == nil {
		t.Fatal("脏 JSON 必须报 500 级错误，否则黑名单失效会被掩盖")
	}
	got, err := decodeStringList(settingKeyBlocklist, `[]`)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("空数组应解成空切片：%+v err=%v", got, err)
	}
	if got, err := decodeStringList(settingKeyBlocklist, ""); err != nil || len(got) != 0 {
		t.Fatalf("空串应解成空切片：%+v err=%v", got, err)
	}
}

// TestItoa 小工具的正确性（错误信息里的「第 N 项」依赖它）。
func TestItoa(t *testing.T) {
	cases := map[int]string{0: "0", 1: "1", 9: "9", 10: "10", 123: "123", -5: "-5"}
	for in, want := range cases {
		if got := itoa(in); got != want {
			t.Errorf("itoa(%d) = %q，期望 %q", in, got, want)
		}
	}
}

// TestSettingsSourceConstants 来源常量的取值被契约消费方依赖，钉死。
func TestSettingsSourceConstants(t *testing.T) {
	if SettingSourcePlatform != "platform" || SettingSourceTenant != "tenant" {
		t.Fatalf("source 取值必须为 platform / tenant：%q %q",
			SettingSourcePlatform, SettingSourceTenant)
	}
}

// ─────────────────────────────────────────────────────────────
// 构造器 fail-closed
// ─────────────────────────────────────────────────────────────

// TestWriteServiceRejectsNilSettingsRepo 缺账户仓储即拒绝构造。
func TestWriteServiceRejectsNilSettingsRepo(t *testing.T) {
	deps := WriteDeps{
		Signatures: newMemSignatureWriteRepo(),
		Templates:  newMemTemplateWriteRepo(),
		Channels:   newMemChannelWriteRepo(),
		Grants:     &memGrantRepo{},
		Pricing:    &memPricingWriteRepo{},
	}
	if _, err := NewWriteService(deps); err == nil {
		t.Fatal("缺 Accounts 必须拒绝构造（设置端点会因此运行时 panic）")
	}
}

// 保持 context 与 httpx 引用（本文件的矩阵测试通过它们间接断言响应信封）。
var (
	_ = context.Background
	_ httpx.PageData[guardEventDTO]
)
