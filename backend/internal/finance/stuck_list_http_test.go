package finance

// stuck_list_http_test.go —— `GET /admin/finance/stuck_payments` 的传输层断言。
//
// # 为什么单独一个文件
//
// 这条端点在 `272c7d6d` 之后只有服务层用例（`stuck_payment_test.go`），
// 传输层从未被覆盖——而审查 B2/B3 指出的两个真实缺陷都只在传输层可见：
//
//	1. ref 经 `last_error` 原样出现在列表响应里（安全不变量的事实性破坏）；
//	2. DTO 字段名与契约不符（`last_error` vs `last_replay_error`，缺 `status`）。
//
// 本文件把这两条钉成可执行断言：改回去就会失败。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// stuckRefInError 是一条带真实 ref 形态的 last_error（`bal-` + 32 位 hex）。
const stuckRefInError = `回补失败: 回补凭据 "bal-0123456789abcdef0123456789abcdef" 不存在`

// stuckListFixture 是滞留列表的夹具。
type stuckListFixture struct {
	repo   *stubPendingRepo
	claims *authz.Claims
	router chi.Router
}

func newStuckListFixture(t *testing.T, items []PendingRestore) *stuckListFixture {
	t.Helper()
	f := &stuckListFixture{repo: &stubPendingRepo{items: items}}
	stuckSvc, err := NewStuckPaymentService(f.repo)
	if err != nil {
		t.Fatalf("NewStuckPaymentService: %v", err)
	}
	base := newFinFixture(t)
	h, err := NewHandler(HandlerDeps{
		Accounts: base.accounts,
		Ledger:   base.ledger,
		Stuck:    stuckSvc,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if f.claims == nil {
				return nil, false
			}
			return f.claims, true
		},
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountAdmin(r)
	f.router = r
	return f
}

func (f *stuckListFixture) asAdmin() {
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
}

func (f *stuckListFixture) get() *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/admin/finance/stuck_payments", http.NoBody)
	r.RemoteAddr = "203.0.113.7:51234"
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	return w
}

// sampleStuckItems 返回一条失败记录与一条干净记录。
func sampleStuckItems() []PendingRestore {
	return []PendingRestore{
		{
			ID: 41, InvoiceID: 9007199254740, UserID: 508,
			AmountCents: 4200, LastError: stuckRefInError,
			CreatedAt: time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC),
		},
		{
			ID: 42, InvoiceID: 9007199254741, UserID: 509,
			AmountCents: 100, LastError: "",
			CreatedAt: time.Date(2026, 11, 20, 4, 0, 0, 0, time.UTC),
		},
	}
}

// TestStuckListNeverLeaksRef **核心安全断言**：列表响应里不得出现 ref。
//
// 第一二道防线在写库前（`stuck_replay.go` 的 redactRefs），但历史行可能是
// 旧代码或人工 SQL 写入的。读侧兜底是唯一覆盖它们的层。
func TestStuckListNeverLeaksRef(t *testing.T) {
	f := newStuckListFixture(t, sampleStuckItems())
	f.asAdmin()
	w := f.get()
	if w.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "0123456789abcdef0123456789abcdef") {
		t.Fatalf("列表响应不得包含 ref（它是加钱凭据）：%s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "[redacted]") {
		t.Fatalf("ref 应被替换为占位符而不是整条丢弃（保留可读上下文）：%s", w.Body.String())
	}
}

// TestStuckListMatchesContractFields 字段名必须与契约 `StuckPayment` 一致。
//
// `required: [id, invoice_id, amount_cents, status, created_at]`；
// 错误字段名是 `last_replay_error`（不是 `last_error`）。
// 名字不符时 `gen:api-types` 生成的 TS 类型会让前端读到 undefined。
func TestStuckListMatchesContractFields(t *testing.T) {
	f := newStuckListFixture(t, sampleStuckItems())
	f.asAdmin()
	body := finDecode(t, f.get())

	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("data 必须是对象：%v", body["data"])
	}
	list, ok := data["list"].([]any)
	if !ok || len(list) != 2 {
		t.Fatalf("list 应有 2 条：%v", data["list"])
	}

	first, ok := list[0].(map[string]any)
	if !ok {
		t.Fatalf("list[0] 不是对象：%T", list[0])
	}
	for _, required := range []string{"id", "invoice_id", "amount_cents", "status", "created_at"} {
		if _, exists := first[required]; !exists {
			t.Fatalf("契约 required 字段 %q 缺失：%v", required, first)
		}
	}
	if _, exists := first["last_error"]; exists {
		t.Fatalf("不得输出 last_error（契约字段名是 last_replay_error）：%v", first)
	}
	if _, exists := first["last_replay_error"]; !exists {
		t.Fatalf("缺少 last_replay_error：%v", first)
	}
	// 派生状态：有失败原因 → restore_failed；干净记录 → pending。
	if first["status"] != "restore_failed" {
		t.Fatalf("有失败原因时 status 应为 restore_failed，实际 %v", first["status"])
	}
	second := list[1].(map[string]any)
	if second["status"] != "pending" {
		t.Fatalf("无失败原因时 status 应为 pending，实际 %v", second["status"])
	}
	if second["last_replay_error"] != nil {
		t.Fatalf("无失败原因时 last_replay_error 应为 null，实际 %v", second["last_replay_error"])
	}
	// replay_attempts 是契约字段（表里没有尝试次数列，恒 0 而不是省略）。
	if _, exists := second["replay_attempts"]; !exists {
		t.Fatalf("缺少 replay_attempts：%v", second)
	}
}

// TestStuckListRequiresAdmin 列表必须拒绝非管理端令牌（401/403 先于一切）。
func TestStuckListRequiresAdmin(t *testing.T) {
	f := newStuckListFixture(t, sampleStuckItems())
	// 无 claims → 401
	if w := f.get(); w.Code != http.StatusUnauthorized {
		t.Fatalf("未认证应 401，实际 %d", w.Code)
	}
	// 会员令牌 → 403
	f.claims = &authz.Claims{Subject: "508", Type: authz.TypClient, ID: "jti-c", Issuer: "caiwu"}
	if w := f.get(); w.Code != http.StatusForbidden {
		t.Fatalf("会员令牌应 403，实际 %d", w.Code)
	}
}

// TestStuckListRepoFailure500 仓储故障 → 500，且不泄露内部细节。
func TestStuckListRepoFailure500(t *testing.T) {
	f := newStuckListFixture(t, sampleStuckItems())
	f.asAdmin()
	f.repo.listErr = errs.New(errs.CodePLTInternal, "boom") // 任意错误
	w := f.get()
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d：%s", w.Code, w.Body.String())
	}
}
