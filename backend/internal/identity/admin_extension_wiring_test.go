package identity

// admin_extension_wiring_test.go —— 装配入口的自检。
//
// 这里**不**重复各组 handler 的行为测试（它们各有自己的文件）；
// 只验证一件它们都覆盖不到的事：`AdminExtensionPaths()` 返回的清单
// 与 `MountAdmin` 实际注册的路由**逐条一致**。
//
// 为什么需要这一条：协调者接线时要拿这份清单去改 `apiRoutes` 与
// openapi 的 `x-implemented`。清单若与真实挂载不符，接线后会以
// 「spectest 说路由不在 spec 中」的形式失败——而那条信息不会指出
// 「是清单本身错了」。本用例让错误在 identity 域内就被抓住。

import (
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

// TestAdminExtensionPathsMatchMount 清单与真实注册必须一致。
func TestAdminExtensionPathsMatchMount(t *testing.T) {
	f := newRefreshFixture(t, withProber())
	f.asAdmin()
	f.build(t)

	levelsSvc, err := NewMemberLevelAdminService(newMemMemberLevelAdmin())
	if err != nil {
		t.Fatalf("NewMemberLevelAdminService: %v", err)
	}
	levels, err := NewMemberLevelAdminHandler(MemberLevelAdminHandlerDeps{
		Service:    levelsSvc,
		ClaimsFrom: f.base.claimsFrom,
	})
	if err != nil {
		t.Fatalf("NewMemberLevelAdminHandler: %v", err)
	}

	verifUsers := newMemUsers(testUser(508, "u", "h", UserActive))
	verifSvc, err := NewVerificationAdminService(
		verifUsers, newMemVerificationSessions(), &memVerificationUnbind{users: verifUsers})
	if err != nil {
		t.Fatalf("NewVerificationAdminService: %v", err)
	}
	verification, err := NewVerificationAdminHandler(VerificationAdminHandlerDeps{
		Service:    verifSvc,
		Directory:  f.httpFx.verifDir,
		Auditor:    &stubAuditor{},
		ClaimsFrom: f.base.claimsFrom,
	})
	if err != nil {
		t.Fatalf("NewVerificationAdminHandler: %v", err)
	}

	h := &AdminExtensionHandler{
		levels: levels, verification: verification, refresh: f.handler,
	}

	// 用 chi.Walk 收集真实注册的「方法 + 路径」。
	r := chi.NewRouter()
	h.MountAdmin(r)
	registered := make([]string, 0, 8)
	if walkErr := chi.Walk(r, func(method, route string, _ http.Handler,
		_ ...func(http.Handler) http.Handler) error {
		registered = append(registered, method+" "+route)
		return nil
	}); walkErr != nil {
		t.Fatalf("chi.Walk: %v", walkErr)
	}

	declared := AdminExtensionPaths()
	sort.Strings(registered)
	sort.Strings(declared)
	if strings.Join(registered, "\n") != strings.Join(declared, "\n") {
		t.Errorf("清单与真实挂载不一致\n挂载:\n%s\n清单:\n%s",
			strings.Join(registered, "\n"), strings.Join(declared, "\n"))
	}
}

// TestAdminExtensionHandlerFailClosed 必填依赖缺失即拒绝构造。
func TestAdminExtensionHandlerFailClosed(t *testing.T) {
	if _, err := NewAdminExtensionHandler(AdminExtensionDeps{}); err == nil {
		t.Error("全空依赖应拒绝构造")
	}
	// 只有 Base：会员等级仓储为 nil 时也必须拒绝。
	base := &Handler{}
	if _, err := NewAdminExtensionHandler(AdminExtensionDeps{Base: base}); err == nil {
		t.Error("缺 MemberLevels 应拒绝构造")
	}
}

// TestAdminExtensionMountNilSafe 零值扩展挂载是 no-op（不 panic）。
func TestAdminExtensionMountNilSafe(t *testing.T) {
	var h *AdminExtensionHandler
	r := chi.NewRouter()
	h.MountAdmin(r) // 不应 panic
}

// TestAdminExtensionProberNilStillMounts prober 为 nil 时刷新端点仍挂载（回 503）。
//
// 这条钉住一条**有意**的设计：能力未接线时端点不消失，而是明确报
// 「服务暂不可用」。端点消失会让运营以为「没有这个功能」，
// 而它其实只是还没接上游。
func TestAdminExtensionProberNilStillMounts(t *testing.T) {
	f := newRefreshFixture(t, withoutProber())
	f.asAdmin()
	f.build(t)

	levelsSvc, _ := NewMemberLevelAdminService(newMemMemberLevelAdmin())
	levels, _ := NewMemberLevelAdminHandler(MemberLevelAdminHandlerDeps{
		Service:    levelsSvc,
		ClaimsFrom: f.base.claimsFrom,
	})
	verifUsers := newMemUsers(testUser(508, "u", "h", UserActive))
	verifSvc, _ := NewVerificationAdminService(
		verifUsers, newMemVerificationSessions(), &memVerificationUnbind{users: verifUsers})
	verification, _ := NewVerificationAdminHandler(VerificationAdminHandlerDeps{
		Service:    verifSvc,
		Directory:  f.httpFx.verifDir,
		Auditor:    &stubAuditor{},
		ClaimsFrom: f.base.claimsFrom,
	})
	h := &AdminExtensionHandler{levels: levels, verification: verification, refresh: f.handler}

	r := chi.NewRouter()
	h.MountAdmin(r)
	req := httptest.NewRequest(http.MethodPost,
		"/admin/identity/users/508/services/refresh_statuses",
		strings.NewReader(`{"service_ids":["11"]}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("prober 为 nil 时应回 503（而非 404），实际 %d", w.Code)
	}
}
