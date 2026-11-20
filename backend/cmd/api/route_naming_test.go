package main

import (
	"net/http"
	"strings"
	"testing"
)

// TestRoutePathsUseNoHyphens 钉住「固定路径段不带连字符」。
//
// 路径参数段（{id} 等）是动态值，不参与固定段改名。
func TestRoutePathsUseNoHyphens(t *testing.T) {
	for i := range apiRoutes {
		rt := &apiRoutes[i]
		for _, seg := range strings.Split(strings.Trim(rt.path, "/"), "/") {
			if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
				continue // 动态段，改名会破坏调用方与 chi 的绑定
			}
			if strings.Contains(seg, "-") {
				t.Errorf("%s %s: 路径段 %q 含连字符", rt.method, rt.path, seg)
			}
		}
	}
}

func TestRenamedPathsHaveNoAliases(t *testing.T) {
	h, _ := apiTestRouter(t)
	for _, tc := range []struct{ method, path string }{
		{"GET", "/site/product_groups"}, {"GET", "/site/article_categories"},
		{"GET", "/admin/billing/invoices/requiring_refund"}, {"POST", "/admin/billing/invoices/1/refund_claim"},
		{"GET", "/client/notifications/notice_reads"}, {"GET", "/admin/serviceconsole/menu_profiles"},
		{"PUT", "/admin/serviceconsole/menu_profiles/personal"},
	} {
		path := "/api/v1" + tc.path
		// 连字符变体必须**不被当作已实现的路由**。
		//
		// 允许 404（没有路由）或 401（被更宽的路由如 `{id}` 捕获后先撞鉴权）：
		// 后者不是「别名生效」，而是路径参数化路由的正常行为——`{id}` 本就
		// 匹配任意字符串，再由 handler 校验是否为合法 ID。真正要防的是
		// 「旧下划线路径被当成新路径的别名而正常工作」，那会返回 2xx。
		if rec := doAPI(h, tc.method, strings.ReplaceAll(path, "_", "-"), ""); rec.Code < 400 {
			t.Errorf("retired alias of %s %s returned %d（别名不应生效）", tc.method, path, rec.Code)
		}
		if rec := doAPI(h, tc.method, path, ""); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusServiceUnavailable {
			t.Errorf("new %s %s returned %d", tc.method, path, rec.Code)
		}
	}
}
