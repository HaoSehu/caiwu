package httpx

import (
	"crypto/rand"
	"errors"
	"encoding/hex"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// RequestID 中间件：为每个请求注入/透传 request_id。
//
// 来源优先级：客户端 `X-Request-Id` → 新生成。
// 校验客户端传入值：只接受可打印 ASCII 且长度 8..128，防止日志注入。
//
// request_id 会：
//   1. 写入 context（供 errs.WriteProblem 与业务日志读取）
//   2. 回写到响应头（便于用户报障时提供）
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.Header.Get(errs.RequestIDHeader))
		if !validRequestID(id) {
			id = newRequestID()
		}

		w.Header().Set(errs.RequestIDHeader, id)
		ctx := errs.ContextWithRequestID(r.Context(), id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// validRequestID 校验客户端传入的 request_id。
func validRequestID(s string) bool {
	if len(s) < 8 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		// 只允许字母数字与 -_：拒绝换行/控制字符，防日志注入
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

// newRequestID 生成 32 位十六进制随机串（128 bit）。
func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// rand 失败极罕见；退化为时间戳，保证不 panic
		return time.Now().Format("20060102150405.000000000")
	}
	return hex.EncodeToString(b[:])
}

// Recover 中间件：捕获 panic，转为 500 problem+json。
//
// 不把堆栈返回给客户端（泄露实现细节），但完整写入日志。
func Recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				// http.ErrAbortHandler 是标准库约定的静默中止信号，不应记 error
				if errors.Is(errFromAny(rec), http.ErrAbortHandler) {
					panic(rec)
				}
				slog.ErrorContext(r.Context(), "panic recovered",
					slog.Any("panic", rec),
					slog.String("stack", string(debug.Stack())),
					slog.String("path", r.URL.Path),
					slog.String("method", r.Method),
				)
				errs.WriteProblem(w, r,
					errs.New(errs.CodePLTInternal, "").WithCause(panicked{value: rec}))
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// panicked 把 panic 值包装成 error（供 errs 记录 cause）。
type panicked struct {
	value any
}

func (p panicked) Error() string {
	if e, ok := p.value.(error); ok {
		return e.Error()
	}
	if s, ok := p.value.(string); ok {
		return s
	}
	return "panic"
}

// statusRecorder 包装 ResponseWriter 以记录状态码与字节数。
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
	wrote  bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.wrote {
		return
	}
	r.status = code
	r.wrote = true
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wrote {
		r.status = http.StatusOK
		r.wrote = true
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

// AccessLog 中间件：结构化访问日志。
//
// 记录：method / path / status / duration_ms / bytes / request_id。
// **不记录**请求体、响应体、查询参数中的敏感值（PII 红线）。
func AccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(rec, r)

		level := slog.LevelInfo
		if rec.status >= 500 {
			level = slog.LevelError
		} else if rec.status >= 400 {
			level = slog.LevelWarn
		}

		slog.Log(r.Context(), level, "http request",
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", rec.status),
			slog.Int64("duration_ms", time.Since(start).Milliseconds()),
			slog.Int("bytes", rec.bytes),
			slog.String("request_id", errs.RequestIDFromContext(r.Context())),
		)
	})
}

// Chain 按顺序组合中间件（最外层在前）。
func Chain(h http.Handler, mws ...func(http.Handler) http.Handler) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

// errFromAny 把 panic 值转成 error（供 errors.Is 比较）。
func errFromAny(v any) error {
	if e, ok := v.(error); ok {
		return e
	}
	return panicked{value: v}
}
