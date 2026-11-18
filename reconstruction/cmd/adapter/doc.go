// Package adapter 把 sqlc 生成物适配成各业务域的仓储接口。
//
// # 为什么单独一个包
//
// 三个约束同时成立：
//
//  1. 域**不得**依赖 `db/gen`（`internal/platform/db` 之外的生成物只允许单向被依赖，
//     且域只允许 stdlib / platform / contract）
//  2. `cmd/` 是装配层，**可以** import 域（depguard 已用 files 作用域限定在 internal/**）
//  3. 适配器需要同时 import 域接口与 `db/gen` —— 只有装配层能同时看到两边
//
// 所以适配器放在 `cmd/` 下的独立包里，由 `cmd/api` 组装。
//
// # 与本包的边界
//
// 本包**只做形状转换**（sqlc 行 → 域模型）与**事务边界**，
// 不含业务判断（余额是否够、状态是否允许由域服务决定）。
package adapter

import "encoding/json"

// jsonOrEmpty 把可空 JSON 列（*json.RawMessage）转成域模型的 json.RawMessage。
//
// **nil → nil（不是 `{}`）**：SQL NULL 在域模型里就是 nil。
//
// 早期版本把 nil 转成 `{}`，理由是「前端期望空对象」——**那是错的**：
// serviceconsole 的 `action_whitelist_json` 明确要求「NULL = 不额外限制」，
// 而 `[]`（或空对象）= 禁止全部动作。把 NULL 归一成 `{}` 会让语义反转。
//
// 需要「空对象」的调用方应显式处理，不要依赖本函数。
func jsonOrEmpty(p *json.RawMessage) json.RawMessage {
	if p == nil {
		return nil
	}
	return *p
}

// jsonToPtr 把域模型的非空 JSON 转成可空列需要的指针。
//
// 空（len==0）→ nil（SQL NULL）；否则取地址。
// **不把 `{}` 当成 NULL**：`{}` 是「配置为空对象」，与「未配置」不同。
func jsonToPtr(v json.RawMessage) *json.RawMessage {
	if len(v) == 0 {
		return nil
	}
	c := v
	return &c
}
