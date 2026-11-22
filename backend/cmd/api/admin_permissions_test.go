package main

// 管理端路由级权限中间件的测试。
//
// 与 TestAPIRoutesAuthAndNotWired 互补：后者在无 DB 的装配下走 503 分支，
// 碰不到权限中间件；本文件直接构造「claims 注入 → requireAdminPermission」
// 的链条，覆盖各种判定（无码 403 / 有码放行 / 通配放行 / 自助放行 / 漏登记 500），
// 并校验映射表的完整性。
//
// 判定数据源是**令牌 scopes**（authz.RequireScope → Claims.HasPermission）。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/permissions"
)

// permTestRouter 构造「已注入 claims + 权限中间件」的最小路由。
//
// 注册完整路径（含 apiPrefix），与生产装配一致——中间件用 RoutePattern
// 收到的就是完整模式，`TrimPrefix(mountPrefix)` 后与映射表键对齐。
func permTestRouter(t *testing.T, claims *authz.Claims) http.Handler {
	t.Helper()
	r := chi.NewRouter()
	r.Group(func(gr chi.Router) {
		gr.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), claimsCtxKey{}, claims)))
			})
		})
		gr.Use(requireAdminPermission(apiPrefix))
		gr.Post(apiPrefix+"/admin/billing/invoices/{id}/refund", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		gr.Get(apiPrefix+"/admin/tickets", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		gr.Post(apiPrefix+"/admin/auth/mfa/setup", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
	})
	return r
}

func adminClaims(scopes ...string) *authz.Claims {
	return &authz.Claims{Subject: "42", Type: authz.TypAdmin, Scopes: scopes}
}

func doReq(h http.Handler, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, apiPrefix+path, http.NoBody)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestAdminPermissionDeniesWithoutCode：无对应权限码 → 403；有码放行。
func TestAdminPermissionDeniesWithoutCode(t *testing.T) {
	h := permTestRouter(t, adminClaims("ticket.list"))
	// 退款需要 finance.refund，令牌只有 ticket.list → 403
	if rec := doReq(h, http.MethodPost, "/admin/billing/invoices/1/refund"); rec.Code != http.StatusForbidden {
		t.Fatalf("无权限码的退款请求 status=%d，期望 403", rec.Code)
	}
	// 自己持有的权限码放行
	if rec := doReq(h, http.MethodGet, "/admin/tickets"); rec.Code != http.StatusNoContent {
		t.Fatalf("有权限码的请求 status=%d，期望 204", rec.Code)
	}
}

// TestAdminPermissionWildcard：超管 `*` 放行任意受保护路由。
func TestAdminPermissionWildcard(t *testing.T) {
	h := permTestRouter(t, adminClaims("*"))
	if rec := doReq(h, http.MethodPost, "/admin/billing/invoices/1/refund"); rec.Code != http.StatusNoContent {
		t.Fatalf("超管 `*` 访问退款 status=%d，期望 204", rec.Code)
	}
}

// TestAdminPermissionSelfServiceAlwaysPasses：自助路由（MFA）不论权限码都放行。
func TestAdminPermissionSelfServiceAlwaysPasses(t *testing.T) {
	h := permTestRouter(t, adminClaims())
	if rec := doReq(h, http.MethodPost, "/admin/auth/mfa/setup"); rec.Code != http.StatusNoContent {
		t.Fatalf("自助 MFA 路由无权限码 status=%d，期望放行 204", rec.Code)
	}
}

// TestAdminPermissionUnmappedFailsClosed：映射表漏登记 → 500（绝不放行）。
func TestAdminPermissionUnmappedFailsClosed(t *testing.T) {
	r := chi.NewRouter()
	r.Group(func(gr chi.Router) {
		gr.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), claimsCtxKey{}, adminClaims("*"))))
			})
		})
		gr.Use(requireAdminPermission(apiPrefix))
		// 故意注册一条不在映射表里的 admin 路由。
		gr.Get(apiPrefix+"/admin/__unmapped__", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
	})
	if rec := doReq(r, http.MethodGet, "/admin/__unmapped__"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("漏登记路由 status=%d，期望 500（fail-closed）", rec.Code)
	}
}

// TestAdminPermissionMapComplete 校验映射表完整性：
//   - 每条 authAdmin 路由要么有权限码、要么登记为自助路由；
//   - 每个权限码都在 platform/permissions 目录内；
//   - 映射表 / 自助表的键都必须是真实存在的 admin 路由（防拼写漂移）。
func TestAdminPermissionMapComplete(t *testing.T) {
	for _, rt := range apiRoutes {
		if rt.auth != authAdmin {
			continue
		}
		key := rt.method + " " + rt.path
		code, mapped := adminRoutePermissions[key]
		selfService := adminSelfServiceRoutes[key]
		if !mapped && !selfService {
			t.Errorf("admin 路由 %q 既无权限码也未登记为自助路由", key)
			continue
		}
		if mapped && !permissions.IsKnown(code) {
			t.Errorf("admin 路由 %q 的权限码 %q 不在权限目录内", key, code)
		}
	}
	adminKeys := make(map[string]bool)
	for _, rt := range apiRoutes {
		if rt.auth == authAdmin {
			adminKeys[rt.method+" "+rt.path] = true
		}
	}
	for key := range adminRoutePermissions {
		if !adminKeys[key] {
			t.Errorf("映射表含不存在的 admin 路由键 %q", key)
		}
	}
	for key := range adminSelfServiceRoutes {
		if !adminKeys[key] {
			t.Errorf("自助路由表含不存在的 admin 路由键 %q", key)
		}
	}
}
