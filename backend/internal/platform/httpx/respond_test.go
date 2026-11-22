package httpx_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// TestDecodeJSONPayloadTooLarge 请求体超过上限必须是 413，不是 422。
//
// 实现在 errs 文档里明确「超限必须 413」；用 422 会让客户端以为可以改字段，
// 而不是「减少体积」。
func TestDecodeJSONPayloadTooLarge(t *testing.T) {
	rec := httptest.NewRecorder()
	body := `{"x":"` + strings.Repeat("a", 100) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))

	var dst map[string]any
	// maxBytes 远小于 body → 触发 MaxBytesReader 超限。
	err := httpx.DecodeJSON(rec, req, &dst, 16)
	if err == nil {
		t.Fatal("超限请求体必须返回错误")
	}
	be := errs.As(err)
	if be == nil || be.Code != errs.CodePLTPayloadTooLarge {
		t.Fatalf("超限应映射为 %s，实际 %v", errs.CodePLTPayloadTooLarge, err)
	}
}

// TestDecodeJSONBadBody422 普通格式错误仍是 422（不被 413 逻辑误伤）。
func TestDecodeJSONBadBody422(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{bad`))
	var dst map[string]any
	err := httpx.DecodeJSON(rec, req, &dst, 1<<20)
	be := errs.As(err)
	if be == nil || be.Code != errs.CodePLTValidationFailed {
		t.Fatalf("格式错误应为 %s，实际 %v", errs.CodePLTValidationFailed, err)
	}
}
