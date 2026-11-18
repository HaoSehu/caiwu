# 执行卡：P3-BILLING（计费域，10 个子批）

> 状态：**10/10 代码完成，待双审**
> 开工：2026-11-17（P3-FINANCE PASS 后启动）

## 一、范围与白名单

**只新增**：`reconstruction/internal/billing/`（22 文件）+ `db/queries/billing/` + `db/gen/{orders,invoices}.sql.go`
**只修改**：`db/migrations/000010_billing.up.sql`（修 FK 约束）、`.golangci.yml`（测试替身豁免）

**未触碰**：`internal/finance/`（已 PASS）、旧 `backend/`、旧前端

## 二、十个子批

| # | 子批 | 文件 | 能力 |
| --- | --- | --- | --- |
| 001 | 订单与账单读取 | `order.go` `invoice.go` `model.go` | C-BIL-001/002 |
| 002 | 网关支付 | `payment.go` | C-BIL-006/008/015 |
| 003 | 回调验签与幂等 | `callback.go` | C-BIL-011~014 |
| 004 | 退款与权益回收 | `refund.go` | C-BIL-031c |
| 005 | 混合支付与预扣回补 | `mix_payment.go` | C-BIL-007/009/009b |
| 006 | 余额支付 | `invoice_payment.go` | C-BIL-005 |
| 007 | 履约与退款标记 | `entitlement.go` | C-BIL-031b/031d |
| 008 | 下单与优惠计算 | `place_order.go` `no.go` | C-BIL-004 |
| 009 | 履约编排 | `activate.go` | 支付成功 → 开通 |
| 010 | 运营闭环 | `refund_workflow.go` | C-BIL-031b 管理入口 |

**共享契约**（并行前先定，避免 agent 冲突）：`api.go`（`Auditor`/`LockManager`/`InvoiceReader`）、`payment_model.go`（`Payment`/`PaymentChannel`）

## 三、验证命令

```powershell
cd E:\caiwu\reconstruction
$env:GOSUMDB="sum.golang.org"
go build ./...                                    # 0
go vet ./...                                      # 0
golangci-lint run --allow-parallel-runners ./...  # 0
go test ./internal/billing/... -race -cover       # 90.3%（门槛 80%）
sqlc generate && git diff --stat db/gen/          # 无 diff
```

**变异验证 12 条**（明细见 `MUTATION-REGISTER.md`）。

## 四、关键设计决策

### 4.1 账单是资金唯一真源

`Order.PaidCents` 只是展示用快照。查资金必须查 `Invoice`（C-BIL-002）。

### 4.2 状态派生不落库

`partially_paid` 是 `0 < paid < payable` 的计算结果，`InvoiceStatus` **刻意不含它**。
派生状态落库会导致「两个字段互相矛盾」的脏数据。

### 4.3 `requires_refund` 双字段

- `requires_refund`（flag）：**审计痕迹**，置 1 后永不复位
- `requires_refund_state`：**当前状态**，运营据此筛选

按 flag 筛会把已处理的也列出来。变异验证过：改成按 flag 筛，测试立刻报「实际 2 条」。

### 4.4 支付通道白名单

`PaymentChannel.IsRealGateway()` 只允许 alipay/wechat 进 `payments`。
余额/免费/手工由 finance 域台账记录（C-BIL-003）。

### 4.5 退款顺序

**先回收权益再落退款单**（防套利：买包→退款→包还在）。
运营闭环里**先退款成功再推状态**——反过来会留下「标记已解除但钱没退」。

## 五、⚠️ 本批修的两个真实缺陷

### 5.1 单号的概率碰撞

随机段原是 **6 位十六进制**（1677 万空间）。按生日问题，**一天约 5800 单即 50% 碰撞概率**。
财务系统一天几千单很正常 → 改为 **8 位**（42 亿空间）。

### 5.2 迁移的 CHECK + FK 冲突

`billing_invoices.origin_invoice_id` 同时被 CHECK 约束引用和 `ON DELETE SET NULL` 外键使用
→ MySQL error 3823。改为 `ON DELETE RESTRICT`（语义也更对：退款单的原始账单不该被删）。

## 六、如实标注的局限

| 局限 | 原因 |
| --- | --- |
| **HTTP handler 未接线** | 只到服务层；handler 需要 identity 域的鉴权中间件 |
| **真实 MySQL/Redis 未测** | ADR-011 无 Docker |
| **`Provisioner` 依赖 provisioning 域** | 该域未实现，履约只能测到替身 |
| **旧库 3150 张账单 ETL 未做** | P5 阶段 |
| 未双审 | 审查进行中 |

## 七、回滚

```bash
rm -rf reconstruction/internal/billing
rm -rf reconstruction/db/queries/billing
rm -f reconstruction/db/gen/{orders,invoices}.sql.go
GOSUMDB=sum.golang.org sqlc generate
```

全部为新增文件，删除即可。`db/migrations/000010_billing.up.sql` 的修改需单独回滚
（把 `ON DELETE RESTRICT` 改回 `SET NULL`——但那会重新引入 MySQL 3823）。
