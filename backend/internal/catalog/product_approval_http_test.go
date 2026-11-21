package catalog

// 商品发布审批端点的 HTTP 层单测（覆盖 product_approval_http.go）。
//
// 每个端点都覆盖五类用例，缺一不算完成：
//
//	成功 / 401（缺 claims）/ 403（client 令牌）/ 404（审批不存在）/ 500（仓储故障）
//
// 另有三条本端点特有的边界：
//
//  1. **路径 ID 非法 → 422**（不是 404）：`abc` 与 `0` 是参数错误，
//     报 404 会让运维以为「审批被删了」；
//  2. **reject 的意见不足 5 字符 → 422**（契约 minLength 5）：驳回不可逆，
//     必须留下可审计的原因；
//  3. **空 body → 422**：契约把 requestBody 声明为 required。
//
// # 为什么同时核对 ActorID
//
// 审批人从 claims 取、写进 `decided_by` 与发布事件账本。若 handler 把
// ActorID 漏传或传成 0，测试里的 404/409 用例仍会全绿，而线上审计会看到
// 一个「不存在的管理员批准了发布」——因此成功路径必须断言仓储收到的
// ActorID 等于 claims.sub。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 夹具 ──

// memProductApprovalWriter 是 ProductApprovalWriter 的内存替身。
type memProductApprovalWriter struct {
	// err 非 nil 时所有调用都返回它（覆盖 404/409/500 三类）。
	err error
	// result 是成功时返回的审批行；nil 时返回一个默认行。
	result *ProductApproval

	calls     int
	lastInput ApprovalDecideInput
	lastKind  ApprovalDecision
}

func (m *memProductApprovalWriter) Decide(
	_ context.Context, decision ApprovalDecision, in ApprovalDecideInput,
) (*ProductApproval, error) {
	m.calls++
	m.lastKind = decision
	m.lastInput = in
	if m.err != nil {
		return nil, m.err
	}
	if m.result != nil {
		return m.result, nil
	}
	return &ProductApproval{
		ID:          in.ApprovalID,
		SubjectType: "product_release",
		SubjectID:   17,
		Action:      "publish",
		RiskLevel:   "medium",
		Status:      string(decision),
		Reason:      in.Comment,
	}, nil
}

// approvalFetch 组装一个只挂 MountAdminProductApprovals 的 router。
type approvalFetch struct {
	router *chi.Mux
}

// newApprovalFetch 构造测试 router。
//
// claims 为 nil 表示「无认证信息」；传 claims 时模拟已通过中间件注入。
func newApprovalFetch(t *testing.T, claims *authz.Claims, repo *memProductApprovalWriter) (*approvalFetch, *memProductApprovalWriter) {
	t.Helper()
	if repo == nil {
		repo = &memProductApprovalWriter{}
	}
	svc, err := NewProductApprovalService(repo)
	if err != nil {
		t.Fatalf("NewProductApprovalService: %v", err)
	}
	h, err := NewProductApprovalHandler(ProductApprovalDeps{
		Approvals: svc,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if claims == nil {
				return nil, false
			}
			return claims, true
		},
	})
	if err != nil {
		t.Fatalf("NewProductApprovalHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountAdminProductApprovals(r)
	return &approvalFetch{router: r}, repo
}

// do 发起一次请求。
func (f *approvalFetch) do(method, target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec
}

// approvalEndpoints 是两条端点及其合法请求体。
//
// 集中定义：鉴权、路径 ID、仓储故障三组用例都要逐条跑，
// 散在三处会让「新增一条端点忘了测 401」变成常态。
func approvalEndpoints() []struct{ path, body string } {
	return []struct{ path, body string }{
		{"/admin/product_approvals/17/approve", `{"comment":"内容核对无误，可以发布"}`},
		{"/admin/product_approvals/17/reject", `{"comment":"价格与合同不符，请修正"}`},
	}
}

// ── 鉴权 ──

// TestProductApprovalRequiresAdmin 两条端点逐一验证 401 / 403。
func TestProductApprovalRequiresAdmin(t *testing.T) {
	for _, ep := range approvalEndpoints() {
		t.Run(http.MethodPost+" "+ep.path, func(t *testing.T) {
			// 无 claims → 401
			f, probe := newApprovalFetch(t, nil, &memProductApprovalWriter{})
			rec := f.do(http.MethodPost, ep.path, ep.body)
			requireProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated, "缺 claims")
			if probe.calls != 0 {
				t.Errorf("未认证请求不得触达仓储，实际调用 %d 次", probe.calls)
			}

			// client 令牌 → 403
			f, probe = newApprovalFetch(t, clientClaims("42"), &memProductApprovalWriter{})
			rec = f.do(http.MethodPost, ep.path, ep.body)
			requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "client 令牌")
			if probe.calls != 0 {
				t.Errorf("越权请求不得触达仓储，实际调用 %d 次", probe.calls)
			}
		})
	}
}

// TestProductApprovalRejectsNonNumericSubject 令牌主体不是正整数 → 403。
//
// 不回退到 0：`decided_by = 0` 在审计里会被读成一个不存在的管理员。
func TestProductApprovalRejectsNonNumericSubject(t *testing.T) {
	for _, sub := range []string{"", "abc", "0", "  "} {
		f, probe := newApprovalFetch(t, &authz.Claims{Subject: sub, Type: authz.TypAdmin}, &memProductApprovalWriter{})
		rec := f.do(http.MethodPost, "/admin/product_approvals/17/approve", `{"comment":"ok"}`)
		requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "主体 "+sub)
		if probe.calls != 0 {
			t.Errorf("主体 %q 不得触达仓储", sub)
		}
	}
}

// ── 成功路径 ──

// TestProductApprovalApproveSuccess204 审批通过：204 + 空 body + 正确 ActorID。
func TestProductApprovalApproveSuccess204(t *testing.T) {
	f, probe := newApprovalFetch(t, adminClaims(), &memProductApprovalWriter{})
	rec := f.do(http.MethodPost, "/admin/product_approvals/17/approve", `{"comment":"核对无误"}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("期望 204，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if body := strings.TrimSpace(rec.Body.String()); body != "" {
		t.Errorf("204 不应有 body，实际 %q", body)
	}
	if probe.calls != 1 {
		t.Errorf("应调用一次仓储，实际 %d", probe.calls)
	}
	if probe.lastKind != DecisionApprove {
		t.Errorf("决策应为 approved，实际 %q", probe.lastKind)
	}
	if probe.lastInput.ActorID != 1 {
		t.Errorf("操作人应为 claims.sub(=1)，实际 %d", probe.lastInput.ActorID)
	}
	if probe.lastInput.ApprovalID != 17 {
		t.Errorf("审批 ID 应为 17，实际 %d", probe.lastInput.ApprovalID)
	}
	if probe.lastInput.Comment != "核对无误" {
		t.Errorf("意见未透传，实际 %q", probe.lastInput.Comment)
	}
}

// TestProductApprovalRejectSuccess204 审批驳回：204 + 正确决策枚举。
func TestProductApprovalRejectSuccess204(t *testing.T) {
	f, probe := newApprovalFetch(t, adminClaims(), &memProductApprovalWriter{})
	rec := f.do(http.MethodPost, "/admin/product_approvals/17/reject", `{"comment":"价格与合同不符"}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("期望 204，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if probe.lastKind != DecisionReject {
		t.Errorf("决策应为 rejected，实际 %q", probe.lastKind)
	}
	if probe.lastInput.Comment != "价格与合同不符" {
		t.Errorf("意见未透传，实际 %q", probe.lastInput.Comment)
	}
}

// TestProductApprovalApproveAllowsEmptyComment approve 的 comment 无 minLength。
//
// 契约对 approve 只声明 maxLength，空串是合法值。把它判成 422 会让
// 「点一下通过」这个最常见的操作无法完成。
func TestProductApprovalApproveAllowsEmptyComment(t *testing.T) {
	f, probe := newApprovalFetch(t, adminClaims(), &memProductApprovalWriter{})
	rec := f.do(http.MethodPost, "/admin/product_approvals/17/approve", `{"comment":""}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("期望 204（approve 允许空意见），实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if probe.lastInput.Comment != "" {
		t.Errorf("空意见不应被改写，实际 %q", probe.lastInput.Comment)
	}
}

// ── 404 ──

// TestProductApprovalNotFound 审批不存在 → 404。
func TestProductApprovalNotFound(t *testing.T) {
	for _, ep := range approvalEndpoints() {
		t.Run(ep.path, func(t *testing.T) {
			f, _ := newApprovalFetch(t, adminClaims(), &memProductApprovalWriter{err: ErrApprovalNotFound})
			rec := f.do(http.MethodPost, ep.path, ep.body)
			requireProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound, "审批不存在")
		})
	}
}

// ── 409 ──

// TestProductApprovalConflicts 六种冲突逐一映射到 409。
//
// 全部是「参数没问题，但对象现在这个状态做不了」：退回 422 会让客户端
// 以为是参数错而无脑重试；退回 500 会让监控淹没在「有人重复点了审批」里。
func TestProductApprovalConflicts(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"已决策", ErrApprovalAlreadyDecided},
		{"对象非发布包", ErrApprovalSubjectNotRelease},
		{"内容已变", ErrApprovalPayloadChanged},
		{"自审", ErrApprovalSelfDecision},
		{"发布包不存在", ErrApprovalReleaseMissing},
		{"发布包不在待审", ErrApprovalReleaseNotReviewing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newApprovalFetch(t, adminClaims(), &memProductApprovalWriter{err: tc.err})
			rec := f.do(http.MethodPost, "/admin/product_approvals/17/approve", `{"comment":"ok"}`)
			requireProblem(t, rec, http.StatusConflict, errs.CodeIDNConflict, tc.name)
		})
	}
}

// ── 500 ──

// TestProductApprovalInternalError 未识别的仓储故障 → 500。
func TestProductApprovalInternalError(t *testing.T) {
	f, _ := newApprovalFetch(t, adminClaims(), &memProductApprovalWriter{err: errApprovalBoom})
	rec := f.do(http.MethodPost, "/admin/product_approvals/17/approve", `{"comment":"ok"}`)
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "仓储故障")
}

// errApprovalBoom 是一个未识别的仓储故障（模拟连接断开）。
var errApprovalBoom = &approvalBoomError{}

type approvalBoomError struct{}

func (*approvalBoomError) Error() string { return "boom: connection reset" }

// ── 路径 ID ──

// TestProductApprovalInvalidPathID 路径 ID 非法 → 422，且不触达仓储。
func TestProductApprovalInvalidPathID(t *testing.T) {
	for _, id := range []string{"abc", "0", "-1", "1.5"} {
		f, probe := newApprovalFetch(t, adminClaims(), &memProductApprovalWriter{})
		rec := f.do(http.MethodPost, "/admin/product_approvals/"+id+"/approve", `{"comment":"ok"}`)
		requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "路径 ID "+id)
		if probe.calls != 0 {
			t.Errorf("路径 ID %q 不得触达仓储", id)
		}
	}
}

// ── 请求体 ──

// TestProductApprovalRejectShortComment reject 意见不足 5 字符 → 422。
func TestProductApprovalRejectShortComment(t *testing.T) {
	for _, comment := range []string{"", "   ", "不行"} {
		f, probe := newApprovalFetch(t, adminClaims(), &memProductApprovalWriter{})
		rec := f.do(http.MethodPost, "/admin/product_approvals/17/reject",
			`{"comment":`+jsonString(comment)+`}`)
		requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "意见 "+comment)
		if probe.calls != 0 {
			t.Errorf("意见 %q 不得触达仓储", comment)
		}
	}
}

// TestProductApprovalCommentTooLong 意见超过列宽 → 422（不是 500）。
func TestProductApprovalCommentTooLong(t *testing.T) {
	long := strings.Repeat("长", ApprovalCommentMaxRunes+1)
	f, probe := newApprovalFetch(t, adminClaims(), &memProductApprovalWriter{})
	rec := f.do(http.MethodPost, "/admin/product_approvals/17/approve",
		`{"comment":`+jsonString(long)+`}`)
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "超长意见")
	if probe.calls != 0 {
		t.Errorf("超长意见不得触达仓储")
	}
}

// TestProductApprovalEmptyBody 空 body → 422（契约 requestBody required）。
func TestProductApprovalEmptyBody(t *testing.T) {
	f, probe := newApprovalFetch(t, adminClaims(), &memProductApprovalWriter{})
	rec := f.do(http.MethodPost, "/admin/product_approvals/17/approve", "")
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "空 body")
	if probe.calls != 0 {
		t.Errorf("空 body 不得触达仓储")
	}
}

// TestProductApprovalUnknownField 未知字段 → 422（DisallowUnknownFields）。
func TestProductApprovalUnknownField(t *testing.T) {
	f, probe := newApprovalFetch(t, adminClaims(), &memProductApprovalWriter{})
	rec := f.do(http.MethodPost, "/admin/product_approvals/17/approve", `{"reason":"ok"}`)
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "未知字段")
	if probe.calls != 0 {
		t.Errorf("未知字段不得触达仓储")
	}
}

// ── 构造函数 fail-closed ──

// TestNewProductApprovalHandlerFailClosed 依赖缺失时拒绝构造。
func TestNewProductApprovalHandlerFailClosed(t *testing.T) {
	if _, err := NewProductApprovalHandler(ProductApprovalDeps{}); err == nil {
		t.Error("Approvals 与 ClaimsFrom 都为 nil 时应拒绝构造")
	}
	svc, err := NewProductApprovalService(&memProductApprovalWriter{})
	if err != nil {
		t.Fatalf("NewProductApprovalService: %v", err)
	}
	if _, err := NewProductApprovalHandler(ProductApprovalDeps{Approvals: svc}); err == nil {
		t.Error("ClaimsFrom 为 nil 时应拒绝构造")
	}
	if _, err := NewProductApprovalHandler(ProductApprovalDeps{
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) { return nil, false },
	}); err == nil {
		t.Error("Approvals 为 nil 时应拒绝构造")
	}
}

// TestNewProductApprovalServiceFailClosed nil 仓储时拒绝构造。
func TestNewProductApprovalServiceFailClosed(t *testing.T) {
	if _, err := NewProductApprovalService(nil); err == nil {
		t.Error("nil 仓储时应拒绝构造")
	}
}

// jsonString 把字符串编码成 JSON 字面量（测试拼 body 用）。
func jsonString(s string) string {
	raw, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(raw)
}
