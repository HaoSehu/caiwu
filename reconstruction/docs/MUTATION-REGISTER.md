# 变异验证登记簿

> 每条记录：**保护点 → 变异方式 → 触达的测试 → 是否变红**。
> 依据 `ENGINEERING.md §4.1`：拒绝路径必须有变异验证，仅「测试通过」不算。
> 最近更新：2026-11-17

## finance 域（P3-FINANCE）

| # | 保护点 | 变异方式 | 触达测试 | 结果 |
| --- | --- | --- | --- | --- |
| 1 | `account.go` 乐观锁 `acc.Version++` | 删除自增 | `TestApplyDeltaCredit` / `TestConcurrentApplyDelta` | 变红 ✓ |
| 2 | `account.go` 余额溢出检查 | 删除 `safeAdd` 比较 | `TestApplyDeltaOverflow` | 变红 ✓ |
| 3 | `account.go` 余额下溢检查 | 删除负数分支 | `TestApplyDeltaUnderflow` | 变红 ✓ |
| 4 | `ledger.go` `balance_after` 链式断言 | 断言条件恒假 | `TestLedgerBalanceAfterMustChain` | 变红 ✓ |
| 5 | `ledger.go` 事件类型白名单 | 检查恒假 | `TestLedgerRejectsUnregisteredEventType` | 变红 ✓ |
| 6 | `ledger.go` `account_type` 归一化写回 | 删除写回语句 | `TestLedgerNormalizesAccountType` | 变红 ✓ |
| 7 | `ledger.go` 链式断言溢出保护 | 用裸 `+` | `TestLedgerChainOverflowRejected` | 变红 ✓ |
| 8 | `lot.go` FIFO 顺序 | 改按 `created_at` 排序 | `TestAllocateFIFO` | 变红 ✓（报出实际分配序） |
| 9 | `lot.go` 批次 CAS `expectedRemaining` | 忽略 expected | `TestAllocateCASDetectsConcurrentChange` | 变红 ✓ |
| 10 | `lot.go` `SumRemaining` 溢出 | 裸 `+=` | `TestSumRemainingOverflowRejected` | 变红 ✓ |
| 11 | `operation.go` `ack_pending` 阻止重放 | 允许重放 | `TestAckPendingBlocksReplay` | 变红 ✓ |
| 12 | `operation.go` 核销需操作人（service 层） | 删除校验 | `TestResolveRequiresOperatorAndNote` | 变红 ✓（首次未抓到：替身也校验，改用 `lenientOps`） |
| 13 | `operation.go` 幂等摘要比对（failed 重试路径） | 移出 `acquired` 分支 | `TestBeginFailedRetryWithDifferentHashConflicts` | 变红 ✓ |
| 14 | `operation.go` `Succeed` 状态 CAS | 删除 `affected==0` | `TestSucceedRejectedWhenStateAdvanced` | 变红 ✓ |
| 15 | `operation.go` 重复核销拦截 | 删除 `affected==0` | `TestDoubleResolveRejected` | 变红 ✓ |
| 16 | `refund.go` 权益回收失败阻断退款 | 忽略错误 | `TestRefundRequiresEntitlementRevocation` | 变红 ✓ |
| 17 | `refund.go` 分摊合计等值 | 检查恒假 | `TestCreateRefundRequiresAllocationSumMatch` | 变红 ✓ |
| 18 | `refund.go` 分摊溢出/超限 | 删除两道检查 | `TestRefundAllocationOverflowRejected` | 变红 ✓ |
| 19 | `refund.go` 幂等键必填 | 删除校验 | `TestRefundRequiresIdempotencyKey` | 变红 ✓ |
| 20 | `reconciliation.go` `RequireClean` 门禁 | 忽略未处理差异 | `TestRequireCleanFromGate` | 变红 ✓ |
| 21 | `reconciliation.go` 无差异不记录 | 删除等值检查 | `TestRecordRejectsNoDifference` | 变红 ✓ |
| 22 | `reconciliation.go` 创建只能 open | 允许预置 resolved | `TestRecordRejectsPreResolvedStatus` | 变红 ✓ |
| 23 | `reconciliation.go` 核销 CAS | 删除 `affected==0` | `TestDoubleResolveDiffRejected` | 变红 ✓ |
| 24 | `referral.go` 审计失败回滚 | 忽略审计错误 | `TestReferralAuditRequired` | 变红 ✓（依赖替身实现事务回滚） |
| 25 | `referral.go` 四列非负兜底 | 删除该检查 | （无测试变红） | **已知不可达** → D-4 |
| 26 | `referral.go` `Total()` 溢出 | 改回裸 `+` | `TestReferralTotalOverflowRejected` | 变红 ✓ |
| 27 | `adjustment.go` 复核人≠申请人 | 删除比对 | `TestApproveRejectsSelfApproval` | 变红 ✓ |
| 28 | `adjustment.go` 理由黑名单 | 检查恒假 | `TestAdjustmentRejectsInvalidInput/占位理由_*` | 变红 ✓ |
| 29 | `adjustment.go` `MarkExecuted` 状态 CAS | 删除 `affected==0` | `TestMarkExecutedRejectsStaleCAS` | 变红 ✓ |
| 30 | `adjustment.go` `Approve` 状态 CAS | 删除 `affected==0` | `TestApproveRejectsStaleCAS` | 变红 ✓ |
| 31 | `reconcile.go` 空集不算通过 | 删除空集检查 | `TestVerifyGateFailsOnEmptySet` | 变红 ✓ |
| 32 | `reconcile.go` 差异导致门禁失败 | 条件恒假 | `TestVerifyGateFailsOnDiff` | 变红 ✓ |
| 33 | `query.go` 客户端 userID 强制覆盖 | 不覆盖 | `TestQueryClientForcesUserID` | 变红 ✓ |

| 36 | `refund.go` Insert 错误必须传播（唯一键冲突） | 吞掉错误返回 | `TestRefundDuplicateIdempotencyKeyRejected` | 变红 ✓ |
| 37 | `lot.go` Insert 错误必须传播（entry_id 唯一） | 吞掉错误 | `TestCreateLotRejectsDuplicateEntryID` | 变红 ✓ |

| 38 | `ledger.go` cash 行必须持有行锁凭据 | 缺凭据时自动构造 | `TestWriteCashEntryRequiresLock` | 变红 ✓ |
| 39 | `ledger.go` 凭据 account_id 必须匹配 | 删除比对 | `TestWriteLockAccountMismatch` | 变红 ✓ |
| 40 | `account.go` 凭据余额取变动前值 | 取变动后值 | `TestApplyDeltaWithLockReturnsPreBalance` | 变红 ✓ |

## billing 域（P3-BILLING）

| # | 保护点 | 变异方式 | 触达测试 | 结果 |
| --- | --- | --- | --- | --- |
| 41 | 待退款按 `state` 筛（非 flag） | 改成按 flag 筛 | `TestListRequiringRefundFiltersByState` | 变红 ✓（「实际 2 条，说明按 flag 筛了」） |
| 42 | 优惠减免封顶到原价 | 去掉封顶 | `TestDiscountNeverExceedsAmount` | 变红 ✓（「实际 99999」） |
| 43 | 下单事务原子性 | 去掉 TxRunner | `TestPlaceOrderRollsBackOnInvoiceFailure` | 变红 ✓（「订单残留 1 条」） |
| 44 | 只有 paid 才能履约 | 去掉状态检查 | `TestActivateRejectsUnpaid` | 变红 ✓ |
| 45 | 开通失败必须打标 | 忽略打标错误 | `TestActivateBothFailuresReported` | 变红 ✓ |
| 46 | 悬挂预扣：账单须仍 unpaid | 去掉状态检查 | `TestReleaseStaleSkipsPaidInvoice` | 变红 ✓（「已付款账单不应回补」） |
| 47 | 账单金额恒等式 | 检查恒假 | `TestOutstandingCentsDetectsBrokenIdentity` | 变红 ✓ |
| 48 | 退款累计上限 | 去掉上限判断 | `TestCumulativeRefundCap` | 变红 ✓ |

## platform/outbox

| # | 保护点 | 变异方式 | 触达测试 | 结果 |
| --- | --- | --- | --- | --- |
| 49 | 重试耗尽转 dead | 条件恒假 | `TestDispatchRetriesThenDead` | 变红 ✓ |
| 50 | 退避上限 10 分钟 | 去掉上限 | `TestDefaultBackoffCapsAt10Min` | 变红 ✓（「17m4s 超过上限」） |

## platform/idempotency（本批连带修复）

| # | 保护点 | 变异方式 | 触达测试 | 结果 |
| --- | --- | --- | --- | --- |
| 34 | `Do` 的 acquired 路径指纹比对 | 删除比对 | `TestDoFailedRetryWithDifferentPayloadConflicts` | 变红 ✓ |

## platform/errs（本批新增守护）

| # | 保护点 | 变异方式 | 触达测试 | 结果 |
| --- | --- | --- | --- | --- |
| 35 | 错误码清单完整性 | 从 `allDeclaredCodes` 删一个 | `TestDeclaredListIsComplete` | 变红 ✓ |

## 统计

- **变红**：49 条
- **已知不可达（设计债）**：1 条（#25 → D-4）
- **合计**：50 条

## 两个方法论教训（写在这里防重犯）

1. **变异必须用 Edit 工具做精确替换**。用 python heredoc 替换含中文的片段时，
   编码转换会让替换静默失败，出现「以为变异了、其实没改」的假阴性。
2. **并发测试默认是假的**。goroutine 启动顺序 + 前置检查会让竞态无法复现；
   要触达 CAS 防线，应构造「前置状态正确但 CAS 恒返回 0」的替身，而非依赖真实并发。
