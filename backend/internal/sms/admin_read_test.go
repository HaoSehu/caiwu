package sms

// 管理端只读（第一批 10 个端点）的用例层与 HTTP 层单测。
//
// # 四类覆盖（任务要求：成功 / 401 / 403 / 404 / 500）
//
//  1. **成功**：列表、详情、监控、事件、通道、路由、解析预览、定价各自
//     的字段映射（含派生字段 `scope` / `enabled` / `driver`）；
//  2. **401**：无 claims；
//  3. **403**：client 令牌打管理端（`authz.RequireType(TypAdmin)` 拒绝）；
//  4. **404**：账户未开通 / 通道不存在（**仓储故障必须是 500，不是 404**）；
//  5. **500**：仓储故障不得返回零值（每个端点各一条）。
//
// # 本文件额外钉死的三条硬规则
//
//  - **两套量纲**：`available_messages` = 资源包条数 + 余额÷单价折算条数，
//    且欠费 / 停用 / 未开按量时折算恒为 0（与会员端同一份判据
//    `paygAvailableMessages`）；
//  - **解析链顺序**：租户规则优先于全局规则、再按 priority/id；
//    类目为空时只匹配「不限类目」的规则；签名不存在时不报错但
//    `match_type='signature'` 的规则不命中；
//  - **响应不含敏感字段**：通道响应没有凭据、账户响应没有 notify_email。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
)

// ─────────────────────────────────────────────────────────────
// 替身
// ─────────────────────────────────────────────────────────────

// fakeAdminAccountRepo 实现 AdminAccountRepository。
type fakeAdminAccountRepo struct {
	records []AdminAccountRecord
	total   int64
	listErr error
	gotQ    AdminAccountQuery

	getRecord *AdminAccountRecord
	getErr    error
	getUserID uint64
	getNow    time.Time
}

func (f *fakeAdminAccountRepo) ListAdminAccounts(
	_ context.Context, q AdminAccountQuery,
) ([]AdminAccountRecord, int64, error) {
	f.gotQ = q
	return f.records, f.total, f.listErr
}

func (f *fakeAdminAccountRepo) GetAdminAccount(
	_ context.Context, userID uint64, now time.Time,
) (*AdminAccountRecord, error) {
	f.getUserID, f.getNow = userID, now
	return f.getRecord, f.getErr
}

// fakeAdminTemplateRepo 实现 AdminTemplateRepository。
type fakeAdminTemplateRepo struct {
	records []AdminTemplateRecord
	total   int64
	err     error
	gotQ    AdminTemplateQuery
}

func (f *fakeAdminTemplateRepo) ListAdminTemplates(
	_ context.Context, q AdminTemplateQuery,
) ([]AdminTemplateRecord, int64, error) {
	f.gotQ = q
	return f.records, f.total, f.err
}

// fakeMonitorRepo 实现 MonitorRepository。
type fakeMonitorRepo struct {
	overview    *MonitorOverview
	overviewErr error
	gotFrom     time.Time
	gotTo       time.Time

	events    []MonitorEvent
	total     int64
	eventsErr error
	gotKind   MonitorEventKind
	gotLimit  int
	gotOffset int

	trends      []MonitorTrendPoint
	trendsErr   error
	messages    []MonitorMessage
	msgTotal    int64
	messagesErr error
}

func (f *fakeMonitorRepo) Overview(_ context.Context, from, to time.Time) (*MonitorOverview, error) {
	f.gotFrom, f.gotTo = from, to
	return f.overview, f.overviewErr
}

func (f *fakeMonitorRepo) Events(
	_ context.Context, kind MonitorEventKind, limit, offset int,
) ([]MonitorEvent, int64, error) {
	f.gotKind, f.gotLimit, f.gotOffset = kind, limit, offset
	return f.events, f.total, f.eventsErr
}

// fakeChannelRepo 实现 ChannelRepository。
type fakeChannelRepo struct {
	items   []Channel
	listErr error
	gotQ    ChannelQuery

	getItem *Channel
	getErr  error
	getID   uint64
}

func (f *fakeChannelRepo) ListChannels(_ context.Context, q ChannelQuery) ([]Channel, error) {
	f.gotQ = q
	return f.items, f.listErr
}

func (f *fakeChannelRepo) GetChannel(_ context.Context, id uint64) (*Channel, error) {
	f.getID = id
	return f.getItem, f.getErr
}

// fakeRouteRepo 实现 ChannelRouteRepository。
type fakeRouteRepo struct {
	items   []ChannelRoute
	listErr error
	gotQ    ChannelRouteQuery

	candidates   []ResolveCandidate
	candErr      error
	candTenantID uint64

	signature    *SignatureBrief
	signatureErr error
}

func (f *fakeRouteRepo) ListChannelRoutes(
	_ context.Context, q ChannelRouteQuery,
) ([]ChannelRoute, error) {
	f.gotQ = q
	return f.items, f.listErr
}

func (f *fakeRouteRepo) ResolveCandidates(
	_ context.Context, userID uint64,
) ([]ResolveCandidate, error) {
	f.candTenantID = userID
	return f.candidates, f.candErr
}

func (f *fakeRouteRepo) GetSignatureBrief(_ context.Context, _ uint64) (*SignatureBrief, error) {
	return f.signature, f.signatureErr
}

// fakePricingRepo 实现 PricingRepository。
type fakePricingRepo struct {
	rules    []PricingRule
	rulesErr error
	days     *int64
	daysErr  error
}

func (f *fakePricingRepo) ListGlobalPricingRules(_ context.Context) ([]PricingRule, error) {
	return f.rules, f.rulesErr
}

func (f *fakePricingRepo) ObservationDays(_ context.Context) (*int64, error) {
	return f.days, f.daysErr
}

// fakeBriefReader 实现 UserBriefReader（管理端账户列表的会员摘要）。
type fakeBriefReader struct {
	briefs map[uint64]UserBrief
	err    error
	gotIDs []uint64
}

func (f *fakeBriefReader) GetBriefs(_ context.Context, ids []uint64) (map[uint64]UserBrief, error) {
	f.gotIDs = ids
	return f.briefs, f.err
}

// ─────────────────────────────────────────────────────────────
// 夹具
// ─────────────────────────────────────────────────────────────

// adminSmsFixture 是一套管理端只读端点的测试夹具。
type adminSmsFixture struct {
	accounts  *fakeAdminAccountRepo
	users     *fakeBriefReader
	templates *fakeAdminTemplateRepo
	monitor   *fakeMonitorRepo
	channels  *fakeChannelRepo
	routes    *fakeRouteRepo
	pricing   *fakePricingRepo
	svc       *AdminReadService
}

// newAdminSmsFixture 构造夹具；clock 固定为 adminSmsNow。
func newAdminSmsFixture(t *testing.T) *adminSmsFixture {
	t.Helper()
	f := &adminSmsFixture{
		accounts:  &fakeAdminAccountRepo{},
		users:     &fakeBriefReader{briefs: map[uint64]UserBrief{}},
		templates: &fakeAdminTemplateRepo{},
		monitor:   &fakeMonitorRepo{},
		channels:  &fakeChannelRepo{},
		routes:    &fakeRouteRepo{},
		pricing:   &fakePricingRepo{},
	}
	svc, err := NewAdminReadService(AdminReadDeps{
		Accounts:  f.accounts,
		Users:     f.users,
		Templates: f.templates,
		Monitor:   f.monitor,
		Channels:  f.channels,
		Routes:    f.routes,
		Pricing:   f.pricing,
		Clock:     func() time.Time { return adminSmsNow },
	})
	if err != nil {
		t.Fatalf("NewAdminReadService: %v", err)
	}
	f.svc = svc
	return f
}

// adminSmsNow 是固定时钟。
var adminSmsNow = time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC)

// adminClaims 返回固定管理端身份访问器。
func adminClaims(subject string) func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: subject, Type: authz.TypAdmin}, true
	}
}

// newAdminRouter 构造只含管理端只读路由的 router。
func newAdminRouter(t *testing.T, f *adminSmsFixture, claims func(context.Context) (*authz.Claims, bool)) chi.Router {
	t.Helper()
	h, err := NewAdminReadHandler(AdminReadHandlerDeps{Service: f.svc, ClaimsFrom: claims})
	if err != nil {
		t.Fatalf("NewAdminReadHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountAdmin(r)
	return r
}

// callAdmin 发一次请求并返回 recorder。
func callAdmin(r chi.Router, method, path string, body []byte) *httptest.ResponseRecorder {
	var req *http.Request
	if body != nil {
		req = httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// ─────────────────────────────────────────────────────────────
// 构造与 fail-closed
// ─────────────────────────────────────────────────────────────

// TestNewAdminReadServiceRejectsNil 七个依赖缺任一都拒绝构造。
func TestNewAdminReadServiceRejectsNil(t *testing.T) {
	ok := func() AdminReadDeps {
		return AdminReadDeps{
			Accounts:  &fakeAdminAccountRepo{},
			Users:     &fakeBriefReader{},
			Templates: &fakeAdminTemplateRepo{},
			Monitor:   &fakeMonitorRepo{},
			Channels:  &fakeChannelRepo{},
			Routes:    &fakeRouteRepo{},
			Pricing:   &fakePricingRepo{},
		}
	}
	if _, err := NewAdminReadService(ok()); err != nil {
		t.Fatalf("完整依赖应构造成功: %v", err)
	}
	cases := map[string]func(*AdminReadDeps){
		"Accounts":  func(d *AdminReadDeps) { d.Accounts = nil },
		"Users":     func(d *AdminReadDeps) { d.Users = nil },
		"Templates": func(d *AdminReadDeps) { d.Templates = nil },
		"Monitor":   func(d *AdminReadDeps) { d.Monitor = nil },
		"Channels":  func(d *AdminReadDeps) { d.Channels = nil },
		"Routes":    func(d *AdminReadDeps) { d.Routes = nil },
		"Pricing":   func(d *AdminReadDeps) { d.Pricing = nil },
	}
	for name, mutate := range cases {
		t.Run("缺 "+name, func(t *testing.T) {
			deps := ok()
			mutate(&deps)
			if _, err := NewAdminReadService(deps); err == nil {
				t.Fatal("缺依赖必须构造失败")
			}
		})
	}
}

// TestNewAdminReadHandlerRejectsNil handler 缺依赖同样拒绝。
func TestNewAdminReadHandlerRejectsNil(t *testing.T) {
	f := newAdminSmsFixture(t)
	if _, err := NewAdminReadHandler(AdminReadHandlerDeps{ClaimsFrom: adminClaims("1")}); err == nil {
		t.Fatal("缺 Service 必须构造失败")
	}
	if _, err := NewAdminReadHandler(AdminReadHandlerDeps{Service: f.svc}); err == nil {
		t.Fatal("缺 ClaimsFrom 必须构造失败")
	}
}

// TestAdminZeroValueServiceReturnsError 绕过构造器的零值服务必须报错而不是 panic。
func TestAdminZeroValueServiceReturnsError(t *testing.T) {
	var svc AdminReadService
	if _, _, err := svc.ListAccounts(context.Background(), AdminAccountQuery{Limit: 20}); err == nil {
		t.Fatal("零值服务应报错")
	}
}

// ─────────────────────────────────────────────────────────────
// 身份：401 / 403
// ─────────────────────────────────────────────────────────────

// TestAdminEndpointsRequireAdminClaims 10 个端点各自走 401 / 403。
func TestAdminEndpointsRequireAdminClaims(t *testing.T) {
	endpoints := []struct {
		method string
		path   string
		body   []byte
	}{
		{http.MethodGet, "/admin/sms/accounts", nil},
		{http.MethodGet, "/admin/sms/accounts/508", nil},
		{http.MethodGet, "/admin/sms/templates", nil},
		{http.MethodGet, "/admin/sms/monitor/overview?from=2026-11-01T00:00:00Z&to=2026-11-30T00:00:00Z", nil},
		{http.MethodGet, "/admin/sms/monitor/events", nil},
		{http.MethodGet, "/admin/sms/channels", nil},
		{http.MethodGet, "/admin/sms/channels/1", nil},
		{http.MethodGet, "/admin/sms/channel_routes", nil},
		{http.MethodPost, "/admin/sms/channel_routes/resolve_preview",
			[]byte(`{"user_id":"508","signature_id":"3"}`)},
		{http.MethodGet, "/admin/sms/pricing", nil},
	}

	cases := []struct {
		name   string
		claims *authz.Claims
		ok     bool
		want   int
	}{
		{"无 claims", nil, false, http.StatusUnauthorized},
		{"client 令牌", &authz.Claims{Subject: "508", Type: authz.TypClient}, true, http.StatusForbidden},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newAdminSmsFixture(t)
			r := newAdminRouter(t, f, func(context.Context) (*authz.Claims, bool) {
				return c.claims, c.ok
			})
			for _, ep := range endpoints {
				rec := callAdmin(r, ep.method, ep.path, ep.body)
				if rec.Code != c.want {
					t.Errorf("%s %s 应 %d，实际 %d：%s",
						ep.method, ep.path, c.want, rec.Code, rec.Body.String())
				}
			}
		})
	}
}

// ─────────────────────────────────────────────────────────────
// 账户：成功 / 量纲 / 404 / 500
// ─────────────────────────────────────────────────────────────

// TestAdminListAccountsMapsFields 账户列表的字段映射与「两套量纲」。
func TestAdminListAccountsMapsFields(t *testing.T) {
	f := newAdminSmsFixture(t)
	f.accounts.records = []AdminAccountRecord{{
		Account: Account{
			ID: 1, UserID: 508, Status: AccountStatusActive,
			PaygEnabled: true, BillingStatus: BillingStatusOK,
			CreatedAt: ptrTime(adminSmsNow),
		},
		PackageMessages:      500,  // 条
		UsedMessages:         40,   // 条
		PricePerMessageCents: 5,    // 分/条
		BalanceCents:         1000, // 分
	}}
	f.accounts.total = 1
	f.users.briefs[508] = UserBrief{
		ID: 508, Account: "acct", DisplayName: "张三",
		PhoneMasked: "13800005678", CustomerType: "personal",
	}

	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")), http.MethodGet, "/admin/sms/accounts", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data struct {
			List []map[string]any `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(body.Data.List) != 1 {
		t.Fatalf("应有 1 行，实际 %d", len(body.Data.List))
	}
	row := body.Data.List[0]

	// 条数 = 资源包 500 + 余额 1000/5 = 700。
	if got := row["available_messages"]; got != float64(700) {
		t.Errorf("available_messages 应 700，实际 %v", got)
	}
	if got := row["package_messages"]; got != float64(500) {
		t.Errorf("package_messages 应 500，实际 %v", got)
	}
	if got := row["price_per_message_cents"]; got != float64(5) {
		t.Errorf("price_per_message_cents 应 5，实际 %v", got)
	}
	if got := row["balance_cents"]; got != float64(1000) {
		t.Errorf("balance_cents 应 1000，实际 %v", got)
	}
	// 会员摘要必须脱敏。
	user, ok := row["user"].(map[string]any)
	if !ok {
		t.Fatalf("user 缺失：%v", row)
	}
	if got := user["phone_masked"]; got != "138****5678" {
		t.Errorf("phone_masked 必须脱敏，实际 %v", got)
	}
	if strings.Contains(rec.Body.String(), "13800005678") {
		t.Error("响应里出现了完整手机号")
	}
	// PII / 内部字段不得下发。
	for _, banned := range []string{"notify_email", "pricing_rule_id", "allow_channel_choice"} {
		if strings.Contains(rec.Body.String(), banned) {
			t.Errorf("响应不应含 %q", banned)
		}
	}
	// 时钟注入：适配器收到的 now 必须是夹具的固定时钟。
	if !f.accounts.gotQ.Now.Equal(adminSmsNow) {
		t.Errorf("ListAdminAccounts 的 now = %v，期望 %v", f.accounts.gotQ.Now, adminSmsNow)
	}
}

// TestAdminAccountPaygZeroWhenNotEligible 欠费 / 停用 / 未开按量时折算恒为 0。
//
// 与会员端同一判据：欠费账户显示「还能发 X 条」会让客户以为欠费不影响发送。
func TestAdminAccountPaygZeroWhenNotEligible(t *testing.T) {
	cases := []struct {
		name        string
		account     Account
		wantAvailab int64
	}{
		{
			name: "欠费",
			account: Account{UserID: 1, Status: AccountStatusActive,
				PaygEnabled: true, BillingStatus: BillingStatusInsufficient},
			wantAvailab: 100, // 只有资源包
		},
		{
			name: "账户停用",
			account: Account{UserID: 1, Status: AccountStatusSuspended,
				PaygEnabled: true, BillingStatus: BillingStatusOK},
			wantAvailab: 100,
		},
		{
			name: "未开通按量",
			account: Account{UserID: 1, Status: AccountStatusActive,
				PaygEnabled: false, BillingStatus: BillingStatusOK},
			wantAvailab: 100,
		},
		{
			name: "正常",
			account: Account{UserID: 1, Status: AccountStatusActive,
				PaygEnabled: true, BillingStatus: BillingStatusOK},
			wantAvailab: 300, // 100 + 1000/5
		},
		{
			name: "单价为 0",
			account: Account{UserID: 1, Status: AccountStatusActive,
				PaygEnabled: true, BillingStatus: BillingStatusOK},
			wantAvailab: 100,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			price := int64(5)
			if c.name == "单价为 0" {
				price = 0
			}
			rec := &AdminAccountRecord{
				Account: c.account, PackageMessages: 100,
				PricePerMessageCents: price, BalanceCents: 1000,
			}
			got := newAdminAccountSummary(rec)
			if got.AvailableMessages != c.wantAvailab {
				t.Errorf("available_messages = %d，期望 %d", got.AvailableMessages, c.wantAvailab)
			}
		})
	}
}

// TestAdminGetAccountNotFoundIs404 未开通 → 404。
func TestAdminGetAccountNotFoundIs404(t *testing.T) {
	f := newAdminSmsFixture(t)
	f.accounts.getErr = ErrAdminAccountNotFound
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")),
		http.MethodGet, "/admin/sms/accounts/508", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("应 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestAdminGetAccountRepoErrorIs500 仓储故障必须 500（不能伪装成 404）。
func TestAdminGetAccountRepoErrorIs500(t *testing.T) {
	f := newAdminSmsFixture(t)
	f.accounts.getErr = errors.New("db down")
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")),
		http.MethodGet, "/admin/sms/accounts/508", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestAdminListAccountsRepoErrorIs500 列表侧同样：故障 500，不返回空列表。
func TestAdminListAccountsRepoErrorIs500(t *testing.T) {
	f := newAdminSmsFixture(t)
	f.accounts.listErr = errors.New("db down")
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")),
		http.MethodGet, "/admin/sms/accounts", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestAdminListAccountsBriefErrorIs500 会员摘要读取失败也冒泡（不是「没有会员」）。
func TestAdminListAccountsBriefErrorIs500(t *testing.T) {
	f := newAdminSmsFixture(t)
	f.accounts.records = []AdminAccountRecord{{Account: Account{UserID: 508, Status: AccountStatusActive}}}
	f.accounts.total = 1
	f.users.err = errors.New("identity down")
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")),
		http.MethodGet, "/admin/sms/accounts", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("摘要读取失败应 500，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestAdminGetAccountBadPathIDIs422 路径 ID 非正整数 → 422。
func TestAdminGetAccountBadPathIDIs422(t *testing.T) {
	f := newAdminSmsFixture(t)
	r := newAdminRouter(t, f, adminClaims("1"))
	for _, bad := range []string{"abc", "0"} {
		rec := callAdmin(r, http.MethodGet, "/admin/sms/accounts/"+bad, nil)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("非法 user_id %q 应 422，实际 %d", bad, rec.Code)
		}
	}
}

// ─────────────────────────────────────────────────────────────
// 模板
// ─────────────────────────────────────────────────────────────

// TestAdminListTemplatesMapsStatusAndSignature 状态词表映射 + 签名绑定下发。
func TestAdminListTemplatesMapsStatusAndSignature(t *testing.T) {
	f := newAdminSmsFixture(t)
	sigID := uint64(9)
	f.templates.records = []AdminTemplateRecord{{
		ID: 3, UserID: 508, Name: "通知", Content: "您好{name}",
		Scene: "notify", Status: "pending", SignatureID: &sigID,
		SignatureName: "【测试】", Variables: []string{"name"},
		CreatedAt: ptrTime(adminSmsNow),
	}}
	f.templates.total = 1

	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")),
		http.MethodGet, "/admin/sms/templates?status=pending_review&is_platform=false", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	// spec → DB 词表：pending_review → pending。
	if f.templates.gotQ.Status != "pending" {
		t.Errorf("status 应翻成 DB 词表 pending，实际 %q", f.templates.gotQ.Status)
	}
	if f.templates.gotQ.IsPlatform == nil || *f.templates.gotQ.IsPlatform {
		t.Errorf("is_platform=false 应传 *bool(false)，实际 %v", f.templates.gotQ.IsPlatform)
	}

	var body struct {
		Data struct {
			List []map[string]any `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	row := body.Data.List[0]
	if got := row["status"]; got != "pending_review" {
		t.Errorf("status 应回 pending_review，实际 %v", got)
	}
	if got := row["category"]; got != "notification" {
		t.Errorf("category 应由 scene=notify 映射为 notification，实际 %v", got)
	}
	if got := row["signature_id"]; got != "9" {
		t.Errorf("signature_id 应下发绑定的 9，实际 %v", got)
	}
	if got := row["signature_name"]; got != "【测试】" {
		t.Errorf("signature_name 应下发，实际 %v", got)
	}
}

// TestAdminListTemplatesRejectsBadStatus 未登记的状态 422（不静默忽略）。
func TestAdminListTemplatesRejectsBadStatus(t *testing.T) {
	f := newAdminSmsFixture(t)
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")),
		http.MethodGet, "/admin/sms/templates?status=bogus", nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法 status 应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestAdminListTemplatesRepoErrorIs500 仓储故障 500。
func TestAdminListTemplatesRepoErrorIs500(t *testing.T) {
	f := newAdminSmsFixture(t)
	f.templates.err = errors.New("db down")
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")),
		http.MethodGet, "/admin/sms/templates", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// ─────────────────────────────────────────────────────────────
// 监控
// ─────────────────────────────────────────────────────────────

// TestAdminMonitorOverviewRequiresRange from/to 必填、to 不能早于 from。
func TestAdminMonitorOverviewRequiresRange(t *testing.T) {
	f := newAdminSmsFixture(t)
	r := newAdminRouter(t, f, adminClaims("1"))
	for _, q := range []string{
		"",
		"?from=2026-11-01T00:00:00Z",
		"?from=2026-11-30T00:00:00Z&to=2026-11-01T00:00:00Z",
	} {
		rec := callAdmin(r, http.MethodGet, "/admin/sms/monitor/overview"+q, nil)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("q=%q 应 422，实际 %d", q, rec.Code)
		}
	}
}

// TestAdminMonitorOverviewMapsCounts 概览的条数与金额字段各自映射。
func TestAdminMonitorOverviewMapsCounts(t *testing.T) {
	f := newAdminSmsFixture(t)
	chID := uint64(2)
	f.monitor.overview = &MonitorOverview{
		Total: 1000, Success: 900, Failed: 50, Blocked: 50,
		BillableCount: 900, ChargeCents: 4500,
		ByChannel: []MonitorChannelStat{{ChannelID: &chID, ChannelName: "主通道", Total: 1000, Failed: 50}},
	}
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")), http.MethodGet,
		"/admin/sms/monitor/overview?from=2026-11-01T00:00:00Z&to=2026-11-30T00:00:00Z", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if got := body.Data["billable_count"]; got != float64(900) {
		t.Errorf("billable_count 应 900（条），实际 %v", got)
	}
	if got := body.Data["charge_cents"]; got != float64(4500) {
		t.Errorf("charge_cents 应 4500（分），实际 %v", got)
	}
	byChannel, ok := body.Data["by_channel"].([]any)
	if !ok || len(byChannel) != 1 {
		t.Fatalf("by_channel 形状异常：%v", body.Data["by_channel"])
	}
	// 时间已归一为 UTC。
	if !f.monitor.gotFrom.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("from = %v", f.monitor.gotFrom)
	}
}

// TestAdminMonitorOverviewRepoErrorIs500 仓储故障 500。
func TestAdminMonitorOverviewRepoErrorIs500(t *testing.T) {
	f := newAdminSmsFixture(t)
	f.monitor.overviewErr = errors.New("db down")
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")), http.MethodGet,
		"/admin/sms/monitor/overview?from=2026-11-01T00:00:00Z&to=2026-11-30T00:00:00Z", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// TestAdminListEventsKindFilter kind 缺省 → 跨来源合并（空串）；非法值 → 422。
func TestAdminListEventsKindFilter(t *testing.T) {
	f := newAdminSmsFixture(t)
	uid := uint64(508)
	detail := "规则 abuse_interval 命中"
	f.monitor.events = []MonitorEvent{{
		ID: "guard:12", Kind: MonitorEventGuard, UserID: &uid,
		Detail: &detail, CreatedAt: adminSmsNow,
	}}
	f.monitor.total = 1
	r := newAdminRouter(t, f, adminClaims("1"))

	rec := callAdmin(r, http.MethodGet, "/admin/sms/monitor/events", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.monitor.gotKind != "" {
		t.Errorf("缺省 kind 应传空串（跨来源合并），实际 %q", f.monitor.gotKind)
	}
	var body struct {
		Data struct {
			List []map[string]any `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	row := body.Data.List[0]
	if got := row["id"]; got != "guard:12" {
		t.Errorf("事件 id 应带来源前缀，实际 %v", got)
	}
	if got := row["user_id"]; got != "508" {
		t.Errorf("user_id 应为字符串 508，实际 %v", got)
	}

	// 显式 kind 原样透传（不做大小写归一：闭集只有小写）。
	rec = callAdmin(r, http.MethodGet, "/admin/sms/monitor/events?kind=anomaly", nil)
	if rec.Code != http.StatusOK || f.monitor.gotKind != MonitorEventAnomaly {
		t.Errorf("kind=anomaly 应透传，实际 code=%d kind=%q", rec.Code, f.monitor.gotKind)
	}

	for _, bad := range []string{"bogus", "UNKNOWN", "GUARD"} {
		rec := callAdmin(r, http.MethodGet, "/admin/sms/monitor/events?kind="+bad, nil)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("非法 kind %q 应 422，实际 %d", bad, rec.Code)
		}
	}
}

// TestAdminListEventsRepoErrorIs500 仓储故障 500。
func TestAdminListEventsRepoErrorIs500(t *testing.T) {
	f := newAdminSmsFixture(t)
	f.monitor.eventsErr = errors.New("db down")
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")),
		http.MethodGet, "/admin/sms/monitor/events?kind=anomaly", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// ─────────────────────────────────────────────────────────────
// 通道
// ─────────────────────────────────────────────────────────────

// TestAdminListChannelsNoCredentials 通道响应只有 secrets_configured，没有凭据。
func TestAdminListChannelsNoCredentials(t *testing.T) {
	f := newAdminSmsFixture(t)
	endpoint := "https://sms.example/api"
	f.channels.items = []Channel{{
		ID: 1, Code: "main", Name: "主通道", Driver: "aliyun",
		Enabled: true, Priority: 10, SecretsConfigured: true,
		Endpoint: &endpoint, UpdatedAt: ptrTime(adminSmsNow),
	}}
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")),
		http.MethodGet, "/admin/sms/channels?enabled=true&driver=aliyun", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.channels.gotQ.Enabled == nil || !*f.channels.gotQ.Enabled {
		t.Errorf("enabled=true 应传 *bool(true)，实际 %v", f.channels.gotQ.Enabled)
	}
	if f.channels.gotQ.Driver != "aliyun" {
		t.Errorf("driver 过滤未透传：%q", f.channels.gotQ.Driver)
	}

	var body struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(body.Data) != 1 {
		t.Fatalf("应有 1 个通道，实际 %d", len(body.Data))
	}
	row := body.Data[0]
	if got := row["driver"]; got != "aliyun" {
		t.Errorf("driver 应映射自 provider_key，实际 %v", got)
	}
	if got := row["secrets_configured"]; got != true {
		t.Errorf("secrets_configured 应 true，实际 %v", got)
	}
	// 凭据类字段绝不下发（`secrets_configured` 本身是允许的布尔标记）。
	for _, banned := range []string{"credentials", "ciphertext", "key_id"} {
		if strings.Contains(rec.Body.String(), banned) {
			t.Errorf("通道响应不应含 %q：%s", banned, rec.Body.String())
		}
	}
}

// TestAdminGetChannelNotFoundIs404 通道不存在 → 404。
func TestAdminGetChannelNotFoundIs404(t *testing.T) {
	f := newAdminSmsFixture(t)
	f.channels.getErr = ErrAdminChannelNotFound
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")),
		http.MethodGet, "/admin/sms/channels/7", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("应 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestAdminGetChannelRepoErrorIs500 仓储故障 500（不是 404）。
func TestAdminGetChannelRepoErrorIs500(t *testing.T) {
	f := newAdminSmsFixture(t)
	f.channels.getErr = errors.New("db down")
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")),
		http.MethodGet, "/admin/sms/channels/7", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// TestAdminListChannelsRejectsBadBool 非法布尔值 422。
func TestAdminListChannelsRejectsBadBool(t *testing.T) {
	f := newAdminSmsFixture(t)
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")),
		http.MethodGet, "/admin/sms/channels?enabled=maybe", nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法 enabled 应 422，实际 %d", rec.Code)
	}
}

// ─────────────────────────────────────────────────────────────
// 路由
// ─────────────────────────────────────────────────────────────

// TestAdminListRoutesDerivesScopeAndEnabled 派生字段 scope / enabled。
func TestAdminListRoutesDerivesScopeAndEnabled(t *testing.T) {
	f := newAdminSmsFixture(t)
	uid := uint64(508)
	category := "marketing"
	f.routes.items = []ChannelRoute{
		{ID: 1, UserID: &uid, ChannelID: 2, Priority: 10, Enabled: true,
			Category: &category, ChannelName: "主通道", MatchType: "all"},
		{ID: 2, ChannelID: 3, Priority: 20, Enabled: false, ChannelName: "备用", MatchType: "all"},
	}
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")),
		http.MethodGet, "/admin/sms/channel_routes?scope=tenant&user_id=508", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.routes.gotQ.Scope != "tenant" || f.routes.gotQ.UserID != 508 {
		t.Errorf("过滤条件未透传：%+v", f.routes.gotQ)
	}

	var body struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if got := body.Data[0]["scope"]; got != "tenant" {
		t.Errorf("租户路由的 scope 应 tenant，实际 %v", got)
	}
	if got := body.Data[1]["scope"]; got != "global" {
		t.Errorf("user_id 为 nil 的 scope 应 global，实际 %v", got)
	}
	if got := body.Data[1]["enabled"]; got != false {
		t.Errorf("status=0 的 enabled 应 false，实际 %v", got)
	}
	if got := body.Data[0]["category"]; got != "marketing" {
		t.Errorf("category 应透传，实际 %v", got)
	}
}

// TestAdminListRoutesRejectsBadScope 非法 scope 422。
func TestAdminListRoutesRejectsBadScope(t *testing.T) {
	f := newAdminSmsFixture(t)
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")),
		http.MethodGet, "/admin/sms/channel_routes?scope=bogus", nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法 scope 应 422，实际 %d", rec.Code)
	}
}

// TestAdminListRoutesRepoErrorIs500 仓储故障 500。
func TestAdminListRoutesRepoErrorIs500(t *testing.T) {
	f := newAdminSmsFixture(t)
	f.routes.listErr = errors.New("db down")
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")),
		http.MethodGet, "/admin/sms/channel_routes", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// ─────────────────────────────────────────────────────────────
// 解析预览
// ─────────────────────────────────────────────────────────────

// TestAdminPreviewResolutionPreferences 解析链顺序：租户优先 → priority → id。
func TestAdminPreviewResolutionPreferences(t *testing.T) {
	f := newAdminSmsFixture(t)
	uid := uint64(508)
	f.routes.signature = &SignatureBrief{ID: 3, NormalizedName: "测试签名"}
	// 刻意把全局规则的 priority 设得更小：租户规则仍必须优先。
	f.routes.candidates = []ResolveCandidate{
		{Route: ChannelRoute{ID: 10, ChannelID: 100, Priority: 1, Enabled: true,
			ChannelName: "全局-高优", MatchType: "all"}, ChannelEnabled: true},
		{Route: ChannelRoute{ID: 20, UserID: &uid, ChannelID: 200, Priority: 100,
			Enabled: true, ChannelName: "租户-低优", MatchType: "all"}, ChannelEnabled: true},
	}

	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")), http.MethodPost,
		"/admin/sms/channel_routes/resolve_preview",
		[]byte(`{"user_id":"508","signature_id":"3"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if got := body.Data["resolved"]; got != true {
		t.Fatalf("应命中，实际 %v", got)
	}
	if got := body.Data["matched_level"]; got != "tenant_route" {
		t.Errorf("租户规则优先，matched_level 应 tenant_route，实际 %v", got)
	}
	if got := body.Data["channel_id"]; got != "200" {
		t.Errorf("应命中租户通道 200，实际 %v", got)
	}
	if got := body.Data["route_id"]; got != "20" {
		t.Errorf("route_id 应为 20，实际 %v", got)
	}
}

// TestAdminPreviewResolutionSkipsDisabledChannel 停用的通道被跳过，落到下一条。
func TestAdminPreviewResolutionSkipsDisabledChannel(t *testing.T) {
	f := newAdminSmsFixture(t)
	uid := uint64(508)
	f.routes.signature = &SignatureBrief{ID: 3, NormalizedName: "测试签名"}
	f.routes.candidates = []ResolveCandidate{
		{Route: ChannelRoute{ID: 10, UserID: &uid, ChannelID: 100, Priority: 1,
			Enabled: true, ChannelName: "停用通道", MatchType: "all"}, ChannelEnabled: false},
		{Route: ChannelRoute{ID: 11, UserID: &uid, ChannelID: 101, Priority: 2,
			Enabled: true, ChannelName: "可用通道", MatchType: "all"}, ChannelEnabled: true},
	}
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")), http.MethodPost,
		"/admin/sms/channel_routes/resolve_preview",
		[]byte(`{"user_id":"508","signature_id":"3"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if got := body.Data["channel_id"]; got != "101" {
		t.Errorf("应跳过停用通道命中 101，实际 %v", got)
	}
}

// TestAdminPreviewResolutionNone 全不命中 → resolved=false + matched_level=none。
func TestAdminPreviewResolutionNone(t *testing.T) {
	f := newAdminSmsFixture(t)
	f.routes.signature = &SignatureBrief{ID: 3, NormalizedName: "测试签名"}
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")), http.MethodPost,
		"/admin/sms/channel_routes/resolve_preview",
		[]byte(`{"user_id":"508","signature_id":"3"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if got := body.Data["resolved"]; got != false {
		t.Errorf("应 resolved=false，实际 %v", got)
	}
	if got := body.Data["matched_level"]; got != "none" {
		t.Errorf("matched_level 应 none，实际 %v", got)
	}
	if got := body.Data["channel_id"]; got != nil {
		t.Errorf("未命中时 channel_id 应为 null，实际 %v", got)
	}
}

// TestAdminPreviewResolutionCategory 类目为空的语义：
// 「没给类目」只匹配不限类目的规则，而不是匹配任意类目。
func TestAdminPreviewResolutionCategory(t *testing.T) {
	f := newAdminSmsFixture(t)
	uid := uint64(508)
	marketing := "marketing"
	f.routes.signature = &SignatureBrief{ID: 3, NormalizedName: "测试签名"}
	f.routes.candidates = []ResolveCandidate{
		{Route: ChannelRoute{ID: 1, UserID: &uid, ChannelID: 100, Priority: 1,
			Enabled: true, Category: &marketing, MatchType: "all"}, ChannelEnabled: true},
	}
	r := newAdminRouter(t, f, adminClaims("1"))
	reqBody := []byte(`{"user_id":"508","signature_id":"3"}`)

	rec := callAdmin(r, http.MethodPost, "/admin/sms/channel_routes/resolve_preview", reqBody)
	var body struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if got := body.Data["resolved"]; got != false {
		t.Errorf("未给类目时不应命中「仅 marketing」的规则，实际 %v", got)
	}

	rec = callAdmin(r, http.MethodPost, "/admin/sms/channel_routes/resolve_preview",
		[]byte(`{"user_id":"508","signature_id":"3","category":"marketing"}`))
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if got := body.Data["resolved"]; got != true {
		t.Errorf("给定 marketing 应命中，实际 %v", got)
	}

	// 非法类目 422。
	rec = callAdmin(r, http.MethodPost, "/admin/sms/channel_routes/resolve_preview",
		[]byte(`{"user_id":"508","signature_id":"3","category":"bogus"}`))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("非法 category 应 422，实际 %d", rec.Code)
	}
}

// TestAdminPreviewResolutionSignatureMatch 历史 match_type=signature 按归一化名匹配。
func TestAdminPreviewResolutionSignatureMatch(t *testing.T) {
	f := newAdminSmsFixture(t)
	uid := uint64(508)
	f.routes.signature = &SignatureBrief{ID: 3, NormalizedName: "测试签名"}
	f.routes.candidates = []ResolveCandidate{
		{Route: ChannelRoute{ID: 1, UserID: &uid, ChannelID: 100, Priority: 1,
			Enabled: true, MatchType: "signature", MatchValue: "别的签名"}, ChannelEnabled: true},
		{Route: ChannelRoute{ID: 2, UserID: &uid, ChannelID: 101, Priority: 2,
			Enabled: true, MatchType: "signature", MatchValue: "测试签名"}, ChannelEnabled: true},
	}
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")), http.MethodPost,
		"/admin/sms/channel_routes/resolve_preview",
		[]byte(`{"user_id":"508","signature_id":"3"}`))
	var body struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if got := body.Data["channel_id"]; got != "101" {
		t.Errorf("应按归一化名命中 101，实际 %v", got)
	}
}

// TestAdminPreviewResolutionMissingSignature 签名不存在时不报错，但 signature 规则不命中。
func TestAdminPreviewResolutionMissingSignature(t *testing.T) {
	f := newAdminSmsFixture(t)
	uid := uint64(508)
	f.routes.signature = nil // 签名已删除
	f.routes.candidates = []ResolveCandidate{
		{Route: ChannelRoute{ID: 1, UserID: &uid, ChannelID: 100, Priority: 1,
			Enabled: true, MatchType: "signature", MatchValue: ""}, ChannelEnabled: true},
		{Route: ChannelRoute{ID: 2, UserID: &uid, ChannelID: 101, Priority: 2,
			Enabled: true, MatchType: "all"}, ChannelEnabled: true},
	}
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")), http.MethodPost,
		"/admin/sms/channel_routes/resolve_preview",
		[]byte(`{"user_id":"508","signature_id":"3"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("签名不存在不应报错，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if got := body.Data["channel_id"]; got != "101" {
		t.Errorf("signature 规则应不命中（空名不匹配），落到 all 规则的 101，实际 %v", got)
	}
}

// TestAdminPreviewResolutionBadInput 缺字段 / 非法 JSON 都是 422。
func TestAdminPreviewResolutionBadInput(t *testing.T) {
	f := newAdminSmsFixture(t)
	r := newAdminRouter(t, f, adminClaims("1"))
	for _, body := range []string{
		`{}`,
		`{"user_id":"508"}`,
		`{"user_id":"0","signature_id":"3"}`,
		`{"user_id":"abc","signature_id":"3"}`,
		`not-json`,
	} {
		rec := callAdmin(r, http.MethodPost, "/admin/sms/channel_routes/resolve_preview", []byte(body))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("body=%s 应 422，实际 %d：%s", body, rec.Code, rec.Body.String())
		}
	}
}

// TestAdminPreviewResolutionRepoErrorIs500 候选集读取故障 500。
func TestAdminPreviewResolutionRepoErrorIs500(t *testing.T) {
	f := newAdminSmsFixture(t)
	f.routes.candErr = errors.New("db down")
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")), http.MethodPost,
		"/admin/sms/channel_routes/resolve_preview",
		[]byte(`{"user_id":"508","signature_id":"3"}`))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// ─────────────────────────────────────────────────────────────
// 定价
// ─────────────────────────────────────────────────────────────

// TestAdminGetPricingDefaultFromZeroTier 默认价取 min_count=0 那条；
// 没有 0 档时给 0（不猜阶梯价）。
func TestAdminGetPricingDefaultFromZeroTier(t *testing.T) {
	f := newAdminSmsFixture(t)
	days := int64(7)
	f.pricing.rules = []PricingRule{
		{ID: 1, MinCount: 0, UnitPriceCents: 5, Currency: "CNY", Enabled: true},
		{ID: 2, MinCount: 10000, UnitPriceCents: 4, Currency: "CNY", Enabled: true},
	}
	f.pricing.days = &days

	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")),
		http.MethodGet, "/admin/sms/pricing", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if got := body.Data["default_price_cents"]; got != float64(5) {
		t.Errorf("默认价应 5（分），实际 %v", got)
	}
	if got := body.Data["observation_days"]; got != float64(7) {
		t.Errorf("观察期应 7，实际 %v", got)
	}
	rules, ok := body.Data["rules"].([]any)
	if !ok {
		t.Fatalf("rules 必须是数组（不是 null）：%v", body.Data["rules"])
	}
	// 定价表没有类目维度：rules 必须为空数组，而不是把阶梯硬塞进去。
	if len(rules) != 0 {
		t.Errorf("rules 应为空数组，实际 %v", rules)
	}
}

// TestAdminGetPricingWithoutZeroTier 没有 0 档时默认价为 0。
func TestAdminGetPricingWithoutZeroTier(t *testing.T) {
	f := newAdminSmsFixture(t)
	f.pricing.rules = []PricingRule{{ID: 1, MinCount: 100, UnitPriceCents: 4, Currency: "CNY"}}
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")),
		http.MethodGet, "/admin/sms/pricing", nil)
	var body struct {
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if got := body.Data["default_price_cents"]; got != float64(0) {
		t.Errorf("无 0 档时默认价应 0，实际 %v", got)
	}
}

// TestAdminGetPricingRepoErrorIs500 仓储故障 500。
func TestAdminGetPricingRepoErrorIs500(t *testing.T) {
	f := newAdminSmsFixture(t)
	f.pricing.rulesErr = errors.New("db down")
	rec := callAdmin(newAdminRouter(t, f, adminClaims("1")),
		http.MethodGet, "/admin/sms/pricing", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}

	f2 := newAdminSmsFixture(t)
	f2.pricing.daysErr = errors.New("db down")
	rec = callAdmin(newAdminRouter(t, f2, adminClaims("1")),
		http.MethodGet, "/admin/sms/pricing", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("观察期读取故障应 500，实际 %d", rec.Code)
	}
}

// ─────────────────────────────────────────────────────────────
// 纯函数：解析辅助
// ─────────────────────────────────────────────────────────────

// TestRouteMatchesDimensions 逐条验证匹配条件（缺省即不限）。
func TestRouteMatchesDimensions(t *testing.T) {
	sigID := uint64(3)
	otherSig := uint64(4)
	tplID := uint64(9)
	marketing := "marketing"

	cases := []struct {
		name     string
		route    ChannelRoute
		sigID    uint64
		normName string
		category string
		want     bool
	}{
		{"全不限-all", ChannelRoute{MatchType: "all"}, sigID, "签名", "", true},
		{"空 match_type 视为 all", ChannelRoute{}, sigID, "签名", "", true},
		{"signature_id 匹配", ChannelRoute{SignatureID: &sigID, MatchType: "all"},
			sigID, "签名", "", true},
		{"signature_id 不匹配", ChannelRoute{SignatureID: &otherSig, MatchType: "all"},
			sigID, "签名", "", false},
		{"template_id 本批恒不命中", ChannelRoute{TemplateID: &tplID, MatchType: "all"},
			sigID, "签名", "", false},
		{"category 未给 → 只匹配 NULL", ChannelRoute{Category: &marketing, MatchType: "all"},
			sigID, "签名", "", false},
		{"category 相等", ChannelRoute{Category: &marketing, MatchType: "all"},
			sigID, "签名", "marketing", true},
		{"category 不等", ChannelRoute{Category: &marketing, MatchType: "all"},
			sigID, "签名", "notification", false},
		{"signature 匹配归一化名", ChannelRoute{MatchType: "signature", MatchValue: "签名"},
			sigID, "签名", "", true},
		{"signature 名字不同", ChannelRoute{MatchType: "signature", MatchValue: "别的"},
			sigID, "签名", "", false},
		{"signature 但签名已删（空名）", ChannelRoute{MatchType: "signature", MatchValue: ""},
			sigID, "", "", false},
		{"phone_prefix 无号码上下文", ChannelRoute{MatchType: "phone_prefix", MatchValue: "138"},
			sigID, "签名", "", false},
		{"未知 match_type", ChannelRoute{MatchType: "bogus"},
			sigID, "签名", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := routeMatches(c.route, c.sigID, c.normName, c.category)
			if got != c.want {
				t.Errorf("routeMatches = %v，期望 %v", got, c.want)
			}
		})
	}
}

// TestOrderResolveCandidates 排序：租户优先 → priority → id。
func TestOrderResolveCandidates(t *testing.T) {
	uid := uint64(508)
	cands := []ResolveCandidate{
		{Route: ChannelRoute{ID: 1, Priority: 5}},
		{Route: ChannelRoute{ID: 2, UserID: &uid, Priority: 100}},
		{Route: ChannelRoute{ID: 3, UserID: &uid, Priority: 10}},
		{Route: ChannelRoute{ID: 4, Priority: 1}},
		{Route: ChannelRoute{ID: 5, Priority: 1}},
	}
	got := orderResolveCandidates(cands, uid)
	// 租户规则内按 priority 升序（3:10 先于 2:100），
	// 之后全局规则按 priority 升序、同优先级按 id 升序（4:1, 5:1, 1:5）。
	wantIDs := []uint64{3, 2, 4, 5, 1}
	if len(got) != len(wantIDs) {
		t.Fatalf("长度异常：%d", len(got))
	}
	for i, want := range wantIDs {
		if got[i].Route.ID != want {
			t.Errorf("第 %d 位应为 id=%d，实际 %d（顺序：%v）",
				i, want, got[i].Route.ID, idsOf(got))
		}
	}
	// 不改输入（纯函数）。
	if cands[0].Route.ID != 1 {
		t.Error("orderResolveCandidates 不得修改入参切片")
	}
}

// idsOf 提取候选的 ID 序列（错误信息用）。
func idsOf(cands []ResolveCandidate) []uint64 {
	out := make([]uint64, len(cands))
	for i := range cands {
		out[i] = cands[i].Route.ID
	}
	return out
}

// TestPaygAvailableMessagesMatchesMemberSide 两端折算判据必须一致。
func TestPaygAvailableMessagesMatchesMemberSide(t *testing.T) {
	acc := &Account{Status: AccountStatusActive, PaygEnabled: true, BillingStatus: BillingStatusOK}
	if got := paygAvailableMessages(acc, 5, 1000); got != 200 {
		t.Errorf("1000 分 ÷ 5 分/条 = 200 条，实际 %d", got)
	}
	if got := paygAvailableMessages(nil, 5, 1000); got != 0 {
		t.Errorf("nil 账户应 0，实际 %d", got)
	}
	if got := paygAvailableMessages(acc, 0, 1000); got != 0 {
		t.Errorf("单价 0 应 0（不做除法），实际 %d", got)
	}
	if got := paygAvailableMessages(acc, 5, -1); got != 0 {
		t.Errorf("负余额应 0，实际 %d", got)
	}
}

// ─────────────────────────────────────────────────────────────
// 响应形状守卫
// ─────────────────────────────────────────────────────────────

// TestAdminRoutesDoNotShadowStaticSegments `/channels/{id}` 不吞 `/channel_routes`。
//
// 两条路径前缀不同（`channels` vs `channel_routes`），但这条断言防止
// 以后有人把路由重命名成 `/channels/routes` 时误伤。
func TestAdminRoutesDoNotShadowStaticSegments(t *testing.T) {
	f := newAdminSmsFixture(t)
	r := newAdminRouter(t, f, adminClaims("1"))
	rec := callAdmin(r, http.MethodGet, "/admin/sms/channel_routes", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("/channel_routes 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	// `/channels/1` 必须走通道详情，而不是把 "1" 当其它含义。
	f.channels.getItem = &Channel{ID: 1, Code: "a", Name: "b", Driver: "c", Enabled: true}
	rec = callAdmin(r, http.MethodGet, "/admin/sms/channels/1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("/channels/1 应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.channels.getID != 1 {
		t.Errorf("通道详情应收到 id=1，实际 %d", f.channels.getID)
	}
}

// TestAdminEmptyListsSerializeAsArrays 空列表必须是 `[]` 而不是 `null`。
func TestAdminEmptyListsSerializeAsArrays(t *testing.T) {
	f := newAdminSmsFixture(t)
	r := newAdminRouter(t, f, adminClaims("1"))
	cases := []struct {
		path       string
		listInData string
	}{
		{"/admin/sms/accounts", "list"},
		{"/admin/sms/templates", "list"},
		{"/admin/sms/monitor/events", "list"},
	}
	for _, c := range cases {
		rec := callAdmin(r, http.MethodGet, c.path, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 应 200，实际 %d", c.path, rec.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s 解析失败: %v", c.path, err)
		}
		data, ok := body["data"].(map[string]any)
		if !ok {
			t.Fatalf("%s data 不是对象", c.path)
		}
		if _, isArr := data[c.listInData].([]any); !isArr {
			t.Errorf("%s 的 %s 必须是数组，实际 %v", c.path, c.listInData, data[c.listInData])
		}
	}
	// 通道与路由是不分页集合：data 直接是数组。
	for _, path := range []string{"/admin/sms/channels", "/admin/sms/channel_routes"} {
		rec := callAdmin(r, http.MethodGet, path, nil)
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s 解析失败: %v", path, err)
		}
		if _, isArr := body["data"].([]any); !isArr {
			t.Errorf("%s 的 data 必须是数组，实际 %v", path, body["data"])
		}
	}
}

// ptrTime 返回时间指针（测试用）。
func ptrTime(t time.Time) *time.Time { return &t }

// Trends 是监控趋势的测试替身。
func (f *fakeMonitorRepo) Trends(_ context.Context, _, _ time.Time) ([]MonitorTrendPoint, error) {
	return f.trends, f.trendsErr
}

// Messages 是消息列表的测试替身。
func (f *fakeMonitorRepo) Messages(
	_ context.Context, _ MonitorMessageFilter, _, _ int,
) ([]MonitorMessage, int64, error) {
	return f.messages, f.msgTotal, f.messagesErr
}

// GetForAdminTemplate 是模板详情读取的测试替身。
func (f *fakeAdminTemplateRepo) GetForAdminTemplate(_ context.Context, id uint64) (*AdminTemplateRecord, error) {
	if f.err != nil {
		return nil, f.err
	}
	for i := range f.records {
		if f.records[i].ID == id {
			cp := f.records[i]
			return &cp, nil
		}
	}
	return nil, ErrTemplateNotFound
}
