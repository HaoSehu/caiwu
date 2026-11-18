import { BalanceCards } from './BalanceCards'
import { LedgerTable } from './LedgerTable'

/**
 * 财务页。
 *
 * 组合两个独立组件（余额 + 流水），各自管理自己的查询。
 * 不在这里做「先查余额再查流水」的串联——它们互不依赖，并行更快。
 */
export function FinancePage() {
  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <BalanceCards />
      <LedgerTable />
    </div>
  )
}
