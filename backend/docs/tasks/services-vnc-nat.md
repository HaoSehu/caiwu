# 批次 services-vnc-nat

**状态**：DONE（4 个端点全部实现，四类测试齐备；**待协调者接线 + 契约标记**）
**建立**：2026-11-22
**域**：`services`（Go 包 `internal/services`）
**端点**：`clientGetServiceVncTicket` + `clientListServiceNatRules` + `clientCreateServiceNatRule` + `clientDeleteServiceNatRule`

## 0. 端点进度

| # | operationId | 方法/路径 | 状态 |
| ---: | --- | --- | --- |
| 1 | `clientGetServiceVncTicket` | `GET /api/v1/client/services/{id}/vnc_ticket` | **已实现**，待接线 |
| 2 | `clientListServiceNatRules` | `GET .../{id}/nat_rules` | **已实现**，待接线 |
| 3 | `clientCreateServiceNatRule` | `POST .../{id}/nat_rules` | **已实现**，待接线 |
| 4 | `clientDeleteServiceNatRule` | `DELETE .../{id}/nat_rules/{rule_id}` | **已实现**，待接线 |

## 1. 交付物

| 文件 | 内容 |
| --- | --- |
| `internal/services/vnc_nat.go` | 领域层：VNC 票据用例 + NAT 规则用例 + 上游响应解析（三/五种信封形状） |
| `internal/services/vnc_nat_http.go` | HTTP 层：4 条路由（独立 `MountClientVncNat`）+ DTO + 错误映射 |
| `internal/services/vnc_nat_test.go` | 32 条领域单测（真实 plugincall.Client + httptest 上游） |
| `internal/services/vnc_nat_http_test.go` | 34 条 HTTP 单测（四类路径 + 本批特有边界） |
| `cmd/adapter/services_plugin.go` | `NewServicesPluginClient`：用 `APP_KEY` + `platform_secrets` 构造插件的 `plugincall.Client` |
| `internal/services/http.go` | **改动 1 处**：把 `Handler.clientUserID` 抽成包级 `requireClientUserID` 供三个 handler 共用 |

## 2. 复用而非新造

**没有**新建「PluginCaller」之类的中间抽象。`internal/services/power.go`
（并行批次）已经落地 `UpstreamTargetReader` + `*plugincall.Client` 这对组合，
本批直接复用：

```
loadOwn → consoleReachable → requiredTarget(reader) → plugincall.Client.Do
```

`plugincall.Client.Do` 是**唯一**的出站出口：凭据附加、4 MiB 响应体上限、
四个错误哨兵、RFC3986 编码全部复用它，本批没有自建 `http.Client`。

## 3. 关键设计裁决

### 3.1 VNC 票据：`Cache-Control: no-store`

票据是短期凭证。响应不带 `no-store` 就会被中间缓存、共享代理或浏览器历史留下。
测试断言了该头（`TestHTTPVncTicketSuccess`）。

上游未声明有效期时按 **60 秒**保守推算，并把 `UpstreamDeclared=false` 记录在
领域对象上——「本平台假设」与「上游承诺」必须可区分。

### 3.2 NAT 规则：本地无表，删除前先验归属

`catalog_service_upstream_bindings` 之外**没有任何 NAT 规则表**（新库旧库都没有），
真源完全在上游。因此：

- 列表直接透传上游（不落副本 → 不存在「本地与上游不一致」）；
- **删除前必须先拉列表确认 rule_id 属于该服务**。上游规则 ID 是全局的，
  不校验就能删别人的端口映射。列表拉不到时**不删除**（502），
  因为「无法校验归属」等于「不能执行」。
- 测试 `TestNatDeleteForeignRuleIs404AndNoUpstreamDelete` 断言越权时
  **零次上游 DELETE**。

### 3.3 rule_id 必须过字符集校验（安全边界）

`rule_id` 会被拼进上游 URL 路径 `/v1/hosts/{host}/nat_rules/{id}`。
允许 `/`、`..`、`?`、`#` 会让调用方把删除请求指向另一个上游端点。
`normalizeRuleID` 用 `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$` 拒绝这些字符，
且在**域层**就拒绝（不消耗上游资源）。两条防回归测试覆盖。

### 3.4 变更类必须带幂等键

建/删规则都在 `plugincall.Request.IdempotencyKey` 上传键。缺键：
HTTP 层 422 `PLT_IDEMPOTENCY_KEY_INVALID`（且**先于** body 校验），
域层再兜一次。测试用真实 httptest 上游断言 `Idempotency-Key` 头真的到了。

### 3.5 状态码口径（与契约对齐）

| 情形 | 状态码 | 理由 |
| --- | --- | --- |
| 服务状态不允许 VNC/NAT | **409** | 契约 `clientGetServiceVncTicket` 声明 409 |
| 上游端口冲突 / 配额耗尽 | **409** | 契约 `clientCreateServiceNatRule` 声明 409（不是 422：那是当前状态冲突） |
| 入参非法（协议/端口/IP） | 422 | spec 的 enum / min / max |
| 规则不存在或不属于该服务 | **404** | 越权与不存在同形，不泄露存在性 |
| 上游不可达 / 响应不合约定 | **502** | 排障方向在对方（复用 `CodeSVCUpstreamUnavailable`） |
| 服务没有上游绑定 / base_url | **503** | 部署缺配置，重试不会好（复用 `CodeSVCUpstreamNotConfigured`） |
| 凭据取不到 | 500 | 我方配置问题，detail 不外泄 |

`CodeSVCUpstreamUnavailable` / `CodeSVCUpstreamNotConfigured` 由 `power_http.go`
定义于本包；本批复用，不新增码。

### 3.6 与旧系统的差异（migration 规则要求显式记录）

| 维度 | 旧系统 | 本批 Go | 理由 |
| --- | --- | --- | --- |
| NAT 数据来源 | 抓上游自定义模块 HTML 表格（DOMXPath） | 结构化 JSON 接口 | HTML 解析对模板改版零容忍 |
| 「不支持 NAT」 | 返回 `supported:false` 的伪成功 | 409 problem | 「没这项能力」与「有但为空」必须可区分 |
| VNC | 返回 noVNC 中转 URL + Redis 票据 + 兑换端点 | 只签发上游票据 | relay/noVNC 需 Redis 键空间与前端约定，属独立批次 |
| VNC 密码 | 连同 `vnc_credentials` 返回 | **不返回任何凭据** | 契约 `clientGetServiceVncTicket` 只有 ticket + expires_at |

## 4. 待协调者做的事（coordinatorTodo）

1. **接线**（`cmd/api/routes.go`，本批硬规则禁改）：
   - 在 `HandlerDeps` 里加一个 `*svcs.VncNatHandler` 字段；
   - 构造：
     ```go
     svcPluginClient, err := adapter.NewServicesPluginClient(&adapter.ServicesPluginClientOptions{
         DB: db, AppKey: cryptoCfg.AppKey,
     })
     vncTicket, err := svcs.NewVncTicketUseCase(&svcs.VncTicketDeps{
         Services: svcRepo, Targets: svcTargets, Client: svcPluginClient, Clock: time.Now,
     })
     natRules, err := svcs.NewNatRuleUseCase(&svcs.NatRuleDeps{
         Services: svcRepo, Targets: svcTargets, Client: svcPluginClient, Clock: time.Now,
     })
     h.vncNat, err = svcs.NewVncNatHandler(svcs.VncNatHandlerDeps{
         VncTicket: vncTicket, NatRules: natRules, ClaimsFrom: claimsFromContext,
     })
     ```
   - `svcTargets` 复用 `adapter.NewServicesUpstreamTargetRepo(db)`（`power.go` 批次已有）；
   - 在 client 分组里调 `handlers.vncNat.MountClientVncNat(r)`；
   - **同时在 `apiRoutes` 表补 4 行**（`wired=true`），否则 `verifyRouteTable` 会 panic。
2. **契约标记**：`api/openapi.yaml` 4 个 operation 的 `x-implemented` 改 `true`
   （硬规则禁改，本批未动）。
3. **路由数**：+4。

## 5. 已知缺口（不在本批）

| 缺口 | 解除条件 |
| --- | --- |
| `clientRedeemVncTicket`（`GET /client/vnc_tickets/{ticket}`） | 需 Redis 票据存储 + relay 地址配置 + noVNC 前端约定；**不在本批 4 条端点内** |
| 上游路径前缀 `/v1/hosts/{host}/...` 是**推断**，未经真实插件联调 | 首个真实插件接入时核对；路径集中为 3 个常量，改一处即可 |
| NAT 规则的 `name` 字段 | 新契约 `NatRule` 没有 `name`（旧系统有）；本批按契约不返回 |
| VNC 票据的上游字段名（`ticket`/`token`、`expires_at`/`expires_in`） | 已做三形状兼容；若真实插件用第四种形状，扩 `parseVncTicket` 一个函数 |
