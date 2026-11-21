# 批次 upstream（admin/upstream 补全 3 个端点）

**状态**：DOING（3 个端点全部实现；balance / products 的**上游取数能力**显式拒绝，
待装配层注入 reader；待协调者接线 + 契约标记）
**自验**：2026-11-22 第二轮——隔离副本 `build/vet/test/race/spectest` 全绿，
另补 fail-closed 时钟守卫与一处跨批次测试耦合（见 §8.1）
**建立**：2026-11-21
**域**：`upstream`（Go 包 `internal/upstream`）
**来源**：`docs/pending-by-domain.json` domain=upstream（count=3）

## 0. 端点进度

| # | operationId | 方法/路径 | 状态 |
| ---: | --- | --- | --- |
| 1 | `adminUpdateSupplier` | `PATCH /api/v1/admin/upstream/suppliers/{id}` | **已实现**（纯 DB 写） |
| 2 | `adminGetSupplierBalance` | `GET .../{id}/balance` | **已实现**（取数依赖注入的 reader） |
| 3 | `adminListSupplierProducts` | `GET .../{id}/products` | **已实现**（同上） |

## 1. 交付物

| 文件 | 内容 |
| --- | --- |
| `db/queries/upstream/upstream.sql` | 新增 `UpdateSupplier`（整行可编辑字段，**不含 code**） |
| `db/gen/upstream.sql.go` | `sqlc generate` 产出（协调者已生成；含 `UpdateSupplierParams`） |
| `internal/upstream/supplier_write.go` | `SupplierUpdateService` + `SupplierPatch` + PATCH 三态 `OptionalString` |
| `internal/upstream/remote.go` | 远端取数用例层 + `SupplierRemoteReader` 驱动契约 + `UnavailableRemoteReader` 显式桩 |
| `internal/upstream/http_extra.go` | `ExtraHandler` + `MountAdminExtra`（3 条路由）+ DTO + 错误出口 |
| `internal/upstream/http_extra_test.go` | 36 条传输层单测（每端点成功 / 401 / 403 / 404 / 500，加域内特有语义） |
| `cmd/adapter/upstream_write.go` | `SupplierUpdateRepository` 实现（调用 sqlc 生成的 `Queries.UpdateSupplier`） |
| `cmd/adapter/upstream_write_test.go` | sqlmock 执行形状 + 语句边界 + 生成物过期守卫 |

## 2. 为什么拆 `ExtraHandler` / `MountAdminExtra`

`cmd/api/routes.go` 属本批**禁改**文件，而 `verifyRouteTable` 会把「handler 已注册
但不在 `apiRoutes` 表里」的路由判成装配错误并在启动期 panic。把 3 条新路由并进
既有的 `Handler.MountAdmin` 会让生产启动立即崩溃。

因此沿用本仓既有先例（`billing.AdminExtraHandler` / `catalog.AdminExtraHandler` /
`ticket.ExtraHandler` / `serviceconsole`）：独立 handler + 独立 `Mount*Extra`，
由协调者同时写进 `apiRoutes` 与 `probeCovered`。测试里用 `Routes()` 单独挂子树。

## 3. balance / products 为什么显式拒绝（502），而不是伪造数据

两个端点需要**实时调用供应商上游插件**。Go 侧目前没有任何上游插件客户端
（`QUEUE.md` 的「services 剩余 18 个端点」记的是同一处架构缺口）；真正的调用
需要 provider 插件、凭据解密与各家响应适配，都不是本域能单方面决定的。

本批的做法是把「调用上游」抽象成 `SupplierRemoteReader` 注入接口：

- HTTP 层、领域校验、分页与错误映射**现在就能做完并测完**（用内存替身驱动）；
- 具备客户端的环境注入真实实现即可上线，装配层不必再改本域代码；
- 没有客户端的环境注入 `UnavailableRemoteReader`，端点以 **502 +
  `UPS_REMOTE_UNAVAILABLE`** 拒绝。

**不伪造零余额**：返回 `balance: "0.00"` 会让运营以为上游欠费而去做充值决策，
比明确报错危险得多。同类先例见 `internal/sms/provider.go` 的
`UnavailableProviderClient`。

### 3.1 解除条件（三条同时满足才可改为真实实现）

1. 存在一个实现 `SupplierRemoteReader` 的客户端（`Balance` + `Products`），
   含凭据解密（经 `platform/apauth`）与 provider 响应适配；
2. 装配层在 `cmd/api/routes.go` 构造 `SupplierRemoteService` 时注入它，
   而不是 `UnavailableRemoteReader{}`；
3. 客户端错误必须用 `ErrRemoteUnavailable` / `ErrRemoteBadPayload` 哨兵表达类别，
   **不得**把凭据、上游账号名或完整响应体放进错误文本（会进 problem 的 cause 与日志）。

契约条款（`SupplierRemoteReader` 的接口注释）已写进 `internal/upstream/remote.go`，
实现方照做即可，本域无需再改。

## 4. PATCH 供应商的关键不变量

### 4.1 编码不可修改

`upstream_suppliers.code` 是上游侧的稳定标识：旧系统 `legacy_supplier_code` 取自它，
ETL、插件回指与历史订单快照都按它对齐。允许改码会让这些引用**静默错位**
（引用仍指老编码，而供应商已换名），唯一键只能保证「不重复」，
保证不了「还是同一个上游」。因此：

- 服务层比对**现值**，不一致返回 422 并说明后果；
- SQL 层（`UpdateSupplier`）**根本没有 code 列**，是第二道保证；
- 要换编码请新建供应商并停用旧行。

### 4.2 PATCH 三态（未提交 / null / 有值）

用 `OptionalString`（`Present` + `Value`）而不是 `*string`：后者无法区分
「字段缺席」与「显式 null」，运营清空「网站」时会被静默忽略，而界面显示保存成功。
`name` / `code` 按契约 `SupplierInput.required` 是**必填**（PATCH 复用同一 schema），
缺席报 422 字段错误，不是「保持现值」。

### 4.3 0 行受影响 = 幂等成功

MySQL 默认返回 changed rows：什么都没改时 `RowsAffected()==0`，与「行已被并发删除」
无法区分。适配器在 0 行时回查主键——行在则幂等成功，行不在才 `ErrSupplierNotFound`(404)。
回查只在 0 行时发生，正常修改没有额外往返。

## 5. 与旧系统的差异（显式记录）

| 维度 | 旧系统 | 本批 Go | 理由 |
| --- | --- | --- | --- |
| 余额来源 | 调用上游插件实时取 | 同（但 reader 未接入 → 502） | Go 侧无插件客户端 |
| 商品目录分页 | 上游分页 | **本地分页**（reader 取全量） | 各家 provider 的分页参数/上限不同，硬映射会让「第 2 页」边界随 provider 漂移 |
| 无启用绑定时 | 未定义 | **422**（不是 502） | 这是运营漏配，不是上游不可达；报 502 会让运维去查网络 |
| 商品坏条目 | 未定义 | 任一条不合约定 → **整批 502** | 部分下发会让运营以为目录只有前几条而漏配 |

## 6. 已知缺口（登记，不在本批修）

1. **上游客户端缺失**（§3）：balance / products 在装配 `UnavailableRemoteReader`
   时恒为 502。这是有意的 fail-closed。
2. **`CodeUPSRemoteUnavailable` 未登记到 `platform/errs`**：`platform/` 不在本批
   范围。当前用本地常量 + `writeProblemWithStatus`（502）输出，响应体仍是
   `errs.Problem`。登记后应删除本地常量（与 `plugin/http.go` 的
   `CodePLGDomainConflict` 一起上提）。
3. **供应商 DTO 含运营自填的联系方式**：`contact_name/phone/email` 是运营录入的
   **业务联络人**，不是客户 PII，且用于回填编辑表单。余额/商品 DTO 则**只做白名单
   字段搬运**，上游响应里的账号名与密钥形态字段一律不带出。
4. **`SupplierInput` 的字段上限与库列宽/旧实现不一致**（登记，**未修**——
   `api/openapi.yaml` 本批禁改，`model.go` 的列宽常量与 `000013` 对齐，也不在本批
   写入范围）：

   | 字段 | 契约 `maxLength` | 库列宽 / 旧后端 | 现状 |
   | --- | --- | --- | --- |
   | `name` | 128 | `VARCHAR(120)` / `max:120` | 121–128 字符 → 服务层 422（不会 500） |
   | `code` | 64 | `VARCHAR(50)` / 机器标识 | 51–64 → 422 |
   | `contact_name` | 100 | `VARCHAR(60)` / `max:60` | 61–100 → 422 |
   | `contact_phone` | 32 | `VARCHAR(30)` / `max:30` | 31–32 → 422 |
   | `contact_email` | 191 | `VARCHAR(100)` / `max:100` | 101–191 → 422 |
   | `notes` | 1000 | `TEXT` / `max:4000` | 契约比库**更严**（1001–4000 被拒，旧库接受） |

   方向是安全的：契约宽于列宽时由服务层先拒（422，不是 DB 1406 → 500）；
   只有 `notes` 相反，是**功能收窄**。修法是把契约的六个 `maxLength` 改成
   120 / 50 / 60 / 30 / 100 / 4000。生成类型 `openapi.d.ts` 随之重新生成。
5. **`SupplierInput.sort_order` 缺 `minimum: 0` / `maximum: 999999`**：负值与越界值
   由服务层 `Supplier.Validate` 拒绝（422），但契约没有表达这个闭区间。
6. **PATCH 是「读现值 → 合并 → 整行覆盖」，并发编辑会丢更新**（登记，**本批不加行锁**）：
   两个运营同时改不同字段（A 只改 notes、B 只改 contact_name）时，双方都从同一份
   旧现值合并，后提交者会把前者那个字段写回旧值。`UpdateSupplier` 是整行
   `SET`，没有乐观锁列（表上无 version），因此无法在 SQL 层检测。

   **为什么不按「资金写铁律」加 `SELECT … FOR UPDATE`**：本域**没有任何金额列**
   （`model.go` 包注释），这条铁律针对资金。加锁需要把「读现值 + 合并」整体搬进
   适配器的事务（`SupplierUpdateRepository` 目前只收已合并好的实体），是契约级
   重构，且本域无 `InTx` 先例。当前取舍：供应商主数据是低频人工维护（<千行），
   PATCH 语义本就是整行替换；丢更新的后果是「某个字段没改上」，可再改一次，
   不会产生余额或状态机错误。
   若将来要修：首选给表加 `version` 列 + `WHERE version = ?`（1 行受影响 = 成功，
   0 行 = 冲突 → 409），比行锁更贴合「无事务的整行覆盖」形态。

## 7. 协调者收口清单

1. `sqlc generate` —— `UpdateSupplier` 已生成（`db/gen/upstream.sql.go`
   的 `UpdateSupplier` / `UpdateSupplierParams`），需确认无多余 diff。
2. `cmd/api/routes.go`：
   - `apiHandlers` 加字段 `upstreamExtra *upstream.ExtraHandler`；
   - `buildHandlers` 里构造：

     ```go
     supplierUpdateSvc, err := upstream.NewSupplierUpdateService(suppliers, supplierRepo)
     remoteSvc, err := upstream.NewSupplierRemoteService(suppliers, bindings,
         upstream.UnavailableRemoteReader{Reason: "UPSTREAM_CLIENT 未配置"})
     h.upstreamExtra, err = upstream.NewExtraHandler(upstream.ExtraDeps{
         SupplierUpdates: supplierUpdateSvc,
         Remote:          remoteSvc,
         ClaimsFrom:      claimsFromContext,
     })
     ```

   - `/admin` 组内 `if handlers.upstreamExtra != nil { handlers.upstreamExtra.MountAdminExtra(r) }`；
   - `probeCovered` 里同样加一行；
   - `apiRoutes` 加 3 条（`authAdmin`、`wired=true`）：

     ```
     {PATCH, "/admin/upstream/suppliers/{id}",          authAdmin, "upstream", true, ""}
     {GET,   "/admin/upstream/suppliers/{id}/balance",  authAdmin, "upstream", true, ""}
     {GET,   "/admin/upstream/suppliers/{id}/products", authAdmin, "upstream", true, ""}
     ```

   ⚠ `{id}` 必须逐字保留：spectest 按字符串精确比对路径。
3. `api/openapi.yaml`：把 `adminUpdateSupplier` / `adminGetSupplierBalance` /
   `adminListSupplierProducts` 的 `x-implemented` 改 `true`（该文件本批**禁改**）。
4. `npm run gen:api-types`。
5. `go vet ./...` → `go build ./...` → `go test -race ./...` → `go run ./cmd/spectest`。

## 8. 验证记录（本批自验）

```
$GO build ./internal/upstream/ ./internal/plugin/     # OK
$GO vet   ./internal/upstream/ ./internal/plugin/ ./cmd/adapter/  # OK
$GO test  -count=1 ./internal/upstream/ ./internal/plugin/        # ok
$GO test  -count=1 -race ./internal/upstream/ ./internal/plugin/  # ok
$GO test  -count=1 -run "Upstream|Plugin" ./cmd/adapter/          # ok
$GO test  -count=1 -race -run "Upstream|Plugin" ./cmd/adapter/    # ok
$GO build ./...                                   # 通过（隔离副本，见下）
$GO run ./cmd/spectest                            # 运行期路由 293 条，spec 路径 331 个，全部一致
```

### 8.1 第二次自验（2026-11-22，补 fail-closed 缺口）

- **`internal/upstream/`**：`go build` / `go vet` / `go test -count=1` /
  `go test -count=1 -race` 全绿；语句覆盖率 **94.1%**。
- **隔离副本全绿**（`git archive HEAD backend` + 只叠加本批 8 个文件 +
  `db/gen/{upstream.sql.go}`）：`go build ./...`、`go vet ./...`、
  `go test -count=1 ./...`、`go test -count=1 -race ./internal/upstream/ ./cmd/adapter/`
  全部通过；`go run ./cmd/spectest` → 运行期路由 111 条 / spec 路径 331 个，一致。
  **这是本批可独立落地的证据**：正式工作树同时有多个并发批次在改，
  它们的中间态（下面列出）与本批无关。
- **修掉一处跨批次耦合**：`cmd/adapter/upstream_write_test.go` 原本调用
  `ticket_sql_guard_test.go` 里的私有 `normalizeSQL`。那个文件属于 ticket 批次且
  当时**未跟踪**，一旦本批进入没有该文件的工作树，测试就 `undefined: normalizeSQL`
  编译失败（隔离副本实测复现）。现已改为本文件自带的 `upstreamNormalizeSQL`
  （带前缀避免将来同包重名）。
- **`go run ./cmd/spectest`**（正式工作树）：运行期路由 328 条 / spec 路径 331 个，
  全部一致（三条新路由尚未接线，故 spec 里仍标 `x-implemented: false`，两边自洽）。
- **新增一条测试**：`TestHandBuiltServicesRejectNilClock`（2 个子用例）。
  它挡的是「绕过构造函数手工拼服务字面量时 `now` 为 nil 函数」导致的 panic：
  `SupplierUpdateService.Update` 与 `SupplierRemoteService.resolve` 的未初始化
  守卫现在都包含 `s.now == nil`。**已用变异测试验证**：临时去掉该条件后
  用例立刻以 nil 指针 panic 失败（`supplier_write.go:189`），恢复后全绿。
  remote 服务这一处更隐蔽——只有「上游未给 `updated_at`」那条分支才会 panic，
  其余请求全绿。

### 8.2 全仓 race 的偶发失败（与本批无关）

`go test -race ./...` 期间 `internal/platform/authz` 的
`TestWaterlineTTLNotShortenedBySkewedInstance` 失败过一次（`internal/identity`
同时撞到 600s 超时被截断），单包复跑与 `-race` 复跑均 `ok`。两个包都不在本批
改动范围，登记为观察项。

**正式工作树当时被并发批次的编译错误挡住**（均不属本批文件，未改动）：

1. `db/gen/recharges.sql.go` 引入未使用的 `github.com/lib/pq`
   （sqlc 对 `/*SLICE:statuses*/?` 生成了 PostgreSQL 驱动的 import，本仓用 MySQL）；
2. `cmd/adapter/identity_member_level_admin_test.go:485` 的
   `type mysqlDuplicateError = mysqlErr1062` 引用了不存在的类型，
   且该批的 `TestMemberLevelAdminRepoNilDB` 会让零值仓储 panic；
3. `internal/content/site.go`：`SiteHandler.smsPacks` 与
   `SiteSmsPackageHandler.handleSiteListSmsPackages` 缺失；
4. `internal/content/site_test.go:168`：`SiteDeps` 无 `SmsPackages` 字段；
5. `cmd/adapter/finance_stuck_replay.go:259/265`：`auditNullableID` 未定义；
6. `cmd/adapter/menu_profiles.go:101`：`serviceconsole.MenuProfileService` 无 `Get`；
7. `cmd/adapter/ticket.go:518` / `ticket_repo_test.go:642`：`ticketGetReplySQL` /
   `ticketReopenSQL` 未定义。

这些文件均属其它并发批次（`git status` 里是它们的未跟踪/已修改项），随它们
落定而消长。判断本批是否可用，以**隔离副本全绿**为准；正式工作树恢复后应重跑
`go build ./... && go vet ./... && go test -count=1 ./... && go run ./cmd/spectest`。
