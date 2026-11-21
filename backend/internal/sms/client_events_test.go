package sms

// 会员端事件查询（防刷命中 / 智能检查触发）的用例层与 HTTP 层单测。
//
// # 四类覆盖
//
//  1. **成功**：列表映射（含两套词表的翻译）、分页、时间范围；
//  2. **401**：无 claims；
//  3. **403**：admin 令牌打会员端 / sub 非法；
//  4. **500**：仓储故障不得被映射成 404。
//
// # 额外钉死的两条
//
//  - **PII**：`phone_masked` 必须脱敏（即使仓储返回完整号码）；
//  - **词表透传**：库里存在但契约没有的 rule_code（abuse_phone_hour /
//    phone_frequency / quota_blocked）必须**原样透传**，不得折叠成合法枚举。

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/httpx"
)

// fakeClientEventRepo 是事件仓储的内存替身。
type fakeClientEventRepo struct {
	guard      []GuardEvent
	anomaly    []AnomalyEvent
	guardErr   error
	anomalyErr error
	gotQuery   ClientEventQuery
}

func (f *fakeClientEventRepo) ListGuardEvents(_ context.Context, q ClientEventQuery) ([]GuardEvent, error) {
	f.gotQuery = q
	return f.guard, f.guardErr
}

func (f *fakeClientEventRepo) CountGuardEvents(_ context.Context, q ClientEventQuery) (int64, error) {
	// 记录查询参数：空结果时服务层不会调用 List，只有 Count 能看到入参。
	f.gotQuery = q
	if f.guardErr != nil {
		return 0, f.guardErr
	}
	return int64(len(f.guard)), nil
}

func (f *fakeClientEventRepo) ListAnomalyEvents(_ context.Context, q ClientEventQuery) ([]AnomalyEvent, error) {
	f.gotQuery = q
	return f.anomaly, f.anomalyErr
}

func (f *fakeClientEventRepo) CountAnomalyEvents(_ context.Context, q ClientEventQuery) (int64, error) {
	f.gotQuery = q
	if f.anomalyErr != nil {
		return 0, f.anomalyErr
	}
	return int64(len(f.anomaly)), nil
}

// newClientEventRouter 构造只含两条事件路由的 router。
func newClientEventRouter(t *testing.T, repo *fakeClientEventRepo,
	claims func(context.Context) (*authz.Claims, bool)) chi.Router {
	t.Helper()
	svc, err := NewClientEventService(repo)
	if err != nil {
		t.Fatalf("构造服务失败: %v", err)
	}
	h, err := NewClientEventHandler(ClientEventHandlerDeps{Service: svc, ClaimsFrom: claims})
	if err != nil {
		t.Fatalf("构造 handler 失败: %v", err)
	}
	r := chi.NewRouter()
	h.MountClient(r)
	return r
}

// clientEventClaims 返回固定会员身份。
func clientEventClaims(subject string) func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: subject, Type: authz.TypClient}, true
	}
}

// ─────────────────────────────────────────────────────────────
// 成功路径
// ─────────────────────────────────────────────────────────────

// TestListGuardEventsMapsReasonAndMasksPhone 词表翻译 + 号码脱敏。
func TestListGuardEventsMapsReasonAndMasksPhone(t *testing.T) {
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	repo := &fakeClientEventRepo{guard: []GuardEvent{
		{ID: 1, UserID: 508, Scope: "phone", RuleCode: "abuse_interval",
			// 仓储返回完整号码：DTO 层必须再脱敏一次。
			RecipientMasked: "13812345678", LimitValue: 30, CurrentValue: 5, HitAt: now},
		{ID: 2, UserID: 508, Scope: "account", RuleCode: "abuse_account_day",
			RecipientMasked: "", LimitValue: 1000, CurrentValue: 1200, HitAt: now},
		{ID: 3, UserID: 508, Scope: "phone", RuleCode: "abuse_phone_hour",
			RecipientMasked: "138****5678", LimitValue: 5, CurrentValue: 6, HitAt: now},
	}}
	r := newClientEventRouter(t, repo, clientEventClaims("508"))

	rec := doRead(r, http.MethodGet, "/client/sms/settings/anti_abuse/events")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var page httpx.PageData[guardEventDTO]
	decodeData(t, rec, &page)
	if len(page.List) != 3 {
		t.Fatalf("应 3 条，实际 %d", len(page.List))
	}
	// abuse_interval → min_interval
	if page.List[0].Reason != "min_interval" {
		t.Errorf("abuse_interval 应映射 min_interval，实际 %q", page.List[0].Reason)
	}
	// 完整号码必须被脱敏（库列脏数据是最后一道闸的理由）。
	if page.List[0].PhoneMasked != "138****5678" {
		t.Errorf("完整号码应被脱敏，实际 %q", page.List[0].PhoneMasked)
	}
	// abuse_account_day → daily_limit（按账号）
	if page.List[1].Reason != "daily_limit" {
		t.Errorf("abuse_account_day 应映射 daily_limit，实际 %q", page.List[1].Reason)
	}
	if page.List[1].Detail == nil || !strings.Contains(*page.List[1].Detail, "按账号") {
		t.Errorf("detail 应说明「按账号」，实际 %v", page.List[1].Detail)
	}
	// abuse_phone_hour 在契约里没有对应枚举：必须原样透传。
	if page.List[2].Reason != "abuse_phone_hour" {
		t.Errorf("未知库值应原样透传，实际 %q", page.List[2].Reason)
	}
}

// TestListGuardEventsRejectsBadTimeRange from/to 非法 → 422。
func TestListGuardEventsRejectsBadTimeRange(t *testing.T) {
	r := newClientEventRouter(t, &fakeClientEventRepo{}, clientEventClaims("508"))
	for _, q := range []string{"?from=not-a-time", "?to=1700000000"} {
		rec := doRead(r, http.MethodGet, "/client/sms/settings/anti_abuse/events"+q)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s 应 422，实际 %d", q, rec.Code)
		}
	}
	// to 早于 from 也是 422（服务层判定）。
	rec := doRead(r, http.MethodGet,
		"/client/sms/settings/anti_abuse/events?from=2026-11-21T12:00:00Z&to=2026-11-20T12:00:00Z")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("to 早于 from 应 422，实际 %d", rec.Code)
	}
}

// TestListGuardEventsPassesTimeRange 时间范围透传到仓储。
func TestListGuardEventsPassesTimeRange(t *testing.T) {
	repo := &fakeClientEventRepo{}
	r := newClientEventRouter(t, repo, clientEventClaims("508"))
	rec := doRead(r, http.MethodGet,
		"/client/sms/settings/anti_abuse/events?from=2026-11-01T00:00:00Z&to=2026-11-21T00:00:00Z")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	if repo.gotQuery.From == nil || repo.gotQuery.To == nil {
		t.Fatalf("时间范围未透传：%+v", repo.gotQuery)
	}
	if repo.gotQuery.UserID != 508 {
		t.Fatalf("租户必须来自 claims，实际 %d", repo.gotQuery.UserID)
	}
}

// TestListGuardEventsRejectsUserIDParam client 端传 user_id 必须 422。
func TestListGuardEventsRejectsUserIDParam(t *testing.T) {
	r := newClientEventRouter(t, &fakeClientEventRepo{}, clientEventClaims("508"))
	rec := doRead(r, http.MethodGet, "/client/sms/settings/anti_abuse/events?user_id=999")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("user_id 参数应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestListAnomalyEventsMapsKind 词表翻译：surge → volume_spike，未知透传。
func TestListAnomalyEventsMapsKind(t *testing.T) {
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	sent := now.Add(-time.Minute)
	repo := &fakeClientEventRepo{anomaly: []AnomalyEvent{
		{ID: 1, UserID: 508, RuleCode: "hourly_surge", MetricValue: 500, Threshold: 200,
			Status: "alerted", CreatedAt: now},
		{ID: 2, UserID: 508, RuleCode: "quota_blocked", MetricValue: 0, Threshold: 100,
			Status: "triggered", EmailSentAt: &sent, CreatedAt: now},
	}}
	r := newClientEventRouter(t, repo, clientEventClaims("508"))
	rec := doRead(r, http.MethodGet, "/client/sms/settings/smart_check/events")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var page httpx.PageData[anomalyEventDTO]
	decodeData(t, rec, &page)
	if len(page.List) != 2 {
		t.Fatalf("应 2 条，实际 %d", len(page.List))
	}
	if page.List[0].Kind != "volume_spike" {
		t.Errorf("hourly_surge 应映射 volume_spike，实际 %q", page.List[0].Kind)
	}
	if !page.List[0].Notified {
		t.Error("status=alerted 应视为已通知")
	}
	if page.List[1].Kind != "quota_blocked" {
		t.Errorf("未知库值应原样透传，实际 %q", page.List[1].Kind)
	}
	if !page.List[1].Notified {
		t.Error("email_sent_at 非空应视为已通知")
	}
}

// TestListAnomalyEventsEmptyReturnsArray 空列表序列化成 [] 而不是 null。
func TestListAnomalyEventsEmptyReturnsArray(t *testing.T) {
	r := newClientEventRouter(t, &fakeClientEventRepo{}, clientEventClaims("508"))
	rec := doRead(r, http.MethodGet, "/client/sms/settings/smart_check/events")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"list":[]`) {
		t.Fatalf("空列表应为 []，实际 %s", rec.Body.String())
	}
}

// ─────────────────────────────────────────────────────────────
// 身份
// ─────────────────────────────────────────────────────────────

// TestClientEventsRequiresIdentity 无 claims → 401；令牌端不符 → 403。
func TestClientEventsRequiresIdentity(t *testing.T) {
	paths := []string{
		"/client/sms/settings/anti_abuse/events",
		"/client/sms/settings/smart_check/events",
	}
	cases := []struct {
		name   string
		claims *authz.Claims
		ok     bool
		want   int
	}{
		{"无 claims", nil, false, http.StatusUnauthorized},
		{"admin 令牌", &authz.Claims{Subject: "1", Type: authz.TypAdmin}, true, http.StatusForbidden},
		{"sub 为 0", &authz.Claims{Subject: "0", Type: authz.TypClient}, true, http.StatusForbidden},
		{"sub 非数字", &authz.Claims{Subject: "abc", Type: authz.TypClient}, true, http.StatusForbidden},
	}
	for _, c := range cases {
		for _, path := range paths {
			t.Run(c.name+" "+path, func(t *testing.T) {
				r := newClientEventRouter(t, &fakeClientEventRepo{},
					func(context.Context) (*authz.Claims, bool) { return c.claims, c.ok })
				rec := doRead(r, http.MethodGet, path)
				if rec.Code != c.want {
					t.Fatalf("应 %d，实际 %d：%s", c.want, rec.Code, rec.Body.String())
				}
			})
		}
	}
}

// TestClientEventsRepositoryFailureIs500 仓储故障必须 5xx。
func TestClientEventsRepositoryFailureIs500(t *testing.T) {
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
			t.Errorf("%s 仓储故障应 5xx，实际 %d：%s", path, rec.Code, rec.Body.String())
		}
	}
}

// ─────────────────────────────────────────────────────────────
// 纯函数
// ─────────────────────────────────────────────────────────────

// TestGuardReasonMapping 逐条断言映射表。
func TestGuardReasonMapping(t *testing.T) {
	cases := map[string]string{
		"abuse_interval":    "min_interval",
		"abuse_phone_day":   "daily_limit",
		"abuse_account_day": "daily_limit",
		// 契约无对应：原样透传。
		"abuse_phone_hour": "abuse_phone_hour",
		"something_new":    "something_new",
	}
	for code, want := range cases {
		if got := guardReasonFromRuleCode(code); got != want {
			t.Errorf("%s → %q，期望 %q", code, got, want)
		}
	}
}

// TestAnomalyKindMapping 逐条断言映射表。
func TestAnomalyKindMapping(t *testing.T) {
	cases := map[string]string{
		"hourly_surge":    "volume_spike",
		"recipient_surge": "volume_spike",
		"phone_frequency": "phone_frequency", // 契约无对应
		"quota_blocked":   "quota_blocked",   // 契约无对应
	}
	for code, want := range cases {
		if got := anomalyKindFromRuleCode(code); got != want {
			t.Errorf("%s → %q，期望 %q", code, got, want)
		}
	}
}

// TestNewClientEventServiceRejectsNil 构造器 fail-closed。
func TestNewClientEventServiceRejectsNil(t *testing.T) {
	if _, err := NewClientEventService(nil); err == nil {
		t.Fatal("nil 仓储必须拒绝构造")
	}
}

// TestNewClientEventHandlerRejectsNil handler 构造器 fail-closed。
func TestNewClientEventHandlerRejectsNil(t *testing.T) {
	if _, err := NewClientEventHandler(ClientEventHandlerDeps{}); err == nil {
		t.Fatal("nil Service 必须拒绝构造")
	}
	svc, err := NewClientEventService(&fakeClientEventRepo{})
	if err != nil {
		t.Fatalf("构造服务失败: %v", err)
	}
	if _, err := NewClientEventHandler(ClientEventHandlerDeps{Service: svc}); err == nil {
		t.Fatal("nil ClaimsFrom 必须拒绝构造")
	}
}
