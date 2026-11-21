package logquery

// HTTP 层测试：路由、身份、参数校验、501 口径。
//
// # 这份测试要钉死的五件事
//
//  1. **未接入必须是 501，绝不能是 200 + 空列表**：伪造「最近没有日志」
//     是本批最明确禁止的行为；
//  2. **参数错误优先于 501**：拼错 channel / level / 时间格式必须是 422，
//     否则客户端会去找运维而不是改参数；
//  3. 缺 claims → 401；client 令牌 → 403（纵深防御，装配层也拦）；
//  4. 摘要的 from/to 是 `YYYY-MM-DD`，列表的是 RFC3339——两者不共用解析器；
//  5. 构造器 fail-closed（ClaimsFrom 为 nil 拒绝构造）。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
)

// adminClaims 返回固定管理端身份访问器（主体恒为 "1"）。
func adminClaims() func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a"}, true
	}
}

// clientClaims 返回会员端身份访问器（用于 403 用例）。
func clientClaims() func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "508", Type: authz.TypClient, ID: "jti-c"}, true
	}
}

// newRouter 构造只含本域路由的 router。
func newRouter(t *testing.T, claims func(context.Context) (*authz.Claims, bool)) chi.Router {
	t.Helper()
	h, err := NewHandler(Deps{ClaimsFrom: claims})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return h.Routes()
}

// do 执行一次请求。
func do(r chi.Router, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, http.NoBody)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// problemOf 解析 problem+json 并核对状态码。
func problemOf(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) map[string]any {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("状态码应为 %d，实际 %d（body=%s）", wantStatus, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Errorf("Content-Type 应为 problem+json，实际 %q", ct)
	}
	var p map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("响应不是合法 JSON: %v\n%s", err, rec.Body.String())
	}
	return p
}

// listPaths / summaryPaths 是本域的两条路径。
const (
	listPath    = "/admin/logs/"
	summaryPath = "/admin/log_summaries/"
)

// ── 构造器 ────────────────────────────────────────────────────────

// TestNewHandlerFailClosed 缺 ClaimsFrom 必须在构造期失败。
func TestNewHandlerFailClosed(t *testing.T) {
	if _, err := NewHandler(Deps{}); err == nil {
		t.Fatal("ClaimsFrom 为 nil 必须报错")
	}
	if _, err := NewHandler(Deps{ClaimsFrom: adminClaims()}); err != nil {
		t.Fatalf("完整依赖应构造成功，实际 %v", err)
	}
}

// ── 身份 ──────────────────────────────────────────────────────────

// TestRequiresAdminClaims 缺 claims → 401；client 令牌 → 403。
func TestRequiresAdminClaims(t *testing.T) {
	noClaims := func(context.Context) (*authz.Claims, bool) { return nil, false }

	for _, p := range []string{listPath + "activity", summaryPath + "activity"} {
		t.Run("缺 claims 401 "+p, func(t *testing.T) {
			r := newRouter(t, noClaims)
			pr := problemOf(t, do(r, http.MethodGet, p), http.StatusUnauthorized)
			if pr["code"] != "IDN_UNAUTHENTICATED" {
				t.Errorf("错误码应为 IDN_UNAUTHENTICATED，实际 %v", pr["code"])
			}
		})
		t.Run("client 令牌 403 "+p, func(t *testing.T) {
			r := newRouter(t, clientClaims())
			pr := problemOf(t, do(r, http.MethodGet, p), http.StatusForbidden)
			if pr["code"] != "IDN_FORBIDDEN" {
				t.Errorf("错误码应为 IDN_FORBIDDEN，实际 %v", pr["code"])
			}
		})
	}
}

// ── 501（未接入）──────────────────────────────────────────────────

// TestListNotImplementedIs501 合法参数 → 501，且 detail 说明缺什么。
//
// **这是本域最重要的一条**：200 + 空列表会让运维以为「最近没有日志」。
func TestListNotImplementedIs501(t *testing.T) {
	r := newRouter(t, adminClaims())
	rec := do(r, http.MethodGet, listPath+"runtime")
	pr := problemOf(t, rec, http.StatusNotImplemented)
	if pr["code"] != "PLT_NOT_IMPLEMENTED" {
		t.Fatalf("错误码应为 PLT_NOT_IMPLEMENTED，实际 %v", pr["code"])
	}
	detail, _ := pr["detail"].(string)
	if !strings.Contains(detail, "尚未接入") {
		t.Errorf("detail 必须写明未接入，实际 %q", detail)
	}
	if !strings.Contains(detail, "没有存储该类日志的表") {
		t.Errorf("runtime 通道应指出「没有表」，实际 %q", detail)
	}
}

// TestSummaryNotImplementedIs501 摘要同样 501，且文案与列表不同。
func TestSummaryNotImplementedIs501(t *testing.T) {
	r := newRouter(t, adminClaims())
	pr := problemOf(t, do(r, http.MethodGet, summaryPath+"activity"), http.StatusNotImplemented)
	if pr["code"] != "PLT_NOT_IMPLEMENTED" {
		t.Fatalf("错误码应为 PLT_NOT_IMPLEMENTED，实际 %v", pr["code"])
	}
	detail, _ := pr["detail"].(string)
	if !strings.Contains(detail, "按级别统计") {
		t.Errorf("摘要的 detail 应说明缺 level 维度，实际 %q", detail)
	}
}

// TestNotImplementedDistinguishesChannels runtime/gateway 与其它通道的文案不同。
func TestNotImplementedDistinguishesChannels(t *testing.T) {
	r := newRouter(t, adminClaims())

	// runtime / gateway：库里完全没有表
	for _, ch := range []string{"runtime", "gateway"} {
		pr := problemOf(t, do(r, http.MethodGet, listPath+ch), http.StatusNotImplemented)
		detail, _ := pr["detail"].(string)
		if !strings.Contains(detail, "没有存储该类日志的表") {
			t.Errorf("%s 的 detail 应说明没有表，实际 %q", ch, detail)
		}
	}
	// 其它通道：有审计表但缺 level/message/context
	for _, ch := range []string{"activity", "admin-logins", "api", "sms", "email", "tasks", "schedules"} {
		pr := problemOf(t, do(r, http.MethodGet, listPath+ch), http.StatusNotImplemented)
		detail, _ := pr["detail"].(string)
		if !strings.Contains(detail, "缺少 LogEntry 要求的 level") {
			t.Errorf("%s 的 detail 应说明缺 level/message/context，实际 %q", ch, detail)
		}
	}
}

// ── 参数校验（优先于 501）────────────────────────────────────────

// TestUnknownChannelIs422 未知通道 422 而不是 501。
func TestUnknownChannelIs422(t *testing.T) {
	r := newRouter(t, adminClaims())
	for _, p := range []string{listPath + "bogus", summaryPath + "bogus"} {
		pr := problemOf(t, do(r, http.MethodGet, p), http.StatusUnprocessableEntity)
		if pr["code"] != "PLT_VALIDATION_FAILED" {
			t.Errorf("%s 应为 PLT_VALIDATION_FAILED，实际 %v", p, pr["code"])
		}
	}
}

// TestChannelIsCaseSensitive 契约枚举区分大小写（Activity 不是 activity）。
func TestChannelIsCaseSensitive(t *testing.T) {
	r := newRouter(t, adminClaims())
	problemOf(t, do(r, http.MethodGet, listPath+"Activity"), http.StatusUnprocessableEntity)
	problemOf(t, do(r, http.MethodGet, listPath+"admin_logins"), http.StatusUnprocessableEntity)
}

// TestUnknownLevelIs422 未知 level 422 而不是被忽略。
func TestUnknownLevelIs422(t *testing.T) {
	r := newRouter(t, adminClaims())
	pr := problemOf(t, do(r, http.MethodGet, listPath+"activity?level=fatal"),
		http.StatusUnprocessableEntity)
	if pr["code"] != "PLT_VALIDATION_FAILED" {
		t.Errorf("应为 PLT_VALIDATION_FAILED，实际 %v", pr["code"])
	}
}

// TestKnownLevelStillProceedsTo501 合法 level 通过校验后仍是 501。
func TestKnownLevelStillProceedsTo501(t *testing.T) {
	r := newRouter(t, adminClaims())
	for _, lv := range []string{"debug", "info", "warning", "error"} {
		problemOf(t, do(r, http.MethodGet, listPath+"activity?level="+lv),
			http.StatusNotImplemented)
	}
}

// TestBadFromToIs422 列表端点的时间必须是 RFC3339。
func TestBadFromToIs422(t *testing.T) {
	r := newRouter(t, adminClaims())
	for _, q := range []string{"?from=yesterday", "?to=2026-13-01", "?from=2026-11-01"} {
		problemOf(t, do(r, http.MethodGet, listPath+"activity"+q),
			http.StatusUnprocessableEntity)
	}
}

// TestFromAfterToIs422 起始晚于结束 422。
func TestFromAfterToIs422(t *testing.T) {
	r := newRouter(t, adminClaims())
	problemOf(t, do(r, http.MethodGet,
		listPath+"activity?from=2026-11-20T00:00:00Z&to=2026-11-19T00:00:00Z"),
		http.StatusUnprocessableEntity)
}

// TestFromEqualsToIsAllowed 相等允许（查一个瞬时时刻），随后 501。
func TestFromEqualsToIsAllowed(t *testing.T) {
	r := newRouter(t, adminClaims())
	problemOf(t, do(r, http.MethodGet,
		listPath+"activity?from=2026-11-20T00:00:00Z&to=2026-11-20T00:00:00Z"),
		http.StatusNotImplemented)
}

// TestSummaryUsesDateLayout 摘要只接受 YYYY-MM-DD。
func TestSummaryUsesDateLayout(t *testing.T) {
	r := newRouter(t, adminClaims())
	// date-time 给摘要端点 → 422（不能静默截断）
	problemOf(t, do(r, http.MethodGet,
		summaryPath+"activity?from=2026-11-20T00:00:00Z"), http.StatusUnprocessableEntity)
	// 合法日期 → 501
	problemOf(t, do(r, http.MethodGet, summaryPath+"activity?from=2026-11-01&to=2026-11-20"),
		http.StatusNotImplemented)
}

// TestBadPagingIs422 分页越界 422（与全仓 ParsePage 口径一致）。
func TestBadPagingIs422(t *testing.T) {
	r := newRouter(t, adminClaims())
	for _, q := range []string{"?page=0", "?page_size=101", "?page_size=abc", "?sort=id"} {
		problemOf(t, do(r, http.MethodGet, listPath+"activity"+q),
			http.StatusUnprocessableEntity)
	}
}

// ── 通道闭集 ──────────────────────────────────────────────────────

// TestChannelClosedSet 9 个契约枚举全部合法，且列表顺序稳定。
func TestChannelClosedSet(t *testing.T) {
	want := []Channel{
		ChannelActivity, ChannelRuntime, ChannelAdminLogins, ChannelAPI,
		ChannelSMS, ChannelEmail, ChannelTasks, ChannelGateway, ChannelSchedules,
	}
	got := Channels()
	if len(got) != len(want) {
		t.Fatalf("通道数应为 %d，实际 %d", len(want), len(got))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("第 %d 个通道应为 %q，实际 %q", i, want[i], got[i])
		}
	}
	for _, c := range want {
		if !c.Valid() {
			t.Errorf("%q 应合法", c)
		}
	}
	if Channel("").Valid() || Channel("Activity").Valid() ||
		Channel("admin_login").Valid() {
		t.Error("空值 / 大小写不符 / 下划线写法不得被判为合法")
	}
}

// TestChannelsReturnsCopy 调用方修改返回值不得污染内部闭集。
func TestChannelsReturnsCopy(t *testing.T) {
	got := Channels()
	got[0] = "corrupted"
	if Channels()[0] != ChannelActivity {
		t.Error("Channels 必须返回副本")
	}
}

// ── 方法 ──────────────────────────────────────────────────────────

// TestMethodNotAllowed 只注册 GET（PUT 由 chi 回 405）。
func TestMethodNotAllowed(t *testing.T) {
	r := newRouter(t, adminClaims())
	rec := do(r, http.MethodPut, listPath+"activity")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT 应 405，实际 %d", rec.Code)
	}
}
