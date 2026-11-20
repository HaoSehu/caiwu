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
		if rec := doAPI(h, tc.method, strings.ReplaceAll(path, "_", "-"), ""); rec.Code != http.StatusNotFound {
			t.Errorf("retired alias of %s %s returned %d", tc.method, path, rec.Code)
		}
		if rec := doAPI(h, tc.method, path, ""); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusServiceUnavailable {
			t.Errorf("new %s %s returned %d", tc.method, path, rec.Code)
		}
	}
}
