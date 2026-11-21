package sms

// 模板与消息 HTTP 层测试。
//
// 复用同包测试文件里已定义的 `fakeTemplateRepo` / `fakeMessageRepo`
// （它们的字段足以模拟本层需要的各种情形）。
//
// 重点：
//   - 时间参数非法必须 422，**不能回退成零值时间**（那会静默返回空结果）
//   - 聚合端点的 from/to 必填
//   - 不分页集合（平台模板、聚合）不套分页信封
//   - 越权与不存在同响应（404）；仓储故障是 500 不是 404
//   - 身份缺失 401、令牌端不符 403

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
)

// newReadRouter 构造一个只含模板/消息路由的 router，注入固定 client 身份。
func newReadRouter(t *testing.T, tr *fakeTemplateRepo, mr *fakeMessageRepo) chi.Router {
	t.Helper()
	h, err := NewReadHandler(ReadDeps{
		Templates:  mustTemplateService(t, tr),
		Messages:   mustMessageService(t, mr),
		ClaimsFrom: readClientClaims("508"),
	})
	if err != nil {
		t.Fatalf("构造 handler 失败: %v", err)
	}
	r := chi.NewRouter()
	h.MountClient(r)
	return r
}

// readClientClaims 返回一个固定 client 身份访问器（区别于 package_test.go 的同名辅助）。
func readClientClaims(subject string) func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: subject, Type: authz.TypClient}, true
	}
}

func doRead(r chi.Router, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// ── 时间参数 ──────────────────────────────────────────────────────

// TestListMessagesRejectsBadTime 非法时间必须 422，不能静默当零值。
//
// 零值时间会变成 0001 年，查询返回空结果，客户端会以为「这段时间没数据」
// 而不是「我参数写错了」——这是最难排查的一类线上问题。
func TestListMessagesRejectsBadTime(t *testing.T) {
	r := newReadRouter(t, &fakeTemplateRepo{}, &fakeMessageRepo{})
	for _, q := range []string{
		"?from=not-a-time",
		"?to=2026-13-45T00:00:00Z",
		"?from=1700000000", // Unix 秒不是 RFC3339
	} {
		rec := doRead(r, http.MethodGet, "/client/sms/messages"+q)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s 应 422，实际 %d：%s", q, rec.Code, rec.Body.String())
		}
	}
}

// TestAggregatesRequiresTimeRange 聚合端点 from/to 必填。
func TestAggregatesRequiresTimeRange(t *testing.T) {
	r := newReadRouter(t, &fakeTemplateRepo{}, &fakeMessageRepo{})
	for _, q := range []string{
		"",
		"?from=2026-11-01T00:00:00Z",
		"?to=2026-11-30T00:00:00Z",
	} {
		rec := doRead(r, http.MethodGet, "/client/sms/messages/aggregates"+q)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("缺 from/to 应 422（q=%q），实际 %d", q, rec.Code)
		}
	}
}

// TestAggregatesAcceptsValidRange 合法时间范围通过，且响应不含分页字段。
func TestAggregatesAcceptsValidRange(t *testing.T) {
	r := newReadRouter(t, &fakeTemplateRepo{}, &fakeMessageRepo{})
	rec := doRead(r, http.MethodGet,
		"/client/sms/messages/aggregates?from=2026-11-01T00:00:00Z&to=2026-11-30T00:00:00Z")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("data 不是对象：%s", rec.Body.String())
	}
	for _, forbidden := range []string{"total", "page", "page_size", "total_pages"} {
		if _, exists := data[forbidden]; exists {
			t.Errorf("不分页集合不应含 %q：%s", forbidden, rec.Body.String())
		}
	}
}

// ── 路径参数 ──────────────────────────────────────────────────────

// TestGetTemplateRejectsBadID 非法 id 返回 422。
//
// 会员端已认证，参数格式错误应当明确告知（与 open 端统一 404 的口径不同）。
func TestGetTemplateRejectsBadID(t *testing.T) {
	r := newReadRouter(t, &fakeTemplateRepo{}, &fakeMessageRepo{})
	for _, bad := range []string{"abc", "0", "-1"} {
		rec := doRead(r, http.MethodGet, "/client/sms/templates/"+bad)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("非法 id %q 应 422，实际 %d", bad, rec.Code)
		}
	}
}

// TestGetMessageNotFoundIs404 不存在返回 404。
func TestGetMessageNotFoundIs404(t *testing.T) {
	r := newReadRouter(t, &fakeTemplateRepo{}, &fakeMessageRepo{getErr: ErrMessageNotFound})
	rec := doRead(r, http.MethodGet, "/client/sms/messages/1")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("应 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestGetMessageRepoErrorIs500 仓储故障必须 500，不能被映射成 404。
//
// 把故障映射成「资源不存在」会让集成商以为数据丢了。
func TestGetMessageRepoErrorIs500(t *testing.T) {
	r := newReadRouter(t, &fakeTemplateRepo{}, &fakeMessageRepo{getErr: errors.New("db down")})
	rec := doRead(r, http.MethodGet, "/client/sms/messages/1")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// ── 身份 ──────────────────────────────────────────────────────────

// TestReadHandlerRequiresClientClaims 身份缺失 401、令牌端不符 403、sub 非法 403。
func TestReadHandlerRequiresClientClaims(t *testing.T) {
	tr, mr := &fakeTemplateRepo{}, &fakeMessageRepo{}
	cases := []struct {
		name   string
		claims *authz.Claims
		ok     bool
		want   int
	}{
		{"无 claims", nil, false, http.StatusUnauthorized},
		{"admin 令牌", &authz.Claims{Subject: "1", Type: authz.TypAdmin}, true, http.StatusForbidden},
		{"sub 为 0", &authz.Claims{Subject: "0", Type: authz.TypClient}, true, http.StatusForbidden},
		{"sub 非数字", &authz.Claims{Subject: "abc", Type: authz.TypClient}, true, http.StatusForbidden},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, err := NewReadHandler(ReadDeps{
				Templates: mustTemplateService(t, tr),
				Messages:  mustMessageService(t, mr),
				ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
					return c.claims, c.ok
				},
			})
			if err != nil {
				t.Fatalf("构造失败: %v", err)
			}
			r := chi.NewRouter()
			h.MountClient(r)
			rec := doRead(r, http.MethodGet, "/client/sms/templates")
			if rec.Code != c.want {
				t.Fatalf("应 %d，实际 %d：%s", c.want, rec.Code, rec.Body.String())
			}
		})
	}
}

// TestNewReadHandlerRejectsNil 缺依赖拒绝构造。
func TestNewReadHandlerRejectsNil(t *testing.T) {
	tsvc := mustTemplateService(t, &fakeTemplateRepo{})
	msvc := mustMessageService(t, &fakeMessageRepo{})
	claims := readClientClaims("1")

	cases := []struct {
		name string
		deps ReadDeps
	}{
		{"缺 Templates", ReadDeps{Messages: msvc, ClaimsFrom: claims}},
		{"缺 Messages", ReadDeps{Templates: tsvc, ClaimsFrom: claims}},
		{"缺 ClaimsFrom", ReadDeps{Templates: tsvc, Messages: msvc}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := NewReadHandler(c.deps); err == nil {
				t.Fatal("缺依赖必须构造失败")
			}
		})
	}
}

// TestPlatformTemplatesNotPaged 平台模板是不分页集合。
func TestPlatformTemplatesNotPaged(t *testing.T) {
	r := newReadRouter(t, &fakeTemplateRepo{}, &fakeMessageRepo{})
	rec := doRead(r, http.MethodGet, "/client/sms/templates/platform")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("data 不是对象：%s", rec.Body.String())
	}
	if _, exists := data["total"]; exists {
		t.Errorf("平台模板不应含 total：%s", rec.Body.String())
	}
}

// TestRoutesDoNotShadowStaticSegments 静态段路由不被 {id} 遮蔽。
//
// `/templates/platform` 与 `/messages/aggregates` 必须命中各自的 handler，
// 而不是被 `{id}` 捕获（那样会把 "platform" 当成模板 ID 去解析）。
func TestRoutesDoNotShadowStaticSegments(t *testing.T) {
	r := newReadRouter(t, &fakeTemplateRepo{getErr: ErrTemplateNotFound}, &fakeMessageRepo{})

	// 模板：`/templates/platform` 应返回 200，而不是「id 非法」的 422。
	rec := doRead(r, http.MethodGet, "/client/sms/templates/platform")
	if rec.Code == http.StatusUnprocessableEntity {
		t.Fatalf("`/templates/platform` 被 {id} 路由捕获了（返回 422）")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}

	// 消息：`/messages/aggregates` 缺 from/to 时返回「必填」422，
	// 而不是「id 非法」——两者都是 422，只能靠响应体区分。
	rec2 := doRead(r, http.MethodGet, "/client/sms/messages/aggregates")
	var problem struct {
		Detail string `json:"detail"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &problem)
	if problem.Detail == "路径参数 id 必须是正整数" {
		t.Fatal("`/messages/aggregates` 被 {id} 路由捕获了")
	}
}
