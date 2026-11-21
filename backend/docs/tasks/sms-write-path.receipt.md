# 批次 sms-write-path 命令回执

**执行**：2026-11-21
**状态**：39 个端点已接线，4 个 BLOCKED

## 1. 实现范围

| 分组 | 端点数 | 内容 |
| --- | --- | --- |
| 管理端只读 | 10 | 账户列表/详情、模板列表、监控概览/事件、渠道列表/详情、路由列表、路由解析预览、定价 |
| 管理端审核 | 5 | 签名 approve/reject/offline、模板 approve/reject |
| 管理端渠道 | 3 | 创建/更新/删除（删除时被路由引用 → 409） |
| 管理端路由 | 3 | 创建/更新/删除 |
| 管理端发放 | 1 | `package_grants`（**唯一需要事务**：原子写包 + 流水） |
| 管理端账户/定价 | 2 | 更新账户（payg 开关 + 单价）、更新定价 |
| 会员端签名 | 5 | 创建/更新/删除/提交审核/下线 |
| 会员端模板 | 4 | 创建/更新/删除/提交审核 |
| 会员端设置 | 4 | 防刷 GET/PATCH、智能检测 GET/PATCH |
| 会员端事件 | 2 | 防刷事件列表、智能检测事件列表 |

## 2. BLOCKED（4 个）

| 端点 | 解除条件 |
| --- | --- |
| `clientCreateSmsTestSend` | 需上游发送链路（防刷→计费→上游→明细全链路）。Go 侧零实现 |
| `clientSyncSmsSignature` | 需上游短信网关提审 + 状态同步客户端 |
| `clientSyncSmsTemplate` | 同上 |
| `clientCreateSmsPackageOrder` | 需 billing 下单链路（当前只有 Get/List/Pay/Refund） |

## 3. 迁移 000042（我裁决并落地）

侦察发现「缺的不是表，是列」。判定原则：**能用现有列等价推导的不加列**。

| 新增 | 理由 |
| --- | --- |
| `sms_templates.signature_id` | 模板必须绑定签名，否则发信不知道用哪个签名 |
| `sms_channel_routes.signature_id/template_id/category` | 路由按签名/模板匹配，`match_type` 表达不了 |
| `sms_channels.endpoint` | 上游 API 地址 |
| `sms_signatures.source_proof` | 资质证明（审核依据），与 `remark`（申请备注）语义不同——混用会让用户改备注时覆盖掉资质说明 |
| 新表 `sms_settings` | 租户级设置（防刷黑名单、观察期默认）。不能复用 `platform_settings`：那张表无 `user_id` 维度，塞进去要编码进 `group_key`，无法用唯一键约束。唯一键用生成列把 `user_id IS NULL` 折叠成 0，否则 MySQL 唯一索引把多个 NULL 视为互不相等，平台默认行会重复 |

**不加列**（由现有列推导）：`scope`（`user_id IS NULL`）、`enabled`（`status`）、`driver`（`provider_key`）、`category`（由 `scene` 映射）。

**凭据**：`sms_channels.credentials` 不落本表，走 `platform_secrets`（`owner_kind='sms_channel'`）。000019 头部「本域无密文列」的结论对写路径已不成立，已在 000042 里订正。

## 4. 契约裁决

**`SmsAccount.billing_status` 枚举冲突**：契约写 `active/suspended/observation`，DDL 是 `ok/insufficient`。

裁决：**改契约为 `ok/insufficient`**。理由：`ok/insufficient` 是计费真源；`observation`（新租户观察期）是另一个维度，属于 `SmsAntiAbuseSettings`。塞进同一枚举会让「观察期但余额充足」这种正常状态无法表示。

## 5. 错误码补齐

agent 期间用本地函数 `writeSMSConflict` 构造 409（因为 `errs` 里没有通用冲突码，而它的边界不允许改 `errs`）。它在注释里完整记录了这个取舍，并把「在 errs 补码」列为协调者待办。

我按它的建议补了三个码并删除本地构造：

| 码 | 状态 |
| --- | --- |
| `SMS_STATE_CONFLICT` | 409 |
| `SMS_DUPLICATE` | 409 |
| `SMS_CHANNEL_REFERENCED` | 409 |

现在写路径只剩 `errs.WriteProblem` 一个错误出口。

## 6. 期间修的问题

| 问题 | 处理 |
| --- | --- |
| `sqlc generate` 报 `function utc_timestamp(unknown) does not exist` | `UTC_TIMESTAMP(3)` 不被 sqlc 解析器识别（与早前 `LIMIT sqlc.arg` 同类）。改为参数化，由 Go 侧传时间 |
| `db/gen/attribute_schema.sql.go` 与 `attribute.sql.go` 重复声明 | 前者是陈旧生成物（对应的 `.sql` 已不存在）。删除后重新生成 |
| 删 import 时误删 `errors`/`strings` | 逐个补回 |

## 7. 验证

```text
go build ./...      通过
go vet ./...        通过
go test ./...       0 个 FAIL
go run ./cmd/spectest
契约核对通过：运行期路由 232 条，spec 路径 331 个，全部一致
sqlc generate       通过
```

## 8. 未做（记录）

| 项 | 原因 |
| --- | --- |
| 审计留痕（审核动作的 `reviewed_by`、更新账户的 `reason`） | `platform_activity_logs` 表已建（000041），但 Go 侧无 `audit.Writer` 实现 |
| 每路由权限码校验（`sms.manage` 等） | `RequireAdminPermission` 从未接线，属横切中间件 |
| 契约若干字段应从 spec 移除 | `per_signature_hourly_limit`、`SmsPricing.rules[]` 无落点；建议标 `x-not-implemented-reason` 或删掉 |
