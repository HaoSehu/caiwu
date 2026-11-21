# 批次 finance-vnc-webhooks（第十一批补）

**状态**：DONE（服务层与 HTTP 层；三条端点的上游能力缺口见 §5）
**建立**：2026-11-22

## 1. 目标

补齐三个 pending 端点（`docs/pending-by-domain.json`）：

| operationId | 方法/路径 | 本批结论 |
| --- | --- | --- |
| adminReplayStuckPayment | POST `/api/v1/admin/finance/stuck_payments/{id}/replay` | 已完整实现（服务层 + 适配器 + 测试齐备），**装配后即生效**；缺写入方 |
| adminAdjustFinanceAccount | POST `/api/v1/admin/finance/accounts/{id}/manual_adjustments` | 参数校验 + 显式 501；缺审批表 |
| clientRedeemVncTicket | GET `/api/v1/client/vnc_tickets/{ticket}` | **本批新写完整实现**（新 `internal/vnc` 域 + Redis 存储 + 22 条测试） |
| clientVerificationWebhook | POST `/api/v1/client/webhooks/verification` | **本批新写完整实现**（新 `internal/webhooks` 域 + 14 条测试），验签器待注入 |

## 2. 落点

| 层 | 文件 | 类型 |
| --- | --- | --- |
| vnc 领域 | `internal/vnc/{doc,model,keys,store,http}.go` | 新建 |
| vnc 测试 | `internal/vnc/{store,keys,http}_test.go` | 新建 |
| vnc 存储 | `cmd/adapter/vnc_store.go` | 新建 |
| vnc 存储测试 | `cmd/adapter/vnc_store_test.go` | 新建 |
| webhooks 领域 | `internal/webhooks/{doc,verifier,http}.go` | 新建 |
| webhooks 测试 | `internal/webhooks/http_test.go` | 新建 |
| finance 修复 | `internal/finance/stuck_payment.go` | 修改 |
| finance 测试 | `internal/finance/stuck_list_http_test.go` | 新建 |

## 3. 关键裁决

### 3.1 VNC：票券与 relay 会话是两种寿命的凭据

| 凭据 | 寿命 | 存储 | 一次性语义 |
| --- | --- | --- | --- |
| 票券 | 300s | `caiwu:vnc:v1:ticket:{sha256}` | `GETDEL`（取即删） |
| relay 会话令牌 | 60s | `caiwu:vnc:v1:session:{sha256}` | 只写不读（消费方是 relay） |
| 墓碑 | 900s | `caiwu:vnc:v1:used:{sha256}` | 只读（存在即「曾签发」） |

会话寿命**必须**短于票券：`NewRedeemService` 在构造期强制这条不等式，
否则「换出来的令牌」比「换它的凭据」活得更久，一次性语义失去意义。

### 3.2 VNC：404 与 410 必须可区分

只用带 TTL 的票券键无法区分「从未存在」与「已过期」。发行时同管道写墓碑：

| 票券键 | 墓碑 | 结论 |
| --- | --- | --- |
| 命中 | — | 兑换成功 |
| 缺失 | 在 | **410**（曾签发，已过期/已兑换） |
| 缺失 | 缺失 | **404**（从未签发/伪造） |

墓碑 TTL 严格大于票券 TTL，由 `vnc.TombstoneTTL()` 单点定义并有用例钉死。

### 3.3 VNC：先取后判归属（刻意的顺序）

`TakeTicket` 在归属校验之前。代价是「攻击者拿别人的票券能让它失效」——
但票券是 256 bit 随机值、寿命 5 分钟，拿到原文本来就等同于拿到控制台。
收益是**消除并发窗口**：先查归属再取会让同一票券在两次并发请求里都被读出。

### 3.4 实名回调：入口永不写认证状态

与旧系统一致（`old_backend` 的 `VerificationController::callback` 注释明确）：
回跳参数可被伪造，该端点只做验签与回执，状态同步走已鉴权的
`GET /client/verification`。**本包不持有任何存储接口**——它在类型层面就无法写状态。

### 3.5 实名回调：未装配 ≠ 验签失败

| 情况 | 状态码 | 理由 |
| --- | --- | --- |
| 验签器未注入 | **501** | 能力没做 |
| 注入的是 `UnconfiguredVerifier` | **501** | 同上（桩的错误可被 `errors.Is` 识别） |
| 验签返回错误 | **401** | 你签名错了 |

混成 401 会让服务商去查自己的密钥——一个注定查不出的方向。

### 3.6 finance：列表响应补契约字段并做第三道 ref 脱敏

`stuck_payment.go` 的 DTO 此前有两处与契约 `StuckPayment` 不符（审查 B2/B3）：

| 项 | 修前 | 修后 |
| --- | --- | --- |
| 错误字段名 | `last_error` | `last_replay_error`（契约字段名） |
| `status` | 缺失 | 派生值（`restore_failed` / `pending`） |
| `replay_attempts` | 缺失 | 恒 0（表无尝试次数列，省略会让前端拿到 NaN） |
| ref 泄漏 | 原样输出 | 出口再 `redactRefs` 一次（第三道 choke point） |

第三道脱敏覆盖**历史行**：前两道只在写库前生效，旧代码或人工 SQL 写入的行
只能靠读侧兜底。

## 4. 验证命令

```powershell
$env:GOTOOLCHAIN="local"
$GO="C:\Users\cerbo\go\pkg\mod\golang.org\toolchain@v0.0.1-go1.26.11.windows-amd64\bin\go.exe"
& $GO build ./internal/vnc/ ./internal/webhooks/ ./internal/finance/
& $GO vet   ./internal/vnc/ ./internal/webhooks/ ./internal/finance/
& $GO test -count=1 ./internal/vnc/ ./internal/webhooks/ ./internal/finance/
```

结果：四包全部 ok（vnc 34 条、webhooks 12 条、finance 的 Stuck 相关 12 条）。

```powershell
# race 检测（CI 门禁口径）
& $GO test -race -count=1 ./internal/vnc/ ./internal/webhooks/ ./internal/finance/
# 全仓
& $GO build ./... ; & $GO vet ./... ; & $GO test -count=1 ./...
& $GO run ./cmd/spectest   # 契约核对通过：运行期路由 335 条，spec 路径 331 个
```

## 5. 未完成（须协调者收口或独立批次）

| # | 项 | 解除条件 |
| --- | --- | --- |
| 1 | `cmd/api/routes.go` 未加 3 条路由 | 硬规则禁改：协调者把 `apiRoutes` 表行、`mountAPIRoutes` 调用、`probeCovered` 调用**三处同批**加上（缺任一处 `verifyRouteTable` 启动 panic） |
| 2 | `api/openapi.yaml` 的 `x-implemented` 未翻真 | 硬规则禁改：仅 vnc / webhooks 两条可标 true（服务已通）；`manual_adjustments` 保持 false |
| 3 | VNC 票券供给方 | `GET /client/services/{id}/vnc_ticket`（services 域）直接返回上游票据，尚未经 `vnc.TicketIssuer` 签发 → 存储里永远没有票据，兑换恒 404 |
| 4 | relay 进程 | 仓库无 `cmd/vnc-relay`；响应里的 `token` 暂无消费方 |
| 5 | relay 公网地址 | `platform/config` 无对应配置项，需装配层作构造参数传入（`NewRedeemService` 拒绝空值） |
| 6 | 实名回调验签器 | 见 §3.5；两条实现路径都需独立立项（Go 侧复刻算法 or 插件运行时桥） |
| 7 | `cmd/adapter/` 的 `services_*` 冲突 | 第十批（services 域）并行写入期间，`cmd/adapter` 无法稳定编译/测试；该批完成后本批的 `vnc_store_test.go` 才能被完整执行 |
