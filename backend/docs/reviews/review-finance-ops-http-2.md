# 审查报告：finance-ops-http（第 2 道，运维与故障排查视角）

**结论**：FAIL
**审查人**：冷启动子会话（第 2 道）

独立性说明（如实披露）：为对齐输出结构检索报告模板时，工具输出带出了第 1 份报告的大部分条目文本（B1–B5、N1–N13），因此**无法声称完全未受其提示影响**。本报告保留的每一项均已在代码、SQL、迁移或 chi v5.5.0 源码中独立复核（B1 另写临时程序实测覆盖行为；B2/B3/B4/B6 的关键证据均为本次新查的调用链与文件行），并补充了第 1 份报告未涉及的运维视角条目（生产者缺失、ref 内存认领与幂等契约冲突、重放审计字段缺口、队列指标缺失、文档同步缺失等）。若需严格互不知情的双审，应另起一次不检索既有报告的会话重审。

审查对象：提交 `272c7d6d`（`Feat(finance): 滞留支付列表与新客户日报`），当前 HEAD `a4775595` 已包含该提交。工作区另有 open-api 批次的未提交改动（`cmd/api/routes.go`、`api/openapi.yaml` 等），不属于本批范围，本报告只按 finance 批文件本身下结论；涉及行号时以**当前工作区**为准，并同时给出函数名，便于行号漂移后复核。

审查方式：通读本批全部新增文件及其上下游（`internal/billing`、`cmd/adapter`、`internal/platform/httpx`、`internal/platform/db`、`cmd/etl`、`db/queries`、`db/migrations`、chi v5.5.0 模块源码），并用以下命令交叉核对：

```
go build ./...                                   # exit 0
go vet ./...                                     # exit 0
go test -count=1 ./internal/finance ./cmd/adapter ./cmd/api
                                                 # 三个包全部 ok
gofmt -l/-d  本批相关文件                        # 有命中，见 N8
```

另外用 chi v5.5.0 写了一个 20 行临时程序，实测「同一 pattern 在同一个 Mux 的两个 Group 里各注册一次」的行为（结果见 B1）。**未启动服务、未连实库、未重跑 spectest**；迁移与 SQL 语义均以代码与迁移文件为据，需要实库才能确认的点已明确标注。

---

## 结论摘要：五个问题的直接回答

| # | 问题 | 回答 |
| --- | --- | --- |
| 1 | 滞留加钱失败时，运维能否定位到具体哪笔、哪个用户、多少钱？ | **部分能，但真实事故里不够用**。数据模型有 `invoice_id/user_id/amount_cents`，但：列表没有按用户/账单筛选（表上索引却没用）、没有单条详情入口、没有尝试次数与最后尝试时间、`last_error` 可能泄漏 `ref` 且可能根本写不进去（B5、N1、N2、N3）。更关键的是：现网没有任何代码会往这张表写（B2），列表永远为空。 |
| 2 | 两个管理员同时点「重放」会怎样？CAS 够不够？ | **CAS 只保证「闭环至多一次」，不保证「加钱至多一次」**。两次请求都能通过 `Detail` 的 `replayed_at IS NULL` 检查；唯一的互斥是单进程内存里的 `ref` 认领，多实例或进程重启即失效。表里没有请求级幂等记录、没有行级 claim/租约、没有操作人/原因/回补台账关联，`MarkPendingRestoreReplayed` 还忽略调用方传入的时间（B4）。 |
| 3 | 三张表的一致性如何保证？重放成功但标记失败会怎样？ | 余额与台账在**同一个 billing 事务**里，资金侧是一致的。但「Restore 提交成功、Mark 失败」会发生：`BalanceBridge.Restore` 认领 `ref` 时先删内存条目，第二次调用直接报「凭据不存在」——与 `billing.BalanceOperator` 契约要求的「按 ref 幂等」相反。结果是记录永远 open、`last_error` 被覆盖成误导性文案、队列永久卡住；进程重启则**所有** open 记录都不可重放，且没有人工闭环出口（B3）。 |
| 4 | 000040 的 down 会不会丢数据？何时可安全执行？ | **会，且是销毁滞留资金的唯一台账**。down 就是 `DROP TABLE`。好在仓库自带的 `etl migrate down` 按文件名含 `finance` 直接拒绝（exit 7）。安全执行条件只有两个：表从未写入过（当前正是此状态，因为 B2 无写入方），或全表已导出并核对。一旦有真实记录，执行 down 等于让「哪些预扣还没补」永久失去证据（R1）。 |
| 5 | `new_customer_daily` 按注册时间算「新客户」，是否误解？ | **「新客=注册」本身与旧系统一致，不算误解**（旧 `dailyCustomerSummary` 也按 `users.created_at`）。但这份新实现有三处真误解：把 spec 的 `new_users` 当成整张报表、丢掉 `paid_users/income_cents`；过滤 `deleted_at`，与既有财务原则相反；按 UTC 分日而旧系统按 +08 分日，跨系统对不上账。加上该 handler 实际被同路径的旧实现覆盖、根本没有上线（B1、B6）。 |

---

## 阻塞问题

### B1 同一路径注册两次，本批新增的日报 handler 在生产永远不生效

**位置**

- `internal/finance/http.go:154-162`（`Handler.MountAdmin` 注册 `/admin/finance/reports/new_customer_daily`）
- `internal/finance/admin_extra.go:607-614`（`AdminExtraHandler.MountAdmin` 注册同一 method+path）
- `cmd/api/routes.go:506,519`（同一 admin `chi.Group` 内先后调用两个 `MountAdmin`；当前工作区行号）

**现象**

chi v5.5.0 的 `Group` 共享同一棵 routing tree（`mux.go:268-273` → `With` 复制 `tree`），`node.setEndpoint`（`tree.go:353-400`）对同一 method 是**直接覆盖**，不报错。临时程序实测：两个 Group 先后注册 `GET /x`，请求命中第二个 handler；`chi.Walk` 只返回 1 条（walk_entries=1）。

因此生产实际执行的是 `AdminExtraHandler.handleNewCustomerDailyReport`，`internal/finance/report_new_customer.go` 是死代码。

**影响（运维视角）**

- 两套实现口径不同（见 B6），「线上到底是哪套口径」取决于调用顺序，这是一次静默的口径切换风险。
- `verifyRouteTable`（`cmd/api/routes.go:1396-1418`，当前工作区）与 `cmd/spectest` 都只比对「路由集合」，`chi.Walk` 去重后看不到重复；`internal/finance/http_test.go:375-413`（`TestFinanceRoutesAreMounted`）只在 finance 子路由内数条数。**三套自检全绿，不能证明这里是对的。**
- 后端日志的 `wired/gated` 统计（`countRoutes`）同样按路由表计，不感知覆盖。

**建议**

- 立即二选一删除（推荐保留 `admin_extra` 的四字段实现，删除 `report_new_customer.go` 及其路由；或反向合并后只留一处）。
- 增加一条结构性测试：在 `apiRoutes` 层断言 `method + path` 无重复；再对各域 `Mount*` 的目标 router 做「重复注册检测」（可在装配层用包装 Router 记录已注册 pattern）。
- 该问题说明「spectest 111 条一致」不是本批正确性的证据，验收记录里不应再引用它作为通过依据。

---

### B2 滞留队列在现网没有写入方，列表永远为空——比「端点未实现」更危险的假信号

**位置**

- `cmd/api/routes.go` 的 `buildHandlers`（当前工作区 :814-838）：只构造 `adapter.NewFinancePendingRestoreRepo`（只读）和 `finance.NewStuckPaymentService`，未构造写侧。
- `cmd/adapter/billing_mixpay.go:107-196`：`FinancePendingRestoreStore`（实现 `billing.PendingRestoreRepository` 的 `Insert/MarkReplayed/RecordError`）全仓**只有定义，没有生产构造**。
- `internal/billing/mix_payment.go:187`（`NewMixPaymentService`）全仓只被测试调用；`cmd/api/routes.go:411` 的 `mixPay *billing.MixPayHandler` 字段恒为 nil；`cmd/api/routes.go` 中 `billing.MixPaymentService` 无任何装配。
- 队列卡自身已记录：`docs/QUEUE.md` #2 `billing-mixpay-http` 为 `BLOCKED`。

**现象**

`finance_pending_restores` 表建好了、读查询写好了，但**没有任何运行中的代码会 INSERT**。混付链路尚未接线。

**影响**

- 运营打开「滞留支付」看到空列表，会得出「当前没有滞留资金」的结论；真正发生滞留时（混付上线后），故障只会表现为混付接口 500 + 日志，而不是队列里的一行。这是典型的**假阴性监控**。
- 本批 commit message 与执行卡把该端点描述为「回补失败时落库、运营可枚举」的能力，与实际可观测性不符。
- 迁移 000040 的「实库验证 39→40」只证明 DDL 能跑，不证明这条链路活着。

**建议**

- 在 QUEUE #2 接线完成前，`GET /admin/finance/stuck_payments` 应返回明确的 503/「尚未接线」（或从路由表 `wired` 置 false 并附缺口说明），不要返回 200 空列表。
- 启动时打印一条显式日志/指标（如 `stuck_payment_producer=absent`），让运维知道「空」不等于「健康」。
- 接线后补一条端到端冒烟：构造一次混付回补失败 → 断言表里有行 → 列表能看到 → 重放能闭环。否则该端点没有任何证据链。

---

### B3 「回补成功但标记失败」或进程重启会让记录永久卡死，且 Restore 并不按 ref 幂等

**位置**

- `internal/billing/mix_payment.go:557-567`：`Restore` 已在独立事务提交后，才调用 `MarkReplayed`；两者不在同一事务。
- `cmd/adapter/billing_balance.go:277-299`：`Restore` 在锁内 `delete(b.refs, ref)` 认领，随后才做加钱；第二次调用在 `:295-299` 返回「回补凭据不存在（可能已回补或进程重启丢失）」。
- `internal/billing/mix_payment.go:26-29`：`BalanceOperator` 契约明确要求「必须按 ref 幂等…否则一次滞留会被补成两次」。
- `cmd/adapter/billing_balance.go:43-53`：`refs` 是**进程内存**；注释称「已在 StartupCheck 里记录这个限制」，但全仓 grep 无 `StartupCheck`（只有这句注释本身），该缓解措施不存在。
- `db/queries/finance/stuck_payment.sql:24-28`：唯一的闭环路径是 CAS UPDATE；表里没有「人工核销」语义位。

**现象与后果**

1. Restore 事务提交成功（余额、台账、批次都已正确写入），随后 `MarkReplayed` 失败（DB 抖动、连接断、进程被杀）→ 记录仍 `replayed_at IS NULL`。
2. 下一次重放：`Restore` 发现 ref 已被认领 → 报「凭据不存在」→ `RecordError` 把 `last_error` **覆盖**成这句误导性文案，原始的「回补成功但标记闭环失败」丢失。
3. 之后每次重放都失败，行永远留在列表里；而资金其实早就回到用户账上。
4. 进程重启后 refs 清空，**所有** open 记录都进入同一状态；没有任何入口能把这些行标记为已处理（`finance.PendingRestoreRepository` 只有 List/Get，写侧在 billing，且没有 resolve 方法）。

**运维影响**

资金是对的、队列是错的，而且错得无法消除：告警会永久鸣响，运营只能绕过 API 直接改库——但改库没有经过审计，也无法证明对应哪笔台账。

**建议**

- 三选一（可组合）：
  1. `Restore` 对「已回补的 ref」返回成功（把已回补集合持久化），使重试幂等；
  2. 把 `MarkReplayed` 放进与 `Restore` 相同的 DB 事务（同一 `RunInTx`），任何一步失败整笔回滚；
  3. 表增加 `resolved_at/resolved_by/restore_ledger_entry_id`，提供受审计的「人工核销」入口，并在 `ReplayPending` 中把「凭据已认领」按成功处理。
- `ref` 存储必须持久化（`finance_deduct_refs` 或等价表）。在内存实现存在的前提下，本表只能用于「展示」，不能用于「自动重放」；文档与端点名都应如实反映这一点。

---

### B4 表与查询不足以支撑将来的「重放」接线：CAS 语义不完整

**位置**

- `db/migrations/000040_finance_pending_restores.up.sql:18-35`（列集合）
- `db/queries/finance/stuck_payment.sql:24-34`（CAS 与记错）
- `api/openapi.yaml:4385-4416`（replay 端点要求 `Idempotency-Key`、`reason`，响应 202/409）
- `internal/finance/stuck_payment.go:94-98`（已闭环返回 `FIN_AMOUNT_INVALID`，`internal/platform/errs/errs.go:137` 映射为 422）
- `cmd/adapter/billing_mixpay.go:172-185`（`MarkReplayed` 的 `replayedAt` 形参未使用，SQL 用 `CURRENT_TIMESTAMP(3)`）

**现象与判断（对应问题 2）**

- **并发管理员**：两人同时打开同一条记录，`Detail` 都看到 `replayed_at IS NULL`（`stuck_payment.go:86-100`）；两次 `Restore` 之间没有任何数据库级互斥。唯一兜底是 `BalanceBridge` 的进程内 `ref` 认领——单实例内不会重复加钱，但：
  - 多实例部署时，持有 ref 的进程只有一个，另一个实例的 Restore 直接失败（不会重复加钱，但管理员会看到莫名的失败）；
  - 进程重启后 ref 丢失，重放全部失败（B3）。
- **幂等契约**：spec 承诺「同幂等键重复重放返回首次结果」，但表里没有 `idempotency_key` 列，也没有接入任何统一幂等表（`finance_refunds` 的 `uk_user_idem` 是退款专用）。这句承诺**没有落库位置**。
- **缺少 claim/租约**：慢重放与死重放无法区分；两个调度器同时 `ListPending` 会拿到同一批行。
- **缺少审计主体**：replay 请求要求 `reason`（5..500 字符），表里没有任何列承载；将来只能写日志。`stuck_payment.go` 所在 finance handler 的 `requireAdmin` 注释明确「无需审计主体」（`http.go:324-326`），所以管理员身份也不会进业务记录。
- **时间源**：`MarkPendingRestoreReplayed` 用 DB 时钟且忽略传入时间；应用与 DB 时钟偏差时，`replayed_at` 可能早于 `created_at`，手工补跑也无法回填真实时间。
- **错误码**：已闭环在 spec 是 409，实现是 422「金额不合法」——告警标题会误导为参数问题。

**建议（接线前必须补）**

表至少增加：`idempotency_key`（或复用统一幂等表）、`claimed_at/claimed_by`（行级租约，重放前 `SELECT ... FOR UPDATE` 或 CAS claim）、`replayed_by`、`replay_reason`、`restore_ledger_entry_id`、`attempts`、`last_attempt_at`。`MarkPendingRestoreReplayed` 改为 `SET replayed_at = ?`；已闭环改为 409。并发控制建议做成「claim → 加钱 → 同事务闭环」，而不是现在的「加钱 → 事后标记」。

---

### B5 空 ref 与 `uk_ref` 重复被当成幂等吞掉，滞留记录会静默漏记

**位置**

- `internal/billing/mix_payment.go:455-459`：`ref == ""` 时仍然 `recordPendingRestore(..., ref="")`。
- `db/migrations/000040_finance_pending_restores.up.sql:23,29,33`：`ref` 只有 `NOT NULL + UNIQUE`，没有 `CHECK (ref <> '')`。
- `db/queries/finance/stuck_payment.sql:36-39`：`INSERT` 不处理重复。
- `cmd/adapter/billing_mixpay.go:129-147`：`Insert` 对 `isDuplicateKey` 直接 `return nil`（视为成功）。

**现象**

- 空 ref 记录最多只能存在一条；第二个依赖方违约（`Deduct` 成功但未返回 ref）的滞留会被 `uk_ref` 挡住，adapter 返回 nil，`recordPendingRestore` 继续返回「已记录待重放」的错误文案——**实际上没有记录**。
- 同样地，如果同 ref 的记录已闭环，之后同一 ref 再次失败（例如 Restore 已成功但标记失败后又被重试），新失败也会被 `return nil` 吞掉，而调用方仍宣称已记录。
- `finance_pending_restores` 是滞留资金的唯一追踪；漏记即等于这笔预扣无人跟踪，只能靠日志捞。

**建议**

- 迁移加 `CONSTRAINT ck_pending_ref_nonempty CHECK (ref <> '')`（MySQL 8.0 强制）。
- `Insert` 显式拒绝空 ref（返回错误，不写行）。
- 重复键时先读现有行：若 `replayed_at IS NULL`，更新 `last_error`（这才是幂等语义）；若已闭环，返回明确错误并计入告警，绝不 `return nil`。
- `recordPendingRestore` 的成功文案必须由「确实写入了新行或更新了 open 行」来驱动，不能假定 Insert 成功。

---

### B6 新客户日报与既有财务口径冲突：软删过滤、时区日界、字段缺失、无区间上限

**位置**

- `db/queries/finance/stuck_payment.sql:41-56`（`WHERE deleted_at IS NULL`、`DATE(created_at)` 分组）
- `cmd/adapter/finance_stuck_payment.go:107-121`（`CountByDay`）
- `internal/finance/report_new_customer.go:54-59`（无区间上限）、`:64-105`（只输出 `date/total`）、`:70-72`（未接线返回 404）
- 既有实现：`cmd/adapter/finance_admin_extra.go:651-662`（注释明确「**不按 deleted_at 过滤**：注销不改变该会员是那天注册的事实；过滤会让历史日报悄悄变小」）
- `internal/finance/admin_extra.go:482-522`（补零日序列、366 天上限、四字段输出）
- 旧系统：`old_backend/app/Services/Finance/AdminFinanceQueryService.php:110-115`（`new_customers` 按 `users.created_at` 计）、`old_backend/config/database.php:19`（连接时区 `+08:00`）
- 新系统连接：`internal/platform/db/db.go:62`（`time_zone='+00:00'`）
- spec：`api/openapi.yaml:12324-12338`（`NewCustomerDailyRow` 必填 `new_users/paid_users/income_cents`）

**现象（对应问题 5）**

1. **软删过滤与既有原则相反**：新查询 `deleted_at IS NULL`，既有实现刻意不过滤。用户注销后，历史日报会变小，已发出的报表对不上。
2. **分日时区变了**：旧系统会话 `+08:00` 且业务时区 `Asia/Shanghai`，`DATE(created_at)` 按北京时间分日；新连接固定 `+00:00`，按 UTC 分日。北京时间 00:00–08:00 注册的用户会落到前一天。两套报表按日必然对不上；若将来导入旧数据且保持原值，同一列会混两种壁钟。
3. **字段缺失**：spec 要求 `new_users/paid_users/income_cents`，新实现只返回 `date/total`；已接线的 `admin_extra` 版本返回四字段。前端按 spec 读取会拿到 `undefined`。
4. **无区间上限**：既有 `reportWindow` 有 `MaxReportSpanDays = 366`，新服务没有；`from=1970-01-01&to=2100-01-01` 会做一次大范围 `identity_users` 扫描（`idx_created_at` 可走，但仍是重查询），运维在事故中误触会拖慢主库。
5. **稀疏输出**：仓储只返回有注册的日期，不补零日。把「当天零新增」读成「数据缺失」是财务报表的典型事故。
6. **「新客=注册」本身**：与旧系统一致，也与 spec 里 `new_users` 的字段名一致，**不算误解**。真正的误解是把这当成了整张报表（丢掉付费与收入），以及上述 1–3 的细节。任务卡 §8 已明确标记「是注册还是首单需确认」——实现不应在未确认时默认并对外标 `x-implemented: true`。

**建议**

- 删除新实现，复用 `admin_extra.ReportService.NewCustomerDaily`（它已满足补零、366 上限、四字段、不过滤软删）。若确需重写，逐条复刻上述口径，并显式决定分日时区（建议按产品口径固定 +08，SQL 用 `CONVERT_TZ(created_at,'+00:00','+08:00')` 或应用层换算，全仓统一）。
- 若产品定义「新客=首单客户」，则这条曲线整体换口径，需在产品确认后重做，而不是改个 `WHERE`。
- 修复 B1 时，**不要**简单保留新实现——它目前是更弱的一套。

---

## 非阻塞建议

### R1 迁移 000040 的可回滚性评估（问题 4）

- `db/migrations/000040_finance_pending_restores.down.sql:1` 只有 `DROP TABLE IF EXISTS finance_pending_restores;`，没有其他副作用。
- `cmd/etl/migrate.go:342-370`（`financeFilesInRange`）+ `:159-167`：`etl migrate down` 会按文件名含 `finance` 拒绝，exit 7。也就是说**仓库自带工具下这个 down 不可达**；只有第三方 `migrate` CLI 或手工 SQL 能执行。
- **可安全执行的唯一条件**：表为空（当前正是，因为 B2 无写入方），或全表已导出并核对（至少 `SELECT COUNT(*)`、导出 `ref/invoice_id/user_id/amount_cents/created_at`）。
- **有真实记录时不可执行**：这张表是「哪些预扣还没补」的唯一证据；`finance_ledger_entries` 只能证明「补过的」，不能证明「没补的」。DROP 之后只能靠日志与用户投诉反推。
- 建议：在 up 文件头写明 down 的破坏性与「必须先导出」；或把 down 改成显式失败（如 `SIGNAL SQLSTATE`），让任何工具都不会静默丢表。当前 down 与普通表无异，容易被当成可回滚。

### N1 `last_error` 是唯一排障信息，但它不可靠且可能泄漏 ref

- 位置：`db/migrations/000040...up.sql:24`（`VARCHAR(1000)`）、`db/queries/finance/stuck_payment.sql:30-39`、`internal/billing/mix_payment.go:490`（写入 `cause.Error()`）、`cmd/adapter/billing_balance.go:295-305`（错误文本包含 ref）。
- 问题：没有 `attempts/last_attempt_at/failure_code`，运维无法区分「偶发一次」与「重试 200 次」；错误文本在多个路径包含 `ref=`，而 `internal/finance/stuck_payment.go:31-34` 声称「ref 不进面向客户端的响应」——列表把 `last_error` 原样返回，等于把凭据带给了任何有管理端读权限的人；`VARCHAR(1000)` 无截断，超长错误在严格模式下会让 `RecordError` 失败（只进 `Warnings`）或让 `Insert` 失败（钱无记录）。
- 建议：增加 `attempts`、`last_attempt_at`、`failure_code`；写入前按 UTF-8 字符边界截断；错误文本统一脱敏（ref 打码或只留后 6 位）；列表只展示脱敏后的文本。

### N2 列表没有按用户/账单筛选，spec 的 `status` 参数被静默忽略

- 位置：`internal/finance/stuck_payment.go:118-150`（只解析分页）、`db/queries/finance/stuck_payment.sql:8-16`（无 user_id/invoice_id 条件）、`api/openapi.yaml:4363-4367`（声明 `status`）。
- 表上明明建了 `idx_user`、`idx_invoice`（`000040...up.sql:31-32`），查询却不用。客户投诉「我的钱没回来」时，运维只能按 FIFO 翻页找。`status` 参数传了也不报错、不生效——与本仓「筛选静默失效是难查的线上问题」的既有规则（`internal/finance/http.go:16-21`）相反。
- 建议：增加 `user_id`/`invoice_id` 过滤（或至少 `GET /stuck_payments/{id}` 之外再给按用户查的入口）；不支持的 `status` 显式 422，而不是忽略。

### N3 已闭环记录从列表消失，且没有详情/历史入口

- 位置：`db/queries/finance/stuck_payment.sql:10`（只查 `replayed_at IS NULL`）、路由仅列表一条（`internal/finance/http.go:156-158`）。
- 运维无法从 API 回答「这笔后来补了吗、什么时候补的、补到哪条台账」。`GetPendingRestore`/`Detail` 没有路由消费者（`internal/finance/stuck_payment.go:82-100` 零生产调用）。建议提供 `status=all` 或 `include_replayed=true`，并在记录上关联回补台账行（见 B4 的 `restore_ledger_entry_id`）。

### N4 `Count` 与 `List` 是两条独立查询，无事务

- 位置：`cmd/adapter/finance_stuck_payment.go:36-60`。
- 并发插入/闭环时 `total` 与当前页可能不一致；对运维报表是噪声。可接受，但建议在注释里说明，或用窗口函数一次取回。另注意 `CountPendingRestores` 在大表上每次翻页都全量计数。

### N5 没有队列深度/年龄指标，也没有定时重放任务

- 位置：`internal/platform/obs/obs.go:32-36`（只有 HTTP 请求指标）；`internal/billing/mix_payment.go:520`（`ReplayPending` 是服务方法，全仓无调度器）；旧系统有 `mix-restore-replay` 心跳任务（`mix_payment.go:511-515` 注释）。
- 结果：滞留资金只能靠客户投诉发现。建议加 `pending_restores_total` / `oldest_pending_age_seconds` 指标与带 claim 的定时任务（多实例安全，依赖 B4 的租约）。

### N6 审计只到 stdout

- 位置：`cmd/adapter/billing_auditor.go:42-60`（`SlogAuditor` 只写日志、永不落库）；`cmd/api/routes.go:1035` 装配；`platform_audit_logs` 在 Go 侧无写入实现。
- 重放（将来）与滞留写入的审计都只有日志，轮转即失；无法按用户/账单检索。资金类操作建议落 `platform_audit_logs`，至少保留 `action/target/actor`。

### N7 注释与行为不一致，会误导后续接线

- `internal/finance/http.go:92-108` 说「全部字段必须非 nil」，但 `Stuck/NewCustomers` 明确可选；`:123-142` 的注释也自相矛盾。
- `internal/finance/http.go:159-160` 说日报「未接线时不是 404」，`internal/finance/report_new_customer.go:70-72` 实际返回 404；`internal/finance/http_test.go:390` 的注释重复了错误说法。
- 建议统一为「nil → 404」并修正注释；这类歧义在事故中会直接误导排障方向。

### N8 gofmt 未通过

- `gofmt -l` 命中本批相关文件：`internal/finance/http.go`（`Handler` 结构体字面量对齐是本次引入）、`internal/finance/stuck_payment.go`、`internal/finance/stuck_payment_test.go`、`cmd/adapter/billing_mixpay.go`、`cmd/api/routes.go`（`apiHandlers` 对齐是存量问题，但本批又新增一处连续空行）。
- CI 只跑 `go vet/build/test`，不跑 gofmt；建议本地 `gofmt -w` 并考虑加入 CI（`gofmt -l` 非空即失败）。

### N9 测试覆盖与执行卡验收项不符

- 位置：`internal/finance/http_test.go:375-413` 只断言路由存在；两个新 handler 没有 401/403/422/500 用例（对照 `internal/finance/admin_extra_test.go` 对另一套实现的覆盖）；`cmd/adapter/finance_stuck_payment.go` 没有任何 sqlmock 用例，违反 `docs/standards/go.md:63` 与 `docs/standards/database.md:55` 的「每个仓储方法至少一条 sqlmock 单测，断言 SQL 文本 + 参数顺序 + 扫描目标」。
- 执行卡白名单里的 `backend/internal/finance/report_new_customer_test.go`、`backend/cmd/adapter/finance_stuck_payment_test.go` 不存在；`CountNewCustomersDaily` 零测试。
- 执行卡验收项「重放幂等有测试证明：同 key 两次调用只回补一次」无法满足（端点未实现、无幂等存储）。

### N10 文档同步缺失

- `docs/architecture/database-schema.md` 未列 `finance_pending_restores`（且仍写「33 个迁移文件 / 92 张表」，实际 up 迁移 25 个）。
- `docs/architecture/api-index.md` finance 仍写 4 条（路由表实际 6 条），总数仍写 109（RUNLOG 已记 111）。
- `docs/planning/tasks/` 没有本批任务文件；执行卡在 `backend/docs/tasks/finance-ops-http.md`，状态仍是 `TODO`（回执是 PASS）。
- 项目 CLAUDE.md 明确要求：改表 → 更新 `database-schema.md`；改 API → 更新 `api-index.md`；任务完成 → 更新 `docs/planning/tasks/`。本批三项都未做。

### N11 插入依赖会话默认时间

- `db/queries/finance/stuck_payment.sql:36-39` 不写 `created_at`，依赖 `DEFAULT CURRENT_TIMESTAMP(3)`（会话时区）。应用 DSN 固定 `+00:00` 时没问题，但运维脚本/第三方连接按 SYSTEM 时区写库时，`created_at` 会偏 8 小时。`000031_platform_outbox.up.sql:35-43` 已记录过同类坑。建议插入时显式 `UTC_TIMESTAMP(3)`，或在迁移头注释「只允许经应用写入」。

### N12 `Restore` 忽略调用方金额

- `cmd/adapter/billing_balance.go:277` 的 `Restore(ctx, userID, amountCents, ref)` 把 `amountCents` 形参弃用（`_ int64`），实际按 ref 里记录的金额加钱。`finance_pending_restores.amount_cents` 只是展示值，可能与该 ref 的真实金额不一致，运维看到的「应补多少」未必是「实际补多少」。建议接线时校验两者相等，不一致时拒绝并告警。

---

## 已验证无问题的点

- **列表本身不泄漏 ref**：`ListPendingRestores`（`db/queries/finance/stuck_payment.sql:8-12`）不选 `ref`，`stuckPaymentDTO`（`internal/finance/stuck_payment.go:108-115`）也不含 `ref`；`Detail` 的拒绝逻辑对已闭环记录生效（`stuck_payment.go:86-100`）。问题只在 `last_error` 的自由文本（N1），不在列选择。
- **分页边界正确**：`List` 校验 `limit ∈ [1, MaxQueryLimit]`、`offset >= 0`（`stuck_payment.go:75-80`）；handler 复用 `ParsePage` + `clampPage`，`pageTotal` 对 int64→int 做了上界收敛（`internal/finance/http.go:444-460`）。
- **列表与计数条件一致**：两者都是 `replayed_at IS NULL`（`stuck_payment.sql:10,16`），不会出现「total 按一个条件、行按另一个条件」。
- **索引设计合理**：`uk_ref` 保证同一扣款一条；`idx_pending_created (replayed_at, created_at)` 覆盖 FIFO 列表与计数；`idx_user/idx_invoice` 为将来按用户/账单筛选留了入口（虽然当前查询没用，见 N2）；`amount_cents > 0` 有 CHECK。
- **FIFO 稳定排序**：`ORDER BY created_at ASC, id ASC`，同一毫秒插入也有确定顺序。
- **闭区间转半开正确**：`report_new_customer.go:54-59` 用 `to.AddDate(0,0,1)`，不会丢当天尾部；`parseDateParam` 用 `time.ParseInLocation(..., time.UTC)` 解析，不依赖进程本地时区。
- **空结果序列化为 `[]`**：`make([]stuckPaymentDTO, 0, len(items))` 与仓储 `make(..., 0, len(rows))` 都避免了 `null`。
- **ID 字符串化、金额整数分**：`strconv.FormatUint` + `int64`，符合契约。
- **管理端身份只来自 claims**：两个新 handler 都先 `requireAdmin`，不接受 query/body 里的身份。
- **跨域边界正确**：`finance` 域不 import `identity`，跨域读 `identity_users` 只在 `cmd/adapter`（`cmd/adapter/finance_stuck_payment.go:88-103`）。
- **`ReplayPending` 的批量语义本身合理**：单条失败不中止整批、失败写回 `RecordError`、`Warnings` 区分「资金已处理但记录没做全」（`internal/billing/mix_payment.go:520-580`）。问题在它依赖的 `Restore` 幂等性与记录闭环路径（B3/B4），不在批量框架。
- **错误出口统一**：新代码都经 `errs.WriteProblem` 输出 problem+json，5xx 的 cause 只进日志不对外（`internal/platform/errs/problem.go:22-57`）；DB 故障会带 `request_id` 记录。
- **`GetPendingRestore` 不按 `replayed_at` 过滤**：这是正确的——`Detail` 需要拿到闭环状态才能拒绝重放；若 SQL 先过滤，已闭环记录会被误判为「不存在」。
- **迁移工具对财务域的 down 保护有效**：`cmd/etl/migrate.go:342-370` 按文件名 `finance` 拦截，`000040_finance_pending_restores` 会被拒绝（exit 7）。
- **构建与测试**：`go build ./...`、`go vet ./...`、`go test -count=1 ./internal/finance ./cmd/adapter ./cmd/api` 均通过——但如 B1 所述，这些绿灯不覆盖重复注册与生产者缺失。

---

## 附：本次审查未覆盖的范围

- 未在隔离 MySQL 上重跑 000040 迁移（执行卡回执称已验证 39→40；本报告只审迁移与查询文本）。
- 未跑 `cmd/spectest`（结论不受影响：它按路由集合比对，无法发现 B1）。
- 未审 open-api 批次在工作区的未提交改动，仅在引用 `cmd/api/routes.go` 行号时以其当前状态为准。
