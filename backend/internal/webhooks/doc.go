// Package webhooks 实现第三方回调的**未认证入口**（当前只有实名认证回调）。
//
// # 端点
//
//	POST /api/v1/client/webhooks/verification   clientVerificationWebhook
//
// 契约（`api/openapi.yaml`）：
//
//	security: []            → 公开入口，没有任何 JWT
//	200 已受理
//	401 验签失败            → problem+json
//	描述：限流在验签之前，验签失败统一 401
//
// # 这个回调**不做**什么（与旧系统一致）
//
// 它是第三方实名服务商的**浏览器回跳落点**。旧实现
// （`old_backend/app/Http/Controllers/Client/V2/VerificationController::callback`）的注释
// 写得很清楚：回跳参数可被任意伪造，因此该端点**既不查询上游、也不写认证状态**，
// 只做验签与回执；真正的状态同步走已鉴权的 `GET /client/verification`
// （按 `certify_id` 归属校验后落库）。
//
// 这一点必须在新实现里保持：若把这个入口做成「验签通过就写 verified」，
// 任何能伪造一次回调（或让验签器出现 bypass）的人都能给自己开实名。
// 本包**没有任何写路径**——它连存储接口都不持有。
//
// # 为什么单独一个域
//
// 回调是**公开端点**：没有 claims、没有资源归属、错误语义是 401/409 而不是
// 404/422。塞进 identity 域会逼着 `identity.Handler` 的必填依赖集合里多一个
// 「匿名请求也要能走」的分支，而那正是「这个端点到底要不要登录」只能靠注释
// 维系的开端（`internal/billing/callback_http.go` 有同款说明）。
//
// # 验签能力从哪来（当前**未装配**）
//
// 旧系统经 `PluginVerificationDriver::verifyCallback` → `runtime->execute(
// 'verification', <slug>, 'certification.verify_callback', ...)` 调**进程内 PHP
// 插件**完成验签。Go 侧没有插件运行时（`internal/plugin` 只管理插件的注册、
// 配置与启停；`internal/platform/plugincall` 是**HTTP 客户端**，只会按路径发
// 请求，不会执行插件代码）。
//
// 因此本包定义 `SignatureVerifier` 能力接口，由装配层注入实现。在实现到位前：
//
//   - 端点**仍然挂载**并完成「限流 → 读报文 → 大小校验」，然后以 **501
//     PLT_NOT_IMPLEMENTED** 显式拒绝，detail 写明缺什么与谁能解；
//   - **绝不**退化成「总是通过」（那等于对外宣称任何伪造回调都被接受），
//     也不返回 401（401 是「你签名错了」，会让服务商去查自己的密钥，
//     而真正的原因是我方没有验签实现）；
//   - 拒绝是**零副作用**的：不写行、不写审计、不消费任何一次性凭据。
//
// # 解除条件
//
//  1. **验签实现**：实现 `SignatureVerifier` 并注入 `HandlerDeps.Verifier`。
//     两种可选路径：
//     a. 在 Go 侧复刻服务商的签名算法（需服务商公钥/密钥 + 算法文档）；
//     b. 建一个能执行插件代码的桥（例如把 old_backend 的插件运行时包成
//     内部服务），由适配器经它调用 `certification.verify_callback`。
//     注入后 `POST /client/webhooks/verification` 即可上线，本包无需改动。
//  2. **路由接线**（协调者）：`cmd/api/routes.go` 的 `apiRoutes` 增加
//     `{http.MethodPost, "/client/webhooks/verification", authPublic, "webhooks", true, ""}`，
//     并在公开端分组调用 `handlers.webhooks.MountPublic(r)`、`probeCovered` 同样调用；
//     `api/openapi.yaml` 的 `clientVerificationWebhook` 改为 `x-implemented: true`。
//     注意：`wired=true` 会同时受 `unwiredGate` 管辖——若验签器仍未装配，
//     建议先保持 `x-implemented: false` 与 `wired=false`（端点返回 503
//     「仓储未接线」），待验签器落地后一并翻真。两种选择的差异是
//     「503 说服务没接线」vs「501 说能力没做」，**都必须零副作用**。
//  3. **限流的多实例正确性**：当前 `ratelimit.Limiter` 是进程内的。公开入口
//     在多实例部署下实际限额放大 N 倍，与 QUEUE 里「开放 API 限流」同一根因。
package webhooks
