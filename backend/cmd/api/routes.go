// 本文件是 `/api/v1` 业务路由的装配层（P3 逐域接入）。
//
// 职责边界：只做「路径 → 鉴权中间件 → 域 handler」的绑定，不含业务逻辑。
// 路径清单与 `internal/<domain>/http.go` 的 `Mount*` 逐条对应，
// `verifyRouteTable` 在装配完成后用 `chi.Walk` 双向核对，漂移即启动失败。
//
// # 接线状态（2026-11-19 核实）
//
// 九个域的 HTTP handler 全部已挂载，路由表 **60 条全部 `wired=true`**。
// 因此：
//
//   - `unwiredSet` 恒为空、`unwiredGate` 恒直通——「未接线 = 503」现在没有
//     任何路由会走到。**但机制必须保留**（见 `unwiredGate` 的注释：它是
//     `wired` 标记唯一的执行点）；
//   - 装配层已无「因缺依赖而返回错误」的**路由级**桩。`cmd/adapter` 里该有的
//     仓储（catalog / finance / identity / content / notification / ticket /
//     serviceconsole / upstream / billing）都已注入（例如
//     `identity.UserDirectory` 由 `adapter.IdentityProfileRepo.ListUsers` 实现，
//     `identity.UserServiceLister` / `identity.VerificationDirectory` 由
//     `adapter.IdentityAdminOpsRepo` 实现——前者跨域读 `catalog_services` 的只读
//     投影（identity 不直接查 catalog 表），后者是实名审核列表的只读投影，
//     `content` 的三个读/写能力由 `ContentAdminRepo` 实现）；
//   - **唯一仍会被调用的桩是权益回收**（`financeUnwiredRevoker` /
//     `billingUnwiredRevoker`）。它不是死代码，也不由 `unwiredGate` 拦截：
//     每次退款都会先走它，失败即整笔拒绝。
//
// **本表以外仍不可用的能力**（不是 503，是**没有路由**，别在这里找）：
// 下单 / 混合支付 / 支付回调 / 滞留预扣重放 / `ack_pending` 核销 /
// 对账差异查询与处理 / 手工调账。它们只有服务层，`openapi` 里的端点尚未
// 挂到本表。见 `QUEUE.md` 的 `P5-FIN-OPS-HTTP` 与审计 `CONTRACT-1`。
//
// # billing 退款：依赖全接通，但权益回收仍是报错桩
//
// 退款的跨域写权（方案 A′）已落地：`RefundSettlementAdapter` 在同一事务里
// 完成「账单行锁 → 资金结算 → 账单状态 CAS」，资金侧全部由 finance 的
// `RefundSettlement` 承担。四个服务依赖（退款单/批次/消费映射仓储 + 事务
// 执行器）都已注入，**退款路由不会被网关拦成 503**。
//
// 但两侧的 `EntitlementRevoker` 都是**报错桩**（`financeUnwiredRevoker` /
// `billingUnwiredRevoker`）。这不是遗漏，是 fail-closed：回收不了权益就退钱，
// 等于留下「钱退了、资源包还在」的套利窗口。因此退款请求会在「回收权益」
// 一步返回 **409 `BIL_REFUND_REQUIRES_ENTITLEMENT`**（明确业务错误），
// 退款单、余额、台账、账单状态全部不变。接上真实回收能力前，退款不可用是
// 预期行为，不要用「把桩换成 nil / 返回 nil」来"修好"它。
//
// # 为什么不是「整域 503」（历史理由，机制保留）
//
// 一个 `Mount*` 里可能混着「依赖齐全」与「依赖缺失」的路由。handler 只导出
// `Mount*`，装配层没有逐路由钩子，因此用 `unwiredGate` 中间件在**路由匹配
// 之后**按路径回 503：既保留真实 handler 的挂载，又让缺依赖的那几条如实报
// 「服务暂不可用」，而不是经 `errs.From` 归一成 500 `PLT_INTERNAL` 把装配缺口
// 伪装成服务端 bug。
//
// **当前已无路由依赖缺失**（60/60 `wired=true`），所以上面这条路径平时不触发；
// 保留它是为了：① 将来某个域新增路由但适配器未跟上时，能立刻以 503 暴露而不是
// 500；② `TestUnwiredGateReturns503Problem` 与 `TestAllRoutesCurrentlyWired`
// 两条回归用例依赖它存在。
//
// # 两条已知债务（接线时必须一并处理）
//
//  1. `cmd/api/auth_wiring.go` 的 `requireAuth` 只验令牌、**不把 claims 写进
//     context**，而各域 handler 的 `ClaimsFrom` 依赖它。本批文件范围限定在
//     装配层，因此 `captureClaims` 在 `requireAuth` 之后**再验一次**令牌并注入。
//     代价是每个受保护请求多一次验签与吊销查询——接线后应把 claims 注入下沉
//     到 `requireAuth`，然后删除 `captureClaims`。
//  2. `.golangci.yml` 的 depguard `domains` 规则必须保持 `files: ['**/internal/**']`
//     作用域（已修正）；若退回 global deny，`cmd/api` 将无法 import 任何域，
//     真实 handler 永远无法构造。
//
// # 路由表是唯一清单
//
// `apiRoutes` 同时被三处使用：装配（挂载与 503 网关）、装配完成后的
// `verifyRouteTable` 自检、以及 `main_test.go` 的鉴权边界测试。
// 新增路由必须在域 `Mount*` 与本表**同时**出现，否则装配期 panic。
//
// 每条路由的 auth 类别必须与它所在 `Mount*` 的挂载组一致（public / client /
// admin）。`TestAPIRoutesAuthAndNotWired` 逐条验证这一点：公开端无令牌即应
// 503（若误挂成受保护端会得到 401），受保护端缺令牌 401、跨端令牌 403、
// 正确令牌后才是 503——三个状态码把「类别挂错」钉死在测试里。
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"

	"caiwu/reconstruction/cmd/adapter"
	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/catalog"
	"caiwu/reconstruction/internal/content"
	"caiwu/reconstruction/internal/finance"
	"caiwu/reconstruction/internal/identity"
	"caiwu/reconstruction/internal/notification"
	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/serviceconsole"
	"caiwu/reconstruction/internal/ticket"
	"caiwu/reconstruction/internal/upstream"
)

// codeNotWired 是「路由未接线」的对外错误码。
//
// 定义在装配层而非 platform/errs：后者暂无 503 条目，而本批不得改 platform/。
// 为让响应仍是完整 RFC 9457 形状，这里复用导出的 `errs.Problem`（不手写 JSON），
// 只把码值放本地。errs 增加同名码后，本常量与 `writeNotWired` 一并迁移。
const codeNotWired errs.Code = "PLT_SERVICE_UNAVAILABLE"

// notWiredDetail 是对外说明（必须让人一眼看出是装配缺口）。
//
// 沿用「仓储未接线」的措辞：路由级缺口现在虽为 0（60/60 wired=true），但这条
// 措辞仍是最准确的表述——将来新增路由而适配器未跟上时，缺口性质就是它。
// 对外不必区分「仓储没写」与「消费方能力接口没实现」。
const notWiredDetail = "服务暂不可用：仓储未接线"

// 鉴权类别（与 authz.TypClient / TypAdmin 一致；公开端用空串）。
const (
	authClient = authz.TypClient
	authAdmin  = authz.TypAdmin
	authPublic = ""
)

// apiPrefix 是业务路由的挂载前缀。
//
// 路由表里的 path 相对本前缀（与域 `Mount*` 的入参口径一致）；而
// `r.URL.Path` 是含前缀的完整路径。任何拿两者比较的地方都必须补齐，
// 否则会静默漏判（503 网关就踩过）。
//
// 形状：`/api/v1/{scope}/{domain}/{resource}`，scope ∈ client/admin/site/open。
// 曾评估过「版本号后置」（`/api/{scope}/v1/...`）以支持作用域独立升版，
// 2026-11-21 决定**不采用**：当前四个作用域同版本，后置只会让路由表与
// 部署层的重写规则都复杂化。真正需要独立升版时再按 ADR-014 §1.2 迁移。
const apiPrefix = "/api/v1"

// apiRoute 是「方法 + /api/v1 下的路径 + 鉴权类别 + 所属域 + 接线状态」。
//
// wired 只描述「依赖链是否齐备」，**不含**运行时是否真的有 DB：
// 没有 DB 时装配层整体退化为 503（见 mountAPIRoutes），
// 这样 `main_test.go` 在无 DB 的测试进程里仍能验证鉴权边界与 503 语义。
type apiRoute struct {
	method, path, auth, domain string
	// wired 为 true 表示依赖链已齐备，DB 可用时由真实 handler 服务。
	wired bool
	// missing 是 wired=false 时的缺口说明（进 503 的 detail）。
	missing string
}

// key 返回路由表的键（与 chi.Walk 的 (method, route) 口径一致）。
//
// 用指针接收者：结构体 88 字节，按值传递会触发 gocritic 的 hugeParam；
// 调用点都是 range 变量（可寻址），不影响可读性。
func (r *apiRoute) key() string { return r.method + " " + r.path }

// apiRoutes 是 `/api/v1` 的业务路由表。
//
// 测试按本表逐条验证鉴权边界与 503 语义，因此它是「路由是否存在」的唯一清单。
//
// **本表不是「能力清单」**：`openapi.yaml` 里有、本表没有的端点，
// 就是「服务层写了但没挂路由」的能力。当前已知的有（2026-11-19）：
//
//   - billing：下单、混合支付、支付回调、滞留预扣重放；
//   - finance：`ack_pending` 核销、对账差异查询/处理、手工调账
//     （后两者连仓储/迁移表都缺，见 `QUEUE.md` 的 `P5-FIN-OPS-HTTP`）；
//   - provisioning：整个域无 `http.go`；
//   - sms / marketing / referral / plugin：整个域未实现（只有迁移表）。
//
// 这些在 spec 里必须是 `x-implemented: false`（ADR-013），由 `cmd/spectest` 校验。
var apiRoutes = []apiRoute{
	// ── catalog ─────────────────────────────────────────────────────────
	// 公开站点端（**不得**套鉴权中间件）
	{http.MethodGet, "/site/products", authPublic, "catalog", true, ""},
	{http.MethodGet, "/site/products/{id}", authPublic, "catalog", true, ""},
	{http.MethodGet, "/site/product_groups", authPublic, "catalog", true, ""},
	{http.MethodGet, "/site/product_types", authPublic, "catalog", true, ""},
	{http.MethodGet, "/site/product_groups/{id}/children", authPublic, "catalog", true, ""},
	{http.MethodGet, "/site/product_groups/{id}/products", authPublic, "catalog", true, ""},
	{http.MethodGet, "/site/help_articles", authPublic, "content", true, ""},
	{http.MethodGet, "/site/help_articles/{id}", authPublic, "content", true, ""},
	{http.MethodGet, "/site/notices", authPublic, "content", true, ""},
	{http.MethodGet, "/site/notices/{id}", authPublic, "content", true, ""},
	{http.MethodGet, "/site/content/overview", authPublic, "content", true, ""},

	{http.MethodGet, "/client/services", authClient, "catalog", true, ""},
	{http.MethodGet, "/client/services/overview", authClient, "catalog", true, ""},
	{http.MethodGet, "/client/services/{id}", authClient, "catalog", true, ""},
	{http.MethodGet, "/client/services/{id}/power_state", authClient, "catalog", true, ""},
	{http.MethodGet, "/client/services/{id}/operation_logs", authClient, "catalog", true, ""},
	{http.MethodGet, "/admin/catalog/products", authAdmin, "catalog", true, ""},
	{http.MethodGet, "/admin/product_groups", authAdmin, "catalog", true, ""},
	{http.MethodGet, "/admin/product_types", authAdmin, "catalog", true, ""},
	{http.MethodGet, "/admin/product_releases", authAdmin, "catalog", true, ""},
	{http.MethodGet, "/admin/catalog/products/{id}", authAdmin, "catalog", true, ""},
	{http.MethodGet, "/admin/content/categories", authAdmin, "content", true, ""},
	{http.MethodGet, "/admin/content/articles/{id}", authAdmin, "content", true, ""},
	{http.MethodGet, "/admin/media_files", authAdmin, "content", true, ""},


	// ── finance ─────────────────────────────────────────────────────────
	{http.MethodGet, "/client/finance/balance", authClient, "finance", true, ""},
	{http.MethodGet, "/client/finance/ledger", authClient, "finance", true, ""},
	{http.MethodGet, "/client/finance/services/{serviceId}/ledger", authClient, "finance", true, ""},
	{http.MethodGet, "/admin/finance/ledger", authAdmin, "finance", true, ""},
	{http.MethodGet, "/admin/finance/stuck_payments", authAdmin, "finance", true, ""},
	{http.MethodGet, "/admin/finance/reports/new_customer_daily", authAdmin, "finance", true, ""},

	// ── billing（退款链路已接线；权益回收是报错桩，见文件头）──────────────
	{http.MethodGet, "/client/billing/orders", authClient, "billing", true, ""},
	{http.MethodGet, "/client/billing/orders/{id}", authClient, "billing", true, ""},
	{http.MethodGet, "/client/billing/invoices", authClient, "billing", true, ""},
	{http.MethodGet, "/client/billing/invoices/{id}", authClient, "billing", true, ""},
	{http.MethodPost, "/client/billing/invoices/{id}/pay/balance", authClient, "billing", true, ""},
	{http.MethodGet, "/admin/billing/invoices/requiring_refund", authAdmin, "billing", true, ""},
	{http.MethodGet, "/admin/billing/orders", authAdmin, "billing", true, ""},
	{http.MethodGet, "/admin/billing/orders/{id}", authAdmin, "billing", true, ""},
	{http.MethodPost, "/admin/billing/orders/{id}/refunds", authAdmin, "billing", true, ""},
	{http.MethodGet, "/admin/billing/invoices", authAdmin, "billing", true, ""},
	{http.MethodGet, "/admin/billing/invoices/{id}", authAdmin, "billing", true, ""},
	{http.MethodPost, "/admin/billing/invoices/{id}/refunds", authAdmin, "billing", true, ""},
	{http.MethodPost, "/admin/billing/invoices/{id}/manual_reversal", authAdmin, "billing", true, ""},
	{http.MethodGet, "/admin/finance/reconciliation_diffs", authAdmin, "finance", true, ""},
	{http.MethodPost, "/admin/finance/reconciliation_diffs/{id}/resolve", authAdmin, "finance", true, ""},
	{http.MethodGet, "/admin/finance/ack_pending_operations", authAdmin, "finance", true, ""},
	{http.MethodPost, "/admin/finance/ack_pending_operations/{id}/resolve", authAdmin, "finance", true, ""},
	{http.MethodGet, "/admin/finance/reports/product_income", authAdmin, "finance", true, ""},

	{http.MethodPost, "/admin/billing/invoices/{id}/refund_claim", authAdmin, "billing", true, ""},
	{http.MethodPost, "/admin/billing/invoices/{id}/refund", authAdmin, "billing", true, ""},
	{http.MethodPost, "/admin/billing/invoices/{id}/offset", authAdmin, "billing", true, ""},

	// ── identity ────────────────────────────────────────────────────────
	// 公开端：登录（不读 claims）
	{http.MethodPost, "/client/webhooks/payments/{gateway}", authPublic, "billing", true, ""},
	{http.MethodPost, "/client/auth/login", authPublic, "identity", true, ""},
	{http.MethodPost, "/admin/auth/login", authPublic, "identity", true, ""},
	// 会员端
	{http.MethodPost, "/client/auth/logout", authClient, "identity", true, ""},
	{http.MethodGet, "/client/verification", authClient, "identity", true, ""},
	{http.MethodGet, "/client/verification/fee_config", authClient, "identity", true, ""},
	{http.MethodPost, "/client/verification/sessions", authClient, "identity", true, ""},
	{http.MethodGet, "/client/verification/sessions/{id}", authClient, "identity", true, ""},
	{http.MethodPost, "/client/verification/sessions/{id}/restart", authClient, "identity", true, ""},
	{http.MethodPost, "/client/verification/sessions/{id}/close", authClient, "identity", true, ""},
	{http.MethodGet, "/client/auth/me", authClient, "identity", true, ""},
	{http.MethodGet, "/client/api_keys", authClient, "identity", true, ""},
	{http.MethodPost, "/client/api_keys/{id}/disable", authClient, "identity", true, ""},
	{http.MethodPost, "/client/api_keys/{id}/enable", authClient, "identity", true, ""},
	{http.MethodPatch, "/client/auth/me", authClient, "identity", true, ""},
	{http.MethodPost, "/client/auth/me/password", authClient, "identity", true, ""},
	{http.MethodPut, "/client/auth/me/password", authClient, "identity", true, ""},
	// 管理端
	{http.MethodGet, "/admin/identity/users", authAdmin, "identity", true, ""},
	{http.MethodGet, "/admin/identity/users/{id}", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/identity/users/{id}/disable", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/identity/users/{id}/enable", authAdmin, "identity", true, ""},
	// 服务实例跨域：数据由 catalog 的只读投影（adapter.IdentityAdminOpsRepo）提供。
	{http.MethodGet, "/admin/identity/users/{id}/services", authAdmin, "identity", true, ""},
	// 实名审核：{id} 是会员 ID（状态挂在 identity_users，无独立主键）。
	{http.MethodGet, "/admin/identity/verifications", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/identity/verifications/{id}/approve", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/identity/verifications/{id}/reject", authAdmin, "identity", true, ""},

	// ── content ─────────────────────────────────────────────────────────
	{http.MethodGet, "/site/articles", authPublic, "content", true, ""},
	{http.MethodGet, "/site/articles/{slug}", authPublic, "content", true, ""},
	{http.MethodGet, "/site/article_categories", authPublic, "content", true, ""},
	{http.MethodGet, "/admin/content/articles", authAdmin, "content", true, ""},
	{http.MethodPost, "/admin/content/articles", authAdmin, "content", true, ""},
	{http.MethodPatch, "/admin/content/articles/{id}", authAdmin, "content", true, ""},
	{http.MethodPost, "/admin/content/articles/{id}/publish", authAdmin, "content", true, ""},

	// ── notification（读取/重试能力由 NotificationAdminRepo 实现）──────────
	{http.MethodGet, "/admin/notification/templates", authAdmin, "notification", true, ""},
	{http.MethodGet, "/admin/notification/deliveries", authAdmin, "notification", true, ""},
	{http.MethodPost, "/admin/notification/deliveries/{id}/retry", authAdmin, "notification", true, ""},
	{http.MethodGet, "/client/notifications/notice_reads", authClient, "notification", true, ""},
	{http.MethodGet, "/client/notices", authClient, "notification", true, ""},
	{http.MethodGet, "/client/notices/{id}", authClient, "notification", true, ""},
	{http.MethodPut, "/client/notices/{id}/read_state", authClient, "notification", true, ""},
	{http.MethodPost, "/client/notices/read_all", authClient, "notification", true, ""},
	{http.MethodGet, "/client/notifications", authClient, "notification", true, ""},
	{http.MethodGet, "/client/notifications/unread_count", authClient, "notification", true, ""},
	{http.MethodGet, "/client/help_articles", authClient, "content", true, ""},


	// ── ticket ──────────────────────────────────────────────────────────
	// 写用例（Create / Reply / Close / Assign / Transition）走 Repository，
	// 读用例（详情 / 两端列表 / 会话流）走 Reader → adapter.TicketRepo 的 sqlc 查询，
	// 两侧均已接线，因此全部条目 wired=true。
	{http.MethodGet, "/client/tickets", authClient, "ticket", true, ""},
	{http.MethodPost, "/client/tickets", authClient, "ticket", true, ""},
	{http.MethodGet, "/client/tickets/{id}", authClient, "ticket", true, ""},
	{http.MethodPost, "/client/tickets/{id}/replies", authClient, "ticket", true, ""},
	{http.MethodPost, "/client/tickets/{id}/close", authClient, "ticket", true, ""},
	{http.MethodGet, "/admin/tickets", authAdmin, "ticket", true, ""},
	{http.MethodPost, "/admin/tickets/{id}/assign", authAdmin, "ticket", true, ""},
	{http.MethodPost, "/admin/tickets/{id}/transition", authAdmin, "ticket", true, ""},

	// ── serviceconsole ──────────────────────────────────────────────────
	{http.MethodGet, "/client/console/menu", authClient, "serviceconsole", true, ""},
	{http.MethodGet, "/admin/serviceconsole/menu_profiles", authAdmin, "serviceconsole", true, ""},
	{http.MethodPut, "/admin/serviceconsole/menu_profiles/{customerType}", authAdmin, "serviceconsole", true, ""},

	// ── upstream ────────────────────────────────────────────────────────
	{http.MethodGet, "/admin/upstream/suppliers", authAdmin, "upstream", true, ""},
	{http.MethodPost, "/admin/upstream/suppliers", authAdmin, "upstream", true, ""},
	{http.MethodGet, "/admin/upstream/suppliers/{id}", authAdmin, "upstream", true, ""},
	{http.MethodPost, "/admin/upstream/suppliers/{id}/status", authAdmin, "upstream", true, ""},
	{http.MethodGet, "/admin/upstream/suppliers/{id}/bindings", authAdmin, "upstream", true, ""},
	{http.MethodPost, "/admin/upstream/bindings", authAdmin, "upstream", true, ""},
}

// apiDeps 是装配层的运行期依赖。
//
// DB 为 nil 时（测试、或本机未启动 MySQL）全部业务路由退化为 503，
// 鉴权边界（401 / 403）保持可验证——这是 main_test.go 依赖的语义。
type apiDeps struct {
	DB *sql.DB
	// Redis 为 nil 表示本环境未接 Redis（local/staging）。prod 必非 nil：
	// 令牌吊销依赖它，就绪探针也必须覆盖它（API-DESIGN.md §2.5）。
	Redis *redis.Client
	// TrustedProxies 是可信反向代理网段。为空时 RealIP 是 no-op
	// （直连部署 / 测试路径），审计 IP 仍取 RemoteAddr。
	TrustedProxies []*net.IPNet
	// ClientIPHeader 是 nginx 写入真实客户端 IP 的头（默认 X-Real-IP）。
	ClientIPHeader string
}

// apiHandlers 持有九个域的 handler（billing 在退款链路接通后已可构造）。
type apiHandlers struct {
	finance        *finance.Handler
	catalog        *catalog.Handler
	identity       *identity.Handler
	content        *content.Handler
	notification   *notification.Handler
	ticket         *ticket.Handler
	serviceconsole *serviceconsole.Handler
	upstream       *upstream.Handler
	billing        *billing.Handler
	// 新增能力的 handler。它们**不并入**各自的域 Handler：
	// 域 Handler 的 Deps 把依赖都设成必填（fail-closed），把这些可选能力塞进去
	// 会让「未接线」变成「整个域起不来」。
	callback      *billing.CallbackHandler
	mixPay        *billing.MixPayHandler
	verification  *identity.VerificationHandler
	notice        *notification.NoticeHandler
	ticketExtra   *ticket.ExtraHandler
	billingAdmin  *billing.AdminExtraHandler
	financeAdmin  *finance.AdminExtraHandler
	catalogExtra  *catalog.AdminExtraHandler
	contentExtra  *content.AdminExtraHandler
}

// mountAPIRoutes 按路由表挂载，并按类别套鉴权中间件（API-DESIGN.md §1.7）。
//
// authMgr 为 nil 时只挂公开端：没有验签能力却暴露受保护路由，比 404 危险得多。
// 生产路径不会为 nil（`run()` 构造失败即退出）；仅测试可能以 nil 构造。
func mountAPIRoutes(api chi.Router, authMgr *authz.Manager, deps apiDeps) error {
	if authMgr == nil {
		slog.Warn("auth manager 未装配：/client 与 /admin 路由不挂载（仅测试路径）")
		mountAllNotWired(api, authPublic)
		return nil
	}
	if deps.DB == nil {
		slog.Warn("数据库未装配：全部业务路由以 503 提供服务（装配缺口，不是空数据）")
		mountAllNotWired(api, authPublic)
		mountAllNotWiredAuthed(api, authMgr, authClient)
		mountAllNotWiredAuthed(api, authMgr, authAdmin)
		return nil
	}

	handlers, err := buildHandlers(deps.DB, authMgr)
	if err != nil {
		return fmt.Errorf("域 handler 装配失败: %w", err)
	}
	covered := probeCovered(handlers)
	gate := unwiredGate(unwiredSet(covered), apiPrefix)

	// 公开端：不套鉴权中间件（官网匿名可读）。
	api.Group(func(r chi.Router) {
		r.Use(gate)
		handlers.catalog.MountSite(r)
		handlers.content.MountSite(r)
		handlers.identity.MountPublic(r)
		// 支付回调是**公开端点**：网关不带 JWT，靠验签认证。
		// 挂进 client 组会让每个真实回调先吃 401。
		if handlers.callback != nil {
			handlers.callback.MountWebhook(r)
		}
		if handlers.catalogExtra != nil {
			handlers.catalogExtra.MountSiteExtra(r)
		}
		if handlers.contentExtra != nil {
			handlers.contentExtra.MountSiteExtra(r)
		}
		registerLeftovers(r, authPublic, covered)
	})

	// 会员端
	api.Group(func(r chi.Router) {
		r.Use(requireAuth(authMgr, authz.TypClient))
		// 网关先于 claims 注入：未接线的路由不必多验一次令牌。
		r.Use(gate)
		r.Use(captureClaims(authMgr))
		handlers.finance.MountClient(r)
		handlers.catalog.MountClient(r)
		handlers.identity.MountClient(r)
		handlers.notification.MountClient(r)
		handlers.ticket.MountClient(r)
		handlers.serviceconsole.MountClient(r)
		handlers.billing.MountClient(r)
		if handlers.verification != nil {
			handlers.verification.MountClient(r)
		}
		if handlers.notice != nil {
			handlers.notice.MountClientNotice(r)
		}
		registerLeftovers(r, authClient, covered)
	})

	// 管理端
	api.Group(func(r chi.Router) {
		r.Use(requireAuth(authMgr, authz.TypAdmin))
		r.Use(gate)
		r.Use(captureClaims(authMgr))
		handlers.finance.MountAdmin(r)
		handlers.catalog.MountAdmin(r)
		handlers.identity.MountAdmin(r)
		handlers.content.MountAdmin(r)
		handlers.notification.MountAdmin(r)
		handlers.ticket.MountAdmin(r)
		handlers.serviceconsole.MountAdmin(r)
		handlers.upstream.MountAdmin(r)
		handlers.billing.MountAdmin(r)
		if handlers.billingAdmin != nil {
			handlers.billingAdmin.MountAdminExtra(r)
		}
		if handlers.financeAdmin != nil {
			handlers.financeAdmin.MountAdmin(r)
		}
		if handlers.catalogExtra != nil {
			handlers.catalogExtra.MountAdminExtra(r)
		}
		if handlers.contentExtra != nil {
			handlers.contentExtra.MountAdminExtra(r)
		}
		registerLeftovers(r, authAdmin, covered)
	})

	verifyRouteTable(api)

	wired, gated, unregistered := countRoutes(covered)
	slog.Info("domain routes mounted",
		slog.Int("wired", wired),
		slog.Int("gated_503", gated),
		slog.Int("not_registered_503", unregistered),
		slog.String("detail", notWiredDetail))
	return nil
}

// mountAllNotWired 把某鉴权类别的全部路由挂成 503（无鉴权中间件）。
func mountAllNotWired(api chi.Router, kind string) {
	for _, rt := range apiRoutes {
		if rt.auth == kind {
			api.Method(rt.method, rt.path, notWiredHandler(rt.domain))
		}
	}
}

// mountAllNotWiredAuthed 把某受保护类别的全部路由挂成 503，但保留鉴权中间件。
func mountAllNotWiredAuthed(api chi.Router, authMgr *authz.Manager, kind string) {
	api.Group(func(r chi.Router) {
		r.Use(requireAuth(authMgr, kind))
		mountAllNotWired(r, kind)
	})
}

// registerLeftovers 为「没有任何 handler 注册」的路由表条目挂 503。
//
// 兜底用：正常情况下不该有路由走到这里（billing 接线后它的 Mount* 已覆盖
// 表中全部 9 条），但只要 `verifyRouteTable` 的双向自检仍然依赖「表与注册
// 一一对应」，就必须保留这条兜底——否则一条只存在于表中、却无人注册的
// 路由会让装配期 panic 前先出现 404，掩盖真正的装配缺口。
// 用 covered 去重，保证不会与 handler 自己注册的路径重复（chi 会 panic）。
func registerLeftovers(r chi.Router, kind string, covered map[string]bool) {
	for _, rt := range apiRoutes {
		if rt.auth != kind || covered[rt.key()] {
			continue
		}
		r.Method(rt.method, rt.path, notWiredHandler(rt.domain))
	}
}

// unwiredSet 把「已挂载但依赖缺失」的路由映射为 503 说明。
func unwiredSet(covered map[string]bool) map[string]string {
	out := make(map[string]string, len(apiRoutes))
	for _, rt := range apiRoutes {
		if rt.wired || !covered[rt.key()] {
			continue
		}
		out[rt.key()] = rt.domain + "；缺少 " + rt.missing
	}
	return out
}

// unwiredGate 在路由匹配之后、handler 之前把未接线路由拦成 503。
//
// **当前 `unwired` 恒为空**（60 条路由全部 wired=true），因此本中间件是直通的。
// 保留它有两个理由：
//   - 它是 `wired` 标记唯一的执行点——删掉后一旦有路由被标 false，
//     请求会直达 handler 被 errs.From 归一成 500，重演 BE-TICKET-1；
//   - 回归用例 `TestUnwiredGateReturns503Problem` 用一条假路由证明它仍能
//     正确回 503 problem+json，`TestAllRoutesCurrentlyWired` 则钉住「当前全接线」。
//
// mountPrefix 是挂载前缀：路由表里的路径相对 `/api/v1`，而 `r.URL.Path` 是
// 含前缀的完整路径，比较前必须补齐（漏掉会**静默失效**，实测过）。
//
// 之所以不用 chi 的 `RoutePattern()` 做键：它依赖 chi 内部对嵌套挂载的拼接行为，
// 一旦版本升级改变拼接方式，网关同样会静默失效。这里用方法 + 路径段匹配，
// 与路由表逐条对齐；表与注册的一致性由 `verifyRouteTable` 在装配期保证。
func unwiredGate(unwired map[string]string, mountPrefix string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for key, detail := range unwired {
				method, pattern, ok := strings.Cut(key, " ")
				if !ok || method != r.Method {
					continue
				}
				if pathMatchesPattern(mountPrefix+pattern, r.URL.Path) {
					domain, reason, _ := strings.Cut(detail, "；")
					writeNotWired(w, r, domain, reason)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// pathMatchesPattern 按路径段比较，`{name}` 匹配任意单个非空段。
//
// 路由表里没有通配符 `*` 与正则段；出现时本函数按字面量处理，由
// `verifyRouteTable` 在装配期发现不一致。
func pathMatchesPattern(pattern, path string) bool {
	ps := strings.Split(strings.Trim(pattern, "/"), "/")
	as := strings.Split(strings.Trim(path, "/"), "/")
	if len(ps) != len(as) {
		return false
	}
	for i := range ps {
		if strings.HasPrefix(ps[i], "{") && strings.HasSuffix(ps[i], "}") {
			if as[i] == "" {
				return false
			}
			continue
		}
		if ps[i] != as[i] {
			return false
		}
	}
	return true
}

// captureClaims 把已校验的 claims 注入 context，供各域 handler 的 ClaimsFrom 读取。
//
// 已知债务：`requireAuth` 只验令牌、不写 context，本批文件范围限定在装配层，
// 因此这里**再验一次**。接线后应把注入下沉到 requireAuth 并删除本中间件
// （见包注释「两条已知债务」）。
func captureClaims(m *authz.Manager) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, err := m.Verify(r.Context(), bearerToken(r))
			if err != nil {
				// requireAuth 已放行过同一令牌；走到这里说明两次校验之间状态变了
				// （如刚好被吊销），按未认证处理，绝不放行无 claims 的请求。
				errs.WriteProblem(w, r, err)
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), claimsCtxKey{}, claims)))
		})
	}
}

// claimsCtxKey 是 context 里 claims 的键（未导出空结构体，包外无法伪造）。
type claimsCtxKey struct{}

// claimsFromContext 读取 captureClaims 注入的 claims。
func claimsFromContext(ctx context.Context) (*authz.Claims, bool) {
	c, ok := ctx.Value(claimsCtxKey{}).(*authz.Claims)
	return c, ok
}

// buildHandlers 构造九个域的 handler（billing 除外）。
//
// 每个构造器都是 fail-closed 的：依赖为 nil 会直接报错，因此这里每一步都检查
// 并带上装配上下文；返回的错误会让 `run()` 拒绝启动。
func buildHandlers(db *sql.DB, authMgr *authz.Manager) (*apiHandlers, error) {
	h := &apiHandlers{}
	var err error

	// ── catalog ──
	productRepo, err := adapter.NewCatalogProductRepo(db)
	if err != nil {
		return nil, err
	}
	products, err := catalog.NewProductService(productRepo)
	if err != nil {
		return nil, err
	}
	groupRepo, err := adapter.NewCatalogGroupRepo(db)
	if err != nil {
		return nil, err
	}
	groups, err := catalog.NewGroupService(groupRepo)
	if err != nil {
		return nil, err
	}
	serviceRepo, err := adapter.NewCatalogServiceRepo(db)
	if err != nil {
		return nil, err
	}
	services, err := catalog.NewServiceService(serviceRepo)
	if err != nil {
		return nil, err
	}
	adminProducts, err := adapter.NewCatalogAdminRepo(db)
	if err != nil {
		return nil, err
	}
	// 运行态桥接：catalog 读 provisioning 的 runtime snapshot（跨域经 adapter）。
	provRepo, err := adapter.NewProvisioningRepo(db)
	if err != nil {
		return nil, err
	}
	runtimeBridge, err := adapter.NewServiceRuntimeBridge(provRepo)
	if err != nil {
		return nil, err
	}
	h.catalog, err = catalog.NewHandler(catalog.Deps{
		Products:      products,
		Groups:        groups,
		Services:      services,
		AdminProducts: adminProducts,
		ClaimsFrom:    claimsFromContext,
		Runtime:       runtimeBridge,
	})
	if err != nil {
		return nil, err
	}

	// ── finance ──
	accountRepo, err := adapter.NewFinanceAccountRepo(db)
	if err != nil {
		return nil, err
	}
	accounts, err := finance.NewAccountService(accountRepo)
	if err != nil {
		return nil, err
	}
	ledgerRepo, err := adapter.NewFinanceLedgerQueryRepo(db)
	if err != nil {
		return nil, err
	}
	ledgerQuery, err := finance.NewLedgerQueryService(ledgerRepo)
	if err != nil {
		return nil, err
	}

	// ── finance 写权：退款单 / 资金批次 / 消费映射 ──
	//
	// 这三张表都归 finance。以前没有任何写路径，退款只能整条链路 503；
	// 现在按「退款结算（方案 A′）」需要的依赖接线：
	//
	//	RefundSettlement = RefundService + AccountService + LedgerService + LotService
	//
	// **权益回收仍是报错桩**（`financeUnwiredRevoker`，见文件末尾），因此
	// 退款会在 `RefundService.Create` 的「回收权益」一步失败。这是刻意的
	// fail-closed：回收不了权益就退钱，会留下「钱退了、资源包还在」的套利
	// 窗口（DOMAIN-MODEL R-26 / 红队 N-3）。接上真实的 sms/开通回收能力后
	// 退款才会真正入账。
	financeRefundRepo, err := adapter.NewFinanceRefundRepo(db)
	if err != nil {
		return nil, err
	}
	financeRefundSvc, err := finance.NewRefundService(financeRefundRepo, financeUnwiredRevoker{}, nil)
	if err != nil {
		return nil, err
	}
	financeLotRepo, err := adapter.NewFinanceLotRepo(db)
	if err != nil {
		return nil, err
	}
	financeConsRepo, err := adapter.NewFinanceConsumptionRepo(db)
	if err != nil {
		return nil, err
	}
	ledgerLots, err := finance.NewLotService(financeLotRepo, financeConsRepo, nil)
	if err != nil {
		return nil, err
	}

	pendingRepo, err := adapter.NewFinancePendingRestoreRepo(db)
	if err != nil {
		return nil, err
	}
	stuckSvc, err := finance.NewStuckPaymentService(pendingRepo)
	if err != nil {
		return nil, err
	}
	newCustomerRepo, err := adapter.NewFinanceNewCustomerDailyRepo(db)
	if err != nil {
		return nil, err
	}
	newCustomerSvc, err := finance.NewNewCustomerReportService(newCustomerRepo)
	if err != nil {
		return nil, err
	}
	h.finance, err = finance.NewHandler(finance.HandlerDeps{
		Accounts:     accounts,
		Ledger:       ledgerQuery,
		ClaimsFrom:   claimsFromContext,
		Stuck:        stuckSvc,
		NewCustomers: newCustomerSvc,
	})
	if err != nil {
		return nil, err
	}

	// ── identity ──
	userRepo, err := adapter.NewIdentityUserRepo(db)
	if err != nil {
		return nil, err
	}
	adminRepo, err := adapter.NewIdentityAdminRepo(db)
	if err != nil {
		return nil, err
	}
	passwords, err := identity.NewPasswordVerifier(identity.DefaultPasswordCostConfig())
	if err != nil {
		return nil, err
	}
	revoker := managerSessionRevoker{m: authMgr}
	users, err := identity.NewUserService(userRepo, passwords, revoker)
	if err != nil {
		return nil, err
	}
	admins, err := identity.NewAdminService(adminRepo, passwords, revoker)
	if err != nil {
		return nil, err
	}
	identityProfile, err := adapter.NewIdentityProfileRepo(db)
	if err != nil {
		return nil, err
	}
	// 实名状态机与审核列表读到同一张 identity_users；CAS 写由 userRepo 承担，
	// 审核列表只读投影由 adminOps 承担。二者独立构造，各自 fail-closed。
	verifications, err := identity.NewVerificationService(userRepo)
	if err != nil {
		return nil, err
	}
	adminOps, err := adapter.NewIdentityAdminOpsRepo(db)
	if err != nil {
		return nil, err
	}
	apiKeyRepo, err := adapter.NewIdentityAPIKeyRepo(db)
	if err != nil {
		return nil, err
	}
	h.identity, err = identity.NewHandler(identity.HandlerDeps{
		Users:                 users,
		Admins:                admins,
		Directory:             identityProfile,
		Profiles:              identityProfile,
		UserServices:          adminOps,
		VerificationDirectory: adminOps,
		UserDetails:           adminOps,
		Verifications:         verifications,
		ClaimsFrom:            claimsFromContext,
		Issuer:                authMgr,
		Revoker:               authMgr,
		APIKeys:               apiKeyRepo,
	})
	if err != nil {
		return nil, err
	}

	// ── content ──
	articleRepo, err := adapter.NewContentArticleRepo(db)
	if err != nil {
		return nil, err
	}
	categoryRepo, err := adapter.NewContentCategoryRepo(db)
	if err != nil {
		return nil, err
	}
	articles, err := content.NewArticleService(articleRepo, categoryRepo, time.Now)
	if err != nil {
		return nil, err
	}
	categories, err := content.NewCategoryService(categoryRepo)
	if err != nil {
		return nil, err
	}
	contentAdmin, err := adapter.NewContentAdminRepo(db)
	if err != nil {
		return nil, err
	}
	h.content, err = content.NewHandler(content.HandlerDeps{
		Articles:   articles,
		Categories: categories,
		// 三个能力由 ContentAdminRepo 真实实现（slug 详情 / 管理端列表 / 管理端修改）。
		PublicArticles: contentAdmin,
		AdminArticles:  contentAdmin,
		ArticleUpdates: contentAdmin,
		ClaimsFrom:     claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── notification ──
	// 四个读取/重试能力均由 NotificationAdminRepo 真实实现，路由不再被网关拦截。
	notificationAdmin, err := adapter.NewNotificationAdminRepo(db)
	if err != nil {
		return nil, err
	}
	h.notification, err = notification.NewHandler(notification.HandlerDeps{
		Templates:   notificationAdmin,
		Deliveries:  notificationAdmin,
		Retrier:     notificationAdmin,
		NoticeReads: notificationAdmin,
		ClaimsFrom:  claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── ticket ──
	ticketRepo, err := adapter.NewTicketRepo(db)
	if err != nil {
		return nil, err
	}
	tickets, err := ticket.New(ticketRepo, time.Now)
	if err != nil {
		return nil, err
	}
	h.ticket, err = ticket.NewHandler(ticket.HandlerDeps{
		Service: tickets,
		// Reader 的四个方法全部转发到真实仓储（详情 + 两端列表 + 会话流）。
		Reader:     ticketReader{repo: ticketRepo},
		ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── serviceconsole ──
	menuRepo, err := adapter.NewServiceconsoleMenuRepo(db)
	if err != nil {
		return nil, err
	}
	menus, err := serviceconsole.NewMenuService(menuRepo)
	if err != nil {
		return nil, err
	}
	customerTypes, err := adapter.NewServiceconsoleCustomerType(db)
	if err != nil {
		return nil, err
	}
	h.serviceconsole, err = serviceconsole.NewHandler(serviceconsole.HandlerDeps{
		Menus: menus,
		// 分群解析由 ServiceconsoleCustomerType 直接读 identity_users 实现。
		CustomerTypes: customerTypes,
		ClaimsFrom:    claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── upstream ──
	supplierRepo, err := adapter.NewUpstreamSupplierRepo(db)
	if err != nil {
		return nil, err
	}
	suppliers, err := upstream.NewSupplierService(supplierRepo)
	if err != nil {
		return nil, err
	}
	bindingRepo, err := adapter.NewUpstreamBindingRepo(db)
	if err != nil {
		return nil, err
	}
	bindings, err := upstream.NewBindingService(bindingRepo, supplierRepo)
	if err != nil {
		return nil, err
	}
	h.upstream, err = upstream.NewHandler(upstream.Deps{
		Suppliers:      suppliers,
		SupplierWriter: supplierRepo,
		Bindings:       bindings,
		ClaimsFrom:     claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── billing ──
	//
	// 本域最后接线：它的服务构造器原本要求具体类型，已改为接口
	// （见 internal/billing/{activate,refund_workflow}.go）。
	billingOrders, err := adapter.NewBillingOrderRepo(db)
	if err != nil {
		return nil, err
	}
	billingInvoices, err := adapter.NewBillingInvoiceRepo(db)
	if err != nil {
		return nil, err
	}
	billingWorkflow, err := adapter.NewBillingRefundWorkflowRepo(db)
	if err != nil {
		return nil, err
	}
	billingAuditor, err := adapter.NewSlogAuditor(slog.Default())
	if err != nil {
		return nil, err
	}
	// **账单锁：单实例用内存实现**。
	//
	// 内存锁只在单进程内串行化同一张账单的并发支付。多实例部署必须换成
	// RedisBillingLock（cmd/adapter/billing_lock.go 已实现），否则两台机器
	// 会同时给同一张账单扣款。当前 main.go 尚未创建 Redis 客户端，
	// 这个切换留到引入 Redis 客户端时一并做（见 docs/AUDIT-DEBT.md）。
	billingLocks := adapter.NewMemoryBillingLock()
	// 台账仓储与 LedgerService：余额变动**必须**写台账，
	// 否则「钱动了、流水没动」，对账时无法追溯。
	ledgerRepoForWrite, err := adapter.NewFinanceLedgerRepo(db)
	if err != nil {
		return nil, err
	}
	ledgerSvc, err := finance.NewLedgerService(ledgerRepoForWrite, nil)
	if err != nil {
		return nil, err
	}
	// 出账批次记录器：余额扣款与回补都要扣/建批次并写消费映射（FIN-LOT-1）。
	//
	// strict=false：迁移存量账户存在「余额有、批次不足」的历史虚高消费，
	// strict 会让所有这类用户无法扣款。不足部分由 Allocate 的 strict=false
	// 语义显式登记为差异（不伪造批次），由对账的 lots_vs_account 暴露。
	debitLots, err := finance.NewDebitLotRecorder(ledgerLots, false)
	if err != nil {
		return nil, err
	}
	billingBalance, err := adapter.NewBalanceBridge(accounts, ledgerSvc, debitLots)
	if err != nil {
		return nil, err
	}

	billingOrderSvc, err := billing.NewOrderService(billingOrders)
	if err != nil {
		return nil, err
	}
	billingInvoiceSvc, err := billing.NewInvoiceService(billingInvoices)
	if err != nil {
		return nil, err
	}
	// 事务执行器先构造：余额支付必须把「扣余额 + 标账单已付」放进同一个事务
	// （BE-PAY-1 / FIN-TX-1）。`billingTxRunner` 把 *sql.Tx 挂到 ctx，
	// finance 适配器与 billing 适配器才能看到同一个连接与同一把行锁。
	billingTxRunner, err := adapter.NewBillingTxRunner(db)
	if err != nil {
		return nil, err
	}
	billingPaySvc, err := billing.NewInvoicePaymentService(
		billingInvoices, billingBalance, billingInvoices, billingLocks, billingAuditor, billingTxRunner)
	if err != nil {
		return nil, err
	}
	// 退款路径：账单侧与资金侧在同一事务内完成（方案 A′）。
	//
	// `RefundSettlementAdapter` 负责账单行锁、状态复核与 CAS 推进，
	// 资金侧（退款单 + 余额 + 台账 + 批次）委托 finance 的
	// `RefundSettlement`。事务由 `billingTxRunner` 开启：它把 `*sql.Tx`
	// 挂到 ctx，两侧适配器经 `billingConn` 取到同一连接。
	refundSettlement, err := finance.NewRefundSettlement(
		financeRefundSvc, accounts, ledgerSvc, ledgerLots)
	if err != nil {
		return nil, err
	}
	billingRefundRepo, err := adapter.NewRefundSettlementAdapter(db, refundSettlement, billingTxRunner)
	if err != nil {
		return nil, err
	}

	// **billing 侧的权益回收同样是报错桩**（`billingUnwiredRevoker`）。
	//
	// 它与 finance 侧的 `financeUnwiredRevoker` 是同一道闸的两端：
	// billing 在锁内先调 revoker，成功后才走到 `InsertRefund`；finance 的
	// `RefundSettlement.Settle` 内部还会再调一次 finance 的 revoker。
	// 两边都未接线，因此退款请求会在最前面拿到明确的 409
	// `BIL_REFUND_REQUIRES_ENTITLEMENT`（而不是 500）。
	billingRefundSvc, err := billing.NewRefundService(
		billingRefundRepo, billingUnwiredRevoker{}, billingAuditor, billingLocks)
	if err != nil {
		return nil, err
	}
	billingRefundFlow, err := billing.NewRefundWorkflow(billingWorkflow, billingRefundSvc)
	if err != nil {
		return nil, err
	}
	h.billing, err = billing.NewHandler(billing.Deps{
		Orders:     billingOrderSvc,
		Invoices:   billingInvoiceSvc,
		Payments:   billingPaySvc,
		Refunds:    billingRefundFlow,
		ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── 支付回调 ──────────────────────────────────────────────────────
	//
	// 验签器是**显式拒绝桩**（见 adapter.UnconfiguredCallbackVerifier 的注释）：
	// 真实网关公钥与签名算法未接入前，接受任何回调等于允许伪造「已付款」。
	// 接上真实验签器后只换构造参数，handler 与路由不用动。
	billingCallbackRepo, err := adapter.NewBillingCallbackRepo(db)
	if err != nil {
		return nil, err
	}
	billingCallbackSvc, err := billing.NewCallbackService(
		billingCallbackRepo, adapter.UnconfiguredCallbackVerifier{})
	if err != nil {
		return nil, err
	}
	h.callback, err = billing.NewCallbackHandler(billing.CallbackDeps{Callbacks: billingCallbackSvc})
	if err != nil {
		return nil, err
	}

	// ── 实名认证 ──────────────────────────────────────────────────────
	verificationSessions, err := adapter.NewIdentityVerificationSessionRepo(db)
	if err != nil {
		return nil, err
	}
	verificationFees, err := adapter.NewIdentityVerificationFeeRepo(db)
	if err != nil {
		return nil, err
	}
	// charges 传 nil：收费走 billing 建账单 + finance 扣余额，属资金链路，
	// 尚未接线。服务层在「配置要收费但无收费能力」时**拒绝**而不是免费放行
	// （见 verification_service.go 的 fail-closed 注释）。
	verificationFlow, err := identity.NewVerificationFlowService(
		verificationSessions, userRepo, nil, verificationFees)
	if err != nil {
		return nil, err
	}
	h.verification, err = identity.NewVerificationHandler(identity.VerificationHandlerDeps{
		Flow:       verificationFlow,
		ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── 客户端消息中心（公告/站内信/帮助文章）─────────────────────────
	noticeRepo, err := adapter.NewNotificationNoticeRepo(db)
	if err != nil {
		return nil, err
	}
	h.notice, err = notification.NewNoticeHandler(notification.NoticeHandlerDeps{
		Inbox: noticeRepo, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── 管理端计费补全 ────────────────────────────────────────────────
	billingAdminRepo, err := adapter.NewBillingAdminExtraRepo(db, billingTxRunner)
	if err != nil {
		return nil, err
	}
	billingAdminInvRepo, err := adapter.NewBillingAdminInvoiceExtraRepo(db, billingTxRunner)
	if err != nil {
		return nil, err
	}
	userBriefs, err := adapter.NewIdentityUserBriefRepo(db)
	if err != nil {
		return nil, err
	}
	adminOrders, err := billing.NewAdminOrderQueryService(billingAdminRepo, userBriefs)
	if err != nil {
		return nil, err
	}
	adminInvoices, err := billing.NewAdminInvoiceQueryService(billingAdminInvRepo, userBriefs)
	if err != nil {
		return nil, err
	}
	// 退款/冲抵用**已有的服务**（InvoiceService 满足 InvoiceLookup，
	// OrderService 满足 OrderLookup）；新 admin repo 只负责管理端列表查询。
	adminRefunds, err := billing.NewAdminRefundService(
		billingInvoiceSvc, billingOrderSvc, billingRefundSvc, billingAuditor)
	if err != nil {
		return nil, err
	}
	adminReversals, err := billing.NewAdminReversalService(
		billingInvoiceSvc, billingAdminInvRepo, billingAuditor)
	if err != nil {
		return nil, err
	}
	adminClearance, err := billing.NewAdminRefundRequirementService(
		billingInvoiceSvc, billingAdminInvRepo, billingAuditor)
	if err != nil {
		return nil, err
	}
	h.billingAdmin, err = billing.NewAdminExtraHandler(billing.AdminExtraDeps{
		Orders: adminOrders, Invoices: adminInvoices, Refunds: adminRefunds,
		Reversals: adminReversals, Clearance: adminClearance,
		ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── 管理端财务补全 ────────────────────────────────────────────────
	financeAdminRepo, err := adapter.NewFinanceAdminExtraRepo(db)
	if err != nil {
		return nil, err
	}
	diffSvc, err := finance.NewDiffAdminService(financeAdminRepo)
	if err != nil {
		return nil, err
	}
	ackSvc, err := finance.NewAckAdminService(financeAdminRepo)
	if err != nil {
		return nil, err
	}
	reportSvc, err := finance.NewReportService(financeAdminRepo)
	if err != nil {
		return nil, err
	}
	// 差异处理复用既有的 ReconciliationService（FinanceDiffRepo 实现 DiffRepository）；
	// 不要在 admin_extra 里再写一套「改差异状态」的 SQL。
	financeDiffRepo, err := adapter.NewFinanceDiffRepo(db)
	if err != nil {
		return nil, err
	}
	reconciliationSvc, err := finance.NewReconciliationService(financeDiffRepo, nil)
	if err != nil {
		return nil, err
	}
	h.financeAdmin, err = finance.NewAdminExtraHandler(finance.AdminExtraDeps{
		Diffs: diffSvc, DiffResolve: reconciliationSvc, Acks: ackSvc,
		Reports: reportSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}


	// ── 管理端目录/内容补全 ──────────────────────────────────────────
	catalogExtraRepo, err := adapter.NewCatalogAdminExtraRepo(db)
	if err != nil {
		return nil, err
	}
	h.catalogExtra, err = catalog.NewAdminExtraHandler(catalog.AdminExtraDeps{
		Groups: catalogExtraRepo, Types: catalogExtraRepo, Releases: catalogExtraRepo,
		Products: catalogExtraRepo, SiteGroups: catalogExtraRepo,
		ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}
	contentExtraRepo, err := adapter.NewContentAdminExtraRepo(db)
	if err != nil {
		return nil, err
	}
	h.contentExtra, err = content.NewAdminExtraHandler(content.AdminExtraDeps{
		Articles: articles, Media: contentExtraRepo,
		Categories: contentExtraRepo, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	return h, nil
}

// probeCovered 在一个一次性 router 上注册全部 handler，收集「handler 实际覆盖的
// 方法 + 路径」。
//
// 用它而不是手写清单：清单会随域 handler 演进而漂移，walk 结果不会。
func probeCovered(h *apiHandlers) map[string]bool {
	probe := chi.NewRouter()
	h.catalog.MountSite(probe)
	h.content.MountSite(probe)
	h.identity.MountPublic(probe)
	h.finance.MountClient(probe)
	h.catalog.MountClient(probe)
	h.identity.MountClient(probe)
	h.notification.MountClient(probe)
	h.ticket.MountClient(probe)
	h.serviceconsole.MountClient(probe)
	h.finance.MountAdmin(probe)
	h.catalog.MountAdmin(probe)
	h.identity.MountAdmin(probe)
	h.content.MountAdmin(probe)
	h.notification.MountAdmin(probe)
	h.ticket.MountAdmin(probe)
	h.serviceconsole.MountAdmin(probe)
	h.upstream.MountAdmin(probe)
	h.billing.MountClient(probe)
	if h.callback != nil {
		h.callback.MountWebhook(probe)
	}
	if h.verification != nil {
		h.verification.MountClient(probe)
	}
	if h.notice != nil {
		h.notice.MountClientNotice(probe)
	}
	h.billing.MountAdmin(probe)
	if h.billingAdmin != nil {
		h.billingAdmin.MountAdminExtra(probe)
	}
	if h.financeAdmin != nil {
		h.financeAdmin.MountAdmin(probe)
	}
	if h.catalogExtra != nil {
		h.catalogExtra.MountAdminExtra(probe)
		h.catalogExtra.MountSiteExtra(probe)
	}
	if h.contentExtra != nil {
		h.contentExtra.MountAdminExtra(probe)
		h.contentExtra.MountSiteExtra(probe)
	}

	covered := make(map[string]bool, len(apiRoutes))
	if err := chi.Walk(probe, func(method, route string, _ http.Handler,
		_ ...func(http.Handler) http.Handler) error {
		covered[method+" "+route] = true
		return nil
	}); err != nil {
		panic("路由探测失败: " + err.Error())
	}
	return covered
}

// verifyRouteTable 双向核对「注册的路由」与「apiRoutes 表」。
//
// 任何一侧多出条目都说明装配层与域 `Mount*` 漂移：多注册的路由没有测试覆盖，
// 少注册的路由会让 401 / 503 语义失效。两者都会让调用方看到错误的状态码，
// 因此按装配错误处理（panic），与 chi 对重复路由的 panic 保持一致。
func verifyRouteTable(api chi.Router) {
	registered := make(map[string]bool, len(apiRoutes))
	if err := chi.Walk(api, func(method, route string, _ http.Handler,
		_ ...func(http.Handler) http.Handler) error {
		registered[method+" "+route] = true
		return nil
	}); err != nil {
		panic("路由自检失败: " + err.Error())
	}

	declared := make(map[string]bool, len(apiRoutes))
	for _, rt := range apiRoutes {
		declared[rt.key()] = true
	}
	for key := range registered {
		if !declared[key] {
			panic("路由自检失败：已注册但不在 apiRoutes 表中: " + key)
		}
	}
	for key := range declared {
		if !registered[key] {
			panic("路由自检失败：apiRoutes 表中的路由未注册: " + key)
		}
	}
}

// countRoutes 汇总接线状态，供启动日志核对（wired / gated / 未注册兜底）。
//
// unregistered 是「表中有、handler 没注册」的条数：billing 接线后应为 0，
// 非 0 说明有域漏挂 Mount*，由 registerLeftovers 兜成 503 但必须从日志看出。
func countRoutes(covered map[string]bool) (wired, gated, unregistered int) {
	for _, rt := range apiRoutes {
		switch {
		case !covered[rt.key()]:
			unregistered++
		case rt.wired:
			wired++
		default:
			gated++
		}
	}
	return wired, gated, unregistered
}

// writeNotWired 写 503 problem+json（统一的装配缺口响应）。
//
// 不走 errs.WriteProblem：后者的码表里没有 503，会把状态码归一成 500。
// 装配缺口不是瞬时过载：不缓存、不给 Retry-After（重试只会放大无效流量）。
func writeNotWired(w http.ResponseWriter, r *http.Request, domain, reason string) {
	var detail string
	if reason == "" {
		detail = notWiredDetail + "（" + domain + " 域）；仓储适配器尚未实现，接线后由域 handler 接管"
	} else {
		detail = notWiredDetail + "（" + reason + "）；接线后由域 handler 接管"
	}
	p := errs.Problem{
		Type:      errs.ProblemTypeBase + "/plt-service-unavailable",
		Title:     "服务暂不可用",
		Status:    http.StatusServiceUnavailable,
		Detail:    detail,
		Instance:  r.URL.Path,
		Code:      codeNotWired,
		RequestID: errs.RequestIDFromContext(r.Context()),
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(http.StatusServiceUnavailable)
	if err := json.NewEncoder(w).Encode(p); err != nil {
		// 响应头已发出，无法改状态码，只能记日志。
		slog.ErrorContext(r.Context(), "write not-wired problem body failed",
			slog.String("error", err.Error()))
	}
}

// notWiredHandler 返回「该域仓储未接线」的处理器。
//
// 一律 503：整个域都还没有数据面，声称子路径「不存在」(404) 或
// 「不支持该方法」(405) 会误导调用方去改请求。
func notWiredHandler(domain string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeNotWired(w, r, domain, "")
	}
}

// ── 缺依赖的错误桩 ──────────────────────────────────────────────────────
//
// 以下桩只为满足各域 `NewHandler` 的 fail-closed 构造，**返回错误而不是空数据**：
// 让调用方与服务端日志都能立刻看出是「能力没接上」而不是「没有数据」。
//
// 两类桩的处境不同，注释不要一概而论：
//   - **权益回收桩**（`financeUnwiredRevoker` / `billingUnwiredRevoker`）：
//     **会被调用**——每次退款都先走它，失败即整笔拒绝（409）。这是刻意的
//     fail-closed 闸门，不是死代码，也不由 `unwiredGate` 拦截；
//   - 其余桩（若有）对应的路由若被标 `wired=false` 才由网关拦成 503；
//     当前 60 条全部 `wired=true`，故这条路径平时不触发（见 unwiredGate 注释）。

// managerSessionRevoker 把 authz.Manager 的主体级吊销适配成 identity.SessionRevoker。
//
// 用 `RevokeAllForSubject` 而不是 `RevokeAllSessions`：后者多要一个当前 claims，
// 而服务层在「禁用 / 改密」时只掌握主体，不掌握调用方令牌。
type managerSessionRevoker struct{ m *authz.Manager }

func (r managerSessionRevoker) RevokeAllSessions(ctx context.Context, principal, subject string) error {
	return r.m.RevokeAllForSubject(ctx, principal, subject)
}

// ticketReader 把工单的只读能力转发给仓储适配器。
//
// 四个方法全部落到 `adapter.TicketRepo` 的真实 SQL（sqlc 生成的列表/会话查询），
// 没有错误桩：路由表里 ticket 域的条目一律 `wired=true`，一旦桩被调用就会
// 以 500 的形式把装配缺口伪装成服务端 bug。
type ticketReader struct{ repo *adapter.TicketRepo }

func (t ticketReader) GetTicket(ctx context.Context, id uint64) (*ticket.Ticket, error) {
	return t.repo.GetTicket(ctx, id)
}

func (t ticketReader) ListTicketsByUser(
	ctx context.Context, userID uint64, q ticket.ListQuery,
) ([]ticket.Ticket, int64, error) {
	return t.repo.ListTicketsByUser(ctx, userID, q)
}

func (t ticketReader) ListTicketsForAdmin(
	ctx context.Context, q ticket.ListQuery,
) ([]ticket.Ticket, int64, error) {
	return t.repo.ListTicketsForAdmin(ctx, q)
}

func (t ticketReader) ListReplies(ctx context.Context, ticketID uint64) ([]ticket.Reply, error) {
	return t.repo.ListReplies(ctx, ticketID)
}

// 编译期断言：桩必须真的满足各域声明的能力接口（否则 NewHandler 会拒绝构造）。
var (
	_ finance.LedgerQueryReader  = (*finance.LedgerQueryService)(nil)
	_ identity.SessionRevoker    = managerSessionRevoker{}
	_ ticket.Reader              = ticketReader{}
	_ upstream.SupplierWriter    = (*adapter.UpstreamSupplierRepo)(nil)
	_ finance.EntitlementRevoker = financeUnwiredRevoker{}
	_ billing.EntitlementRevoker = billingUnwiredRevoker{}
)

// errEntitlementRevokeUnwired 是权益回收未接线的统一原因。
//
// 说明只写一次：两个桩、两侧错误链、以及日志都引用它，避免措辞漂移。
const errEntitlementRevokeUnwired = "权益回收能力尚未接线（退款已拒绝：回收不了权益就退钱会留下「钱退了、资源包还在」的套利窗口）"

// financeUnwiredRevoker 是 finance 域「退款前回收权益」的**报错桩**。
//
// `finance.NewRefundService` 要求非 nil 的 `EntitlementRevoker`（fail-closed），
// 而真实的回收实现（撤销短信资源包、下线已开通服务）尚不存在。
// 用桩而不是 nil：让装配能通过，同时把「退款不可用」这件事推迟到**真正发起
// 退款时**以明确业务错误暴露，而不是启动失败或静默成功。
//
// **调用即失败**：`RefundService.Create` 在写退款单之前先调本桩，
// 因此**退款不会入账、余额不会变、账单状态不会变**——整条链路在第一步就
// 被拒绝。返回业务错误码（而非普通 error）是为了让 HTTP 层渲染成 409
// `BIL_REFUND_REQUIRES_ENTITLEMENT` 而不是 500 `PLT_INTERNAL`：
// 这不是服务端 bug，是「该能力还没接上」。
type financeUnwiredRevoker struct{}

func (financeUnwiredRevoker) RevokeForInvoice(_ context.Context, invoiceID uint64, _ string) error {
	return errs.New(errs.CodeBILRefundRequiresEntitlement,
		"退款被拒绝：账单 "+strconv.FormatUint(invoiceID, 10)+" 的权益回收未接线").
		WithCause(errors.New(errEntitlementRevokeUnwired))
}

// billingUnwiredRevoker 是 billing 域「退款前回收权益」的**报错桩**。
//
// 与 `financeUnwiredRevoker` 是同一道闸的两端：billing 在账单级锁内先调用
// 本桩，失败即整笔拒绝，绝不会走到 `InsertRefund`（也就不会碰
// finance_refunds / 余额 / 台账）。`billing.RefundService.Create` 会把
// 普通 error 归一为 `BIL_REFUND_REQUIRES_ENTITLEMENT`（409），
// 这里直接给业务错误是为了让 detail 说清「未接线」而非泛泛的「回收失败」。
type billingUnwiredRevoker struct{}

func (billingUnwiredRevoker) RevokeForInvoice(_ context.Context, invoiceID uint64, _ string) error {
	return errs.New(errs.CodeBILRefundRequiresEntitlement,
		"退款被拒绝：账单 "+strconv.FormatUint(invoiceID, 10)+" 的权益回收未接线").
		WithCause(errors.New(errEntitlementRevokeUnwired))
}
