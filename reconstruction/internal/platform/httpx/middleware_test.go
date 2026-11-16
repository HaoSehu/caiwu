package httpx

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
)

func TestRequestIDGenerates(t *testing.T) {
	var got string
	h := RequestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = errs.RequestIDFromContext(r.Context())
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", http.NoBody))

	if got == "" {
		t.Error("context 中没有 request_id")
	}
	if len(got) != 32 {
		t.Errorf("request_id 长度 = %d, want 32", len(got))
	}
	if rec.Header().Get(errs.RequestIDHeader) != got {
		t.Error("响应头与 context 中的 request_id 不一致")
	}
}

func TestRequestIDPassthrough(t *testing.T) {
	const clientID = "client-req-0001"
	var got string
	h := RequestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = errs.RequestIDFromContext(r.Context())
	}))

	req := httptest.NewRequest(http.MethodGet, "/x", http.NoBody)
	req.Header.Set(errs.RequestIDHeader, clientID)
	h.ServeHTTP(httptest.NewRecorder(), req)

	if got != clientID {
		t.Errorf("应透传客户端的 request_id，got %q", got)
	}
}

// TestRequestIDRejectsInjection 验证恶意 request_id 被替换。
// 关键：换行会导致日志注入（伪造日志行）。
func TestRequestIDRejectsInjection(t *testing.T) {
	bad := []string{
		"short",                            // 太短
		"has space here",                   // 含空格
		"newline\ninjection",               // 换行
		"tab\there",                        // 制表符
		strings.Repeat("a", 129),           // 过长
		"unicode-中文",                       // 非 ASCII
	}
	for _, b := range bad {
		var got string
		h := RequestID(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			got = errs.RequestIDFromContext(r.Context())
		}))
		req := httptest.NewRequest(http.MethodGet, "/x", http.NoBody)
		req.Header.Set(errs.RequestIDHeader, b)
		h.ServeHTTP(httptest.NewRecorder(), req)

		if got == b {
			t.Errorf("恶意 request_id %q 未被拒绝", b)
		}
	}
}

// TestRecoverTurnsPanicIntoProblem 验证 panic 被转为 500 problem+json。
func TestRecoverTurnsPanicIntoProblem(t *testing.T) {
	h := Recover(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		panic("boom")
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", http.NoBody))

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q", ct)
	}

	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("body 非法 JSON: %v", err)
	}
	if p.Code != errs.CodePLTInternal {
		t.Errorf("code = %q", p.Code)
	}
	// panic 内容不得出现在响应体
	if strings.Contains(rec.Body.String(), "boom") {
		t.Error("panic 内容泄露到响应体")
	}
}

// TestRecoverReraisesAbortHandler 验证 http.ErrAbortHandler 不被吞掉。
func TestRecoverReraisesAbortHandler(t *testing.T) {
	h := Recover(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		panic(http.ErrAbortHandler)
	}))

	defer func() {
		if rec := recover(); !errors.Is(errFromAny(rec), http.ErrAbortHandler) {
			t.Errorf("应重新抛出 ErrAbortHandler，got %v", rec)
		}
	}()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", http.NoBody))
}

// TestRecoverPassesThroughNormal 验证正常请求不受影响。
func TestRecoverPassesThroughNormal(t *testing.T) {
	called := false
	h := Recover(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusCreated)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/x", http.NoBody))

	if !called || rec.Code != http.StatusCreated {
		t.Errorf("正常请求被干扰: called=%v status=%d", called, rec.Code)
	}
}

func TestDecodeJSONRejectsUnknownFields(t *testing.T) {
	type payload struct {
		Name string `json:"name"`
	}
	body := `{"name":"x","typo_field":1}`
	req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(body))
	rec := httptest.NewRecorder()

	var p payload
	err := DecodeJSON(rec, req, &p, 0)
	if err == nil {
		t.Error("未知字段应被拒绝")
	}
}

func TestDecodeJSONBodyTooLarge(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(strings.Repeat("a", 200)))
	rec := httptest.NewRecorder()
	var p map[string]any
	if err := DecodeJSON(rec, req, &p, 100); err == nil {
		t.Error("超限请求体应被拒绝")
	}
}

func TestWriteJSONEmptySlice(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteJSON(rec, http.StatusOK, map[string]any{"data": []string{}})
	if !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Errorf("空数组应序列化为 []: %s", rec.Body.String())
	}
}

func TestCreatedSetsLocation(t *testing.T) {
	rec := httptest.NewRecorder()
	Created(rec, "/api/v1/client/invoices/42", map[string]string{"id": "42"})
	if rec.Code != http.StatusCreated {
		t.Errorf("status = %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/client/invoices/42" {
		t.Errorf("Location = %q", loc)
	}
}
