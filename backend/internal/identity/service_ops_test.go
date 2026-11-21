package identity

// service_ops_test.go —— 管理端「会员 × 服务」六个补全端点的传输层断言。
//
// 每个端点覆盖五类路径（任务验收要求）：
//
//	成功（200/201/202 + 响应形状）
//	401（无 claims —— 匿名请求）
//	403（claims 类型不对 —— 客户端令牌打管理端）
//	404（越权 / 目标不存在：服务不属于该会员、会员不存在、账户未开户）
//	500（仓储故障 —— 不得返回零值或空列表）
//
// 另加参数校验（422）与「PATCH 复用 UserService.setStatus 并吊销会话」这类
// 只在 HTTP 链路上才看得见的约束。
//
// 所有用例都用 httptest + 内存替身驱动，不触数据库、不签发真实 JWT。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// stubServiceOperations 是 ServiceOperationLister 的替身。
type stubServiceOperations struct {
	rows    []ServiceOperationRow
	total   int64
	err     error
	gotUser uint64
	gotSvc  uint64
	gotQ    struct{ Limit, Offset int32 }
}

func (s *stubServiceOperations) ListServiceOperations(_ context.Context,
	userID, serviceID uint64, limit, offset int32) ([]ServiceOperationRow, int64, error) {
	s.gotUser, s.gotSvc = userID, serviceID
	s.gotQ.Limit, s.gotQ.Offset = limit, offset
	if s.err != nil {
		return nil, 0, s.err
	}
	return s.rows, s.total, nil
}

// stubFinanceAccount 是 FinanceAccountReader 的替身。
type stubFinanceAccount struct {
	snap    *FinanceAccountSnapshot
	err     error
	gotUser uint64
}

func (s *stubFinanceAccount) GetUserFinanceAccount(_ context.Context,
	userID uint64) (*FinanceAccountSnapshot, error) {
	s.gotUser = userID
	if s.err != nil {
		return nil, s.err
	}
	if s.snap == nil {
		return nil, ErrFinanceAccountNotFound
	}
	return s.snap, nil
}

// stubTrackingStore 是 ServiceTrackingStore 的替身。
type stubTrackingStore struct {
	rows       []ServiceTrackingRow
	total      int64
	listErr    error
	createErr  error
	created    *ServiceTrackingRow
	gotInput   CreateTrackingInput
	gotUser    uint64
	gotService uint64
}

func (s *stubTrackingStore) ListTrackingRecords(_ context.Context,
	userID, serviceID uint64, _ int32, _ int32) ([]ServiceTrackingRow, int64, error) {
	s.gotUser, s.gotService = userID, serviceID
	if s.listErr != nil {
		return nil, 0, s.listErr
	}
	return s.rows, s.total, nil
}

func (s *stubTrackingStore) CreateTrackingRecord(_ context.Context,
	in CreateTrackingInput) (*ServiceTrackingRow, error) {
	s.gotInput = in
	if s.createErr != nil {
		return nil, s.createErr
	}
	if s.created != nil {
		return s.created, nil
	}
	return &ServiceTrackingRow{
		ID: 77, Content: in.Content, Author: "运维甲", CreatedAt: in.At,
		Attachments: []ServiceTrackingAttachment{},
	}, nil
}

// stubTransfers 是 ServiceTransferrer 的替身。
type stubTransfers struct {
	op     *ServiceOperationRow
	err    error
	gotIn  TransferServiceInput
	called bool
}

func (s *stubTransfers) TransferService(_ context.Context,
	in TransferServiceInput) (*ServiceOperationRow, error) {
	s.called, s.gotIn = true, in
	if s.err != nil {
		return nil, s.err
	}
	if s.op != nil {
		return s.op, nil
	}
	return &ServiceOperationRow{
		ID: in.ServiceID, Action: "transfer", Status: "succeeded",
		Actor: "admin", CreatedAt: in.At,
	}, nil
}

// stubAuditor 是 AdminActionAuditor 的替身。
type stubAuditor struct {
	events []AdminActionEvent
	err    error
}

func (s *stubAuditor) RecordAdminAction(_ context.Context, e *AdminActionEvent) error {
	if s.err != nil {
		return s.err
	}
	s.events = append(s.events, *e)
	return nil
}

// ── 装配 ────────────────────────────────────────────────────────────────

// serviceOpsFixture 是补全端点的完整依赖。
type serviceOpsFixture struct {
	*httpFixture
	operations *stubServiceOperations
	finance    *stubFinanceAccount
	tracking   *stubTrackingStore
	transfers  *stubTransfers
	auditor    *stubAuditor
	ops        *ServiceOpsHandler
}

// newServiceOpsFixture 装配「既有 Handler + 补全 Handler」。
func newServiceOpsFixture(t *testing.T) *serviceOpsFixture {
	t.Helper()
	base := newHTTPFixture(t, "###00000000000000000000000000000000")
	f := &serviceOpsFixture{
		httpFixture: base,
		operations:  &stubServiceOperations{},
		finance:     &stubFinanceAccount{},
		tracking:    &stubTrackingStore{},
		transfers:   &stubTransfers{},
		auditor:     &stubAuditor{},
	}
	ops, err := NewServiceOpsHandler(ServiceOpsDeps{
		Base:       base.handler,
		Operations: f.operations,
		Finance:    f.finance,
		Tracking:   f.tracking,
		Transfers:  f.transfers,
		Auditor:    f.auditor,
	})
	if err != nil {
		t.Fatalf("NewServiceOpsHandler: %v", err)
	}
	f.ops = ops
	return f
}

// router 把既有三组路由与补全路由挂到同一棵树上。
//
// 与生产装配同构：`MountAdminExtra` 与 `MountAdmin` 并列（路径不重叠，
// chi 不会 panic），claims 注入也走同一份 `httpFixture.claims`。
func (f *serviceOpsFixture) router() chi.Router {
	r := chi.NewRouter()
	f.handler.MountPublic(r)
	f.handler.MountClient(r)
	f.handler.MountAdmin(r)
	f.ops.MountAdminExtra(r)
	return r
}

// do 发送请求到「既有 + 补全」合成路由。
func (f *serviceOpsFixture) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, http.NoBody)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	r.RemoteAddr = "203.0.113.7:51234"
	r.Header.Set("User-Agent", "Mozilla/5.0 (test)")
	w := httptest.NewRecorder()
	f.router().ServeHTTP(w, r)
	return w
}

// TestServiceOpsHandlerFailClosed 六个依赖缺任一都必须拒绝构造。
func TestServiceOpsHandlerFailClosed(t *testing.T) {
	base := newHTTPFixture(t, "###00000000000000000000000000000000")
	ok := ServiceOpsDeps{
		Base:       base.handler,
		Operations: &stubServiceOperations{},
		Finance:    &stubFinanceAccount{},
		Tracking:   &stubTrackingStore{},
		Transfers:  &stubTransfers{},
		Auditor:    &stubAuditor{},
	}
	if _, err := NewServiceOpsHandler(ok); err != nil {
		t.Fatalf("完整依赖应可构造：%v", err)
	}
	cases := map[string]func(*ServiceOpsDeps){
		"Base":       func(d *ServiceOpsDeps) { d.Base = nil },
		"Operations": func(d *ServiceOpsDeps) { d.Operations = nil },
		"Finance":    func(d *ServiceOpsDeps) { d.Finance = nil },
		"Tracking":   func(d *ServiceOpsDeps) { d.Tracking = nil },
		"Transfers":  func(d *ServiceOpsDeps) { d.Transfers = nil },
		"Auditor":    func(d *ServiceOpsDeps) { d.Auditor = nil },
	}
	for name, mutate := range cases {
		deps := ok
		mutate(&deps)
		if _, err := NewServiceOpsHandler(deps); err == nil {
			t.Fatalf("%s 为 nil 时必须拒绝构造", name)
		}
	}
}

// TestServiceOpsRoutesMounted 六条路由必须完整（缺一条就是线上 404）。
//
// `{service_id}` 必须逐字出现在路径里：spectest 按字符串精确比对，
// 写成 `{id}` 会让 spec 与运行期路由永远对不上。
func TestServiceOpsRoutesMounted(t *testing.T) {
	f := newServiceOpsFixture(t)
	r := chi.NewRouter()
	f.ops.MountAdminExtra(r)

	var got []string
	if err := chi.Walk(r, func(method, route string, _ http.Handler,
		_ ...func(http.Handler) http.Handler) error {
		got = append(got, method+" "+route)
		return nil
	}); err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}
	want := []string{
		"PATCH /admin/identity/users/{id}/status",
		"GET /admin/identity/users/{id}/finance_account",
		"POST /admin/identity/users/{id}/services/{service_id}/transfers",
		"GET /admin/identity/users/{id}/services/{service_id}/tracking_records",
		"POST /admin/identity/users/{id}/services/{service_id}/tracking_records",
		"GET /admin/identity/users/{id}/services/{service_id}/operation_logs",
	}
	for _, w := range want {
		if !containsString(got, w) {
			t.Fatalf("缺少路由 %q，实际 %v", w, got)
		}
	}
}

// ── PATCH .../status ────────────────────────────────────────────────────

// TestAdminUpdateUserStatusDisable 成功禁用：落库 + 吊销全部会话 + 写审计 + 回 AdminUser。
func TestAdminUpdateUserStatusDisable(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodPatch, "/admin/identity/users/508/status",
		`{"status":"disabled","reason":"多次异常登录"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if got := f.users.users[508].Status; got != UserDisabled {
		t.Fatalf("用户状态应为 disabled，实际 %d", got)
	}
	// 禁用必须吊销**全部会话**（主体级水位），不是踢一个 jti。
	if len(f.sessions.calls) != 1 || !strings.HasSuffix(f.sessions.calls[0], "/508") {
		t.Fatalf("必须吊销该会员全部会话，实际 %v", f.sessions.calls)
	}
	if len(f.auditor.events) != 1 {
		t.Fatalf("必须写一条审计，实际 %d", len(f.auditor.events))
	}
	ev := f.auditor.events[0]
	if ev.Action != "identity.user.status_changed" || ev.TargetID != 508 ||
		!strings.Contains(ev.Detail, "多次异常登录") {
		t.Fatalf("审计事件不符：%+v", ev)
	}

	var dto adminUserDTO
	decodeData(t, w, &dto)
	if dto.ID != "508" || dto.Status != "disabled" {
		t.Fatalf("响应应为更新后的 AdminUser：%+v", dto)
	}
}

// TestAdminUpdateUserStatusEnable 启用不吊销会话（服务层语义）。
func TestAdminUpdateUserStatusEnable(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	f.users.users[508].Status = UserDisabled

	w := f.do(t, http.MethodPatch, "/admin/identity/users/508/status", `{"status":"active"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if got := f.users.users[508].Status; got != UserActive {
		t.Fatalf("用户状态应为 active，实际 %d", got)
	}
	if len(f.sessions.calls) != 0 {
		t.Fatalf("启用不得吊销会话，实际 %v", f.sessions.calls)
	}
}

// TestAdminUpdateUserStatus401 匿名请求必须 401。
func TestAdminUpdateUserStatus401(t *testing.T) {
	f := newServiceOpsFixture(t)
	w := f.do(t, http.MethodPatch, "/admin/identity/users/508/status", `{"status":"disabled"}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("期望 401，得到 %d", w.Code)
	}
}

// TestAdminUpdateUserStatus403 客户端令牌打管理端必须 403。
func TestAdminUpdateUserStatus403(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asClient("508")
	w := f.do(t, http.MethodPatch, "/admin/identity/users/508/status", `{"status":"disabled"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("期望 403，得到 %d", w.Code)
	}
	if code := problemCode(t, w); code != errs.CodeIDNForbidden {
		t.Fatalf("期望 IDN_FORBIDDEN，得到 %s", code)
	}
}

// TestAdminUpdateUserStatus404 不存在的会员必须 404（不是静默成功）。
func TestAdminUpdateUserStatus404(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	w := f.do(t, http.MethodPatch, "/admin/identity/users/9999/status", `{"status":"disabled"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("期望 404，得到 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestAdminUpdateUserStatus500 仓储故障必须 500 且不写审计。
func TestAdminUpdateUserStatus500(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	f.users.getErr = errors.New("db down")

	w := f.do(t, http.MethodPatch, "/admin/identity/users/508/status", `{"status":"disabled"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，得到 %d", w.Code)
	}
	if len(f.auditor.events) != 0 {
		t.Fatalf("业务失败时不得留下「已变更」审计：%+v", f.auditor.events)
	}
}

// TestAdminUpdateUserStatusBadEnum 非法枚举是 422（不得静默当成 active）。
func TestAdminUpdateUserStatusBadEnum(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	w := f.do(t, http.MethodPatch, "/admin/identity/users/508/status", `{"status":"frozen"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if code := problemCode(t, w); code != errs.CodePLTValidationFailed {
		t.Fatalf("期望 PLT_VALIDATION_FAILED，得到 %s", code)
	}
}

// TestAdminUpdateUserStatusReasonTooLong 超长原因 422（契约 maxLength 500）。
func TestAdminUpdateUserStatusReasonTooLong(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	long := strings.Repeat("原", 501)
	w := f.do(t, http.MethodPatch, "/admin/identity/users/508/status",
		`{"status":"disabled","reason":"`+long+`"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，得到 %d", w.Code)
	}
}

// ── GET .../finance_account ─────────────────────────────────────────────

// TestAdminGetUserFinanceAccount 成功返回账户与批次剩余（整数分）。
func TestAdminGetUserFinanceAccount(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	at := nowTime()
	f.finance.snap = &FinanceAccountSnapshot{
		UserID: 508, Currency: "CNY", AvailableCents: 123456, FrozenCents: 500,
		LotsRemainingCents: 122956, Version: 7, UpdatedAt: &at,
	}

	w := f.do(t, http.MethodGet, "/admin/identity/users/508/finance_account", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if f.finance.gotUser != 508 {
		t.Fatalf("会员 ID 未透传：%d", f.finance.gotUser)
	}
	var dto financeAccountDTO
	decodeData(t, w, &dto)
	if dto.UserID != "508" || dto.AvailableCents != 123456 || dto.LotsRemainingCents != 122956 {
		t.Fatalf("账户映射错误：%+v", dto)
	}
	if dto.Currency != "CNY" || dto.Version != 7 || dto.UpdatedAt == nil {
		t.Fatalf("账户字段缺失：%+v", dto)
	}
}

// TestAdminGetUserFinanceAccount401 匿名 401。
func TestAdminGetUserFinanceAccount401(t *testing.T) {
	f := newServiceOpsFixture(t)
	w := f.do(t, http.MethodGet, "/admin/identity/users/508/finance_account", "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("期望 401，得到 %d", w.Code)
	}
}

// TestAdminGetUserFinanceAccount403 客户端令牌 403。
func TestAdminGetUserFinanceAccount403(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asClient("508")
	w := f.do(t, http.MethodGet, "/admin/identity/users/508/finance_account", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("期望 403，得到 %d", w.Code)
	}
}

// TestAdminGetUserFinanceAccount404 会员不存在 → 404（不是「账户未开户」）。
func TestAdminGetUserFinanceAccount404(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	w := f.do(t, http.MethodGet, "/admin/identity/users/9999/finance_account", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("期望 404，得到 %d", w.Code)
	}
}

// TestAdminGetUserFinanceAccountNotOpened 会员存在但未开户 → 404。
func TestAdminGetUserFinanceAccountNotOpened(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	// snap 为 nil 时替身返回 ErrFinanceAccountNotFound。
	w := f.do(t, http.MethodGet, "/admin/identity/users/508/finance_account", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("期望 404，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if code := problemCode(t, w); code != errs.CodePLTNotFound {
		t.Fatalf("期望 PLT_NOT_FOUND，得到 %s", code)
	}
}

// TestAdminGetUserFinanceAccount500 仓储故障 500（不得回零值账户）。
func TestAdminGetUserFinanceAccount500(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	f.finance.err = errors.New("finance down")
	w := f.do(t, http.MethodGet, "/admin/identity/users/508/finance_account", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，得到 %d", w.Code)
	}
}

// ── POST .../services/{service_id}/transfers ────────────────────────────

// TestAdminTransferUserService 成功：202 + ServiceOperation + 入参透传。
func TestAdminTransferUserService(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	// 接收方必须存在且启用。
	f.users.users[600] = testUser(600, "other@example.com", f.users.users[508].PasswordHash, UserActive)

	w := f.do(t, http.MethodPost,
		"/admin/identity/users/508/services/9001/transfers",
		`{"target_user_id":"600","reason":"客户要求过户"}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("期望 202，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if !f.transfers.called {
		t.Fatal("必须调用转移用例")
	}
	in := f.transfers.gotIn
	if in.FromUserID != 508 || in.ServiceID != 9001 || in.TargetUserID != 600 {
		t.Fatalf("转移入参错误：%+v", in)
	}
	if in.Reason != "客户要求过户" || in.OperatorID != 1 {
		t.Fatalf("原因或操作人错误：%+v", in)
	}
	var dto serviceOperationDTO
	decodeData(t, w, &dto)
	if dto.Action != "transfer" || dto.Status != "succeeded" || dto.Actor != "admin" {
		t.Fatalf("响应应为 ServiceOperation：%+v", dto)
	}
}

// TestAdminTransferUserService401 匿名 401。
func TestAdminTransferUserService401(t *testing.T) {
	f := newServiceOpsFixture(t)
	w := f.do(t, http.MethodPost, "/admin/identity/users/508/services/9001/transfers",
		`{"target_user_id":"600","reason":"客户要求过户"}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("期望 401，得到 %d", w.Code)
	}
}

// TestAdminTransferUserService403 客户端令牌 403。
func TestAdminTransferUserService403(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asClient("508")
	w := f.do(t, http.MethodPost, "/admin/identity/users/508/services/9001/transfers",
		`{"target_user_id":"600","reason":"客户要求过户"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("期望 403，得到 %d", w.Code)
	}
}

// TestAdminTransferUserService404 会员不存在 → 404。
func TestAdminTransferUserService404(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	w := f.do(t, http.MethodPost, "/admin/identity/users/9999/services/9001/transfers",
		`{"target_user_id":"600","reason":"客户要求过户"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("期望 404，得到 %d", w.Code)
	}
	if f.transfers.called {
		t.Fatal("会员不存在时不得调用转移用例")
	}
}

// TestAdminTransferUserServiceRepoNotFound 服务不属于该会员 → 404（不是 403）。
func TestAdminTransferUserServiceRepoNotFound(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	f.users.users[600] = testUser(600, "other@example.com", f.users.users[508].PasswordHash, UserActive)
	f.transfers.err = ErrServiceNotFound

	w := f.do(t, http.MethodPost, "/admin/identity/users/508/services/9001/transfers",
		`{"target_user_id":"600","reason":"客户要求过户"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("期望 404，得到 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestAdminTransferUserServiceConflict 并发归属变更 / 未结清账单 → 409。
func TestAdminTransferUserServiceConflict(t *testing.T) {
	for _, sentinel := range []error{ErrServiceOwnershipChanged, ErrServiceUnsettledInvoices} {
		f := newServiceOpsFixture(t)
		f.asAdmin()
		f.users.users[600] = testUser(600, "other@example.com", f.users.users[508].PasswordHash, UserActive)
		f.transfers.err = sentinel

		w := f.do(t, http.MethodPost, "/admin/identity/users/508/services/9001/transfers",
			`{"target_user_id":"600","reason":"客户要求过户"}`)
		if w.Code != http.StatusConflict {
			t.Fatalf("%v 应映射 409，得到 %d（body=%s）", sentinel, w.Code, w.Body.String())
		}
	}
}

// TestAdminTransferUserService500 仓储故障 500。
func TestAdminTransferUserService500(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	f.users.users[600] = testUser(600, "other@example.com", f.users.users[508].PasswordHash, UserActive)
	f.transfers.err = errors.New("db down")

	w := f.do(t, http.MethodPost, "/admin/identity/users/508/services/9001/transfers",
		`{"target_user_id":"600","reason":"客户要求过户"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，得到 %d", w.Code)
	}
}

// TestAdminTransferUserServiceValidation 参数校验：同一接收方、原因过短、接收方禁用/不存在。
func TestAdminTransferUserServiceValidation(t *testing.T) {
	cases := map[string]struct {
		body string
		prep func(*serviceOpsFixture)
	}{
		"接收方等于持有人": {body: `{"target_user_id":"508","reason":"客户要求过户"}`},
		"原因过短":     {body: `{"target_user_id":"600","reason":"停"}`},
		"接收方不存在":   {body: `{"target_user_id":"601","reason":"客户要求过户"}`},
		"接收方已禁用": {body: `{"target_user_id":"600","reason":"客户要求过户"}`,
			prep: func(f *serviceOpsFixture) {
				f.users.users[600] = testUser(600, "other@example.com",
					f.users.users[508].PasswordHash, UserDisabled)
			}},
	}
	for name, c := range cases {
		f := newServiceOpsFixture(t)
		f.asAdmin()
		f.users.users[600] = testUser(600, "other@example.com", f.users.users[508].PasswordHash, UserActive)
		if c.prep != nil {
			c.prep(f)
		}
		w := f.do(t, http.MethodPost, "/admin/identity/users/508/services/9001/transfers", c.body)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s：期望 422，得到 %d（body=%s）", name, w.Code, w.Body.String())
		}
		if f.transfers.called {
			t.Fatalf("%s：校验失败时不得调用转移用例", name)
		}
	}
}

// ── GET/POST .../tracking_records ───────────────────────────────────────

// TestAdminListServiceTrackingRecords 成功分页 + 附件形状。
func TestAdminListServiceTrackingRecords(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	at := nowTime()
	f.tracking.rows = []ServiceTrackingRow{{
		ID: 11, Content: "已联系客户", Author: "运维甲", CreatedAt: at,
		Attachments: []ServiceTrackingAttachment{{
			ID: "33", URL: "https://cdn.example.com/a.png", Filename: "a.png",
			SizeBytes: 1024, ContentType: "image/png",
		}},
	}}
	f.tracking.total = 1

	w := f.do(t, http.MethodGet,
		"/admin/identity/users/508/services/9001/tracking_records?page=1&page_size=10", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if f.tracking.gotUser != 508 || f.tracking.gotService != 9001 {
		t.Fatalf("会员/服务 ID 未透传：%d/%d", f.tracking.gotUser, f.tracking.gotService)
	}
	var page struct {
		List []serviceTrackingRecordDTO `json:"list"`
	}
	decodeData(t, w, &page)
	if len(page.List) != 1 {
		t.Fatalf("应有 1 行，得到 %d", len(page.List))
	}
	row := page.List[0]
	if row.ID != "11" || row.Content != "已联系客户" || row.Author != "运维甲" {
		t.Fatalf("跟踪行映射错误：%+v", row)
	}
	if len(row.Attachments) != 1 || row.Attachments[0].ID != "33" ||
		row.Attachments[0].SizeBytes != 1024 || row.Attachments[0].ContentType != "image/png" {
		t.Fatalf("附件映射错误：%+v", row.Attachments)
	}
}

// TestAdminListServiceTrackingRecords401 匿名 401。
func TestAdminListServiceTrackingRecords401(t *testing.T) {
	f := newServiceOpsFixture(t)
	w := f.do(t, http.MethodGet, "/admin/identity/users/508/services/9001/tracking_records", "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("期望 401，得到 %d", w.Code)
	}
}

// TestAdminListServiceTrackingRecords403 客户端令牌 403。
func TestAdminListServiceTrackingRecords403(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asClient("508")
	w := f.do(t, http.MethodGet, "/admin/identity/users/508/services/9001/tracking_records", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("期望 403，得到 %d", w.Code)
	}
}

// TestAdminListServiceTrackingRecords404 会员不存在 404 / 服务不属于该会员 404。
func TestAdminListServiceTrackingRecords404(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	w := f.do(t, http.MethodGet, "/admin/identity/users/9999/services/9001/tracking_records", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("会员不存在：期望 404，得到 %d", w.Code)
	}

	f2 := newServiceOpsFixture(t)
	f2.asAdmin()
	f2.tracking.listErr = ErrServiceNotFound
	w2 := f2.do(t, http.MethodGet, "/admin/identity/users/508/services/9001/tracking_records", "")
	if w2.Code != http.StatusNotFound {
		t.Fatalf("服务不属于该会员：期望 404，得到 %d（body=%s）", w2.Code, w2.Body.String())
	}
}

// TestAdminListServiceTrackingRecords500 仓储故障 500。
func TestAdminListServiceTrackingRecords500(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	f.tracking.listErr = errors.New("db down")
	w := f.do(t, http.MethodGet, "/admin/identity/users/508/services/9001/tracking_records", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，得到 %d", w.Code)
	}
}

// TestAdminCreateServiceTrackingRecord 成功 201 + Location + 入参透传。
func TestAdminCreateServiceTrackingRecord(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodPost,
		"/admin/identity/users/508/services/9001/tracking_records",
		`{"content":"已联系客户","attachment_ids":["33","34"]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("期望 201，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	in := f.tracking.gotInput
	if in.ServiceID != 9001 || in.UserID != 508 || in.Content != "已联系客户" {
		t.Fatalf("写入入参错误：%+v", in)
	}
	if len(in.AttachmentIDs) != 2 || in.AttachmentIDs[0] != 33 || in.AttachmentIDs[1] != 34 {
		t.Fatalf("附件 ID 未透传：%+v", in.AttachmentIDs)
	}
	if in.OperatorID != 1 || in.At.IsZero() {
		t.Fatalf("操作人或时间缺失：%+v", in)
	}
	loc := w.Header().Get("Location")
	wantLoc := "/api/v1/admin/identity/users/508/services/9001/tracking_records/77"
	if loc != wantLoc {
		t.Fatalf("Location = %q，期望 %q", loc, wantLoc)
	}
	var dto serviceTrackingRecordDTO
	decodeData(t, w, &dto)
	if dto.ID != "77" || dto.Content != "已联系客户" {
		t.Fatalf("响应体错误：%+v", dto)
	}
	// attachments 恒为数组（不是 null）。
	if dto.Attachments == nil {
		t.Fatal("attachments 必须是 []，不得为 null")
	}
}

// TestAdminCreateServiceTrackingRecord401 匿名 401。
func TestAdminCreateServiceTrackingRecord401(t *testing.T) {
	f := newServiceOpsFixture(t)
	w := f.do(t, http.MethodPost, "/admin/identity/users/508/services/9001/tracking_records",
		`{"content":"已联系客户"}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("期望 401，得到 %d", w.Code)
	}
}

// TestAdminCreateServiceTrackingRecord403 客户端令牌 403。
func TestAdminCreateServiceTrackingRecord403(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asClient("508")
	w := f.do(t, http.MethodPost, "/admin/identity/users/508/services/9001/tracking_records",
		`{"content":"已联系客户"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("期望 403，得到 %d", w.Code)
	}
}

// TestAdminCreateServiceTrackingRecord404 会员不存在 404 / 服务不属于该会员 404。
func TestAdminCreateServiceTrackingRecord404(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	w := f.do(t, http.MethodPost, "/admin/identity/users/9999/services/9001/tracking_records",
		`{"content":"已联系客户"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("会员不存在：期望 404，得到 %d", w.Code)
	}

	f2 := newServiceOpsFixture(t)
	f2.asAdmin()
	f2.tracking.createErr = ErrServiceNotFound
	w2 := f2.do(t, http.MethodPost, "/admin/identity/users/508/services/9001/tracking_records",
		`{"content":"已联系客户"}`)
	if w2.Code != http.StatusNotFound {
		t.Fatalf("服务不属于该会员：期望 404，得到 %d（body=%s）", w2.Code, w2.Body.String())
	}
}

// TestAdminCreateServiceTrackingRecord500 仓储故障 500。
func TestAdminCreateServiceTrackingRecord500(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	f.tracking.createErr = errors.New("db down")
	w := f.do(t, http.MethodPost, "/admin/identity/users/508/services/9001/tracking_records",
		`{"content":"已联系客户"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，得到 %d", w.Code)
	}
}

// TestAdminCreateServiceTrackingRecordValidation 参数校验（422）。
func TestAdminCreateServiceTrackingRecordValidation(t *testing.T) {
	cases := map[string]string{
		"内容为空":     `{"content":"   "}`,
		"内容超长":     `{"content":"` + strings.Repeat("字", 4001) + `"}`,
		"附件超过十个":   `{"content":"x","attachment_ids":["1","2","3","4","5","6","7","8","9","10","11"]}`,
		"附件 ID 非法": `{"content":"x","attachment_ids":["abc"]}`,
		"附件 ID 重复": `{"content":"x","attachment_ids":["3","3"]}`,
	}
	for name, body := range cases {
		f := newServiceOpsFixture(t)
		f.asAdmin()
		w := f.do(t, http.MethodPost, "/admin/identity/users/508/services/9001/tracking_records", body)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s：期望 422，得到 %d（body=%s）", name, w.Code, w.Body.String())
		}
		if f.tracking.gotInput.Content != "" {
			t.Fatalf("%s：校验失败时不得写库", name)
		}
	}
}

// TestAdminCreateServiceTrackingRecordAttachmentMissing 附件不存在 → 422（不得静默丢弃）。
func TestAdminCreateServiceTrackingRecordAttachmentMissing(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	f.tracking.createErr = ErrAttachmentNotFound

	w := f.do(t, http.MethodPost, "/admin/identity/users/508/services/9001/tracking_records",
		`{"content":"x","attachment_ids":["99"]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，得到 %d（body=%s）", w.Code, w.Body.String())
	}
}

// ── GET .../operation_logs ──────────────────────────────────────────────

// TestAdminListServiceOperationLogs 成功分页 + 状态枚举映射。
func TestAdminListServiceOperationLogs(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	at := nowTime()
	f.operations.rows = []ServiceOperationRow{{
		ID: 5, Action: "renew", Status: "succeeded", Actor: "client",
		StartedAt: &at, CreatedAt: at,
	}}
	f.operations.total = 1

	w := f.do(t, http.MethodGet,
		"/admin/identity/users/508/services/9001/operation_logs?page=1&page_size=10", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if f.operations.gotUser != 508 || f.operations.gotSvc != 9001 {
		t.Fatalf("会员/服务 ID 未透传：%d/%d", f.operations.gotUser, f.operations.gotSvc)
	}
	var page struct {
		List []serviceOperationDTO `json:"list"`
	}
	decodeData(t, w, &page)
	if len(page.List) != 1 {
		t.Fatalf("应有 1 行，得到 %d", len(page.List))
	}
	row := page.List[0]
	if row.ID != "5" || row.Action != "renew" || row.Status != "succeeded" || row.Actor != "client" {
		t.Fatalf("操作日志行映射错误：%+v", row)
	}
	if row.FinishedAt != nil {
		t.Fatalf("证据链没有结束时刻列，finished_at 必须是 null，得到 %v", *row.FinishedAt)
	}
}

// TestAdminListServiceOperationLogs401 匿名 401。
func TestAdminListServiceOperationLogs401(t *testing.T) {
	f := newServiceOpsFixture(t)
	w := f.do(t, http.MethodGet, "/admin/identity/users/508/services/9001/operation_logs", "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("期望 401，得到 %d", w.Code)
	}
}

// TestAdminListServiceOperationLogs403 客户端令牌 403。
func TestAdminListServiceOperationLogs403(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asClient("508")
	w := f.do(t, http.MethodGet, "/admin/identity/users/508/services/9001/operation_logs", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("期望 403，得到 %d", w.Code)
	}
}

// TestAdminListServiceOperationLogs404 会员不存在 404 / 服务不属于该会员 404。
func TestAdminListServiceOperationLogs404(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	w := f.do(t, http.MethodGet, "/admin/identity/users/9999/services/9001/operation_logs", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("会员不存在：期望 404，得到 %d", w.Code)
	}

	f2 := newServiceOpsFixture(t)
	f2.asAdmin()
	f2.operations.err = ErrServiceNotFound
	w2 := f2.do(t, http.MethodGet, "/admin/identity/users/508/services/9001/operation_logs", "")
	if w2.Code != http.StatusNotFound {
		t.Fatalf("服务不属于该会员：期望 404，得到 %d（body=%s）", w2.Code, w2.Body.String())
	}
}

// TestAdminListServiceOperationLogs500 仓储故障 500。
func TestAdminListServiceOperationLogs500(t *testing.T) {
	f := newServiceOpsFixture(t)
	f.asAdmin()
	f.operations.err = errors.New("db down")
	w := f.do(t, http.MethodGet, "/admin/identity/users/508/services/9001/operation_logs", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，得到 %d", w.Code)
	}
}

// ── 路径参数与纯函数 ────────────────────────────────────────────────────

// TestServicePathID 路径参数必须读 `service_id`（不是 `id`）。
func TestServicePathID(t *testing.T) {
	r := chi.NewRouter()
	var got uint64
	var gotErr error
	r.Get("/users/{id}/services/{service_id}", func(_ http.ResponseWriter, req *http.Request) {
		got, gotErr = servicePathID(req)
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/users/7/services/42", http.NoBody))
	if gotErr != nil || got != 42 {
		t.Fatalf("servicePathID = %d, %v；期望 42", got, gotErr)
	}

	r2 := chi.NewRouter()
	var err2 error
	r2.Get("/users/{id}/services", func(_ http.ResponseWriter, req *http.Request) {
		_, err2 = servicePathID(req)
	})
	r2.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/users/7/services", http.NoBody))
	if err2 == nil {
		t.Fatal("缺少 {service_id} 时必须报错（不得回退读 {id}）")
	}
}
