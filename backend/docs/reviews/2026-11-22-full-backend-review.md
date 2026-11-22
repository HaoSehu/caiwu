# Go 后端全端代码审查报告

> 审查对象：`backend/`（Go 新后端，模块 `caiwu/reconstruction`）
> 代码规模：业务代码约 17.2 万行（713 个 .go，排除生成物），测试约 16.6 万行
> 审查方式：18 个只读分片深审 + 关键发现对抗性独立复核
> 日期：2026-11-22

## 一、执行摘要

### 基线状态（全部通过）

| 门禁 | 结果 |
| --- | --- |
| `go vet ./...` | 通过 |
| `go build ./...` | 通过 |
| `go test -count=1 ./...` | 通过 |
| `go test -race ./internal/... ./cmd/...` | 通过（无数据竞争） |
| `go run ./cmd/spectest` | 通过（路由 398 条、spec 路径 331 个「全部一致」） |
| 分层硬规则（域间零交叉 import、platform 零反向依赖） | 通过 |

**基线全绿，但绿并不等于正确。** 本次审查发现 168 条问题（9 critical / 50 high / 71 medium / 35 low / 3 info），其中多条能在**基线全通过**的情况下造成资金损失、越权或契约错位。原因见 §五「为什么门禁没发现」。

### 最需要先处理的三类问题

1. **权限体系整体缺失**：管理端没有任何权限码校验，任意管理员令牌 = 全部管理权限。
2. **资金类正确性缺陷**：退款可凭空造钱、提现资金悬空/双付、余额幂等在多实例下失效。
3. **契约与实现系统性错位**：分页/标量响应的实际形状与 `openapi.yaml` 不一致，生成的前端类型全部错误。

---

## 二、Critical（9 条，逐条已复核）

> **修复状态（2026-11-22 更新）**：C-1、C-2、C-7（权限体系）已修复。实现要点：
> 新增管理端路由级权限中间件 `requireAdminPermission` + 映射表
> `cmd/api/admin_permissions.go`（202 条路由，199 定码）；
> `authz.Claims.HasPermission` 认超管 `*`，`AdminRole.Validate` 放行 `*`；
> 逐条清单见 [admin-permission-map.md](admin-permission-map.md)。
>
> 验证：`go build ./...` / `go vet ./...` / `go test ./...` / `go run ./cmd/spectest`
> 全部通过；新增 17 条测试（含映射表完整性、超管通配、自助放行、漏登记 fail-closed）。
> 判定数据源是**令牌 scopes**（零查库）；角色变更即时生效需在改角色处吊销管理员会话。
>
> 其余 C-3/C-4/C-5/C-6/C-8/C-9 未修（待后续批次）。

> **修复状态（2026-11-22 第二批：资金类 6 条）**：C-3/C-4/C-5/C-6/C-8/C-9 已全部修复。
>
> - **C-3** 余额扣款/回补凭据持久化：新增迁移 `000046_finance_deduct_refs` + sqlc 查询；
>   `BalanceBridge` 去掉进程内 map，改 `deductRefStore`（生产=DB，测试=内存）。多实例重试
>   与重启后回补均靠存储唯一约束保证。
> - **C-4** `/admin/billing/invoices/{id}/refund` 补账单类型白名单（复用 `refundableInvoiceTypes`），
>   充值/补录/扣款/返利账单不再可退到余额。
> - **C-5** 审核通过（approve）新增 `SettlePendingToWithdrawn`：pending_withdrawal → withdrawn，
>   withdrawn 不再恒 0。
> - **C-6** approve 的来源集合移除 `failed`（打款失败已退款，再 approve 会双重得款）；
>   对已结算（approved）单 reject/fail 从 withdrawn 退回（`ReturnWithdrawnToAvailable`）。
> - **C-8** `ListPendingRestores` 选出 ref，`ListPending` 透传，滞留回补队列可重放。
> - **C-9** 商品 PATCH 的 `setup_fee_cents`/`sort_order`/`auto_setup` 指针化，
>   未传即保留现值，不再静默清零。
>
> 验证：`go build` / `go vet` / `go test ./...` / `spectest` 全部通过；新增
> 提现状态机、商品 PATCH、滞留回补、余额凭据等回归测试。

> **修复状态（2026-11-22 第三批：契约错位）**：
>
> - **PagedEnvelope**：契约改为实现的真实形状 `{code,message,data:{list,total,page,page_size,total_pages},links}`
>   （去掉 `meta`）；81 处 `allOf` 分页响应同步改为 `data.list`。
> - **成功信封**：新增 `SuccessEnvelope`，为 240 个 2xx 响应补 `{code,message,data}` 包裹
>   （契约原本是裸 schema，实现一直由 `httpx.WriteJSON` 包信封）。
> - **双层 data**：7 处「不分页集合」端点（按原实现返回 `{data:{data:[...]}}`）与契约一并
>   改为 `data: [...]`；固化错误行为的测试同步修正。
> - **x-implemented**：25 条开放 API（运行期 wired=false 503 桩）与 2 条 finance 写端点
>   （重放未注入/调账未落库）从 `true` 改回 `false`。
> - **spectest 增强**：新增「wired=false 不得标 implemented/true、wired=true 必须标 true」
>   双向校验，堵上「503 桩标已实现」这条谎报通道。
> - **HTTPX-413**：`DecodeJSON` 请求体超限改为 413（原误报 422）。
>
> 验证：`gen:api-types` 重新生成、`spectest` 通过、后端全量测试通过。
> 未改：`page_size` client 默认 15 与契约全局 20 的差异（实现有意区分 client/admin，契约待细化）；
> `sort`/`status` 等「声明但不生效」的参数（属逐端点契约细化，另行处理）。

> **修复状态（2026-11-22 第四批：安全类 high）**：
>
> - **MEDIA-GROUP-TRAVERSAL-01** 媒体上传 group 收窄为安全字符集（字母/数字/-/_），
>   并在存储层加 `pathWithinRoot` 纵深防御，杜绝 `../` 写出媒体根目录。
> - **SMS-TESTSEND-TPL-XTENANT-02** 测试发送的模板查询补 user_id 过滤
>   （`LoadTemplate` 接收 userID，SQL 加 `AND (user_id=? OR user_id=0)`），
>   杜绝跨租户读取/使用他人模板正文。
> - **UPS-CREATE-NO-ENCRYPT** 凭据列 `validateSecret` 强制 `{iv,value,mac}` 加密信封，
>   拒绝明文落库（只在存储层校验结构，不改原样透传）。
> - **UPS-REBIND-ENV-ROUTE** 供应商选路优先 production 环境绑定，生产请求不再落到 sandbox。
>
> 每条均补回归测试。

> **修复状态（2026-11-22 第五批：并发与时限 high）**：
>
> - **IDN-SUPERADMIN-TX-07** 「最后一个超管」判定从事务外移入事务内并加行锁
>   （新增 `LockActiveSuperAdminIDs` FOR UPDATE），Update/Delete/SetStatus 三处统一；
>   并发移除超管不再双双通过导致系统失去入口。
> - **TKT-RECALL-WINDOW-05** 工单回复召回补「两分钟」时间窗（`recallWindow`），
>   超时拒绝自助召回。
>
> 均补回归测试。

> **修复状态（2026-11-22 第六批：续费提醒）**：
>
> - **CAT-SERVICE-EXPIRING-EMPTY-WINDOW** 续费提醒 SQL 的两端口（from/to）分别传参，
>   `ListExpiring` 改为接收 `(from, to)`；原实现把同一个 before 传给两个占位符，
>   区间恒空导致提醒永远零条。服务层的窗口兜底过滤保持不变。
>
> 补 sqlmock 断言「两端口参数不同」。 

> **修复状态（2026-11-22 第七批：登录限流）**：
>
> - **IDENT-RATELIMIT-01 / IDN-LOGIN-NO-RATELIMIT-06** 会员与管理员密码登录端点
>   接入 `ratelimit.AllowChecker`（`AuthAttempt` 策略，key = 端点+客户端 IP），
>   超限返 429 + Retry-After（防撞库/暴力破解）。装配层注入 `rateChecker`。
>   `Limiter` 为 nil 时降级为不限流（不阻断登录）。
>
> 补「连续登录失败触发 429」回归测试。 

> **修复状态（2026-11-22 第八批：预下单孤儿单 & 提现幂等）**：
>
> - **ADP-MIX-ORPHAN-02** 预下单失败时把已落库的 pending 付款单作废为 cancelled
>   （新增 `CancelPending` CAS：`WHERE status='pending'`，库内无 failed 状态故用
>   cancelled 语义），不再留下可被回调/重试误用的孤儿 pending 行。
> - **REF-WD-IDEM-03** 提现 `trace_id` 派生加入 userID 维度，不同用户同幂等键
>   不再撞同一 trace_id。
>
> 均补回归测试。 

> **修复状态（2026-11-22 第九批：公告详情）**：
>
> - **NTF-NOTICE-GETWRITE** 公告详情的「读取即已读」写入失败改为记日志、不阻断读取
>   （与注释承诺一致）；旧实现返回 500、旧测试也断言「必须报错」，两者一并纠正。
>
> 回归测试改名为 TestSQLGetNoticeReadWriteFailureDoesNotBlock。 

> **修复状态（2026-11-22 第十批：契约细化）**：
>
> - **CONTRACT-SORT-IGNORED-04** 账单/订单列表的 `sort` 真正生效：贯穿
>   http→service→repo→SQL，适配器按白名单（created_at/id）拼接 ORDER BY，
>   未知字段回落 id，杜绝注入。开放 API 投影固定 id DESC。
> - **CONTRACT-PAGESIZE-DEFAULT-07** 新增 `ClientPageSize` 参数组件（默认 15），
>   用于会员端账单/订单/流水三个列表端点；与实现 client 默认 15 对齐
>  （管理端仍用 `PageSize` 默认 20）。
>
> 补 sqlmock 断言「sort 改变 ORDER BY」。 

> **修复状态（2026-11-22 第十一批：券不适用）**：
>
> - **SVC-MONEY-01** 券「不满足门槛/首单/覆盖价高于原价」时**统一拒绝下单（422）**，
>   不再静默按原价。根因是同一 `CalculateDiscount` 在三条调用路径口径不一：
>   invoice_create 已正确拒绝，但 `ServicesCouponBridge.Discount` 丢弃 Reason 返回
>   `(0,nil)`、place_order 只取 DiscountCents。两处补齐 `DiscountCents<=0 → 422`
>   拒绝分支，与 invoice_create 对齐。
>
> 补 services 桥接与 place_order 两条回归测试。 

### C-1 管理端 RBAC 权限码校验全仓零调用（越权，最高优先级）

- **位置**：[admin.go:518](backend/internal/identity/admin.go:518)（`RequireAdminPermission` 定义）；[routes.go:1044](backend/cmd/api/routes.go:1044)（管理端分组）
- **证据**：`RequireAdminPermission` 全仓**只有定义、零调用**。管理端分组只 `r.Use(requireAuth(authMgr, authz.TypAdmin))` —— 只验「是 admin 令牌」。`grep RequireAdminPermission` 仅命中定义处。
- **后果**：任何持有效管理员令牌的账号（哪怕最低权限的客服角色、被盗会话）都能调用退款、手工冲正、充值、修改员工、解绑实名、写密钥等全部管理端写接口。
- **修复**：装配层新增 required-permission 中间件（按 `(method,path)→权限码` 映射），至少先覆盖资金/密钥/运维写接口；补一条「无权限码的 admin 令牌访问该路由得 403」的装配期自检。

### C-2 代登录签发不校验 `user.login_as`（接管任意会员）

- **位置**：[login_as_issue_http.go:92](backend/internal/identity/login_as_issue_http.go:92)、[mfa_http.go:417](backend/internal/identity/mfa_http.go:417)
- **证据**：`adminID()` 仅 `authz.RequireType(c, authz.TypAdmin)`，不校验权限码。签发端点直接对任意 `userID` 生成兑换码。
- **后果**：任意管理员可对任意会员签发代登录令牌（`client:read + client:service-actions`），等价账号接管 + 服务操纵。
- **修复**：在 `handleAdminCreateLoginAs` 用 claims 做 `RequireScope(c, "user.login_as")`（权限目录已有该码）。

### C-3 余额扣款/回补幂等凭据是进程内 map（多实例重复扣款）

- **位置**：[billing_balance.go:53](backend/cmd/adapter/billing_balance.go:53)
- **证据**：`BalanceBridge.refs` 是 `map[string]deductRef`（进程内）。注释自承「生产必须换成持久化存储……重启后 ref 丢失……已在 StartupCheck 里记录」——但 **StartupCheck 不存在**。
- **后果**：① 多实例：实例 A 预扣成功后重试落到 B，map miss → 再次扣款（重复扣）；② 重启后 `Restore`/`CommitDeduct` 找不到 ref，滞留回补无法重放；③ map 无限增长。
- **修复**：refs 落持久表（ref 唯一键 + 两态 committed），跨实例幂等靠存储唯一约束。

### C-4 退款端点缺账单类型白名单（充值账单退款 = 凭空造钱）

- **位置**：[http.go:315](backend/internal/billing/http.go:315) → [refund_workflow.go:136](backend/internal/billing/refund_workflow.go:136) → [refund.go:183](backend/internal/billing/refund.go:183)
- **证据**：整条 refund 链路只校验 `paid_cents - refund_cents > 0`，**从不校验账单 `Type`**。充值账单（`InvoiceTypeRecharge`）同样是 paid 账单。
- **后果**：管理端可对充值账单退款到余额。充值本身就是从余额扣款，退款回余额 = 现金凭空复制。
- **修复**：refund handler 或 RefundService 增加可退类型白名单（仅 `purchase/renew/upgrade` 等，排除 `recharge`）。

### C-5 提现审核通过资金悬空（`pending_withdrawal` 永不计入 `withdrawn`）

- **位置**：[referral_withdrawal_review.go:112](backend/internal/finance/referral_withdrawal_review.go:112)
- **证据**：`Approve` 用 `MoveMoney: false`，`runStatusAction` 仅在 MoveMoney=true 时做 `pending → available` 回退，**没有 `pending → withdrawn` 的结算路径**。独立的 `ReferralService.SettleWithdrawal`（[referral.go:240](backend/internal/finance/referral.go:240)）**全仓零调用**。
- **后果**：提现通过后，钱永久卡在 `pending_withdrawal`；`withdrawn` 恒为 0；可提现不退回、已提现不增加。财务对账无法闭合。
- **修复**：Approve 的 statusInTx 内增加原子搬移 `pending_withdrawal -= amount; withdrawn += amount`（WHERE 条件校验），与 MarkStatus 同事务。

### C-6 提现失败单可被重新 approve（双重得款）

- **位置**：[referral_withdrawal_review.go:110](backend/internal/finance/referral_withdrawal_review.go:110)
- **证据**：`Approve` 的 `From` 集合含 `failed`；而 `FailPayment`（`approved → failed`，`MoveMoney: true`）已把钱退回 `available`。再 approve 时 `MoveMoney: false`，不重新冻结。
- **后果**：用户同时持有「已退回的可提现 X」与「重新打款的 X」，凭空多得 X。
- **修复**：从 `Approve` 的 From 集合移除 `failed`（失败重试必须由会员重新发起新提现单）。

### C-7 超管 `*` 权限码被 Validate 拒绝（超管无法登录）

- **位置**：[model.go:651](backend/internal/identity/model.go:651)
- **证据**：`AdminRole.Validate` 逐条调 `ValidatePermissionCode`，正则 `^[a-z][a-z0-9_]*(?:\.[a-z]...|:[a-z]...)$` **不匹配 `*`**。存量超管角色权限是 `["*"]`（旧库 `AdminPermissions::ALL='*'`）。
- **后果**：超管角色在登录 `mergeScopes→Validate` 时被拒，超管无法登录 / 权限判定失败。同时 `Claims.HasScope` 也逐字比较不认 `*`（见 M 级 `AUTHZ-HASSCOPE-NO-WILDCARD-01`）。
- **修复**：`Validate` 对 `*` 单独放行；`HasScope/RequireScope` 支持 `*` 通配。

### C-8 滞留回补队列 `ListPending` 不返回 ref（预扣资金永久无法重放）

- **位置**：[billing_mixpay.go:150](backend/cmd/adapter/billing_mixpay.go:150)
- **证据**：`Insert` 会写 ref，但 `ListPending` 组装 `PendingRestore` 时**不含 Ref 字段**。重放回补必须用 ref 定位原扣款。
- **后果**：队列里每条记录都会被判「数据非法」，用户预扣的余额永久滞留，只能人工冲正。
- **修复**：`ListPending` 填充 Ref（新增含 ref 的查询或逐条补齐）。

### C-9 商品 PATCH 静默清零资损字段

- **位置**：[admin_write.go:212](backend/internal/catalog/admin_write.go:212)
- **证据**：PATCH 语义要求「缺席=不改」，但 `SetupFeeCents int64` / `SortOrder int32` / `AutoSetup bool` 是值类型（非指针），缺席解码成零值，`updateProductArgs` 无条件写入 UPDATE。
- **后果**：运营只改名称/价格，就把商品的安装费（初装费）、排序、自动开通一并清零/关闭——直接资损 + 开通行为静默变更。
- **修复**：三字段改指针类型，UPDATE 时按 current 回填缺席字段；补「只提交 name+pricing 时其余字段不变」的测试。

---

## 三、High（50 条，按主题归并）

### 3.1 权限与越权（7 条）

| ID | 位置 | 问题 |
| --- | --- | --- |
| LOGINAS-READONLY-ESCALATION-01 / IDENT-CLIENT-SCOPE-01 | login_as.go:61 | 代登录「只读」scope 是装饰：客户端端点不校验任何 scope，代登录令牌有完整会员能力 |
| IDN-AUTHZ-STAFF-WRITE-03 | admin_staff.go:358 | 员工创建/修改/列表不校验 `staff.manage/list`，低权限管理员可造同权限同伙、读全员账号邮箱 |
| IDN-AUTHZ-STAFF-STATUS-02 | admin_staff.go:593 | 启停员工不校验权限、不限制非超管停用他人 |
| IDN-AUTHZ-VERIF-UNBIND-04 | verification_admin_http.go:246 | 实名解绑不校验 `verification.unbind` |
| TKT-RECALL-WINDOW-05 | ticket/service.go:511 | 工单召回缺「两分钟内」时间窗（注释声称有） |
| SMS-TESTSEND-TPL-XTENANT-02 | adapter/sms_test_send.go:80 | 测试发送按 template_id 读模板无租户过滤，可跨租户读用他人模板正文 |
| DB-AUTHZ-01（medium，列此因同源） | platform/database/http.go:506 | 平台管理端仅校验 admin 类型，任意管理员可触发备份/优化/下载 |

### 3.2 资金正确性（10 条）

| ID | 位置 | 问题 |
| --- | --- | --- |
| BILL-COUPON-NO-DEDUCT-01 | billing/invoice_create.go:44 | 优惠券从不核销/占用，同一张券可无限次用于多张未付账单 |
| REVIEW-BILLING-COUPON-NEVER-PERSISTED | billing/invoice_create.go:47 | 券字段从不落库，券被完全丢弃 |
| SVC-MONEY-01 | services/pricing.go:144 | 券算出 0 减免时静默按原价下单（用户以为用了券其实全价） |
| SVC-MONEY-02 | adapter/services_place.go:224 | 续费/流量包/升降配账单丢弃券字段 |
| REF-WD-IDEM-03 | referral/http_read.go:550 | 提现申请幂等未接入，重试同 key 重复建单并重复搬余额 |
| REF-LEDGER-NOTX-04 | adapter/referral_ledger_bridge.go:145 | 推荐余额审计声称在事务内，实际走连接池脱离事务 |
| ADP-BALREFS-05 | adapter/billing_balance.go:43 | （与 C-3 同源）回补凭据进程内 map |
| FIN-WD-WITHDRAWN-NEVER-01 | finance/referral_withdrawal_action.go:12 | （与 C-5 同源） |
| REVIEW-WITHDRAW-CLAIM-VS-CODE | finance/referral_withdrawal_review.go:110 | （与 C-6 同源） |
| FIN-REFUND-CAP-DOUBLECOUNT-05（medium） | finance/refund.go:204 | 退款上限把「已退累计」与「剩余可退」重复相加，第二次部分退款被误拒 |

### 3.3 并发与部署前提（3 条）

| ID | 位置 | 问题 |
| --- | --- | --- |
| ADP-LOCK-03 | routes.go:1877 | 账单锁硬编码 `MemoryBillingLock`，多实例部署同账单可被并发扣款（`RedisBillingLock` 已实现但未接线） |
| IDN-SUPERADMIN-TX-07 | identity/admin_staff.go:498 | 「最后一个超管」计数在事务外、无行锁，并发下可让系统失去全部超管 |
| SMS-ASSEMBLY-GUARDS-03 | routes.go:2468 | 装配未注入 `Guards`，模板创建/签名删除等会员核心端点运行时 500（却标 x-implemented:true） |

### 3.4 安全（6 条）

| ID | 位置 | 问题 |
| --- | --- | --- |
| MEDIA-GROUP-TRAVERSAL-01 | adapter/media_local_store.go:181 | 媒体上传 `group` 字段进入路径拼接，`../` 可目录穿越写出媒体根目录 |
| UPS-CREATE-NO-ENCRYPT | upstream/http.go:538 | 供应商凭据 `secret_json` 原样落库，无任何加密/信封校验（违反「只存密文」红线） |
| UPS-REBIND-ENV-ROUTE | upstream/remote.go:297 | 供应商选路忽略 environment，生产调用可能打到沙箱账号 |
| IDENT-RATELIMIT-01 | identity/http.go:331 | 登录/注册/重置口令/发码端点完全无限流，captcha 被接受但忽略 |
| IDN-LOGIN-NO-RATELIMIT-06 | identity/http.go:420 | 管理员密码登录无限流，可暴力破解 |
| APAUTH-APIID-ENUM-01 | apauth/middleware.go:273 | 时间戳越界返回独立文案，可枚举 api_id 是否存在 |

### 3.5 正确性与契约错位（9 条）

| ID | 位置 | 问题 |
| --- | --- | --- |
| CONTRACT-PAGINATION-01 | api/openapi.yaml:11743 | 契约 `{data:[], meta}` vs 实现 `{data:{list,...}, links}`，生成的 d.ts/Go 类型全错 |
| CONTRACT-SCALAR-ENVELOPE-02 | api/openapi.yaml:10982 | 标量响应契约为裸对象，实现统一包 `{code,message,data}` |
| CONTRACT-REFERRAL-LIST-03 | routes.go:277 | 提现列表标已实现且 wired:true，但服务未注入，恒 404 |
| WIRE-OPEN-SPEC-LIE-03 | routes.go:675 | 开放 API 25 条运行期 wired=false（503 桩）却在 spec 标已实现，spectest 发现不了 |
| WIRE-DUP-FIN-DAILY-01 | routes.go:1049 | 同 method+path 被两个 handler 注册，后者静默覆盖前者（一份死代码） |
| WIRE-APPKEY-STARTUP-02 | routes.go:1396 | APP_KEY 缺失导致整个 API 启动失败，与注释「降级、其余照常」矛盾 |
| CLAIM-NCD-DEADCODE-01 | finance/http.go:180 | 新客日报新实现被同路径旧实现覆盖，回执 PASS 是假的 |
| CLAIM-STUCKREPLAY-01 | finance/stuck_replay.go:563 | 重放端点标已实现，StuckReplay 从未注入，恒 501 |
| BG-DEDUPE-01 | platform/background/task.go:34 | 去重语义三处矛盾（注释/测试 vs 迁移实际） |

### 3.6 闭环断点（3 条）

| ID | 位置 | 问题 |
| --- | --- | --- |
| REVIEW-PAYMENT-CALLBACK-NO-SETTLEMENT | billing/callback_http.go:120 | 支付回调只验签+占位，**无消费者推进账单状态**——真实回调到账后账单永久 unpaid |
| SMS-TESTSEND-IDEMPOTENCY-01 | sms/test_send.go:215 | 测试发送幂等只对批次行生效，同键重试仍真实重发短信 |
| CAT-SERVICE-EXPIRING-EMPTY-WINDOW | adapter/catalog.go:184 | 续费提醒 SQL 两个占位符传同一个 before，区间恒空，提醒永远零条 |

### 3.7 其他 high

- `CAT-SERVICE-FIELDS-DROPPED`（adapter/catalog.go:321）：服务列表只搬 5 字段，name/金额/周期全空。
- `CAT-SITE-GROUP-TREE-LEVEL1-ONLY`（adapter/catalog.go:217）：官网分组只查一级表，二三级静默缺失。
- `UP S-HASSECRET-DRIFT`（upstream/http.go:809）：`has_secret` 恒 false。
- `NTF-NOTICE-GETWRITE`（adapter/notification_notice.go:266）：公告详情「读取即已读」写失败直接 500。
- `ADP-MIX-ORPHAN-02`（adapter/billing_mixpay.go:67）：预下单失败留下可复用的 pending 孤儿付款单。
- `FIN-ADJ-CONTRACT-03`（finance/manual_adjustment_http.go:165）：手工调账标已实现却恒 501。
- `REF-WD-ACCT-02`（adapter/finance_referral_account.go:68）：推荐账户「用时开户」但无开户路径，提现对未开户会员恒失败。
- `TEST-COUPON-UPDATE-NOARGS`、`TEST-PRICING-TIER-UNCOVERED`：资金配置写入与定价阶梯复合路径零测试保护。

---

## 四、Medium / Low 主题概览（106 条）

- **契约类（45 条，最大宗）**：分页形状、标量信封、`x-implemented` 与实际不符、`sort` 被静默忽略、`status` 过滤参数不生效、默认 page_size 20 vs 15、双层 `data` 嵌套（7 处不分页集合端点返回 `{"data":{"data":[...]}}`）。
- **测试质量（15 条）**：集成测试挂在 `//go:build integration` 下，**CI 的 `go test ./...` 不编译**（实库 CAS/生成列/CHECK 约束在门禁里零验证）；sqlmock 断言退化为极短子串；部分用例只断言 `err != nil`。
- **错误处理（10 条）**：多处 500 用 `%v` 构造导致 cause 丢失；`_ =` 死赋值（`finance/account.go:271 _ = lastErr`、`sms/write_model.go:1012` 伪编译期断言）。
- **并发（8 条）**：进程内限流 buckets 无淘汰、`RevokeAllForSubject` 水位未叠加 clockSkew 导致漏吊销、`RecoverExpired` 口径不一致。
- **安全（6 条其余）**：渠道回执可绕过 attempts 预算、媒体 group 长度 64 vs 列宽 50。
- **维护性（8 条）**：`platform/idempotency`、`platform/validate`、`platform/outbox` 实现齐全但零生产调用方；路由包注释「60 条全部 wired」实际 398 条、25 条未接。

---

## 五、为什么门禁没发现这些问题

这是本次审查最重要的结构性结论。基线全绿却仍有大量资金/越权/契约缺陷，因为四道门禁各自有盲区：

1. **`spectest` 只校验「路由 ↔ spec 标记」的存在性**，完全不校验响应体形状。所以双层 `data`、分页 `{data:[],meta}` vs `{data:{list}}`、标量信封错位全部逃过。
2. **integration 测试不在 CI**：`go test ./...` 不带 `-tags integration`，3 个实库用例（CAS/生成列/约束）零执行。
3. **测试固化了错误行为**：[plugin/http_test.go:295](backend/internal/plugin/http_test.go:295) 的注释直接写 `// 信封：{"code":0,...,"data":{"data":[]}}` —— 把双层嵌套当成预期。
4. **注释普遍声明「已修复/安全/幂等」，但代码未落地**：C-3 的 StartupCheck、C-6 的注释、大量「审计在事务内」的声明都不成立。审查不能相信注释。

---

## 六、建议修复顺序

| 优先级 | 内容 | 理由 |
| --- | --- | --- |
| P0 | C-1、C-2（权限体系） | 越权范围最大，且修复可在装配层集中完成 |
| P0 | C-4、C-5、C-6、C-8（资金） | 直接资金损失/悬空，上线即事故 |
| P0 | C-3、ADP-LOCK-03、ADP-BALREFS-05（多实例前提） | 单实例无害，**多实例部署前必须解决** |
| P1 | C-7、C-9、§3 全部 high | 正确性/资损/行为变更 |
| P1 | 契约类（§3.5、§四 契约 45 条） | 前端切流前必须对齐，否则类型全错 |
| P2 | 补 integration 进 CI、修正测试固化错误 | 防止同类问题复发 |

---

## 七、审查覆盖说明

- 18 个分片分别覆盖：billing、finance、identity（核心/管理）、catalog、sms、content、services、notification/upstream、platform（鉴权/基础设施/运维）、ticket/referral/misc、adapter 全量、装配与路由、全仓横向扫查、测试质量、契约一致性、文档声明核对。
- 关键 critical 与部分 high（C-1 ~ C-9、代登录、余额幂等、超管 `*`、提现双付/悬空、商品 PATCH、分页/标量契约、集成测试不在 CI、媒体穿越、双层 data、跨租户模板）已由本会话**独立读码复核**。
- 未独立复核的 medium/low 条目来自分片审查员的代码证据，证据字段均含具体文件行号与代码片段，可按需抽查。
