package notification

// 消息中心（client/notices · client/notifications · client/help_articles）单测。
//
// 用 httptest + 桩 ClientInbox 驱动，不碰数据库。覆盖四类必须守住的边界：
//
//  1. 身份：claims 缺失 → 401；admin 令牌 → 403；subject 非数字 → 403；
//     client 端传 user_id → 422（绝不静默忽略）。
//  2. 入参：分页越界、非法 unread_only、非法路径 ID、q 超长、
//     category_id 非法 → 一律 422（不是 400/500）。
//  3. 成功路径：状态码、{data,meta,links} 信封、DTO 字段形状
//     （ID 字符串、空串为 null、kind 固定 notice、publish_at 非 null）。
//  4. 故障与越权：公告不可见 → 404 CNT_ARTICLE_NOT_FOUND（不是 403，
//     否则泄露「它存在但你不行」）；实现缺陷（返回 nil）→ 500。
//
// 错误断言用 `errs.Code` 字符串而不是只看状态码：同一状态码可能对应多个业务码，
// 只看状态码会把「映射错了码」这类故障放过去。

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

// stubInbox 记录收到的查询并返回预置结果。
//
// 每个方法的调用次数单独记录：身份/参数被拒绝时**不得调用服务**，
// 「没调用」与「调用了但参数错」是两种完全不同的缺陷。
type stubInbox struct {
	notices      []Notice
	noticesTotal int64
	noticesErr   error
	gotNoticeQ   *NoticeQuery
	noticeCalls  int

	notice       *Notice
	noticeErr    error
	gotNoticeID  uint64
	gotNoticeUID uint64
	getCalls     int

	markReadErr   error
	markReadUID   uint64
	markReadID    uint64
	markReadCalls int

	markAllErr   error
	markAllUID   uint64
	markAllCalls int

	notifications      []InboxMessage
	notificationsTotal int64
	notificationsErr   error
	gotNotificationQ   *InboxQuery
	notificationCalls  int

	counts      UnreadCounts
	countErr    error
	gotCountUID uint64
	countCalls  int

	help      []HelpArticle
	helpTotal int64
	helpErr   error
	gotHelpQ  *HelpArticleQuery
	helpCalls int

	feed      []FeedItem
	feedTotal int64
	feedErr   error
	gotFeedQ  *FeedQuery
	feedCalls int

	markNotifErr   error
	markNotifUID   uint64
	markNotifID    uint64
	markNotifCalls int
}

func (s *stubInbox) ListNotices(_ context.Context, q *NoticeQuery) ([]Notice, int64, error) {
	s.noticeCalls++
	s.gotNoticeQ = q
	return s.notices, s.noticesTotal, s.noticesErr
}

func (s *stubInbox) GetNotice(_ context.Context, userID, noticeID uint64) (*Notice, error) {
	s.getCalls++
	s.gotNoticeUID, s.gotNoticeID = userID, noticeID
	return s.notice, s.noticeErr
}

func (s *stubInbox) MarkNoticeRead(_ context.Context, userID, noticeID uint64) error {
	s.markReadCalls++
	s.markReadUID, s.markReadID = userID, noticeID
	return s.markReadErr
}

func (s *stubInbox) MarkAllNoticesRead(_ context.Context, userID uint64) error {
	s.markAllCalls++
	s.markAllUID = userID
	return s.markAllErr
}

func (s *stubInbox) ListNotifications(_ context.Context, q *InboxQuery) ([]InboxMessage, int64, error) {
	s.notificationCalls++
	s.gotNotificationQ = q
	return s.notifications, s.notificationsTotal, s.notificationsErr
}

func (s *stubInbox) CountUnread(_ context.Context, userID uint64) (UnreadCounts, error) {
	s.countCalls++
	s.gotCountUID = userID
	return s.counts, s.countErr
}

func (s *stubInbox) ListHelpArticles(_ context.Context, q *HelpArticleQuery) ([]HelpArticle, int64, error) {
	s.helpCalls++
	s.gotHelpQ = q
	return s.help, s.helpTotal, s.helpErr
}

func (s *stubInbox) ListFeed(_ context.Context, q *FeedQuery) ([]FeedItem, int64, error) {
	s.feedCalls++
	s.gotFeedQ = q
	return s.feed, s.feedTotal, s.feedErr
}

func (s *stubInbox) MarkNotificationRead(_ context.Context, userID, notificationID uint64) error {
	s.markNotifCalls++
	s.markNotifUID, s.markNotifID = userID, notificationID
	return s.markNotifErr
}

// totalCalls 汇总所有桩方法的调用次数。
//
// 身份/参数被拒绝时**不得调用服务**：「没调用」与「调用了但参数错」是两种
// 完全不同的缺陷。新增端点后忘记把方法计入本函数，会让这类断言静默失效。
func (s *stubInbox) totalCalls() int {
	return s.noticeCalls + s.getCalls + s.markReadCalls + s.markAllCalls +
		s.notificationCalls + s.countCalls + s.helpCalls +
		s.feedCalls + s.markNotifCalls
}

// noticeClock 是固定的 UTC 时间，避免断言出现本机时区。
var noticeClock = time.Date(2026, 11, 20, 9, 30, 0, 0, time.UTC)

// newNoticeHandler 构造带桩的 handler。
func newNoticeHandler(t *testing.T, claims *authz.Claims) (*NoticeHandler, *stubInbox) {
	t.Helper()
	inbox := &stubInbox{}
	h, err := NewNoticeHandler(NoticeHandlerDeps{
		Inbox: inbox,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if claims == nil {
				return nil, false
			}
			return claims, true
		},
	})
	if err != nil {
		t.Fatalf("NewNoticeHandler: %v", err)
	}
	return h, inbox
}

// serveNotice 发一个请求到 handler 并返回响应。
func serveNotice(h *NoticeHandler, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.Routes().ServeHTTP(rec, httptest.NewRequest(method, target, http.NoBody))
	return rec
}

// noticeClientClaims 是常用 client 令牌。
func noticeClientClaims(sub string) *authz.Claims {
	return &authz.Claims{Subject: sub, Type: authz.TypClient}
}

// noticeAdminClaims 是常用 admin 令牌。
func noticeAdminClaims() *authz.Claims {
	return &authz.Claims{Subject: "7", Type: authz.TypAdmin}
}

// decodeNoticeProblem 解析 RFC 9457 响应体并断言 Content-Type。
func decodeNoticeProblem(t *testing.T, rec *httptest.ResponseRecorder) errs.Problem {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("Content-Type = %q, want application/problem+json（body=%s）", ct, rec.Body.String())
	}
	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("解析 problem body 失败: %v（body=%s）", err, rec.Body.String())
	}
	return p
}

// allNoticeRoutes 是本 handler 全部端点的方法与路径（用于身份类断言）。
//
// 路径**以 spec 为准**：`read_state` / `read_all` / `unread_count` 是
// 新契约的固定段，不是旧系统的 `read-state` / `mark-all-read`。
func allNoticeRoutes() []struct{ method, target string } {
	return []struct{ method, target string }{
		{http.MethodGet, "/client/notices"},
		{http.MethodGet, "/client/notices/12"},
		{http.MethodPut, "/client/notices/12/read_state"},
		{http.MethodPost, "/client/notices/read_all"},
		{http.MethodGet, "/client/notifications"},
		{http.MethodGet, "/client/notifications/feed"},
		{http.MethodPut, "/client/notifications/12/read_state"},
		{http.MethodGet, "/client/notifications/unread_count"},
		{http.MethodGet, "/client/help_articles"},
	}
}

// ── 构造 ────────────────────────────────────────────────────────────────

// TestNewNoticeHandlerRejectsMissingDeps 验证 fail-closed：任一依赖缺失即拒绝。
func TestNewNoticeHandlerRejectsMissingDeps(t *testing.T) {
	claims := func(context.Context) (*authz.Claims, bool) { return nil, false }

	cases := []struct {
		name string
		deps NoticeHandlerDeps
	}{
		{"缺 Inbox", NoticeHandlerDeps{ClaimsFrom: claims}},
		{"缺 ClaimsFrom", NoticeHandlerDeps{Inbox: &stubInbox{}}},
		{"全缺", NoticeHandlerDeps{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := NewNoticeHandler(c.deps); err == nil {
				t.Fatal("缺依赖时应拒绝构造")
			}
		})
	}
}

// ── 鉴权 ────────────────────────────────────────────────────────────────

// TestNoticeRoutesRequireAuth 验证七条路由在无 claims 时都返回 401。
//
// 不能是 500（认证问题不是服务端 bug），也不能是 403
// （未认证与已认证无权限必须可区分，前端据此决定跳登录还是提示无权限）。
func TestNoticeRoutesRequireAuth(t *testing.T) {
	h, inbox := newNoticeHandler(t, nil)

	for _, c := range allNoticeRoutes() {
		t.Run(c.method+" "+c.target, func(t *testing.T) {
			rec := serveNotice(h, c.method, c.target)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401（body=%s）", rec.Code, rec.Body.String())
			}
			if p := decodeNoticeProblem(t, rec); p.Code != errs.CodeIDNUnauthenticated {
				t.Errorf("code = %q, want %q", p.Code, errs.CodeIDNUnauthenticated)
			}
		})
	}

	if n := inbox.totalCalls(); n != 0 {
		t.Errorf("未认证时不应调用服务，实际调用 %d 次", n)
	}
}

// TestNoticeRoutesRejectAdminToken 验证管理端令牌不能读用户私有数据。
func TestNoticeRoutesRejectAdminToken(t *testing.T) {
	h, _ := newNoticeHandler(t, noticeAdminClaims())

	for _, c := range allNoticeRoutes() {
		t.Run(c.method+" "+c.target, func(t *testing.T) {
			rec := serveNotice(h, c.method, c.target)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403（body=%s）", rec.Code, rec.Body.String())
			}
			if p := decodeNoticeProblem(t, rec); p.Code != errs.CodeIDNForbidden {
				t.Errorf("code = %q, want %q", p.Code, errs.CodeIDNForbidden)
			}
		})
	}
}

// TestNoticeRoutesRejectUserIDParam 验证 client 端显式拒绝 user_id。
//
// 这是越权枚举的入口：即使仓储层会强制用 claims 覆盖，也必须先在这里明确拒绝，
// 否则「筛选没生效」会被误当成正确行为。
func TestNoticeRoutesRejectUserIDParam(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))

	for _, c := range allNoticeRoutes() {
		target := c.target + "?user_id=99"
		t.Run(c.method+" "+c.target, func(t *testing.T) {
			rec := serveNotice(h, c.method, target)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422（body=%s）", rec.Code, rec.Body.String())
			}
			p := decodeNoticeProblem(t, rec)
			if p.Code != errs.CodePLTValidationFailed {
				t.Errorf("code = %q", p.Code)
			}
			if len(p.Errors) == 0 || p.Errors[0].Field != fieldUserID {
				t.Errorf("errors = %+v, want field=%s", p.Errors, fieldUserID)
			}
		})
	}

	if n := inbox.totalCalls(); n != 0 {
		t.Errorf("参数被拒绝时不应调用服务，实际调用 %d 次", n)
	}
}

// TestNoticeRoutesRejectNonNumericSubject 验证 subject 非法时 403 而非回退为 0。
//
// 回退成 0 会让服务层按「不存在的用户」查询并静默返回空列表——
// 故障从「鉴权坏了」变成「这个用户没有消息」，极难排查。
func TestNoticeRoutesRejectNonNumericSubject(t *testing.T) {
	for _, sub := range []string{"", "abc", "0", "-1"} {
		t.Run("sub="+sub, func(t *testing.T) {
			h, inbox := newNoticeHandler(t, noticeClientClaims(sub))
			rec := serveNotice(h, http.MethodGet, "/client/notices")
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403（body=%s）", rec.Code, rec.Body.String())
			}
			if inbox.noticeCalls != 0 {
				t.Error("subject 非法时不应调用服务")
			}
		})
	}
}

// ── 入参校验 ────────────────────────────────────────────────────────────

// TestNoticeRoutesRejectBadParams 验证非法查询参数一律 422 且带字段名。
func TestNoticeRoutesRejectBadParams(t *testing.T) {
	cases := []struct {
		name   string
		target string
		field  string
	}{
		{"notices page=0", "/client/notices?page=0", "page"},
		{"notices page_size=101", "/client/notices?page_size=101", "page_size"},
		{"notices unread_only 非法", "/client/notices?unread_only=yes", fieldUnreadOnly},
		{"notifications page=0", "/client/notifications?page=0", "page"},
		{"notifications unread_only 非法", "/client/notifications?unread_only=1x", fieldUnreadOnly},
		{"help q 超长", "/client/help_articles?q=" + strings.Repeat("字", 101), fieldSearchQuery},
		{"help category_id 非数字", "/client/help_articles?category_id=abc", fieldCategoryID},
		{"help category_id 为 0", "/client/help_articles?category_id=0", fieldCategoryID},
		{"help page_size=0", "/client/help_articles?page_size=0", "page_size"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, _ := newNoticeHandler(t, noticeClientClaims("42"))
			rec := serveNotice(h, http.MethodGet, c.target)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422（body=%s）", rec.Code, rec.Body.String())
			}
			p := decodeNoticeProblem(t, rec)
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

// TestNoticePathIDRejected 验证路径 ID 非法时 422 且不触碰服务。
func TestNoticePathIDRejected(t *testing.T) {
	cases := []struct{ method, target string }{
		{http.MethodGet, "/client/notices/abc"},
		{http.MethodGet, "/client/notices/0"},
		{http.MethodGet, "/client/notices/-3"},
		{http.MethodGet, "/client/notices/1.5"},
		{http.MethodPut, "/client/notices/abc/read_state"},
		{http.MethodPut, "/client/notices/0/read_state"},
	}
	for _, c := range cases {
		t.Run(c.method+" "+c.target, func(t *testing.T) {
			h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
			rec := serveNotice(h, c.method, c.target)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422（body=%s）", rec.Code, rec.Body.String())
			}
			p := decodeNoticeProblem(t, rec)
			if len(p.Errors) == 0 || p.Errors[0].Field != pathParamID {
				t.Errorf("errors = %+v, want field=%s", p.Errors, pathParamID)
			}
			if inbox.getCalls != 0 || inbox.markReadCalls != 0 {
				t.Error("路径 ID 非法时不应调用服务")
			}
		})
	}
}

// TestHelpQueryMaxLengthBoundary 验证 100 个字符是允许的（边界闭合）。
//
// 必须按**字符**而非字节：100 个汉字是 300 字节，按字节砍会让
// 「输入到上限」变成随机截断。这里同时钉住「恰好 100 不被拒」。
func TestHelpQueryMaxLengthBoundary(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
	rec := serveNotice(h, http.MethodGet, "/client/help_articles?q="+strings.Repeat("字", 100))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if inbox.gotHelpQ == nil || len([]rune(inbox.gotHelpQ.Keyword)) != 100 {
		t.Errorf("keyword 未原样透传: %+v", inbox.gotHelpQ)
	}
}

// ── 公告：成功路径 ──────────────────────────────────────────────────────

// TestListNoticesSuccess 验证公告列表的信封、字段形状与过滤透传。
func TestListNoticesSuccess(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
	readAt := noticeClock.Add(-time.Hour)
	inbox.notices = []Notice{
		{
			ID: 11, Title: "系统维护通知", Summary: "今晚 22:00 维护",
			IsPinned: true, PublishAt: &noticeClock, CreatedAt: noticeClock,
			ReadAt: &readAt,
		},
		{
			// 摘要为空、发布时间为空：摘要应回落到 excerpt，publish_at 回落 created_at。
			ID: 12, Title: "新功能上线", Excerpt: "预渲染摘要",
			CreatedAt: noticeClock.Add(-24 * time.Hour),
		},
	}
	inbox.noticesTotal = 2

	rec := serveNotice(h, http.MethodGet, "/client/notices?unread_only=true&page=2&page_size=10")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if inbox.gotNoticeQ == nil {
		t.Fatal("服务未被调用")
	}
	if inbox.gotNoticeQ.UserID != 42 {
		t.Errorf("user_id = %d, want 42（必须取自 claims）", inbox.gotNoticeQ.UserID)
	}
	if !inbox.gotNoticeQ.UnreadOnly {
		t.Error("unread_only 未透传")
	}
	if inbox.gotNoticeQ.Limit != 10 || inbox.gotNoticeQ.Offset != 10 {
		t.Errorf("limit/offset = %d/%d, want 10/10", inbox.gotNoticeQ.Limit, inbox.gotNoticeQ.Offset)
	}

	var body struct {
		Data struct {
			List []noticeDTO `json:"list"`
			httpxMeta
		} `json:"data"`
		Links struct {
			Self string  `json:"self"`
			Next *string `json:"next"`
		} `json:"links"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if len(body.Data.List) != 2 {
		t.Fatalf("data 条数 = %d, want 2", len(body.Data.List))
	}
	if body.Data.Total != 2 || body.Data.Page != 2 || body.Data.PageSize != 10 || body.Data.TotalPages != 1 {
		t.Errorf("meta = %+v", body.Data.httpxMeta)
	}

	first := body.Data.List[0]
	if first.ID != "11" {
		t.Errorf("id = %q, want \"11\"（ID 对外是字符串）", first.ID)
	}
	if first.Kind != noticeKind {
		t.Errorf("kind = %q, want %q", first.Kind, noticeKind)
	}
	if !first.IsPinned || !first.IsRead {
		t.Errorf("is_pinned/is_read = %v/%v, want true/true", first.IsPinned, first.IsRead)
	}
	if first.PublishAt != "2026-11-20T09:30:00Z" {
		t.Errorf("publish_at = %q", first.PublishAt)
	}
	if first.ReadAt == nil || *first.ReadAt != "2026-11-20T08:30:00Z" {
		t.Errorf("read_at = %v", first.ReadAt)
	}
	if first.Content != nil {
		t.Error("列表不应返回正文")
	}

	second := body.Data.List[1]
	if second.Summary == nil || *second.Summary != "预渲染摘要" {
		t.Errorf("summary 应回落到 excerpt，实际 %v", second.Summary)
	}
	if second.PublishAt != "2026-11-19T09:30:00Z" {
		t.Errorf("publish_at 应回落到 created_at，实际 %q", second.PublishAt)
	}
	if second.IsRead {
		t.Error("无已读行时 is_read 必须为 false")
	}
	if second.ReadAt != nil {
		t.Errorf("未读时 read_at 必须为 null，实际 %v", *second.ReadAt)
	}
}

// TestListNoticesEmptyIsArray 验证空结果序列化为 [] 而非 null。
func TestListNoticesEmptyIsArray(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
	inbox.notices = nil
	inbox.noticesTotal = 0

	rec := serveNotice(h, http.MethodGet, "/client/notices")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"list":[]`) {
		t.Errorf("空结果应为 []: %s", rec.Body.String())
	}
	if inbox.gotNoticeQ.Limit != clientDefaultPageSize {
		t.Errorf("client 默认 page_size = %d, want %d", inbox.gotNoticeQ.Limit, clientDefaultPageSize)
	}
}

// TestGetNoticeSuccess 验证公告详情返回正文且已读状态来自 claims。
func TestGetNoticeSuccess(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
	inbox.notice = &Notice{
		ID: 12, Title: "新功能上线", Content: "<p>正文</p>",
		PublishAt: &noticeClock, CreatedAt: noticeClock,
	}

	rec := serveNotice(h, http.MethodGet, "/client/notices/12")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if inbox.gotNoticeUID != 42 || inbox.gotNoticeID != 12 {
		t.Errorf("服务收到 userID=%d noticeID=%d", inbox.gotNoticeUID, inbox.gotNoticeID)
	}

	var env struct {
		Data noticeDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if env.Data.ID != "12" || env.Data.Title != "新功能上线" {
		t.Errorf("data = %+v", env.Data)
	}
	if env.Data.Content == nil || *env.Data.Content != "<p>正文</p>" {
		t.Errorf("详情必须返回正文，实际 %v", env.Data.Content)
	}
	// 详情读取会由适配器幂等标记已读（旧实现语义）；handler 层不重复写，
	// 因此这里断言**没有**额外的 markRead 调用。
	if inbox.markReadCalls != 0 {
		t.Errorf("handler 不应额外调用 MarkNoticeRead（已读由 GetNotice 内的适配器完成），实际 %d 次",
			inbox.markReadCalls)
	}
}

// TestGetNoticeNilIsDefect 验证实现缺陷不会被伪装成「空公告」。
func TestGetNoticeNilIsDefect(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
	inbox.notice = nil // 既无错误也无数据：适配器违约

	rec := serveNotice(h, http.MethodGet, "/client/notices/12")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500（body=%s）", rec.Code, rec.Body.String())
	}
	if p := decodeNoticeProblem(t, rec); p.Code != errs.CodePLTInternal {
		t.Errorf("code = %q, want %q", p.Code, errs.CodePLTInternal)
	}
}

// TestNoticeNotFoundMapping 验证不可见公告映射为 404 而不是 403。
//
// 403 会泄露「它存在但你不行」；404 对「不存在 / 未发布 / 已软删 /
// 未到发布时间」统一同形，是反枚举的要求。
func TestNoticeNotFoundMapping(t *testing.T) {
	for _, c := range []struct{ method, target string }{
		{http.MethodGet, "/client/notices/99"},
		{http.MethodPut, "/client/notices/99/read_state"},
	} {
		t.Run(c.method+" "+c.target, func(t *testing.T) {
			h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
			inbox.noticeErr = ErrNoticeNotFound
			inbox.markReadErr = ErrNoticeNotFound

			rec := serveNotice(h, c.method, c.target)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404（body=%s）", rec.Code, rec.Body.String())
			}
			if p := decodeNoticeProblem(t, rec); p.Code != errs.CodeCNTArticleNotFound {
				t.Errorf("code = %q, want %q", p.Code, errs.CodeCNTArticleNotFound)
			}
		})
	}
}

// ── 公告：已读 ──────────────────────────────────────────────────────────

// TestMarkNoticeReadSuccess 验证 204 与身份来自 claims。
func TestMarkNoticeReadSuccess(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))

	rec := serveNotice(h, http.MethodPut, "/client/notices/12/read_state")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204（body=%s）", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Errorf("204 不应有响应体，实际 %q", rec.Body.String())
	}
	if inbox.markReadUID != 42 || inbox.markReadID != 12 {
		t.Errorf("服务收到 userID=%d noticeID=%d", inbox.markReadUID, inbox.markReadID)
	}
}

// TestMarkAllNoticesReadSuccess 验证 204 与用户范围。
func TestMarkAllNoticesReadSuccess(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))

	rec := serveNotice(h, http.MethodPost, "/client/notices/read_all")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204（body=%s）", rec.Code, rec.Body.String())
	}
	if inbox.markAllUID != 42 {
		t.Errorf("服务收到 userID=%d, want 42", inbox.markAllUID)
	}
}

// TestMarkAllNoticesReadIsNotTreatedAsID 验证 `read_all` 固定段不会被当成路径 ID。
//
// chi 的静态段优先于 {id} 参数段；若路由写法有误，这条请求会变成
// 「GET/POST 一个 id=read_all 的公告」并返回 422，而不是 204。
func TestMarkAllNoticesReadIsNotTreatedAsID(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))

	rec := serveNotice(h, http.MethodPost, "/client/notices/read_all")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204（read_all 被误当成 ID？body=%s）", rec.Code, rec.Body.String())
	}
	if inbox.markAllCalls != 1 || inbox.getCalls != 0 {
		t.Errorf("markAllCalls=%d getCalls=%d，read_all 必须走批量端点", inbox.markAllCalls, inbox.getCalls)
	}
}

// ── 站内信 ──────────────────────────────────────────────────────────────

// TestListNotificationsSuccess 验证站内信列表的字段与过滤透传。
func TestListNotificationsSuccess(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
	readAt := noticeClock.Add(-time.Minute)
	inbox.notifications = []InboxMessage{
		{
			ID: 501, Scene: "order_paid", Title: "订单已支付",
			Body: "订单 A1 已支付", Link: "/client/orders/1",
			ReadAt: &readAt, CreatedAt: noticeClock,
		},
		{
			ID: 502, Scene: "service_expire_reminder", Title: "服务即将到期",
			CreatedAt: noticeClock.Add(-time.Hour),
		},
	}
	inbox.notificationsTotal = 2

	rec := serveNotice(h, http.MethodGet, "/client/notifications?unread_only=false&page_size=5")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if inbox.gotNotificationQ == nil {
		t.Fatal("服务未被调用")
	}
	if inbox.gotNotificationQ.UserID != 42 {
		t.Errorf("user_id = %d, want 42（必须取自 claims）", inbox.gotNotificationQ.UserID)
	}
	if inbox.gotNotificationQ.UnreadOnly {
		t.Error("unread_only=false 未透传")
	}
	if inbox.gotNotificationQ.Limit != 5 || inbox.gotNotificationQ.Offset != 0 {
		t.Errorf("limit/offset = %d/%d", inbox.gotNotificationQ.Limit, inbox.gotNotificationQ.Offset)
	}

	var body struct {
		Data struct {
			List []notificationDTO `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if len(body.Data.List) != 2 {
		t.Fatalf("data 条数 = %d, want 2", len(body.Data.List))
	}
	first := body.Data.List[0]
	if first.ID != "501" || first.Scene != "order_paid" || first.Channel != notificationChannelInApp {
		t.Errorf("data = %+v", first)
	}
	if !first.IsRead || first.ReadAt == nil {
		t.Errorf("已读状态错误: %+v", first)
	}
	if first.Link == nil || *first.Link != "/client/orders/1" {
		t.Errorf("link = %v", first.Link)
	}
	second := body.Data.List[1]
	if second.IsRead || second.ReadAt != nil {
		t.Errorf("未读站内信 is_read/read_at 错误: %+v", second)
	}
	if second.Link != nil {
		t.Errorf("空 link 必须为 null，实际 %v", *second.Link)
	}
	if second.Body != nil {
		t.Errorf("空 content 必须为 null，实际 %v", *second.Body)
	}
}

// TestUnreadCountSuccess 验证未读计数的形状与求和。
func TestUnreadCountSuccess(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
	inbox.counts = UnreadCounts{Notifications: 3, Notices: 2}

	rec := serveNotice(h, http.MethodGet, "/client/notifications/unread_count")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if inbox.gotCountUID != 42 {
		t.Errorf("user_id = %d, want 42", inbox.gotCountUID)
	}

	var env struct {
		Data unreadCountDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if env.Data.Notifications != 3 || env.Data.Notices != 2 || env.Data.Total != 5 {
		t.Errorf("data = %+v, want {3,2,5}", env.Data)
	}
}

// TestUnreadCountClampsNegative 验证计数不会输出负数（spec minimum: 0）。
func TestUnreadCountClampsNegative(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
	inbox.counts = UnreadCounts{Notifications: -1, Notices: -5}

	rec := serveNotice(h, http.MethodGet, "/client/notifications/unread_count")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var env struct {
		Data unreadCountDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if env.Data.Notifications != 0 || env.Data.Notices != 0 || env.Data.Total != 0 {
		t.Errorf("data = %+v, want 全 0", env.Data)
	}
}

// ── 帮助文章 ────────────────────────────────────────────────────────────

// TestListHelpArticlesSuccess 验证帮助文章列表与过滤透传。
func TestListHelpArticlesSuccess(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
	categoryID := uint64(9)
	inbox.help = []HelpArticle{
		{
			ID: 301, Title: "如何重置密码", Slug: "reset-password",
			CategoryID: &categoryID, CategoryName: "账号",
			Summary: "在控制台重置", ViewCount: 17,
			UpdatedAt: noticeClock,
		},
		{
			ID: 302, Title: "如何续费", Slug: "renew", Excerpt: "预渲染摘要",
			UpdatedAt: noticeClock,
		},
	}
	inbox.helpTotal = 2

	rec := serveNotice(h, http.MethodGet, "/client/help_articles?category_id=9&q=重置&page_size=5")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if inbox.gotHelpQ == nil {
		t.Fatal("服务未被调用")
	}
	if inbox.gotHelpQ.CategoryID == nil || *inbox.gotHelpQ.CategoryID != 9 {
		t.Errorf("category_id = %v, want 9", inbox.gotHelpQ.CategoryID)
	}
	if inbox.gotHelpQ.Keyword != "重置" {
		t.Errorf("keyword = %q, want %q（原始输入应原样透传，转义在适配器）", inbox.gotHelpQ.Keyword, "重置")
	}

	var body struct {
		Data struct {
			List []helpArticleDTO `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if len(body.Data.List) != 2 {
		t.Fatalf("data 条数 = %d, want 2", len(body.Data.List))
	}
	first := body.Data.List[0]
	if first.ID != "301" || first.Slug != "reset-password" {
		t.Errorf("data = %+v", first)
	}
	if first.CategoryID == nil || *first.CategoryID != "9" {
		t.Errorf("category_id = %v, want \"9\"", first.CategoryID)
	}
	if first.CategoryName == nil || *first.CategoryName != "账号" {
		t.Errorf("category_name = %v", first.CategoryName)
	}
	if first.ViewCount != 17 || first.UpdatedAt != "2026-11-20T09:30:00Z" {
		t.Errorf("data = %+v", first)
	}
	second := body.Data.List[1]
	if second.CategoryID != nil {
		t.Errorf("空 category_id 必须为 null，实际 %v", *second.CategoryID)
	}
	if second.Summary == nil || *second.Summary != "预渲染摘要" {
		t.Errorf("summary 应回落到 excerpt，实际 %v", second.Summary)
	}
}

// TestListHelpArticlesWithoutFilters 验证无过滤条件时透传 nil/空串。
func TestListHelpArticlesWithoutFilters(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))

	rec := serveNotice(h, http.MethodGet, "/client/help_articles")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if inbox.gotHelpQ == nil {
		t.Fatal("服务未被调用")
	}
	if inbox.gotHelpQ.CategoryID != nil || inbox.gotHelpQ.Keyword != "" {
		t.Errorf("无过滤时应为 nil/空串，实际 %+v", inbox.gotHelpQ)
	}
	if !strings.Contains(rec.Body.String(), `"list":[]`) {
		t.Errorf("空结果应为 []: %s", rec.Body.String())
	}
}

// ── 错误映射与分页 ──────────────────────────────────────────────────────

// TestNoticeListErrorMapping 验证服务错误按语义映射。
func TestNoticeListErrorMapping(t *testing.T) {
	cases := []struct {
		name   string
		target string
		setup  func(*stubInbox)
		status int
		code   errs.Code
	}{
		{
			name: "业务错误原样输出", target: "/client/notices",
			setup: func(s *stubInbox) {
				s.noticesErr = errs.New(errs.CodeCNTArticleNotFound, "公告不可见")
			},
			status: http.StatusNotFound, code: errs.CodeCNTArticleNotFound,
		},
		{
			name: "非业务错误归一 500", target: "/client/notifications",
			setup:  func(s *stubInbox) { s.notificationsErr = errors.New("db down") },
			status: http.StatusInternalServerError, code: errs.CodePLTInternal,
		},
		{
			name: "帮助文章 DB 故障 500", target: "/client/help_articles",
			setup:  func(s *stubInbox) { s.helpErr = errors.New("db down") },
			status: http.StatusInternalServerError, code: errs.CodePLTInternal,
		},
		{
			name: "未读数 DB 故障 500", target: "/client/notifications/unread_count",
			setup:  func(s *stubInbox) { s.countErr = errors.New("db down") },
			status: http.StatusInternalServerError, code: errs.CodePLTInternal,
		},
		{
			name: "全部已读 DB 故障 500", target: "/client/notices/read_all",
			setup:  func(s *stubInbox) { s.markAllErr = errors.New("db down") },
			status: http.StatusInternalServerError, code: errs.CodePLTInternal,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
			c.setup(inbox)

			method := http.MethodGet
			if strings.HasSuffix(c.target, "read_all") {
				method = http.MethodPost
			}
			rec := serveNotice(h, method, c.target)
			if rec.Code != c.status {
				t.Fatalf("status = %d, want %d（body=%s）", rec.Code, c.status, rec.Body.String())
			}
			p := decodeNoticeProblem(t, rec)
			if p.Code != c.code {
				t.Errorf("code = %q, want %q", p.Code, c.code)
			}
			if c.status == http.StatusInternalServerError && p.Detail != "" {
				t.Errorf("500 不得外泄内部细节，实际 detail=%q", p.Detail)
			}
		})
	}
}

// TestNoticePageClamp 验证超大 page 被收敛，不产生负数 OFFSET。
func TestNoticePageClamp(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))

	rec := serveNotice(h, http.MethodGet, "/client/notices?page=999999999")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if inbox.gotNoticeQ.Offset < 0 {
		t.Errorf("offset = %d，溢出为负", inbox.gotNoticeQ.Offset)
	}
}

// ── 领域不变量 ──────────────────────────────────────────────────────────

// TestNoticeIsRead 验证「有效已读」的三种情形——这是未读数与列表共用的唯一定义。
func TestNoticeIsRead(t *testing.T) {
	readAt := noticeClock
	later := noticeClock.Add(time.Hour)
	earlier := noticeClock.Add(-time.Hour)

	cases := []struct {
		name   string
		notice *Notice
		want   bool
	}{
		{"无已读行", &Notice{}, false},
		{"普通已读", &Notice{ReadAt: &readAt}, true},
		{"强制复读且已读更早", &Notice{ReadAt: &readAt, RequireRereadAt: &later}, false},
		{"强制复读且已读更晚", &Notice{ReadAt: &readAt, RequireRereadAt: &earlier}, true},
		{"强制复读且时间相同", &Notice{ReadAt: &readAt, RequireRereadAt: &readAt}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.notice.IsRead(); got != c.want {
				t.Errorf("IsRead() = %v, want %v", got, c.want)
			}
		})
	}
}

// TestNoticePublishedAtFallback 验证发布时间回落。
func TestNoticePublishedAtFallback(t *testing.T) {
	created := noticeClock
	published := noticeClock.Add(48 * time.Hour)

	if got := (&Notice{CreatedAt: created}).PublishedAt(); !got.Equal(created) {
		t.Errorf("publish_at 为空时应回落 created_at，实际 %v", got)
	}
	n := &Notice{CreatedAt: created, PublishAt: &published}
	if got := n.PublishedAt(); !got.Equal(published) {
		t.Errorf("publish_at 应优先，实际 %v", got)
	}
}

// TestUnreadCountsTotal 验证合计口径。
func TestUnreadCountsTotal(t *testing.T) {
	c := UnreadCounts{Notifications: 4, Notices: 6}
	if c.Total() != 10 {
		t.Errorf("Total() = %d, want 10", c.Total())
	}
}

// TestRejectClientUserIDParam 验证空 user_id 不误伤、非空即拒。
func TestRejectClientUserIDParam(t *testing.T) {
	if err := rejectClientUserIDParam(httptest.NewRequest(http.MethodGet, "/client/notices", http.NoBody)); err != nil {
		t.Errorf("无 user_id 时不应报错: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/client/notices?user_id=", http.NoBody)
	if err := rejectClientUserIDParam(req); err != nil {
		t.Errorf("空 user_id 不应报错（等同未传）: %v", err)
	}
	req = httptest.NewRequest(http.MethodGet, "/client/notices?user_id=42", http.NoBody)
	if err := rejectClientUserIDParam(req); err == nil {
		t.Fatal("非空 user_id 必须拒绝")
	}
}

// ── 第 2 批：消息流（feed）与站内信已读 ─────────────────────────────────

// TestNotificationsFeedSuccess 验证 feed 的信封、ID 编码与字段形状。
//
// ID 编码是本端点最容易错的地方：公告与站内信主键各自从 1 开始，
// 若不区分前缀，`GET feed` 拿到「12」时无法判断该标记哪一类资源。
func TestNotificationsFeedSuccess(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
	readAt := noticeClock.Add(-2 * time.Minute)
	inbox.feed = []FeedItem{
		{
			Source: "message", ID: "501", Scene: "order_paid",
			Title: "订单已支付", Body: "订单 A1 已支付", Link: "/client/orders/1",
			IsRead: true, ReadAt: &readAt, Created: noticeClock,
		},
		{
			Source: "notice", ID: "notice-12", Scene: "notice",
			Title: "系统维护通知", Body: "9 月 1 日维护", Link: "/client/notices/12",
			Created: noticeClock.Add(-time.Hour),
		},
	}
	inbox.feedTotal = 2

	rec := serveNotice(h, http.MethodGet, "/client/notifications/feed?page_size=10")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	if inbox.gotFeedQ == nil {
		t.Fatal("服务未被调用")
	}
	if inbox.gotFeedQ.UserID != 42 {
		t.Errorf("user_id = %d, want 42（必须取自 claims）", inbox.gotFeedQ.UserID)
	}
	if inbox.gotFeedQ.Limit != 10 || inbox.gotFeedQ.Offset != 0 {
		t.Errorf("limit/offset = %d/%d", inbox.gotFeedQ.Limit, inbox.gotFeedQ.Offset)
	}

	var body struct {
		Data struct {
			List  []feedItemDTO `json:"list"`
			Total int64         `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if len(body.Data.List) != 2 {
		t.Fatalf("data 条数 = %d, want 2", len(body.Data.List))
	}
	if body.Data.Total != 2 {
		t.Errorf("data.total = %d, want 2", body.Data.Total)
	}

	msg := body.Data.List[0]
	if msg.ID != "501" {
		t.Errorf("站内信 ID = %q，期望裸十进制（可直接用于 read_state）", msg.ID)
	}
	if msg.Channel != notificationChannelInApp {
		t.Errorf("channel = %q, want %q", msg.Channel, notificationChannelInApp)
	}
	if !msg.IsRead || msg.ReadAt == nil {
		t.Errorf("站内信已读状态错误: %+v", msg)
	}
	if msg.Link == nil || *msg.Link != "/client/orders/1" {
		t.Errorf("link = %v", msg.Link)
	}

	notice := body.Data.List[1]
	if notice.ID != "notice-12" {
		t.Errorf("公告 ID = %q，期望 notice-<id> 前缀（避免与站内信撞号）", notice.ID)
	}
	if notice.Scene != "notice" {
		t.Errorf("公告 scene = %q, want notice", notice.Scene)
	}
	if notice.IsRead || notice.ReadAt != nil {
		t.Errorf("未读公告 is_read/read_at 错误: %+v", notice)
	}
	if notice.Link == nil || *notice.Link != "/client/notices/12" {
		t.Errorf("公告 link = %v", notice.Link)
	}
}

// TestNotificationsFeedEmptyIsArray 验证空 feed 序列化为 [] 而不是 null。
func TestNotificationsFeedEmptyIsArray(t *testing.T) {
	h, _ := newNoticeHandler(t, noticeClientClaims("42"))
	rec := serveNotice(h, http.MethodGet, "/client/notifications/feed")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Data struct {
			List []feedItemDTO `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if body.Data.List == nil {
		t.Error("空列表必须序列化为 []，不能是 null")
	}
	if !strings.Contains(rec.Body.String(), `"list":[]`) {
		t.Errorf("body = %s", rec.Body.String())
	}
}

// TestNotificationsFeedRejectsBadParams 验证 feed 的非法分页参数返回 422。
func TestNotificationsFeedRejectsBadParams(t *testing.T) {
	cases := []struct{ name, target, field string }{
		{"page=0", "/client/notifications/feed?page=0", "page"},
		{"page_size=0", "/client/notifications/feed?page_size=0", "page_size"},
		{"page_size=101", "/client/notifications/feed?page_size=101", "page_size"},
		{"page=abc", "/client/notifications/feed?page=abc", "page"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
			rec := serveNotice(h, http.MethodGet, c.target)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422（body=%s）", rec.Code, rec.Body.String())
			}
			p := decodeNoticeProblem(t, rec)
			if p.Code != errs.CodePLTValidationFailed {
				t.Errorf("code = %q", p.Code)
			}
			if len(p.Errors) == 0 || p.Errors[0].Field != c.field {
				t.Errorf("errors = %+v, want field=%s", p.Errors, c.field)
			}
			if inbox.feedCalls != 0 {
				t.Error("参数被拒绝时不应调用服务")
			}
		})
	}
}

// TestMarkNotificationReadSuccess 验证成功路径：204 + 身份与 ID 透传。
func TestMarkNotificationReadSuccess(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
	rec := serveNotice(h, http.MethodPut, "/client/notifications/501/read_state")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204（body=%s）", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Errorf("204 不得有响应体，实际 %s", rec.Body.String())
	}
	if inbox.markNotifCalls != 1 {
		t.Fatalf("服务调用 %d 次，want 1", inbox.markNotifCalls)
	}
	if inbox.markNotifUID != 42 {
		t.Errorf("user_id = %d, want 42（必须取自 claims）", inbox.markNotifUID)
	}
	if inbox.markNotifID != 501 {
		t.Errorf("notification id = %d, want 501", inbox.markNotifID)
	}
}

// TestMarkNotificationReadNotFound 验证「不存在 / 不属于该用户」同形 404。
//
// 不能是 403：区分二者等于承认「这条消息存在但归别人」，是枚举入口。
func TestMarkNotificationReadNotFound(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
	inbox.markNotifErr = ErrNoticeNotFound

	rec := serveNotice(h, http.MethodPut, "/client/notifications/999/read_state")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404（body=%s）", rec.Code, rec.Body.String())
	}
	if p := decodeNoticeProblem(t, rec); p.Code != errs.CodeCNTArticleNotFound {
		t.Errorf("code = %q，与公告不存在同码才不泄露资源类型", p.Code)
	}
}

// TestMarkNotificationReadRejectsNoticePrefixedID 验证 feed 的公告 ID 不会被误标。
//
// `notice-12` 是 feed 里公告条目的编码。若本端点把它当作「去掉前缀后是合法数字」
// 而接受，就会静默去标记站内信 12（另一张表的另一行），属于改错资源的隐蔽 bug。
// 期望：422（非正整数），且**服务不被调用**。
func TestMarkNotificationReadRejectsNoticePrefixedID(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
	rec := serveNotice(h, http.MethodPut, "/client/notifications/notice-12/read_state")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422（body=%s）", rec.Code, rec.Body.String())
	}
	if p := decodeNoticeProblem(t, rec); p.Code != errs.CodePLTValidationFailed {
		t.Errorf("code = %q", p.Code)
	}
	if inbox.markNotifCalls != 0 {
		t.Error("非法 ID 时不应调用服务（否则会改错行）")
	}
}

// TestMarkNotificationReadRejectsBadID 验证零值与非数字 ID 一律 422。
func TestMarkNotificationReadRejectsBadID(t *testing.T) {
	for _, raw := range []string{"0", "abc", "-1", "1.5"} {
		t.Run("id="+raw, func(t *testing.T) {
			h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
			rec := serveNotice(h, http.MethodPut, "/client/notifications/"+raw+"/read_state")
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422（body=%s）", rec.Code, rec.Body.String())
			}
			if inbox.markNotifCalls != 0 {
				t.Error("非法 ID 时不应调用服务")
			}
		})
	}
}

// TestFeedAndMarkReadErrorMapping 验证两个新端点的 500 归一。
func TestFeedAndMarkReadErrorMapping(t *testing.T) {
	cases := []struct {
		name   string
		method string
		target string
		setup  func(*stubInbox)
		status int
		code   errs.Code
	}{
		{
			name: "feed DB 故障 500", method: http.MethodGet, target: "/client/notifications/feed",
			setup:  func(s *stubInbox) { s.feedErr = errors.New("db down") },
			status: http.StatusInternalServerError, code: errs.CodePLTInternal,
		},
		{
			name: "标记已读 DB 故障 500", method: http.MethodPut, target: "/client/notifications/501/read_state",
			setup:  func(s *stubInbox) { s.markNotifErr = errors.New("db down") },
			status: http.StatusInternalServerError, code: errs.CodePLTInternal,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
			c.setup(inbox)
			rec := serveNotice(h, c.method, c.target)
			if rec.Code != c.status {
				t.Fatalf("status = %d, want %d（body=%s）", rec.Code, c.status, rec.Body.String())
			}
			p := decodeNoticeProblem(t, rec)
			if p.Code != c.code {
				t.Errorf("code = %q, want %q", p.Code, c.code)
			}
			if p.Detail != "" {
				t.Errorf("500 不得外泄内部细节，实际 detail=%q", p.Detail)
			}
		})
	}
}

// TestFeedRouteNotShadowedByIDParam 验证 /feed 与 /unread_count 不被 {id} 捕获。
//
// chi 里静态段优先于参数段，但这条依赖版本行为；一旦路由器换成「按注册顺序」
// 的实现，GET /notifications/feed 会变成「详情 id=feed」而以 422 报错。
// 本用例用成功响应钉住这一事实。
func TestFeedRouteNotShadowedByIDParam(t *testing.T) {
	h, inbox := newNoticeHandler(t, noticeClientClaims("42"))
	inbox.counts = UnreadCounts{Notifications: 1, Notices: 0}

	if rec := serveNotice(h, http.MethodGet, "/client/notifications/feed"); rec.Code != http.StatusOK {
		t.Fatalf("GET /feed status = %d, want 200（被 {id} 捕获了？body=%s）", rec.Code, rec.Body.String())
	}
	if inbox.feedCalls != 1 {
		t.Errorf("feed 调用 %d 次，want 1", inbox.feedCalls)
	}
	if rec := serveNotice(h, http.MethodGet, "/client/notifications/unread_count"); rec.Code != http.StatusOK {
		t.Fatalf("GET /unread_count status = %d, want 200（body=%s）", rec.Code, rec.Body.String())
	}
}
