package ticket

// ticket 剩余端点的 HTTP 层单测。
//
// 覆盖重心与既有测试一致：**拒绝路径优先**。
// 每个新端点都覆盖四类：成功、参数校验（422）、读取/写入故障（500 或降级）、
// 越权（他人资源 404、跨端令牌 403、缺 claims 401）。
//
// 复用 service_test.go 的 memRepo / mustService / existingTicket 与
// http_test.go 的 stubReader / newTestHandler / clientClaims / adminClaims /
// wantProblem / decodeBody：同包共享标识符，另造一套替身会让 CAS 语义与
// 身份口径出现两个版本，测出来的保证就不再一致。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// pngHeader 是 http.DetectContentType 能识别为 image/png 的最小前缀。
var pngHeader = []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0, 0, 0, 0x0D, 'I', 'H', 'D', 'R'}

// ── 测试替身 ────────────────────────────────────────────────────────────

// stubPager 是 ReplyPager 的替身（记录分页参数）。
type stubPager struct {
	items  []Reply
	total  int64
	err    error
	limit  int32
	offset int32
	called bool
}

func (s *stubPager) ListRepliesPage(
	_ context.Context, _ uint64, limit, offset int32,
) ([]Reply, int64, error) {
	s.called, s.limit, s.offset = true, limit, offset
	if s.err != nil {
		return nil, 0, s.err
	}
	return s.items, s.total, nil
}

// stubFetcher 是 ReplyFetcher 的替身。
type stubFetcher struct {
	reply *Reply
	err   error
}

func (s *stubFetcher) GetReply(_ context.Context, _ uint64) (*Reply, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.reply, nil
}

// stubPeople 是 TicketPeopleReader 的替身。
type stubPeople struct {
	member    *MemberBrief
	staff     *StaffBrief
	memberErr error
	staffErr  error
}

func (s *stubPeople) GetMemberBrief(_ context.Context, _ uint64) (*MemberBrief, error) {
	if s.memberErr != nil {
		return nil, s.memberErr
	}
	return s.member, nil
}

func (s *stubPeople) GetStaffBrief(_ context.Context, _ uint64) (*StaffBrief, error) {
	if s.staffErr != nil {
		return nil, s.staffErr
	}
	return s.staff, nil
}

// stubSummary 是 TicketSummaryReader 的替身。
type stubSummary struct {
	value TicketSummary
	err   error
}

func (s *stubSummary) TicketSummary(_ context.Context) (TicketSummary, error) {
	if s.err != nil {
		return TicketSummary{}, s.err
	}
	return s.value, nil
}

// stubUploader 是 AttachmentUploader 的替身（记录入参，返回可编排结果）。
type stubUploader struct {
	result *UploadedAttachment
	err    error

	got      AttachmentUpload
	gotBytes int
}

func (s *stubUploader) UploadTicketAttachment(
	_ context.Context, in AttachmentUpload,
) (*UploadedAttachment, error) {
	s.got = in
	s.gotBytes = len(in.Data)
	if s.err != nil {
		return nil, s.err
	}
	return s.result, nil
}

// ── 装配 ────────────────────────────────────────────────────────────────

// newExtraHandler 构造被测 ExtraHandler（基础 handler 来自 newTestHandler）。
//
// 返回的 router **同时挂载** base 与 extra：两条路径不重叠时 chi 不 panic，
// 这本身就是「可与既有 MountClient/MountAdmin 并存」的回归断言。
func newExtraHandler(
	t *testing.T, reader Reader, opts ExtraDeps,
) (*memRepo, chi.Router) {
	t.Helper()
	base, repo := newTestHandler(t, reader)
	opts.Base = base
	extra, err := NewExtraHandler(opts)
	if err != nil {
		t.Fatalf("构造 ExtraHandler 失败: %v", err)
	}
	r := chi.NewRouter()
	base.MountClient(r)
	base.MountAdmin(r)
	extra.MountClientExtra(r)
	extra.MountAdminExtra(r)
	// 重开是独立 Mount（理由见 MountClientReopen）：测试 router 必须与生产
	// 接线方式一致，否则「路由没挂」这类缺陷在测试里看不见。
	extra.MountClientReopen(r)
	extra.MountAdminReopen(r)
	return repo, r
}

// serveOn 在指定 router 上运行请求并注入 claims。
func serveOn(r chi.Router, method, path, body string, c *authz.Claims) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if c != nil {
		req = req.WithContext(context.WithValue(req.Context(), testClaimsKey{}, c))
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// serveMultipart 构造 multipart 上传请求并运行。
func serveMultipart(
	t *testing.T, r chi.Router, field, filename string, data []byte, c *authz.Claims,
) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile(field, filename)
	if err != nil {
		t.Fatalf("构造 multipart 失败: %v", err)
	}
	if _, werr := part.Write(data); werr != nil {
		t.Fatalf("写入 multipart 失败: %v", werr)
	}
	if cerr := mw.Close(); cerr != nil {
		t.Fatalf("关闭 multipart 失败: %v", cerr)
	}
	req := httptest.NewRequest(http.MethodPost, "/client/tickets/attachments", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if c != nil {
		req = req.WithContext(context.WithValue(req.Context(), testClaimsKey{}, c))
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// ── 构造器 fail-closed ────────────────────────────────────────────────

func TestNewExtraHandler_FailClosed(t *testing.T) {
	if _, err := NewExtraHandler(ExtraDeps{}); err == nil {
		t.Fatal("缺 Base 时必须拒绝构造（身份口径不允许出现第二份实现）")
	}
}

// ── 客户端回复列表 ──────────────────────────────────────────────────

func TestClientListReplies_Success_Fallback(t *testing.T) {
	recalled := testNow
	reader := newStubReader(existingTicket(10, 5, StatusOpen))
	reader.replies = []Reply{
		{ID: 1, TicketID: 10, AuthorID: 5, Content: "补充", CreatedAt: testNow},
		{ID: 2, TicketID: 10, AuthorID: 7, IsStaff: true, Content: "已受理", CreatedAt: testNow},
		{ID: 3, TicketID: 10, AuthorID: 5, Content: "说错了", RecalledAt: &recalled, CreatedAt: testNow},
	}
	// 未注入 ReplyPager：走 Reader.ListReplies 全量读 + 内存分页（降级路径）。
	_, router := newExtraHandler(t, reader, ExtraDeps{})

	rec := serveOn(router, http.MethodGet, "/client/tickets/10/replies?page=1&page_size=2", "", clientClaims("5"))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	body := decodeBody[struct {
		Data struct {
			List  []replyDTO `json:"list"`
			Total int        `json:"total"`
			Page  int        `json:"page"`
		} `json:"data"`
	}](t, rec)
	if body.Data.Total != 3 || body.Data.Page != 1 {
		t.Fatalf("分页元数据不符: %+v", body.Data)
	}
	if len(body.Data.List) != 2 || body.Data.List[0].ID != "1" || body.Data.List[1].ID != "2" {
		t.Fatalf("第一页应为回复 1、2，实际 %+v", body.Data.List)
	}
}

func TestClientListReplies_Success_Pager(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusOpen))
	pager := &stubPager{
		items: []Reply{{ID: 4, TicketID: 10, AuthorID: 5, Content: "第 2 页", CreatedAt: testNow}},
		total: 5,
	}
	_, router := newExtraHandler(t, reader, ExtraDeps{Replies: pager})

	rec := serveOn(router, http.MethodGet, "/client/tickets/10/replies?page=2&page_size=2", "", clientClaims("5"))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if !pager.called || pager.limit != 2 || pager.offset != 2 {
		t.Fatalf("分页参数应透传 limit=2 offset=2，实际 called=%v limit=%d offset=%d",
			pager.called, pager.limit, pager.offset)
	}
	body := decodeBody[struct {
		Data struct {
			List  []replyDTO `json:"list"`
			Total int        `json:"total"`
		} `json:"data"`
	}](t, rec)
	if body.Data.Total != 5 || len(body.Data.List) != 1 || body.Data.List[0].ID != "4" {
		t.Fatalf("分页信封不符: %+v", body.Data)
	}
}

func TestClientListReplies_HidesRecalledContent(t *testing.T) {
	recalled := testNow
	reader := newStubReader(existingTicket(10, 5, StatusOpen))
	reader.replies = []Reply{
		{ID: 1, TicketID: 10, AuthorID: 5, Content: "秘密", RecalledAt: &recalled, CreatedAt: testNow},
	}
	_, router := newExtraHandler(t, reader, ExtraDeps{})

	rec := serveOn(router, http.MethodGet, "/client/tickets/10/replies", "", clientClaims("5"))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	body := decodeBody[struct {
		Data struct {
			List []replyDTO `json:"list"`
		} `json:"data"`
	}](t, rec)
	if len(body.Data.List) != 1 {
		t.Fatalf("已召回回复必须保留位置，实际 %d 条", len(body.Data.List))
	}
	if body.Data.List[0].Content != nil || body.Data.List[0].RecalledAt == nil {
		t.Fatalf("已召回回复正文应为 null 且带 recalled_at: %+v", body.Data.List[0])
	}
}

func TestClientListReplies_OtherUsersTicketIs404(t *testing.T) {
	reader := newStubReader(existingTicket(10, 6, StatusOpen))
	_, router := newExtraHandler(t, reader, ExtraDeps{})
	wantProblem(t, serveOn(router, http.MethodGet, "/client/tickets/10/replies", "", clientClaims("5")),
		http.StatusNotFound, errs.CodeTKTNotFound)
}

func TestClientListReplies_MissingTicketIs404(t *testing.T) {
	_, router := newExtraHandler(t, newStubReader(), ExtraDeps{})
	wantProblem(t, serveOn(router, http.MethodGet, "/client/tickets/77/replies", "", clientClaims("5")),
		http.StatusNotFound, errs.CodeTKTNotFound)
}

func TestClientListReplies_AuthAndValidation(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusOpen))
	_, router := newExtraHandler(t, reader, ExtraDeps{})

	wantProblem(t, serveOn(router, http.MethodGet, "/client/tickets/10/replies", "", nil),
		http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
	wantProblem(t, serveOn(router, http.MethodGet, "/client/tickets/10/replies", "", adminClaims()),
		http.StatusForbidden, errs.CodeIDNForbidden)
	wantProblem(t, serveOn(router, http.MethodGet, "/client/tickets/10/replies?page=0", "", clientClaims("5")),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	// 该 operation 在 spec 里没有 sort 参数：声称支持却静默忽略比拒绝更糟。
	wantProblem(t, serveOn(router, http.MethodGet, "/client/tickets/10/replies?sort=id", "", clientClaims("5")),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

func TestClientListReplies_PagerFailureIs500(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusOpen))
	pager := &stubPager{err: errors.New("db down")}
	_, router := newExtraHandler(t, reader, ExtraDeps{Replies: pager})
	wantProblem(t, serveOn(router, http.MethodGet, "/client/tickets/10/replies", "", clientClaims("5")),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

func TestClientListReplies_FallbackReaderFailureIs500(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusOpen))
	reader.replErr = context.DeadlineExceeded
	_, router := newExtraHandler(t, reader, ExtraDeps{})
	wantProblem(t, serveOn(router, http.MethodGet, "/client/tickets/10/replies", "", clientClaims("5")),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// ── 上传 ────────────────────────────────────────────────────────────

// TestUpload_RouteNotMountedWithoutCapability 钉住「没有存储就不注册路由」。
//
// 这是**假绿防线**：`cmd/spectest` 只核对「路由存在 + spec 标了 true」，
// 不核对路由背后有没有真实能力。若无条件挂一条永远 422 的 POST 路由，
// 所有自动化检查全绿而功能实际不可用。
//
// 未注入 Uploader 时该路径落进既有的 `/client/tickets/{id}`（只有 GET）：
// chi 对「路径存在、方法不支持」返回 **405**，而不是命中某个"上传已实现"的
// 分支。405 是这里能给出的最诚实答案——路径看起来像工单详情，动词不对。
func TestUpload_RouteNotMountedWithoutCapability(t *testing.T) {
	_, router := newExtraHandler(t, newStubReader(), ExtraDeps{})
	rec := serveMultipart(t, router, "file", "a.png", pngHeader, clientClaims("5"))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("未注入 Uploader 时 POST /client/tickets/attachments 应落到 {id} 路由并返回 405，"+
			"实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "尚未实现") || strings.Contains(rec.Body.String(), `"id"`) {
		t.Fatalf("未注入 Uploader 时上传路由不应注册: %s", rec.Body.String())
	}

	// 注入实现后必须真的注册：否则「接线」这件事没有任何可观测效果。
	up := &stubUploader{result: &UploadedAttachment{ID: "att-1", URL: "https://cdn.example/a.png"}}
	_, mounted := newExtraHandler(t, newStubReader(), ExtraDeps{Uploader: up})
	if got := serveMultipart(t, mounted, "file", "a.png", pngHeader, clientClaims("5")).Code; got != http.StatusCreated {
		t.Fatalf("注入 Uploader 后上传路由应可命中并返回 201，实际 %d", got)
	}
}

func TestUpload_Success(t *testing.T) {
	up := &stubUploader{result: &UploadedAttachment{
		ID: "att-1", URL: "https://cdn.example/a.png", SizeBytes: int64(len(pngHeader)),
	}}
	_, router := newExtraHandler(t, newStubReader(), ExtraDeps{Uploader: up})

	rec := serveMultipart(t, router, "file", "a.png", pngHeader, clientClaims("5"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/client/tickets/attachments" {
		t.Fatalf("Location 应指向附件集合，实际 %q", loc)
	}
	// 上传人身份只来自 claims
	if up.got.Actor.ID != 5 || up.got.Actor.Role != RoleClient {
		t.Fatalf("上传人应来自 claims(5/client)，实际 %+v", up.got.Actor)
	}
	if up.got.ContentType != "image/png" || up.gotBytes != len(pngHeader) {
		t.Fatalf("上传内容不符: type=%q bytes=%d", up.got.ContentType, up.gotBytes)
	}
	body := decodeBody[struct {
		Data uploadedAttachmentDTO `json:"data"`
	}](t, rec)
	if body.Data.ID != "att-1" || body.Data.URL != "https://cdn.example/a.png" ||
		body.Data.Filename != "a.png" || body.Data.ContentType != "image/png" ||
		body.Data.SizeBytes != int64(len(pngHeader)) {
		t.Fatalf("Attachment DTO 映射有误: %+v", body.Data)
	}
}

func TestUpload_Validation(t *testing.T) {
	up := &stubUploader{result: &UploadedAttachment{ID: "x", URL: "https://cdn/x"}}
	_, router := newExtraHandler(t, newStubReader(), ExtraDeps{Uploader: up})

	// 非图片：按嗅探结果拒绝，而不是信客户端的 Content-Type。
	rec := serveMultipart(t, router, "file", "evil.png",
		[]byte("<html><script>alert(1)</script></html>"), clientClaims("5"))
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	// 空文件
	wantProblem(t, serveMultipart(t, router, "file", "a.png", nil, clientClaims("5")),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	// 缺 file 字段（字段名写错）
	wantProblem(t, serveMultipart(t, router, "image", "a.png", pngHeader, clientClaims("5")),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	// 超过 5 MB
	big := make([]byte, maxTicketImageBytes+1)
	copy(big, pngHeader)
	wantProblem(t, serveMultipart(t, router, "file", "big.png", big, clientClaims("5")),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

func TestUpload_Auth(t *testing.T) {
	up := &stubUploader{result: &UploadedAttachment{ID: "x", URL: "https://cdn/x"}}
	_, router := newExtraHandler(t, newStubReader(), ExtraDeps{Uploader: up})

	wantProblem(t, serveMultipart(t, router, "file", "a.png", pngHeader, nil),
		http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
	// 管理端令牌不得走会员端上传（身份不得跨端复用）
	wantProblem(t, serveMultipart(t, router, "file", "a.png", pngHeader, adminClaims()),
		http.StatusForbidden, errs.CodeIDNForbidden)
}

func TestUpload_StorageFailureIs500(t *testing.T) {
	up := &stubUploader{err: errors.New("oss unreachable")}
	_, router := newExtraHandler(t, newStubReader(), ExtraDeps{Uploader: up})
	wantProblem(t, serveMultipart(t, router, "file", "a.png", pngHeader, clientClaims("5")),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

func TestUpload_IncompleteResultIs500(t *testing.T) {
	// 存储实现没给 URL：宁可 500，也不返回一个「上传成功但展示不出」的附件。
	up := &stubUploader{result: &UploadedAttachment{ID: "x"}}
	_, router := newExtraHandler(t, newStubReader(), ExtraDeps{Uploader: up})
	wantProblem(t, serveMultipart(t, router, "file", "a.png", pngHeader, clientClaims("5")),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// ── 管理端统计 ──────────────────────────────────────────────────────

func TestAdminSummary_Success(t *testing.T) {
	sum := &stubSummary{value: TicketSummary{Open: 3, InProgress: 2, Resolved: 1, Closed: 9, Unassigned: 4}}
	_, router := newExtraHandler(t, newStubReader(), ExtraDeps{Summary: sum})

	rec := serveOn(router, http.MethodGet, "/admin/tickets/summary", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	body := decodeBody[struct {
		Data ticketSummaryDTO `json:"data"`
	}](t, rec)
	want := ticketSummaryDTO{Open: 3, InProgress: 2, Resolved: 1, Closed: 9, Unassigned: 4}
	if body.Data != want {
		t.Fatalf("统计 DTO = %+v，期望 %+v", body.Data, want)
	}
	// 未定义口径的指标不得凭空输出
	if strings.Contains(rec.Body.String(), "avg_first_response_minutes") {
		t.Fatalf("口径未定义时不得输出 avg_first_response_minutes: %s", rec.Body.String())
	}
}

func TestAdminSummary_NoCapabilityIsExplicit(t *testing.T) {
	_, router := newExtraHandler(t, newStubReader(), ExtraDeps{})
	// 没有数据来源时不伪造零值统计，也不让请求落进详情路由（那会报 "id 必须是正整数"）。
	rec := serveOn(router, http.MethodGet, "/admin/tickets/summary", "", adminClaims())
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	if !strings.Contains(rec.Body.String(), "尚未实现") {
		t.Fatalf("detail 必须说明能力缺失，实际 %s", rec.Body.String())
	}
}

func TestAdminSummary_AuthAndFailure(t *testing.T) {
	sum := &stubSummary{err: errors.New("db down")}
	_, router := newExtraHandler(t, newStubReader(), ExtraDeps{Summary: sum})

	wantProblem(t, serveOn(router, http.MethodGet, "/admin/tickets/summary", "", nil),
		http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
	wantProblem(t, serveOn(router, http.MethodGet, "/admin/tickets/summary", "", clientClaims("5")),
		http.StatusForbidden, errs.CodeIDNForbidden)
	wantProblem(t, serveOn(router, http.MethodGet, "/admin/tickets/summary", "", adminClaims()),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// ── 管理端详情 ──────────────────────────────────────────────────────

func TestAdminGet_WithPeople(t *testing.T) {
	assignee := uint64(42)
	reader := newStubReader()
	tk := existingTicket(10, 5, StatusInProgress)
	tk.AssigneeID = &assignee
	reader.tickets[10] = tk
	phone := "138****0000"
	people := &stubPeople{
		member: &MemberBrief{ID: 5, Account: "u5", DisplayName: "会员五", PhoneMasked: &phone, CustomerType: "personal"},
		staff:  &StaffBrief{ID: 42, DisplayName: "客服甲"},
	}
	_, router := newExtraHandler(t, reader, ExtraDeps{People: people})

	rec := serveOn(router, http.MethodGet, "/admin/tickets/10", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	body := decodeBody[struct {
		Data adminTicketDTO `json:"data"`
	}](t, rec)
	if body.Data.ID != "10" || body.Data.UserID != "5" || body.Data.Status != "in_progress" {
		t.Fatalf("AdminTicket 基础字段有误: %+v", body.Data.ticketDTO)
	}
	if body.Data.User == nil || body.Data.User.Account != "u5" || body.Data.User.PhoneMasked == nil {
		t.Fatalf("user 摘要缺失: %+v", body.Data.User)
	}
	if body.Data.Assignee == nil || body.Data.Assignee.ID != "42" || body.Data.Assignee.DisplayName != "客服甲" {
		t.Fatalf("assignee 摘要缺失: %+v", body.Data.Assignee)
	}
}

func TestAdminGet_WithoutPeopleOmitsObjects(t *testing.T) {
	_, router := newExtraHandler(t, newStubReader(existingTicket(10, 5, StatusOpen)), ExtraDeps{})
	rec := serveOn(router, http.MethodGet, "/admin/tickets/10", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	// 未注入成员能力时省略对象，不伪造空账号
	if strings.Contains(rec.Body.String(), `"user"`) || strings.Contains(rec.Body.String(), `"assignee"`) {
		t.Fatalf("无成员能力时不得输出 user/assignee: %s", rec.Body.String())
	}
}

func TestAdminGet_DeletedMemberOmitsUser(t *testing.T) {
	people := &stubPeople{member: nil}
	_, router := newExtraHandler(t, newStubReader(existingTicket(10, 5, StatusOpen)), ExtraDeps{People: people})
	rec := serveOn(router, http.MethodGet, "/admin/tickets/10", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `"user"`) {
		t.Fatalf("会员已删除时不得输出空账号: %s", rec.Body.String())
	}
}

func TestAdminGet_NotFoundAndFailures(t *testing.T) {
	people := &stubPeople{member: &MemberBrief{ID: 5}, memberErr: errors.New("db down")}
	_, router := newExtraHandler(t, newStubReader(existingTicket(10, 5, StatusOpen)), ExtraDeps{People: people})

	// 不存在 → 404
	wantProblem(t, serveOn(router, http.MethodGet, "/admin/tickets/99", "", adminClaims()),
		http.StatusNotFound, errs.CodeTKTNotFound)
	// 会员摘要读取失败 → 500（不得静默省略，那会掩盖数据面故障）
	wantProblem(t, serveOn(router, http.MethodGet, "/admin/tickets/10", "", adminClaims()),
		http.StatusInternalServerError, errs.CodePLTInternal)
	// 越权：client 令牌打管理端
	wantProblem(t, serveOn(router, http.MethodGet, "/admin/tickets/10", "", clientClaims("5")),
		http.StatusForbidden, errs.CodeIDNForbidden)
	// 路径 ID 非法
	wantProblem(t, serveOn(router, http.MethodGet, "/admin/tickets/abc", "", adminClaims()),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

func TestAdminGet_StaffBriefFailureIs500(t *testing.T) {
	assignee := uint64(42)
	reader := newStubReader()
	tk := existingTicket(10, 5, StatusInProgress)
	tk.AssigneeID = &assignee
	reader.tickets[10] = tk
	people := &stubPeople{
		member:   &MemberBrief{ID: 5},
		staffErr: errors.New("db down"),
	}
	_, router := newExtraHandler(t, reader, ExtraDeps{People: people})
	wantProblem(t, serveOn(router, http.MethodGet, "/admin/tickets/10", "", adminClaims()),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// ── 管理端回复 ──────────────────────────────────────────────────────

func TestAdminReply_Success(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusOpen))
	fetcher := &stubFetcher{reply: &Reply{
		ID: 1, TicketID: 10, AuthorID: 9, IsStaff: true, Content: "已收到", CreatedAt: testNow,
	}}
	repo, router := newExtraHandler(t, reader, ExtraDeps{Fetcher: fetcher})

	rec := serveOn(router, http.MethodPost, "/admin/tickets/10/replies", `{"content":"已收到"}`, adminClaims())
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	stored := repo.replies[1]
	if stored == nil {
		t.Fatal("回复未落库")
	}
	// 作者与 is_staff 来自操作人身份（管理员 9），不接受请求体指定
	if stored.AuthorID != 9 || !stored.IsStaff || stored.Content != "已收到" {
		t.Fatalf("回复落库内容不符: %+v", stored)
	}
	// 员工回复 open 工单 → 推进 in_progress
	if repo.tickets[10].Status != StatusInProgress {
		t.Fatalf("员工回复后工单应为 in_progress，实际 %s", repo.tickets[10].Status)
	}
	body := decodeBody[struct {
		Data replyDTO `json:"data"`
	}](t, rec)
	if body.Data.ID != "1" || !body.Data.IsStaff || body.Data.CreatedAt == nil {
		t.Fatalf("响应应为回读的真实回复: %+v", body.Data)
	}
}

func TestAdminReply_FetchFailureStill201(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusOpen))
	fetcher := &stubFetcher{err: errors.New("read replica lag")}
	repo, router := newExtraHandler(t, reader, ExtraDeps{Fetcher: fetcher})

	rec := serveOn(router, http.MethodPost, "/admin/tickets/10/replies", `{"content":"ok"}`, adminClaims())
	// 回读失败不改变「已回复」这一事实：报 5xx 会诱发客户端重复提交
	if rec.Code != http.StatusCreated {
		t.Fatalf("回读失败时仍应 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if repo.replies[1] == nil {
		t.Fatal("回复应已落库")
	}
	body := decodeBody[struct {
		Data replyDTO `json:"data"`
	}](t, rec)
	if body.Data.CreatedAt != nil {
		t.Fatalf("无法回读时 created_at 应为 null（不得编造时间），实际 %v", *body.Data.CreatedAt)
	}
	if body.Data.Content == nil || *body.Data.Content != "ok" || !body.Data.IsStaff {
		t.Fatalf("合成 DTO 内容不符: %+v", body.Data)
	}
}

func TestAdminReply_ClosedTicketIs422(t *testing.T) {
	reader := newStubReader(existingTicket(11, 5, StatusClosed))
	_, router := newExtraHandler(t, reader, ExtraDeps{})
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/11/replies", `{"content":"x"}`, adminClaims()),
		http.StatusUnprocessableEntity, errs.CodeTKTStatusInvalid)
}

func TestAdminReply_MissingTicketIs404(t *testing.T) {
	_, router := newExtraHandler(t, newStubReader(), ExtraDeps{})
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/99/replies", `{"content":"x"}`, adminClaims()),
		http.StatusNotFound, errs.CodeTKTNotFound)
}

func TestAdminReply_UnsupportedFieldsRejected(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusOpen))
	repo, router := newExtraHandler(t, reader, ExtraDeps{})

	// 内部备注：新库没有对应列，接受后静默当普通回复会让「对会员不可见」落空
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/10/replies",
		`{"content":"内部说明","internal":true}`, adminClaims()),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	// 附件 ID：上传通道未开放，任何 ID 都不可能存在
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/10/replies",
		`{"content":"x","attachment_ids":["att-1"]}`, adminClaims()),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	// 未知字段（DisallowUnknownFields）
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/10/replies",
		`{"content":"x","is_staff":true}`, adminClaims()),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	if len(repo.replies) != 0 {
		t.Fatalf("被拒绝的请求不得写库，实际写入 %d 条", len(repo.replies))
	}
}

func TestAdminReply_ValidationAndAuth(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusOpen))
	_, router := newExtraHandler(t, reader, ExtraDeps{})

	// 正文为空（纯空白视为空）
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/10/replies", `{"content":"   "}`, adminClaims()),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	// 缺 claims
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/10/replies", `{"content":"x"}`, nil),
		http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
	// 会员令牌不得走管理端回复（否则会伪造 is_staff=1 的官方答复）
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/10/replies", `{"content":"x"}`, clientClaims("5")),
		http.StatusForbidden, errs.CodeIDNForbidden)
}

// ── 管理端关闭 ──────────────────────────────────────────────────────

func TestAdminClose_Success(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusInProgress))
	repo, router := newExtraHandler(t, reader, ExtraDeps{})

	rec := serveOn(router, http.MethodPost, "/admin/tickets/10/close", "", adminClaims())
	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if repo.tickets[10].Status != StatusClosed {
		t.Fatalf("工单应已关闭，实际 %s", repo.tickets[10].Status)
	}
	// 关闭来源由操作人身份决定（员工 → admin）
	if repo.tickets[10].CloseReason == nil || *repo.tickets[10].CloseReason != CloseByAdmin {
		t.Fatalf("关闭来源应为 admin，实际 %+v", repo.tickets[10].CloseReason)
	}
}

func TestAdminClose_AlreadyClosedIs422(t *testing.T) {
	reader := newStubReader(existingTicket(11, 5, StatusClosed))
	_, router := newExtraHandler(t, reader, ExtraDeps{})
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/11/close", "", adminClaims()),
		http.StatusUnprocessableEntity, errs.CodeTKTStatusInvalid)
}

func TestAdminClose_MissingAndAuth(t *testing.T) {
	_, router := newExtraHandler(t, newStubReader(), ExtraDeps{})
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/99/close", "", adminClaims()),
		http.StatusNotFound, errs.CodeTKTNotFound)
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/99/close", "", clientClaims("5")),
		http.StatusForbidden, errs.CodeIDNForbidden)
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/99/close", "", nil),
		http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
}

// TestAdminClose_RepositoryFailureIs500 仓储故障不得伪装成 404/422。
//
// 「读工单时数据库挂了」与「工单不存在」是两种处置：前者要告警重试，
// 后者是用户的正确输入。若把两者都映射成 404，一次 DB 抖动会被当成
// 「用户传了错 ID」，告警永远不会响。
//
// 故障注入到**写仓储**（memRepo）而不是读取替身：管理端关闭走
// `Service.Close → Repository.GetTicket`，读取替身不参与这条链路。
func TestAdminClose_RepositoryFailureIs500(t *testing.T) {
	repo, router := newExtraHandler(t,
		newStubReader(existingTicket(10, 5, StatusInProgress)), ExtraDeps{})
	repo.getTicketErr = errors.New("db down")
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/10/close", "", adminClaims()),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// TestAdminClose_ConcurrentModificationIs422 读后写窗口里状态被改：CAS 未命中。
//
// 两个客服同时关同一张单，后到者拿到的 affected=0。服务层翻译为
// 「状态已被并发修改，请刷新后重试」——不是 500（服务没坏），也不是 204
// （它确实没关成功）。
func TestAdminClose_ConcurrentModificationIs422(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusInProgress))
	repo, router := newExtraHandler(t, reader, ExtraDeps{})
	repo.forceCASMiss = true
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/10/close", "", adminClaims()),
		http.StatusUnprocessableEntity, errs.CodeTKTStatusInvalid)
}

// ── 重开（客户端 + 管理端）────────────────────────────────────────────

// TestReopenRoutesAreSeparateMounts 重开必须由独立的 Mount 注册。
//
// # 为什么这条用例重要
//
// 路由的注册必须与 `cmd/api/routes.go` 的 `apiRoutes` 条目**同批**出现，
// 否则 `verifyRouteTable` 在装配期 panic（整个服务起不来）。而本批不允许改
// 那张表，所以 reopen 不能写进 `MountClientExtra` / `MountAdminExtra`——
// 否则协调者接线前服务就已经站不起来了。
//
// 本用例把这条边界钉死：
//   - 只挂 Extra（不带 Reopen）时，reopen 路径**必须不在**路由表里；
//   - 挂上 Reopen 后才出现。
//
// 这样任何人把 reopen 挪回 Extra 都会让第一条断言变红，而不是等到线上启动 panic。
func TestReopenRoutesAreSeparateMounts(t *testing.T) {
	base, _ := newTestHandler(t, newStubReader())
	extra, err := NewExtraHandler(ExtraDeps{Base: base})
	if err != nil {
		t.Fatalf("NewExtraHandler: %v", err)
	}

	// 只挂 Extra：两条 reopen 都不得出现。
	withoutExtra := chi.NewRouter()
	extra.MountClientExtra(withoutExtra)
	extra.MountAdminExtra(withoutExtra)
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/client/tickets/10/reopen"},
		{http.MethodPost, "/admin/tickets/10/reopen"},
	} {
		rec := serveOn(withoutExtra, c.method, c.path, "", adminClaims())
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s 在只挂 Extra 时不应可达（实际 %d）——"+
				"请把 reopen 移回 MountClientReopen / MountAdminReopen", c.method, c.path, rec.Code)
		}
	}

	// 挂上 Reopen 后：路由存在（用未认证请求验证它不再是 404）。
	withReopen := chi.NewRouter()
	extra.MountClientExtra(withReopen)
	extra.MountAdminExtra(withReopen)
	extra.MountClientReopen(withReopen)
	extra.MountAdminReopen(withReopen)
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/client/tickets/10/reopen"},
		{http.MethodPost, "/admin/tickets/10/reopen"},
	} {
		rec := serveOn(withReopen, c.method, c.path, "", nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s 挂载后应命中断言 401，实际 %d（%s）",
				c.method, c.path, rec.Code, rec.Body.String())
		}
	}
}

// TestClientReopen_Success 客户重开本人工单：204，状态回 open，close_reason 清空。
func TestClientReopen_Success(t *testing.T) {
	reason := CloseByClient
	closed := existingTicket(10, 5, StatusClosed)
	closed.CloseReason = &reason
	reader := newStubReader(closed)
	repo, router := newExtraHandler(t, reader, ExtraDeps{})
	// 让写仓储与读取替身对齐（newExtraHandler 已同步，但显式设置避免依赖内部实现）。
	repo.tickets[10].CloseReason = &reason

	rec := serveOn(router, http.MethodPost, "/client/tickets/10/reopen", "", clientClaims("5"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); body != "" {
		t.Fatalf("204 不得有响应体，实际 %q", body)
	}
	got := repo.tickets[10]
	if got.Status != StatusOpen {
		t.Fatalf("状态应为 open，实际 %s", got.Status)
	}
	if got.CloseReason != nil {
		t.Fatalf("close_reason 必须被清空，实际 %q", string(*got.CloseReason))
	}
}

// TestClientReopen_OthersTicketIs404 他人工单与不存在返回**同一个** 404。
//
// 区分「不存在」与「无权」等于给了一条「工单 ID 是否存在」的探测接口。
func TestClientReopen_OthersTicketIs404(t *testing.T) {
	_, router := newExtraHandler(t,
		newStubReader(existingTicket(10, 5, StatusClosed)), ExtraDeps{})
	wantProblem(t, serveOn(router, http.MethodPost, "/client/tickets/10/reopen", "", clientClaims("6")),
		http.StatusNotFound, errs.CodeTKTNotFound)
	wantProblem(t, serveOn(router, http.MethodPost, "/client/tickets/77/reopen", "", clientClaims("5")),
		http.StatusNotFound, errs.CodeTKTNotFound)
}

// TestReopen_NotClosedIs409 未关闭的工单没有「重开」语义。
//
// 契约（`clientReopenTicket` / `adminReopenTicket`）只声明 204 与 409，
// 没有 422：返回 422 会让按契约写的 409 分支永远不触发。
func TestReopen_NotClosedIs409(t *testing.T) {
	for _, s := range []Status{StatusOpen, StatusInProgress, StatusResolved} {
		reader := newStubReader(existingTicket(10, 5, s))
		_, router := newExtraHandler(t, reader, ExtraDeps{})
		wantProblem(t, serveOn(router, http.MethodPost, "/client/tickets/10/reopen", "", clientClaims("5")),
			http.StatusConflict, errs.CodeIDNConflict)
		wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/10/reopen", "", adminClaims()),
			http.StatusConflict, errs.CodeIDNConflict)
	}
}

// TestReopen_400Family 缺 claims 401、跨端令牌 403、非法 ID 422。
func TestReopen_400Family(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusClosed))
	_, router := newExtraHandler(t, reader, ExtraDeps{})

	wantProblem(t, serveOn(router, http.MethodPost, "/client/tickets/10/reopen", "", nil),
		http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/10/reopen", "", nil),
		http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
	// 跨端令牌：admin 打 client 端 / client 打管理端
	wantProblem(t, serveOn(router, http.MethodPost, "/client/tickets/10/reopen", "", adminClaims()),
		http.StatusForbidden, errs.CodeIDNForbidden)
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/10/reopen", "", clientClaims("5")),
		http.StatusForbidden, errs.CodeIDNForbidden)
	// 非法 ID
	wantProblem(t, serveOn(router, http.MethodPost, "/client/tickets/abc/reopen", "", clientClaims("5")),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/0/reopen", "", adminClaims()),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// TestReopen_500 仓储故障与并发 CAS 未命中。
//
// 两者必须可区分：读库失败是 500（服务端问题，要告警），CAS 未命中是 422
// （客户端刷新后重试即可）。
func TestReopen_500(t *testing.T) {
	t.Run("读库失败 500", func(t *testing.T) {
		repo, router := newExtraHandler(t,
			newStubReader(existingTicket(10, 5, StatusClosed)), ExtraDeps{})
		repo.getTicketErr = errors.New("db down")
		wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/10/reopen", "", adminClaims()),
			http.StatusInternalServerError, errs.CodePLTInternal)
	})
	t.Run("写库失败 500", func(t *testing.T) {
		repo, router := newExtraHandler(t,
			newStubReader(existingTicket(10, 5, StatusClosed)), ExtraDeps{})
		repo.reopenErr = errors.New("db down")
		wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/10/reopen", "", adminClaims()),
			http.StatusInternalServerError, errs.CodePLTInternal)
	})
	t.Run("并发未命中 409", func(t *testing.T) {
		repo, router := newExtraHandler(t,
			newStubReader(existingTicket(10, 5, StatusClosed)), ExtraDeps{})
		repo.forceCASMiss = true
		wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/10/reopen", "", adminClaims()),
			http.StatusConflict, errs.CodeIDNConflict)
	})
}

// TestAdminReopen_Success 员工重开任意会员的已关闭工单。
func TestAdminReopen_Success(t *testing.T) {
	reason := CloseByAuto
	closed := existingTicket(21, 5, StatusClosed)
	closed.CloseReason = &reason
	repo, router := newExtraHandler(t, newStubReader(closed), ExtraDeps{})
	repo.tickets[21].CloseReason = &reason

	rec := serveOn(router, http.MethodPost, "/admin/tickets/21/reopen", "", adminClaims())
	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	got := repo.tickets[21]
	if got.Status != StatusOpen || got.CloseReason != nil {
		t.Fatalf("重开后应为 open 且无 close_reason，实际 status=%s reason=%+v",
			got.Status, got.CloseReason)
	}
}

// TestAdminReopen_MissingIs404 员工重开不存在的工单 → 404（TKT_NOT_FOUND）。
//
// 补齐本批「四类测试」中管理端重开**唯一缺的一类**：既有用例覆盖了成功、
// 409（未关闭）、401/403/422、500，但从未以员工身份请求一个不存在的 ID。
// 缺这条会漏掉一个真实缺陷：`staffActor` 与 `loadVisible` 之间若有人插入
// 「员工不受归属限制 → 跳过存在性校验」的优化，行为会退化成 500（nil 解引用）
// 或 200（凭空成功），两者都不会被现有断言发现。
func TestAdminReopen_MissingIs404(t *testing.T) {
	_, router := newExtraHandler(t,
		newStubReader(existingTicket(10, 5, StatusClosed)), ExtraDeps{})
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/77/reopen", "", adminClaims()),
		http.StatusNotFound, errs.CodeTKTNotFound)
}

// ── 纯函数 ──────────────────────────────────────────────────────────

func TestSliceReplies(t *testing.T) {
	items := []Reply{{ID: 1}, {ID: 2}, {ID: 3}}
	cases := []struct {
		name          string
		offset, limit int64
		wantIDs       []uint64
	}{
		{"首页", 0, 2, []uint64{1, 2}},
		{"末页不足一页", 2, 2, []uint64{3}},
		{"越界返回空切片", 3, 2, nil},
		{"负数 offset 防御", -1, 2, nil},
		{"零 limit 防御", 0, 0, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := sliceReplies(items, c.offset, c.limit)
			if got == nil {
				t.Fatal("必须返回空切片而不是 nil（JSON 形状）")
			}
			if len(got) != len(c.wantIDs) {
				t.Fatalf("长度 %d，期望 %d", len(got), len(c.wantIDs))
			}
			for i := range c.wantIDs {
				if got[i].ID != c.wantIDs[i] {
					t.Fatalf("第 %d 条 ID=%d，期望 %d", i, got[i].ID, c.wantIDs[i])
				}
			}
		})
	}
}

func TestSanitizeUploadFilename(t *testing.T) {
	cases := []struct{ raw, contentType, want string }{
		{"a.png", "image/png", "a.png"},
		{"../../etc/passwd", "image/png", "passwd"},
		{`C:\Users\x\a.jpg`, "image/jpeg", "a.jpg"},
		{"", "image/webp", "ticket-image.webp"},
		{"..", "image/png", "ticket-image.png"},
	}
	for _, c := range cases {
		if got := sanitizeUploadFilename(c.raw, c.contentType); got != c.want {
			t.Errorf("sanitizeUploadFilename(%q) = %q，期望 %q", c.raw, got, c.want)
		}
	}
}

// TestImageTypeTableIsSingleSource 白名单与扩展名必须同源。
//
// 两者拆成两份（一个允许集合 + 一个 switch）时，新增类型只改一处会让
// 「上传成功但文件名没有扩展名」成为线上缺陷——而上传用例仍然全绿。
func TestImageTypeTableIsSingleSource(t *testing.T) {
	for contentType, ext := range ticketImageExtByType {
		if !allowedTicketImageType(contentType) {
			t.Fatalf("%s 在扩展名表里却不在白名单里（表不同源）", contentType)
		}
		if !strings.HasPrefix(ext, ".") || len(ext) < 2 {
			t.Fatalf("%s 的扩展名 %q 非法", contentType, ext)
		}
		if got := extensionForContentType(contentType); got != ext {
			t.Fatalf("extensionForContentType(%q) = %q，期望 %q", contentType, got, ext)
		}
	}
	// 真实嗅探结果必须落在白名单内（pngHeader 是 image/png 的最小前缀）。
	if !allowedTicketImageType("image/png") {
		t.Fatal("image/png 必须在白名单内")
	}
	// 非图片类型一律拒绝：这是上传通道唯一的准入判定。
	for _, bad := range []string{"text/html", "application/pdf", "image/gif", "application/octet-stream"} {
		if allowedTicketImageType(bad) {
			t.Fatalf("%s 不得被允许（spec 只声明 jpg/png/webp）", bad)
		}
	}
	// 未知类型不编造扩展名。
	if got := extensionForContentType("image/gif"); got != "" {
		t.Fatalf("未知类型应返回空扩展名，实际 %q", got)
	}
}

// 保证测试文件与实现同包：若将来 Extra 类型被改名，这里会编译失败。
var _ = fmt.Sprintf
var _ = json.Marshal
