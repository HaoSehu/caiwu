package errs

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
)

// RequestIDHeader 是贯穿全链路的请求 ID 头。
const RequestIDHeader = "X-Request-Id"

// WriteProblem 把错误写为 RFC 9457 `application/problem+json`。
//
// 这是**唯一**的错误响应出口。业务代码禁止手写错误 JSON。
//
// 行为：
//   - 从错误链提取 *Error；非业务错误归一为 PLT_INTERNAL
//   - 内部原因（e.Cause()）只进日志，绝不进响应体
//   - request_id 从 context 或请求头取，缺失时留空（由中间件保证非空）
func WriteProblem(w http.ResponseWriter, r *http.Request, err error) {
	e := From(err)
	status := Status(e.Code)

	// 内部错误的 detail 不外泄（避免泄露实现细节）；业务错误的 detail 可对外。
	detail := e.Detail
	if e.Code == CodePLTInternal {
		detail = ""
	}

	p := Problem{
		Type:      problemType(e.Code),
		Title:     Title(e.Code),
		Status:    status,
		Detail:    detail,
		Instance:  r.URL.Path,
		Code:      e.Code,
		RequestID: requestID(r),
		Errors:    e.Fields,
	}

	// 日志：5xx 记 error，4xx 记 warn。内部原因只在这里出现。
	attrs := []any{
		slog.String("code", string(e.Code)),
		slog.Int("status", status),
		slog.String("path", r.URL.Path),
		slog.String("request_id", p.RequestID),
	}
	if e.cause != nil {
		attrs = append(attrs, slog.String("cause", e.cause.Error()))
	}
	if status >= http.StatusInternalServerError {
		slog.ErrorContext(r.Context(), "request failed", attrs...)
	} else {
		slog.WarnContext(r.Context(), "request rejected", attrs...)
	}

	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	// 写 body 失败无法再改状态码，只能记日志。
	if encErr := json.NewEncoder(w).Encode(p); encErr != nil {
		slog.ErrorContext(r.Context(), "write problem body failed",
			slog.String("error", encErr.Error()))
	}
}

// problemType 生成 RFC 9457 的 type URI。
// `FIN_INSUFFICIENT_BALANCE` → `https://api.caiwu.example/problems/fin-insufficient-balance`
func problemType(c Code) string {
	return ProblemTypeBase + "/" + strings.ToLower(strings.ReplaceAll(string(c), "_", "-"))
}

// requestID 从 context 或请求头取 request_id。
func requestID(r *http.Request) string {
	if v, ok := r.Context().Value(requestIDKey{}).(string); ok && v != "" {
		return v
	}
	return r.Header.Get(RequestIDHeader)
}

// requestIDKey 是 context key 的类型（避免与其他包冲突）。
type requestIDKey struct{}

// ContextWithRequestID 把 request_id 注入 context。
// 由 httpx.RequestID 中间件调用。
func ContextWithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestIDFromContext 从 context 取 request_id（缺失返回空串）。
func RequestIDFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(requestIDKey{}).(string); ok {
		return v
	}
	return ""
}

// AllCodes 返回全部已登记的错误码。
// 供测试断言「状态码表与错误码表一一对应」。
func AllCodes() []Code {
	out := make([]Code, 0, len(codeStatus))
	for c := range codeStatus {
		out = append(out, c)
	}
	return out
}
