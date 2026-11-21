package ticket

// HTTP 层单测。
//
// 覆盖重心与域单测一致：**拒绝路径优先**。工单接口的事故形态不是「少个字段」，
// 而是「鉴权缺失被当成匿名放行」「他人 ID 被读走」「已关闭工单还能回复」。
// 这三类都不需要数据库，用 httptest + 内存替身即可精确断言状态码与错误码。
//
// 复用 service_test.go 的 memRepo / mustService / existingTicket：同包测试共享
// 标识符，另造一套替身只会让「CAS 语义」出现两个版本，测出来的保证就不再一致。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 测试替身 ────────────────────────────────────────────────────────────

// testClaimsKey 是测试中注入 claims 的 context key（生产由中间件写入）。
type testClaimsKey struct{}

// stubReader 是 Reader 的内存替身。
type stubReader struct {
	tickets map[uint64]*Ticket
	replies []Reply

	byUser  []Ticket
	forAll  []Ticket
	total   int64
	getErr  error
	listErr error
	replErr error

	lastUserID uint64
	lastQuery  ListQuery
}

func newStubReader(tickets ...*Ticket) *stubReader {
	r := &stubReader{tickets: map[uint64]*Ticket{}}
	for _, item := range tickets {
		r.tickets[item.ID] = item
	}
	return r
}

func (s *stubReader) GetTicket(_ context.Context, id uint64) (*Ticket, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	t, ok := s.tickets[id]
	if !ok {
		return nil, ErrTicketNotFound
	}
	cp := *t
	return &cp, nil
}

func (s *stubReader) ListTicketsByUser(_ context.Context, userID uint64, q ListQuery) ([]Ticket, int64, error) {
	s.lastUserID, s.lastQuery = userID, q
	if s.listErr != nil {
		return nil, 0, s.listErr
	}
	return s.byUser, s.total, nil
}

func (s *stubReader) ListTicketsForAdmin(_ context.Context, q ListQuery) ([]Ticket, int64, error) {
	s.lastQuery = q
	if s.listErr != nil {
		return nil, 0, s.listErr
	}
	return s.forAll, s.total, nil
}

func (s *stubReader) ListReplies(_ context.Context, _ uint64) ([]Reply, error) {
	if s.replErr != nil {
		return nil, s.replErr
	}
	return s.replies, nil
}

// newTestHandler 构造被测 handler（写服务用内存仓储）。
//
// 写仓储与读取替身**共享同一批工单**：否则「详情返回 200、回复却 404」这种
// 只在测试装配里成立的分裂会掩盖真实问题。读取替身多提供的只有回复列表。
func newTestHandler(t *testing.T, reader Reader) (*Handler, *memRepo) {
	t.Helper()
	repo := newMemRepo()
	if sr, ok := reader.(*stubReader); ok {
		for _, item := range sr.tickets {
			repo.tickets[item.ID] = item
			if item.ID > repo.nextTID {
				repo.nextTID = item.ID
			}
		}
	}
	svc := mustService(t, repo)
	h, err := NewHandler(HandlerDeps{
		Service: svc,
		Reader:  reader,
		ClaimsFrom: func(ctx context.Context) (*authz.Claims, bool) {
			c, ok := ctx.Value(testClaimsKey{}).(*authz.Claims)
			return c, ok
		},
	})
	if err != nil {
		t.Fatalf("构造 Handler 失败: %v", err)
	}
	return h, repo
}

// serve 在带（或不带）claims 的请求上运行完整路由。
func serve(h *Handler, method, path, body string, c *authz.Claims) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if c != nil {
		req = req.WithContext(context.WithValue(req.Context(), testClaimsKey{}, c))
	}
	r := chi.NewRouter()
	h.MountClient(r)
	h.MountAdmin(r)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// clientClaims / adminClaims 构造测试令牌。
func clientClaims(id string) *authz.Claims {
	return &authz.Claims{Subject: id, Type: authz.TypClient, ID: "jti-1"}
}

func adminClaims() *authz.Claims {
	return &authz.Claims{Subject: "9", Type: authz.TypAdmin, ID: "jti-2"}
}

// wantProblem 断言响应是 problem+json 且携带期望的状态码与业务码。
func wantProblem(t *testing.T, rec *httptest.ResponseRecorder, status int, code errs.Code) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("状态码应为 %d，实际 %d（body=%s）", status, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Fatalf("Content-Type 应为 application/problem+json，实际 %q", ct)
	}
	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("解析 problem 失败: %v（body=%s）", err, rec.Body.String())
	}
	if p.Code != code {
		t.Fatalf("错误码应为 %s，实际 %s", code, p.Code)
	}
	if p.Status != status {
		t.Fatalf("problem.status 应为 %d，实际 %d", status, p.Status)
	}
}

// decodeBody 解析 JSON 响应体。
func decodeBody[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	return v
}

// ── 构造器 fail-closed ──────────────────────────────────────────────

func TestNewHandler_FailClosed(t *testing.T) {
	svc := mustService(t, newMemRepo())
	reader := newStubReader()
	claims := func(context.Context) (*authz.Claims, bool) { return nil, false }

	cases := []struct {
		name string
		deps HandlerDeps
	}{
		{"缺 Service", HandlerDeps{Reader: reader, ClaimsFrom: claims}},
		{"缺 Reader", HandlerDeps{Service: svc, ClaimsFrom: claims}},
		{"缺 ClaimsFrom", HandlerDeps{Service: svc, Reader: reader}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := NewHandler(c.deps); err == nil {
				t.Fatal("依赖缺失时必须拒绝构造")
			}
		})
	}
}

// ── 鉴权 ────────────────────────────────────────────────────────────

func TestRequireAuth_401(t *testing.T) {
	h, _ := newTestHandler(t, newStubReader())
	cases := []struct{ method, path, body string }{
		{http.MethodGet, "/client/tickets", ""},
		{http.MethodPost, "/client/tickets", `{"subject":"x"}`},
		{http.MethodGet, "/client/tickets/1", ""},
		{http.MethodPost, "/client/tickets/1/replies", `{"content":"x"}`},
		{http.MethodPost, "/client/tickets/1/close", ""},
		{http.MethodGet, "/admin/tickets", ""},
		{http.MethodPost, "/admin/tickets/1/assign", `{"assignee_id":"9"}`},
		{http.MethodPost, "/admin/tickets/1/transition", `{"status":"resolved"}`},
	}
	for _, c := range cases {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			wantProblem(t, serve(h, c.method, c.path, c.body, nil),
				http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
		})
	}
}

func TestCrossTokenType_403(t *testing.T) {
	h, _ := newTestHandler(t, newStubReader())
	// admin 令牌打 client 端
	wantProblem(t, serve(h, http.MethodGet, "/client/tickets", "", adminClaims()),
		http.StatusForbidden, errs.CodeIDNForbidden)
	// client 令牌打管理端
	wantProblem(t, serve(h, http.MethodGet, "/admin/tickets", "", clientClaims("5")),
		http.StatusForbidden, errs.CodeIDNForbidden)
}

func TestBadSubject_403(t *testing.T) {
	h, _ := newTestHandler(t, newStubReader())
	wantProblem(t, serve(h, http.MethodGet, "/client/tickets", "", clientClaims("not-a-number")),
		http.StatusForbidden, errs.CodeIDNForbidden)
	// subject 为 "0" 不得回退成匿名或系统身份
	wantProblem(t, serve(h, http.MethodGet, "/client/tickets", "", clientClaims("0")),
		http.StatusForbidden, errs.CodeIDNForbidden)
}

// ── 非法参数 → 422 ──────────────────────────────────────────────────

func TestInvalidParams_422(t *testing.T) {
	// 预置 10 号工单（属于 5 号会员）：让「回复正文为空」这类用例走到
	// 正文校验而不是先被「工单不存在」挡下——否则测的就不是参数校验了。
	h, _ := newTestHandler(t, newStubReader(existingTicket(10, 5, StatusOpen)))
	cases := []struct {
		name, method, path, body string
		claims                   *authz.Claims
	}{
		{"路径 ID 非数字", http.MethodGet, "/client/tickets/abc", "", clientClaims("5")},
		{"路径 ID 为 0", http.MethodGet, "/client/tickets/0", "", clientClaims("5")},
		{"状态非法", http.MethodGet, "/client/tickets?status=closedx", "", clientClaims("5")},
		{"page 非法", http.MethodGet, "/client/tickets?page=0", "", clientClaims("5")},
		{"page_size 越界", http.MethodGet, "/client/tickets?page_size=101", "", clientClaims("5")},
		{"client 传 user_id", http.MethodGet, "/client/tickets?user_id=6", "", clientClaims("5")},
		{"排序字段不支持", http.MethodGet, "/client/tickets?sort=subject", "", clientClaims("5")},
		{"创建优先级非法", http.MethodPost, "/client/tickets", `{"subject":"x","priority":"critical"}`, clientClaims("5")},
		{"创建 service_id 非法", http.MethodPost, "/client/tickets", `{"subject":"x","service_id":"abc"}`, clientClaims("5")},
		{"创建含未知字段", http.MethodPost, "/client/tickets", `{"subject":"x","user_id":"6"}`, clientClaims("5")},
		{"回复正文为空", http.MethodPost, "/client/tickets/10/replies", `{"content":"  "}`, clientClaims("5")},
		{"回复引用 ID 非法", http.MethodPost, "/client/tickets/10/replies", `{"content":"x","quote_reply_id":"-1"}`, clientClaims("5")},
		{"指派 ID 为空", http.MethodPost, "/admin/tickets/10/assign", `{"assignee_id":""}`, adminClaims()},
		{"流转状态非法", http.MethodPost, "/admin/tickets/10/transition", `{"status":"openx"}`, adminClaims()},
		{"管理端 user_id 非法", http.MethodGet, "/admin/tickets?user_id=x", "", adminClaims()},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			wantProblem(t, serve(h, c.method, c.path, c.body, c.claims),
				http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
		})
	}
}

// ── 客户端列表 ──────────────────────────────────────────────────────

func TestClientList_Success(t *testing.T) {
	reader := newStubReader()
	closed := existingTicket(11, 5, StatusClosed)
	// 关闭来源是本用例的断言对象：显式赋值，而不是依赖「fixture 恰好为空」
	// 从而让断言变成「允许 null」的空转。
	reason := CloseByClient
	closed.CloseReason = &reason
	reader.byUser = []Ticket{*existingTicket(10, 5, StatusOpen), *closed}
	reader.total = 2
	h, _ := newTestHandler(t, reader)

	rec := serve(h, http.MethodGet, "/client/tickets?status=open&page=1&page_size=15", "", clientClaims("5"))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	// 身份必须取自 claims，且 status 过滤必须透传给读取层
	if reader.lastUserID != 5 {
		t.Fatalf("userID 应取自 claims(5)，实际 %d", reader.lastUserID)
	}
	if reader.lastQuery.Status == nil || *reader.lastQuery.Status != StatusOpen {
		t.Fatalf("status 过滤应透传 open，实际 %+v", reader.lastQuery)
	}
	if reader.lastQuery.UserID != nil {
		t.Fatal("客户端列表不得携带 user_id 过滤")
	}

	body := decodeBody[struct {
		Data struct {
			List  []ticketDTO `json:"list"`
			Page  int         `json:"page"`
			Total int         `json:"total"`
		} `json:"data"`
	}](t, rec)
	if len(body.Data.List) != 2 || body.Data.Total != 2 || body.Data.Page != 1 {
		t.Fatalf("分页信封不符合预期: %+v", body)
	}
	if body.Data.List[0].ID != "10" || body.Data.List[0].Status != "open" || body.Data.List[0].Priority != "normal" {
		t.Fatalf("工单 DTO 映射有误: %+v", body.Data.List[0])
	}
	// 已关闭工单的关闭来源是审计字段：列表 DTO 必须把它原样透出，
	// 不能因为「历史行可能为 null」就对所有 closed 工单都放行——
	// 旧写法在这里只 t.Logf，关闭来源被实现丢弃时测试仍是绿的（审计 TEST-VOID-1）。
	if body.Data.List[1].Status != "closed" {
		t.Fatalf("工单 11 应为 closed，实际 %q", body.Data.List[1].Status)
	}
	if body.Data.List[1].CloseReason == nil || *body.Data.List[1].CloseReason != string(CloseByClient) {
		t.Fatalf("已关闭工单必须带关闭来源 %q（审计字段被丢弃），实际 %+v",
			CloseByClient, body.Data.List[1].CloseReason)
	}
}

func TestClientList_EmptyIsArray(t *testing.T) {
	reader := newStubReader()
	h, _ := newTestHandler(t, reader)
	rec := serve(h, http.MethodGet, "/client/tickets", "", clientClaims("5"))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"list":[]`) {
		t.Fatalf("空列表必须序列化为 []，实际 %s", rec.Body.String())
	}
}

// ── 详情 ────────────────────────────────────────────────────────────

func TestClientGet_Success(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusOpen))
	recalled := testNow
	reader.replies = []Reply{
		{ID: 1, TicketID: 10, AuthorID: 5, Content: "补充一下", CreatedAt: testNow},
		{ID: 2, TicketID: 10, AuthorID: 7, IsStaff: true, Content: "已受理", CreatedAt: testNow},
		{ID: 3, TicketID: 10, AuthorID: 5, Content: "说错了", RecalledAt: &recalled, CreatedAt: testNow},
	}
	h, _ := newTestHandler(t, reader)

	rec := serve(h, http.MethodGet, "/client/tickets/10", "", clientClaims("5"))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	body := decodeBody[struct {
		Data struct {
			ID      string     `json:"id"`
			Replies []replyDTO `json:"replies"`
		} `json:"data"`
	}](t, rec).Data
	if body.ID != "10" || len(body.Replies) != 3 {
		t.Fatalf("详情应含 3 条回复，实际 %+v", body)
	}
	if body.Replies[1].IsStaff != true || body.Replies[1].AuthorID != "7" {
		t.Fatalf("员工回复应标记 is_staff 且作者为管理员 ID: %+v", body.Replies[1])
	}
	// 已召回回复：保留占位但正文为 null
	if body.Replies[2].Content != nil || body.Replies[2].RecalledAt == nil {
		t.Fatalf("已召回回复正文应为 null 且带 recalled_at: %+v", body.Replies[2])
	}
}

func TestClientGet_OtherUsersTicketIs404(t *testing.T) {
	reader := newStubReader(existingTicket(10, 6, StatusOpen))
	h, _ := newTestHandler(t, reader)
	// 越权必须表现为「不存在」，不得 403（403 会泄露 ID 是否存在）
	wantProblem(t, serve(h, http.MethodGet, "/client/tickets/10", "", clientClaims("5")),
		http.StatusNotFound, errs.CodeTKTNotFound)
}

func TestClientGet_MissingTicketIs404(t *testing.T) {
	h, _ := newTestHandler(t, newStubReader())
	wantProblem(t, serve(h, http.MethodGet, "/client/tickets/99", "", clientClaims("5")),
		http.StatusNotFound, errs.CodeTKTNotFound)
}

// ── 创建 ────────────────────────────────────────────────────────────

func TestClientCreate_Success(t *testing.T) {
	h, repo := newTestHandler(t, newStubReader())
	rec := serve(h, http.MethodPost, "/client/tickets",
		`{"subject":"  磁盘满了  ","department":"support","priority":"high"}`, clientClaims("5"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	var createdEnv struct {
		Data createdDTO `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createdEnv); err != nil {
		t.Fatalf("解析创建响应失败: %v", err)
	}
	created := createdEnv.Data
	if created.ID == "" || created.ID == "0" {
		t.Fatalf("创建响应必须带新 ID，实际 %+v", created)
	}
	if loc := rec.Header().Get("Location"); !strings.HasSuffix(loc, "/client/tickets/"+created.ID) {
		t.Fatalf("Location 应指向新工单，实际 %q", loc)
	}
	var newID uint64
	if _, err := fmt.Sscanf(created.ID, "%d", &newID); err != nil {
		t.Fatalf("无法解析新工单 ID %q: %v", created.ID, err)
	}
	stored := repo.tickets[newID]
	if stored == nil {
		t.Fatal("工单未落库")
	}
	// 归属来自 claims，而不是请求体
	if stored.UserID != 5 {
		t.Fatalf("工单归属应为 claims 用户 5，实际 %d", stored.UserID)
	}
	if stored.Subject != "磁盘满了" || stored.Priority != PriorityHigh || stored.Status != StatusOpen {
		t.Fatalf("落库内容不符合预期: %+v", stored)
	}
}

func TestClientCreate_AdminToken403(t *testing.T) {
	h, _ := newTestHandler(t, newStubReader())
	wantProblem(t, serve(h, http.MethodPost, "/client/tickets", `{"subject":"x"}`, adminClaims()),
		http.StatusForbidden, errs.CodeIDNForbidden)
}

// ── 回复 ────────────────────────────────────────────────────────────

func TestReply_ClosedTicketIs422(t *testing.T) {
	reader := newStubReader(existingTicket(11, 5, StatusClosed))
	h, _ := newTestHandler(t, reader)
	// 域服务在写库前拒绝；错误码必须是 TKT_STATUS_INVALID（422），不是 500
	wantProblem(t, serve(h, http.MethodPost, "/client/tickets/11/replies",
		`{"content":"还有问题"}`, clientClaims("5")),
		http.StatusUnprocessableEntity, errs.CodeTKTStatusInvalid)
}

func TestReply_BareSentinelMapsTo422(t *testing.T) {
	h, _ := newTestHandler(t, newStubReader())
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/client/tickets/11/replies", http.NoBody)
	// 适配器在条件 INSERT 里返回裸哨兵（未包装成 *errs.Error）。
	// 直接交给 errs.From 会变成 500——这里断言映射到 422。
	h.writeError(rec, req, ErrTicketClosed)
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodeTKTStatusInvalid)
}

func TestReply_Success(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusOpen))
	h, repo := newTestHandler(t, reader)
	rec := serve(h, http.MethodPost, "/client/tickets/10/replies",
		`{"content":"补充一下","attachments":[{"name":"a.png","url":"https://x/a.png","size_bytes":1024}]}`,
		clientClaims("5"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	r := repo.replies[1]
	if r == nil {
		t.Fatal("回复未落库")
	}
	// 作者与 is_staff 来自操作人身份，不接受请求体指定
	if r.AuthorID != 5 || r.IsStaff || len(r.Attachments) != 1 || r.Attachments[0].SizeBytes != 1024 {
		t.Fatalf("回复落库内容不符合预期: %+v", r)
	}
}

func TestReply_NotVisibleIs404(t *testing.T) {
	reader := newStubReader(existingTicket(10, 6, StatusOpen))
	h, _ := newTestHandler(t, reader)
	wantProblem(t, serve(h, http.MethodPost, "/client/tickets/10/replies",
		`{"content":"x"}`, clientClaims("5")),
		http.StatusNotFound, errs.CodeTKTNotFound)
}

// ── 关闭 ────────────────────────────────────────────────────────────

func TestClientClose_Success(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusOpen))
	h, repo := newTestHandler(t, reader)
	rec := serve(h, http.MethodPost, "/client/tickets/10/close", "", clientClaims("5"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if repo.tickets[10].Status != StatusClosed {
		t.Fatalf("工单应已关闭，实际 %s", repo.tickets[10].Status)
	}
	// 关闭来源由操作人身份决定（客户 → client），客户端不能自称 auto
	if repo.tickets[10].CloseReason == nil || *repo.tickets[10].CloseReason != CloseByClient {
		t.Fatalf("关闭来源应为 client，实际 %+v", repo.tickets[10].CloseReason)
	}
}

func TestClientClose_AlreadyClosedIs422(t *testing.T) {
	reader := newStubReader(existingTicket(11, 5, StatusClosed))
	h, _ := newTestHandler(t, reader)
	wantProblem(t, serve(h, http.MethodPost, "/client/tickets/11/close", "", clientClaims("5")),
		http.StatusUnprocessableEntity, errs.CodeTKTStatusInvalid)
}

// ── 管理端 ──────────────────────────────────────────────────────────

func TestAdminList_AcrossUsers(t *testing.T) {
	reader := newStubReader()
	reader.forAll = []Ticket{*existingTicket(10, 5, StatusOpen), *existingTicket(11, 6, StatusInProgress)}
	reader.total = 2
	h, _ := newTestHandler(t, reader)

	rec := serve(h, http.MethodGet, "/admin/tickets?user_id=6&status=in_progress", "", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if reader.lastQuery.UserID == nil || *reader.lastQuery.UserID != 6 {
		t.Fatalf("管理端 user_id 过滤应透传，实际 %+v", reader.lastQuery)
	}
	if reader.lastQuery.Status == nil || *reader.lastQuery.Status != StatusInProgress {
		t.Fatalf("管理端 status 过滤应透传，实际 %+v", reader.lastQuery)
	}
	body := decodeBody[struct {
		Data struct {
			List  []ticketDTO `json:"list"`
			Total int         `json:"total"`
		} `json:"data"`
	}](t, rec)
	if len(body.Data.List) != 2 || body.Data.Total != 2 {
		t.Fatalf("管理端列表应含跨用户工单: %+v", body)
	}
}

func TestAdminAssign_Success(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusOpen))
	h, repo := newTestHandler(t, reader)
	rec := serve(h, http.MethodPost, "/admin/tickets/10/assign", `{"assignee_id":"42"}`, adminClaims())
	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	got := repo.tickets[10]
	if got.AssigneeID == nil || *got.AssigneeID != 42 {
		t.Fatalf("指派人应为 42，实际 %+v", got.AssigneeID)
	}
	if got.Status != StatusInProgress {
		t.Fatalf("指派 open 工单应推进到 in_progress，实际 %s", got.Status)
	}
}

func TestAdminAssign_ResolvedTicketIs422(t *testing.T) {
	reader := newStubReader(existingTicket(11, 5, StatusResolved))
	h, _ := newTestHandler(t, reader)
	// 已解决/已关闭再指派会让「谁处理的」出现第二个答案
	wantProblem(t, serve(h, http.MethodPost, "/admin/tickets/11/assign", `{"assignee_id":"42"}`, adminClaims()),
		http.StatusUnprocessableEntity, errs.CodeTKTStatusInvalid)
}

func TestAdminTransition_SuccessAndIllegalEdge(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusInProgress), existingTicket(11, 5, StatusOpen))
	h, repo := newTestHandler(t, reader)

	rec := serve(h, http.MethodPost, "/admin/tickets/10/transition", `{"status":"resolved"}`, adminClaims())
	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if repo.tickets[10].Status != StatusResolved {
		t.Fatalf("应推进到 resolved，实际 %s", repo.tickets[10].Status)
	}

	// 跨步（open → resolved）必须被状态机拒绝
	wantProblem(t, serve(h, http.MethodPost, "/admin/tickets/11/transition", `{"status":"resolved"}`, adminClaims()),
		http.StatusUnprocessableEntity, errs.CodeTKTStatusInvalid)
}

func TestAdminTransition_ClosedByStaffRecordsAdmin(t *testing.T) {
	reader := newStubReader(existingTicket(10, 5, StatusResolved))
	h, repo := newTestHandler(t, reader)
	rec := serve(h, http.MethodPost, "/admin/tickets/10/transition", `{"status":"closed"}`, adminClaims())
	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if repo.tickets[10].CloseReason == nil || *repo.tickets[10].CloseReason != CloseByAdmin {
		t.Fatalf("员工关闭的来源应为 admin，实际 %+v", repo.tickets[10].CloseReason)
	}
}

// ── 读取故障 → 500（不泄露内部细节）────────────────────────────────

func TestReaderFailureIs500(t *testing.T) {
	reader := newStubReader()
	reader.listErr = context.DeadlineExceeded
	h, _ := newTestHandler(t, reader)
	wantProblem(t, serve(h, http.MethodGet, "/client/tickets", "", clientClaims("5")),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

func TestReaderMissingTicketSentinelIs404(t *testing.T) {
	reader := newStubReader()
	reader.getErr = ErrTicketNotFound
	h, _ := newTestHandler(t, reader)
	wantProblem(t, serve(h, http.MethodGet, "/client/tickets/10", "", clientClaims("5")),
		http.StatusNotFound, errs.CodeTKTNotFound)
}
