package referral

// 本文件是 referral 域的**唯一导出面**（《重构任务文档》第一节域隔离硬规则第 6 条）。
//
// 规则：
//   - 其它域只能 import `internal/referral`（本包根），不得 import 其子目录
//   - 对外符号一律在此显式列出，便于审计「这个域暴露了什么」
//
// # 当前导出（第 1 批：只读）
//
//	模型：Overview / Reward / LedgerEntry / Withdrawal
//	查询：RewardQuery / LedgerQuery / WithdrawalQuery
//	聚合：AdminRewardTotals / AdminWithdrawalTotals
//	仓储：RewardRepository / LedgerRepository / WithdrawalRepository /
//	      AdminAggregateRepository
//	服务：ServiceDeps / NewService / (*Service).AdminOverview /
//	      .ListRewards / .ListLedgerEntries / .ListWithdrawals
//	HTTP：Deps / NewHandler / (*Handler).MountClient / .MountAdmin / .Routes
//	映射：RewardStatusFromDB / WithdrawalStatusFromDB / LedgerTypeFromDB /
//	      LedgerBalanceAfter / LedgerFilterEvents /
//	      ParseRewardStatusFilter / ParseWithdrawalStatusFilter
//	常量：RewardStatus* / WithdrawalStatus* / LedgerType*
//	错误：ErrWithdrawalNotFound
//
// # 未导出（本批刻意保留在包内）
//
//   - DTO 结构 / `toXxxDTO` / `formatTime` / `parseDateParam` 等传输层细节：
//     外部只应经 `(*Handler).Mount*` 使用本域，直接调 DTO 转换会绕过
//     统一信封与分页（`httpx.WriteJSON` 是唯一成功出口）。
//   - `int8ToString` / `rewardStatusArg` / `withdrawalStatusArg`：
//     只在包内使用；外部若要筛选应走 `Parse*StatusFilter`。
//
// # 第 2 批（提现写入）需要在此新增的符号
//
//   - 写能力接口：`WithdrawalWriter`（或扩展 `WithdrawalRepository` 的 v2 接口）
//   - 跨域能力：`ReferralBalanceReader`（finance 的推荐账户四列，经 cmd/adapter 桥接）
//   - 用例：`(*Service).CreateWithdrawal`
//   - 错误：`ErrReferralAccountNotFound` 等
//
// 这些依赖 `referral_accounts` 表（当前缺失，见 service.go 文件头）。
