# 并行重构批次规划

> 依据：2026-11-21 对 `api/openapi.yaml`（331 个 path，279 个 `x-implemented: false`）、
> `cmd/api/routes.go`（61 条已挂路由）、`db/queries/`（10 个域、131 条查询）的实测统计。
> 本文档是可执行的分批依据，不是估算。

## 并行硬约束

以下文件被所有批次共用，**任何两个 agent 同时改都会冲突**（已逐一核实）：

| 文件 | 证据 | 冲突粒度 |
| --- | --- | --- |
| `cmd/api/routes.go` | `apiRoutes` 是单一 slice（:173）；`apiHandlers` 是单一 struct（:280）；`mountAPIRoutes`（:296）与 `buildHandlers`（:504）各是一个函数 | **整文件** |
| `internal/gen/api.gen.go` | oapi-codegen 单文件输出，39419 行 | **全量重生成** |
| `db/gen/querier.go` | sqlc 把**所有域**的查询方法聚合进一个接口（1083 行） | **整文件** |
| `db/gen/models.go` | 所有表的 model 聚合（120KB） | **整文件** |

`db/gen/<域>.sql.go` 是按域分文件的，`cmd/adapter/` 也是按域命名、**没有 registry/index 文件**——这两层可以并行。但 `querier.go` 与 `models.go` 是全局聚合，把并行的收益吃掉了。

**结论：`sqlc generate`、`oapi-codegen`、`routes.go` 接线三件事必须串行，且只能由一个写者做。**

**因此每个 agent 的工作边界是：`internal/<domain>/` + `cmd/adapter/<domain>*.go` + `db/queries/<domain>/` + `internal/<domain>/*_test.go`。**
agent 不碰上面四个文件，也不执行生成命令。协调者在每批末尾统一收口。

### 每批的正确形状

```
N 个 agent 并行写各自域（internal/ + adapter/ + queries/ + tests）
        ↓  全部完成后
协调者串行收口：sqlc generate → oapi-codegen → routes.go 接线 → go test ./...
```

不要允许 agent 自己改 `routes.go` 或自己跑生成——那会在四个共享文件上互相踩死。

## 缺口实测

| 分组 | 端点 | 已实现 | 未实现 |
| --- | ---: | ---: | ---: |
| client/sms | 25 | 0 | 25 |
| client/services | 23 | 1 | 22 |
| admin/sms | 18 | 0 | 18 |
| open/services | 13 | 0 | 13 |
| client/auth | 15 | 4 | 11 |
| admin/finance | 10 | 1 | 9 |
| admin/identity | 17 | 8 | 9 |
| admin/billing | 12 | 4 | 8 |
| 其余 ~60 个分组 | — | — | 共 164 |

可复用已有 `internal/` 域的缺口：catalog 5、finance 9、billing 14、identity 9、content 3、serviceconsole 1、upstream 3。
需要从零建域的缺口：**sms 47**、referral 5、coupons 6、verification 6、api_keys 5、help_articles 4、staff/roles/schedules 等管理端 30+。

---

## 第零批：只差前端切换（零后端工作量，可立即做）

这些 Go 端点**已经存在并通过测试**，前端仍在打 `/v2/*`。改的是 `src/api/**` 一个或几个文件，
与后端批次完全不冲突，可以立刻并行：

| 前端调用 | 切到 | 说明 |
| --- | --- | --- |
| `/v2/client/auth/info` | `/client/auth/me` | 形状从信封改为平铺，需同步 `readClientProfile` |
| `/v2/client/password` | `/client/auth/me/password` | |
| `/v2/client/tickets*` | `/client/tickets*` | 仅列表/详情/回复/关闭/管理端转移已实现 |
| `/v2/client/notices*` | `/client/notifications/notice_reads` | 只有已读状态一条，公告正文仍缺（见第四批 4-F） |

注意：`/v2/client/services` 的**列表**也有 Go 实现，但控制台外壳的详情/运行态等没有，
所以服务实例这一族要等第一批，不能在这里切。

---

## 第一批：解锁浏览器验收（最高优先级）

**目标**：让服务控制台在浏览器里真正打开，从而把已经切好的服务流水纳入端到端验收。

现状：控制台外壳依赖 `/api/v2/*`，而共享 HTTP 客户端对 `/v2/...` 直接拒绝，页面根本打不开。
Go 侧 `/client/services` **只有列表一条路由**（`internal/catalog/http.go:128`），详情、运行态、连接、监控、安全组全部没有实现。

| 批次 | 范围 | 端点 | 依赖 |
| --- | --- | ---: | --- |
| 1-A | `client/services` 只读：overview / 详情 / connection / metrics / module_status / operation_logs / power_state | 7 | 无 |
| 1-B | `client/services` 写：power_actions / password_resets / reinstall* / auto_renew / renewals / upgrades / traffic_packages | 9 | 1-A |
| 1-C | `client/services` 网络：security_groups + rules + apply、nat_rules、vnc_ticket | 6 | 1-A |
| 1-D | 前端切控制台外壳：`src/api/domains/services.ts` 的 `/v2/client/services/*` → `/client/services/*` | — | 1-A/B/C |

1-A 完成后 1-B 与 1-C 可**并行**（前者写 provisioning 写路径，后者写网络子域，文件不重叠）。
1-D 必须等三者全部完成，由协调者统一改 `services.ts` 一个文件。

**这一批完成后**：`e2e/go_service_ledger_blocked.spec.ts` 会开始失败——那是预期信号，
应删除它并恢复 [`e2e/go_service_ledger.spec.ts`](../frontend-user-v4-console/e2e/service-console.spec.ts) 风格的
「切标签 → 看流水」用例。同步把 `e2e/service-console.spec.ts` 的 4 条用例从 v2 切到 Go 路径。

## 第二批：账务链路补齐（高优先级）

| 批次 | 范围 | 端点 | 依赖 |
| --- | --- | ---: | --- |
| 2-A | 下单 + 混付 + 支付回调挂路由（服务层已存在，只差 HTTP + 装配） | ~6 | 无 |
| 2-B | admin/billing 剩余 8：退款流程、待退款队列、冲抵 | 8 | 2-A |
| 2-C | admin/finance 剩余 9：手工调账、对账差异查询/处理、ack_pending 核销 | 9 | 需先补迁移表（见下） |
| 2-D | 前端购物结算切 Go：`/v2/client/invoices`、`/v2/client/orders` | — | 2-A |

2-C 的前置：`admin/finance` 的对账差异与手工调账**连仓储和迁移表都缺**（README 已注明），
必须先补迁移，不能只写 handler。这一步要单独拆成一个"补 schema"子任务，且**必须串行**。

## 第三批：短信域从零建设（最大单块）

47 个端点、13 张迁移表已存在、无任何 Go 代码。

| 子批次 | 范围 | 端点 |
| --- | --- | ---: |
| 3-A | 账户与计费：account / account balances / packages catalog / packages / packages orders / transactions | 8 |
| 3-B | 签名：client signatures CRUD + submit/sync/offline，admin 审批 | 9 |
| 3-C | 模板：client templates CRUD + submit/sync，admin 审批 | 8 |
| 3-D | 消息：messages 列表/详情/收件人/聚合、test_sends、open sms messages | 8 |
| 3-E | 管理端：channels / channel_routes / pricing / monitor / anti_abuse / smart_check | 10 |
| 3-F | open API：`/open/sms/*` 四个端点 | 4 |

3-A 必须先做（账户是所有其他子域的外键前提）。3-B/C/D 可并行，3-E/F 依赖 A。

**注意**：`internal/sms` 目前完全不存在。每个子批次都要新建包，
协调者在合并时要确保 `cmd/api/routes.go` 的 sms 段落一次性加齐，避免多次改同一区域。

## 第四批：会员端剩余缺口

| 批次 | 范围 | 端点 |
| --- | --- | ---: |
| 4-A | client/auth 剩余 11（验证码、改绑、重置密码） | 11 |
| 4-B | client/verification 6（实名认证流程） | 6 |
| 4-C | client/api_keys 5 + client/webhooks 2 | 7 |
| 4-D | client/referral 4 + admin/referral 1 + admin/referral_withdrawals 5 | 10 |
| 4-E | client/coupons 3 + admin/coupons 3 + admin/coupon_campaigns 1 | 7 |
| 4-F | client/notices 4 + site/notices 2 + client/notifications 剩余 4 | 10 |
| 4-G | client/help_articles 2 + site/help_articles 2 + client/tickets 剩余 3 | 7 |
| 4-H | client/recharges 3 + client/payments 2 + admin/recharges 1 | 6 |

4-A 到 4-H **彼此独立**，可全部并行；它们只共享 `routes.go`，由协调者合并。

## 第五批：管理端与站点

| 批次 | 范围 | 端点 |
| --- | --- | ---: |
| 5-A | admin/catalog 5 + admin/product_groups 4 + admin/product_types 2 + admin/product_releases 3 | 14 |
| 5-B | admin/identity 剩余 9 + admin/staff 4 + admin/roles 3 + admin/permissions 1 | 17 |
| 5-C | admin/content 2 + admin/media 2 + admin/media_files 1 | 5 |
| 5-D | admin/database 6 + admin/log_* 7 + admin/alerts 3 | 16 |
| 5-E | admin/integration_plugins 6 + admin/settings 2 + admin/dashboard 1 | 9 |
| 5-F | site/* 剩余 12（config/home/seo/content/purchase_context/sms_packages 等） | 12 |

5-D 与 5-E 属于平台能力，与业务域无耦合，可最早启动。

---

## 依赖图（哪些必须先做）

```
1-A ──┬─> 1-B ──┐
      └─> 1-C ──┴─> 1-D（前端统一切换）
2-A ──┬─> 2-B
      └─> 2-D（前端）
2-C 需要先补 schema（串行）
3-A ──┬─> 3-B
      ├─> 3-C
      ├─> 3-D
      └─> 3-E/F
4-*  全部独立
5-*  全部独立（5-D/5-E 可最先启动）
```

## 每批的完成定义

一个批次算完成，必须同时满足：

1. `internal/<domain>` 的单测覆盖成功路径 + 参数校验 + 数据库错误；
2. `db/queries/<domain>/*.sql` 写好，且协调者执行 `sqlc generate` 后无多余 diff；
3. 路由由协调者加到 `cmd/api/routes.go`，且 `cmd/api/routes_gate_test.go` 通过；
4. `go test ./... && go vet ./... && go build ./...` 全绿；
5. 涉及前端切换的批次，额外要求 `npm run test:unit` 与对应 e2e 通过。

不满足第 3 条的（只写了 domain 没接线）**不算完成**——这正是当前 provisioning 的状态。

## 并行度建议

- 同时最多 **4 个**写代码的 agent：受 `routes.go` 合并与 sqlc 生成串行化限制，再多只会让协调者排队。
- 只读调研类 agent 可以更多，不参与合并。
- 每批合并后跑一次全量 Go 测试，避免错误累积到下一批。
