# 回执：生产模拟冒烟（真库 + Redis）

**执行**：2026-11-22
**状态**：PASS

## 命令回执

```
$ go vet ./...
（无输出，exit 0）

$ go build ./...
（无输出，exit 0）

$ CAIWU_TEST_REDIS_ADDR=127.0.0.1:6379 go test -count=1 ./...
全部包通过，0 失败

$ go run ./cmd/spectest
契约核对通过：运行期路由 367 条，spec 路径 331 个，全部一致
```

## 环境

| 项 | 值 |
| --- | --- |
| 数据库 | 本机 MySQL 8 的 `idc_test`（29 个迁移全量重建：116 表 + 1 视图，版本 44） |
| Redis | 本机 `127.0.0.1:6379` |
| 启动 | `api.exe`，`HTTP_ADDR=127.0.0.1:18081` |

启动日志：`wired=340, gated_503=25, not_registered_503=2`，
`限流与动作闸门：使用 Redis（多实例正确）`，`/readyz` 的 `db` 与 `redis` 均为 `ok`。

## 发现并修复的缺陷

| # | 缺陷 | 根因 | 修复 |
| --- | --- | --- | --- |
| 1 | `site/products` 所有商品被判成 `sold_out`，价格为 `{}` | `toCatalogProductFromList` / `toCatalogProduct` 漏映射 `Stock` / `PricingCents` / `SetupFeeCents` / `SortOrder`；`EffectiveStatus()` 用零值库存派生 | 两个映射器按域模型逐字段对齐，并改为返回 error（定价解码失败显式失败） |
| 2 | 本地配了 `REDIS_ADDR` 仍报「未连接 Redis」 | `newRevoker` 在非 prod 无条件返回 nil | 非 prod 配了地址就连接；revoker 仍用进程内，client 交给 MFA/开放 API/限流 |
| 3 | `/admin/roles` 五条路由从未挂载 | `HandlerDeps.Roles` 恒为 nil，缺 `RoleRepository` 适配器 | 新增 `cmd/adapter/identity_role.go`（嵌入 identityBase、runRoleTx、行锁、1062/1451 翻译）并装配 |
| 4 | 新建/更新角色的 `created_at` / `updated_at` 为零值 | 域模型不含 DB 生成的时间戳，只回填了 ID | 写入后在同一事务内回读整行，回填时间与 staff_count |
| 5 | `/client/recharges/channels` 恒 503 | `RechargeDeps.Channels` 从未传值 | 注入 `adapter.NewPluginRechargeChannelRepo` |

## 端到端复验

| 端点 | 结果 |
| --- | --- |
| `GET /site/products` | `stock:100`、`status:"on_sale"`、`pricing_cents:{"monthly":9900}`，与库内行一致 |
| `GET /site/products/{id}` | 与列表同值（此前详情也是错的） |
| `GET /site/product_types` / `config` / `home` | 200，数据正确 |
| `GET /admin/roles` | 200，返回真实角色（含 `staff_count`） |
| `POST /admin/roles` | 201，回填 `id` 与 `created_at` |
| 重名 POST | 409 `IDN_CONFLICT` |
| `PATCH /admin/roles/{id}` | 200，`updated_at` 非零 |
| `DELETE /admin/roles/{id}` | 204；列表随即不包含该行 |
| `GET /client/recharges/channels` | 200，`[]`（无启用的支付插件，符合预期） |
| 四个受保护端点未认证 | 全部 401（路由已挂、鉴权生效） |
| `/readyz` | `db: ok`、`redis: ok` |

## 未解的已登记项（非本批缺陷）

- `POST /client/tickets/attachments`：需对象存储实现，仓库内刻意没有
  `AttachmentUploader`（避免「丢临时目录、重启即丢」的假实现）。
- 开放 API 25 条 `gated_503`：业务投影未实现（services / orders / ledger /
  sms），鉴权链已通，返回 503 是明确的能力缺口而非装配遗漏。
- `site/product_groups` 返回空：测试库未建分组数据，非本次改动范围。

## 备注

- 未提交任何 commit（按项目约定）。
- 生产库 `idc` 全程未被读写；所有操作仅针对隔离库 `idc_test`。
