package httpx

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"caiwu/reconstruction/internal/platform/errs"
)

// SuccessEnvelope 是所有 2xx JSON 响应的统一信封（ADR-014 §4.1）。
//
// 形状：`{"code": 0, "message": "ok", "data": <payload>}`。
//
// 为什么成功要信封、错误不用：信封的价值在于「成功结果有统一读法」——
// 客户端永远只看 `data`，不必按端点猜顶层字段。而错误由 HTTP 状态码 +
// RFC 9457 problem+json 表达（见 errs.WriteProblem），因为把错误码塞进
// body 会让状态码失去权威，网关、缓存、监控与浏览器拦截器都依赖它。
//
// `code` 恒为 0：它是「成功」的显式标记，不承载业务码。业务错误走 problem+json
// 的扩展字段。**不要**在这里加业务成功码——那会重新引入「200 里藏失败」的歧义。
type SuccessEnvelope struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data"`
}

// 成功信封的固定值。
const (
	envelopeCodeOK    = 0
	envelopeMessageOK = "ok"
)

// pageEnvelope 是分页响应的完整信封形状。
//
// 分页的 `links` 必须与 `data` 平级（客户端按 `body.links.next` 翻页），
// 而普通成功响应没有 links。因此 WriteJSON 对分页单独走这条分支，
// 其余响应统一用 SuccessEnvelope。两条分支都由本文件产出，前端只需一套解析。
type pageEnvelope struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data"`
	Links   any    `json:"links"`
}

// Envelope 是**解码侧**的成功信封形状，供测试与客户端复用。
//
// 与 SuccessEnvelope 的区别：那个是编码用的（Data 是 any），
// 这个是解码用的（调用方按需实例化 Envelope[T]）。两者形状必须一致，
// 由 respond_test.go 的往返用例保证。
type Envelope[T any] struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    T      `json:"data"`
}

// PageEnvelope 是**解码侧**的分页信封形状（data 内是 list + 分页元数据）。
type PageEnvelope[T any] struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    PageData[T] `json:"data"`
	Links   PageLinks   `json:"links"`
}

// WriteJSON 写一个 2xx JSON 响应。
//
// 这是**唯一**的成功响应出口（与 errs.WriteProblem 对称）。
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if payload == nil {
		return
	}

	// 分页响应：把 links 提到信封顶层。
	// 用 PageCarrier 接口识别（泛型无法用 Page[any] 断言具体实例化类型），
	// 而不是给 Page 加 MarshalJSON —— 后者会绕过统一信封，
	// 产生 {"data":{"data":...}} 的双层嵌套。
	var body any
	if p, ok := payload.(PageCarrier); ok {
		body = pageEnvelope{Code: envelopeCodeOK, Message: envelopeMessageOK, Data: p.PageData(), Links: p.PageLinks()}
	} else {
		body = SuccessEnvelope{Code: envelopeCodeOK, Message: envelopeMessageOK, Data: payload}
	}

	if err := json.NewEncoder(w).Encode(body); err != nil {
		// 响应头已发出，无法改状态码，只能记日志。
		slog.Error("write json body failed", slog.String("error", err.Error()))
	}
}

// WritePageBody 写「分页 + 额外字段」的响应，extra 与 list/total 平级放进 data。
//
// 用于服务流水这类「列表之外还要全量汇总」的端点。
// 不要用匿名结构体内嵌 Page 再传给 WriteJSON——那样 PageCarrier 检测不到，
// 会退化成普通成功响应，被再包一层产生 {"data":{"data":...}}。
func WritePageBody[T any](w http.ResponseWriter, status int, page Page[T], extra map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	body := pageEnvelope{
		Code:    envelopeCodeOK,
		Message: envelopeMessageOK,
		Data:    mergePageData(page.Data, extra),
		Links:   page.Links,
	}
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Error("write json body failed", slog.String("error", err.Error()))
	}
}

// mergePageData 把 extra 合并进分页 data。extra 为空时原样返回，避免多分配。
func mergePageData[T any](data PageData[T], extra map[string]any) any {
	if len(extra) == 0 {
		return data
	}
	out := make(map[string]any, len(extra)+5)
	out["list"] = data.List
	out["total"] = data.Total
	out["page"] = data.Page
	out["page_size"] = data.PageSize
	out["total_pages"] = data.TotalPages
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// NoContent 写 204。
func NoContent(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNoContent)
}

// Created 写 201 + Location 头。
//
// API-DESIGN.md §1.1：创建成功必须附 Location。
func Created(w http.ResponseWriter, location string, payload any) {
	w.Header().Set("Location", location)
	WriteJSON(w, http.StatusCreated, payload)
}

// Accepted 写 202（异步受理）。
func Accepted(w http.ResponseWriter, payload any) {
	WriteJSON(w, http.StatusAccepted, payload)
}

// DecodeJSON 解析请求体到 dst，并拒绝未知字段。
//
// 拒绝未知字段（DisallowUnknownFields）是刻意的：客户端拼错字段名时
// 应当立即报错，而不是静默忽略（后者会让「设置没生效」变成难查的线上问题）。
//
// maxBytes 限制请求体大小（0 表示用默认 1MB）。
func DecodeJSON(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = 1 << 20 // 1MB
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)

	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		// 请求体超过 MaxBytesReader 上限 → 413（传输层限制），不是 422。
		// 实现方（errs 文档）明确要求「超限必须 413」，422 会让客户端以为可修正字段。
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return errs.Newf(errs.CodePLTPayloadTooLarge,
				"请求体超过上限 %d 字节", mbe.Limit).WithCause(err)
		}
		return errs.New(errs.CodePLTValidationFailed, "请求体格式错误").
			WithFields(errs.FieldError{Field: "body", Message: sanitizeJSONError(err)}).
			WithCause(err)
	}
	return nil
}

// sanitizeJSONError 把 encoding/json 的错误转成用户可读的中文提示。
// 不直接暴露 Go 内部错误文本（可能含结构体字段名等实现细节）。
func sanitizeJSONError(err error) string {
	msg := err.Error()
	switch {
	case containsAny(msg, "unknown field"):
		return "包含未知字段"
	case containsAny(msg, "cannot unmarshal"):
		return "字段类型不匹配"
	case containsAny(msg, "unexpected end of JSON", "EOF"):
		return "请求体为空或不是完整 JSON"
	case containsAny(msg, "http: request body too large"):
		return "请求体过大"
	default:
		return "格式错误"
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if sub != "" && strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
