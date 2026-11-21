package menuprofiles

// 本文件是 DTO 的小工具（与 `internal/serviceconsole/http.go` 的同名函数
// 语义一致，见 http.go 的 profileDTO 注释）。

import (
	"strconv"
	"time"
)

// formatID 把内部 uint64 转成对外十进制字符串（契约 `id` 是 string）。
//
// ID 为 0 时输出空串：新建行的 ID 由库生成，0 只可能是适配器违约
// （未回填主键）。返回空串让违约在响应里可见，而不是伪造一个 "0"。
func formatID(id uint64) string {
	if id == 0 {
		return ""
	}
	return strconv.FormatUint(id, 10)
}

// nonNilStrings 复制切片并保证序列化为 `[]` 而不是 `null`。
func nonNilStrings(in []string) []string {
	out := cloneStrings(in)
	if out == nil {
		return []string{}
	}
	return out
}

// cloneWhitelist 映射动作白名单，**保留 nil 与空切片的区别**。
//
// 返回指针：`*[]string` 为 nil 时序列化成 `null`（不额外限制）；
// 指向空切片时序列化成 `[]`（明确禁止全部动作）。
func cloneWhitelist(in []string) *[]string {
	if in == nil {
		return nil
	}
	out := cloneStrings(in)
	return &out
}

// formatTime 输出 UTC 的 RFC 3339（契约 Timestamp）。
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
