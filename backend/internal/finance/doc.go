// Package finance 是财务域：账户 / 台账 / 资金批次 / 对账 / 退款。
//
// # 域边界（《重构任务文档》第一节「域隔离硬规则」）
//
// 本域**不得 import 任何其它业务域**；只允许依赖：
//   - 标准库
//   - `internal/platform`（errs / httpx / idempotency / audit / db …）
//   - `internal/platform/contract`（纯类型）
//   - `db/gen`（sqlc 生成物，单向依赖）
//
// 跨域同步调用：消费方在自己的包里定义接口，由 `cmd/` 注入。
// 跨域异步通信：领域事件 + Outbox（事件类型在 `platform/contract`）。
//
// # 对外导出面
//
// 只通过本包根目录的 `api.go` 导出。子包（`account` / `ledger` / …）是包内实现，
// 外部不得直接 import。
//
// # 不可破坏的不变量（P0 DOMAIN-MODEL §2.1.1）
//
//  1. **余额是唯一真源**：写入必须行锁（`SELECT … FOR UPDATE`）+ version 乐观锁双层保护
//  2. **台账 append-only**：只插不改，必须带 `balance_after`
//  3. **批次剩余合计 = 账户余额**（可被独立脚本重算）
//  4. **FIFO 按批次主键升序**（不按时间：历史回放存在空时间）
//  5. **金额一律 int64 分**，禁 float
//  6. **幂等外壳必须在业务事务之外**
//  7. 推荐奖励四列是独立资金真源，须纳入同一套锁 + version + 审计
package finance
