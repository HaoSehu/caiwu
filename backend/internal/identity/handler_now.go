package identity

// Handler 的时钟访问器。
//
// # 为什么放在独立文件
//
// `apikey.go` 是 HTTP 层、`apikey_service.go` 是领域服务，两者都不该出现
// 「Handler 的私有方法」（服务层不 import net/http，也不该知道 Handler 存在）。
// 而 `now()` 被 apikey.go 的三个 handler 共用，放在两者中任何一个都会让
// 另一个文件显得像是在越界。
//
// # 为什么需要它
//
// DTO 里的 `enabled` 是派生值（未禁用且未过期），它依赖「现在」。
// 直接写 `time.Now()` 会让单测无法构造「已过期但未禁用」的稳定现场，
// 只能靠 sleep 或改系统时间——两者都不可接受。

import "time"

// now 返回 handler 的时钟（UTC）；未注入时用当前时间。
func (h *Handler) now() time.Time {
	if h.clock != nil {
		return h.clock().UTC()
	}
	return time.Now().UTC()
}
