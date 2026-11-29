// 本文件是 `/api/v1` 业务路由的装配层（P3 逐域接入）。
//
// 职责边界：只做「路径 → 鉴权中间件 → 域 handler」的绑定，不含业务逻辑。
// 路径清单与 `internal/<domain>/http.go` 的 `Mount*` 逐条对应，
// `verifyRouteTable` 在装配完成后用 `chi.Walk` 双向核对，漂移即启动失败。
//
// # 接线状态
//
// 所有挂载路由均为 `wired=true`（`unwiredSet` 恒为空、`unwiredGate` 恒直通），
// 但 `wired=true` 只描述**依赖链齐备**，不代表 handler 能办成事：真空壳与
// 半空壳清单见 `docs/planning/migration-check-report-2026-11-28.md` 第四章。
//
// 路由条数**不写死在本注释里**（历史上写死「60 条」已多次与实跑漂移）：
// 离线核对以 `go run ./cmd/spectest` 的实测输出为准，装配期由
// `verifyRouteTable` 用 `chi.Walk` 与 `apiRoutes` 双向比对，不一致即启动失败。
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
// **机制保留**：当前已无路由依赖缺失，所以上面这条路径平时不触发；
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
	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/catalog"
	"caiwu/reconstruction/internal/content"
	"caiwu/reconstruction/internal/finance"
	"caiwu/reconstruction/internal/identity"
	"caiwu/reconstruction/internal/notification"
	platformalerts "caiwu/reconstruction/internal/platform/alerts"
	"caiwu/reconstruction/internal/platform/archive"
	"caiwu/reconstruction/internal/platform/audit"
	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/background"
	"caiwu/reconstruction/internal/platform/config"
	"caiwu/reconstruction/internal/platform/dashboard"
	"caiwu/reconstruction/internal/platform/dashboardview"
	platformdb "caiwu/reconstruction/internal/platform/database"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/logcleanup"
	"caiwu/reconstruction/internal/platform/logquery"
	"caiwu/reconstruction/internal/platform/mediafiles"
	"caiwu/reconstruction/internal/platform/menuprofiles"
	platformperm "caiwu/reconstruction/internal/platform/permissions"
	"caiwu/reconstruction/internal/platform/plugincall"
	"caiwu/reconstruction/internal/platform/ratelimit"
	platformschedule "caiwu/reconstruction/internal/platform/schedule"
	platformqueue "caiwu/reconstruction/internal/platform/schedulequeue"
	platformsettings "caiwu/reconstruction/internal/platform/settings"
	"caiwu/reconstruction/internal/plugin"
	"caiwu/reconstruction/internal/referral"
	"caiwu/reconstruction/internal/serviceconsole"
	svcs "caiwu/reconstruction/internal/services"
	"caiwu/reconstruction/internal/sms"
	"caiwu/reconstruction/internal/ticket"
	"caiwu/reconstruction/internal/upstream"
	"caiwu/reconstruction/internal/vnc"
	"caiwu/reconstruction/internal/webhooks"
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
	// authOpen 是**开放 API**（第三方集成商）：HMAC 签名鉴权，不是 JWT。
	//
	// 刻意不复用 authClient：两者主体不同（会话用户 vs 密钥归属用户）、
	// 令牌形态不同（Bearer vs 签名头）、失败语义也不同（401 重新登录 vs
	// 401 校准签名）。混用会让鉴权边界测试无法区分「端挂错」与「签名头缺失」。
	authOpen = "open"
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
	// 媒体文件读取（公开）：url 是站内相对路径时由本路由提供内容。
	// wired 恒为 true——handle 内部对不存在的文件返回 404，未配置
	// MEDIA_ROOT 时也不挂路由（见 buildMediaStatic 的说明）。
	{http.MethodGet, "/media/*", authPublic, "content", true, ""},
	{http.MethodGet, "/site/products", authPublic, "catalog", true, ""},
	{http.MethodGet, "/site/products/{id}", authPublic, "catalog", true, ""},
	{http.MethodGet, "/site/product_groups", authPublic, "catalog", true, ""},
	{http.MethodGet, "/site/product_types", authPublic, "catalog", true, ""},
	{http.MethodGet, "/site/product_groups/{id}/children", authPublic, "catalog", true, ""},
	{http.MethodGet, "/site/product_groups/{id}/products", authPublic, "catalog", true, ""},
	{http.MethodGet, "/site/products/{id}/stock", authPublic, "content", true, ""},
	{http.MethodPost, "/site/products/{id}/quotes", authPublic, "content", true, ""},
	{http.MethodGet, "/site/sms_packages", authPublic, "content", true, ""},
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
	{http.MethodGet, "/admin/catalog/products/summary", authAdmin, "catalog", true, ""},
	{http.MethodGet, "/admin/product_groups", authAdmin, "catalog", true, ""},
	{http.MethodGet, "/admin/marketing_groups", authAdmin, "catalog", true, ""},
	{http.MethodPost, "/admin/marketing_groups", authAdmin, "catalog", true, ""},
	{http.MethodGet, "/admin/product_types", authAdmin, "catalog", true, ""},
	{http.MethodGet, "/admin/product_releases", authAdmin, "catalog", true, ""},
	{http.MethodGet, "/admin/catalog/products/{id}", authAdmin, "catalog", true, ""},
	{http.MethodGet, "/admin/content/categories", authAdmin, "content", true, ""},
	{http.MethodGet, "/admin/content/articles/{id}", authAdmin, "content", true, ""},
	{http.MethodGet, "/admin/media_files", authAdmin, "content", true, ""},
	{http.MethodPost, "/admin/media_files", authAdmin, "content", true, ""},
	// 管理端商品 CRUD / 属性 Schema / 控制台模板
	{http.MethodPost, "/admin/catalog/products", authAdmin, "catalog", true, ""},
	{http.MethodPatch, "/admin/catalog/products/{id}", authAdmin, "catalog", true, ""},
	{http.MethodDelete, "/admin/catalog/products/{id}", authAdmin, "catalog", true, ""},
	{http.MethodPost, "/admin/catalog/products/{id}/restore", authAdmin, "catalog", true, ""},
	{http.MethodGet, "/admin/catalog/attribute_schemas", authAdmin, "catalog", true, ""},
	{http.MethodPost, "/admin/catalog/attribute_schemas", authAdmin, "catalog", true, ""},
	{http.MethodGet, "/admin/catalog/console_templates", authAdmin, "catalog", true, ""},
	{http.MethodPost, "/admin/catalog/console_templates", authAdmin, "catalog", true, ""},
	// 管理端员工管理（6 条，含超管保护）
	{http.MethodGet, "/admin/staff", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/staff", authAdmin, "identity", true, ""},
	{http.MethodPatch, "/admin/staff/{id}", authAdmin, "identity", true, ""},
	{http.MethodDelete, "/admin/staff/{id}", authAdmin, "identity", true, ""},
	{http.MethodPut, "/admin/staff/{id}/status", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/staff/{id}/password_resets", authAdmin, "identity", true, ""},
	// 管理端双因素 + 代登录兑换
	{http.MethodPost, "/admin/auth/login/mfa", authPublic, "identity", true, ""},
	{http.MethodPost, "/admin/auth/login_as/exchange", authPublic, "identity", true, ""},
	{http.MethodPost, "/admin/auth/mfa/setup", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/auth/mfa/enable", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/auth/mfa/disable", authAdmin, "identity", true, ""},
	// 管理端自助会话：刷新页面重建权限、主动登出（只校验 admin 令牌）
	{http.MethodGet, "/admin/auth/me", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/auth/logout", authAdmin, "identity", true, ""},

	// ── finance ─────────────────────────────────────────────────────────
	{http.MethodGet, "/client/finance/balance", authClient, "finance", true, ""},
	{http.MethodGet, "/client/finance/ledger", authClient, "finance", true, ""},
	{http.MethodGet, "/client/finance/services/{serviceId}/ledger", authClient, "finance", true, ""},
	{http.MethodGet, "/admin/finance/ledger", authAdmin, "finance", true, ""},
	{http.MethodGet, "/admin/finance/stuck_payments", authAdmin, "finance", true, ""},
	{http.MethodGet, "/admin/finance/reports/new_customer_daily", authAdmin, "finance", true, ""},
	// 财务写路径：重放在无回补记录时拒绝，调账到「参数校验 + 501」（见 BLOCKED）。
	{http.MethodPost, "/admin/finance/stuck_payments/{id}/replay", authAdmin, "finance", true, ""},
	{http.MethodPost, "/admin/finance/accounts/{id}/manual_adjustments", authAdmin, "finance", true, ""},
	// 推荐提现：列表只读 + 打款确认（不动余额）。
	{http.MethodGet, "/admin/referral_withdrawals", authAdmin, "finance", true, ""},
	{http.MethodPost, "/admin/referral_withdrawals/{id}/payment_confirmations", authAdmin, "finance", true, ""},
	{http.MethodPost, "/admin/referral_withdrawals/{id}/approve", authAdmin, "finance", true, ""},
	{http.MethodPost, "/admin/referral_withdrawals/{id}/reject", authAdmin, "finance", true, ""},
	{http.MethodPost, "/admin/referral_withdrawals/{id}/payment_failures", authAdmin, "finance", true, ""},

	// ── referral（只读；overview 与 POST withdrawals 待补 referral_accounts 表）──
	{http.MethodGet, "/client/referral/rewards", authClient, "referral", true, ""},
	{http.MethodGet, "/client/referral/ledger_entries", authClient, "referral", true, ""},
	{http.MethodGet, "/client/referral/overview", authClient, "referral", true, ""},
	{http.MethodGet, "/client/referral/withdrawals", authClient, "referral", true, ""},
	{http.MethodPost, "/client/referral/withdrawals", authClient, "referral", true, ""},
	{http.MethodGet, "/admin/referral/overview", authAdmin, "referral", true, ""},

	// ── billing（退款链路已接线；权益回收是报错桩，见文件头）──────────────
	{http.MethodGet, "/client/billing/orders", authClient, "billing", true, ""},
	{http.MethodGet, "/client/billing/orders/{id}", authClient, "billing", true, ""},
	{http.MethodPost, "/client/billing/orders/{id}/cancel", authClient, "billing", true, ""},
	{http.MethodGet, "/client/billing/invoices", authClient, "billing", true, ""},
	{http.MethodGet, "/client/billing/invoices/{id}", authClient, "billing", true, ""},
	{http.MethodPost, "/client/billing/invoices/{id}/pay/balance", authClient, "billing", true, ""},
	{http.MethodGet, "/admin/billing/invoices/requiring_refund", authAdmin, "billing", true, ""},
	{http.MethodDelete, "/admin/billing/invoices/{id}/refund_requirement", authAdmin, "billing", true, ""},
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
	{http.MethodPost, "/client/webhooks/verification", authPublic, "notification", true, ""},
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
	// 密钥写路径。依赖 `HandlerDeps.APIKeyAdmin`（仓储 + 加密器）：
	// 缺 APP_KEY 时 Handler 不挂这四条（chi 404），而不是 500——
	// 与读路径的降级粒度不同，见 apikey.go 文件头。
	{http.MethodPost, "/client/api_keys", authClient, "identity", true, ""},
	{http.MethodPatch, "/client/api_keys/{id}", authClient, "identity", true, ""},
	{http.MethodDelete, "/client/api_keys/{id}", authClient, "identity", true, ""},
	{http.MethodGet, "/client/api_keys/{id}/call_logs", authClient, "identity", true, ""},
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
	{http.MethodGet, "/admin/identity/verifications/summary", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/identity/verifications/{id}/approve", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/identity/verifications/{id}/reject", authAdmin, "identity", true, ""},

	// ── content ─────────────────────────────────────────────────────────
	{http.MethodGet, "/site/articles", authPublic, "content", true, ""},
	{http.MethodGet, "/site/articles/{slug}", authPublic, "content", true, ""},
	{http.MethodGet, "/site/article_categories", authPublic, "content", true, ""},
	{http.MethodGet, "/admin/content/articles", authAdmin, "content", true, ""},
	{http.MethodGet, "/admin/content/summary", authAdmin, "content", true, ""},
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
	{http.MethodGet, "/client/notifications/feed", authClient, "notification", true, ""},
	{http.MethodPut, "/client/notifications/{id}/read_state", authClient, "notification", true, ""},
	{http.MethodGet, "/client/notifications/unread_count", authClient, "notification", true, ""},
	{http.MethodGet, "/client/help_articles", authClient, "content", true, ""},

	// ── identity：认证剩余端点 ────────────────────────────────────────
	// 公开端 7 条（刷新、验证码登录、注册、重置密码、发码 x2、验证码配置）
	{http.MethodPost, "/client/auth/token/refresh", authPublic, "identity", true, ""},
	{http.MethodPost, "/client/auth/login/code", authPublic, "identity", true, ""},
	{http.MethodPost, "/client/auth/register", authPublic, "identity", true, ""},
	{http.MethodPost, "/client/auth/password/reset", authPublic, "identity", true, ""},
	{http.MethodPost, "/client/auth/codes/sms", authPublic, "identity", true, ""},
	{http.MethodPost, "/client/auth/codes/email", authPublic, "identity", true, ""},
	{http.MethodGet, "/client/auth/captcha/config", authPublic, "identity", true, ""},
	// 会员端 6 条
	{http.MethodPatch, "/client/auth/me/phone", authClient, "identity", true, ""},
	{http.MethodPatch, "/client/auth/me/email", authClient, "identity", true, ""},
	{http.MethodGet, "/client/auth/me/notification_preferences", authClient, "identity", true, ""},
	{http.MethodPatch, "/client/auth/me/notification_preferences", authClient, "identity", true, ""},
	{http.MethodGet, "/client/auth/me/alipay_account", authClient, "identity", true, ""},
	{http.MethodPatch, "/client/auth/me/alipay_account", authClient, "identity", true, ""},

	// ── ticket ──────────────────────────────────────────────────────────
	// 写用例（Create / Reply / Close / Assign / Transition）走 Repository，
	// 读用例（详情 / 两端列表 / 会话流）走 Reader → adapter.TicketRepo 的 sqlc 查询，
	// 两侧均已接线，因此全部条目 wired=true。
	{http.MethodGet, "/client/tickets", authClient, "ticket", true, ""},
	{http.MethodPost, "/client/tickets", authClient, "ticket", true, ""},
	{http.MethodGet, "/client/tickets/{id}", authClient, "ticket", true, ""},
	{http.MethodPost, "/client/tickets/{id}/replies", authClient, "ticket", true, ""},
	{http.MethodPost, "/client/tickets/{id}/close", authClient, "ticket", true, ""},
	{http.MethodPost, "/client/tickets/{id}/reopen", authClient, "ticket", true, ""},
	{http.MethodGet, "/admin/tickets", authAdmin, "ticket", true, ""},
	{http.MethodPost, "/admin/tickets/{id}/assign", authAdmin, "ticket", true, ""},
	{http.MethodPost, "/admin/tickets/{id}/transition", authAdmin, "ticket", true, ""},

	// ── serviceconsole ──────────────────────────────────────────────────
	{http.MethodGet, "/client/console/menu", authClient, "serviceconsole", true, ""},
	{http.MethodGet, "/admin/serviceconsole/menu_profiles", authAdmin, "serviceconsole", true, ""},
	{http.MethodPut, "/admin/serviceconsole/menu_profiles", authAdmin, "serviceconsole", true, ""},
	{http.MethodPut, "/admin/serviceconsole/menu_profiles/{customerType}", authAdmin, "serviceconsole", true, ""},

	// ── upstream ────────────────────────────────────────────────────────
	{http.MethodGet, "/admin/upstream/suppliers", authAdmin, "upstream", true, ""},
	{http.MethodGet, "/admin/upstream/suppliers/summary", authAdmin, "upstream", true, ""},
	{http.MethodPost, "/admin/upstream/suppliers", authAdmin, "upstream", true, ""},
	{http.MethodGet, "/admin/upstream/suppliers/{id}", authAdmin, "upstream", true, ""},
	{http.MethodPost, "/admin/upstream/suppliers/{id}/status", authAdmin, "upstream", true, ""},
	{http.MethodGet, "/admin/upstream/suppliers/{id}/bindings", authAdmin, "upstream", true, ""},
	{http.MethodPost, "/admin/upstream/bindings", authAdmin, "upstream", true, ""},

	// ── sms（本批只有资源包三个只读端点；其余等 handler 落地）────────────
	// 这三个不依赖上游短信网关：数据全在本库（sms_resource_packs /
	// sms_pack_transactions / sms_package_skus）。
	{http.MethodGet, "/client/sms/packages", authClient, "sms", true, ""},
	{http.MethodGet, "/client/sms/packages/catalog", authClient, "sms", true, ""},
	{http.MethodGet, "/client/sms/packages/{id}/transactions", authClient, "sms", true, ""},
	{http.MethodPost, "/client/sms/packages/orders", authClient, "sms", true, ""},
	// 上游提审（签名/模板）——需要上游供应商客户端，已接线但能力未就绪时返回 503。
	{http.MethodPost, "/client/sms/signatures/{id}/sync", authClient, "sms", true, ""},
	{http.MethodPost, "/client/sms/test_sends", authClient, "sms", true, ""},
	{http.MethodPost, "/client/sms/templates/{id}/sync", authClient, "sms", true, ""},
	// 账户与签名：数据全在本库，不依赖上游网关。
	// 平台运维：归档 4 + 日志查询 2 + 仪表盘 1 + 菜单模板 1
	{http.MethodGet, "/admin/log_archives", authAdmin, "platform", true, ""},
	{http.MethodGet, "/admin/log_cleanups", authAdmin, "platform", true, ""},
	{http.MethodPost, "/admin/log_cleanups", authAdmin, "platform", true, ""},
	{http.MethodPost, "/admin/log_archives/{batch}/restore_requests", authAdmin, "platform", true, ""},
	{http.MethodPost, "/admin/log_archives/{batch}/restore_check", authAdmin, "platform", true, ""},
	{http.MethodGet, "/admin/log_archives/{batch}/sample", authAdmin, "platform", true, ""},
	{http.MethodGet, "/admin/logs/{channel}", authAdmin, "platform", true, ""},
	{http.MethodGet, "/admin/log_summaries/{channel}", authAdmin, "platform", true, ""},
	{http.MethodGet, "/admin/dashboard/summary", authAdmin, "platform", true, ""},
	// 经营看板：与上面的运维摘要字段无交集，数据来自 identity / billing /
	// catalog / ticket / referral 五张只读投影（见 platform/dashboardview）。
	{http.MethodGet, "/admin/dashboard/stats", authAdmin, "platform", true, ""},
	{http.MethodGet, "/admin/dashboard/monthly_revenue", authAdmin, "platform", true, ""},
	// 集成插件（7 条）
	{http.MethodGet, "/admin/integration_plugins", authAdmin, "plugin", true, ""},
	{http.MethodGet, "/admin/integration_plugins/{id}/config", authAdmin, "plugin", true, ""},
	{http.MethodPut, "/admin/integration_plugins/{id}/config", authAdmin, "plugin", true, ""},
	{http.MethodPut, "/admin/integration_plugins/{id}/status", authAdmin, "plugin", true, ""},
	{http.MethodGet, "/admin/integration_plugins/{id}/runtime_logs", authAdmin, "plugin", true, ""},
	{http.MethodPost, "/admin/integration_plugins/{id}/upgrade", authAdmin, "plugin", true, ""},
	{http.MethodPost, "/admin/integration_plugins/{id}/scans", authAdmin, "plugin", true, ""},
	// upstream 补全（3 条）
	{http.MethodPatch, "/admin/upstream/suppliers/{id}", authAdmin, "upstream", true, ""},
	{http.MethodGet, "/admin/upstream/suppliers/{id}/balance", authAdmin, "upstream", true, ""},
	{http.MethodGet, "/admin/upstream/suppliers/{id}/products", authAdmin, "upstream", true, ""},
	// 实名审核（3 条）
	{http.MethodGet, "/admin/verifications", authAdmin, "identity", true, ""},
	{http.MethodGet, "/admin/verifications/{user_id}", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/verifications/{user_id}/unbindings", authAdmin, "identity", true, ""},
	// 会员等级由 identityExt 挂载，这两条已在前面加过；此处补批量刷新
	{http.MethodPost, "/admin/identity/users/{id}/services/refresh_statuses", authAdmin, "identity", true, ""},
	// 营销与场景（admin 6 + client 1）
	{http.MethodGet, "/admin/message_scenes", authAdmin, "notification", true, ""},
	{http.MethodPost, "/admin/message_scenes", authAdmin, "notification", true, ""},
	{http.MethodGet, "/admin/coupon_campaigns", authAdmin, "billing", true, ""},
	{http.MethodPost, "/admin/coupon_campaigns", authAdmin, "billing", true, ""},
	{http.MethodGet, "/admin/promotion_ambassadors", authAdmin, "marketing", true, ""},
	{http.MethodPost, "/admin/promotion_ambassadors", authAdmin, "marketing", true, ""},
	// 消息投递回执：**HMAC 鉴权**（契约 `security: hmacAuth`），归开放 API。
	// 曾误挂在会员端 JWT 分组，而 handler 从 `apauth.OpenIdentityFrom` 取归属
	// 用户——用 JWT 调用必然拿不到身份，以 500 暴露装配矛盾。
	{http.MethodPost, "/client/messages/{id}/receipt", authOpen, "notification", true, ""},
	// 内容与站点
	{http.MethodDelete, "/admin/content/articles/{id}", authAdmin, "content", true, ""},
	{http.MethodPost, "/admin/content/categories", authAdmin, "content", true, ""},
	{http.MethodGet, "/admin/site/hero", authAdmin, "content", true, ""},
	{http.MethodPut, "/admin/site/hero", authAdmin, "content", true, ""},
	{http.MethodGet, "/site/config", authPublic, "content", true, ""},
	{http.MethodGet, "/site/home", authPublic, "content", true, ""},
	{http.MethodGet, "/site/seo/landing_pages/{slug}", authPublic, "content", true, ""},
	{http.MethodGet, "/site/purchase_context", authPublic, "content", true, ""},
	{http.MethodGet, "/client/help_articles/{id}", authClient, "content", true, ""},
	// 媒体
	{http.MethodGet, "/admin/media/storage_drivers", authAdmin, "content", true, ""},
	{http.MethodPost, "/admin/media/migrations", authAdmin, "content", true, ""},
	// 客户端账单与支付
	{http.MethodPost, "/client/billing/invoices", authClient, "billing", true, ""},
	{http.MethodPost, "/client/billing/invoices/{id}/payments", authClient, "billing", true, ""},
	{http.MethodPost, "/client/billing/invoices/{id}/cancel", authClient, "billing", true, ""},
	{http.MethodGet, "/client/billing/invoices/{id}/payments/{payment_id}", authClient, "billing", true, ""},
	{http.MethodGet, "/client/payments", authClient, "billing", true, ""},
	{http.MethodGet, "/client/payments/{id}", authClient, "billing", true, ""},
	// catalog 写：分组 3 + 发布包 3 + 审批 2 + 产品类型 1 + 会员等级 2
	{http.MethodPost, "/admin/product_groups", authAdmin, "catalog", true, ""},
	{http.MethodPatch, "/admin/product_groups/{id}", authAdmin, "catalog", true, ""},
	{http.MethodDelete, "/admin/product_groups/{id}", authAdmin, "catalog", true, ""},
	{http.MethodPost, "/admin/product_releases", authAdmin, "catalog", true, ""},
	{http.MethodPost, "/admin/product_releases/{id}/publish", authAdmin, "catalog", true, ""},
	{http.MethodPost, "/admin/product_releases/{id}/rollback", authAdmin, "catalog", true, ""},
	{http.MethodPost, "/admin/product_approvals/{id}/approve", authAdmin, "catalog", true, ""},
	{http.MethodPost, "/admin/product_approvals/{id}/reject", authAdmin, "catalog", true, ""},
	{http.MethodPost, "/admin/product_types", authAdmin, "catalog", true, ""},
	{http.MethodGet, "/admin/member_levels", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/member_levels", authAdmin, "identity", true, ""},
	// 平台运维五域：告警 3 + 设置 3 + 定时 3 + 队列 2 + 权限 1
	{http.MethodGet, "/admin/alerts", authAdmin, "platform", true, ""},
	{http.MethodPost, "/admin/alerts/{id}/acknowledge", authAdmin, "platform", true, ""},
	{http.MethodPost, "/admin/alerts/{id}/resolve", authAdmin, "platform", true, ""},
	{http.MethodGet, "/admin/settings", authAdmin, "platform", true, ""},
	{http.MethodPut, "/admin/settings", authAdmin, "platform", true, ""},
	{http.MethodPut, "/admin/settings/{group}/secrets/{key}", authAdmin, "platform", true, ""},
	{http.MethodGet, "/admin/schedules", authAdmin, "platform", true, ""},
	{http.MethodPost, "/admin/schedules/{id}/trigger", authAdmin, "platform", true, ""},
	{http.MethodGet, "/admin/schedules/{id}/runs", authAdmin, "platform", true, ""},
	{http.MethodGet, "/admin/schedule_queue_jobs", authAdmin, "platform", true, ""},
	{http.MethodPost, "/admin/schedule_queue_jobs/{id}/retry", authAdmin, "platform", true, ""},
	{http.MethodGet, "/admin/permissions", authAdmin, "platform", true, ""},
	// 身份域管理端运维 + 手工补录
	{http.MethodPatch, "/admin/identity/users/{id}/status", authAdmin, "identity", true, ""},
	{http.MethodGet, "/admin/identity/users/{id}/finance_account", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/identity/users/{id}/services/{service_id}/transfers", authAdmin, "identity", true, ""},
	{http.MethodGet, "/admin/identity/users/{id}/services/{service_id}/tracking_records", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/identity/users/{id}/services/{service_id}/tracking_records", authAdmin, "identity", true, ""},
	{http.MethodGet, "/admin/identity/users/{id}/services/{service_id}/operation_logs", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/identity/users/{id}/login_as", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/identity/users/{id}/manual_orders", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/identity/users/{id}/manual_invoices", authAdmin, "identity", true, ""},
	// 充值（client 2 + admin 1）
	{http.MethodGet, "/client/recharges/channels", authClient, "billing", true, ""},
	{http.MethodPost, "/client/recharges", authClient, "billing", true, ""},
	{http.MethodGet, "/client/recharges/{payment_no}", authClient, "billing", true, ""},
	{http.MethodGet, "/admin/recharges", authAdmin, "billing", true, ""},
	// CPU 型号（4 条）
	{http.MethodGet, "/admin/cpu_models", authAdmin, "catalog", true, ""},
	{http.MethodPost, "/admin/cpu_models", authAdmin, "catalog", true, ""},
	{http.MethodPatch, "/admin/cpu_models/{id}", authAdmin, "catalog", true, ""},
	{http.MethodDelete, "/admin/cpu_models/{id}", authAdmin, "catalog", true, ""},
	// 管理端数据库运维（7 条）
	{http.MethodGet, "/admin/database/status", authAdmin, "database", true, ""},
	{http.MethodPost, "/admin/database/optimizations", authAdmin, "database", true, ""},
	{http.MethodGet, "/admin/database/backups", authAdmin, "database", true, ""},
	{http.MethodPost, "/admin/database/backups", authAdmin, "database", true, ""},
	{http.MethodPost, "/admin/database/backups/{id}/verify", authAdmin, "database", true, ""},
	{http.MethodPost, "/admin/database/backups/{id}/restore_drill", authAdmin, "database", true, ""},
	{http.MethodGet, "/admin/database/backups/{id}/download", authAdmin, "database", true, ""},
	// 工单补全（client 1 + admin 4）
	//
	// **`POST /client/tickets/attachments` 刻意不在本表**：上传需要
	// `AttachmentUploader`（对象存储），而本仓库没有实现（理由见
	// `cmd/adapter/ticket_extra.go` 文件头：不写「丢临时目录、重启即丢」
	// 的假实现）。`ExtraHandler.MountClientExtra` 在 uploader 为 nil 时
	// 不注册它，因此这条路径会落回 `/client/tickets/{id}` 的解析。
	// 放在表里会让 spectest 要求 spec 标 `x-implemented: true`——
	// 那就是注释里点名的「假绿」：路由存在、检查全绿、能力并不存在。
	{http.MethodPost, "/client/tickets/attachments", authClient, "ticket", true, ""},
	{http.MethodGet, "/client/tickets/{id}/replies", authClient, "ticket", true, ""},
	{http.MethodGet, "/admin/tickets/summary", authAdmin, "ticket", true, ""},
	{http.MethodGet, "/admin/tickets/{id}", authAdmin, "ticket", true, ""},
	{http.MethodPost, "/admin/tickets/{id}/replies", authAdmin, "ticket", true, ""},
	{http.MethodPost, "/admin/tickets/{id}/close", authAdmin, "ticket", true, ""},
	{http.MethodPost, "/admin/tickets/{id}/reopen", authAdmin, "ticket", true, ""},
	// 管理端角色（5 条）
	{http.MethodGet, "/admin/roles", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/roles", authAdmin, "identity", true, ""},
	{http.MethodPatch, "/admin/roles/{id}", authAdmin, "identity", true, ""},
	{http.MethodDelete, "/admin/roles/{id}", authAdmin, "identity", true, ""},
	{http.MethodPost, "/admin/roles/{id}/copies", authAdmin, "identity", true, ""},
	// 优惠券（client 3 + admin 4）
	{http.MethodGet, "/client/coupons", authClient, "billing", true, ""},
	{http.MethodGet, "/client/coupons/public", authClient, "billing", true, ""},
	{http.MethodPost, "/client/coupons/{id}/claim", authClient, "billing", true, ""},
	{http.MethodGet, "/admin/coupons", authAdmin, "billing", true, ""},
	{http.MethodGet, "/admin/coupons/summary", authAdmin, "billing", true, ""},
	{http.MethodPost, "/admin/coupons", authAdmin, "billing", true, ""},
	{http.MethodPatch, "/admin/coupons/{id}", authAdmin, "billing", true, ""},
	{http.MethodPut, "/admin/coupons/{id}/status", authAdmin, "billing", true, ""},
	// services 插件类端点（13 条）
	{http.MethodPost, "/client/services/{id}/power_actions", authClient, "services", true, ""},
	{http.MethodPost, "/client/services/{id}/password_resets", authClient, "services", true, ""},
	{http.MethodGet, "/client/services/{id}/reinstall_options", authClient, "services", true, ""},
	{http.MethodPost, "/client/services/{id}/reinstallations", authClient, "services", true, ""},
	{http.MethodGet, "/client/services/{id}/vnc_ticket", authClient, "services", true, ""},
	{http.MethodGet, "/client/vnc_tickets/{ticket}", authClient, "services", true, ""},
	{http.MethodGet, "/client/services/{id}/nat_rules", authClient, "services", true, ""},
	{http.MethodPost, "/client/services/{id}/nat_rules", authClient, "services", true, ""},
	{http.MethodDelete, "/client/services/{id}/nat_rules/{rule_id}", authClient, "services", true, ""},
	{http.MethodGet, "/client/services/{id}/security_groups", authClient, "services", true, ""},
	{http.MethodPost, "/client/services/{id}/security_groups", authClient, "services", true, ""},
	{http.MethodPost, "/client/services/{id}/security_groups/{gid}/apply", authClient, "services", true, ""},
	{http.MethodGet, "/client/services/{id}/security_groups/{gid}/rules", authClient, "services", true, ""},
	{http.MethodPost, "/client/services/{id}/security_groups/{gid}/rules", authClient, "services", true, ""},
	{http.MethodGet, "/client/services/{id}/traffic_packages", authClient, "services", true, ""},
	{http.MethodPost, "/client/services/{id}/traffic_packages", authClient, "services", true, ""},
	{http.MethodPost, "/client/services/{id}/traffic_packages/quotes", authClient, "services", true, ""},
	{http.MethodGet, "/client/services/{id}/upgrades", authClient, "services", true, ""},
	{http.MethodPost, "/client/services/{id}/upgrades", authClient, "services", true, ""},
	// services 域（client 7 + admin 1）
	{http.MethodPatch, "/client/services/{id}", authClient, "services", true, ""},
	{http.MethodPatch, "/client/services/{id}/auto_renew", authClient, "services", true, ""},
	{http.MethodGet, "/client/services/{id}/connection", authClient, "services", true, ""},
	{http.MethodGet, "/client/services/{id}/metrics", authClient, "services", true, ""},
	{http.MethodGet, "/client/services/{id}/module_status", authClient, "services", true, ""},
	{http.MethodGet, "/client/services/{id}/renewals", authClient, "services", true, ""},
	{http.MethodPost, "/client/services/{id}/renewals", authClient, "services", true, ""},
	{http.MethodPost, "/admin/services/custom_hostnames/batch", authAdmin, "services", true, ""},
	{http.MethodGet, "/client/sms/account", authClient, "sms", true, ""},
	{http.MethodGet, "/client/sms/access_info", authClient, "sms", true, ""},
	{http.MethodGet, "/client/sms/signatures", authClient, "sms", true, ""},
	{http.MethodGet, "/client/sms/signatures/{id}", authClient, "sms", true, ""},
	{http.MethodGet, "/admin/sms/signatures", authAdmin, "sms", true, ""},
	{http.MethodGet, "/admin/sms/signatures/{id}", authAdmin, "sms", true, ""},
	{http.MethodGet, "/admin/sms/signatures/summary", authAdmin, "sms", true, ""},
	// 模板与消息：同样只读、不依赖上游网关。
	{http.MethodGet, "/client/sms/templates", authClient, "sms", true, ""},
	{http.MethodGet, "/client/sms/templates/platform", authClient, "sms", true, ""},
	{http.MethodGet, "/client/sms/templates/{id}", authClient, "sms", true, ""},
	{http.MethodGet, "/client/sms/messages", authClient, "sms", true, ""},
	{http.MethodGet, "/client/sms/messages/aggregates", authClient, "sms", true, ""},
	{http.MethodGet, "/client/sms/messages/{id}", authClient, "sms", true, ""},
	{http.MethodGet, "/client/sms/messages/{id}/recipients", authClient, "sms", true, ""},
	// sms 写路径：签名 5 + 模板 4 + 设置 4
	{http.MethodPost, "/client/sms/signatures", authClient, "sms", true, ""},
	{http.MethodPatch, "/client/sms/signatures/{id}", authClient, "sms", true, ""},
	{http.MethodDelete, "/client/sms/signatures/{id}", authClient, "sms", true, ""},
	{http.MethodPost, "/client/sms/signatures/{id}/submit", authClient, "sms", true, ""},
	{http.MethodPost, "/client/sms/signatures/{id}/offline", authClient, "sms", true, ""},
	{http.MethodPost, "/client/sms/templates", authClient, "sms", true, ""},
	{http.MethodPatch, "/client/sms/templates/{id}", authClient, "sms", true, ""},
	{http.MethodDelete, "/client/sms/templates/{id}", authClient, "sms", true, ""},
	{http.MethodPost, "/client/sms/templates/{id}/submit", authClient, "sms", true, ""},
	{http.MethodGet, "/client/sms/settings/anti_abuse", authClient, "sms", true, ""},
	{http.MethodPatch, "/client/sms/settings/anti_abuse", authClient, "sms", true, ""},
	{http.MethodGet, "/client/sms/settings/smart_check", authClient, "sms", true, ""},
	{http.MethodPatch, "/client/sms/settings/smart_check", authClient, "sms", true, ""},
	// sms 事件列表 2
	{http.MethodGet, "/client/sms/settings/anti_abuse/events", authClient, "sms", true, ""},
	{http.MethodGet, "/client/sms/settings/smart_check/events", authClient, "sms", true, ""},
	// sms 管理端只读 10
	{http.MethodGet, "/admin/sms/accounts", authAdmin, "sms", true, ""},
	{http.MethodGet, "/admin/sms/accounts/{user_id}", authAdmin, "sms", true, ""},
	{http.MethodGet, "/admin/sms/templates", authAdmin, "sms", true, ""},
	{http.MethodGet, "/admin/sms/templates/{id}", authAdmin, "sms", true, ""},
	{http.MethodPost, "/admin/sms/templates/platform", authAdmin, "sms", true, ""},
	{http.MethodPut, "/admin/sms/templates/platform/{id}", authAdmin, "sms", true, ""},
	{http.MethodDelete, "/admin/sms/templates/platform/{id}", authAdmin, "sms", true, ""},
	{http.MethodGet, "/admin/sms/templates/summary", authAdmin, "sms", true, ""},
	{http.MethodGet, "/admin/sms/monitor/overview", authAdmin, "sms", true, ""},
	{http.MethodGet, "/admin/sms/monitor/trends", authAdmin, "sms", true, ""},
	{http.MethodGet, "/admin/sms/monitor/messages", authAdmin, "sms", true, ""},
	{http.MethodGet, "/admin/sms/monitor/events", authAdmin, "sms", true, ""},
	{http.MethodGet, "/admin/sms/channels", authAdmin, "sms", true, ""},
	{http.MethodGet, "/admin/sms/channels/{id}", authAdmin, "sms", true, ""},
	{http.MethodGet, "/admin/sms/channel_routes", authAdmin, "sms", true, ""},
	{http.MethodPost, "/admin/sms/channel_routes/resolve_preview", authAdmin, "sms", true, ""},
	{http.MethodGet, "/admin/sms/pricing", authAdmin, "sms", true, ""},
	// sms 管理端写 14
	{http.MethodPost, "/admin/sms/signatures/{id}/approve", authAdmin, "sms", true, ""},
	{http.MethodPost, "/admin/sms/signatures/{id}/reject", authAdmin, "sms", true, ""},
	{http.MethodPost, "/admin/sms/signatures/{id}/offline", authAdmin, "sms", true, ""},
	{http.MethodPost, "/admin/sms/templates/{id}/approve", authAdmin, "sms", true, ""},
	{http.MethodPost, "/admin/sms/templates/{id}/reject", authAdmin, "sms", true, ""},
	{http.MethodPost, "/admin/sms/templates/{id}/offline", authAdmin, "sms", true, ""},
	{http.MethodGet, "/admin/sms/settings/template_submit", authAdmin, "sms", true, ""},
	{http.MethodPut, "/admin/sms/settings/template_submit", authAdmin, "sms", true, ""},
	{http.MethodPost, "/admin/sms/signatures/upstream_syncs", authAdmin, "sms", true, ""},
	{http.MethodPost, "/admin/sms/templates/upstream_syncs", authAdmin, "sms", true, ""},
	{http.MethodPost, "/admin/sms/channels", authAdmin, "sms", true, ""},
	{http.MethodPatch, "/admin/sms/channels/{id}", authAdmin, "sms", true, ""},
	{http.MethodDelete, "/admin/sms/channels/{id}", authAdmin, "sms", true, ""},
	{http.MethodPost, "/admin/sms/channel_routes", authAdmin, "sms", true, ""},
	{http.MethodPatch, "/admin/sms/channel_routes/{id}", authAdmin, "sms", true, ""},
	{http.MethodDelete, "/admin/sms/channel_routes/{id}", authAdmin, "sms", true, ""},
	{http.MethodPost, "/admin/sms/accounts/{user_id}/package_grants", authAdmin, "sms", true, ""},
	{http.MethodPatch, "/admin/sms/accounts/{user_id}", authAdmin, "sms", true, ""},
	{http.MethodPut, "/admin/sms/pricing", authAdmin, "sms", true, ""},

	// ── open（HMAC 鉴权；本批只装鉴权骨架，业务 handler 未挂）────────────
	// 27 条全部 wired=false：鉴权中间件已可用，但"密钥有效 → 读哪个域的数据"
	// 这层映射尚未实现。缺的不是鉴权，是各域的只读投影（services/invoices/
	// orders/ledger/sms）。
	//
	// **它们不会是 401**：中间件先验签，验签通过后才交给 503 网关。
	// 这样集成商能区分「我的签名不对」与「这个端点还没做」——
	// 这正是鉴权中间件先于业务落地的意义。
	{http.MethodGet, "/open/services", authOpen, "services", true, ""},
	{http.MethodGet, "/open/services/{id}", authOpen, "services", true, ""},
	{http.MethodGet, "/open/services/{id}/power_status", authOpen, "services", true, ""},
	{http.MethodPost, "/open/services/{id}/power_actions", authOpen, "services", true, ""},
	{http.MethodPost, "/open/services/{id}/password_resets", authOpen, "services", true, ""},
	{http.MethodGet, "/open/services/{id}/reinstallations/options", authOpen, "services", true, ""},
	{http.MethodPost, "/open/services/{id}/reinstallations", authOpen, "services", true, ""},
	{http.MethodGet, "/open/services/{id}/security_groups", authOpen, "services", true, ""},
	{http.MethodPost, "/open/services/{id}/security_groups", authOpen, "services", true, ""},
	{http.MethodGet, "/open/services/{id}/security_groups/{group_id}/rules", authOpen, "services", true, ""},
	{http.MethodPost, "/open/services/{id}/security_groups/{group_id}/rules", authOpen, "services", true, ""},
	{http.MethodDelete, "/open/services/{id}/security_groups/{group_id}/rules/{rule_id}", authOpen, "services", true, ""},
	{http.MethodPost, "/open/services/{id}/security_groups/{group_id}/apply", authOpen, "services", true, ""},
	{http.MethodGet, "/open/services/{id}/nat_forwardings", authOpen, "services", true, ""},
	{http.MethodPost, "/open/services/{id}/nat_forwardings", authOpen, "services", true, ""},
	{http.MethodDelete, "/open/services/{id}/nat_forwardings/{forwarding_id}", authOpen, "services", true, ""},
	{http.MethodGet, "/open/invoices", authOpen, "billing", true, ""},
	{http.MethodGet, "/open/invoices/{id}", authOpen, "billing", true, ""},
	{http.MethodGet, "/open/orders", authOpen, "billing", true, ""},
	{http.MethodGet, "/open/orders/{id}", authOpen, "billing", true, ""},
	{http.MethodGet, "/open/ledger_entries", authOpen, "finance", true, ""},
	{http.MethodGet, "/open/call_logs", authOpen, "identity", true, ""},
	{http.MethodGet, "/open/sms/messages", authOpen, "sms", true, ""},
	{http.MethodPost, "/open/sms/messages", authOpen, "sms", true, ""},
	{http.MethodGet, "/open/sms/messages/{message_id}", authOpen, "sms", true, ""},
	{http.MethodGet, "/open/sms/signatures", authOpen, "sms", true, ""},
	{http.MethodGet, "/open/sms/packages", authOpen, "sms", true, ""},
	// 送达回执：上游网关回调，改计费。**骨架**——验签未注入时回 501。
	{http.MethodPost, "/open/sms/receipts", authOpen, "sms", true, ""},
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
	// Revoker 是**与 authz.Manager 同一个实例**的吊销存储。
	// 刷新令牌服务要用它，且必须与 Manager 共用——两套互不相通的存储会让
	// 「登录时吊销的 jti」与「刷新时查询的 jti」对不上。
	Revoker authz.Revoker
	// JWT 是签发/校验配置。身份认证的刷新令牌与验证码挑战摘要都用它，
	// 与 `newAuthManager` 读的是同一份（由 run() 统一注入，避免两处读环境变量）。
	JWT config.JWTConfig
	// Crypto 是历史数据解密配置（开放 API 的密钥密文需要它）。
	//
	// **由 run() 从已加载的 Config 传入，而不是在装配层重新读环境变量**：
	// 两次读取之间环境变量可能被改动（容器注入、热重载），
	// 那样「启动日志里说 APP_KEY 已配置」与「实际用来解密的是另一把」
	// 会不一致，表现为随机的验签失败。
	Crypto config.CryptoConfig
	// FrontendURL 是会员端站点根地址（`FRONTEND_URL`），代登录链接用它拼。
	// 未配置时签发端点返回 503，而不是生成指向不存在页面的链接。
	FrontendURL string
	// Media 是本地媒体存储配置（根目录 + URL 前缀）。
	//
	// 两个上传端点（工单图片、管理端媒体）共用同一个存储实现。
	Media config.MediaConfig
	// Payment 是第三方支付网关配置（支付宝 / 微信的密钥与证书）。
	//
	// 缺失时回调验签器仍装配为 fail-closed 桩（5xx），不会阻塞启动；
	// 配置存在但无法解析时 buildHandlers 返回错误，拒绝带病启动。
	Payment config.PaymentConfig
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
	callback     *billing.CallbackHandler
	mixPay       *billing.MixPayHandler
	verification *identity.VerificationHandler
	notice       *notification.NoticeHandler
	ticketExtra  *ticket.ExtraHandler
	billingAdmin *billing.AdminExtraHandler
	financeAdmin *finance.AdminExtraHandler
	catalogExtra *catalog.AdminExtraHandler
	contentExtra *content.AdminExtraHandler
	// smsPackages 只有资源包三个只读端点（不依赖上游网关）。
	// 其余 sms 端点等 `internal/sms` 的其它 handler 落地后再加。
	smsPackages *sms.PackageHandler
	// smsCore 是 sms 域账户与签名（5 个只读端点，同样不依赖上游网关）。
	smsCore *sms.Handler
	// smsRead 是 sms 域模板与消息（7 个只读端点）。
	smsRead *sms.ReadHandler
	// authExtra 是会员认证剩余端点（验证码登录/注册/重置/换绑/刷新/偏好/支付宝）。
	authExtra *identity.AuthExtraHandler
	// catalogWrite 是管理端商品/属性 Schema/控制台模板的写端点（8 条）。
	catalogWrite *catalog.AdminWriteHandler
	// smsWrite 是 sms 域写路径（签名/模板/渠道/路由/发放/设置，27 条）。
	smsWrite *sms.WriteHandler
	// smsEvents 是 sms 域防刷/智能检测事件列表（2 条）。
	smsEvents *sms.ClientEventHandler
	// smsAdminRead 是 sms 域管理端只读（10 条）。
	smsAdminRead *sms.AdminReadHandler
	// services 域（服务改名/自动续费/连接/监控/模块状态/续费）
	services *svcs.Handler
	// services 的插件类端点（电源/密码/重装/VNC/NAT/安全组/流量包/升级）
	servicesPower     *svcs.PowerHandler
	servicesReinstall *svcs.ReinstallHandler
	servicesVncNat    *svcs.VncNatHandler
	servicesSecGroup  *svcs.SecurityGroupHandler
	servicesBilling   *svcs.BillingHandler
	// coupons 是优惠券（会员 3 + 管理端 4）。
	coupons *billing.CouponHandler
	// database 是管理端数据库运维（状态/优化/备份 7 条）。
	database *platformdb.Handler
	// 平台运维域：告警 / 设置 / 定时任务 / 队列作业 / 权限目录
	alerts        *platformalerts.Handler
	settings      *platformsettings.Handler
	schedule      *platformschedule.Handler
	scheduleQueue *platformqueue.Handler
	permissions   *platformperm.Handler
	// serviceOps 是身份域的管理端运维（用户状态、代登录签发）。
	serviceOps *identity.ServiceOpsHandler
	// manualEntry 是手工补录（订单/账单，写能力未接时显式拒绝）。
	manualEntry *identity.ManualEntryHandler
	// recharge 是充值（会员 2 + 管理端 1）。
	recharge *billing.RechargeHandler
	// cpuModels 是 CPU 型号目录（4 条）。
	cpuModels *catalog.AdminCpuModelHandler
	// 批次 7/8 新增：catalog 写 / 通知营销 / 内容站点 / 媒体 / 帮助
	catalogGroupWrite   *catalog.AdminGroupWriteHandler
	catalogReleaseWrite *catalog.ReleaseWriteHandler
	catalogApproval     *catalog.ProductApprovalHandler
	catalogProductType  *catalog.AdminProductTypeHandler
	identityExt         *identity.AdminExtensionHandler
	upstreamExtra       *upstream.ExtraHandler
	plugin              *plugin.Handler
	platformArchive     *archive.Handler
	platformLogQuery    *logquery.Handler
	platformLogClean    *logcleanup.Handler
	platformDashboard   *dashboard.Handler
	platformDashView    *dashboardview.Handler
	menuProfiles        *menuprofiles.Handler
	marketing           *notification.MarketingHandler
	contentAdminWrite   *content.AdminWriteHandler
	contentSite         *content.SiteHandler
	contentHelp         *content.ClientHelpHandler
	mediaOps            *content.MediaOpsHandler
	// mediaFiles 是管理端媒体上传（POST /admin/media_files，multipart）。
	//
	// 与 mediaOps 分开：后者是媒体库的运维视图（驱动/用量/迁移），
	// 前者是写入路径，依赖存储实现。混在一个 handler 里会让「存储不可用」
	// 连带把只读的运维视图也关掉。
	mediaFiles *mediafiles.Handler
	// mediaStatic 提供媒体文件读取（公开 GET /media/*）。
	// 未配置 MEDIA_ROOT 时为 nil（不挂载）。
	mediaStatic *mediafiles.StaticHandler
	// vnc 是 VNC 票据兑换（`GET /client/vnc_tickets/{ticket}`）。
	//
	// 依赖 Redis（一次性语义必须由存储保证）与 relay 地址；
	// 任一缺失则不挂载——挂一条「签出票但连不上」的路由比不挂更糟。
	vnc *vnc.Handler
	// webhooks 是实名回调（`POST /client/webhooks/verification`）。
	//
	// 与 billing 的支付回调分开：两者验签来源不同、报文格式不同。
	webhooks *webhooks.Handler
	// smsPackageOrders 是资源包购买（`POST /client/sms/packages/orders`）。
	//
	// 与 smsPackages（只读货架）分开：它多了「跨域下单」依赖，
	// 合在一起会让三条只读端点的装配也被迫携带 placer。
	smsPackageOrders *sms.PackageOrderHandler
	// 批次 8：客户端支付
	billingClient *billing.ClientExtraHandler
	billingPay    *billing.PayHandler
	paymentList   *billing.ClientPaymentsHandler
	// adminStaff 是管理端员工管理（6 条，含超管保护与最后超管校验）。
	adminStaff *identity.AdminStaffHandler
	// mfa 是管理端双因素认证（绑定/启用/停用/第二步/代登录兑换）。
	mfa *identity.MFAHandler
	// referral 是推荐域只读端点（3 个 client 列表 + 1 个 admin 概览）。
	//
	// 本批**不含** `clientGetReferralOverview`（缺 `referral_accounts` 表，
	// 见 internal/referral/service.go 文件头）与 `clientCreateReferralWithdrawal`
	// （资金写路径，同表依赖）。它们仍标 `x-implemented: false`。
	referral *referral.Handler
	// openBilling 是开放 API 的账单投影（open/*，HMAC 鉴权）。
	openBilling *billing.OpenBillingHandler
	// openOrders / openLedger 是开放 API 的订单与流水只读投影。
	openOrders *billing.OpenOrdersHandler
	openLedger *finance.OpenLedgerHandler
	// openCallLogs 是开放 API 的调用记录只读投影。
	openCallLogs *identity.OpenCallLogsHandler
	// openSms 是开放 API 的短信只读投影（消息 / 签名 / 资源包）。
	openSms *sms.OpenSmsHandler
	// smsSend 是业务发送（开放 API POST /open/sms/messages）。
	smsSend *sms.SendMessageService
	// smsReceipt 是送达回执入口（骨架：验签未注入时回 501）。
	smsReceipt *sms.ReceiptHandler
	// openServices 是开放 API 的服务只读投影。
	openServices *catalog.OpenServicesHandler
	// marketingGroups 是管理端营销组（列表 + 新建，2 条）。
	//
	// 与 catalogExtra 分开：后者是只读投影，营销组带写路径与独立仓储约束。
	marketingGroups *catalog.MarketingGroupHandler
	// siteSmsPackages 是站点短信资源包货架（公开 1 条）。
	siteSmsPackages *content.SiteSmsPackageHandler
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
		// open 端也要挂上：没有 DB 就没有密钥查询，但**鉴权语义仍应保留**——
		// 无签名头必须是 401（而不是 404「端点不存在」）。
		// 用 `mountOpenAuthUnavailable` 而非 `mountAllNotWiredAuthed`：
		// 后者套 JWT 中间件，而 open 端用 HMAC，套错会让测试误以为两者可互换。
		mountOpenAuthUnavailable(api)
		return nil
	}

	handlers, err := buildHandlers(deps.DB, authMgr, deps.JWT, deps.Revoker, deps.Crypto, deps.Redis, deps.FrontendURL, deps.Media, deps.Payment)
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
		if handlers.authExtra != nil {
			handlers.authExtra.MountPublicExtra(r)
		}
		if handlers.mfa != nil {
			handlers.mfa.MountPublic(r)
		}
		if handlers.webhooks != nil {
			handlers.webhooks.MountPublic(r)
		}
		if handlers.contentSite != nil {
			handlers.contentSite.MountSite(r)
			// 商品库存/实时报价：与 MountSite 分开，因为后者是纯读投影，
			// 商务动作（库存查询、报价）有各自的限流与错误语义。
			handlers.contentSite.MountSiteProductCommerce(r)
		}
		if handlers.siteSmsPackages != nil {
			handlers.siteSmsPackages.MountSiteSmsPackages(r)
		}
		// 媒体文件读取（公开）。
		//
		// **挂载放在分组外**（见下方 verifyRouteTable 之前）：chi 的 `/*`
		// catch-all 在 Group 的 inline mux 里不会匹配含子路径的请求。
		//
		// 但 **covered 必须在这里就标记**：`registerLeftovers` 紧随其后，
		// 不标记的话它会为同一路径挂一个 503 桩；而 chi 中先注册者胜出，
		// 于是真实 handler 被永久遮蔽（真库冒烟时正是如此：日志显示
		// wired=true、handler 已注册，请求却返回 503「仓储未接线」）。
		if handlers.mediaStatic != nil {
			handlers.mediaStatic.Mount(r)
			covered["GET /media/*"] = true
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
		if handlers.smsPackages != nil {
			handlers.smsPackages.MountClient(r)
		}
		if handlers.smsPackageOrders != nil {
			handlers.smsPackageOrders.MountClient(r)
		}
		if handlers.smsCore != nil {
			handlers.smsCore.MountClient(r)
		}
		if handlers.smsRead != nil {
			handlers.smsRead.MountClient(r)
		}
		if handlers.smsWrite != nil {
			handlers.smsWrite.MountClient(r)
		}
		if handlers.services != nil {
			handlers.services.MountClient(r)
		}
		if handlers.coupons != nil {
			handlers.coupons.MountClient(r)
		}
		if handlers.ticketExtra != nil {
			handlers.ticketExtra.MountClientExtra(r)
		}
		if handlers.recharge != nil {
			handlers.recharge.MountClientRecharges(r)
		}
		if handlers.billingClient != nil {
			handlers.billingClient.MountClientOrderCancel(r)
		}
		if handlers.ticketExtra != nil {
			handlers.ticketExtra.MountClientReopen(r)
		}
		if handlers.notice != nil {
			handlers.notice.MountClientNoticeFeed(r)
		}
		if handlers.vnc != nil {
			handlers.vnc.MountClient(r)
		}
		if handlers.smsWrite != nil {
			handlers.smsWrite.MountClientProviderSync(r)
			handlers.smsWrite.MountTestSend(r)
		}
		// MountReceipt 不在这里：它要 HMAC 身份，归开放 API 分组（见下）。
		if handlers.contentHelp != nil {
			handlers.contentHelp.MountClient(r)
		}
		if handlers.billingClient != nil {
			handlers.billingClient.MountClientExtra(r)
		}
		if handlers.paymentList != nil {
			handlers.paymentList.MountClientPaymentRecords(r)
		}
		if handlers.billingPay != nil {
			handlers.billingPay.MountClientPayment(r)
		}
		if handlers.servicesPower != nil {
			handlers.servicesPower.MountClientPower(r)
		}
		if handlers.servicesReinstall != nil {
			handlers.servicesReinstall.MountClientReinstall(r)
		}
		if handlers.servicesVncNat != nil {
			handlers.servicesVncNat.MountClientVncNat(r)
		}
		if handlers.servicesSecGroup != nil {
			handlers.servicesSecGroup.MountClientSecurityGroup(r)
		}
		if handlers.servicesBilling != nil {
			handlers.servicesBilling.MountClientBilling(r)
		}
		if handlers.smsEvents != nil {
			handlers.smsEvents.MountClient(r)
		}
		if handlers.authExtra != nil {
			handlers.authExtra.MountClientExtra(r)
		}
		if handlers.referral != nil {
			handlers.referral.MountClient(r)
		}
		registerLeftovers(r, authClient, covered)
	})

	// 管理端
	api.Group(func(r chi.Router) {
		r.Use(requireAuth(authMgr, authz.TypAdmin))
		r.Use(gate)
		r.Use(captureClaims(authMgr))
		// 路由级权限：必须在 captureClaims 之后（要从 context 读 claims）。
		// 判定数据源是令牌 scopes，无外部依赖，故无需 nil 检查。
		r.Use(requireAdminPermission(apiPrefix))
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
			// 清除退款要求：与上面同组，但独立 mount 以便将来单独摘除。
			handlers.billingAdmin.MountAdminRefundRequirement(r)
		}
		if handlers.financeAdmin != nil {
			handlers.financeAdmin.MountAdmin(r)
		}
		// 财务写路径（滞留支付重放 / 手工调账）。两者在能力缺失时返回
		// 显式 501，而不是 404——「路由存在但能力未就绪」对运维含义不同。
		handlers.finance.MountAdminFinanceWrites(r)
		// 推荐提现管理端（列表 + 打款确认）。
		handlers.finance.MountAdminReferralWithdrawals(r)
		if handlers.catalogExtra != nil {
			handlers.catalogExtra.MountAdminExtra(r)
		}
		if handlers.marketingGroups != nil {
			handlers.marketingGroups.MountAdminMarketingGroups(r)
		}
		if handlers.catalogWrite != nil {
			handlers.catalogWrite.MountAdminWrite(r)
		}
		if handlers.services != nil {
			handlers.services.MountAdmin(r)
		}
		if handlers.coupons != nil {
			handlers.coupons.MountAdmin(r)
		}
		if handlers.ticketExtra != nil {
			handlers.ticketExtra.MountAdminExtra(r)
			handlers.ticketExtra.MountAdminReopen(r)
		}
		if handlers.database != nil {
			handlers.database.MountAdmin(r)
		}
		if handlers.alerts != nil {
			handlers.alerts.MountAdmin(r)
		}
		if handlers.settings != nil {
			handlers.settings.MountAdmin(r)
		}
		if handlers.schedule != nil {
			handlers.schedule.MountAdmin(r)
		}
		if handlers.scheduleQueue != nil {
			handlers.scheduleQueue.MountAdmin(r)
		}
		if handlers.permissions != nil {
			handlers.permissions.MountAdmin(r)
		}
		if handlers.serviceOps != nil {
			handlers.serviceOps.MountAdminExtra(r)
		}
		if handlers.manualEntry != nil {
			handlers.manualEntry.MountAdminExtra(r)
		}
		if handlers.recharge != nil {
			handlers.recharge.MountAdminRecharges(r)
		}
		if handlers.cpuModels != nil {
			handlers.cpuModels.MountAdminCpuModel(r)
		}
		if handlers.catalogGroupWrite != nil {
			handlers.catalogGroupWrite.MountAdminGroupWrite(r)
		}
		if handlers.catalogReleaseWrite != nil {
			handlers.catalogReleaseWrite.MountAdminProductReleases(r)
		}
		if handlers.catalogApproval != nil {
			handlers.catalogApproval.MountAdminProductApprovals(r)
		}
		if handlers.catalogProductType != nil {
			handlers.catalogProductType.MountAdminProductType(r)
		}
		if handlers.identityExt != nil {
			handlers.identityExt.MountAdmin(r)
		}
		if handlers.upstreamExtra != nil {
			handlers.upstreamExtra.MountAdminExtra(r)
		}
		if handlers.plugin != nil {
			handlers.plugin.MountAdmin(r)
		}
		if handlers.platformArchive != nil {
			handlers.platformArchive.MountAdmin(r)
		}
		if handlers.platformLogQuery != nil {
			handlers.platformLogQuery.MountAdmin(r)
		}
		if handlers.platformDashboard != nil {
			handlers.platformDashboard.MountAdmin(r)
		}
		if handlers.platformDashView != nil {
			handlers.platformDashView.MountAdmin(r)
		}
		if handlers.platformLogClean != nil {
			handlers.platformLogClean.MountAdmin(r)
		}
		if handlers.menuProfiles != nil {
			handlers.menuProfiles.MountAdmin(r)
		}
		if handlers.marketing != nil {
			handlers.marketing.MountAdminMarketing(r)
		}
		if handlers.contentAdminWrite != nil {
			handlers.contentAdminWrite.MountAdminWrite(r)
		}
		if handlers.contentSite != nil {
			handlers.contentSite.MountAdmin(r)
		}
		if handlers.mediaOps != nil {
			handlers.mediaOps.MountAdmin(r)
		}
		if handlers.mediaFiles != nil {
			handlers.mediaFiles.MountAdmin(r)
		}
		if handlers.adminStaff != nil {
			handlers.adminStaff.MountAdmin(r)
		}
		if handlers.mfa != nil {
			handlers.mfa.MountAdmin(r)
			// 代登录签发端单独挂：它与 MountAdmin 分开是为了让两批改动
			// 能各自「先加路由表、再挂载」，中间没有起不来的窗口。
			handlers.mfa.MountAdminLoginAs(r)
		}
		if handlers.contentExtra != nil {
			handlers.contentExtra.MountAdminExtra(r)
		}
		if handlers.smsCore != nil {
			handlers.smsCore.MountAdmin(r)
		}
		if handlers.smsWrite != nil {
			handlers.smsWrite.MountAdmin(r)
		}
		if handlers.smsAdminRead != nil {
			handlers.smsAdminRead.MountAdmin(r)
		}
		if handlers.referral != nil {
			handlers.referral.MountAdmin(r)
		}
		registerLeftovers(r, authAdmin, covered)
	})

	// 开放 API（第三方集成商）：HMAC 签名鉴权，**不是 JWT**。
	//
	// 三个前置条件任一不满足都不挂真实中间件，而是把 27 条路由挂成 503：
	//   - 没配 APP_KEY：解不开密钥密文，所有签名都会"验证失败"——
	//     与其让集成商去查自己的签名算法，不如明确告知服务未就绪；
	//   - 没连 Redis：nonce 去重无处可存，重放保护会静默失效；
	//   - authMgr 为 nil（测试路径）：没有 DB 自然也没有密钥。
	//
	// 此时仍挂 `gate`，因此响应是 503 而不是 404——路由"存在但未就绪"
	// 与"根本没有这个端点"对集成商的含义完全不同。
	// openWiringErr 在分组回调外声明：`api.Group` 的回调签名是
	// `func(chi.Router)`，无法返回值，只能把装配错误带出来再统一上抛。
	var openWiringErr error
	api.Group(func(r chi.Router) {
		openMW, mwErr := buildOpenAPIMiddleware(deps, authMgr)
		if mwErr != nil {
			slog.Warn("开放 API 鉴权不可用：相关路由以 503 提供服务",
				slog.String("reason", mwErr.Error()))
			r.Use(gate)
			mountAllNotWired(r, authOpen)
			return
		}
		// scope 逐路由不同（service:read / network:write / billing:read /
		// sms:read / sms:send），因此每个端点单独包一层 `Require(scope...)`。
		// 统一套一组 scope 会让「只读密钥」意外获得写权限。
		r.Use(gate)
		// 调用记录中间件：补上 `identity_api_call_logs` 唯一的写入方。
		// 在此之前该表无任何写路径，两个列表端点恒为空列表。
		// 它与 open 鉴权同属「需要 DB」的能力，构造失败按装配错误上抛。
		callLog, clErr := buildOpenAPICallLog(deps)
		if clErr != nil {
			openWiringErr = clErr
			return
		}
		if mErr := mountOpenRoutes(r, openMW, callLog, covered, handlers); mErr != nil {
			// 键失配 / 缺 scope 是装配缺陷：上抛让 run() 拒绝启动，
			// 而不是带病上线（红队 M-3）。**不用 panic**——
			// run() 已把 mountAPIRoutes 的错误转成清晰的启动失败日志，
			// panic 会带栈崩溃且跳过优雅关闭（红队 O-5）。
			openWiringErr = mErr
		}
	})
	if openWiringErr != nil {
		return openWiringErr
	}

	// 媒体读取挂在**分组外**：chi 的 `/*` catch-all 在 Group 的 inline mux 里
	// 未能匹配到含子路径的请求（真库冒烟实测：注册成功、covered 已标记、
	// 但 handler 从未被调用，请求落到 registerLeftovers 的 503 桩）。
	// 挂在外层 router 上行为正常（独立 chi 用例已验证）。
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

// requireAdminPermission 构造「管理端路由级权限码」中间件。
//
// 必须紧跟在 captureClaims 之后：它从 context 读 claims，并按请求的
// (method, path) 在 adminRoutePermissions 里查权限码，再用 claims 的
// scopes 判定（`authz.RequireScope` → `Claims.HasPermission`，认超管 `*`）。
//
// **数据源是令牌里的 scopes，不查库**：鉴权在中间件一次完成（性能）；
// 代价是角色变更要到令牌过期（或吊销）才生效。管理员权限变更若需即时生效，
// 应在改角色处吊销该管理员会话（RevokeAllSessions），与既有的「禁用/改密即时
// 下线」口径一致。
//
// 判定分三种：
//   - 自助路由（adminSelfServiceRoutes）→ 直接放行（仅需 admin 令牌）；
//   - 映射表有码 → RequireScope；缺码即 403；
//   - 映射表既无码、也不是自助路由 → **fail-closed 500**（装配遗漏，
//     绝不放行；与仓内「漏装配即拒绝」的既有风格一致）。
//
// 路由匹配用「已注册的 chi 路由模式」而不是 r.URL.Path：映射表键含 `{id}`
// 占位符，只有 RoutePattern() 能给出同样带占位符的模式键。
func requireAdminPermission(mountPrefix string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, ok := claimsFromContext(r.Context())
			if !ok || claims == nil {
				// captureClaims 已拦住缺 claims；走到这里说明中间件顺序错了。
				errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, ""))
				return
			}
			var pattern string
			if rc := chi.RouteContext(r.Context()); rc != nil {
				pattern = rc.RoutePattern()
			}
			if pattern == "" {
				// 无路由上下文 / 未匹配到模式：无法确定权限码，fail-closed。
				errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal,
					"管理端权限校验无法确定路由模式（装配异常）"))
				return
			}
			// RoutePattern() 返回完整路径（含挂载前缀），如 `/api/v1/admin/...`；
			// 映射表键相对 /api/v1，故去掉前缀。缺失前缀说明挂载结构变了。
			key := r.Method + " " + strings.TrimPrefix(pattern, mountPrefix)
			if adminSelfServiceRoutes[key] {
				next.ServeHTTP(w, r)
				return
			}
			code, mapped := adminRoutePermissions[key]
			if !mapped {
				// 装配期应保证每条 admin 路由都有码或登记为自助；
				// 走到这里说明漏登记——按 fail-closed 处理而不是放行。
				errs.WriteProblem(w, r, errs.Newf(errs.CodePLTInternal,
					"管理端路由 %s 未登记权限码（装配缺口）", key))
				return
			}
			if cerr := authz.RequireScope(claims, code); cerr != nil {
				errs.WriteProblem(w, r, cerr)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// buildHandlers 构造九个域的 handler（billing 除外）。
//
// 每个构造器都是 fail-closed 的：依赖为 nil 会直接报错，因此这里每一步都检查
// 并带上装配上下文；返回的错误会让 `run()` 拒绝启动。
// cryptoCfg 是历史数据加密配置（开放 API 密钥密文）。
//
// 从前一直由 `buildOpenAPIMiddleware` 单独从 deps 里取；写路径（创建密钥）
// 也要用它（加密新密钥），因此提升成 buildHandlers 的显式参数，
// 而不是让两处各自去读环境变量——两处读取之间 env 可能被改，
// 那会造出「加密用 A 键、解密用 B 键」的密钥，表现得像随机验签失败。
// frontendURL 是会员端站点根地址（`FRONTEND_URL`），用于代登录链接。
//
// 单独作参数而不是整个 *config.Config：本函数只需要这一个站点值，
// 传整个 Config 会让「哪些配置真正影响 handler 装配」变得不可见。
func buildHandlers(db *sql.DB, authMgr *authz.Manager, jwtCfg config.JWTConfig, revokerStore authz.Revoker, cryptoCfg config.CryptoConfig, redisClient *redis.Client, frontendURL string, mediaCfg config.MediaConfig, paymentCfg config.PaymentConfig) (*apiHandlers, error) {
	h := &apiHandlers{}
	// cipher 被多处复用：MFA 的 TOTP 密钥、settings 的密钥字段、
	// 插件凭据解密。APP_KEY 缺失时这三处各自降级（不挂载/503），
	// 而不是让整个 API 起不来。
	cipher, cipherErr := adapter.NewLaravelCryptCipher(cryptoCfg.AppKey)
	if cipherErr != nil {
		slog.Warn("APP_KEY 未配置或格式非法：MFA/settings/插件凭据相关端点不可用",
			slog.String("reason", cipherErr.Error()))
		cipher = nil
	}

	// ── 限流与动作闸门：有 Redis 用分布式，否则退回进程内 ────────────────
	//
	// **必须显式选择并记录**：进程内实现在多实例部署下会让限额/互斥
	// 放大 N 倍，而这个缺陷不会报错——只是「偶尔能连点两次电源」。
	// 启动日志里写明用的是哪种，运维才可能发现。
	var rateChecker ratelimit.AllowChecker
	var actionGuard svcs.ActionGuard
	if redisClient != nil {
		rlStore, rlErr := adapter.NewRedisRateLimitStore(redisClient)
		if rlErr != nil {
			return nil, rlErr
		}
		dist, dErr := ratelimit.NewDistributed(rlStore, nil)
		if dErr != nil {
			return nil, dErr
		}
		dc, dErr := ratelimit.NewDistributedChecker(dist)
		if dErr != nil {
			return nil, dErr
		}
		rateChecker = dc

		rg, gErr := adapter.NewRedisActionGuard(redisClient)
		if gErr != nil {
			return nil, gErr
		}
		actionGuard = rg
		slog.Info("限流与动作闸门：使用 Redis（多实例正确）")
	} else {
		// 走到这里说明 redisClient 为 nil，即本环境未接 Redis（local / staging）。
		//
		// **prod 不可达此处**：newRevoker 在 cfg.Env == "prod" 时强制连接，
		// 连不上直接启动失败；ApiDeps.Redis 的注释也写明「prod 必非 nil」。
		// 因此不需要在这里再判一次 env —— 一个永远为 false 的分支只会
		// 给人「这里已经防住了」的错觉。真正守住 prod 的是那个连接失败。
		rateChecker = ratelimit.NewMemoryChecker(nil)
		actionGuard = svcs.NewMemoryActionGuard(time.Now)
		slog.Warn("限流与动作闸门：使用进程内实现（单实例有效，多实例会放大 N 倍）")
	}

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
		// 商品目录页需要分组名与服务数；同一个仓储实现两个能力。
		AdminProductDisplay: adminProducts,
		AdminProductSummary: adminProducts,
		ClaimsFrom:          claimsFromContext,
		Runtime:             runtimeBridge,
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

	// 推荐提现写动作（打款确认）：需要仓储 + 幂等外壳 + 审计。
	// 三件缺一不可（fail-closed），因此任一构造失败都应让 API 起不来，
	// 而不是挂一条点了就 500 的端点。
	referralWdRepo, err := adapter.NewFinanceReferralWithdrawalActionRepo(db)
	if err != nil {
		return nil, err
	}
	financeOps, err := adapter.NewFinanceOperationRepo(db)
	if err != nil {
		return nil, err
	}
	financeOpSvc, err := finance.NewOperationService(financeOps)
	if err != nil {
		return nil, err
	}
	referralWdActions, err := finance.NewReferralWithdrawalActionService(
		referralWdRepo, financeOpSvc, referralWdRepo, nil)
	if err != nil {
		return nil, err
	}
	// 推荐提现审批**队列**（GET /admin/referral_withdrawals）。
	//
	// 与上面的三个动作（打款确认 / 审核三态）是**不同的仓储**：
	// 动作走 FinanceReferralWithdrawalActionRepo，列表走
	// FinanceReferralWithdrawalRepo。此前只装配了前者，后者恒为 nil，
	// `MountAdminReferralWithdrawals` 因此在 handler 里返回 404——
	// 而后台列表看不了，运营就无法知道有哪些提现待审，三个动作也就无从使用。
	referralWdListRepo, err := adapter.NewFinanceReferralWithdrawalRepo(db)
	if err != nil {
		return nil, err
	}
	referralWdList, err := finance.NewReferralWithdrawalService(referralWdListRepo)
	if err != nil {
		return nil, err
	}
	h.finance, err = finance.NewHandler(finance.HandlerDeps{
		Accounts:   accounts,
		Ledger:     ledgerQuery,
		ClaimsFrom: claimsFromContext,
		Stuck:      stuckSvc,

		ReferralWithdrawalActions: referralWdActions,
		ReferralWithdrawals:       referralWdList,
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
	// 角色写路径（admin/roles 五条）。仓库已就绪，构造即接线；
	// 构造失败是装配缺陷（仓储 nil 被 fail-closed 拒绝），必须上抛而不是降级。
	roleRepo, err := adapter.NewIdentityRoleRepo(db)
	if err != nil {
		return nil, err
	}
	roleSvc, err := identity.NewRoleService(roleRepo)
	if err != nil {
		return nil, err
	}
	// API 密钥写路径可选装配：**缺 APP_KEY 时只关掉写路由，不关读路由**。
	//
	// 创建密钥必须能加密（明文落库会让开放 API 验签全线失败），因此没有
	// APP_KEY 时 `apiKeyAdmin` 为 nil，Handler 不挂 POST/PATCH/DELETE/call_logs；
	// 而 list / disable / enable 不碰密文，照常可用。
	// 这与「开放 API 整组 503」是不同粒度的降级，理由见 apikey.go 文件头。
	var apiKeyAdmin identity.APIKeyAdmin
	if cryptoCfg.AppKey != "" {
		apiKeyCipher, cerr := adapter.NewLaravelCryptCipher(cryptoCfg.AppKey)
		if cerr != nil {
			return nil, fmt.Errorf("构造 API 密钥加密器失败: %w", cerr)
		}
		apiKeyAdminRepo, rerr := adapter.NewIdentityAPIKeyAdminRepo(db)
		if rerr != nil {
			return nil, rerr
		}
		// 密钥 create / delete 审计：契约要求留痕，此前完全没有。
		// 审计器等不到（DB 写入器构造失败）时传 nil，服务层会打 WARN——
		// 审计缺失不该让整个密钥功能不可用。
		var apiKeyAuditor identity.AuditRecorder
		if aw, aerr := adapter.NewActivityLogWriter(db); aerr == nil {
			if rec, rerr2 := audit.New(aw, nil); rerr2 == nil {
				if bridge, berr := adapter.NewAuditRecorderBridge(rec); berr == nil {
					apiKeyAuditor = bridge
				}
			}
		} else {
			slog.Warn("API 密钥审计适配器构造失败，密钥操作将不写审计",
				slog.String("error", aerr.Error()))
		}
		apiKeyAdmin, err = identity.NewAPIKeyService(identity.APIKeyServiceDeps{
			Repo:    apiKeyAdminRepo,
			Cipher:  apiKeyCipher,
			IsDup:   adapter.IdentityAPIKeyIsDuplicate,
			Auditor: apiKeyAuditor,
		})
		if err != nil {
			return nil, err
		}
	}
	refreshCodec, err := identity.NewHMACRefreshTokenCodec(
		jwtCfg.Secret, jwtCfg.Issuer, jwtCfg.RefreshTTL, time.Now)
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
		VerificationStats:     adminOps,
		UserDetails:           adminOps,
		Verifications:         verifications,
		ClaimsFrom:            claimsFromContext,
		Issuer:                authMgr,
		Revoker:               authMgr,
		RefreshTokens:         refreshCodec,
		APIKeys:               apiKeyRepo,
		APIKeyAdmin:           apiKeyAdmin,
		Roles:                 roleSvc,
		Limiter:               rateChecker,
	})
	if err != nil {
		return nil, err
	}

	// ── identity：认证剩余端点（验证码登录/注册/重置/换绑/刷新令牌/偏好/支付宝）──
	//
	// 依赖链比账户/签名那组复杂：验证码校验、刷新令牌轮换、会话吊销
	// 三者都依赖 JWT 配置，而它只在 run() 里加载过一次——由 `jwtCfg` 传入，
	// 不在这里重新读环境变量（两处读取之间 env 可能被改，会导致
	// 「签发的令牌用另一把密钥签的」这类难查问题）。
	codeSecrets, err := identity.NewCodeSecrets(jwtCfg.Secret)
	if err != nil {
		return nil, err
	}
	authExtraRepo, err := adapter.NewIdentityAuthExtraRepo(db, codeSecrets)
	if err != nil {
		return nil, err
	}
	refreshRevoker, err := adapter.NewRefreshRevocationAdapter(revokerStore)
	if err != nil {
		return nil, err
	}
	clientAuth, err := identity.NewClientAuthServiceWith(
		authExtraRepo, userRepo, authExtraRepo, passwords, revoker)
	if err != nil {
		return nil, err
	}

	refreshSvc, err := identity.NewRefreshTokenService(
		refreshCodec, refreshRevoker, refreshRevoker, userRepo)
	if err != nil {
		return nil, err
	}
	// ── 验证码投递：挑战写入 + 短信/邮件 ──────────────────────────────
	//
	// 此前 CodeSender 恒为 nil，发码端点一律 422「未接入」，而 register /
	// login-by-code / password-reset **都强制校验验证码**——等于这三个端点
	// 实际全不可用。校验端（Verify）与挑战表早就齐了，缺的只是「生成 + 落库 +
	// 投递」这一条写路径。
	//
	// 两个渠道各自独立降级：只配了短信网关时可发短信码，邮件渠道仍返回「未接入」；
	// 两者都没配则不构造 CodeSender（保持原先的显式拒绝，而不是造一个必然失败的对象）。
	codeSender, csErr := buildCodeDeliverySender(db, codeSecrets, mediaCfg)
	if csErr != nil {
		return nil, csErr
	}
	h.authExtra, err = identity.NewAuthExtraHandler(identity.AuthExtraDeps{
		Base:          h.identity,
		Auth:          clientAuth,
		Refresh:       refreshSvc,
		RefreshTokens: refreshCodec,
		Prefs:         authExtraRepo,
		Alipay:        authExtraRepo,
		CodeSender:    codeSender,
		// Captcha 为 nil：返回 enabled:false, provider:none（契约合法值）。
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
		AdminSummary:   contentAdmin,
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
		Stats:          supplierRepo,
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
	// **账单锁**：注入 Redis 客户端时必须用跨实例的 RedisBillingLock，否则多实例
	// 会同时给同一张账单扣款（ADP-LOCK-03）。仅在未配置 Redis（local）时退回进程内锁。
	var billingLocks billing.LockManager
	if redisClient != nil {
		rl, lErr := adapter.NewRedisBillingLock(redisClient)
		if lErr != nil {
			return nil, lErr
		}
		billingLocks = rl
		slog.Info("账单锁：使用 Redis（多实例正确）")
	} else {
		billingLocks = adapter.NewMemoryBillingLock()
		slog.Warn("账单锁：使用进程内实现（单实例有效，多实例会重复扣款）")
	}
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
	billingBalance, err := adapter.NewBalanceBridge(db, accounts, ledgerSvc, debitLots)
	if err != nil {
		return nil, err
	}

	// ── 易支付（yipay）：生产实际网关 ──────────────────────────────────
	//
	// 旧库 `plugins/gateways/` 只有 ali_pay / yi_pay / demo_pay，**没有**
	// 微信支付插件；微信的唯一在线入口是易支付的 `payment_type=wxpay`。
	// 因此这里的客户端承载支付下单、查询、混付预下单与回调验签四件事。
	//
	// **凭据来自插件表，不是环境变量**：商户号与签名方式在
	// `plugin_integration_plugin_configs.config_json`，密钥/私钥在
	// `platform_secrets`（整块 JSON 密文，用 APP_KEY 解开）。
	//
	// 装配口径：
	//   - 插件未安装/未启用 → `Load` 返回 (nil,nil)，网关保持未接入，
	//     端点继续返回 501/409（不是错误，是本部署没接支付）；
	//   - 配置不完整 → 客户端 `Configured()==false`，同样不接线；
	//   - 配置完整 → 装配 PaymentService（纯网关）、MixGatewayBridge
	//     （混付与充值共用）与回调验签器。
	//
	// 位置选在这里是因为依赖刚好齐备（账单仓储、锁、审计、余额桥），
	// 而支付与充值两条装配链都在其下游，可以共用同一个 bridge。
	//
	// **惰性加载**：`buildYipayClient` 只登记「如何读配置」，首次真正发单/
	// 验签时才查库。装配期不触网是本仓的既有约定（`TestBuildHandlersWithLazyDB`
	// 用不拨号的连接池构造全部 handler），且生产启动期少一次未必必要的往返。
	yipayClient, yipayErr := buildYipayClient(db, cipher, paymentCfg)
	if yipayErr != nil {
		// 结构性装配错误（无法构造加载器）直接拒启。
		return nil, yipayErr
	}
	var yipayGateway billing.GatewayPayer
	var yipayBridge *adapter.MixGatewayBridge
	yipayPaymentRepo, yperr := adapter.NewBillingPaymentRepo(db)
	if yperr != nil {
		return nil, yperr
	}
	if yipayClient != nil {
		svc, perr := billing.NewPaymentService(
			yipayPaymentRepo, billingInvoices, billingLocks, billingAuditor, yipayClient)
		if perr != nil {
			return nil, perr
		}
		br, berr := adapter.NewMixGatewayBridge(svc, adapter.NewYipayPrecreator(yipayClient))
		if berr != nil {
			return nil, berr
		}
		yipayGateway, yipayBridge = svc, br
	}

	// ── 滞留回补重放（运维能力）──────────────────────────────────────
	//
	// 服务层与适配器早已齐备，此前只是没装配，端点因此恒 503。
	// 重放依赖余额回补通道（billingBalance），而它在上面才构造完成，
	// 因此这里用字段赋值补上，而不是塞进前面的 NewHandler 调用。
	pendingReplayRepo, err := adapter.NewFinanceStuckReplayRepo(db)
	if err != nil {
		return nil, err
	}
	replayer, err := adapter.NewFinanceBalanceReplayer(billingBalance)
	if err != nil {
		return nil, err
	}
	// auditor 用仓储自身：它已实现 RecordOps（写 platform_activity_logs）。
	// 重放是资金写动作，审计缺失必须让构造失败而不是静默不记。
	stuckReplay, err := finance.NewStuckReplayService(
		pendingReplayRepo, financeOpSvc, replayer, pendingReplayRepo)
	if err != nil {
		return nil, err
	}
	if sErr := h.finance.SetStuckReplay(stuckReplay); sErr != nil {
		return nil, sErr
	}

	// ── 手工调账（双人复核）──────────────────────────────────────────
	//
	// 三件：调账单仓储（迁移 000049）、账户服务（改余额）、台账写入（留痕）。
	// 台账写入用 LedgerService.Write：它要求 AccountLock（ApplyDelta 在
	// 同一事务里构造并传入），从而保证 balance_after 以加锁时刻余额为准。
	adjRepo, err := adapter.NewFinanceAdjustmentRepo(db)
	if err != nil {
		return nil, err
	}
	adjustmentSvc, err := finance.NewManualAdjustmentService(adjRepo, nil)
	if err != nil {
		return nil, err
	}
	adjustmentExec, err := finance.NewAdjustmentExecutor(adjustmentSvc, accounts,
		func(ctx context.Context, e *finance.LedgerEntry, lock *finance.AccountLock) (uint64, error) {
			return ledgerSvc.Write(ctx, e, lock)
		}, pendingReplayRepo, nil)
	if err != nil {
		return nil, err
	}
	h.finance.SetAdjustments(adjustmentExec)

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
	// ── 履约编排（支付 → 开通）────────────────────────────────────────
	//
	// 此前 `NewActivateService` 只在测试里被构造（R1）：代码、测试都在，
	// 但装配层对 Activat/Fulfill/Provisioner 零命中，支付成功后从不发生
	// 开通/续费/到期延长。这里把四个依赖接齐：
	//   FulfillmentService（账单履约标记）
	//   BillingProvisioner（billing → catalog/provisioning 跨域桥）
	//   BillingInvoiceRepo（事务内行锁重读账单）
	//   BillingTxRunner（重读与开通同事务）
	billingFulfillment, ferr := billing.NewFulfillmentService(billingInvoices)
	if ferr != nil {
		return nil, ferr
	}
	billingProvisioner, perr := adapter.NewBillingProvisioner(db, billingTxRunner)
	if perr != nil {
		return nil, perr
	}
	billingActivate, aerr := billing.NewActivateService(
		billingProvisioner, billingFulfillment, billingOrders, billingInvoices, billingTxRunner)
	if aerr != nil {
		return nil, aerr
	}
	// 入账后分流：购买账单 → 开通；充值账单 → 不做（加余额已在入账事务内完成）。
	// 两条支付链路（余额 / 回调）共用同一个分派器，避免口径漂移。
	afterPaid := newAfterPaidDispatcher(billingActivate, billingInvoices)
	if serr := billingPaySvc.SetAfterPaid(afterPaid); serr != nil {
		return nil, serr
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
	// 验签器是真实网关实现：支付宝 RSA2 / 微信 APIv3。未配置的渠道仍
	// fail-closed（`billing.ErrCallbackUnavailable` → 5xx），不会因缺密钥
	// 而接受任何伪造回调。密钥材料解析失败会让本函数返回错误，拒绝启动。
	billingCallbackRepo, err := adapter.NewBillingCallbackRepo(db)
	if err != nil {
		return nil, err
	}
	paymentVerifier, err := adapter.NewPaymentCallbackVerifier(paymentCfg)
	if err != nil {
		return nil, err
	}
	billingCallbackSvc, err := billing.NewCallbackService(billingCallbackRepo, paymentVerifier)
	if err != nil {
		return nil, err
	}
	// 回调入账：验签只回答「报文可信」，入账还要「支付单 → 账单」两条行锁。
	// 入账成功后再触发履约（Activate）；开通失败不回滚入账，由兜底重试处理。
	billingPaymentSettleRepo, err := adapter.NewBillingPaymentRepo(db)
	if err != nil {
		return nil, err
	}
	billingSettlement, err := billing.NewCallbackSettlementService(
		billingPaymentSettleRepo, billingInvoices, billingInvoices, billingTxRunner, billingAuditor)
	if err != nil {
		return nil, err
	}
	if serr := billingSettlement.SetAfterPaid(afterPaid); serr != nil {
		return nil, serr
	}

	// ── 充值到账（与购买入账共用回调入口）────────────────────────────
	//
	// 回调链路只有**一个**已验签入口；在入账前按 `invoice.type` 分流：
	// 购买账单去 `billingSettlement`（开通服务），充值账单去
	// `rechargeSettlement`（加余额 + 台账 + 充值凭证）。
	//
	// 充值入账的后半段在**入账服务内**完成，因此它的 afterPaid 为空——
	// 这也是为什么不能用购买入账代收充值：那会把没有 product_id 的账单
	// 送进开通流程，失败后打成「待退款」。
	rechargeRecordRepo, rerr := adapter.NewBillingRechargeRecordRepo(db, billingPaymentSettleRepo)
	if rerr != nil {
		return nil, rerr
	}
	// 混付入账：账单先被余额预扣一部分、网关收差额，回调只带回差额。
	// 注入反查能力后，金额恒等式变成「余额预扣 + 网关实收 == 尚欠」，
	// 纯网关（预扣为 0）退化成原来的严格相等。
	if perr := billingSettlement.WithPrepaidReader(rechargeRecordRepo); perr != nil {
		return nil, perr
	}
	balanceCredit, cerr := adapter.NewBalanceCreditAdapter(accounts, ledgerSvc, debitLots, finance.CurrencyCNY)
	if cerr != nil {
		return nil, cerr
	}
	rechargeSettlement, rserr := billing.NewRechargeSettlementService(
		rechargeRecordRepo, balanceCredit, billingTxRunner, billingAuditor)
	if rserr != nil {
		return nil, rserr
	}
	rechargeSettler, cserr := billing.NewRechargeSettler(rechargeSettlement)
	if cserr != nil {
		return nil, cserr
	}
	splitSettlement, sserr := billing.NewSplitSettlement(
		rechargeRecordRepo, billingSettlement, rechargeSettler)
	if sserr != nil {
		return nil, sserr
	}

	// 限流器与实名回调同源（prod 为 Redis 分布式）：
	// 支付回调是公开入口，不限流等于让伪造请求免费消耗验签与审计写入。
	h.callback, err = billing.NewCallbackHandler(billing.CallbackDeps{
		Callbacks:  billingCallbackSvc,
		Settlement: splitSettlement,
		Limiter:    rateChecker,
	})
	if err != nil {
		return nil, err
	}

	// 易支付验签器注册：客户端已在「易支付（yipay）」装配块里构造，
	// 这里只把它挂进回调分派器。惰性客户端在真正求值前无法回答「是否可用」，
	// 注册后由 `Verify` 在求值时自行 fail-closed（5xx），
	// 与未配置支付宝/微信同口径。
	if yipayClient != nil {
		if registerErr := registerYipayCallbackVerifier(paymentVerifier, yipayClient); registerErr != nil {
			return nil, registerErr
		}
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
	// ── 管理端营销组（列表 + 新建）──────────────────────────────────
	marketingGroupRepo, err := adapter.NewCatalogMarketingGroupRepo(db)
	if err != nil {
		return nil, err
	}
	marketingGroupSvc, err := catalog.NewMarketingGroupService(marketingGroupRepo, marketingGroupRepo)
	if err != nil {
		return nil, err
	}
	h.marketingGroups, err = catalog.NewMarketingGroupHandler(catalog.MarketingGroupDeps{
		Groups: marketingGroupSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}
	// ── 管理端 catalog 写（商品 CRUD / 属性 Schema / 控制台模板）──────────
	catalogWriteRepo, err := adapter.NewCatalogWriteRepo(db)
	if err != nil {
		return nil, err
	}
	catalogAttrRepo, err := adapter.NewCatalogAttributeRepo(db)
	if err != nil {
		return nil, err
	}
	catalogTplRepo, err := adapter.NewCatalogTemplateRepo(db)
	if err != nil {
		return nil, err
	}
	catalogProdSvc, err := catalog.NewProductWriteService(catalogWriteRepo)
	if err != nil {
		return nil, err
	}
	catalogSchemaSvc, err := catalog.NewAttributeSchemaService(catalogAttrRepo)
	if err != nil {
		return nil, err
	}
	catalogTplSvc, err := catalog.NewExperienceTemplateService(catalogTplRepo)
	if err != nil {
		return nil, err
	}
	h.catalogWrite, err = catalog.NewAdminWriteHandler(catalog.AdminWriteDeps{
		Products:   catalogProdSvc,
		Schemas:    catalogSchemaSvc,
		Templates:  catalogTplSvc,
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

	// ── sms 资源包（只读；不依赖上游短信网关）──────────────────────────
	smsPackRepo, err := adapter.NewSmsPackageRepo(db)
	if err != nil {
		return nil, err
	}
	smsPackSvc, err := sms.NewPackageService(smsPackRepo, nil)
	if err != nil {
		return nil, err
	}
	// 资源包购买：placer 未接入时端点返回 501（不伪造账单）。
	// 本部署尚未接入 billing 的下单链路，因此传 nil——
	// 端点仍挂载并给出明确说明，而不是从路由表消失。
	packageOrderSvc, poErr := sms.NewPackageOrderService(smsPackRepo, nil)
	if poErr != nil {
		return nil, poErr
	}
	h.smsPackageOrders, err = sms.NewPackageOrderHandler(sms.PackageOrderDeps{
		Orders: packageOrderSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}
	h.smsPackages, err = sms.NewPackageHandler(sms.PackageDeps{
		Packs: smsPackSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── sms 账户与签名（5 个只读端点）──────────────────────────────────
	smsAccRepo, err := adapter.NewSmsAccountRepo(db)
	if err != nil {
		return nil, err
	}
	smsBalRepo, err := adapter.NewSmsBalanceRepo(db)
	if err != nil {
		return nil, err
	}
	smsSigRepo, err := adapter.NewSmsSignatureRepo(db)
	if err != nil {
		return nil, err
	}
	smsUserRepo, err := adapter.NewSmsUserBriefRepo(db)
	if err != nil {
		return nil, err
	}
	smsAccSvc, err := sms.NewAccountService(smsAccRepo, smsBalRepo, nil)
	if err != nil {
		return nil, err
	}
	smsSigSvc, err := sms.NewSignatureService(smsSigRepo, smsUserRepo)
	if err != nil {
		return nil, err
	}
	// 签名/模板概览的只读仓储：提前构造，供 sms.NewHandler 注入（
	// 该 handler 的 MountAdmin 里挂着两条 summary 路由）。
	smsStatsRepo, err := adapter.NewSmsAdminReadRepo(db)
	if err != nil {
		return nil, err
	}
	h.smsCore, err = sms.NewHandler(sms.Deps{
		Accounts:   smsAccSvc,
		Signatures: smsSigSvc,
		// AccessInfoConfig 空值即用包内默认（开放 API 根地址与文档 URL）。
		AccessInfo: sms.NewAccessInfoService(sms.AccessInfoConfig{}),
		ClaimsFrom: claimsFromContext,
		Stats:      smsStatsRepo,
	})
	if err != nil {
		return nil, err
	}

	// ── sms 模板与消息（7 个只读端点）────────────────────────────────
	// 与账户/签名**共用同一个只读仓储**（`SMSReadRepo`）：
	// 拆成两个仓储会重复实现「按租户过滤 + 列裁剪」这套安全逻辑。
	smsReadRepo, err := adapter.NewSMSReadRepo(db)
	if err != nil {
		return nil, err
	}
	smsTemplateSvc, err := sms.NewTemplateReadService(smsReadRepo)
	if err != nil {
		return nil, err
	}
	smsMessageSvc, err := sms.NewMessageReadService(smsReadRepo)
	if err != nil {
		return nil, err
	}
	h.smsRead, err = sms.NewReadHandler(sms.ReadDeps{
		Templates:  smsTemplateSvc,
		Messages:   smsMessageSvc,
		ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── referral 域只读（3 个 client 列表 + 1 个 admin 概览）─────────────
	//
	// 本批**不含** overview（client）与 POST withdrawals：两者都依赖
	// `referral_accounts`（推荐账户余额真源），该表在 db/migrations 全目录
	// 零命中（000021_referral.up.sql:38-42 已记录缺口）。
	// 因此那两条 spec 仍为 `x-implemented: false`，运行期 404。
	referralRepo, err := adapter.NewReferralReadRepo(db)
	if err != nil {
		return nil, err
	}
	// 会员概览与提现申请依赖 `referral_accounts`（迁移 000045）。
	// 三件能力各自独立构造：任一环节缺失时对应端点不挂载（404），
	// 而不是让整个 referral 域起不来。
	referralMemberRepo, err := adapter.NewReferralMemberOverviewRepo(db)
	if err != nil {
		return nil, err
	}
	referralWriteRepo, err := adapter.NewReferralWithdrawalWriteRepo(db)
	if err != nil {
		return nil, err
	}
	referralAccountRepo, err := adapter.NewReferralAccountRepo(db)
	if err != nil {
		return nil, err
	}
	referralBalanceAuditor, err := adapter.NewReferralBalanceAuditor(db)
	if err != nil {
		return nil, err
	}
	// finance 侧的推荐余额服务：提现申请要它搬「可提现 → 处理中」。
	financeReferralSvc, err := finance.NewReferralService(referralAccountRepo, referralBalanceAuditor)
	if err != nil {
		return nil, err
	}
	referralLedgerBridge, err := adapter.NewReferralLedgerBridge(financeReferralSvc)
	if err != nil {
		return nil, err
	}
	referralSvc, err := referral.NewService(referral.ServiceDeps{
		Rewards:        referralRepo,
		Ledger:         referralRepo,
		Withdrawals:    referralRepo,
		Admin:          referralRepo,
		Member:         referralMemberRepo,
		MemberWrite:    referralWriteRepo,
		WithdrawLedger: referralLedgerBridge,
	})
	if err != nil {
		return nil, err
	}
	h.referral, err = referral.NewHandler(referral.Deps{
		Service:       referralSvc,
		ClaimsFrom:    claimsFromContext,
		InviteBaseURL: frontendURL,
	})
	if err != nil {
		return nil, err
	}

	// ── services 域（26 个端点）─────────────────────────────────────────
	//
	// 依赖链最深的一组：续费下单需要 billing 的订单/账单/事务/幂等四个适配器，
	// 运行态（连接/监控/模块）需要 provisioning 仓储。
	//
	// **MemberDiscounter 有意传 nil**：会员等级 × 营销组的归属链在 Go 侧
	// 没有读取实现（`marketing_product_groups` 无 sqlc 查询），强行实现只能
	// 靠猜哪张表是「营销组」。域层已按「无会员折扣」处理（member_discount 恒 0），
	// 补齐后只需换这一处注入，域层无需改动。
	svcRepo, err := adapter.NewServicesRepo(db)
	if err != nil {
		return nil, err
	}
	provisioningRepo, err := adapter.NewProvisioningRepo(db)
	if err != nil {
		return nil, err
	}
	svcRuntime, err := adapter.NewServicesRuntimeRepo(provisioningRepo)
	if err != nil {
		return nil, err
	}
	svcPricing, err := adapter.NewServicesPricingRepo(db)
	if err != nil {
		return nil, err
	}
	svcUpdate, err := svcs.NewUpdateUseCase(svcRepo, svcRepo, time.Now)
	if err != nil {
		return nil, err
	}
	svcAutoRenew, err := svcs.NewAutoRenewUseCase(svcRepo, svcRepo, time.Now)
	if err != nil {
		return nil, err
	}
	svcConn, err := svcs.NewConnectionUseCase(svcRepo, svcRuntime)
	if err != nil {
		return nil, err
	}
	svcMetrics, err := svcs.NewMetricsUseCase(svcRepo, svcRuntime, time.Now)
	if err != nil {
		return nil, err
	}
	svcModule, err := svcs.NewModuleStatusUseCase(svcRepo, svcRuntime)
	if err != nil {
		return nil, err
	}
	svcAudit, err := adapter.NewServicesAuditRepo(db)
	if err != nil {
		return nil, err
	}
	svcHostnames, err := svcs.NewHostnameBatchUseCase(svcRepo, svcRepo, time.Now, svcAudit)
	if err != nil {
		return nil, err
	}
	// 续费下单：复用 billing 的订单/账单/事务/幂等
	finOpRepo, err := adapter.NewFinanceOperationRepo(db)
	if err != nil {
		return nil, err
	}
	finOpSvc, err := finance.NewOperationService(finOpRepo)
	if err != nil {
		return nil, err
	}
	createIdem, err := adapter.NewBillingCreateIdempotency(finOpSvc)
	if err != nil {
		return nil, err
	}
	svcPlacer, err := adapter.NewServicesOrderPlacer(
		billingOrders, billingInvoices, billingTxRunner, createIdem, time.Now)
	if err != nil {
		return nil, err
	}
	svcCoupon, err := adapter.NewServicesCouponBridge(db)
	if err != nil {
		return nil, err
	}
	svcFirstOrder, err := adapter.NewServicesFirstOrderChecker(dbgen.New(db))
	if err != nil {
		return nil, err
	}
	svcRenewal, err := svcs.NewRenewalUseCase(&svcs.RenewalDeps{
		Services:  svcRepo,
		Pricing:   svcPricing,
		Coupons:   svcCoupon,
		Discounts: svcCoupon,
		First:     svcFirstOrder,
		Placer:    svcPlacer,
		Clock:     time.Now,
	})
	if err != nil {
		return nil, err
	}
	h.services, err = svcs.NewHandler(svcs.Deps{
		Update:        svcUpdate,
		AutoRenew:     svcAutoRenew,
		Connection:    svcConn,
		Metrics:       svcMetrics,
		ModuleStatus:  svcModule,
		Renewal:       svcRenewal,
		HostnameBatch: svcHostnames,
		ClaimsFrom:    claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── sms 写路径（签名/模板/渠道/路由/发放/设置）──────────────────────
	//
	// 一个 SmsWriteRepo 实现了 6 个写仓储接口（签名/模板/渠道/发放/账户/定价），
	// 它们共享同一组表与事务语义，拆成 6 个适配器只会重复实现「按租户过滤」。
	smsWriteRepo, err := adapter.NewSmsWriteRepo(db)
	if err != nil {
		return nil, err
	}
	// 控制台测试发送的三件依赖：仓储 / 上游网关 / 号码加密与哈希。
	//
	// 三者任一缺失时该端点 501「能力未接入」，其余短信端点照常——
	// 测试发送不是核心链路，不该因为它拖垮 40+ 条已有端点。
	smsTestRepo, err := adapter.NewSmsTestSendRepo(db)
	if err != nil {
		return nil, err
	}
	var smsTestSender sms.TestSender
	if strings.TrimSpace(mediaCfg.SmsGatewayURL) != "" {
		sender, senderErr := adapter.NewGatewayTestSender(adapter.SMSSenderConfig{
			URL:   mediaCfg.SmsGatewayURL,
			Token: mediaCfg.SmsGatewayToken,
		})
		if senderErr != nil {
			slog.Warn("短信测试发送不可用：网关配置非法（端点将以 501 拒绝）",
				slog.String("error", senderErr.Error()))
		} else {
			smsTestSender = sender
		}
	}
	var smsPhoneHasher sms.PhoneHasher
	if hasher, hasherErr := adapter.NewPhoneHMACHasher(cryptoCfg.AppKey); hasherErr != nil {
		slog.Warn("短信测试发送不可用：号码哈希密钥不可用",
			slog.String("error", hasherErr.Error()))
	} else {
		smsPhoneHasher = hasher
	}
	// 守卫必须注入：不注入时模板创建/修改、签名删除等会员核心端点运行时 500，
	// 而这些端点已标 x-implemented: true（SMS-ASSEMBLY-GUARDS-03）。
	smsWriteGuards, err := adapter.NewSmsClientWriteRepo(db)
	if err != nil {
		return nil, err
	}
	// 全局「允许租户提交模板」开关走 platform/settings。settings 服务在
	// 后面才构造（它依赖 cipher），这里提前建一份同参数的实例供 sms 域使用。
	// 两份实例共享同一个 Repo 与 Cipher，行为一致；不合并是因为后面那份
	// 还绑定了自己的 HTTP handler，提前合并会让装配顺序更难读。
	smsSettingsRepo, err := adapter.NewSettingsRepo(db)
	if err != nil {
		return nil, err
	}
	smsSettingsSvc, err := platformsettings.NewService(platformsettings.ServiceDeps{
		Repo:   smsSettingsRepo,
		Cipher: cipher,
	})
	if err != nil {
		return nil, err
	}
	smsGlobalSettings, err := adapter.NewSmsGlobalSettings(smsSettingsSvc)
	if err != nil {
		return nil, err
	}

	smsWriteSvc, err := sms.NewWriteService(sms.WriteDeps{
		Signatures:  smsWriteRepo,
		Templates:   smsWriteRepo,
		Channels:    smsWriteRepo,
		Grants:      smsWriteRepo,
		Accounts:    smsWriteRepo,
		Pricing:     smsWriteRepo,
		TestStore:   smsTestRepo,
		TestSender:  smsTestSender,
		PhoneHasher: smsPhoneHasher,
		PhoneCipher: cipher,
		Guards:      smsWriteGuards,
		// 平台免审核模板写路径（同一个仓储）。
		PlatformTemplates: smsWriteRepo,
		// 全局开关走 platform/settings（跨域经 adapter 接缝）。
		GlobalSettings: smsGlobalSettings,
	})
	if err != nil {
		return nil, err
	}
	h.smsWrite, err = sms.NewWriteHandler(sms.WriteHandlerDeps{
		Service:    smsWriteSvc,
		ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	smsEventRepo, err := adapter.NewSmsClientEventRepo(db)
	if err != nil {
		return nil, err
	}
	smsEventSvc, err := sms.NewClientEventService(smsEventRepo)
	if err != nil {
		return nil, err
	}
	h.smsEvents, err = sms.NewClientEventHandler(sms.ClientEventHandlerDeps{
		Service:    smsEventSvc,
		ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── sms 管理端只读（10 条：账户/模板/监控/渠道/路由/定价）──────────────
	smsAdminReadRepo, err := adapter.NewSmsAdminReadRepo(db)
	if err != nil {
		return nil, err
	}
	smsAdminReadSvc, err := sms.NewAdminReadService(sms.AdminReadDeps{
		Accounts:  smsAdminReadRepo,
		Users:     smsUserRepo,
		Templates: smsAdminReadRepo,
		Monitor:   smsAdminReadRepo,
		Channels:  smsAdminReadRepo,
		Routes:    smsAdminReadRepo,
		Pricing:   smsAdminReadRepo,
		// 账户详情的四个扩展块（防刷/智能检查/资源包/扣费）。
		Detail: smsAdminReadRepo,
	})
	if err != nil {
		return nil, err
	}
	h.smsAdminRead, err = sms.NewAdminReadHandler(sms.AdminReadHandlerDeps{
		Service:    smsAdminReadSvc,
		ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── 管理端员工管理（6 条）──────────────────────────────────────────
	staffRepo, err := adapter.NewIdentityAdminStaffRepo(db)
	if err != nil {
		return nil, err
	}
	staffSvc, err := identity.NewAdminStaffService(staffRepo, passwords, revoker)
	if err != nil {
		return nil, err
	}
	h.adminStaff, err = identity.NewAdminStaffHandler(identity.AdminStaffHandlerDeps{
		Staff:      staffSvc,
		ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── 管理端双因素认证 + 代登录 ───────────────────────────────────────
	//
	// 依赖分两类：
	//   - DB（IdentityMFARepo）：TOTP 密钥三列、代登录审计
	//   - Redis（IdentityMFAStore）：绑定草稿（TTL 600s）、登录挑战（5min）、
	//     代登录兑换码（TTL 120s）——这三者都是**短寿命一次性状态**，
	//     放 DB 会让每张表都带上大量过期行，放 Redis 更合适
	//
	// TOTP 密钥必须加密落库（`MFAEncryptor`），复用与 API 密钥同一个
	// `LaravelCryptCipher`——两者都是「用 APP_KEY 加密的短字符串」。
	if cipher == nil {
		slog.Warn("MFA 不可用：APP_KEY 未配置或格式非法")
	} else {
		mfaRepo, mfaErr := adapter.NewIdentityMFARepo(db)
		if mfaErr != nil {
			return nil, mfaErr
		}
		var mfaStore *adapter.IdentityMFAStore
		if redisClient != nil {
			mfaStore, mfaErr = adapter.NewIdentityMFAStore(redisClient)
			if mfaErr != nil {
				return nil, mfaErr
			}
		} else {
			slog.Warn("MFA 不可用：未连接 Redis（绑定草稿与登录挑战无处存放）")
		}
		if mfaStore != nil {
			mfaSvc, mfaSvcErr := identity.NewMFAService(identity.MFAServiceDeps{
				Repo:      mfaRepo,
				Accounts:  adminRepo,
				Cipher:    cipher,
				Passwords: passwords,
				Setup:     mfaStore,
				Issuer:    "caiwu",
			})
			if mfaSvcErr != nil {
				return nil, mfaSvcErr
			}
			// 代登录链接必须指向真实的会员端页面。此前这里硬编码传 ""
			// 且没有读配置，导致签发端点一调就 500（`CLIENT_CONSOLE_URL 未配置`）
			// ——配置项本身也从不存在。复用 `FRONTEND_URL`（SiteConfig.FrontendURL，
			// 语义就是「会员端站点根地址」），未配置时该端点返回明确的 503，
			// 而不是拼出一个指向不存在页面的链接。
			consoleURL, cuErr := adapter.NewStaticConsoleURL(frontendURL)
			if cuErr != nil {
				return nil, cuErr
			}
			loginAsSvc, laErr := identity.NewLoginAsService(identity.LoginAsServiceDeps{
				Codes:   mfaStore,
				Users:   userRepo,
				Console: consoleURL,
				Auditor: mfaRepo,
			})
			if laErr != nil {
				return nil, laErr
			}
			// **把 MFA 回注进 AdminService**：否则已启用双因素的管理员走
			// POST /admin/auth/login 时，Login 会在「MFAEnabled 但 mfa==nil」
			// 分支以 500 拒绝（按设计不降级为单因子）——等于远程锁死了
			// 启用了 MFA 的管理员。MFA 依赖 Redis 与 APP_KEY，构造晚于
			// AdminService，因此只能在此处补装。
			if aerr := admins.AttachMFA(mfaSvc, mfaStore); aerr != nil {
				return nil, aerr
			}
			h.mfa, err = identity.NewMFAHandler(identity.MFAHandlerDeps{
				Base:         h.identity,
				MFA:          mfaSvc,
				LoginAs:      loginAsSvc,
				LoginAsIssue: loginAsSvc,
				Limiter:      rateChecker,
			})
			if err != nil {
				return nil, err
			}
		}
	}

	// ── 平台能力：后台任务 → 数据库运维 ─────────────────────────────────
	//
	// 后台任务是**基础设施**：数据库备份、插件扫描/升级、日志清理都复用它。
	// 一个 Service 实例被多个域共享（共享的是连接池与时钟，不是状态）。
	bgRepo, err := adapter.NewBackgroundTaskRepo(db)
	if err != nil {
		return nil, err
	}
	bgSvc, err := background.NewService(bgRepo, nil)
	if err != nil {
		return nil, err
	}
	// API 只负责「创建任务」，执行者是独立的 `cmd/worker` 进程。
	// 两者共用同一张表：API 写 pending，worker 认领并写终态。
	//
	// **部署时必须同时运行 worker**，否则任务会停在 pending。
	// 当前 worker 已注册的处理器：日志清理（真实执行）、数据库备份/优化
	// （明确标失败，缺 mysqldump 与对象存储）；插件扫描/升级与媒体迁移
	// 还没有执行实现，会被 worker 判为「无处理器」并标失败。
	slog.Info("后台任务由独立 worker 进程执行；未部署 worker 时任务会停在 pending")

	// ── services 插件类端点（电源/重装/VNC/NAT/安全组/流量包/升级）──────
	//
	// 这一组全部依赖 plugincall.Client：数据与副作用都在第三方插件侧。
	// **凭据从 platform_secrets 读**（与 API 密钥同一个 Laravel 信封）。
	upstreamTargetRepo, err := adapter.NewServicesUpstreamTargetRepo(db)
	if err != nil {
		return nil, err
	}
	opRecorder, err := adapter.NewServicesOperationRecorder(db)
	if err != nil {
		return nil, err
	}
	var pluginClient *plugincall.Client
	if cipher != nil {
		secretRepo, sErr := adapter.NewPluginSecretRepo(db, cipher)
		if sErr != nil {
			return nil, sErr
		}
		pluginClient, sErr = plugincall.NewClient(plugincall.Options{Secrets: secretRepo})
		if sErr != nil {
			return nil, sErr
		}
	} else {
		slog.Warn("services 插件端点将返回 503：APP_KEY 未配置（插件凭据无法解密）")
	}

	// **APP_KEY 缺失时整块跳过 services 插件用例的构造**。
	//
	// 这些用例对 plugincall.Client 是 fail-closed 的（Client 为 nil 直接拒绝
	// 构造，见 internal/services/power.go），而此前装配层仍然传 nil 去构造——
	// 于是「APP_KEY 是可选项、缺了只让相关端点降级」的设计意图被推翻：
	// 整个 API 在 buildHandlers 阶段返回错误、run() 直接退出。
	//
	// 正确形态：handler 保持 nil（挂载处已有 nil 判断），未注册的路由在
	// mountAPIRoutes 里落到 503 桩。这样既守住了 fail-closed（不伪造成功），
	// 又保住了「其它端点照常可用」。
	if pluginClient == nil {
		// APP_KEY 缺失：services 的插件类端点不构造（handler 保持 nil，
		// 挂载处判空后落到 503 桩），其余端点照常可用。
		slog.Warn("services 插件类端点将返回 503：跳过构造（APP_KEY 未配置）")
	}

	// APP_KEY 缺失时（pluginClient == nil）整块跳过：这些用例对
	// plugincall.Client 是 fail-closed 的，传 nil 会直接构造失败，
	// 让「APP_KEY 可选」的设计意图变成「整个 API 起不来」。
	// 跳过时 handler 保持 nil，挂载处判空后落到 503 桩。
	if pluginClient != nil {
		powerUC, err := svcs.NewPowerUseCase(&svcs.PowerDeps{
			Services: svcRepo, Targets: upstreamTargetRepo, Recorder: opRecorder,
			Client: pluginClient, Guard: actionGuard, Clock: time.Now,
		})
		if err != nil {
			return nil, err
		}
		passwordUC, err := svcs.NewPasswordResetUseCase(&svcs.PasswordResetDeps{
			Services: svcRepo, Targets: upstreamTargetRepo, Recorder: opRecorder,
			Client: pluginClient, Clock: time.Now,
		})
		if err != nil {
			return nil, err
		}
		h.servicesPower, err = svcs.NewPowerHandler(svcs.PowerHandlerDeps{
			Power: powerUC, PasswordReset: passwordUC, ClaimsFrom: claimsFromContext,
		})
		if err != nil {
			return nil, err
		}

		reinstallOptsUC, err := svcs.NewReinstallOptionsUseCase(&svcs.ReinstallOptionsDeps{
			Services: svcRepo, Targets: upstreamTargetRepo, Client: pluginClient, Clock: time.Now,
		})
		if err != nil {
			return nil, err
		}
		reinstallUC, err := svcs.NewReinstallUseCase(&svcs.ReinstallDeps{
			Services: svcRepo, Targets: upstreamTargetRepo, Recorder: opRecorder,
			Client: pluginClient, Guard: actionGuard, Clock: time.Now,
		})
		if err != nil {
			return nil, err
		}
		h.servicesReinstall, err = svcs.NewReinstallHandler(svcs.ReinstallHandlerDeps{
			Options: reinstallOptsUC, Reinstall: reinstallUC, ClaimsFrom: claimsFromContext,
		})
		if err != nil {
			return nil, err
		}

		vncUC, err := svcs.NewVncTicketUseCase(&svcs.VncTicketDeps{
			Services: svcRepo, Targets: upstreamTargetRepo, Client: pluginClient, Clock: time.Now,
		})
		if err != nil {
			return nil, err
		}
		natUC, err := svcs.NewNatRuleUseCase(&svcs.NatRuleDeps{
			Services: svcRepo, Targets: upstreamTargetRepo, Client: pluginClient, Clock: time.Now,
		})
		if err != nil {
			return nil, err
		}
		h.servicesVncNat, err = svcs.NewVncNatHandler(svcs.VncNatHandlerDeps{
			VncTicket: vncUC, NatRules: natUC, ClaimsFrom: claimsFromContext,
		})
		if err != nil {
			return nil, err
		}

		sgUC, err := svcs.NewSecurityGroupUseCase(&svcs.SecurityGroupDeps{
			Services: svcRepo, Targets: upstreamTargetRepo, Recorder: opRecorder,
			Client: pluginClient, Clock: time.Now,
		})
		if err != nil {
			return nil, err
		}
		h.servicesSecGroup, err = svcs.NewSecurityGroupHandler(svcs.SecurityGroupHandlerDeps{
			SecurityGroups: sgUC, ClaimsFrom: claimsFromContext,
		})
		if err != nil {
			return nil, err
		}

		trafficCatalog, err := adapter.NewTrafficPackageSettingsRepo(db)
		if err != nil {
			return nil, err
		}
		trafficUC, err := svcs.NewTrafficUseCase(&svcs.TrafficDeps{
			Services: svcRepo, Targets: upstreamTargetRepo, Client: pluginClient,
			Catalog: trafficCatalog,
			// 券与首单资格与续费共用同一套桥接（servers 域的下单逻辑必须一致）
			Coupons:   svcCoupon,
			Discounts: svcCoupon,
			First:     svcFirstOrder,
			Placer:    svcPlacer,
			Clock:     time.Now,
		})
		if err != nil {
			return nil, err
		}
		upgradeSpecs, err := adapter.NewServicesUpgradeSpecRepo(db)
		if err != nil {
			return nil, err
		}
		upgradeUC, err := svcs.NewUpgradeUseCase(&svcs.UpgradeDeps{
			Services: svcRepo, Targets: upstreamTargetRepo, UpgradeSpecs: upgradeSpecs,
			Pricing: svcPricing, Client: pluginClient,
			Coupons: svcCoupon, Discounts: svcCoupon, First: svcFirstOrder,
			Placer: svcPlacer, Clock: time.Now,
		})
		if err != nil {
			return nil, err
		}
		h.servicesBilling, err = svcs.NewBillingHandler(svcs.BillingHandlerDeps{
			Traffic: trafficUC, Upgrade: upgradeUC, ClaimsFrom: claimsFromContext,
		})
		if err != nil {
			return nil, err
		}
	}

	dbRepo, err := adapter.NewDatabaseRepo(db)
	if err != nil {
		return nil, err
	}
	// ── 日志清理（列表 + 受理清理任务）────────────────────────────
	logCleanRepo, err := adapter.NewLogCleanupRepo(db)
	if err != nil {
		return nil, err
	}
	logCleanSvc, err := logcleanup.NewService(logcleanup.ServiceDeps{
		Repository: logCleanRepo,
		Tasks:      bgSvc,
	})
	if err != nil {
		return nil, err
	}
	h.platformLogClean, err = logcleanup.NewHandler(logcleanup.Deps{
		Service: logCleanSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}
	dbSvc, err := platformdb.NewService(platformdb.ServiceDeps{
		Repository: dbRepo,
		Tasks:      bgSvc,
		Verifier:   adapter.DatabaseFileVerifier{},
		// Signer 未接线：下载端点会明确拒绝（而不是返回一个假 URL）。
	})
	if err != nil {
		return nil, err
	}
	h.database, err = platformdb.NewHandler(platformdb.Deps{
		Service:    dbSvc,
		ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── 平台运维五域（告警 / 设置 / 定时 / 队列 / 权限）───────────────
	alertsRepo, err := adapter.NewAlertsRepo(db)
	if err != nil {
		return nil, err
	}
	alertsSvc, err := platformalerts.NewService(platformalerts.ServiceDeps{Repository: alertsRepo})
	if err != nil {
		return nil, err
	}
	h.alerts, err = platformalerts.NewHandler(platformalerts.Deps{
		Service: alertsSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	settingsRepo, err := adapter.NewSettingsRepo(db)
	if err != nil {
		return nil, err
	}
	// 设置里的密钥字段用与 API 密钥/MFA 同一个加密器；APP_KEY 缺失时
	// settings 端点不挂载（缺 APP_KEY 只影响涉及密钥的端点）。
	var settingsHandler *platformsettings.Handler
	if cipher != nil {
		settingsSvc, serr := platformsettings.NewService(platformsettings.ServiceDeps{
			Repo:   settingsRepo,
			Cipher: cipher,
		})
		if serr != nil {
			return nil, serr
		}
		settingsHandler, serr = platformsettings.NewHandler(platformsettings.Deps{
			Service: settingsSvc, ClaimsFrom: claimsFromContext,
		})
		if serr != nil {
			return nil, serr
		}
		h.settings = settingsHandler
	} else {
		slog.Warn("settings 端点不挂载：APP_KEY 未配置（密钥字段无法加密）")
	}

	scheduleRepo, err := adapter.NewScheduleRepo(db)
	if err != nil {
		return nil, err
	}
	scheduleSvc, err := platformschedule.NewService(platformschedule.ServiceDeps{
		Repository: scheduleRepo,
		Location:   time.UTC,
	})
	if err != nil {
		return nil, err
	}
	h.schedule, err = platformschedule.NewHandler(platformschedule.Deps{
		Service: scheduleSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	queueRepo, err := adapter.NewScheduleQueueRepo(db)
	if err != nil {
		return nil, err
	}
	queueSvc, err := platformqueue.NewService(platformqueue.ServiceDeps{Repository: queueRepo})
	if err != nil {
		return nil, err
	}
	h.scheduleQueue, err = platformqueue.NewHandler(platformqueue.Deps{
		Service: queueSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// 权限目录是静态常量，无需 Service。
	h.permissions, err = platformperm.NewHandler(platformperm.Deps{
		ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── 身份域管理端运维 + 手工补录 ────────────────────────────────────
	serviceOpsRepo, err := adapter.NewIdentityServiceOpsRepo(db)
	if err != nil {
		return nil, err
	}
	h.serviceOps, err = identity.NewServiceOpsHandler(identity.ServiceOpsDeps{
		// Base 提供 claims 解析与错误映射（含用户状态迁移）。
		Base:       h.identity,
		Operations: serviceOpsRepo,
		Finance:    serviceOpsRepo,
		Tracking:   serviceOpsRepo,
		Transfers:  serviceOpsRepo,
		Auditor:    serviceOpsRepo,
	})
	if err != nil {
		return nil, err
	}
	manualEntrySvc, err := identity.NewManualEntryService(identity.ManualEntryServiceDeps{
		Users: userRepo,
		// Writer 暂为 nil：补录的写路径需 billing 下单能力，
		// 而 identity 不得 import billing。未注入时端点显式拒绝（不伪造 201）。
	})
	if err != nil {
		return nil, err
	}
	h.manualEntry, err = identity.NewManualEntryHandler(identity.ManualEntryHandlerDeps{
		Base:  h.identity,
		Entry: manualEntrySvc,
	})
	if err != nil {
		return nil, err
	}

	// ── 充值 ────────────────────────────────────────────────────────────
	rechargeRepo, err := adapter.NewBillingRechargeRepo(db)
	if err != nil {
		return nil, err
	}
	rechargeUsers, err := adapter.NewIdentityUserBriefRepo(db)
	if err != nil {
		return nil, err
	}
	adminRechargeSvc, err := billing.NewAdminRechargeQueryService(rechargeRepo, rechargeUsers)
	if err != nil {
		return nil, err
	}
	clientRechargeSvc, err := billing.NewClientRechargeService(rechargeRepo)
	if err != nil {
		return nil, err
	}
	// 可用渠道：读插件注册表（domain='payment' 且启用的插件，要求存在
	// 启用的 payment 绑定）。仓储早已实现，此前只是没传进 RechargeDeps，
	// 导致 `/client/recharges/channels` 落成 503——不是能力缺失，是漏接线。
	rechargeChannels, err := adapter.NewPluginRechargeChannelRepo(db)
	if err != nil {
		return nil, err
	}
	rechargeChannelSvc, err := billing.NewRechargeChannelService(rechargeChannels)
	if err != nil {
		return nil, err
	}
	// 充值创建：账单写入 + 幂等 + 支付单读取三件能力。
	//
	// **Placer 传 nil**：预下单需要真实支付网关（`Precreator` + 网关状态查询），
	// 本部署两者都没有。端点仍挂载并返回 501「网关未接入」——
	// 从路由表消失会让客户端以为路径写错了。
	//
	// 但 `RechargeDeps.Create` 必须非 nil 才会注册 POST：少了它连
	// 「先建账单再预下单」的第一步都无从谈起，那时 501 的说明是不准确的
	// （真实原因是账单写入也未接线）。
	rechargeWriteRepo, err := adapter.NewBillingRechargeWriteRepo(db)
	if err != nil {
		return nil, err
	}
	billingPaymentRepo, err := adapter.NewBillingPaymentRepo(db)
	if err != nil {
		return nil, err
	}
	rechargePaymentBridge, err := adapter.NewRechargePaymentBridge(billingPaymentRepo)
	if err != nil {
		return nil, err
	}
	rechargeIdemBridge, err := adapter.NewRechargeIdempotencyBridge(financeOpSvc)
	if err != nil {
		return nil, err
	}
	// 充值复用与混付同一个 bridge（`PaymentService` 已实现「账单级锁 +
	// pending 复用 + 预下单」编排，另写一条预下单路径会出现两个付款单来源）。
	//
	// **一个变量喂两处**：`RechargeCreateService` 内持有它与 `RechargeDeps.Placer`
	// 必须对「网关是否接入」给出一致答案，否则 `NewRechargeHandler` 在构造期
	// 就拒绝。分成两个变量各自判 nil 会让这条不变量靠人记住，而不是靠代码。
	var rechargePlacer billing.MixGateway
	if yipayBridge != nil {
		rechargePlacer = yipayBridge
	}
	rechargeCreateSvc, err := billing.NewRechargeCreateService(
		rechargeWriteRepo, rechargePlacer, rechargePaymentBridge, rechargeIdemBridge)
	if err != nil {
		return nil, err
	}
	// 轮询凭证签发器：用 APP_KEY 派生 HMAC 密钥（与其余加密用途同一根密钥）。
	// 未配 APP_KEY 时为 nil，充值仍可发起但不返回 poll_token——
	// 前端能靠登录态轮询，只是少一层票据。
	var rechargeTokens *billing.PollTokenIssuer
	if cryptoCfg.AppKey != "" {
		// 用**解码后的 32 字节**根密钥，而不是 `base64:...` 原文：
		// 原文带前缀且长度不定，与 `LaravelCryptCipher` 实际使用的字节不一致，
		// 会让「同一份 APP_KEY 派生出两套密钥」。
		rootKey, keyErr := cipher.AuthKey()
		if keyErr != nil {
			return nil, keyErr
		}
		tok, tokErr := billing.NewPollTokenIssuer(rootKey)
		if tokErr != nil {
			return nil, tokErr
		}
		rechargeTokens = tok
	}
	h.recharge, err = billing.NewRechargeHandler(billing.RechargeDeps{
		Base:     h.billing,
		Admin:    adminRechargeSvc,
		Client:   clientRechargeSvc,
		Channels: rechargeChannelSvc,
		Create:   rechargeCreateSvc,
		Placer:   rechargePlacer,
		Tokens:   rechargeTokens,
	})
	if err != nil {
		return nil, err
	}

	// ── CPU 型号目录 ────────────────────────────────────────────────────
	cpuRepo, err := adapter.NewCatalogCpuModelRepo(db)
	if err != nil {
		return nil, err
	}
	cpuSvc, err := catalog.NewCpuModelService(cpuRepo)
	if err != nil {
		return nil, err
	}
	h.cpuModels, err = catalog.NewAdminCpuModelHandler(catalog.AdminCpuModelDeps{
		Models: cpuSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── 批次 7：catalog 写 / 会员等级 / 营销 / 内容站点 / 媒体 ────────────
	groupWriteRepo, err := adapter.NewCatalogGroupWriteRepo(db)
	if err != nil {
		return nil, err
	}
	groupWriteSvc, err := catalog.NewGroupWriteService(groupWriteRepo)
	if err != nil {
		return nil, err
	}
	h.catalogGroupWrite, err = catalog.NewAdminGroupWriteHandler(catalog.AdminGroupWriteDeps{
		Groups: groupWriteSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	releaseWriteRepo, err := adapter.NewCatalogReleaseWriteRepo(db)
	if err != nil {
		return nil, err
	}
	releaseWriteSvc, err := catalog.NewReleaseWriteService(releaseWriteRepo)
	if err != nil {
		return nil, err
	}
	h.catalogReleaseWrite, err = catalog.NewReleaseWriteHandler(catalog.ReleaseWriteDeps{
		Releases: releaseWriteSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	approvalRepo, err := adapter.NewCatalogProductApprovalRepo(db)
	if err != nil {
		return nil, err
	}
	approvalSvc, err := catalog.NewProductApprovalService(approvalRepo)
	if err != nil {
		return nil, err
	}
	h.catalogApproval, err = catalog.NewProductApprovalHandler(catalog.ProductApprovalDeps{
		Approvals: approvalSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	productTypeRepo, err := adapter.NewCatalogProductTypeWriteRepo(db)
	if err != nil {
		return nil, err
	}
	productTypeSvc, err := catalog.NewProductTypeWriteService(productTypeRepo)
	if err != nil {
		return nil, err
	}
	h.catalogProductType, err = catalog.NewAdminProductTypeHandler(catalog.AdminProductTypeDeps{
		Types: productTypeSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// 身份域管理端扩展：会员等级 + 实名审核 + 批量刷新状态，一个入口挂载。
	//
	// 用组合入口而不是三次独立装配：三者的 claims 解析、错误映射、
	// 审计写入是同一套口径，拆开会让「错误码格式」出现细微差异。
	memberLevelRepo, err := adapter.NewIdentityMemberLevelAdminRepo(db)
	if err != nil {
		return nil, err
	}
	refreshRepo, err := adapter.NewIdentityServiceStatusRefreshRepo(db)
	if err != nil {
		return nil, err
	}
	verifSessionRepo, err := adapter.NewIdentityVerificationSessionRepo(db)
	if err != nil {
		return nil, err
	}
	verifAdminRepo, err := adapter.NewIdentityVerificationAdminRepo(db)
	if err != nil {
		return nil, err
	}
	h.identityExt, err = identity.NewAdminExtensionHandler(identity.AdminExtensionDeps{
		Base:                 h.identity,
		MemberLevels:         memberLevelRepo,
		RefreshStore:         refreshRepo,
		VerificationSessions: verifSessionRepo,
		VerificationUsers:    userRepo,
		VerificationAdmin:    verifAdminRepo,
		Auditor:              serviceOpsRepo,
	})
	if err != nil {
		return nil, err
	}

	// ── 平台运维：归档 / 日志查询 / 清理 / 仪表盘 / 菜单模板 ─────────────
	archiveRepo, err := adapter.NewArchiveRepo(db)
	if err != nil {
		return nil, err
	}
	archiveSvc, err := archive.NewService(archiveRepo, adapter.NewArchiveArtifact(), nil)
	if err != nil {
		return nil, err
	}
	h.platformArchive, err = archive.NewHandler(archive.Deps{
		Service: archiveSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// 日志查询无数据源（旧库也没有日志归档表）——handler 内部对
	// 「查日志内容」返回明确的未接入，不需要额外依赖。
	h.platformLogQuery, err = logquery.NewHandler(logquery.Deps{
		ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	dashboardRepo, err := adapter.NewDashboardRepo(db)
	if err != nil {
		return nil, err
	}
	dashboardSvc, err := dashboard.NewService(dashboard.ServiceDeps{
		Repository: dashboardRepo,
		// 时区必须显式给：缺省会让「今日」按 UTC 切，与财务口径差 8 小时且不报错。
		Location: time.FixedZone("CST", 8*3600),
	})
	if err != nil {
		return nil, err
	}
	h.platformDashboard, err = dashboard.NewHandler(dashboard.Deps{
		Service: dashboardSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// 经营看板：与上面的运维摘要共用同一个 `dashboard.view` 权限码，
	// 但数据源完全不同（营业额 / 用户 / 账单 / 服务 / 待办 vs 告警 / 对账）。
	dashboardViewRepo, err := adapter.NewDashboardViewRepo(db)
	if err != nil {
		return nil, err
	}
	dashboardViewSvc, err := dashboardview.NewService(dashboardview.ServiceDeps{
		Stats:   dashboardViewRepo,
		Revenue: dashboardViewRepo,
		// 时区必须显式给：缺省会让「今日」「本月」按 UTC 切，与财务口径差 8 小时且不报错。
		Location: time.FixedZone("CST", 8*3600),
	})
	if err != nil {
		return nil, err
	}
	h.platformDashView, err = dashboardview.NewHandler(dashboardview.Deps{
		Service: dashboardViewSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	menuProfilesRepo, err := adapter.NewMenuProfilesRepo(menus)
	if err != nil {
		return nil, err
	}
	menuSvc, err := menuprofiles.NewService(menuprofiles.ServiceDeps{Repository: menuProfilesRepo})
	if err != nil {
		return nil, err
	}
	h.menuProfiles, err = menuprofiles.NewHandler(menuprofiles.Deps{
		Service: menuSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── 集成插件（清单/配置/状态/升级/扫描/运行时日志）──────────────────
	pluginRepo, err := adapter.NewPluginRepo(db)
	if err != nil {
		return nil, err
	}
	pluginSvc, err := plugin.NewService(pluginRepo, pluginRepo, plugin.WithTasks(bgSvc))
	if err != nil {
		return nil, err
	}
	h.plugin, err = plugin.NewHandler(plugin.Deps{
		Service: pluginSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── 营销与场景（场景 / 发券活动 / 推广大使 / 渠道回执）──────────────
	//
	// **依赖 cipher**：场景配置里有加密字段（见 MarketingServiceDeps 注释）。
	// APP_KEY 缺失时不挂载这组端点——与 settings 同一处理。
	if cipher != nil {
		marketingRepo, mErr := adapter.NewNotificationMarketingRepo(db)
		if mErr != nil {
			return nil, mErr
		}
		marketingSvc, mErr := notification.NewMarketingService(&notification.MarketingServiceDeps{
			Scenes:      marketingRepo,
			Campaigns:   marketingRepo,
			Ambassadors: marketingRepo,
			Receipts:    marketingRepo,
			Cipher:      cipher,
		})
		if mErr != nil {
			return nil, mErr
		}
		h.marketing, err = notification.NewMarketingHandler(notification.MarketingHandlerDeps{
			Service: marketingSvc, ClaimsFrom: claimsFromContext,
		})
		if err != nil {
			return nil, err
		}
	} else {
		slog.Warn("营销端点不挂载：APP_KEY 未配置（场景配置需加密存储）")
	}

	// ── 内容：管理端写 / 站点 / 帮助 / 媒体 ─────────────────────────────
	siteRepo, err := adapter.NewContentSiteRepo(db)
	if err != nil {
		return nil, err
	}
	contentWriteRepo, err := adapter.NewContentWriteRepo(db)
	if err != nil {
		return nil, err
	}
	h.contentAdminWrite, err = content.NewAdminWriteHandler(content.AdminWriteDeps{
		Articles: articles, Deleter: contentWriteRepo, Creators: contentWriteRepo,
		ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}
	h.contentHelp, err = content.NewClientHelpHandler(content.ClientHelpDeps{
		Articles: articles, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}
	h.contentSite, err = content.NewSiteHandler(content.SiteDeps{
		Articles:   articles,
		Settings:   siteRepo,
		Catalog:    siteRepo,
		ClaimsFrom: claimsFromContext,
		Limiter:    rateChecker,
	})
	if err != nil {
		return nil, err
	}
	// 站点短信资源包货架：ContentSiteRepo 同时实现 SiteSmsPackageReader。
	h.siteSmsPackages, err = content.NewSiteSmsPackageHandler(siteRepo)
	if err != nil {
		return nil, err
	}
	mediaRepo, err := adapter.NewMediaOpsRepo(db)
	if err != nil {
		return nil, err
	}
	mediaStorageSvc, err := content.NewMediaStorageService(mediaRepo)
	if err != nil {
		return nil, err
	}
	mediaMigrSvc, err := content.NewMediaMigrationService(bgSvc)
	if err != nil {
		return nil, err
	}
	// 本地媒体存储：同时服务工单图片与管理端媒体上传。
	//
	// 构造失败（目录不可写）不阻断启动：把 nil 传进两个 handler，
	// 对应端点不挂载。上传能力不是核心链路，让它拖垮整个 API 不划算；
	// 但必须记 WARN，否则运维会以为「上传应该能用」。
	var mediaStore *adapter.LocalMediaStore
	mediaStore, mediaErr := adapter.NewLocalMediaStore(db, mediaCfg.Root, mediaCfg.BaseURL)
	if mediaErr != nil {
		slog.Warn("媒体上传不可用：本地存储初始化失败",
			slog.String("root", mediaCfg.Root), slog.String("error", mediaErr.Error()))
		mediaStore = nil
	}
	// VNC 票据兑换：需要 Redis（一次性）+ relay 地址。
	//
	// 两者缺一都不挂载：没有 Redis 就没有一次性语义（重放风险），
	// 没有 relay 地址则签出的票据无处可用。两种情况下端点都应是 404
	// 而不是「返回一张废票」。
	if redisClient != nil && strings.TrimSpace(mediaCfg.RelayURL) != "" {
		vncStore, vncStoreErr := adapter.NewRedisVNCStore(redisClient)
		if vncStoreErr != nil {
			slog.Warn("VNC 兑换不可用：Redis 存储构造失败",
				slog.String("error", vncStoreErr.Error()))
		} else {
			redeemSvc, redeemErr := vnc.NewRedeemService(&vnc.RedeemDeps{
				Store:    vncStore,
				RelayURL: mediaCfg.RelayURL,
			})
			if redeemErr != nil {
				// relay 地址格式错（不是 ws/wss）属于部署配置错误：
				// 记 WARN 而不是让整个 API 起不来——VNC 不是核心链路。
				slog.Warn("VNC 兑换不可用：relay 地址配置非法",
					slog.String("relay_url", mediaCfg.RelayURL),
					slog.String("error", redeemErr.Error()))
			} else {
				h.vnc, err = vnc.NewHandler(vnc.HandlerDeps{
					Redeem: redeemSvc, ClaimsFrom: claimsFromContext,
				})
				if err != nil {
					return nil, err
				}
			}
		}
	}

	if mediaStore != nil {
		mediafilesSvc, mfErr := mediafiles.NewService(mediafiles.ServiceDeps{Storage: mediaStore})
		if mfErr != nil {
			return nil, mfErr
		}
		h.mediaFiles, err = mediafiles.NewHandler(mediafiles.Deps{
			Service: mediafilesSvc, ClaimsFrom: claimsFromContext,
		})
		if err != nil {
			return nil, err
		}
	}
	// 媒体文件**读取**：与上传端共用同一个 root，使 url 里记下的相对路径
	// 能被真正取到（此前上传成功但点开 404）。
	h.mediaStatic, err = mediafiles.NewStaticHandler(mediafiles.StaticDeps{
		Root: mediaCfg.Root,
	})
	if err != nil {
		return nil, err
	}
	slog.Info("媒体静态服务", slog.Bool("wired", h.mediaStatic != nil),
		slog.String("root", mediaCfg.Root))
	h.mediaOps, err = content.NewMediaOpsHandler(content.MediaOpsDeps{
		Storage: mediaStorageSvc, Migrations: mediaMigrSvc, ClaimsFrom: claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// upstream 补全（PATCH 供应商 + 余额/产品，后两者在上游客户端未接入时显式 502）
	supplierUpdateSvc, err := upstream.NewSupplierUpdateService(suppliers, supplierRepo)
	if err != nil {
		return nil, err
	}
	// Remote 传 UnavailableRemoteReader：Go 侧尚无上游客户端，
	// 余额/产品查询会返回 502 并说明原因，不伪造数据。
	supplierRemoteSvc, err := upstream.NewSupplierRemoteService(
		suppliers, bindings, upstream.UnavailableRemoteReader{Reason: "上游插件客户端未接入"})
	if err != nil {
		return nil, err
	}
	h.upstreamExtra, err = upstream.NewExtraHandler(upstream.ExtraDeps{
		SupplierUpdates: supplierUpdateSvc,
		Remote:          supplierRemoteSvc,
		ClaimsFrom:      claimsFromContext,
	})
	if err != nil {
		return nil, err
	}

	// ── 客户端账单与支付 ────────────────────────────────────────────────
	cancelRepo, err := adapter.NewBillingInvoiceCancelRepo(db)
	if err != nil {
		return nil, err
	}
	orderCancelRepo, err := adapter.NewBillingOrderCancelRepo(db)
	if err != nil {
		return nil, err
	}
	// 账单取消：行锁读用 billingInvoices（InvoiceFreshReader），写用 cancelRepo。
	cancelSvc, err := billing.NewInvoiceCancelService(
		billingInvoices, cancelRepo, cancelRepo, billingTxRunner, billingAuditor)
	if err != nil {
		return nil, err
	}
	// 订单取消：行锁读与写都走 orderCancelRepo。
	orderCancelSvc, err := billing.NewOrderCancelService(
		orderCancelRepo, orderCancelRepo, cancelRepo, billingTxRunner, billingAuditor)
	if err != nil {
		return nil, err
	}
	paymentQuerySvc, err := billing.NewInvoicePaymentQueryService(cancelRepo)
	if err != nil {
		return nil, err
	}
	// 主动查询回补（C-BIL-015）：客户端查单时对 pending 支付单向网关问一次，
	// 已付则直接入账——补上「回调丢失」那笔。
	//
	// 只在易支付接入时启用：没有 querier 就无从得知网关侧状态，
	// 强行注入会让每次查单多一次必然失败的往返。
	if yipayClient != nil {
		recoveryErr := paymentQuerySvc.WithRecovery(billing.PaymentQueryRecoveryDeps{
			Gateway:   yipayClient,
			Settle:    splitSettlement,
			Auditor:   billingAuditor,
			Canceller: billingPaymentSettleRepo,
		})
		if recoveryErr != nil {
			return nil, recoveryErr
		}
	}
	pricerRepo, err := adapter.NewCatalogPricerRepo(db)
	if err != nil {
		return nil, err
	}
	couponResolver, err := adapter.NewBillingCouponResolver(db)
	if err != nil {
		return nil, err
	}
	invoiceItems, err := adapter.NewBillingInvoiceItemRepo(db)
	if err != nil {
		return nil, err
	}
	invoiceCreateSvc, err := billing.NewInvoiceCreateService(
		billingOrders, billingInvoices, invoiceItems,
		pricerRepo, couponResolver, svcFirstOrder, createIdem, billingTxRunner, billingInvoices)
	if err != nil {
		return nil, err
	}
	h.billingClient, err = billing.NewClientExtraHandler(billing.ClientExtraDeps{
		Base:          h.billing,
		InvoiceCancel: cancelSvc,
		OrderCancel:   orderCancelSvc,
		PaymentQuery:  paymentQuerySvc,
		CreateInvoice: invoiceCreateSvc,
	})
	if err != nil {
		return nil, err
	}

	// 支付：balance 复用 billingPaySvc；纯网关与混付在易支付接入后齐备。
	//
	// `Gateway` 与 `Mix` 只在易支付接入时注入：未接入时保持 nil，
	// 两条分支各自返回 409（本部署没有该项能力），而不是伪装成功。
	var payMix billing.MixPayer
	if yipayBridge != nil {
		// 混付的滞留回补仓储与支付写仓储共用同一张 `finance_pending_restores`。
		pendingRestores, rerr := adapter.NewFinancePendingRestoreStore(db)
		if rerr != nil {
			return nil, rerr
		}
		mixSvc, merr := billing.NewMixPaymentService(
			billingInvoices, billingBalance, yipayBridge, pendingRestores,
			billingLocks, billingAuditor, billingTxRunner)
		if merr != nil {
			return nil, merr
		}
		payMix = mixSvc
	}

	h.billingPay, err = billing.NewPayHandler(billing.PayDeps{
		Base:     h.billing,
		Balance:  billingPaySvc,
		Gateway:  yipayGateway,
		Mix:      payMix,
		Payments: billingPaymentSettleRepo,
	})
	if err != nil {
		return nil, err
	}

	clientPaymentRepo, err := adapter.NewBillingClientPaymentRepo(db)
	if err != nil {
		return nil, err
	}
	clientPaymentSvc, err := billing.NewClientPaymentQueryService(clientPaymentRepo)
	if err != nil {
		return nil, err
	}
	h.paymentList, err = billing.NewClientPaymentsHandler(billing.ClientPaymentsDeps{
		Base: h.billing, Payments: clientPaymentSvc,
	})
	if err != nil {
		return nil, err
	}

	// ── 工单补全（6 条）────────────────────────────────────────────────
	//
	// 依赖全部可选：`Summary`/`People`/`Fetcher` 为 nil 时端点仍注册，
	// 只是返回明确的「尚未实现」——不能让 `/admin/tickets/summary`
	// 落进 `/admin/tickets/{id}` 被当成 ID 解析。
	ticketExtraRepo, err := adapter.NewTicketExtraRepo(db)
	if err != nil {
		return nil, err
	}
	h.ticketExtra, err = ticket.NewExtraHandler(ticket.ExtraDeps{
		Base:     h.ticket,
		Replies:  ticketExtraRepo,
		Fetcher:  ticketExtraRepo,
		People:   ticketExtraRepo,
		Summary:  ticketExtraRepo,
		Uploader: mediaStore,
	})
	if err != nil {
		return nil, err
	}

	// 实名回调：验签器按配置构造。未配密钥时**仍挂载**并以 501 拒绝——
	// 服务商需要能区分「路径写错」与「能力没做」，后者说明该配密钥了。
	// 实名回调是公开入口（无鉴权），限流必须在验签之前生效：
	// 先限流能挡住「用错签名刷爆 CPU」这类攻击，验签本身要算 HMAC。
	// 有 Redis 时用分布式限流（多实例一致），否则进程内。
	webhookLimiter := rateChecker
	var webhookVerifier webhooks.SignatureVerifier
	if strings.TrimSpace(mediaCfg.WebhookSecret) != "" {
		hv, hvErr := adapter.NewHMACVerifier(adapter.HMACVerifierConfig{
			Secret:                    mediaCfg.WebhookSecret,
			SignatureHeader:           mediaCfg.WebhookSignatureHeader,
			Encoding:                  mediaCfg.WebhookSignatureEncoding,
			TimestampHeader:           mediaCfg.WebhookTimestampHeader,
			IncludeTimestampInPayload: false,
		})
		if hvErr != nil {
			slog.Warn("实名回调验签不可用：配置非法（端点将以 501 拒绝）",
				slog.String("error", hvErr.Error()))
		} else {
			webhookVerifier = hv
		}
	}
	h.webhooks, err = webhooks.NewHandler(webhooks.HandlerDeps{
		Verifier: webhookVerifier,
		Limiter:  webhookLimiter,
	})
	if err != nil {
		return nil, err
	}

	// ── 优惠券（会员领取 + 管理端 CRUD）────────────────────────────────
	//
	// `Auditor` 传 nil：平台审计 Writer 仍未实现（见 QUEUE）。
	// 高价值券在无审计通道时**拒绝创建**（服务层 fail-closed），
	// 这是有意的——大额券没有审计链等于无法追责。
	couponRepo, err := adapter.NewBillingCouponRepo(db)
	if err != nil {
		return nil, err
	}
	couponSvc, err := billing.NewCouponService(billing.CouponServiceDeps{
		Repo:   couponRepo,
		Claims: couponRepo,
		Owned:  couponRepo,
		Tx:     billingTxRunner,
	})
	if err != nil {
		return nil, err
	}
	h.coupons, err = billing.NewCouponHandler(billing.CouponDeps{
		Coupons:            couponSvc,
		ClaimsFrom:         claimsFromContext,
		Limiter:            rateChecker,
		Summarizer:         couponRepo,
		CampaignSummarizer: couponRepo,
	})
	if err != nil {
		return nil, err
	}

	// ── 开放 API 业务投影：账单 / 订单 / 流水 ──────────────────────────
	//
	// 三条都是**只读投影**，字段严格裁剪（见各自的 View 类型注释）。
	// 归属用户一律取 HMAC 身份，不从请求参数取。
	h.openBilling, err = billing.NewOpenBillingHandler(billingInvoiceSvc)
	if err != nil {
		return nil, err
	}
	h.openOrders, err = billing.NewOpenOrdersHandler(billingOrderSvc)
	if err != nil {
		return nil, err
	}
	h.openLedger, err = finance.NewOpenLedgerHandler(ledgerQuery)
	if err != nil {
		return nil, err
	}
	// 调用记录投影：需要 APIKeyService（apiKeyAdmin 在缺 APP_KEY 时为 nil，
	// 那种部署下本端点由 notWiredHandler 兜成 503——与密钥写端点同口径）。
	if apiKeyAdmin != nil {
		if svc, ok := apiKeyAdmin.(*identity.APIKeyService); ok {
			h.openCallLogs, err = identity.NewOpenCallLogsHandler(svc)
			if err != nil {
				return nil, err
			}
		}
	}
	h.openSms, err = sms.NewOpenSmsHandler(smsMessageSvc, smsSigSvc, smsPackSvc)
	if err != nil {
		return nil, err
	}
	// 业务发送：需要计费仓储 + 投递网关 + 号码加密/哈希。
	// 三者在缺 APP_KEY 或未配网关时不可用——那种部署下发送端点保持 503。
	slog.Info("smsSend 装配检查", slog.Bool("sender", smsTestSender != nil),
		slog.Bool("cipher", cipher != nil), slog.Bool("hasher", smsPhoneHasher != nil))
	if smsTestSender != nil && cipher != nil && smsPhoneHasher != nil {
		if sender, sErr := adapter.NewSmsMessageSender(db); sErr == nil {
			h.smsSend, err = sms.NewSendMessageService(sender, smsTestSender,
				cipher, smsPhoneHasher, nil)
			if err != nil {
				return nil, err
			}
			slog.Info("smsSend 已装配")
		} else {
			slog.Warn("NewSmsMessageSender 失败", slog.String("error", sErr.Error()))
		}
	}
	// 送达回执：存储与用例在，验签器留空（等上游算法与密钥）。
	// 未注入时端点回 501 + 解除条件，不伪造成功。
	if receiptRepo, rErr := adapter.NewSmsReceiptRepo(db); rErr == nil {
		if receiptSvc, sErr := sms.NewSmsReceiptService(receiptRepo); sErr == nil {
			if h.smsReceipt, err = sms.NewReceiptHandler(receiptSvc, nil); err != nil {
				return nil, err
			}
		}
	}
	h.openServices, err = catalog.NewOpenServicesHandler(services, runtimeBridge)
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
	if h.notice != nil {
		h.notice.MountClientNoticeFeed(probe)
	}
	if h.vnc != nil {
		h.vnc.MountClient(probe)
	}
	h.billing.MountAdmin(probe)
	if h.billingAdmin != nil {
		h.billingAdmin.MountAdminExtra(probe)
	}
	if h.billingAdmin != nil {
		h.billingAdmin.MountAdminRefundRequirement(probe)
	}
	if h.financeAdmin != nil {
		h.financeAdmin.MountAdmin(probe)
	}
	h.finance.MountAdminFinanceWrites(probe)
	h.finance.MountAdminReferralWithdrawals(probe)
	if h.catalogExtra != nil {
		h.catalogExtra.MountAdminExtra(probe)
		h.catalogExtra.MountSiteExtra(probe)
	}
	if h.marketingGroups != nil {
		h.marketingGroups.MountAdminMarketingGroups(probe)
	}
	if h.catalogWrite != nil {
		h.catalogWrite.MountAdminWrite(probe)
	}
	if h.contentExtra != nil {
		h.contentExtra.MountAdminExtra(probe)
		h.contentExtra.MountSiteExtra(probe)
	}
	if h.smsPackages != nil {
		h.smsPackages.MountClient(probe)
	}
	if h.smsPackageOrders != nil {
		h.smsPackageOrders.MountClient(probe)
	}
	if h.smsCore != nil {
		h.smsCore.MountClient(probe)
		h.smsCore.MountAdmin(probe)
	}
	if h.smsRead != nil {
		h.smsRead.MountClient(probe)
	}
	if h.smsWrite != nil {
		h.smsWrite.MountClient(probe)
		h.smsWrite.MountAdmin(probe)
	}
	if h.smsWrite != nil {
		h.smsWrite.MountClientProviderSync(probe)
		h.smsWrite.MountTestSend(probe)
	}
	if h.services != nil {
		h.services.MountClient(probe)
		h.services.MountAdmin(probe)
	}
	if h.coupons != nil {
		h.coupons.MountClient(probe)
		h.coupons.MountAdmin(probe)
	}
	if h.ticketExtra != nil {
		h.ticketExtra.MountClientExtra(probe)
		h.ticketExtra.MountAdminExtra(probe)
	}
	if h.ticketExtra != nil {
		h.ticketExtra.MountClientReopen(probe)
		h.ticketExtra.MountAdminReopen(probe)
	}
	if h.database != nil {
		h.database.MountAdmin(probe)
	}
	if h.alerts != nil {
		h.alerts.MountAdmin(probe)
	}
	if h.settings != nil {
		h.settings.MountAdmin(probe)
	}
	if h.schedule != nil {
		h.schedule.MountAdmin(probe)
	}
	if h.scheduleQueue != nil {
		h.scheduleQueue.MountAdmin(probe)
	}
	if h.permissions != nil {
		h.permissions.MountAdmin(probe)
	}
	if h.serviceOps != nil {
		h.serviceOps.MountAdminExtra(probe)
	}
	if h.manualEntry != nil {
		h.manualEntry.MountAdminExtra(probe)
	}
	if h.recharge != nil {
		h.recharge.MountClientRecharges(probe)
		h.recharge.MountAdminRecharges(probe)
	}
	if h.cpuModels != nil {
		h.cpuModels.MountAdminCpuModel(probe)
	}
	if h.catalogGroupWrite != nil {
		h.catalogGroupWrite.MountAdminGroupWrite(probe)
	}
	if h.catalogReleaseWrite != nil {
		h.catalogReleaseWrite.MountAdminProductReleases(probe)
	}
	if h.catalogApproval != nil {
		h.catalogApproval.MountAdminProductApprovals(probe)
	}
	if h.catalogProductType != nil {
		h.catalogProductType.MountAdminProductType(probe)
	}
	if h.identityExt != nil {
		h.identityExt.MountAdmin(probe)
	}
	if h.upstreamExtra != nil {
		h.upstreamExtra.MountAdminExtra(probe)
	}
	if h.plugin != nil {
		h.plugin.MountAdmin(probe)
	}
	if h.platformArchive != nil {
		h.platformArchive.MountAdmin(probe)
	}
	if h.platformLogQuery != nil {
		h.platformLogQuery.MountAdmin(probe)
	}
	if h.platformDashboard != nil {
		h.platformDashboard.MountAdmin(probe)
	}
	if h.platformDashView != nil {
		h.platformDashView.MountAdmin(probe)
	}
	if h.platformLogClean != nil {
		h.platformLogClean.MountAdmin(probe)
	}
	if h.menuProfiles != nil {
		h.menuProfiles.MountAdmin(probe)
	}
	if h.marketing != nil {
		h.marketing.MountAdminMarketing(probe)
		h.marketing.MountReceipt(probe)
	}
	if h.contentAdminWrite != nil {
		h.contentAdminWrite.MountAdminWrite(probe)
	}
	if h.contentSite != nil {
		h.contentSite.MountSite(probe)
		h.contentSite.MountAdmin(probe)
	}
	if h.contentSite != nil {
		h.contentSite.MountSiteProductCommerce(probe)
	}
	if h.siteSmsPackages != nil {
		h.siteSmsPackages.MountSiteSmsPackages(probe)
	}
	if h.contentHelp != nil {
		h.contentHelp.MountClient(probe)
	}
	if h.mediaOps != nil {
		h.mediaOps.MountAdmin(probe)
	}
	if h.mediaFiles != nil {
		h.mediaFiles.MountAdmin(probe)
	}
	if h.billingClient != nil {
		h.billingClient.MountClientExtra(probe)
		h.billingClient.MountClientOrderCancel(probe)
	}
	if h.paymentList != nil {
		h.paymentList.MountClientPaymentRecords(probe)
	}
	if h.billingPay != nil {
		h.billingPay.MountClientPayment(probe)
	}
	if h.servicesPower != nil {
		h.servicesPower.MountClientPower(probe)
	}
	if h.servicesReinstall != nil {
		h.servicesReinstall.MountClientReinstall(probe)
	}
	if h.servicesVncNat != nil {
		h.servicesVncNat.MountClientVncNat(probe)
	}
	if h.servicesSecGroup != nil {
		h.servicesSecGroup.MountClientSecurityGroup(probe)
	}
	if h.servicesBilling != nil {
		h.servicesBilling.MountClientBilling(probe)
	}
	if h.smsEvents != nil {
		h.smsEvents.MountClient(probe)
	}
	if h.smsAdminRead != nil {
		h.smsAdminRead.MountAdmin(probe)
	}
	if h.authExtra != nil {
		h.authExtra.MountPublicExtra(probe)
		h.authExtra.MountClientExtra(probe)
	}
	if h.referral != nil {
		h.referral.MountClient(probe)
		h.referral.MountAdmin(probe)
	}
	if h.adminStaff != nil {
		h.adminStaff.MountAdmin(probe)
	}
	if h.webhooks != nil {
		h.webhooks.MountPublic(probe)
	}
	if h.mfa != nil {
		h.mfa.MountPublic(probe)
		h.mfa.MountAdmin(probe)
		h.mfa.MountAdminLoginAs(probe)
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

// buildCodeDeliverySender 构造验证码投递能力。
//
// 两个渠道各自独立降级：
//   - 配了 SMTP 网关 → 短信渠道可用；
//   - 配了 SMTP → 邮件渠道可用；
//   - 都没配 → 返回 nil（调用方保持「发码端点为未接入」的显式拒绝，
//     而不是造一个必然失败的对象——那会让装配层误以为能力已就绪）。
//
// 挑战写入仓储与校验端共用同一份 CodeSecrets，因此两边算出的
// target_hash / code_hash 必然一致。
func buildCodeDeliverySender(db *sql.DB, secrets *identity.CodeSecrets,
	mediaCfg config.MediaConfig) (identity.VerificationCodeSender, error) {
	challenges, err := adapter.NewVerificationChallengeRepo(db, secrets)
	if err != nil {
		return nil, err
	}

	var smsSender sms.TestSender
	if strings.TrimSpace(mediaCfg.SmsGatewayURL) != "" {
		smsSender, err = adapter.NewGatewayTestSender(adapter.SMSSenderConfig{
			URL:   mediaCfg.SmsGatewayURL,
			Token: mediaCfg.SmsGatewayToken,
		})
		if err != nil {
			return nil, fmt.Errorf("构造短信网关客户端失败: %w", err)
		}
	}

	var emailSender adapter.EmailCodeSender
	if strings.TrimSpace(mediaCfg.SMTPHost) != "" {
		smtpMailer, mErr := adapter.NewSMTPMailer(mediaCfg)
		if mErr != nil {
			return nil, fmt.Errorf("构造 SMTP 邮件客户端失败: %w", mErr)
		}
		emailSender = smtpMailer
	}

	if smsSender == nil && emailSender == nil {
		slog.Warn("验证码投递未接入：未配置 SMS_GATEWAY_URL 或 SMTP_HOST，" +
			"注册 / 验证码登录 / 重置密码端点将以 422「未接入」拒绝")
		return nil, nil
	}

	sender, err := adapter.NewCodeDeliverySender(adapter.CodeDeliveryDeps{
		Challenges: challenges,
		SMS:        smsSender,
		Email:      emailSender,
	})
	if err != nil {
		return nil, err
	}
	slog.Info("验证码投递已接入",
		slog.Bool("sms", smsSender != nil), slog.Bool("email", emailSender != nil))
	return sender, nil
}

// buildYipayClient 构造**惰性**易支付客户端：只登记「如何读配置」，
// 首次真正发单/验签时才查库。
//
// 为什么惰性：
//   - 装配期不触网是本仓既有约定（`TestBuildHandlersWithLazyDB` 用不拨号的
//     连接池构造全部 handler，装配期一查库就会失败）；
//   - 生产启动期少一次未必必要的往返；DB 抖动不该让进程起不来；
//   - 运营装好插件后无需重启即可发单（进程内求值一次并缓存）。
//
// 返回 `(nil, nil)` 表示**结构性不可用**（没有数据库或加密器）：
// 此时不挂网关，端点保持 501/409，而不是让整机起不来。
func buildYipayClient(
	db *sql.DB, cipher *adapter.LaravelCryptCipher, paymentCfg config.PaymentConfig,
) (*adapter.YipayClient, error) {
	if db == nil || cipher == nil {
		// 未配 APP_KEY 时 cipher 为 nil：加密凭据解不开，易支付不可用。
		// 这不是错误（本地开发常见），但要说清原因。
		slog.Warn("易支付未接入：APP_KEY 或数据库缺失，插件凭据无法解密")
		return nil, nil
	}

	secretRepo, err := adapter.NewPluginSecretRepo(db, cipher)
	if err != nil {
		return nil, err
	}
	source, err := adapter.NewYipayConfigSource(db, secretRepo)
	if err != nil {
		return nil, err
	}
	notifyURL := paymentCallbackURL(paymentCfg.CallbackBaseURL, "yipay")
	if notifyURL == "" {
		// 没有回调地址时仍可下单，但到账只能靠主动查询——这里明确告警，
		// 避免「付了钱却没人入账」被当成网关故障排查。
		slog.Warn("易支付未配置 PAYMENT_CALLBACK_BASE_URL：回调地址为空，" +
			"到账将只能依赖主动查询")
	}

	client, err := adapter.NewLazyYipayClient(func(ctx context.Context) (adapter.YipayConfig, bool, error) {
		raw, lerr := source.Load(ctx)
		if lerr != nil {
			// 解密失败或 SQL 故障上抛：降级成「未接入」会把密钥环问题
			// 伪装成「没装插件」。
			return adapter.YipayConfig{}, false, lerr
		}
		if raw == nil {
			slog.Info("易支付插件未安装或未启用，第三方网关保持未接入")
			return adapter.YipayConfig{}, false, nil
		}
		if !raw.Enabled() {
			slog.Warn("易支付插件已安装但配置里 enabled=false，网关保持未接入",
				slog.Uint64("plugin_id", raw.PluginID))
			return adapter.YipayConfig{}, false, nil
		}
		cfg := raw.ToYipayConfig(notifyURL, "")
		if rerr := cfg.Ready(); rerr != nil {
			// 配置不完整不算故障：运营可能刚装插件还没来得及填凭据，
			// 此时端点应给出明确说明而不是整机起不来。
			slog.Warn("易支付配置不完整，网关保持未接入",
				slog.Uint64("plugin_id", raw.PluginID), slog.String("reason", rerr.Error()))
			return adapter.YipayConfig{}, false, nil
		}
		slog.Info("易支付网关已接入",
			slog.Uint64("plugin_id", raw.PluginID),
			slog.String("sign_type", cfg.SignType),
			slog.Bool("callback_url_configured", notifyURL != ""))
		return adapter.YipayConfig(cfg), true, nil
	}, nil)
	if err != nil {
		return nil, err
	}
	return client, nil
}

// registerYipayCallbackVerifier 把易支付验签器注册进分派器。
//
// `paymentVerifier` 的静态类型是 `billing.CallbackVerifier`，需要断言回
// `*adapter.ConfiguredCallbackVerifier` 才能注册。断言失败说明装配层
// 拿到的是别的实现（如 `UnconfiguredCallbackVerifier`）——那会让易支付
// 回调永远 5xx 且**不报错**，因此这里直接返回错误。
func registerYipayCallbackVerifier(
	verifier billing.CallbackVerifier, client *adapter.YipayClient,
) error {
	dispatcher, ok := verifier.(*adapter.ConfiguredCallbackVerifier)
	if !ok {
		return fmt.Errorf("装配错误：验签器类型 %T 不支持注册插件通道（易支付回调将不可用）", verifier)
	}
	if err := dispatcher.RegisterChannelVerifier(billing.ChannelYipay, client); err != nil {
		return fmt.Errorf("注册易支付验签器失败: %w", err)
	}
	return nil
}

// paymentCallbackURL 拼接 `<base>/api/v1/client/webhooks/payments/{gateway}`。
//
// base 为空时返回空串（不做任何猜测）：回调地址必须是运营显式配置的
// 公网根地址，从 Host 头推断会成为开放重定向/钓鱼入口。
func paymentCallbackURL(base, gateway string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(base), "/")
	if trimmed == "" {
		return ""
	}
	return trimmed + "/api/v1/client/webhooks/payments/" + gateway
}

// newAfterPaidDispatcher 构造「入账后做什么」的分派器。
//
// # 为什么必须分流
//
// 购买账单（new/renew/upgrade）入账后要**开通服务**；充值账单入账后要
// **加余额**（已由 `RechargeSettlementService` 在入账事务里完成）。
//
// 若不分流，充值账单会被送进 `ActivateService`：
//   - `Activate` 要求 `invoice.product_id` 非空（`activate.go` 的「没有关联
//     商品，无法履约」），而充值账单没有商品；
//   - 于是开通失败 → 打 `requires_refund_state='flagged'`；
//   - 运营看到的是「钱到账了，却有一笔待退款」。
//
// 这个分派器被**余额支付**与**回调入账**两处共用，避免两条链路的
// 分流口径漂移（一条改了另一条忘改，表现为「网页付的能开通、回调付的不能」）。
//
// 失败只告警不回滚：钱已经落账，开通失败走兜底重试/人工处理。
func newAfterPaidDispatcher(
	activate *billing.ActivateService, invoices billing.InvoiceRepository,
) func(context.Context, uint64) {
	return func(ctx context.Context, invoiceID uint64) {
		if activate == nil || invoices == nil || invoiceID == 0 {
			return
		}
		// 先读账单判断类型（普通只读，不参与资金判断，也不加锁）：
		// 这里只决定「去哪条后置流程」，权威状态判断仍由 `Activate`
		// 在事务内行锁重读完成。
		//
		// 读失败时**不**盲目调用 Activate：那会把一张读不到的账单
		// 变成「开通失败 + 待退款」，掩盖真正的问题（DB 故障）。
		inv, err := invoices.Get(ctx, invoiceID)
		if err != nil || inv == nil {
			slog.Error("入账后读取账单失败，跳过履约（等待兜底重试/人工处理）",
				slog.Uint64("invoice_id", invoiceID), slog.String("error", errText(err)))
			return
		}
		if inv.Type == billing.InvoiceTypeRecharge {
			// 充值到账已在入账事务内完成（加余额 + 台账 + 凭证），
			// 这里不做任何事。显式分支而不是「if != recharge」，
			// 是为了让未来新增账单类型时必须显式决定其去向。
			return
		}
		if _, actErr := activate.Activate(ctx, invoiceID); actErr != nil {
			slog.Error("入账后履约失败（等待兜底重试/人工处理）",
				slog.Uint64("invoice_id", invoiceID), slog.String("error", actErr.Error()))
		}
	}
}

// errText 把可能为 nil 的错误转成日志用文本。
func errText(err error) string {
	if err == nil {
		return "账单不存在"
	}
	return err.Error()
}
