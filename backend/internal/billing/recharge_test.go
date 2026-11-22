package billing

// 充值域（recharge.go / recharge_http.go）的单测。
//
// # 测什么、为什么
//
// 这一层是「只读端点」的对外门面，事故形态不是少个字段，而是：
//
//   - 越权能读到别人的充值单 → 支付单号 + 金额 + 到账时间全部泄露；
//   - 状态翻译在管理端与客户端各写一份 → 同一笔充值两处显示不同状态；
//   - 渠道筛选把 failed 直接当库内值 → 筛出来永远是空列表；
//   - 渠道列表把契约枚举外的 plugin_key 原样下发 → 前端按枚举渲染出空白；
//   - 历史 `option_name` 拼接串（「插件名 - 渠道名」）没剥前缀 →
//     用户端看到插件名（管理端维度）泄露。
//
// 这些都不需要数据库，用内存替身即可精确断言状态码、业务码与文案。

import (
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
	"caiwu/reconstruction/internal/platform/errs"
)

var rechargeTestTime = time.Date(2026, 11, 21, 10, 30, 0, 0, time.UTC)

// ── 测试替身 ────────────────────────────────────────────────────────────

// memRechargeRepo 同时实现管理端与客户端两个仓储接口。
type memRechargeRepo struct {
	items      []RechargeRecord
	listErr    error
	countErr   error
	getErr     error
	lastQuery  *RechargeQuery
	lastLimit  int32
	lastOffset int32
	lastNo     string
}

func (m *memRechargeRepo) ListAdmin(_ context.Context, q *RechargeQuery, limit, offset int32) ([]RechargeRecord, error) {
	m.lastQuery, m.lastLimit, m.lastOffset = q, limit, offset
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.items, nil
}

func (m *memRechargeRepo) CountAdmin(_ context.Context, q *RechargeQuery) (int64, error) {
	m.lastQuery = q
	if m.countErr != nil {
		return 0, m.countErr
	}
	return int64(len(m.items)), nil
}

func (m *memRechargeRepo) GetByPaymentNo(_ context.Context, no string) (*RechargeRecord, error) {
	m.lastNo = no
	if m.getErr != nil {
		return nil, m.getErr
	}
	for i := range m.items {
		if m.items[i].PaymentNo == no {
			rec := m.items[i]
			return &rec, nil
		}
	}
	return nil, nil // 契约：不存在返回 (nil, nil)
}

// memChannelReader 是 RechargeChannelReader 的内存实现。
type memChannelReader struct {
	items []RechargeChannel
	err   error
	calls int
}

func (m *memChannelReader) ListRechargeChannels(context.Context) ([]RechargeChannel, error) {
	m.calls++
	if m.err != nil {
		return nil, m.err
	}
	return m.items, nil
}

// rechargeTestHandler 组装带内存替身的 Handler。
//
// Base 复用同包既有的 `newBillingFake`（其 ClaimsFrom 读 httpClaimsKey），
// 不另造一套基础 Handler：claims→操作人解析只有一份实现，测出来的
// 「解析失败一律 403」才与生产同源。
func rechargeTestHandler(t *testing.T, repo *memRechargeRepo, users UserBriefReader, reader RechargeChannelReader) *RechargeHandler {
	t.Helper()
	base := newBillingFake(t).h
	deps := RechargeDeps{Base: base}
	if repo != nil {
		svc, serr := NewAdminRechargeQueryService(repo, users)
		if serr != nil {
			t.Fatalf("NewAdminRechargeQueryService: %v", serr)
		}
		deps.Admin = svc
		clientSvc, cerr := NewClientRechargeService(repo)
		if cerr != nil {
			t.Fatalf("NewClientRechargeService: %v", cerr)
		}
		deps.Client = clientSvc
	}
	if reader != nil {
		chSvc, cerr := NewRechargeChannelService(reader)
		if cerr != nil {
			t.Fatalf("NewRechargeChannelService: %v", cerr)
		}
		deps.Channels = chSvc
	}
	h, err := NewRechargeHandler(deps)
	if err != nil {
		t.Fatalf("NewRechargeHandler: %v", err)
	}
	return h
}

// rechargeServe 在完整路由上执行一次请求（claims 用同包既有的 httpClaimsKey 注入）。
func rechargeServe(h *RechargeHandler, method, path string, c *authz.Claims) *httptest.ResponseRecorder {
	return rechargeServeBody(h, method, path, "", nil, c)
}

// rechargeServeBody 发送带请求体与请求头的请求。
func rechargeServeBody(
	h *RechargeHandler, method, path, body string,
	headers map[string]string, c *authz.Claims,
) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if c != nil {
		req = req.WithContext(context.WithValue(req.Context(), httpClaimsKey{}, c))
	}
	r := chi.NewRouter()
	h.MountClientRecharges(r)
	h.MountAdminRecharges(r)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// rechargeClientClaims 构造客户端 claims。
func rechargeClientClaims(id string) *authz.Claims {
	return &authz.Claims{Subject: id, Type: authz.TypClient}
}

// rechargeAdminClaims 构造管理端 claims。
func rechargeAdminClaims() *authz.Claims {
	return &authz.Claims{Subject: "9", Type: authz.TypAdmin}
}

// ── 状态与渠道翻译 ──────────────────────────────────────────────────────

// TestRechargeStatusFromDB 库内状态 → 契约枚举的映射必须穷尽且不多产枚举值。
func TestRechargeStatusFromDB(t *testing.T) {
	cases := []struct {
		db     string
		want   RechargeStatus
		wantOK bool
	}{
		{"pending", RechargePending, true},
		{"succeeded", RechargeSucceeded, true},
		// 库内没有 failed：cancelled/refunded 都归到「不会再到账」这一档。
		{"cancelled", RechargeCancelled, true},
		{"refunded", RechargeCancelled, true},
		{"bogus", "", false},
	}
	for _, c := range cases {
		got, ok := RechargeStatusFromDB(c.db)
		if got != c.want || ok != c.wantOK {
			t.Errorf("RechargeStatusFromDB(%q) = (%q, %v)，期望 (%q, %v)", c.db, got, ok, c.want, c.wantOK)
		}
	}
}

// TestRechargeDBStatuses 筛选翻译：failed 与 cancelled 等价，且必须带两档库内值。
func TestRechargeDBStatuses(t *testing.T) {
	pending := RechargePending
	succeeded := RechargeSucceeded
	failed := RechargeFailed
	if got := rechargeDBStatuses(nil); got != nil {
		t.Fatalf("nil 状态应返回 nil（不筛），实际 %v", got)
	}
	if got := rechargeDBStatuses(&pending); len(got) != 1 || got[0] != "pending" {
		t.Fatalf("pending → %v", got)
	}
	if got := rechargeDBStatuses(&succeeded); len(got) != 1 || got[0] != "succeeded" {
		t.Fatalf("succeeded → %v", got)
	}
	for _, st := range []*RechargeStatus{&failed, statusPtr(RechargeCancelled)} {
		got := rechargeDBStatuses(st)
		if len(got) != 2 || got[0] != "cancelled" || got[1] != "refunded" {
			t.Fatalf("%q → %v，期望 [cancelled refunded]", *st, got)
		}
	}
}

func statusPtr(s RechargeStatus) *RechargeStatus { return &s }

// TestRechargeRecordChannelCode 渠道取值优先级与「不猜」原则。
func TestRechargeRecordChannelCode(t *testing.T) {
	cases := []struct {
		name string
		rec  RechargeRecord
		want string
	}{
		{"gateway_key 优先", RechargeRecord{GatewayKey: "yipay", PaymentType: "alipay"}, "yipay"},
		{"gateway_key 为空回落到 payment_type", RechargeRecord{PaymentType: "wechat"}, "wechat"},
		{"都为空返回空串（不猜）", RechargeRecord{}, ""},
		{"契约外取值不返回", RechargeRecord{GatewayKey: "alipay_f2f_x", PaymentType: "wxpay"}, ""},
		{"大写归一", RechargeRecord{GatewayKey: "ALIPAY"}, "alipay"},
	}
	for _, c := range cases {
		if got := c.rec.ChannelCode(); got != c.want {
			t.Errorf("%s：ChannelCode() = %q，期望 %q", c.name, got, c.want)
		}
	}
}

// TestRechargeRecordChannelName 历史拼接串必须剥掉插件名前缀。
func TestRechargeRecordChannelName(t *testing.T) {
	cases := []struct {
		name string
		rec  RechargeRecord
		want string
	}{
		{
			"插件名前缀被剥掉",
			RechargeRecord{OptionNameRaw: "易支付 - 微信", PluginNameRaw: "易支付"},
			"微信",
		},
		{
			"option_name 等于插件名时视为无效并回落",
			RechargeRecord{OptionNameRaw: "易支付", PluginNameRaw: "易支付", GatewayKey: "yipay"},
			"易支付", // 渠道级兜底名（yipay 的 label 恰好也是「易支付」）
		},
		{
			"无 option_name 按网关回落到渠道名",
			RechargeRecord{GatewayKey: "alipay"},
			"支付宝",
		},
		{
			"全空返回空串",
			RechargeRecord{},
			"",
		},
	}
	for _, c := range cases {
		if got := c.rec.ChannelName(); got != c.want {
			t.Errorf("%s：ChannelName() = %q，期望 %q", c.name, got, c.want)
		}
	}
}

// ── 管理端列表 ──────────────────────────────────────────────────────────

// TestAdminRechargeListPassesFilterAndSort 筛选条件必须以库内枚举下推。
func TestAdminRechargeListPassesFilterAndSort(t *testing.T) {
	repo := &memRechargeRepo{items: []RechargeRecord{{
		PaymentID: 1, PaymentNo: "PY1", UserID: 508, AmountCents: 10000,
		DBStatus: "succeeded", GatewayKey: "alipay", CreatedAt: rechargeTestTime,
	}}}
	users := &memUserBriefs{briefs: map[uint64]UserBrief{
		508: {ID: 508, Account: "u508", DisplayName: "客户 508"},
	}}
	h := rechargeTestHandler(t, repo, users, nil)

	rec := rechargeServe(h, http.MethodGet,
		"/admin/recharges?status=failed&channel=alipay&page=2&page_size=5", rechargeAdminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（body=%s）", rec.Code, rec.Body.String())
	}
	if repo.lastQuery == nil {
		t.Fatal("仓储未收到筛选条件")
	}
	// failed 必须翻译成库内的 cancelled + refunded 两档。
	if got := repo.lastQuery.DBStatuses; len(got) != 2 || got[0] != "cancelled" || got[1] != "refunded" {
		t.Fatalf("DBStatuses = %v，期望 [cancelled refunded]", got)
	}
	if repo.lastQuery.GatewayKey == nil || *repo.lastQuery.GatewayKey != "alipay" {
		t.Fatalf("GatewayKey = %v", repo.lastQuery.GatewayKey)
	}
	if repo.lastLimit != 5 || repo.lastOffset != 5 {
		t.Fatalf("分页 = (limit %d, offset %d)，期望 (5, 5)", repo.lastLimit, repo.lastOffset)
	}

	var body struct {
		Data struct {
			List       []adminRechargeDTO `json:"list"`
			Total      int64              `json:"total"`
			Page       int                `json:"page"`
			PageSize   int                `json:"page_size"`
			TotalPages int                `json:"total_pages"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析分页响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if len(body.Data.List) != 1 || body.Data.Total != 1 || body.Data.TotalPages != 1 {
		t.Fatalf("分页载荷异常: %+v", body.Data)
	}
	item := body.Data.List[0]
	if item.User == nil || item.User.Account != "u508" {
		t.Fatalf("会员摘要缺失: %+v", item.User)
	}
	if item.Status != string(RechargeSucceeded) {
		t.Fatalf("status = %q", item.Status)
	}
	// 金额必须是整数分（JSON number，不带小数）。
	if !strings.Contains(rec.Body.String(), `"amount_cents":10000`) {
		t.Fatalf("金额未以整数分输出: %s", rec.Body.String())
	}
}

// TestAdminRechargeListRejectsBadEnum 非法枚举必须是 422，而不是空列表。
func TestAdminRechargeListRejectsBadEnum(t *testing.T) {
	h := rechargeTestHandler(t, &memRechargeRepo{}, &memUserBriefs{}, nil)
	for _, query := range []string{"status=refunded", "channel=balance"} {
		rec := rechargeServe(h, http.MethodGet, "/admin/recharges?"+query, rechargeAdminClaims())
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s：状态码 = %d，期望 422（body=%s）", query, rec.Code, rec.Body.String())
		}
		var p errs.Problem
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
			t.Fatalf("%s：解析 problem 失败: %v", query, err)
		}
		if p.Code != errs.CodePLTValidationFailed {
			t.Fatalf("%s：错误码 = %s", query, p.Code)
		}
	}
}

// TestAdminRechargeListRejectsBadSort 白名单外的排序键必须 422，不得静默回落。
//
// 静默落回的后果不是「顺序不对」而是「另一列上生效」：调用方以为在按金额看，
// 实际拿到的是按 id 排的列表，而这种差异在翻页前看不出来。
func TestAdminRechargeListRejectsBadSort(t *testing.T) {
	repo := &memRechargeRepo{}
	h := rechargeTestHandler(t, repo, &memUserBriefs{}, nil)
	rec := rechargeServe(h, http.MethodGet, "/admin/recharges?sort=amount_cents", rechargeAdminClaims())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("状态码 = %d，期望 422（body=%s）", rec.Code, rec.Body.String())
	}
	if repo.lastQuery != nil {
		t.Fatalf("非法排序不应下推到仓储，实际收到 %+v", repo.lastQuery)
	}
}

// TestAdminRechargeListServiceRejectsBadFilter 用例层同样拒绝非法筛选。
//
// HTTP 层已经挡过一次；这里直接调用服务，钉死「服务层不信任调用方」——
// 否则任何新接线（管理端导出、定时报表）只要漏掉一层校验，
// `rechargeDBStatuses` 就会把非法值翻成 nil，即「不筛」，静默放宽查询范围。
func TestAdminRechargeListServiceRejectsBadFilter(t *testing.T) {
	repo := &memRechargeRepo{}
	svc, err := NewAdminRechargeQueryService(repo, &memUserBriefs{})
	if err != nil {
		t.Fatalf("NewAdminRechargeQueryService: %v", err)
	}

	badStatus := RechargeStatus("refunded")
	if _, err := svc.List(context.Background(), &AdminRechargeFilter{Status: &badStatus}, 1, 20); err == nil {
		t.Fatal("非法状态应被拒绝")
	}
	badChannel := "balance"
	if _, err := svc.List(context.Background(), &AdminRechargeFilter{Channel: &badChannel}, 1, 20); err == nil {
		t.Fatal("非法渠道应被拒绝")
	}
	if repo.lastQuery != nil {
		t.Fatalf("非法筛选不应下推到仓储，实际收到 %+v", repo.lastQuery)
	}

	// 大小写不同的合法渠道要先归一，再下推同一个值。
	upper := "ALIPAY"
	if _, err := svc.List(context.Background(), &AdminRechargeFilter{Channel: &upper}, 1, 20); err != nil {
		t.Fatalf("大写渠道应被接受: %v", err)
	}
	if repo.lastQuery == nil || repo.lastQuery.GatewayKey == nil || *repo.lastQuery.GatewayKey != "alipay" {
		t.Fatalf("渠道未归一后下推: %+v", repo.lastQuery)
	}
}

// TestAdminRechargeListUserBriefErrorIs500 会员摘要读取失败不得吞成空摘要。
func TestAdminRechargeListUserBriefErrorIs500(t *testing.T) {
	repo := &memRechargeRepo{items: []RechargeRecord{{
		PaymentID: 1, PaymentNo: "PY1", UserID: 508, AmountCents: 100,
		DBStatus: "succeeded", CreatedAt: rechargeTestTime,
	}}}
	users := &memUserBriefs{err: errors.New("db down")}
	h := rechargeTestHandler(t, repo, users, nil)
	rec := rechargeServe(h, http.MethodGet, "/admin/recharges", rechargeAdminClaims())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d，期望 500（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestAdminRechargeListRequiresClaims 管理端列表缺 claims 必须 401/403。
//
// 本端点不分页以外没有任何筛选保护，一旦被误挂到公开端就会把
// 「全站充值流水 + 会员账号」匿名暴露。端别由装配层校验，这里是纵深防御。
func TestAdminRechargeListRequiresClaims(t *testing.T) {
	repo := &memRechargeRepo{items: []RechargeRecord{{
		PaymentID: 1, PaymentNo: "PY1", UserID: 508, AmountCents: 100,
		DBStatus: "succeeded", CreatedAt: rechargeTestTime,
	}}}
	h := rechargeTestHandler(t, repo, &memUserBriefs{}, nil)
	rec := rechargeServe(h, http.MethodGet, "/admin/recharges", nil)
	if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("无 claims 状态码 = %d，期望 401/403（body=%s）", rec.Code, rec.Body.String())
	}
	if repo.lastQuery != nil {
		t.Fatalf("未认证请求不得下推到仓储，实际收到 %+v", repo.lastQuery)
	}
}

// TestAdminRechargeListPropagatesStoreError 存储故障不得伪装成空列表。
func TestAdminRechargeListPropagatesStoreError(t *testing.T) {
	repo := &memRechargeRepo{countErr: errors.New("db down")}
	h := rechargeTestHandler(t, repo, &memUserBriefs{}, nil)
	rec := rechargeServe(h, http.MethodGet, "/admin/recharges", rechargeAdminClaims())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d，期望 500（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestAdminRechargeListEmptyIsEmptyArray 空结果必须是 [] 而不是 null。
func TestAdminRechargeListEmptyIsEmptyArray(t *testing.T) {
	h := rechargeTestHandler(t, &memRechargeRepo{}, &memUserBriefs{}, nil)
	rec := rechargeServe(h, http.MethodGet, "/admin/recharges", rechargeAdminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"list":[]`) {
		t.Fatalf("空列表应为 []：%s", rec.Body.String())
	}
}

// ── 客户端详情 ──────────────────────────────────────────────────────────

// TestClientGetRechargeOwnership 跨用户必须与「不存在」同形 404。
func TestClientGetRechargeOwnership(t *testing.T) {
	repo := &memRechargeRepo{items: []RechargeRecord{{
		PaymentID: 7, PaymentNo: "PY-OWNED", UserID: 508, AmountCents: 5000,
		DBStatus: "pending", GatewayKey: "wechat", CreatedAt: rechargeTestTime,
	}}}
	h := rechargeTestHandler(t, repo, &memUserBriefs{}, nil)

	// 本人：200。
	rec := rechargeServe(h, http.MethodGet, "/client/recharges/PY-OWNED", rechargeClientClaims("508"))
	if rec.Code != http.StatusOK {
		t.Fatalf("本人查询状态码 = %d（body=%s）", rec.Code, rec.Body.String())
	}
	if repo.lastNo != "PY-OWNED" {
		t.Fatalf("仓储收到的单号 = %q", repo.lastNo)
	}

	// 别人：404，且与「不存在」同码同 detail（**instance 天然是请求路径**，
	// 两个不同 URL 不可能一致，只断言除此之外的全部字段相同）。
	other := rechargeServe(h, http.MethodGet, "/client/recharges/PY-OWNED", rechargeClientClaims("999"))
	missing := rechargeServe(h, http.MethodGet, "/client/recharges/PY-ABSENT", rechargeClientClaims("508"))
	if other.Code != http.StatusNotFound || missing.Code != http.StatusNotFound {
		t.Fatalf("越权 %d / 不存在 %d，都应 404", other.Code, missing.Code)
	}
	var otherP, missingP errs.Problem
	if err := json.Unmarshal(other.Body.Bytes(), &otherP); err != nil {
		t.Fatalf("解析越权 problem 失败: %v", err)
	}
	if err := json.Unmarshal(missing.Body.Bytes(), &missingP); err != nil {
		t.Fatalf("解析不存在 problem 失败: %v", err)
	}
	otherP.Instance, missingP.Instance = "", ""
	otherJSON, _ := json.Marshal(otherP)
	missingJSON, _ := json.Marshal(missingP)
	if string(otherJSON) != string(missingJSON) {
		t.Fatalf("越权与不存在的响应（除 instance 外）必须一致：\n%s\n%s", otherJSON, missingJSON)
	}
}

// TestClientGetRechargeRequiresClaims 无 claims 一律 401/403，绝不回退到 0。
func TestClientGetRechargeRequiresClaims(t *testing.T) {
	h := rechargeTestHandler(t, &memRechargeRepo{}, &memUserBriefs{}, nil)
	rec := rechargeServe(h, http.MethodGet, "/client/recharges/PY1", nil)
	if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("无 claims 状态码 = %d，期望 401/403（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestClientGetRechargeBadSubjectIsForbidden claims 存在但主体不是正整数时必须是 403。
//
// 这条与「无 claims」分开测：回退到 0 会让服务层把它当成系统发起，
// 等于把匿名请求提权——401 与 403 的区分正是「有没有令牌」与
// 「令牌主体是否可用」两个不同事实。
func TestClientGetRechargeBadSubjectIsForbidden(t *testing.T) {
	repo := &memRechargeRepo{items: []RechargeRecord{{
		PaymentID: 7, PaymentNo: "PY-1", UserID: 508, AmountCents: 100,
		DBStatus: "succeeded", CreatedAt: rechargeTestTime,
	}}}
	h := rechargeTestHandler(t, repo, &memUserBriefs{}, nil)
	for _, sub := range []string{"", "0", "abc", "  "} {
		rec := rechargeServe(h, http.MethodGet, "/client/recharges/PY-1", rechargeClientClaims(sub))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("主体 %q：状态码 = %d，期望 403（body=%s）", sub, rec.Code, rec.Body.String())
		}
	}
	// 主体非法时**不得**触达仓储：否则等于用一个可猜测的主体做了越权探测。
	if repo.lastNo != "" {
		t.Fatalf("非法主体不应下推到仓储，实际查询 %q", repo.lastNo)
	}
}

// TestClientGetRechargeNoPluginNameLeak 用户端响应不得出现插件名/通道快照列。
//
// `plugin_name` / `option_name` 是管理端与日志维度：下发会让会员看到
// 「装的是哪个插件」，也把历史拼接串（「插件名 - 渠道名」）原样泄给前端。
// 这里按 JSON 键集合断言，而不是断言「字段为空」——字段本就不该出现。
func TestClientGetRechargeNoPluginNameLeak(t *testing.T) {
	repo := &memRechargeRepo{items: []RechargeRecord{{
		PaymentID: 7, PaymentNo: "PY-1", UserID: 508, AmountCents: 100,
		DBStatus: "succeeded", GatewayKey: "yipay",
		PluginNameRaw: "易支付插件", OptionNameRaw: "易支付插件 - 微信",
		CreatedAt: rechargeTestTime,
	}}}
	h := rechargeTestHandler(t, repo, &memUserBriefs{}, nil)
	rec := rechargeServe(h, http.MethodGet, "/client/recharges/PY-1", rechargeClientClaims("508"))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d（body=%s）", rec.Code, rec.Body.String())
	}
	var top struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &top); err != nil {
		t.Fatalf("解析失败: %v（body=%s）", err, rec.Body.String())
	}
	for _, banned := range []string{"plugin_name", "option_name", "plugin_key"} {
		if _, ok := top.Data[banned]; ok {
			t.Fatalf("用户端响应不得包含 %q：%s", banned, rec.Body.String())
		}
	}
	// 渠道仍要按契约枚举下发（yipay 在枚举内），且不得是拼接串。
	var ch string
	if raw, ok := top.Data["channel"]; ok {
		if err := json.Unmarshal(raw, &ch); err != nil {
			t.Fatalf("channel 字段解析失败: %v", err)
		}
	}
	if ch != "yipay" {
		t.Fatalf("channel = %q，期望 yipay（拼接串不得进入该字段）", ch)
	}
}

// TestClientGetRechargeStoreErrorIs500 存储故障不得转成 404。
func TestClientGetRechargeStoreErrorIs500(t *testing.T) {
	repo := &memRechargeRepo{getErr: errors.New("db down")}
	h := rechargeTestHandler(t, repo, &memUserBriefs{}, nil)
	rec := rechargeServe(h, http.MethodGet, "/client/recharges/PY1", rechargeClientClaims("508"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d，期望 500（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestClientGetRechargeValidationBounds 单号的空/空白/超长边界必须是 422。
//
// 超长的意义不只是「省一次查询」：`payment_no` 是 VARCHAR(40)，
// 把 41+ 字符透传到 SQL 只会得到「看起来像不存在」的 404，
// 而真实原因是参数不合约——两者应当可区分。
func TestClientGetRechargeValidationBounds(t *testing.T) {
	repo := &memRechargeRepo{}
	svc, err := NewClientRechargeService(repo)
	if err != nil {
		t.Fatalf("NewClientRechargeService: %v", err)
	}
	for _, no := range []string{"", "   ", strings.Repeat("X", rechargePaymentNoMaxLen+1)} {
		if _, err := svc.Get(context.Background(), 508, no); err == nil {
			t.Fatalf("单号 %q 应被拒绝", no)
		}
	}
	if repo.lastNo != "" {
		t.Fatalf("非法单号不应下推到仓储，实际 %q", repo.lastNo)
	}
	// 恰好 40 字符是合法边界：应通过参数校验并走到仓储（替身里不存在此单，
	// 因此得到 ErrRechargeNotFound 而不是参数错误）。
	_, err = svc.Get(context.Background(), 508, strings.Repeat("X", rechargePaymentNoMaxLen))
	if !errors.Is(err, ErrRechargeNotFound) {
		t.Fatalf("40 字符单号应通过校验并落到「不存在」，实际 %v", err)
	}
	// userID=0 必须拒绝（0 会被当成系统）。
	if _, err := svc.Get(context.Background(), 0, "PY1"); err == nil {
		t.Fatal("userID=0 应被拒绝")
	}
}

// TestClientGetRechargePathDecoding 路径参数前后空白必须被修剪后再查询。
func TestClientGetRechargePathDecoding(t *testing.T) {
	repo := &memRechargeRepo{items: []RechargeRecord{{
		PaymentID: 7, PaymentNo: "PY-1", UserID: 508, AmountCents: 100,
		DBStatus: "succeeded", CreatedAt: rechargeTestTime,
	}}}
	h := rechargeTestHandler(t, repo, &memUserBriefs{}, nil)
	rec := rechargeServe(h, http.MethodGet, "/client/recharges/%20PY-1%20", rechargeClientClaims("508"))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（body=%s）", rec.Code, rec.Body.String())
	}
	if repo.lastNo != "PY-1" {
		t.Fatalf("仓储收到的单号 = %q，期望已修剪为 PY-1", repo.lastNo)
	}
}

// TestClientGetRechargeRefundedShownAsCancelled 库内 refunded 按 cancelled 下发。
//
// 契约枚举没有 refunded；原样下发会让前端按枚举渲染成空白标签。
func TestClientGetRechargeRefundedShownAsCancelled(t *testing.T) {
	repo := &memRechargeRepo{items: []RechargeRecord{{
		PaymentID: 7, PaymentNo: "PY-R", UserID: 508, AmountCents: 100,
		DBStatus: "refunded", CreatedAt: rechargeTestTime,
	}}}
	h := rechargeTestHandler(t, repo, &memUserBriefs{}, nil)
	rec := rechargeServe(h, http.MethodGet, "/client/recharges/PY-R", rechargeClientClaims("508"))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var body struct {
		Data rechargeDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v（body=%s）", err, rec.Body.String())
	}
	if body.Data.Status != string(RechargeCancelled) {
		t.Fatalf("status = %q，期望 cancelled", body.Data.Status)
	}
}

// TestAdminRechargeListPagingBounds 分页边界：page=0 与 page_size=101 都是 422。
func TestAdminRechargeListPagingBounds(t *testing.T) {
	h := rechargeTestHandler(t, &memRechargeRepo{}, &memUserBriefs{}, nil)
	for _, query := range []string{"page=0", "page_size=0", "page_size=101", "page=abc"} {
		rec := rechargeServe(h, http.MethodGet, "/admin/recharges?"+query, rechargeAdminClaims())
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s：状态码 = %d，期望 422（body=%s）", query, rec.Code, rec.Body.String())
		}
	}
}

// TestAdminRechargeListMultiSortRejected 多字段排序必须 422（本域只支持单列）。
func TestAdminRechargeListMultiSortRejected(t *testing.T) {
	h := rechargeTestHandler(t, &memRechargeRepo{}, &memUserBriefs{}, nil)
	rec := rechargeServe(h, http.MethodGet,
		"/admin/recharges?sort=-created_at,id", rechargeAdminClaims())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("状态码 = %d，期望 422（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestAdminRechargeListSortDesc 排序方向必须原样落到仓储。
func TestAdminRechargeListSortDesc(t *testing.T) {
	repo := &memRechargeRepo{}
	h := rechargeTestHandler(t, repo, &memUserBriefs{}, nil)
	rec := rechargeServe(h, http.MethodGet,
		"/admin/recharges?sort=-created_at", rechargeAdminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d（body=%s）", rec.Code, rec.Body.String())
	}
	if repo.lastQuery == nil || repo.lastQuery.SortBy != AdminSortByCreatedAt || !repo.lastQuery.SortDesc {
		t.Fatalf("排序未正确下推: %+v", repo.lastQuery)
	}
}

// TestAdminRechargeListNoUserBriefFallsBackNil 会员已注销时 user 为 null，不伪造空账号。
func TestAdminRechargeListNoUserBriefFallsBackNil(t *testing.T) {
	repo := &memRechargeRepo{items: []RechargeRecord{{
		PaymentID: 1, PaymentNo: "PY1", UserID: 999, AmountCents: 100,
		DBStatus: "succeeded", CreatedAt: rechargeTestTime,
	}}}
	h := rechargeTestHandler(t, repo, &memUserBriefs{}, nil)
	rec := rechargeServe(h, http.MethodGet, "/admin/recharges", rechargeAdminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Data struct {
			List []map[string]any `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v（body=%s）", err, rec.Body.String())
	}
	if len(body.Data.List) != 1 {
		t.Fatalf("条数 = %d", len(body.Data.List))
	}
	if v, ok := body.Data.List[0]["user"]; !ok || v != nil {
		t.Fatalf("缺失会员应下发 user=null，实际 %#v", v)
	}
}

// TestClientCreateRechargeUnwiredGatewayIs501 网关未接入时 POST 必须显式 501。
//
// 历史背景：本端点曾长期保持「未注册」，理由是没有预下单/到账链路，
// 挂一个「一定能创建但永远不到账」的端点比不挂更糟。现在的口径变成：
//
//   - **路由必须存在**（spec 已标 `x-implemented: true`；从路由表消失会让
//     客户端把「能力未接入」误判成「路径写错」）；
//   - **未接入网关时返回 501 并说明缺什么**，且在**写任何东西之前**拒绝
//     （不能先建账单再失败，那会留下孤儿未付账单）。
//
// 本用例把这两条一起钉死：状态码必须是 501（不是 404/405/503），
// 且响应里必须点明需要装配什么。
func TestClientCreateRechargeUnwiredGatewayIs501(t *testing.T) {
	h := rechargeTestHandler(t, &memRechargeRepo{}, &memUserBriefs{}, &memChannelReader{})
	body := `{"amount_cents":10000,"channel":"alipay"}`

	// **缺幂等键时必须 422**（参数校验先于能力检查：资金写操作连幂等键都没有
	// 就不该走到「网关是否接入」那一步）。
	noKey := rechargeServeBody(h, http.MethodPost, "/client/recharges", body,
		map[string]string{}, rechargeClientClaims("508"))
	if noKey.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺幂等键应 422，实际 %d（body=%s）", noKey.Code, noKey.Body.String())
	}

	// 带幂等键、参数合法，但本部署没有 Placer → 501。
	rec := rechargeServeBody(h, http.MethodPost, "/client/recharges", body,
		map[string]string{IdempotencyHeader: "recharge-test-key-0001"},
		rechargeClientClaims("508"))
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("网关未接入时状态码 = %d，期望 501（body=%s）", rec.Code, rec.Body.String())
	}
	// 未接入时不得建账单：内存仓储必须没被写过（这里只能断言没有 200/201 的副作用，
	// 写入路径由 TestRechargeCreate* 用显式替身验证）。
	if strings.Contains(rec.Body.String(), `"payment_no"`) {
		t.Fatalf("501 响应不应含 payment_no: %s", rec.Body.String())
	}
	var p map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("body 不是 JSON: %v（%s）", err, rec.Body.String())
	}
	if code, _ := p["code"].(string); code != string(errs.CodePLTNotImplemented) {
		t.Fatalf("业务码 = %q，期望 %q", code, errs.CodePLTNotImplemented)
	}
	detail, _ := p["detail"].(string)
	if !strings.Contains(detail, "网关") {
		t.Fatalf("detail 必须点明缺网关能力，实际 %q", detail)
	}
}

// ── 客户端渠道 ──────────────────────────────────────────────────────────

// TestClientListRechargeChannels 归一化、去重、跳过契约外取值。
func TestClientListRechargeChannels(t *testing.T) {
	reader := &memChannelReader{items: []RechargeChannel{
		{Code: "alipay", Name: "支付宝插件", Enabled: true},
		{Code: "ali_pay", Name: "重复的支付宝", Enabled: true}, // 历史别名，归一后重复
		{Code: "yipay", Name: "", Enabled: true},         // 名称缺失 → 兜底
		{Code: "bogus_gateway", Name: "未登记", Enabled: true},
		{Code: "wechat", Name: "微信支付", Enabled: true},
	}}
	h := rechargeTestHandler(t, nil, nil, reader)

	rec := rechargeServe(h, http.MethodGet, "/client/recharges/channels", rechargeClientClaims("508"))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Data []rechargeChannelDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v（body=%s）", err, rec.Body.String())
	}
	if len(body.Data) != 3 {
		t.Fatalf("渠道数 = %d，期望 3（alipay/yipay/wechat）：%+v", len(body.Data), body.Data)
	}
	want := []string{"alipay", "yipay", "wechat"}
	for i, code := range want {
		if body.Data[i].Code != code {
			t.Fatalf("第 %d 个渠道 = %q，期望 %q", i, body.Data[i].Code, code)
		}
		if !body.Data[i].Enabled {
			t.Fatalf("%s 应 enabled", code)
		}
	}
	if body.Data[0].Name != "支付宝插件" {
		t.Fatalf("首个渠道名 = %q（插件名优先）", body.Data[0].Name)
	}
	if body.Data[1].Name != "易支付" {
		t.Fatalf("yipay 名称缺失时应兜底为「易支付」，实际 %q", body.Data[1].Name)
	}
}

// TestClientListRechargeChannelsRequiresClaims 渠道列表仍要求已认证。
//
// 渠道清单与用户无关，但路由属于 `/client` 分组。若装配层失误把它挂进
// 公开端，缺 claims 的请求必须 401——匿名可读会让「本部署装了哪些支付插件」
// 变成无需令牌的情报面。
func TestClientListRechargeChannelsRequiresClaims(t *testing.T) {
	reader := &memChannelReader{items: []RechargeChannel{{Code: "alipay", Name: "支付宝", Enabled: true}}}
	h := rechargeTestHandler(t, nil, nil, reader)

	// 无令牌 → 401。
	rec := rechargeServe(h, http.MethodGet, "/client/recharges/channels", nil)
	if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("无 claims 状态码 = %d，期望 401/403（body=%s）", rec.Code, rec.Body.String())
	}
	// 有令牌但主体不可用 → 403（不得回退到 0）。
	for _, sub := range []string{"", "0", "abc"} {
		bad := rechargeServe(h, http.MethodGet, "/client/recharges/channels", rechargeClientClaims(sub))
		if bad.Code != http.StatusForbidden {
			t.Fatalf("主体 %q：状态码 = %d，期望 403（body=%s）", sub, bad.Code, bad.Body.String())
		}
	}
	if reader.calls != 0 {
		t.Fatalf("未认证请求不得触达渠道读取器，实际调用 %d 次", reader.calls)
	}
}

// TestClientListRechargeChannelsEmpty 无启用插件时返回空数组（不是 null，也不是错误）。
func TestClientListRechargeChannelsEmpty(t *testing.T) {
	h := rechargeTestHandler(t, nil, nil, &memChannelReader{})
	rec := rechargeServe(h, http.MethodGet, "/client/recharges/channels", rechargeClientClaims("508"))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Fatalf("空渠道应为 []：%s", rec.Body.String())
	}
}

// TestClientListRechargeChannelsEnvelopeShape 渠道列表的 data 必须是**数组本身**。
//
// 这是本域唯一一个「不分页集合」，最容易在后续维护中被"统一"成
// `map[string]any{"data": items}`——那样 WriteJSON 会走普通成功信封分支，
// 产出 `{"code":0,"message":"ok","data":{"data":[...]}}` 的**双层 data**，
// 前端读 `body.data` 拿到对象而不是数组，直接崩在 `.map` 上。
//
// 现有断言 `strings.Contains(body, `"data":[]`)` 抓不住这种回归
// （双层形状的序列化结果同样包含该子串），因此这里按 JSON 结构精确断言。
func TestClientListRechargeChannelsEnvelopeShape(t *testing.T) {
	h := rechargeTestHandler(t, nil, nil, &memChannelReader{items: []RechargeChannel{
		{Code: "alipay", Name: "支付宝", Enabled: true},
	}})
	rec := rechargeServe(h, http.MethodGet, "/client/recharges/channels", rechargeClientClaims("508"))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d（body=%s）", rec.Code, rec.Body.String())
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &top); err != nil {
		t.Fatalf("解析顶层失败: %v（body=%s）", err, rec.Body.String())
	}
	raw, ok := top["data"]
	if !ok {
		t.Fatalf("缺少 data 字段: %s", rec.Body.String())
	}
	var arr []rechargeChannelDTO
	if err := json.Unmarshal(raw, &arr); err != nil {
		t.Fatalf("data 必须是数组（双层 data 会让前端读不到列表）: %v（data=%s）", err, raw)
	}
	if len(arr) != 1 || arr[0].Code != "alipay" {
		t.Fatalf("渠道载荷异常: %+v", arr)
	}
}

// TestClientListRechargeChannelsErrorIs500 读插件失败必须报错，而不是静默空列表。
func TestClientListRechargeChannelsErrorIs500(t *testing.T) {
	h := rechargeTestHandler(t, nil, nil, &memChannelReader{err: errors.New("db down")})
	rec := rechargeServe(h, http.MethodGet, "/client/recharges/channels", rechargeClientClaims("508"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d，期望 500（body=%s）", rec.Code, rec.Body.String())
	}
}

// ── 构造器 fail-closed ──────────────────────────────────────────────────

// TestRechargeConstructorsFailClosed 所有构造器都必须拒绝 nil 依赖。
func TestRechargeConstructorsFailClosed(t *testing.T) {
	if _, err := NewAdminRechargeQueryService(nil, &memUserBriefs{}); err == nil {
		t.Fatal("nil 仓储应被拒绝")
	}
	if _, err := NewAdminRechargeQueryService(&memRechargeRepo{}, nil); err == nil {
		t.Fatal("nil 会员摘要应被拒绝")
	}
	if _, err := NewClientRechargeService(nil); err == nil {
		t.Fatal("nil 仓储应被拒绝")
	}
	if _, err := NewRechargeChannelService(nil); err == nil {
		t.Fatal("nil 渠道读取器应被拒绝")
	}
	if _, err := NewRechargeHandler(RechargeDeps{}); err == nil {
		t.Fatal("nil Base 应被拒绝")
	}
}
