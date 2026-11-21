# 审查报告：finance-ops-http（第 1 道）

**结论**：FAIL
**审查人**：冷启动子会话（非 claude -p）

审查对象：提交 `272c7d6d`（`Feat(finance): 滞留支付列表与新客户日报`），当前 HEAD `a4775595` 已包含；工作区中该批文件内容与提交一致。

审查方式：通读指定文件及其上下游调用链（`internal/billing`、`cmd/adapter`、`internal/platform/httpx`、chi v5.5.0 模块源码），并以 `go build ./internal/finance ./cmd/adapter ./cmd/api`、`go test -count=1 ./internal/finance ./cmd/adapter`、`gofmt -d`、`git show/ls-files --eol` 交叉核对。**未启动服务、未连实库**；所有运行期结论均给出可复核的代码路径。

**行号基准**：`cmd/api/routes.go` 在本报告写作期间已被并行的 open-api / sms 批次改动（工作区 `M`，新增约 122 行），行号已漂移。本报告中的 `routes.go` 行号一律以**批次提交 `272c7d6d` 的版本**为准（例如 `handlers.finance.MountAdmin(r)` 在批次版本为 `:435`，当前工作区为 `:506`）；其它文件行号与工作区一致。

---

## 阻塞问题

### B1 同一端点被注册两次，本批新增的 handler 在生产永远不生效

- **位置**
  - `internal/finance/http.go:161` —— `finance.Handler.MountAdmin` 无条件注册 `GET /admin/finance/reports/new_customer_daily` → `handleAdminNewCustomerDaily`
  - `internal/finance/admin_extra.go:613` —— `finance.AdminExtraHandler.MountAdmin` 注册同一路径 → `handleNewCustomerDailyReport`
  - `cmd/api/routes.go:435` 先 `handlers.finance.MountAdmin(r)`，`:448` 后 `handlers.financeAdmin.MountAdmin(r)`
  - `cmd/api/routes.go:1212` / `:1235` 在 `probeCovered` 的同一个 `probe` 上重复了同样的两次挂载

- **问题**：chi 的 `node.setEndpoint`（v5.5.0 `tree.go:353-381`）对同 method+pattern 是**覆盖**而不是 panic，后注册者胜出（chi 自己的测试 `mux_test.go:113`、`tree_test.go:52` 明写 "latest wins"）。管理端组里 `financeAdmin` 在 `finance` 之后挂载，**最终生效的是 `admin_extra` 的旧实现**；`internal/finance/report_new_customer.go` 里的 handler 与 DTO 在生产是死代码。`TestFinanceRoutesAreMounted`（`internal/finance/http_test.go:375-408`）只 walk `f.handler.Routes()`（仅 finance 域），看不到另一份。

- **为什么是问题**
  1. 本批的交付物之一（"补齐 new_customer_daily 的 HTTP 层"）实际未生效：该端点早在 `82c78fb8` 就由 `AdminExtraHandler` 实现（`admin_extra.go:613`），本批只是把路由表条目补上。
  2. 同一路径存在两份语义不同的实现（见 B4），后续清理时极易留下错的那份。
  3. 全部门禁都看不见：`verifyRouteTable`（`cmd/api/routes.go:1262-1286`，批次版本）用 map 去重；`probeCovered` 的 `chi.Walk` 对同一 leaf 只返回一次；`spectest` 只核对路由表与 spec 的路径/方法。
  4. 背景更严重：从 `1aaf66c8`（开始挂载 `financeAdmin.MountAdmin`）到 `272c7d6d`（把该路径补进 `apiRoutes`）之间，带 DB 启动会按代码路径在 `verifyRouteTable` panic（"已注册但不在 apiRoutes 表中"）。本批"碰巧"修掉了这个启动崩溃，但没有意识到端点已存在。没有任何测试在有 DB 时调用 `mountAPIRoutes`（见 B5），所以这个问题无人发现。

- **建议**：两选一，不允许并存。
  - 推荐：删除 `internal/finance/report_new_customer.go`（服务、DTO、handler 一并删），保留 `admin_extra` 的既有实现，只保留本批对 `apiRoutes` 与 spec 的接线修正；同时删除 `HandlerDeps.NewCustomers`（`http.go:100-101`）、`Handler.newCustomers`（`http.go:119-120`）、`http.go:139-140`、`http.go:159-161` 与 `cmd/api/routes.go:719-732`（构造与注入）的装配。
  - 或：删除 `admin_extra.go:613` 的重复注册，但必须把 `paid_users`/`income_cents`/日序列补全搬进新实现（见 B4），工作量更大且收益为负。
  - 无论选哪个，补一条测试：分别对 `finance.Handler` 与 `finance.AdminExtraHandler` 的 `MountAdmin` 结果做 `chi.Walk`，断言两个路径集合无交集。

---

### B2 `ref` 经 `last_error` 泄漏进列表响应，"ref 不进客户端"的安全声明不成立

- **位置**
  - `db/queries/finance/stuck_payment.sql:8` 选出 `last_error`
  - `internal/finance/stuck_payment.go:112`（DTO 字段）、`:145`（原样赋值）
  - `internal/billing/mix_payment.go:490` `LastError: cause.Error()`
  - `internal/billing/mix_payment.go:550` 重放失败时 `RecordError(ctx, item.ID, rerr.Error())`
  - `cmd/adapter/billing_balance.go:255`、`:298`、`:302`、`:305` —— 错误串用 `%q` 打印 ref

- **问题**：ref 的格式是 `bal-` + 32 位 hex（`cmd/adapter/billing_balance.go:371-375`）。`CommitDeduct` / `Restore` 的失败信息把 ref 放进错误串，这些错误串经 `cause.Error()` 或 `RecordError` **落库为 `last_error`**，再由列表端点原样返回给任何持管理端令牌的人。三条确凿路径：
  1. 余额已提交但 `CommitDeduct` 失败 → `internal/billing/mix_payment.go:398-400` 以 `扣款凭据 %q 不存在，无法确认提交` 作为 cause 落库，含 ref。
  2. `compensate` 回补失败（"回补凭据 %q 的扣款尚未确认提交" / "归属不符"）被 `errors.Join` 进 cause → 落库含 ref（`mix_payment.go:466-467`）。
  3. 重放失败 → `RecordError(rerr.Error())`，`Restore` 的三条错误都 `%q` ref → 覆盖 `last_error`。

- **为什么是问题**：`internal/finance/stuck_payment.go:31-34`、`:104-107` 与 `db/queries/finance/stuck_payment.sql:7` 三处注释都断言 "ref 不进列表响应"，实际不成立。ref 是跨请求的幂等/回补凭据，一旦被复制进工单、日志、导出文件就无法收回。当前利用面有限（`Restore` 还校验 userID，且 replay 端点未接线），但这是安全不变量的**事实性破坏**，不是理论风险。

- **建议**
  - 写入侧根治：`cmd/adapter/billing_balance.go` 的错误不再打印 ref（改为不含凭据的文案，ref 只进日志）。
  - 读侧兜底：`ListPendingRestores` / `GetPendingRestore` 用 `REGEXP_REPLACE(last_error, 'bal-[0-9a-f]{32}', '[redacted]')`，或在 handler 里替换。
  - 补测试：构造一条 `last_error` 含 ref 的记录，断言列表响应里不出现 `bal-` 前缀的 32 位 hex。

---

### B3 `x-implemented: true` 与响应字段 / 查询参数不符

- **位置**
  - `api/openapi.yaml:4363-4367` 声明 `status` 查询参数（enum `pending/restore_pending/restore_failed`）
  - `api/openapi.yaml:12285-12306` `StuckPayment.required = [id, invoice_id, amount_cents, status, created_at]`，错误字段名为 `last_replay_error`
  - `internal/finance/stuck_payment.go:118-150` 只解析 page（无 `status`）；DTO（`:108-115`）没有 `status`，字段名叫 `last_error`，另多出 `user_id`
  - `api/openapi.yaml:12324-12338` `NewCustomerDailyRow.required = [date, new_users, paid_users, income_cents]`
  - `internal/finance/report_new_customer.go:94-112` 每行只有 `{date, total}`，并额外输出顶层 `total`

- **问题**
  1. `?status=` 被**静默忽略**。这违反本文件自己写的原则（`internal/finance/http.go:216-221`："静默忽略会让客户端误以为筛选生效"）。表结构里没有 `status` 列（只有 `replayed_at`），所以该参数根本无数据源，但 spec 仍声明了它、实现也仍标 `x-implemented: true`。
  2. 列表每一项缺 required 的 `status`，且把 `last_replay_error` 写成了 `last_error`。`npm run gen:api-types` 生成的 TS 类型会要求 `status`/`last_replay_error`，管理端前端读到 `undefined`。
  3. 新日报形状与 spec 完全不同（`{date,total}` vs `{date,new_users,paid_users,income_cents}`）。目前被 B1 掩盖（线上走的是 `admin_extra` 版本，形状是对的），但一旦按"保留新实现"修 B1，就会变成线上违约。

- **建议**：三选一，并同步 spec 与实现。
  - 按现状改 spec：删掉 `status` 参数与 required 字段，改 `last_error`，补 `user_id`，并在描述里写明"本表只存未闭环记录，故无 status 维度"。
  - 或实现派生 status：`replayed_at IS NULL` 且 `last_error = ''` → `pending`；`last_error <> ''` → `restore_failed`；`restore_pending` 无数据源，从 enum 去掉。
  - 日报直接复用 `admin_extra` 的实现（B1 推荐路径），不要另造形状。

---

### B4 新客户口径与既有实现冲突，且新实现更弱

- **位置**
  - `db/queries/finance/stuck_payment.sql:51-54`：`WHERE created_at >= ? AND created_at < ? AND deleted_at IS NULL`
  - `db/queries/finance/admin_extra.sql:194-204`：**不**过滤 `deleted_at`，注释写明理由——"注销不改变「该会员是那天注册的」这一事实，过滤掉会让历史日报在用户注销后悄悄变小（对不上已发出的报表）"
  - `internal/finance/admin_extra.go:484-518`：报表**必须补全日序列**（"缺行会让人把「当天零新增」误读成「数据缺失」"）
  - `internal/finance/report_new_customer.go:86-104`：稀疏返回，不补日

- **问题**：同一个"新客日报"存在两套定义，且新的那套在两点上都与既有结论相反：过滤软删、稀疏输出。财务口径不允许两个版本并存——历史报表会因用户注销而回撤，这在财务上不可接受；稀疏输出会把"零新增"变成"数据缺失"。

- **建议**：随 B1 删除新实现。若将来确要重写，必须复刻既有口径（不过滤 `deleted_at`、复用 `reportWindow` + 日序列补全），并在注释里说明与 `admin_extra` 的关系。

---

### B5 交付缺口：仓库硬性测试要求与执行卡验收项未满足

- **位置（缺失物）**
  - `internal/finance/report_new_customer_test.go`、`cmd/adapter/finance_stuck_payment_test.go` —— 执行卡 `docs/tasks/finance-ops-http.md:18,20` 明确列入白名单，实际不存在。
  - `docs/architecture/database-schema.md`、`docs/architecture/api-index.md` —— 全仓 grep 无 `finance_pending_restores` 与两个新端点。`CLAUDE.md` 规定数据库与 API 契约变更必须同步这两份文档。
  - 执行卡 `docs/tasks/finance-ops-http.md:3` 仍是 `**状态**：TODO`。

- **问题**
  1. `cmd/adapter` 的两个仓储实现（`internal/finance/stuck_payment.go:53-58` 的两个方法）没有任何 sqlmock 测试。仓库规则（`rules/repository.md`「测试要求」）要求每个仓储方法至少一条"SQL 文本 + 参数顺序 + 扫描目标"的单测；`Get` 的 `sql.ErrNoRows → ErrPendingRestoreNotFound` 映射、`ListPending` 的 limit/offset 透传均无覆盖。
  2. 两个新端点没有任何 handler 级用例（401/403/200/422）。`TestFinanceRoutesAreMounted` 因 fixture 里 `Stuck` 为 nil，连 stuck 路由的挂载都没覆盖。
  3. 执行卡 §7 的"CHECK 约束（金额>0）实测生效"没有任何实库或迁移测试。
  4. 没有任何测试在有 DB 时调用 `mountAPIRoutes`：`cmd/api/main_test.go` 走 `deps.DB == nil` 的 503 分支，`cmd/api/refund_wiring_test.go:141` 只调 `buildHandlers`。这正是 B1 的重复注册与批次前的启动 panic 都无人发现的根因。
  5. 执行卡 §2 的白名单不允许改 `cmd/api/routes.go`（"由协调者统一收口"），也不允许在 `http.go` 里新增 `HandlerDeps` 字段（仅允许"在 `MountAdmin` 内追加两行路由"）；`api/openapi.yaml`、`internal/finance/http_test.go` 同样不在白名单。回执（`finance-ops-http.receipt.md:37-38`）与提交都包含了这些改动。若属协调者收口，请在卡上更正；否则属于越界。

- **建议**
  - 补 `cmd/adapter/finance_stuck_payment_test.go`：sqlmock 断言两条 SQL 的文本/参数顺序/扫描目标，含 `sql.ErrNoRows` 与 count 失败路径。
  - 补 handler 级用例：无 claims 401、client 令牌 403、正常 200、`status` 参数行为、空列表序列化为 `[]`。
  - 补"路由唯一性"测试（见 B1 最后一句）。
  - 更新 `docs/architecture/database-schema.md`（新表、CHECK、唯一键）与 `api-index.md`（两个端点及 `stuck_payments` 的实际字段）。
  - 执行卡状态从 TODO 更新为实际状态，并在卡上注明白名单变更。

---

## 非阻塞建议

**N1. gofmt 未通过**（CI 只跑 `go vet`，不会拦）。`gofmt -d` 在 LF 归一化后确认以下为真实格式差异：
- `internal/finance/stuck_payment.go:108-114`（DTO 字段对齐多两个空格）
- `internal/finance/stuck_payment_test.go:139-143`（`stubNewCustomerRepo` 字段对齐）
- `internal/finance/http.go:135-141`（`Handler` 字面量对齐）
- `cmd/api/routes.go:389-398`（`apiHandlers` 字段对齐）、`:209-212` 与 `:296-299` 的多余空行

**N2. `Detail` 目前零消费者**。`billing.MixPaymentService.ReplayPending`（`internal/billing/mix_payment.go:520`）是批量、不按 id，且走自己的仓储，不经过 `Detail` 的"已闭环拒绝"。将来实现 `POST /{id}/replay` 时，两条路径不会共享这个检查。建议接线时强制走 `Detail`，或把"按 id 重放"并入 billing 后再暴露端点。

**N3. 状态码与 spec 不符（接线时才会暴露）**。`internal/finance/stuck_payment.go:95-97` 对已闭环记录返回 `CodeFINAmountInvalid`（422，`internal/platform/errs/errs.go:137`），而 spec 的 replay 端点声明 409（`api/openapi.yaml:4410-4416`）。建议改用 `CodeFINConcurrentModified`（409）或新增专用码。

**N4. `MarkPendingRestoreReplayed` 丢弃调用方时间**。`db/queries/finance/stuck_payment.sql:26-28` 用 `CURRENT_TIMESTAMP(3)`，而 adapter 形参 `replayedAt` 未被使用（`cmd/adapter/billing_mixpay.go:172-185`）。测试无法控制闭环时间，回填也无法指定时间。建议 `SET replayed_at = ?`。

**N5. `ref` 缺非空 CHECK**。`db/migrations/000040_finance_pending_restores.up.sql:23,29,33`：`ref` 只有 `NOT NULL` + `UNIQUE`，没有 `CHECK (ref <> '')`。`internal/billing/mix_payment.go:455-459` 在 `ref == ""` 时会写一条空 ref 记录，第二条同类记录会撞 `uk_ref`，被 `cmd/adapter/billing_mixpay.go:141-143` 的 `isDuplicateKey → return nil` **静默丢弃**——那条预扣余额就没人跟踪了。正常路径 `Deduct` 不会返回空 ref，但"不可能"应由数据库拒绝，而不是被当成幂等吞掉。建议加 `CHECK (ref <> '')`，或让 `Insert` 显式拒绝空 ref 并返回错误。

**N6. `last_error VARCHAR(1000)` 无截断**（`000040...up.sql:24`）。网关 SDK / 回补错误串超长时，MySQL 严格模式会让 INSERT 失败，走 `recordPendingRestore` 的"滞留记录写入失败"上抛——会大声失败，但那条钱就没有记录了。建议 adapter 侧按 UTF-8 字符边界截断到 1000，或把列改为 `TEXT`。

**N7. 注释与行为自相矛盾**。`internal/finance/http.go:94` 与 `:123` 说依赖"全部必须非 nil / 任一为 nil 即拒绝"，本批却新增两个明确可选字段（`:97-101`）；`internal/finance/http.go:159-160` 说日报"不是 404"，而 `internal/finance/report_new_customer.go:70-72` 在 nil 时返回 404；`internal/finance/http_test.go:390` 的注释重复了"非 404"的错误说法。三处需统一（建议采信 `Handler` 字段注释 `:119`：nil → 404）。

**N8. 新日报没有区间上限**。`NewCustomerReportService.Daily`（`internal/finance/report_new_customer.go:54-59`）没有 `MaxReportSpanDays` 限制，而 `admin_extra` 的同名报表有 366 天（`internal/finance/admin_extra.go:363-367,541-544`）。接线后 `from=1970-01-01&to=2100-01-01` 会生成约 4.7 万行。建议直接复用 `reportWindow`。

**N9. SQL 注释与实现相反**。`db/queries/finance/stuck_payment.sql:47` 写"日期区间由调用方按**本地时区**换算成 UTC 边界后传入"，而实现全程 UTC：`parseDateParam`（`internal/finance/report_new_customer.go:120`）用 `time.ParseInLocation(..., time.UTC)`，服务层 `AddDate` 也在 UTC。该注释会误导后来者把正确实现"修坏"。另外 `parseDateParam` 硬编码 `"2006-01-02"`，与 `admin_extra.go:522-523` 的 `reportDayLayout`、`:898-909` 的 `parseReportDate` 重复，应复用。

**N10. 超限 limit 的处理风格不一致**。`StuckPaymentService.List`（`internal/finance/stuck_payment.go:76-79`）对超限报 422，而 `admin_extra` 的同族服务是 clamp（`internal/finance/admin_extra.go:127-129`、`:258-260`）。经 HTTP 不可达（`ParsePage` 已把 `page_size` 限在 100），但一个包里两套风格。

**N11. 空串输出 `""` 而非 `null`**。`stuckPaymentDTO.LastError`（`internal/finance/stuck_payment.go:112`）与 `http.go:489` 的"空字符串统一输出 null"约定不一致（同类 DTO 都用 `optString`）。

**N12. spec 分页信封与运行时全仓不一致（非本批引入）**。`api/openapi.yaml:11484-11494` 的 `PagedEnvelope` 是 `data: array` + `meta: PageMeta`，而运行时 `httpx.NewPage`（`internal/platform/httpx/pagination.go:146-164,203-212`）输出 `data.list` + 平铺分页字段。ledger 等已实现端点同样如此。本批把 stuck 标成 `x-implemented: true`，等于为这个不一致背书。建议单独立项修 spec 或修 `NewPage`，不要在本批顺手改。

**N13. SQL 在 git 中不可 diff（非本批引入）**。`.gitattributes` 末行 `*.sql -diff` 让所有 SQL（含本次迁移与查询）在 `git show --stat` 里显示为 `Bin`，PR diff 无法审阅 SQL。直接影响这类迁移批次的审查质量，建议改为 `*.sql text eol=lf`。

---

## 已验证无问题的点

**V1. 域隔离成立**。`internal/finance` 全量 import 仅 `internal/platform/{errs,httpx,authz}`，没有 identity / billing。跨域读 `identity_users` 只出现在 `cmd/adapter/finance_stuck_payment.go:108-121`，符合"跨域只在 `cmd/adapter`"。写入路径（`cmd/adapter/billing_mixpay.go`）与读取路径（`cmd/adapter/finance_stuck_payment.go`）分属两个域的实现，但都在桥接层，且共用同一张表、字段语义一致。

**V2. 错误处理不吞**。`FinancePendingRestoreRepo.ListPending`（`cmd/adapter/finance_stuck_payment.go:36-60`）list 与 count 的错误各自 `%w` 上抛且返回 `nil,0,err`；`Get` 把 `sql.ErrNoRows` 映射为域哨兵（`:67-70`）；`CountByDay` 返回 `nil,err`。没有 `_` 吞 error，失败不会退化成"空列表 + 200"。

**V3. 分页元数据一致**。`ListPendingRestores` 与 `CountPendingRestores` 的 WHERE 完全相同（都是 `replayed_at IS NULL`，`db/queries/finance/stuck_payment.sql:8-16`）；`ORDER BY created_at ASC, id ASC` 稳定；越界页返回空 `list` + 200 + 正确 `total` 与 links，与全站 `httpx.NewPage` 行为一致；`maxPageParam`（`internal/finance/http.go:67`）与 `MaxQueryLimit=100` 对齐，`int32` 转换的上界 2147483600 仍在 `MaxInt32` 内，不存在截断。

**V4. 日期分组本身无时区歧义**。`identity_users.created_at` 是 `DATETIME(3)`（`db/migrations/000014_identity.up.sql:143`）；MySQL 的 `DATE()` 对 DATETIME 只做截断、不做时区换算，所以 `DATE(created_at)` 就是 UTC 自然日。写入侧连接池 DSN 固定 `loc=UTC&time_zone='+00:00'`（`internal/platform/db/db.go:60-65`）；Go 侧 `ParseInLocation(..., time.UTC)` + `AddDate(0,0,1)` 在 UTC 下没有 DST 边界问题。（注释措辞问题见 N9。）

**V5. 金额安全**。全链路没有 DECIMAL 经 float；`amount_cents` 是 BIGINT / Go `int64`；新查询只做 `COUNT` 与 `DATE`，没有任何金额聚合，不触发 `CAST(... AS CHAR)` 的需求；JSON 金额是整数。

**V6. 迁移不变量成立**。`CHECK (amount_cents > 0)` 在 MySQL 8.0.16+ 生效（CI 用 `mysql:8.0`，`.github/workflows/backend.yml:23`）；`uk_ref` 保证同一笔扣款只有一条记录；`replayed_at IS NULL` 作为唯一判据，避免双状态漂移（与库内既有 CHECK 风格一致，如 `db/migrations/000001_init_finance.up.sql:188`）；不建跨域 FK 符合仓库约定；down 正确 drop。

**V7. 并发重放不会双确认**。`MarkPendingRestoreReplayed` 的 `WHERE id = ? AND replayed_at IS NULL` 是 CAS（`db/queries/finance/stuck_payment.sql:26-28`），adapter 检查 `RowsAffected()==0` 即报错（`cmd/adapter/billing_mixpay.go:177-183`）。

**V8. 重复重放不会重复加钱**。关键防线在 `BalanceBridge.Restore`（`cmd/adapter/billing_balance.go:277-320`）：ref 的删除即"认领"，第二次调用命中"凭据不存在"而失败，不会静默成功；`ApplyDeltaWithLock` 提供行锁与台账凭据。即使 `MarkReplayed` 失败导致下一次重放，也不会二次加钱。这条成立。

**V9. 装配 fail-closed**。`NewStuckPaymentService` / `NewNewCustomerReportService` 对 nil repo 返回错误（`internal/finance/stuck_payment.go:66-72`、`internal/finance/report_new_customer.go:42-48`）；两个 adapter 构造函数对 nil DB 返回错误；`cmd/api/routes.go:711-733`（批次版本）的装配错误全部 `return nil, err`。

**V10. `Detail` 的闭环判断本身正确**。`ReplayedAt != nil` 即拒绝（`internal/finance/stuck_payment.go:94-98`），错误信息带闭环时间便于核对；`GetPendingRestore` 有意不过滤 `replayed_at`（`db/queries/finance/stuck_payment.sql:18-22`），正是为了让详情能区分闭环状态。

**V11. 生成物未被手改**。`db/gen/stuck_payment.sql.go` 与 `db/queries/finance/stuck_payment.sql` 一一对应（7 条查询、参数名、扫描目标一致），无手改迹象。
