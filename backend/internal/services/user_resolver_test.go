// user_resolver_test.go —— 身份来源隔离：开放端不得影响会员端。
package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"caiwu/reconstruction/internal/platform/apauth"
)

// TestResolverFromContextOnlyAffectsThatRequest：context 注入的解析器
// 只作用于本次请求，不会污染同一 handler 实例的其它请求。
func TestResolverFromContextOnlyAffectsThatRequest(t *testing.T) {
	plain := httptest.NewRequest(http.MethodGet, "/", nil)
	if r := resolverFrom(plain.Context()); r != nil {
		t.Fatal("未注入时不该有解析器（应回落 handler 自带的 claims 口径）")
	}

	injected := withUserResolver(OpenUserResolver())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res := resolverFrom(r.Context())
		if res == nil {
			t.Error("注入后应能取到解析器")
			return
		}
		// 用注入的解析器取身份：有 HMAC 身份时应拿到 userID。
		w2 := httptest.NewRecorder()
		r2 := r.WithContext(apauth.WithOpenIdentity(r.Context(),
			apauth.OpenIdentity{APIKeyID: 1, UserID: 508}))
		uid, ok := res(w2, r2)
		if !ok || uid != 508 {
			t.Errorf("应解析出 userID=508，实际 %d ok=%v", uid, ok)
		}
	}))
	injected.ServeHTTP(httptest.NewRecorder(), plain)

	// 原请求的 context 不受影响。
	if r := resolverFrom(plain.Context()); r != nil {
		t.Fatal("注入是请求级的，不应回写原 context")
	}
}

// TestOpenUserResolverRejectsMissingIdentity：缺 HMAC 身份是装配错误（500）。
func TestOpenUserResolverRejectsMissingIdentity(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/open/services/1/power_actions", nil)
	if _, ok := OpenUserResolver()(rec, req); ok {
		t.Fatal("缺身份必须拒绝")
	}
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("缺身份应 500（装配错误），实际 %d", rec.Code)
	}
}

var _ = context.Background
