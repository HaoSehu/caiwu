package archive

// restore_requests 端点的测试：401 / 403 / 404 / 422 / 501 / 500。
//
// # 这份测试要钉死的四件事
//
//  1. **合法请求 + 存在的批次 → 501**（不是 202、不是 200）：
//     伪造 `task_id` 等于向调用方承诺一件不会发生的事；
//  2. **批次不存在 → 404**（真实结论优先于「未接入」）：
//     否则调用方永远不知道是自己传错了批次号；
//  3. **参数错误 → 422**（含 DSN 痕迹的标签必须被拒）；
//  4. **仓储故障 → 500**（不是 404，也不是 501）：连接不上与不存在是
//     两件事，混成一件会让运维在数据库故障时以为是批次号写错。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
)

// restorePath 是端点路径（批次号占位）。
const restorePath = "/admin/log_archives/%s/restore_requests"

// doRestore 执行一次带 JSON body 的恢复请求。
func doRestore(r chi.Router, batch, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost,
		strings.Replace(restorePath, "%s", batch, 1), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// validRestoreBody 是各用例共享的合法请求体。
const validRestoreBody = `{"target_dsn_label":"drill-eu1","reason":"季度恢复演练，核对归档完整性"}`

// problemOf 解析 problem+json 并核对状态码。
func problemOf(t *testing.T, rec *httptest.ResponseRecorder, want int) map[string]any {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("状态码应为 %d，实际 %d（body=%s）", want, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Errorf("Content-Type 应为 problem+json，实际 %q", ct)
	}
	return decodeEnvelope(t, rec.Body.Bytes())
}

// TestRequestRestoreNotWiredIs501 存在的批次 + 合法请求 → 501。
func TestRequestRestoreNotWiredIs501(t *testing.T) {
	repo := &fakeRepo{batches: map[string]BatchRecord{
		"AB-20261121-0001": goodBatch("AB-20261121-0001"),
	}}
	r := newArchiveRouter(t, repo, &fakeReader{}, adminClaims())

	pr := problemOf(t, doRestore(r, "AB-20261121-0001", validRestoreBody), http.StatusNotImplemented)
	if pr["code"] != "PLT_NOT_IMPLEMENTED" {
		t.Fatalf("错误码应为 PLT_NOT_IMPLEMENTED，实际 %v", pr["code"])
	}
	detail, _ := pr["detail"].(string)
	if !strings.Contains(detail, "恢复请求尚未接入") {
		t.Errorf("detail 应说明恢复请求未接入，实际 %q", detail)
	}
	if !strings.Contains(detail, "platform_archive_restore_targets") {
		t.Errorf("detail 应指出缺目标库登记表，实际 %q", detail)
	}
	if !strings.Contains(detail, "AB-20261121-0001") {
		t.Errorf("detail 应带上批次号，实际 %q", detail)
	}
}

// TestRequestRestoreBatchNotFoundIs404 批次不存在 → 404（优先于 501）。
func TestRequestRestoreBatchNotFoundIs404(t *testing.T) {
	r := newArchiveRouter(t, &fakeRepo{}, &fakeReader{}, adminClaims())
	pr := problemOf(t, doRestore(r, "AB-missing", validRestoreBody), http.StatusNotFound)
	if pr["code"] != "PLT_NOT_FOUND" {
		t.Errorf("错误码应为 PLT_NOT_FOUND，实际 %v", pr["code"])
	}
}

// TestRequestRestoreRepoFailureIs500 仓储故障 → 500（不是 404/501）。
func TestRequestRestoreRepoFailureIs500(t *testing.T) {
	repo := &fakeRepo{getErr: errors.New("dial tcp: connection refused")}
	r := newArchiveRouter(t, repo, &fakeReader{}, adminClaims())
	problemOf(t, doRestore(r, "AB-1", validRestoreBody), http.StatusInternalServerError)
}

// TestRequestRestoreRequiresAdminClaims 缺 claims → 401；client 令牌 → 403。
func TestRequestRestoreRequiresAdminClaims(t *testing.T) {
	// 缺 claims
	svc := newTestService(t, &fakeRepo{}, &fakeReader{})
	h, err := NewHandler(Deps{Service: svc, ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
		return nil, false
	}})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountAdmin(r)
	problemOf(t, doRestore(r, "AB-1", validRestoreBody), http.StatusUnauthorized)

	// client 令牌
	clientClaims := func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "508", Type: authz.TypClient, ID: "jti-c"}, true
	}
	r2 := newArchiveRouter(t, &fakeRepo{}, &fakeReader{}, clientClaims)
	problemOf(t, doRestore(r2, "AB-1", validRestoreBody), http.StatusForbidden)
}

// TestRequestRestoreValidation 422 场景（参数错误优先于 404/501）。
func TestRequestRestoreValidation(t *testing.T) {
	cases := []struct {
		name  string
		batch string
		body  string
	}{
		{"空标签", "AB-1", `{"reason":"季度恢复演练的完整理由"}`},
		{"标签过长", "AB-1", `{"target_dsn_label":"` + strings.Repeat("x", 65) + `","reason":"季度恢复演练的完整理由"}`},
		{"标签含 DSN", "AB-1", `{"target_dsn_label":"mysql://u:p@h/db","reason":"季度恢复演练的完整理由"}`},
		{"标签含 at", "AB-1", `{"target_dsn_label":"u@h","reason":"季度恢复演练的完整理由"}`},
		{"理由过短", "AB-1", `{"target_dsn_label":"drill","reason":"太短"}`},
		{"理由过长", "AB-1", `{"target_dsn_label":"drill","reason":"` + strings.Repeat("演", 501) + `"}`},
		{"未知字段", "AB-1", `{"target_dsn_label":"drill","reason":"季度恢复演练的完整理由","dsn":"x"}`},
		{"非法 JSON", "AB-1", `{`},
		{"批次号过长", strings.Repeat("a", 41), validRestoreBody},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newArchiveRouter(t, &fakeRepo{}, &fakeReader{}, adminClaims())
			pr := problemOf(t, doRestore(r, tc.batch, tc.body), http.StatusUnprocessableEntity)
			if pr["code"] != "PLT_VALIDATION_FAILED" {
				t.Errorf("错误码应为 PLT_VALIDATION_FAILED，实际 %v", pr["code"])
			}
		})
	}
}

// TestRestoreRequestValidateReasonRunes 理由按字符计（中文 10 个字合法）。
func TestRestoreRequestValidateReasonRunes(t *testing.T) {
	in := RestoreRequest{Batch: "AB-1", TargetDSNLabel: "drill", Reason: "季度恢复演练核对归档"}
	if err := in.Validate(); err != nil {
		t.Fatalf("10 个中文字符的理由应合法，实际 %v", err)
	}
	in.Reason = "季度恢复演练核对"
	if err := in.Validate(); err == nil {
		t.Fatal("8 个字符的理由应被拒（minLength 10）")
	}
}

// TestRestoreRequestValidateTrimsWhitespace 首尾空白不计入长度。
func TestRestoreRequestValidateTrimsWhitespace(t *testing.T) {
	in := RestoreRequest{
		Batch: "  AB-1  ", TargetDSNLabel: "  drill  ", Reason: "   季度恢复演练核对归档   ",
	}
	if err := in.Validate(); err != nil {
		t.Fatalf("首尾空白应被裁剪后仍合法，实际 %v", err)
	}
}
