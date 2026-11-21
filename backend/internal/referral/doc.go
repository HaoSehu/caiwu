// Package referral 是推荐（referral）域：推荐奖励单据、推荐账户流水展示、
// 提现单据与提现状态机。
//
// # 域边界（《重构任务文档》第一节「域隔离硬规则」）
//
// 本域**不得 import 任何其它业务域**，只允许依赖：
//
//   - 标准库
//   - `internal/platform`（errs / httpx / authz …）
//   - `internal/platform/contract`（纯类型）
//
// 跨域能力一律**依赖倒置**：消费方（本包）定义接口，由 `cmd/` 注入实现。
// 本批无跨域依赖（见下条）。
//
// # 本批范围与缺口
//
// 第 1 批实现三个只读列表（rewards / ledger_entries / withdrawals）与
// admin 全站概览。**会员概览（clientGetReferralOverview）不在本批**：
// 它的四个必填金额字段需要 `referral_accounts` 表（推荐账户余额真源），
// 而该表在 `db/migrations/` 全目录零命中（`000021_referral.up.sql:38-42`
// 明确记录了这个缺口）。详见 `service.go` 文件头。
//
// # 与 finance 域的分工（本域最容易搞错的一条）
//
// 推荐余额的四个列（frozen / available / pending_withdrawal / withdrawn）是
// **独立的资金真源**，归 finance 域的 `ReferralService` 管（`internal/finance/doc.go`
// 不变量第 7 条）。本域**只**负责：
//
//   - 奖励单据（`referral_referral_rewards`）与提现单据（`referral_referral_withdrawals`）；
//   - 账户流水（`referral_referral_account_logs`）的**展示**（只读，不改余额）；
//   - 契约映射（数据库枚举 ↔ openapi 枚举，两套词表与序号都不同）。
//
// 因此本域**不**实现余额加减，也**不**从单据推导账户余额顶替真源。
//
// # 不变量
//
//  1. **金额一律 int64 分**，禁 float。旧系统这条路径用 `(float)` + `round(...,2)`，
//     是唯一反例（`internal/finance/referral.go` 迁移注释）。
//  2. **提现状态必须按名字映射，禁止按序号**：DB 是
//     0待处理/1已通过/2已拒绝/3已打款/4打款失败，契约是
//     pending/approved/paid/rejected/failed —— 两套序号在 2..4 位上含义完全不同
//     （DB 2=已拒绝，契约序号 2=paid）。按序号取值会把「拒绝」显示成「已打款」。
//  3. **奖励状态按名字映射**：DB 0冻结/1已发放/2已回退，契约 frozen/released/cancelled。
//  4. **流水事件的契约词表与 DB 词表不对称**：契约有 `adjustment`，DB 有
//     `reward_reversed`。见 `model.go` 的双向映射与「不可映射」的显式处理。
//  5. 越权与不存在同响应（404）：区分二者等于承认主键存在但归属他人。
//
// # 对外导出面
//
// 只通过本包根目录的 `api.go` 导出。子文件（`model.go` / `http_read.go` …）
// 是包内实现，外部不得 import 其它路径（本包无子包）。
package referral
