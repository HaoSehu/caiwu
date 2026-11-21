---
status: current
updated: 2026-11-22
owner: backend-platform
---

# 数据流

## 一次会员请求的完整链路

以「查询余额」为例：

```
1. 浏览器
   GET /api/v1/client/finance/balance
   Authorization: Bearer <jwt>
        │
        ▼
2. Nginx
   location /api/v1/ → proxy_pass 127.0.0.1:8080
   注入 X-Request-Id、X-Forwarded-For
        │
        ▼
3. Go 路由树（cmd/api/main.go）
   r.Route("/api/v1") → mountAPIRoutes
   按 scope 分组：client 组套 requireAuth(authz.TypClient)
        │
        ▼
4. 中间件链
   requireAuth   → 校验 JWT，解出 claims
   unwiredGate   → 检查路由是否 wired（false 则 503）
   captureClaims → claims 写入 context
        │
        ▼
5. 域 handler（internal/finance/http.go）
   handleClientBalance
   - 从 context 取 userID（**绝不读查询参数**）
   - 若查询参数含 user_id → 422
        │
        ▼
6. 领域服务（internal/finance/account.go）
   AccountService.Get(userID, CNY)
        │
        ▼
7. 仓储（cmd/adapter/finance_account_repo.go）
   sqlc 查询 → MySQL
        │
        ▼
8. 响应
   httpx.WriteJSON(200, dto)
   → { "code":0, "message":"ok", "data":{ currency, available_cents, ... } }
```

## 一次资金写操作的链路

以「余额支付账单」为例，这是最复杂的路径：

```
POST /api/v1/client/billing/invoices/{id}/pay/balance
Idempotency-Key: <key>
        │
        ▼
billing.InvoicePaymentService.PayWithBalance
        │
        ├─ 1. 账单级锁（LockManager.WithInvoiceLock）
        │     串行化同一账单的并发支付
        │
        ├─ 2. 开事务（TxRunner.RunInTx）
        │     │
        │     ├─ 重读账单（事务内，避免陈旧快照）
        │     ├─ 校验：归属、状态、尚欠金额
        │     │
        │     ├─ 3. 扣余额 → BalanceBridge.Deduct
        │     │     ├─ AccountService.ApplyDeltaWithLock（行锁 + CAS）
        │     │     ├─ LedgerService.Write（写台账，source_id = 账单 ID）
        │     │     └─ DebitLotRecorder.RecordDebit（扣批次 + 写消费映射）
        │     │
        │     └─ 4. 标账单已付（InvoiceUpdater.MarkPaid）
        │
        ├─ 5. 事务提交
        │
        ├─ 6. CommitDeduct（把扣款缓存标记为已确认）
        │
        └─ 7. 审计记录（Auditor.Record）
```

### 失败处理

| 失败点 | 行为 |
| --- | --- |
| 扣款失败 | 事务回滚，余额与台账都不留痕 |
| 落账失败 | 事务回滚，余额变动一并撤销 |
| 事务失败 | `DiscardDeduct` 清掉未确认的幂等缓存 |
| 缓存确认失败 | 返回错误，提示「重试可能重复扣款」 |

**关键**：扣款与落账在**同一事务**，不存在「钱扣了账没落」。

## 服务流水的数据来源

```
写入方                                    视图
──────────────────────────────────────────────────────────
余额付款  → ledger(source_type=billing_invoice_payment, source_id=账单ID)
                                              │
混付预扣  → ledger(source_type=billing_invoice_payment, source_id=账单ID)
                                              │
预扣回补  → ledger(source_type=billing_payment_restore, source_id=账单ID)
                                              │
退款     → ledger(source_type=refund, source_id=退款单ID)
                                              │
                                              ▼
                                    finance_service_ledger（视图）
                                    ├─ 前 3 类：直接 JOIN billing_invoices
                                    └─ 退款：先 JOIN finance_refunds.invoice_id
                                             再 JOIN billing_invoices
```

**为什么退款要两跳**：台账行的 `source_id` 是**退款单 ID**，不是账单 ID。退款单 ID 与账单 ID 可能同号，必须经 `finance_refunds.invoice_id` 才能找到正确账单。

详见 [../standards/api-contract.md](../standards/api-contract.md)。

## 事件流（outbox）

异步副作用（如发送通知）走 outbox：

```
业务事务
  ├─ 写业务数据
  └─ 写 outbox 表（同一事务）
        │
        ▼（事务提交后）
  outbox worker 领取并投递
```

**保证**：业务成功则事件必达；业务回滚则事件不产生。
