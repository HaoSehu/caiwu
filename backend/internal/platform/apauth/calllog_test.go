// calllog_test.go —— 调用记录中间件的单测。
//
// 重点覆盖的是**不变量**而不是实现细节：审计是旁路，绝不能改变业务结果。
package apauth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// memCallLog 收集写入的记录。
type memCallLog struct {
	entries []CallLogEntry
	err     error
	calls   int
}

func (m *memCallLog) WriteCallLog(_ context.Context, e CallLogEntry) error {
	m.calls++
	if m.err != nil {
		return m.err
	}
	m.entries = append(m.entries, e)
	return nil
}

func newTestCallLog(t *testing.T, w *memCallLog) *CallLogMiddleware {
	t.Helper()
	mw, err := NewCallLogMiddleware(CallLogDeps{
		Writer:   w,
		ClientIP: func(*http.Request) string { return "203.0.113.9" },
		Now:      func() time.Time { return time.Unix(1700000000, 0) },
	})
	if err != nil {
		t.Fatalf("NewCallLogMiddleware: %v", err)
	}
	return mw
}

// withIdentity 让请求带上验签后注入的身份。
func withIdentity(r *http.Request) *http.Request {
	ctx := WithOpenIdentity(r.Context(), OpenIdentity{APIKeyID: 42, UserID: 7})
	return r.WithContext(ctx)
}

// TestCallLogRecordsSuccessEnvelope：成功请求记录 200 与信封 code=0。
func TestCallLogRecordsSuccessEnvelope(t *testing.T) {
	w := &memCallLog{}
	mw := newTestCallLog(t, w)

	h := mw.Wrap(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(http.StatusOK)
		_, _ = rw.Write([]byte(`{"code":0,"message":"ok","data":{"id":"1"}}`))
	}))
	req := withIdentity(httptest.NewRequest(http.MethodGet, "/api/v1/open/services?token=secret", nil))
	req.RemoteAddr = "203.0.113.9:5555"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if len(w.entries) != 1 {
		t.Fatalf("应写 1 条，实际 %d", len(w.entries))
	}
	e := w.entries[0]
	if e.APIKeyID != 42 || e.UserID != 7 {
		t.Fatalf("归属错误：%+v", e)
	}
	if e.Status != http.StatusOK || e.BusinessCode != 0 {
		t.Fatalf("状态/业务码错误：%+v", e)
	}
	if e.Path != "/api/v1/open/services" {
		t.Fatalf("path 必须不含 query，实际 %q", e.Path)
	}
	if strings.Contains(e.Path, "secret") {
		t.Fatal("query 泄漏进了 path")
	}
	if e.IPAddress != "203.0.113.9" {
		t.Fatalf("IP 错误：%q", e.IPAddress)
	}
	// 响应体必须原样透传。
	if rec.Body.String() != `{"code":0,"message":"ok","data":{"id":"1"}}` {
		t.Fatalf("响应体被改动：%q", rec.Body.String())
	}
}

// TestCallLogWriterFailureNeverBreaksResponse：写审计失败不得影响业务结果。
//
// 这是本中间件最重要的不变量：审计是旁路，DB 抖动不该让成功的下单变 500。
func TestCallLogWriterFailureNeverBreaksResponse(t *testing.T) {
	w := &memCallLog{err: errors.New("db down")}
	mw := newTestCallLog(t, w)

	h := mw.Wrap(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusCreated)
		_, _ = rw.Write([]byte(`{"code":0,"message":"ok","data":{}}`))
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, withIdentity(httptest.NewRequest(http.MethodPost, "/api/v1/open/services", nil)))

	if w.calls != 1 {
		t.Fatalf("应尝试写一次，实际 %d", w.calls)
	}
	if rec.Code != http.StatusCreated {
		t.Fatalf("业务状态码被审计失败改写：%d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"code":0`) {
		t.Fatalf("响应体被改写：%q", rec.Body.String())
	}
}

// TestCallLogMissingIdentityDoesNotRecordButPassesThrough：装配顺序错误时不记录，
// 但不阻断请求（阻断会把装配 bug 变成线上 500）。
func TestCallLogMissingIdentityDoesNotRecordButPassesThrough(t *testing.T) {
	w := &memCallLog{}
	mw := newTestCallLog(t, w)

	h := mw.Wrap(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/open/services", nil))

	if len(w.entries) != 0 || w.calls != 0 {
		t.Fatalf("无身份时不得写记录，实际 %d", w.calls)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("无身份也必须放行，实际 %d", rec.Code)
	}
}

// TestCallLogProblemResponseUsesUnknownBusinessCode：problem+json 没有信封 code，
// 必须记 -1 而不是 0（否则「解析不出」会被误读成「成功」）。
func TestCallLogProblemResponseUsesUnknownBusinessCode(t *testing.T) {
	w := &memCallLog{}
	mw := newTestCallLog(t, w)

	h := mw.Wrap(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "application/problem+json")
		rw.WriteHeader(http.StatusForbidden)
		_, _ = rw.Write([]byte(`{"type":"about:blank","title":"forbidden"}`))
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, withIdentity(httptest.NewRequest(http.MethodGet, "/api/v1/open/invoices", nil)))

	e := w.entries[0]
	if e.Status != http.StatusForbidden {
		t.Fatalf("状态码错误：%d", e.Status)
	}
	if e.BusinessCode != businessCodeUnknown {
		t.Fatalf("无信封时必须记 %d，实际 %d", businessCodeUnknown, e.BusinessCode)
	}
}

// TestCallLogTruncatesPath：超长 path 截到列宽，且不切碎多字节字符。
func TestCallLogTruncatesPath(t *testing.T) {
	w := &memCallLog{}
	mw := newTestCallLog(t, w)

	h := mw.Wrap(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusOK)
	}))
	// 60 个汉字 = 180 字节 > 120。
	long := "/api/v1/open/" + strings.Repeat("测", 60)
	h.ServeHTTP(httptest.NewRecorder(),
		withIdentity(httptest.NewRequest(http.MethodGet, long, nil)))

	e := w.entries[0]
	if len(e.Path) > maxPathLen {
		t.Fatalf("path 超列宽：%d 字节", len(e.Path))
	}
	if !utf8.ValidString(e.Path) {
		t.Fatalf("截断产生了非法 UTF-8：%q", e.Path)
	}
}

// TestCallLogRecordsRequestID：request_id 来自上下文（errs.RequestIDFromContext）。
func TestCallLogRecordsRequestID(t *testing.T) {
	w := &memCallLog{}
	mw := newTestCallLog(t, w)

	h := mw.Wrap(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusOK)
	}))
	req := withIdentity(httptest.NewRequest(http.MethodGet, "/api/v1/open/orders", nil))
	req = req.WithContext(errs.ContextWithRequestID(req.Context(), "req-abc"))
	h.ServeHTTP(httptest.NewRecorder(), req)

	if w.entries[0].RequestID != "req-abc" {
		t.Fatalf("request_id 未记录：%+v", w.entries[0])
	}
}

// TestNewCallLogMiddlewareRejectsNilDeps：缺依赖必须报错，不能静默降级。
func TestNewCallLogMiddlewareRejectsNilDeps(t *testing.T) {
	if _, err := NewCallLogMiddleware(CallLogDeps{}); err == nil {
		t.Fatal("Writer 为 nil 必须报错")
	}
	if _, err := NewCallLogMiddleware(CallLogDeps{Writer: &memCallLog{}}); err == nil {
		t.Fatal("ClientIP 为 nil 必须报错")
	}
}
