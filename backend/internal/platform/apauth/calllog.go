// calllog.go —— 开放 API 调用记录的写入中间件。
//
// # 为什么需要它
//
// `identity_api_call_logs` 表（000037）、读取查询与两个列表端点
// （`GET /client/api_keys/{id}/call_logs`、`GET /open/call_logs`）都已就位，
// 但**没有任何写入方**——两个端点因此恒为空列表，看起来像「没有调用」
// 而不是「功能缺失」。本中间件补上这一环。
//
// # 在链路中的位置
//
// 必须挂在**验签之后**（拿不到 OpenIdentity 就没有归属用户），且在业务
// handler 之外包住整个处理过程，才能同时记录状态码与耗时：
//
//	验签 → 限流 → scope → 调用记录 → 业务 handler
//
// **验签失败不记录**：那些请求没有可信身份，`api_key_id` 无从填写；
// 它们的失败已由鉴权中间件写进结构化日志（`reason=signature_mismatch` 等），
// 不重复落库，也避免让未认证流量写满审计表。
//
// # 五条硬约束（逐条对应既有设计注释）
//
//  1. **异常全部吞掉**：审计是旁路。写失败只记 WARN，绝不让已经成功的
//     业务请求变成 500，也绝不改动响应体。
//  2. **不记 body / query**：开放 API 的请求体可能含实例密码；表的列清单里
//     本来就没有这两列（000037 注释），这里也不去读它们。
//  3. **path 截到 120**（列宽），且**不含 query string**——query 里可能
//     有一次性参数，且让同一端点的记录可被任意撑爆。
//  4. **business_code 取响应体信封的 code**（0 = 成功）；响应体不是
//     可解析的信封（如流式 / 空体 / problem+json）时填 `businessCodeUnknown`，
//     与「成功」区分开。
//  5. **request_id 优先取信封外的上下文**（`errs.RequestIDFrom`，由
//     `httpx.RequestID` 注入），而不是重新读请求头——重新读会绕过
//     「客户端值必须过校验才采信」的那道闸。
package apauth

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// CallLogWriter 是调用记录的写入契约。
//
// 只收已结构化的元信息（不含 body / query），实现方直接落表即可。
// **可为 nil**：nil 时中间件不挂载（见 NewCallLogMiddleware 的说明），
// 而不是退化成「记录到内存」——那会让运维误以为审计在工作。
type CallLogWriter interface {
	WriteCallLog(ctx context.Context, e CallLogEntry) error
}

// CallLogEntry 是一条调用记录。
//
// 字段与 `identity_api_call_logs` 的列一一对应；调用方负责把 HTTP 语义
// 折叠成这些列（例如把 `r.URL.Path` 截断到列宽）。
type CallLogEntry struct {
	APIKeyID     uint64
	UserID       uint64
	Method       string
	Path         string
	Status       int
	BusinessCode int
	IPAddress    string
	DurationMS   uint32
	RequestID    string
}

// businessCodeUnknown 表示「响应体不是可解析的信封」。
//
// 用 **-1 而不是 0**：0 是信封里的成功码，混用会让「解析不出」看起来
// 像「调用成功」，运维据此排查会走反方向。表列是 `INT NOT NULL`，
// 允许负值。
const businessCodeUnknown = -1

// maxPathLen 对齐 `identity_api_call_logs.path VARCHAR(120)`。
//
// 必须在这里截断：MySQL 严格模式下超长会以 1406 拒绝整条 INSERT，
// 于是「一个处理成功的请求」在审计里变成一条 WARN 与一条缺失记录。
const maxPathLen = 120

// maxMethodLen 对齐 `method CHAR(8)`。
const maxMethodLen = 8

// CallLogDeps 是中间件的依赖。
type CallLogDeps struct {
	// Writer 落库；nil 时 NewCallLogMiddleware 返回错误，由装配层决定
	// 是「不挂载」还是「启动失败」。
	Writer CallLogWriter
	// ClientIP 取客户端 IP（与鉴权中间件同一实现）。
	ClientIP func(*http.Request) string
	// Now 取当前时间，便于测试注入。nil 用 time.Now。
	Now func() time.Time
}

// CallLogMiddleware 记录开放 API 调用。
//
// 无内部可变状态，可并发共享。
type CallLogMiddleware struct {
	writer   CallLogWriter
	clientIP func(*http.Request) string
	now      func() time.Time
}

// NewCallLogMiddleware 构造中间件。
//
// Writer / ClientIP 为 nil 时返回错误：静默降级成「不记录」会让审计表
// 悄悄变空，而调用方（装配层）本该显式决定如何处理这种缺口。
func NewCallLogMiddleware(deps CallLogDeps) (*CallLogMiddleware, error) {
	if deps.Writer == nil {
		return nil, errors.New("apauth: CallLogWriter 不能为 nil（调用记录无处可写）")
	}
	if deps.ClientIP == nil {
		return nil, errors.New("apauth: CallLogDeps.ClientIP 不能为 nil")
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	return &CallLogMiddleware{writer: deps.Writer, clientIP: deps.ClientIP, now: now}, nil
}

// Wrap 包装一个 handler，在处理前后记录调用。
//
// 用回写型 ResponseWriter 捕获状态码；**不改动任何响应字节**。
func (m *CallLogMiddleware) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ident, ok := OpenIdentityFrom(r.Context())
		if !ok {
			// 没经过验签就挂到了这里 = 装配顺序错误。不记录（没有可信身份），
			// 但也不阻断请求——阻断会把装配 bug 变成线上 500。
			slog.Warn("apauth: 调用记录中间件在缺失开放 API 身份时被调用（装配顺序错误）",
				slog.String("path", r.URL.Path))
			next.ServeHTTP(w, r)
			return
		}

		start := m.now()
		rec := &callLogRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		elapsed := m.now().Sub(start)

		entry := CallLogEntry{
			APIKeyID: ident.APIKeyID,
			UserID:   ident.UserID,
			Method:   truncateBytes(r.Method, maxMethodLen),
			// **只用 Path，不含 RawQuery**：query 里可能有一次性令牌等敏感参数。
			Path:         truncateBytes(r.URL.Path, maxPathLen),
			Status:       rec.status,
			BusinessCode: businessCodeOf(rec.body),
			IPAddress:    m.clientIP(r),
			DurationMS:   clampDurationMS(elapsed),
			RequestID:    errs.RequestIDFromContext(r.Context()),
		}
		// **用 context.WithoutCancel**：客户端断开会让请求 ctx 取消，
		// 但那不代表「这次调用没发生」——审计应当照写。
		if werr := m.writer.WriteCallLog(context.WithoutCancel(r.Context()), entry); werr != nil {
			// 吞掉：审计失败不影响业务结果（见文件头约束 1）。
			slog.WarnContext(r.Context(), "开放 API 调用记录写入失败",
				slog.Uint64("api_key_id", ident.APIKeyID),
				slog.String("path", entry.Path),
				slog.String("error", werr.Error()))
		}
	})
}

// callLogRecorder 捕获状态码与响应体，用于事后解析业务码。
//
// **只在解析业务码时用到 body**：不落库、不记日志，函数返回后即被回收。
// 因此它不违反「不记录 body」——那是关于持久化与日志的约束。
type callLogRecorder struct {
	http.ResponseWriter
	status      int
	body        []byte
	intercepted bool
}

// WriteHeader 记录状态码（保持原语义，可多次调用时只记第一次）。
func (c *callLogRecorder) WriteHeader(code int) {
	if !c.intercepted {
		c.status = code
		c.intercepted = true
	}
	c.ResponseWriter.WriteHeader(code)
}

// Write 记录响应体前 N 字节，并原样写回。
//
// 只保留 64 KiB：业务码在信封开头，读更多没有意义，而大响应体
// （列表页）不该被完整复制一份。
func (c *callLogRecorder) Write(p []byte) (int, error) {
	const maxCapture = 64 << 10
	if room := maxCapture - len(c.body); room > 0 {
		if len(p) <= room {
			c.body = append(c.body, p...)
		} else {
			c.body = append(c.body, p[:room]...)
		}
	}
	return c.ResponseWriter.Write(p)
}

// businessCodeOf 从响应体信封里取 `code`。
//
// 只认 `{"code": <整数>, ...}` 这种形状；problem+json、空体、分块流
// 都返回 businessCodeUnknown。
func businessCodeOf(body []byte) int {
	if len(body) == 0 {
		return businessCodeUnknown
	}
	var env struct {
		Code *int `json:"code"`
	}
	if err := json.Unmarshal(body, &env); err != nil || env.Code == nil {
		return businessCodeUnknown
	}
	return *env.Code
}

// truncateBytes 按**字节**截断到 n，且不切碎多字节字符。
//
// 按字节是因为要匹配列宽（VARCHAR(120) 在 utf8mb4 下是 120 个字符，
// 但这里按字节截更保守：宁可少记几个汉字，也不能触发 1406）。
// 回退到合法 UTF-8 边界避免写入非法序列。
func truncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	b := []byte(s[:n])
	// 回退到最后一个完整字符的边界，避免写入截断的 UTF-8 序列。
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}

// clampDurationMS 把耗时转成 uint32 毫秒（列是 INT UNSIGNED）。
func clampDurationMS(d time.Duration) uint32 {
	if d <= 0 {
		return 0
	}
	ms := d.Milliseconds()
	if ms > int64(^uint32(0)) {
		return ^uint32(0)
	}
	return uint32(ms)
}
