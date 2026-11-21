# 批次 integration-plugins

**状态**：DOING（7 个端点全部实现且四类测试齐备；升级/扫描为**异步受理 + 显式桩执行体**；代码侧自验已全绿，待协调者接线 `cmd/api/routes.go` + 改 7 条 `x-implemented` 标记）
**建立**：2026-11-21
**域**：`integration_plugins`（Go 包 `internal/plugin`，单数）
**批次号**：5-E（`BATCH-PLAN.md:145` 记作「admin/integration_plugins 6」，
实际 pending 为 **7**，已在此处修正）

## 0. 端点进度（`docs/pending-by-domain.json` domain=integration_plugins）

| # | operationId | 方法/路径 | 状态 |
| ---: | --- | --- | --- |
| 1 | `adminListIntegrationPlugins` | `GET /api/v1/admin/integration_plugins` | **已实现** |
| 2 | `adminGetIntegrationPluginConfig` | `GET .../{id}/config` | **已实现** |
| 3 | `adminUpdateIntegrationPluginConfig` | `PUT .../{id}/config` | **已实现**（仅非敏感字段） |
| 4 | `adminUpdateIntegrationPluginStatus` | `PUT .../{id}/status` | **已实现** |
| 5 | `adminUpgradeIntegrationPlugin` | `POST .../{id}/upgrade` | **已实现**（202 受理；执行体为显式桩，见 §2.4） |
| 6 | `adminScanIntegrationPlugin` | `POST .../{id}/scans` | **已实现**（同上） |
| 7 | `adminListPluginRuntimeLogs` | `GET .../{id}/runtime_logs` | **已实现** |

## 1. 交付物

| 文件 | 内容 |
| --- | --- |
| `db/queries/plugin/plugin.sql` | 10 条查询（读 8 + 写 2），全部经 sqlc |
| `db/gen/plugin.sql.go` | `sqlc generate` 产出（**第 4 轮已全量核对一致**，见 §6） |
| `internal/plugin/model.go` | 领域模型、状态映射、schema 解析、不变量 |
| `internal/plugin/service.go` | 用例层：清单/配置/状态/日志；读写契约 `Repository` / `Writer` |
| `internal/plugin/tasks.go` | 升级/扫描：受理（202）、dedupe 键、执行体桩、`Tasks` 消费方接口 + `WithTasks` |
| `internal/plugin/http.go` | 7 条管理端路由 + DTO + 错误出口 |
| `internal/plugin/api.go` | 导出面清单与装配说明 |
| `internal/plugin/service_test.go` | 38 条领域单测（内存替身） |
| `internal/plugin/tasks_test.go` | 19 条领域单测（任务替身 + 同步调度） |
| `internal/plugin/http_test.go` | 24 条 HTTP 单测（httptest） |
| `internal/plugin/tasks_http_test.go` | 22 条 HTTP 单测（两端点 × 成功/401/403/404/422/500） |
| `cmd/adapter/plugin.go` | `Repository` + `Writer` 实现（sqlc，无手写 SQL） |
| `cmd/adapter/plugin_test.go` | 24 条 sqlmock 单测（SQL 文本 + 参数顺序 + 扫描目标） |
| `cmd/adapter/plugin_secret.go` | 插件凭据解析器（`plugincall.SecretResolver`，读 `platform_secrets` 并解密） |
| `cmd/adapter/plugin_secret_test.go` | 9 条 sqlmock 单测（含「绝不返回密文原文」守卫） |

## 2. 升级与扫描：已实现为「异步受理 + 显式桩执行体」

两个端点的**传输层与状态机已完整**：202 受理、返回契约 `BackgroundTask`、
dedupe、身份与越权、错误码全部对齐契约。缺的是**执行体的语义真源**，
因此执行体是显式桩——受理后 worker 认领即失败，原因固定为
`ErrManifestSourceUndefined`（见 §2.3）。**不伪造成功**。

### 2.1 平台异步任务表已就绪（原缺口已闭合）

原判断「全库无异步任务表」在本轮已不成立：迁移 `000043_platform_background_tasks`
与 `platform/background` 包（用例 + 适配器 `cmd/adapter/background_tasks.go`）
已落地。本批通过 `plugin.WithTasks(tasks)` 消费它，只用到 `Create` / `Claim` / `Fail`
三个方法（`Tasks` 接口定义在消费方，见 `internal/plugin/tasks.go`）。

**未装配 `WithTasks` 时**两条端点返回 500 `PLT_INTERNAL`（而不是 404）：
路径已注册，装配缺失是可行动的运维信息，伪装成 404 会让客户端以为端点不存在。

### 2.2 告警表已建（原缺口已闭合），本批仍未接入

原判断「全库无任何告警表」在**第 4 轮复核时已不成立**：
`db/migrations/000044_alerts_and_cpu_models.up.sql` 与
`internal/platform/alerts/`（`Repository` + `Service` + 管理端 `Handler`）已落地，
契约 `AlertKind` 的 `plugin_manifest_tampered` 有了落点。

本批**仍不调用**它，理由没有变：告警的触发条件是「指纹不一致」，
而指纹比对依赖清单真源（§2.3）——真源未裁决前不可能产生任何「篡改」结论，
先接通道只会多一条永远为空的管道。清单真源落地时，`executeTask` 里的
`Fail(ctx, id, ErrManifestSourceUndefined)` 换成「比对 → 一致则 Complete、
不一致则 Fail + 调 `alerts` 写入 `plugin_manifest_tampered`」，
`Tasks` 接口同时补 `Complete`（见 §4.6）。

### 2.3 缺清单真源（架构裁决项，**这是执行体为桩的唯一原因**）

旧系统 list 的语义是「扫描 PHP 插件目录 `config.php` 得到清单 → 与 DB 已安装行合并
→ 磁盘丢失的追加 `manifest_missing`」。Go 侧既无 `backend/plugins/` 目录、
`config.Config` 也无 PLUGINS_PATH 项、更无 PHP 运行时；迁移 000022 的列注释写
「新架构由编译期注册表取代」，而**该注册表并不存在**。

list 端点按 **(a) 纯 DB 视图** 实现：只返回已登记行，`installed` 恒 `true`，
语义收窄。三选一待架构裁决、结果须写进 `docs/architecture/module-mapping.md`：

- (a) 纯 DB 视图（**list 采用**，语义收窄，`installed` 恒 true，无 `manifest_missing`）
- (b) 编译期 `map[string]Manifest` 注册表（Go 侧自带清单，与旧扫描对齐）
- (c) 文件系统扫描 YAML/JSON 清单目录

**scan / upgrade 需要的是 (b) 或 (c)**：(a) 只有「库里记着什么」，
没有可比对的第二份真实指纹——用它实现扫描只会得到「自己和自己一致」的假结论。

裁决落地后要改的只有一处：`internal/plugin/tasks.go` 的 `executeTask`
（把「认领 → Fail」换成「认领 → 执行 → Complete/Fail」，并在 `Tasks` 接口上补 `Complete`）。
端点、DTO、去重、审计都不需要动。

### 2.4 执行体桩的契约表现（客户端要知道的事）

| 时刻 | 响应 / 存储状态 |
| --- | --- |
| 受理（POST） | 202，`status: "pending"`，`finished_at: null`，`error: null` |
| worker 认领后 | `running` |
| 桩失败后 | `failed`，`error` 说明「清单真源未定义」 |
| 失败后再点 | **新建**任务（终态不参与 dedupe），因此可反复重试 |

客户端不应把「202」当成「升级成功」：契约本来就是受理语义，
真实结果要看 `status`。

## 3. 与旧系统的差异（必须显式记录）

| 维度 | 旧系统 | 本批 Go | 理由 |
| --- | --- | --- | --- |
| 插件清单来源 | 扫描 PHP 目录 + DB 合并 | 纯 DB | 无 PHP 运行时（待裁决） |
| `manifest_missing` | 磁盘丢失时置 true | 不提供 | 同上 |
| `has_update` | 比对磁盘清单哈希 | 不提供 | 同上 |
| `latest_runtime_log` | 列表附带最近一条日志 | 不提供 | 前端可另调 runtime_logs（本批已实现） |
| 配置写入范围 | 非敏感 + 加密凭据 | **仅非敏感**；凭据字段 422 | Go 侧无加密实现（只有 Decrypt），写明文是迁移注释明令禁止的 |
| 启停级联 | 停用会级联把 bindings.status 置 0 | **不级联** | 绑定表写不在本批端点范围；级联策略属产品裁决 |
| 审计 | 写 `platform_activity_logs` | 写结构化日志 | 该表存在但无 Go 侧 Writer（见 §4） |
| 运行时日志状态 | `success` / `failed` | 读时映射 `success→ok` | 契约枚举是 `ok/failed/timeout`；不改历史数据 |
| `request_digest` | 无此字段 | 对 `request_meta_json` 求 sha256 前 16 位 | 契约新增字段，属派生 |
| 升级 `upgrade_diff` | 返回 added/removed/changed | 不提供 | 新契约未暴露（能力收窄，待裁决后一并实现） |
| 列表分页 | 分页（page/page_size） | **不分页** | 契约 `adminListIntegrationPlugins` 响应是 `{data:[]}` |
| upgrade/scans 的 202 响应体 | — | **`BackgroundTask`**（不是 `IntegrationPlugin` / `PluginScan`） | 见 §3.1 |

### 3.1 202 响应体：契约声明的 schema 与实现不一致（**需契约侧收口**）

契约现状（`api/openapi.yaml`）：

| operationId | 202 的 schema | 实际返回 |
| --- | --- | --- |
| `adminUpgradeIntegrationPlugin` | `IntegrationPlugin`（`.yaml:8112`） | `BackgroundTask` |
| `adminScanIntegrationPlugin` | `PluginScan`（= `BackgroundTask` + `manifest_hash`/`tampered`，`.yaml:8131`、`:15121`） | `BackgroundTask` |

实现返回 `BackgroundTask` 是**正确**的，契约声明是错的：

1. 两条端点都是**异步受理**。202 的含义是「已受理，结果稍后取」，
   而 `IntegrationPlugin` 是注册表快照——它不是任何「升级结果」，
   放回去等于让客户端误以为升级已经完成（契约自己的 description 写的是
   「升级前后校验清单指纹」，那只能发生在后台）。
2. 契约里 `PluginScan` 的 `manifest_hash` / `tampered` 只有在**扫描完成后**
   才有值。受理那一刻它们必然是 null，声明成必填之外的字段会诱导前端
   在 202 响应里读 `tampered`——读到 null 之后误判成「未被篡改」。
3. 本批不提供这两个字段（清单真源未裁决，§2.3），所以即便按 `PluginScan`
   返回也只能全 null。

**收口动作（协调者，本批禁改 `api/openapi.yaml`）**：把
`adminUpgradeIntegrationPlugin` 的 202 schema 改为 `BackgroundTask`；
`adminScanIntegrationPlugin` 的 202 改为 `BackgroundTask`
（或保留 `PluginScan` 但把两个字段标为「**仅当 status=completed 时有值**」）。
不改的后果不是「测试红」，而是前端按 `PluginScan.tampered` 生成类型后
在 202 里读到 null——**静默的错误结论**，比缺字段更难发现。

## 4. 已知缺口（登记，不在本批修）

1. **审计未落库**：`platform_activity_logs`（000041:43）表存在，但**没有任何 Go 侧
   查询与 Writer 实现**。本批沿用 `cmd/adapter/billing_auditor.go` 的 SlogAuditor
   过渡口径，写结构化日志 `plugin.status_changed`。接线审计表后替换
   `internal/plugin/http.go` 的 `auditStatusChange`。
2. **加密写入能力缺失**（**第 4 轮修正表述**）：`platform/apauth/laravel_crypt.go`
   确实只有 `Decrypt`，但**全平台已有可用的加密方向**——
   `cmd/adapter.LaravelCryptCipher.Encrypt`（`identity_apikey_admin.go:174`）
   已是 cw1 信封的生产实现，`sms_admin_write.go` 与 `settings.go` 都在用它。
   缺的不是「加密算法」，而是**本域自己的凭据写入路径**：
   - `platform_secrets` 的写入仓储目前只有 sms 域私有的一份
     （`SmsChannelSecretRepo.UpsertChannelCredentials`），没有可复用的通用实现；
   - 插件凭据的读侧走的是 `cmd/adapter/plugin_secret.go`（`owner_kind='plugin'`），
     写侧必须落在**同一处**（`platform_secrets`，scope=`plugin.<domain>.<slug>.<key>`），
     否则读侧找不到它——**不能**写回 `plugin_integration_plugin_configs.secret_json`，
     那会让凭据出现两个真源。

   因此 422 拒绝分支的正确解锁条件是「实现 `Writer.SaveSecretConfig`
   写 `platform_secrets` 并同步重算 `has_secret_json` 投影」，不是「等一个 Encrypt」。
   补齐后 `UpdateConfig` 的拒绝分支收敛为实际写入，同时 `has_secret_json`
   的派生投影才有资格被更新（§6.1 的防损坏设计在那时才有写方）。
3. **跨域直连 SQL 待收敛**：`cmd/adapter/identity_verification.go:390-395` 有手写 SQL
   直连 `plugin_integration_plugins LEFT JOIN plugin_integration_plugin_configs`
   （当年 plugin 域不存在时绕过 sqlc）。本批不改（属 identity 域文件），
   登记为待收敛：应替换为调用本域适配器或在 `db/queries/plugin/` 增加对应查询。
4. **`plugin_integration_plugin_bindings` 未使用**：本批 7 个端点不需要绑定表。
5. **`CodePLG*` 未登记**：`errs.go` 只预留了 `DomainPLG` 前缀，
   本批用本地常量 `CodePLGDomainConflict` + `writeProblemWithStatus`（409）。
   登记到 `platform/errs` 后删除本地实现（与 `upstream/http.go` 的同名函数一起上提）。
6. **升级/扫描执行体是显式桩**（§2.3）：受理与状态机完整，执行体固定失败。
   清单真源裁决后只需改 `internal/plugin/tasks.go` 的 `executeTask` 并给
   `Tasks` 接口补 `Complete`。
7. **`platform_background_tasks` 的读路径不选 `payload_json`**（该包自身的已知限制）：
   worker 执行时拿不到入参。本批执行体是桩，不受影响；实现真执行体前
   需先补齐 `GetBackgroundTask` 的列集并重新生成。
8. **审计不落库**：升级/扫描受理的 `plugin.upgrade_requested` /
   `plugin.scan_requested` 与 `plugin.status_changed` 同样只写结构化日志。

## 5. 协调者收口清单（严格串行）

1. `sqlc generate` —— 本批**没有新增 SQL**（复用已生成的 `db/gen/plugin.sql.go`
   与 `db/gen/background_tasks.sql.go`），因此本步与其他批解耦。
   **第 4 轮复核**：原先挡路的 `db/queries/billing/client_ops.sql` 的
   `UTC_TIMESTAMP(3)` 已被另一批改掉，全量生成已实测可跑通，
   且产出与仓内 `db/gen/{plugin.sql.go,querier.go,models.go}` **逐字一致**（§6 第 4 轮）。
2. `npm run gen:api-types` —— 需把 **7** 条 `x-implemented` 改 `true`
   （`api/openapi.yaml` 的 `adminListIntegrationPlugins` /
   `adminGetIntegrationPluginConfig` / `adminUpdateIntegrationPluginConfig` /
   `adminUpdateIntegrationPluginStatus` / `adminListPluginRuntimeLogs` /
   `adminUpgradeIntegrationPlugin` / `adminScanIntegrationPlugin`）。
   ⚠ `api/openapi.yaml` 属本批**禁改**范围，此步留给协调者。
   **同时需修 202 的响应 schema**（§3.1）：upgrade 的 202 现在声明成
   `IntegrationPlugin`、scans 声明成 `PluginScan`，而实现返回 `BackgroundTask`。
3. `cmd/api/routes.go`：
   - `apiHandlers` 加字段 `plugin *plugin.Handler`；
   - `buildHandlers` 里构造：
     ```go
     pluginRepo, err := adapter.NewPluginRepo(db)
     taskRepo,  err := adapter.NewBackgroundTaskRepo(db)
     taskSvc,  err := background.NewService(taskRepo, nil)
     pluginSvc, err := plugin.NewService(pluginRepo, pluginRepo, plugin.WithTasks(taskSvc))
     pluginH,  err := plugin.NewHandler(plugin.Deps{Service: pluginSvc, ClaimsFrom: claimsFrom})
     ```
   - `/admin` 组内 `handlers.plugin.MountAdmin(r)`；
   - `probeCovered` 里加 `handlers.plugin.MountAdmin(r)`；
   - `apiRoutes` 加 **7** 条（`authAdmin`、`wired=true`）：
     ```
     {GET,  "/admin/integration_plugins",                     authAdmin, "plugin", true, ""}
     {GET,  "/admin/integration_plugins/{id}/config",         authAdmin, "plugin", true, ""}
     {PUT,  "/admin/integration_plugins/{id}/config",         authAdmin, "plugin", true, ""}
     {PUT,  "/admin/integration_plugins/{id}/status",         authAdmin, "plugin", true, ""}
     {GET,  "/admin/integration_plugins/{id}/runtime_logs",   authAdmin, "plugin", true, ""}
     {POST, "/admin/integration_plugins/{id}/upgrade",        authAdmin, "plugin", true, ""}
     {POST, "/admin/integration_plugins/{id}/scans",          authAdmin, "plugin", true, ""}
     ```
   - `cmd/api/routes.go:194` 的「plugin：整个域未实现」注释需删除
     （该行现在写的是「sms / marketing / referral / plugin」，其中 sms 与 referral 也已被后续批次实现，删除时一并核对）。
4. `go vet ./...` → `go build ./...` → `go test -race ./...` → `go run ./cmd/spectest`
5. 文档：
   - `docs/architecture/module-mapping.md` 的 plugin 行（现写
     `Integrations/ → upstream + plugin（未实现）`）；
   - `BATCH-PLAN.md:145` 的 `admin/integration_plugins 6` → `7`；
   - `docs/architecture/api-index.md` 的路由数（写 109，实测 `apiRoutes` 已 166+）。

## 6. 验证记录（本批自验）

**第 3 轮（四类测试补齐）**：

补了 2 条传输层用例，填掉「每端点 401/403/404/500」里缺的两格：

| 用例 | 覆盖 |
| --- | --- |
| `TestReadEndpointsRejectClientToken` | `GET /config` 与 `GET /runtime_logs` 的 **403**（此前只有 401） |
| `TestUpdateConfigEndpointNotFound` | `PUT /config` 的 **404**（此前只有服务层断言，无 HTTP 出口断言） |

第一条尤其重要：`TestReadEndpointsAllRequireAdmin` 只证明「缺 claims → 401」，
证明不了「已认证但端别不对」。少了它，某个读端点误用 `claims(ctx)` 而漏调
`authz.RequireType` 时，客户端令牌能读到插件清单与配置表单定义，而测试仍全绿。

```
$GO test -count=1 ./internal/plugin/             # ok（新增 2 条，全部 PASS）
$GO test -count=1 -race ./internal/plugin/       # ok
$GO vet  ./internal/plugin/                      # 0 告警
```

**第 2 轮（升级 + 扫描）**：

```
$GO build ./internal/plugin/                     # 通过
$GO vet   ./internal/plugin/ ./cmd/adapter/      # 通过
$GO test  -count=1 ./internal/plugin/            # ok（150 个顶层用例，其中 43 个为本轮新增）
$GO test  -count=1 -race ./internal/plugin/      # ok
$GO test  -count=1 ./cmd/adapter/                # ok
$GO build ./...                                  # 通过
$GO run ./cmd/spectest                           # 运行期路由 258 条，spec 路径 331 个，全部一致
golangci-lint run ./internal/plugin/             # 新增文件 0 告警
```

`spectest` 的「全部一致」只说明**本批没有引入新的路由漂移**：7 条路由的
`x-implemented` 仍为 `false`，要等协调者接线后改标记才会进入双向核对。
本批未接线（`cmd/api/routes.go` 属禁改范围），因此运行期 258 条路由里
不含 plugin —— 这是预期状态。

**第 1 轮（前 5 个端点）**：

```
$GO build ./db/gen/                     # 通过
$GO build ./internal/plugin/            # 通过
$GO vet   ./internal/plugin/            # 通过
$GO test  -count=1 ./internal/plugin/   # ok（64 条用例）
$GO test  -race ./internal/plugin/      # ok
$GO run ./cmd/spectest                  # 契约核对通过：运行期路由 174 条，spec 路径 331 个
golangci-lint run ./internal/plugin/    # 0 告警
```

`cmd/adapter/plugin.go` 的 24 条 sqlmock 用例（正式位置实测）：

```
$GO test -count=1 -run "TestSQLPlugin|TestNewPluginRepo|TestPluginRepo|TestPluginInTx" ./cmd/adapter/
# ok，--- PASS 24 条，--- FAIL 0 条
```

任务卡指定的三条命令（正式位置实测）：

```
$GO build ./internal/plugin/ ./cmd/adapter/     # OK
$GO vet   ./internal/plugin/ ./cmd/adapter/     # OK
$GO test  -count=1 ./internal/plugin/ ./cmd/adapter/
# ok caiwu/reconstruction/internal/plugin
# ok caiwu/reconstruction/cmd/adapter
```

**当时的阻塞（已在第 4 轮解除）**：`sqlc generate` 曾被
`db/queries/billing/client_ops.sql` 的 `UTC_TIMESTAMP(3)` 挡住
（sqlc v1.31.1 的 MySQL 解析器不认该函数，报
`function utc_timestamp(unknown) does not exist`）。该文件属另一批 agent。
`db/gen/plugin.sql.go` 与 `db/gen/querier.go` 的 plugin 段落当时用隔离生成
（只含 plugin 查询的 sqlc 项目）产出并同步；**第 4 轮已实测全量生成通过且与仓内逐字一致**。

**第 4 轮（sqlc 全量核对 + lint 清零）**：上面的 sqlc 阻塞已实测**解除**
（`client_ops.sql` 里的 `UTC_TIMESTAMP(3)` 已被另一批改掉）。用与 `sqlc.yaml`
逐项相同的配置（schema/查询/全部 overrides）对**全部** `db/queries/**` 跑了一次
生成到临时目录，再与仓内产物逐字比对：

```
plugin.sql.go  IDENTICAL
querier.go     IDENTICAL
models.go      IDENTICAL
```

即 `db/gen/` 的 plugin 段落不是手改的、也没有与正式配置漂移；
剩余差异只在其它批的文件里（不属本批）。临时目录已删除。

同时清零本批新增文件的 lint 告警（`golangci-lint run ./internal/plugin/` → 0 条；
`./cmd/adapter/` 只剩其它批文件的告警）：

| 文件 | 告警 | 处理 |
| --- | --- | --- |
| `internal/plugin/http_test.go` ×4 | `httpNoBody` | `nil` → `http.NoBody` |
| `internal/plugin/service_test.go` ×1 | `truncateCmp` 64→32 位比较 | 改比 `int64(gotOffset)` |
| `cmd/adapter/plugin_secret_test.go` ×3 | `errcheck`（`Resolve`/`sqlmock.New` 返回值） | 显式接收并断言；`t.Cleanup` 里检查 `Close` |

其中 `TestPluginSecretResolveNeverReturnsCiphertext` 原来丢弃了 `Resolve` 的
error——补上断言后这条测试同时钉住了「解密失败必须报错，不能静默返回空串
让插件拿空密钥」。

**第 4 轮实测（正式位置）**：

```
$GO build ./internal/plugin/ ./cmd/adapter/   # OK
$GO vet   ./internal/plugin/ ./cmd/adapter/   # OK
$GO test -count=1 ./internal/plugin/ ./cmd/adapter/          # ok / ok
$GO test -count=1 -race ./internal/plugin/ ./cmd/adapter/    # ok / ok
$GO build ./...                                              # OK
$GO build ./internal/plugin/                                 # OK（独立复验）
$GO vet   ./internal/plugin/                                 # OK（独立复验）
$GO test -count=1 ./internal/plugin/                         # ok，152 个顶层用例全 PASS，语句覆盖率 98.7%
$GO run ./cmd/spectest   # 契约核对通过：运行期路由 335 条，spec 路径 331 个，全部一致
golangci-lint run ./internal/plugin/                         # 0 告警
```

`cmd/adapter/` 整包编译在**第 4 轮期间两次**被并发编辑中的
`internal/services/` 挡住（先是 `vnc_nat.go` 的 `declared and not used`，
收口时是 `security_group.go` 的 `pluginErrorCode(...)` 返回类型不匹配）——
**第十批正在写 services 域**，与 plugin 无关。本批不碰它。

这意味着 `go test ./cmd/adapter/` 的整包结果取决于 services 当时的编译状态：
services 修好的窗口里整包 ok（第 4 轮多次实测通过）；services 又改坏的窗口里
整包变 `build failed`，但**插件相关用例单独跑始终可复现通过**：

```
$GO test -count=1 -run "TestNewPluginRepo|TestPluginRepo|TestSQLPlugin|TestPluginInTx|TestPluginSecret|TestNewPluginSecretRepo" ./cmd/adapter/
ok   （45 条 PASS）
golangci-lint run ./cmd/adapter/   # 只剩 services 的 typecheck 错误，无 plugin 条目
```

`spectest` 的「全部一致」不等于本批已接线：7 条路由的 `x-implemented` 仍为
`false`，运行期 335 条路由里**不含** plugin——`cmd/api/routes.go` 属本批禁改
范围，接线留给协调者（§5.3）。

## 6.1 一处防损坏设计（值得单列）

`UpsertPluginConfigNonSecret` 的 `ON DUPLICATE KEY UPDATE` **不覆盖**
`has_secret_json`。该列是「密文键存在性」的派生投影，只有写凭据的一方
有资格重算。本批不读不写密文，若顺手覆盖，会把旧库
`has_secret_json IS NULL 但 secret_json 非空` 的行永久改成 `{}`——
从此「配过凭据」这个事实再也没人知道，管理员会重新录入，
而旧密文仍指向已轮换的密钥（运行时鉴权全部失败且难以归因）。

守卫：`cmd/adapter/plugin_test.go` 的 `TestSQLPluginSaveConfigNeverTouchesSecret`
断言 UPDATE 分支不含该列、INSERT 分支必须含；
`internal/plugin/service_test.go` 的
`TestUpdateConfigKeepsExistingSecretProjection` 断言保存后视图仍显示「已配置」。

## 7. 契约形状说明

契约的 `PagedEnvelope` 是 `{data:[...], meta:{...}}`，而本仓 `httpx.NewPage`
产出 `{data:{list:[...], page, page_size, total, total_pages}, links:{...}}`。
本批按**本仓信封**实现（`.claude/rules/api-contract.md` 的「分页」小节是唯一真源；
且已有 52 个 `x-implemented: true` 的端点同样用本仓信封）。
这处漂移属**全局契约问题**（不是本域独有），已由各批共同承担，本批不单独修。
