package adapter

import "encoding/json"

// rawPtr 是测试辅助：把字面量转成 *json.RawMessage（sqlc 的可空 JSON 列类型）。
func rawPtr(s string) *json.RawMessage {
	v := json.RawMessage(s)
	return &v
}
