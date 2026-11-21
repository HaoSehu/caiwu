// login_as_issue_http.go —— 代登录的**签发端**（adminCreateLoginAs）。
//
// # 为什么放在 MFAHandler 上（但单独一个 Mount 方法）
//
// 代登录是两段式协议：签发端（管理端，本文）与兑换端（公开端，
// `mfa_http.go` 的 `handleExchangeLoginAs`）。两端的凭据是同一个
// `LoginAsService` 的两半——签发写兑换码、兑换消费它。挂在同一个处理器上
// 让两端共享同一份 `LoginAsService` 与限流器，装配时不会出现「用两个实例
// 各接一半、兑换码写进 A 却从 B 里取」这种最难查的故障。
//
// 但挂载拆成 `MountAdminLoginAs` 而**不并进** `MountAdmin`：后者已在生产装配
// 中被调用，并进去会让路由立刻注册，而 `apiRoutes` / `openapi.yaml` 属协调者
// 统一维护的装配文件（本批次不得改动），`verifyRouteTable` 会把「已注册但
// 不在表中」判为致命错误。先例见 `ServiceOpsHandler.MountAdminExtra`。
//
// 依赖与 MFA 一致：`LoginAsService` 需要 Redis（兑换码存储）与
// APP_KEY（审计路径），`buildHandlers` 已经在同一条分支里构造它。
//
// # 路由（相对 /api/v1）
//
//	POST /admin/identity/users/{id}/login_as   管理端（已登录）
//
// # 响应为什么比契约多三个字段
//
// 契约只要求 `{exchange_code, expires_at}`；已上线的 frontend-admin-v4
// （`userApi.loginAs` → `useLoginAs`）读的是 `login_code` 与 `target_url`，
// 并用 `postMessage` 把码交给客户端控制台。只增字段是兼容变更：
// `login_code` 与 `exchange_code` 同值，`target_url` 是客户端代登录页地址。
// `expires_in` 是剩余秒数，省掉前端自己按 `expires_at` 倒计时的时钟偏差。
//
// # 兑换码只出现这一次
//
// 响应是服务端唯一一次输出明文码：Redis 里只存 sha256（`LoginAsCodeStore`
// 的契约）。因此本响应**不得**被响应缓存或访问日志记录——码本身不在 URL，
// 日志里不会出现；但任何把它写进 detail 的错误分支都会破坏这个性质。
// 处理器显式写 `Cache-Control: no-store`。
package identity

import (
	"context"
	"net/http"
	"time"

	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/ratelimit"
)

// loginAsIssueLimit 是签发端点的限额（按管理员 ID）。
//
// 与兑换端同一口径（10 次/分钟）：签发会往 Redis 写一次性凭证，
// 被盗的管理员会话反复刷写既占内存又制造大量审计噪声。按管理员而不是
// IP 计数：同一办公网出口后的多个运营互不挤占配额。
var loginAsIssueLimit = ratelimit.Limit{Burst: 10, Interval: mfaRateInterval}

// adminLoginAsExchangePath 是兑换端点的路径。
//
// 201 的 Location 指向它而不是某个「凭证资源」：兑换码不是可按 ID 寻址的
// 资源，唯一可操作的下一步就是去兑换。返回一个假的资源地址会诱导客户端
// 去 GET 一个永远 404 的路径。
const adminLoginAsExchangePath = "/api/v1/admin/auth/login_as/exchange"

// LoginAsIssuer 是代登录签发能力（`*LoginAsService` 满足）。
type LoginAsIssuer interface {
	Issue(ctx context.Context, adminID, userID uint64,
		userAgent, clientIP string) (*LoginAsIssueResult, error)
}

// adminLoginAsIssueResponse 是签发端的响应（契约字段 + 已上线前端的兼容字段）。
type adminLoginAsIssueResponse struct {
	// ExchangeCode 是对外契约字段（`required: [exchange_code, expires_at]`）。
	ExchangeCode string `json:"exchange_code"`
	// ExpiresAt 是兑换码到期时刻（RFC 3339）。
	ExpiresAt string `json:"expires_at"`
	// ExpiresIn 是剩余秒数（前端可用于倒计时，避免自己解析时钟）。
	ExpiresIn int `json:"expires_in"`
	// LoginCode 是已上线管理端读取的字段名（与 ExchangeCode 同值）。
	LoginCode string `json:"login_code"`
	// TargetURL 是客户端控制台代登录页地址（前端据此打开弹窗）。
	TargetURL string `json:"target_url"`
	// User 是目标会员摘要（账号/昵称现查，不是签发时的快照）。
	User loginAsUserDTO `json:"user"`
}

// handleAdminCreateLoginAs 处理 POST /admin/identity/users/{id}/login_as。
//
// 顺序：鉴权（401/403）→ 限流（429）→ 解析路径参数（422）→ 用例层签发。
// 鉴权先于限流：匿名请求不该占用任何管理员的配额。
//
// 用例层负责全部业务判定（会员存在/未软删/状态正常、控制台地址已配置、
// 兑换码落 Redis、审计落库）。本层只做传输：不重复判状态，也不吞错误——
// 错误映射全部交给 `Handler.writeError`（与 identity 全域同一张码表）。
func (h *MFAHandler) handleAdminCreateLoginAs(w http.ResponseWriter, r *http.Request) {
	adminID, err := h.adminID(r.Context())
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}
	if !h.allowKey(w, r, "identity:rl:admin-login-as-issue:"+idString(adminID), loginAsIssueLimit) {
		return
	}
	userID, err := pathID(r)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}

	env := loginEnvFrom(r)
	res, err := h.loginAsIssue.Issue(r.Context(), adminID, userID, env.Browser, env.ClientIP)
	if err != nil {
		h.base.writeError(w, r, err)
		return
	}

	code := res.ExchangeCode
	if code == "" {
		// 用例层保证两者同值；这里兜底是为了「码非空」这条不变量，
		// 而不是允许两种取值分叉。
		code = res.LoginCode
	}
	// 响应体里有一次性凭证：任何中间层缓存都会让同一码被二次使用
	// （虽然 TakeCode 是取即删，缓存层根本不会走到服务端）。
	w.Header().Set("Cache-Control", "no-store")
	expiresAt := h.base.now().Add(time.Duration(res.ExpiresIn) * time.Second)
	httpx.Created(w, adminLoginAsExchangePath, adminLoginAsIssueResponse{
		ExchangeCode: code,
		ExpiresAt:    timeValue(expiresAt),
		ExpiresIn:    res.ExpiresIn,
		LoginCode:    code,
		TargetURL:    res.TargetURL,
		User: loginAsUserDTO{
			ID:       idString(res.UserID),
			Account:  res.Account,
			Nickname: res.Nickname,
		},
	})
}
