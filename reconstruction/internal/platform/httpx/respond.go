package httpx

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"caiwu/reconstruction/internal/platform/errs"
)

// WriteJSON 写一个 2xx JSON 响应。
//
// 这是**唯一**的成功响应出口（与 errs.WriteProblem 对称）。
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if payload == nil {
		return
	}
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		// 响应头已发出，无法改状态码，只能记日志。
		slog.Error("write json body failed", slog.String("error", err.Error()))
	}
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
