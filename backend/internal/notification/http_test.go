package notification

// HTTP 适配层单测。
//
// 用 httptest + 桩能力接口驱动，不碰数据库、不构造域服务。
// 覆盖三类必须守住的边界：
//  1. 身份：claims 缺失 → 401；令牌端不符 → 403；client 端传 user_id → 422；
//     subject 非数字 → 403（绝不回退成 0）。
//  2. 入参：分页越界、非法枚举、非法路径 ID → 422（不是 400/500）。
//  3. 成功路径：状态码、{data,meta,links} 信封、DTO 不泄漏密文与租约字段。
//
// 错误断言用 `errs.Code` 字符串，而不是只看状态码：同一状态码可能对应多个
// 业务码（404 有 PLT_NOT_FOUND 与 NTF_TEMPLATE_NOT_FOUND），只看状态码
// 会把「映射错了码」这类故障放过去。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 桩能力 ──────────────────────────────────────────────────────────────

// stubTemplates 记录收到的查询并返回预置结果。
type stubTemplates struct {
	items []Template
	total int64
	err   error
	got   *TemplateQuery
}

func (s *stubTemplates) ListTemplates(_ context.Context, q *TemplateQuery) ([]Template, int64, error) {
	s.got = q
	return s.items, s.total, s.err
}

// stubDeliveries 记录收到的查询并返回预置结果。
type stubDeliveries struct {
	items []Delivery
	total int64
	err   error
	got   *DeliveryQuery
}

func (s *stubDeliveries) ListDeliveries(_ context.Context, q *DeliveryQuery) ([]Delivery, int64, error) {
	s.got = q
	return s.items, s.total, s.err
}

// stubRetrier 记录收到的 ID 并返回预置结果。
type stubRetrier struct {
	delivery *Delivery
	err      error
	gotID    uint64
	calls    int
}

func (s *stubRetrier) RetryDelivery(_ context.Context, id uint64) (*Delivery, error) {
	s.calls++
	s.gotID = id
	return s.delivery, s.err
}

// stubNoticeReads 记录收到的查询并返回预置结果。
type stubNoticeReads struct {
	items []NoticeRead
	total int64
	err   error
	got   *NoticeReadQuery
}

func (s *stubNoticeReads) ListNoticeReads(_ context.Context, q *NoticeReadQuery) ([]NoticeRead, int64, error) {
	s.got = q
	return s.items, s.total, s.err
}

// testClock 是固定的 UTC 时间，避免断言出现本机时区。
var testClock = time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)

// newTestHandler 构造带四组桩的 handler。
func newTestHandler(t *testing.T, claims *authz.Claims) (*Handler, *stubTemplates, *stubDeliveries, *stubRetrier, *stubNoticeReads) {
	t.Helper()

	tpl := &stubTemplates{}
	dlv := &stubDeliveries{}
	rtr := &stubRetrier{}
	nr := &stubNoticeReads{}

	h, err := NewHandler(HandlerDeps{
		Templates:   tpl,
		Deliveries:  dlv,
		Retrier:     rtr,
		NoticeReads: nr,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if claims == nil {
				return nil, false
			}
			return claims, true
		},
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return h, tpl, dlv, rtr, nr
}

// adminClaims / clientClaims 是常用令牌。
func adminClaims() *authz.Claims {
	return &authz.Claims{Subject: "7", Type: authz.TypAdmin}
}

func clientClaims(sub string) *authz.Claims {
	return &authz.Claims{Subject: sub, Type: authz.TypClient}
}

// serve 发一个请求到 handler 并返回响应。
func serve(h *Handler, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.Routes().ServeHTTP(rec, httptest.NewRequest(method, target, http.NoBody))
	return rec
}

// decodeProblem 解析 RFC 9457 响应体。
func decodeProblem(t *testing.T, rec *httptest.ResponseRecorder) errs.Problem {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("Content-Type = %q, want application/problem+json", ct)
	}
	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("解析 problem body 失败: %v（body=%s）", err, rec.Body.String())
	}
	return p
}

// ── 构造 ────────────────────────────────────────────────────────────────

// TestNewHandlerRejectsMissingDeps 验证 fail-closed：任一依赖缺失即拒绝构造。
func TestNewHandlerRejectsMissingDeps(t *testing.T) {
	claims := func(context.Context) (*authz.Claims, bool) { return nil, false }

	cases := []struct {
		name string
		deps HandlerDeps
	}{
		{"缺 Templates", HandlerDeps{}},
		{"缺 Deliveries", HandlerDeps{Templates: &stubTemplates{}}},
		{"缺 Retrier", HandlerDeps{Templates: &stubTemplates{}, Deliveries: &stubDeliveries{}}},
		{"缺 NoticeReads", HandlerDeps{
			Templates: &stubTemplates{}, Deliveries: &stubDeliveries{}, Retrier: &stubRetrier{},
		}},
		{"缺 ClaimsFrom", HandlerDeps{
			Templates: &stubTemplates{}, Deliveries: &stubDeliveries{},
			Retrier: &stubRetrier{}, NoticeReads: &stubNoticeReads{},
		}},
		{"全缺", HandlerDeps{ClaimsFrom: claims}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := NewHandler(c.deps); err == nil {
				t.Fatal("缺依赖时应拒绝构造")
			}
		})
	}
}

// ── 鉴权 ────────────────────────────────────────────────────────────────

// TestRoutesRequireAuth 验证四条路由在没有 claims 时都返回 401。
//
// 不能是 500：claims 缺失是认证问题，不是服务端 bug；也不能是 403：
// 未认证与已认证无权限必须可区分（前端据此决定跳登录还是提示无权限）。
func TestRoutesRequireAuth(t *testing.T) {
	h, _, _, _, _ := newTestHandler(t, nil)

	cases := []struct{ method, target string }{
		{http.MethodGet, "/admin/notification/templates"},
		{http.MethodGet, "/admin/notification/deliveries"},
		{http.MethodPost, "/admin/notification/deliveries/1/retry"},
		{http.MethodGet, "/client/notifications/notice_reads"},
	}
	for _, c := range cases {
		t.Run(c.method+" "+c.target, func(t *testing.T) {
			rec := serve(h, c.method, c.target)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401（body=%s）", rec.Code, rec.Body.String())
			}
			p := decodeProblem(t, rec)
			if p.Code != errs.CodeIDNUnauthenticated {
				t.Errorf("code = %q, want %q", p.Code, errs.CodeIDNUnauthenticated)
			}
		})
	}
}

// TestAdminRoutesRejectClientToken 验证令牌端不混用。
//
// 用 client 令牌访问管理端必须是 403，而不是「按匿名处理」或放行。
func TestAdminRoutesRejectClientToken(t *testing.T) {
	h, _, _, _, _ := newTestHandler(t, clientClaims("42"))

	cases := []struct{ method, target string }{
		{http.MethodGet, "/admin/notification/templates"},
		{http.MethodGet, "/admin/notification/deliveries"},
		{http.MethodPost, "/admin/notification/deliveries/1/retry"},
	}
	for _, c := range cases {
		t.Run(c.method+" "+c.target, func(t *testing.T) {
			rec := serve(h, c.method, c.target)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403（body=%s）", rec.Code, rec.Body.String())
			}
			if p := decodeProblem(t, rec); p.Code != errs.CodeIDNForbidden {
				t.Errorf("code = %q, want %q", p.Code, errs.CodeIDNForbidden)
			}
		})
	}
}

// TestClientRouteRejectsAdminToken 验证管理端令牌不能读用户私有数据。
func TestClientRouteRejectsAdminToken(t *testing.T) {
	h, _, _, _, _ := newTestHandler(t, adminClaims())

	rec := serve(h, http.MethodGet, "/client/notifications/notice_reads")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestClientRouteRejectsUserIDParam 验证 client 端显式拒绝 user_id。
//
// 这是越权枚举的入口：即使服务层会再强制覆盖，也必须先在这里明确拒绝，
// 否则「筛选没生效」会被误当成正确行为。
func TestClientRouteRejectsUserIDParam(t *testing.T) {
	h, _, _, _, nr := newTestHandler(t, clientClaims("42"))

	rec := serve(h, http.MethodGet, "/client/notifications/notice_reads?user_id=99")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422（body=%s）", rec.Code, rec.Body.String())
	}
	p := decodeProblem(t, rec)
	if p.Code != errs.CodePLTValidationFailed {
		t.Errorf("code = %q", p.Code)
	}
	if len(p.Errors) == 0 || p.Errors[0].Field != fieldUserID {
		t.Errorf("errors = %+v, want field=%s", p.Errors, fieldUserID)
	}
	if nr.got != nil {
		t.Error("参数被拒绝时不应调用服务")
	}
}

// TestClientRouteRejectsNonNumericSubject 验证 subject 非法时 403 而非回退为 0。
func TestClientRouteRejectsNonNumericSubject(t *testing.T) {
	for _, sub := range []string{"", "abc", "0", "-1"} {
		t.Run("sub="+sub, func(t *testing.T) {
			h, _, _, _, nr := newTestHandler(t, clientClaims(sub))
			rec := serve(h, http.MethodGet, "/client/notifications/notice_reads")
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403（body=%s）", rec.Code, rec.Body.String())
			}
			if nr.got != nil {
				t.Error("subject 非法时不应调用服务")
			}
		})
	}
}

// ── 入参校验 ────────────────────────────────────────────────────────────

// TestListEndpointsRejectBadParams 验证非法查询参数一律 422。
func TestListEndpointsRejectBadParams(t *testing.T) {
	cases := []struct {
		name   string
		claims *authz.Claims
		target string
		field  string
	}{
		{"page=0", adminClaims(), "/admin/notification/deliveries?page=0", "page"},
		{"page_size=101", adminClaims(), "/admin/notification/templates?page_size=101", "page_size"},
		{"status 非法", adminClaims(), "/admin/notification/deliveries?status=sent", "status"},
		{"channel 非法", adminClaims(), "/admin/notification/deliveries?channel=push", "channel"},
		{"templates.channel 非法", adminClaims(), "/admin/notification/templates?channel=push", "channel"},
		{"audience 非法", adminClaims(), "/admin/notification/templates?audience=vip", "audience"},
		{"enabled 非法", adminClaims(), "/admin/notification/templates?enabled=yes", "enabled"},
		{"scene_code 非法", adminClaims(), "/admin/notification/templates?scene_code=bad%20code", "scene_code"},
		{"排序字段未登记", adminClaims(), "/admin/notification/deliveries?sort=payload_encrypted", "sort"},
		{"client page 非法", clientClaims("42"), "/client/notifications/notice_reads?page=0", "page"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, _, _, _, _ := newTestHandler(t, c.claims)
			rec := serve(h, http.MethodGet, c.target)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422（body=%s）", rec.Code, rec.Body.String())
			}
			p := decodeProblem(t, rec)
			if p.Code != errs.CodePLTValidationFailed {
				t.Errorf("code = %q, want %q", p.Code, errs.CodePLTValidationFailed)
			}
			if len(p.Errors) == 0 {
				t.Fatalf("422 必须带字段级 errors")
			}
			if p.Errors[0].Field != c.field {
				t.Errorf("field = %q, want %q", p.Errors[0].Field, c.field)
			}
		})
	}
}

// TestRetryRejectsBadPathID 验证路径 ID 非法时 422 且不触碰服务。
func TestRetryRejectsBadPathID(t *testing.T) {
	for _, id := range []string{"abc", "0", "-3", "1.5"} {
		t.Run("id="+id, func(t *testing.T) {
			h, _, _, rtr, _ := newTestHandler(t, adminClaims())
			rec := serve(h, http.MethodPost, "/admin/notification/deliveries/"+id+"/retry")
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422（body=%s）", rec.Code, rec.Body.String())
			}
			if p := decodeProblem(t, rec); p.Errors[0].Field != pathParamID {
				t.Errorf("field = %q, want %q", p.Errors[0].Field, pathParamID)
			}
			if rtr.calls != 0 {
				t.Errorf("服务被调用了 %d 次，应为 0", rtr.calls)
			}
		})
	}
}

// ── 成功路径 ────────────────────────────────────────────────────────────

// TestAdminListTemplatesSuccess 验证模板列表的分页信封与过滤条件透传。
func TestAdminListTemplatesSuccess(t *testing.T) {
	h, tpl, _, _, _ := newTestHandler(t, adminClaims())
	subject := "您的订单已支付"
	tpl.items = []Template{
		{
			ID: 11, Channel: ChannelEmail, Code: "order_paid", Name: "订单支付",
			Audience: AudienceCustomer, SceneCode: strptr("order.paid"),
			Subject: &subject, Content: "订单 {{order_no}} 已支付",
			Variables: []string{"order_no"},
		},
		{
			ID: 12, Channel: ChannelSMS, Code: "code_login", Name: "登录验证码",
			Audience: AudienceUser, Content: "验证码 {{code}}",
			Variables: []string{"code"}, Enabled: true,
		},
	}
	tpl.total = 2

	rec := serve(h, http.MethodGet,
		"/admin/notification/templates?channel=sms&audience=user&scene_code=order.paid&enabled=true&page=2&page_size=10")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}

	// 过滤条件必须原样透传（本层不做语义解释）。
	if tpl.got == nil {
		t.Fatal("服务未被调用")
	}
	if tpl.got.Channel == nil || *tpl.got.Channel != ChannelSMS {
		t.Errorf("channel = %v, want sms", tpl.got.Channel)
	}
	if tpl.got.Audience == nil || *tpl.got.Audience != AudienceUser {
		t.Errorf("audience = %v, want user", tpl.got.Audience)
	}
	if tpl.got.SceneCode != "order.paid" {
		t.Errorf("scene_code = %q", tpl.got.SceneCode)
	}
	if tpl.got.Enabled == nil || !*tpl.got.Enabled {
		t.Errorf("enabled = %v, want true", tpl.got.Enabled)
	}
	if tpl.got.Limit != 10 || tpl.got.Offset != 10 {
		t.Errorf("limit/offset = %d/%d, want 10/10", tpl.got.Limit, tpl.got.Offset)
	}

	var body struct {
		Data struct {
			List     []templateDTO `json:"list"`
			Total    int           `json:"total"`
			Page     int           `json:"page"`
			PageSize int           `json:"page_size"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if len(body.Data.List) != 2 {
		t.Fatalf("data 条数 = %d, want 2", len(body.Data.List))
	}
	if body.Data.Total != 2 || body.Data.Page != 2 || body.Data.PageSize != 10 {
		t.Errorf("meta = %+v", body.Data)
	}
	// ID 必须是字符串（JS 精度），空字符串必须是 null。
	if body.Data.List[0].ID != "11" {
		t.Errorf("id = %q, want \"11\"", body.Data.List[0].ID)
	}
	if body.Data.List[0].Description != nil {
		t.Errorf("空 description 应为 null，实际 %v", *body.Data.List[0].Description)
	}
	if body.Data.List[1].Subject != nil {
		t.Errorf("短信模板 subject 应为 null，实际 %v", *body.Data.List[1].Subject)
	}
	if body.Data.List[1].SceneCode != nil {
		t.Errorf("空 scene_code 应为 null")
	}
}

// httpxMeta 只声明断言用到的分页字段。
type httpxMeta struct {
	Page       int `json:"page"`
	PageSize   int `json:"page_size"`
	Total      int `json:"total"`
	TotalPages int `json:"total_pages"`
}

// TestAdminListDeliveriesSuccess 验证投递列表，并确认密文与租约字段不外泄。
func TestAdminListDeliveriesSuccess(t *testing.T) {
	h, _, dlv, _, _ := newTestHandler(t, adminClaims())
	until := testClock.Add(time.Minute)
	dlv.items = []Delivery{
		{
			ID: 1, RecipientID: 90, RequestKey: "3f2504e0-4f89-41d3-9a0c-0305e82c3301",
			Channel: ChannelSMS, ChannelName: "阿里云短信",
			PayloadEncrypted: "cipher-must-not-leak",
			Status:           DeliveryFailed, Attempts: 5,
			NextAttemptAt: testClock, QueueAfter: testClock,
			LeaseKey: "worker-lease-must-not-leak", LeaseUntil: &until,
			ErrorCode: "timeout",
			CreatedAt: testClock, UpdatedAt: testClock,
		},
	}
	dlv.total = 1

	rec := serve(h, http.MethodGet, "/admin/notification/deliveries?status=failed&channel=sms")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if dlv.got == nil {
		t.Fatal("服务未被调用")
	}
	if dlv.got.Status == nil || *dlv.got.Status != DeliveryFailed {
		t.Errorf("status 过滤未透传: %v", dlv.got.Status)
	}
	if dlv.got.Channel == nil || *dlv.got.Channel != ChannelSMS {
		t.Errorf("channel 过滤未透传: %v", dlv.got.Channel)
	}
	if dlv.got.Limit != adminDefaultPageSize {
		t.Errorf("limit = %d, want %d", dlv.got.Limit, adminDefaultPageSize)
	}

	raw := rec.Body.String()
	for _, forbidden := range []string{"cipher-must-not-leak", "worker-lease-must-not-leak", "payload_encrypted", "lease_key", "lease_until"} {
		if strings.Contains(raw, forbidden) {
			t.Errorf("响应泄漏了内部字段 %q: %s", forbidden, raw)
		}
	}

	var body struct {
		Data struct {
			List []map[string]any `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if len(body.Data.List) != 1 || body.Data.List[0]["id"] != "1" || body.Data.List[0]["recipient_id"] != "90" {
		t.Errorf("data = %+v", body.Data)
	}
	if body.Data.List[0]["status"] != "failed" || body.Data.List[0]["error_code"] != "timeout" {
		t.Errorf("data = %+v", body.Data.List[0])
	}
}

// TestAdminRetryDeliverySuccess 验证重试返回 202 与任务快照。
func TestAdminRetryDeliverySuccess(t *testing.T) {
	h, _, _, rtr, _ := newTestHandler(t, adminClaims())
	rtr.delivery = &Delivery{
		ID: 5, RecipientID: 1, RequestKey: "3f2504e0-4f89-41d3-9a0c-0305e82c3301",
		Channel: ChannelEmail, ChannelName: "SMTP", PayloadEncrypted: "x",
		Status: DeliveryPending, Attempts: 0,
		NextAttemptAt: testClock, QueueAfter: testClock,
		CreatedAt: testClock, UpdatedAt: testClock,
	}

	rec := serve(h, http.MethodPost, "/admin/notification/deliveries/5/retry")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202（body=%s）", rec.Code, rec.Body.String())
	}
	if rtr.gotID != 5 || rtr.calls != 1 {
		t.Errorf("服务收到 id=%d calls=%d", rtr.gotID, rtr.calls)
	}
	if strings.Contains(rec.Body.String(), "payload_encrypted") {
		t.Errorf("重试响应泄漏了密文字段: %s", rec.Body.String())
	}

	var env struct {
		Data deliveryDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	dto := env.Data
	if dto.ID != "5" || dto.Status != string(DeliveryPending) {
		t.Errorf("dto = %+v", dto)
	}
}

// TestAdminRetryDeliveryErrorMapping 验证重试路径的错误码映射。
func TestAdminRetryDeliveryErrorMapping(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   errs.Code
	}{
		{"任务不存在", ErrDeliveryNotFound, http.StatusNotFound, errs.CodePLTNotFound},
		{"租约仍在", ErrLeaseLost, http.StatusBadGateway, errs.CodeNTFDeliveryFailed},
		{"域业务错误原样输出", errs.Newf(errs.CodeNTFDeliveryFailed, "投递 %d 已送达", 5), http.StatusBadGateway, errs.CodeNTFDeliveryFailed},
		{"非业务错误归一 500", errors.New("db down"), http.StatusInternalServerError, errs.CodePLTInternal},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, _, _, rtr, _ := newTestHandler(t, adminClaims())
			rtr.err = c.err

			rec := serve(h, http.MethodPost, "/admin/notification/deliveries/5/retry")
			if rec.Code != c.status {
				t.Fatalf("status = %d, want %d（body=%s）", rec.Code, c.status, rec.Body.String())
			}
			if p := decodeProblem(t, rec); p.Code != c.code {
				t.Errorf("code = %q, want %q", p.Code, c.code)
			}
		})
	}
}

// TestAdminRetryNilDeliveryIsDefect 验证实现缺陷不会被伪装成成功。
func TestAdminRetryNilDeliveryIsDefect(t *testing.T) {
	h, _, _, rtr, _ := newTestHandler(t, adminClaims())
	rtr.delivery = nil // 既无错误也无快照：适配器违约

	rec := serve(h, http.MethodPost, "/admin/notification/deliveries/5/retry")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestClientNoticeReadsSuccess 验证已读列表的用户范围来自 claims。
func TestClientNoticeReadsSuccess(t *testing.T) {
	h, _, _, _, nr := newTestHandler(t, clientClaims("42"))
	nr.items = []NoticeRead{
		{UserID: 42, ArticleID: 900, ReadAt: testClock},
		{UserID: 42, ArticleID: 901, ReadAt: testClock},
	}
	nr.total = 2

	rec := serve(h, http.MethodGet, "/client/notifications/notice_reads?page_size=5")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if nr.got == nil {
		t.Fatal("服务未被调用")
	}
	if nr.got.UserID != 42 {
		t.Errorf("user_id = %d, want 42（必须取自 claims）", nr.got.UserID)
	}
	if nr.got.Limit != 5 || nr.got.Offset != 0 {
		t.Errorf("limit/offset = %d/%d", nr.got.Limit, nr.got.Offset)
	}

	var body struct {
		Data struct {
			List     []map[string]any `json:"list"`
			Total    int              `json:"total"`
			PageSize int              `json:"page_size"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if len(body.Data.List) != 2 {
		t.Fatalf("data 条数 = %d, want 2", len(body.Data.List))
	}
	if body.Data.List[0]["article_id"] != "900" {
		t.Errorf("article_id = %v, want \"900\"", body.Data.List[0]["article_id"])
	}
	if _, leaked := body.Data.List[0]["user_id"]; leaked {
		t.Error("响应不应含 user_id")
	}
	if body.Data.Total != 2 || body.Data.PageSize != 5 {
		t.Errorf("meta = %+v", body.Data)
	}
}

// TestClientNoticeReadsEmptyIsArray 验证空结果序列化为 [] 而非 null。
func TestClientNoticeReadsEmptyIsArray(t *testing.T) {
	h, _, _, _, nr := newTestHandler(t, clientClaims("42"))
	nr.items = nil
	nr.total = 0

	rec := serve(h, http.MethodGet, "/client/notifications/notice_reads")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"list":[]`) {
		t.Errorf("空结果应为 []: %s", rec.Body.String())
	}
	if nr.got.Limit != clientDefaultPageSize {
		t.Errorf("client 默认 page_size = %d, want %d", nr.got.Limit, clientDefaultPageSize)
	}
}

// TestTemplateNotFoundMapping 验证模板域哨兵映射到 NTF_TEMPLATE_NOT_FOUND。
func TestTemplateNotFoundMapping(t *testing.T) {
	h, tpl, _, _, _ := newTestHandler(t, adminClaims())
	tpl.err = ErrTemplateNotFound

	rec := serve(h, http.MethodGet, "/admin/notification/templates")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404（body=%s）", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodeNTFTemplateNotFound {
		t.Errorf("code = %q, want %q", p.Code, errs.CodeNTFTemplateNotFound)
	}
}

// TestPageClamp 验证超大 page 被收敛，不产生负数 OFFSET。
func TestPageClamp(t *testing.T) {
	h, _, dlv, _, _ := newTestHandler(t, adminClaims())

	rec := serve(h, http.MethodGet, "/admin/notification/deliveries?page=999999999")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if dlv.got.Offset < 0 {
		t.Errorf("offset = %d，溢出为负", dlv.got.Offset)
	}
}

// strptr 返回字符串指针。
func strptr(s string) *string { return &s }
