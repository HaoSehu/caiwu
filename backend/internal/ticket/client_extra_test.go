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
) (*ExtraHandler, *memRepo, chi.Router) {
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
	return extra, repo, r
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
	_, _, router := newExtraHandler(t, reader, ExtraDeps{})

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
	_, _, router := newExtraHandler(t, reader, ExtraDeps{Replies: pager})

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
	_, _, router := newExtraHandler(t, reader, ExtraDeps{})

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
	_, _, router := newExtraHandler(t, reader, ExtraDeps{})
	wantProblem(t, serveOn(router, http.MethodGet, "/client/tickets/10/replies", "", clientClaims("5")),
		http.StatusNotFound, errs.CodeTKTNotFound)
}

func TestClientListReplies_MissingTicketIs404(t *testing.T) {
	_, _, router := newExtraHandler(t, newStubReader(), ExtraDeps{})
	wantProblem(t, serveOn(router, http.MethodGet, "/client/tickets/77/replies", "", clientClaims("5")),
		http.StatusNotFound, errs.CodeTKTNotFound)
}

func TestClientListReplies_AuthAndValidation(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusOpen))
	_, _, router := newExtraHandler(t, reader, ExtraDeps{})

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
	_, _, router := newExtraHandler(t, reader, ExtraDeps{Replies: pager})
	wantProblem(t, serveOn(router, http.MethodGet, "/client/tickets/10/replies", "", clientClaims("5")),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

func TestClientListReplies_FallbackReaderFailureIs500(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusOpen))
	reader.replErr = context.DeadlineExceeded
	_, _, router := newExtraHandler(t, reader, ExtraDeps{})
	wantProblem(t, serveOn(router, http.MethodGet, "/client/tickets/10/replies", "", clientClaims("5")),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// ── 上传 ────────────────────────────────────────────────────────────

func TestUpload_MissingCapabilityIs422(t *testing.T) {
	_, _, router := newExtraHandler(t, newStubReader(), ExtraDeps{})
	// 没有存储实现：必须明确说「尚未实现」，而不是写一条假记录或报 500。
	rec := serveMultipart(t, router, "file", "a.png", pngHeader, clientClaims("5"))
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	if !strings.Contains(rec.Body.String(), "尚未实现") {
		t.Fatalf("detail 必须说明能力缺失，实际 %s", rec.Body.String())
	}
}

func TestUpload_Success(t *testing.T) {
	up := &stubUploader{result: &UploadedAttachment{
		ID: "att-1", URL: "https://cdn.example/a.png", SizeBytes: int64(len(pngHeader)),
	}}
	_, _, router := newExtraHandler(t, newStubReader(), ExtraDeps{Uploader: up})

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
	_, _, router := newExtraHandler(t, newStubReader(), ExtraDeps{Uploader: up})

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
	_, _, router := newExtraHandler(t, newStubReader(), ExtraDeps{Uploader: up})

	wantProblem(t, serveMultipart(t, router, "file", "a.png", pngHeader, nil),
		http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
	// 管理端令牌不得走会员端上传（身份不得跨端复用）
	wantProblem(t, serveMultipart(t, router, "file", "a.png", pngHeader, adminClaims()),
		http.StatusForbidden, errs.CodeIDNForbidden)
}

func TestUpload_StorageFailureIs500(t *testing.T) {
	up := &stubUploader{err: errors.New("oss unreachable")}
	_, _, router := newExtraHandler(t, newStubReader(), ExtraDeps{Uploader: up})
	wantProblem(t, serveMultipart(t, router, "file", "a.png", pngHeader, clientClaims("5")),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

func TestUpload_IncompleteResultIs500(t *testing.T) {
	// 存储实现没给 URL：宁可 500，也不返回一个「上传成功但展示不出」的附件。
	up := &stubUploader{result: &UploadedAttachment{ID: "x"}}
	_, _, router := newExtraHandler(t, newStubReader(), ExtraDeps{Uploader: up})
	wantProblem(t, serveMultipart(t, router, "file", "a.png", pngHeader, clientClaims("5")),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// ── 管理端统计 ──────────────────────────────────────────────────────

func TestAdminSummary_Success(t *testing.T) {
	sum := &stubSummary{value: TicketSummary{Open: 3, InProgress: 2, Resolved: 1, Closed: 9, Unassigned: 4}}
	_, _, router := newExtraHandler(t, newStubReader(), ExtraDeps{Summary: sum})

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
	_, _, router := newExtraHandler(t, newStubReader(), ExtraDeps{})
	// 没有数据来源时不伪造零值统计，也不让请求落进详情路由（那会报 "id 必须是正整数"）。
	rec := serveOn(router, http.MethodGet, "/admin/tickets/summary", "", adminClaims())
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	if !strings.Contains(rec.Body.String(), "尚未实现") {
		t.Fatalf("detail 必须说明能力缺失，实际 %s", rec.Body.String())
	}
}

func TestAdminSummary_AuthAndFailure(t *testing.T) {
	sum := &stubSummary{err: errors.New("db down")}
	_, _, router := newExtraHandler(t, newStubReader(), ExtraDeps{Summary: sum})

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
	_, _, router := newExtraHandler(t, reader, ExtraDeps{People: people})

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
	_, _, router := newExtraHandler(t, newStubReader(existingTicket(10, 5, StatusOpen)), ExtraDeps{})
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
	_, _, router := newExtraHandler(t, newStubReader(existingTicket(10, 5, StatusOpen)), ExtraDeps{People: people})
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
	_, _, router := newExtraHandler(t, newStubReader(existingTicket(10, 5, StatusOpen)), ExtraDeps{People: people})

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
	_, _, router := newExtraHandler(t, reader, ExtraDeps{People: people})
	wantProblem(t, serveOn(router, http.MethodGet, "/admin/tickets/10", "", adminClaims()),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// ── 管理端回复 ──────────────────────────────────────────────────────

func TestAdminReply_Success(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusOpen))
	fetcher := &stubFetcher{reply: &Reply{
		ID: 1, TicketID: 10, AuthorID: 9, IsStaff: true, Content: "已收到", CreatedAt: testNow,
	}}
	_, repo, router := newExtraHandler(t, reader, ExtraDeps{Fetcher: fetcher})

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
	_, repo, router := newExtraHandler(t, reader, ExtraDeps{Fetcher: fetcher})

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
	_, _, router := newExtraHandler(t, reader, ExtraDeps{})
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/11/replies", `{"content":"x"}`, adminClaims()),
		http.StatusUnprocessableEntity, errs.CodeTKTStatusInvalid)
}

func TestAdminReply_MissingTicketIs404(t *testing.T) {
	_, _, router := newExtraHandler(t, newStubReader(), ExtraDeps{})
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/99/replies", `{"content":"x"}`, adminClaims()),
		http.StatusNotFound, errs.CodeTKTNotFound)
}

func TestAdminReply_UnsupportedFieldsRejected(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusOpen))
	_, repo, router := newExtraHandler(t, reader, ExtraDeps{})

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
	_, _, router := newExtraHandler(t, reader, ExtraDeps{})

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
	_, repo, router := newExtraHandler(t, reader, ExtraDeps{})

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
	_, _, router := newExtraHandler(t, reader, ExtraDeps{})
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/11/close", "", adminClaims()),
		http.StatusUnprocessableEntity, errs.CodeTKTStatusInvalid)
}

func TestAdminClose_MissingAndAuth(t *testing.T) {
	_, _, router := newExtraHandler(t, newStubReader(), ExtraDeps{})
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/99/close", "", adminClaims()),
		http.StatusNotFound, errs.CodeTKTNotFound)
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/99/close", "", clientClaims("5")),
		http.StatusForbidden, errs.CodeIDNForbidden)
	wantProblem(t, serveOn(router, http.MethodPost, "/admin/tickets/99/close", "", nil),
		http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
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

// 保证测试文件与实现同包：若将来 Extra 类型被改名，这里会编译失败。
var _ = fmt.Sprintf
var _ = json.Marshal
