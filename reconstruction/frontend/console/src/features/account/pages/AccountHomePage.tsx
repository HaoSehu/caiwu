import { BalanceOverview } from '../components/BalanceOverview'
import { ProfileSummary } from '../components/ProfileSummary'
import { RecentLedger } from '../components/RecentLedger'

/**
 * 账户首页。
 *
 * 三块内容**各自独立查询**（余额 / 资料 / 最近流水）：
 *   - 任一接口 503（后端 handler 未接线）时，只有该区块显示错误，
 *     其余区块照常可用——整页白屏是最糟的降级方式。
 *   - 三块互不依赖，并行请求比串联更快，也不会因一个慢接口拖住全部内容。
 *
 * 布局：余额在最上（用户最先关心「还有多少钱」），其次是最近流水
 * （钱怎么花的），资料是低频信息放最后。窄屏单列，宽屏自然撑开。
 */
export function AccountHomePage() {
  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <BalanceOverview />
      <RecentLedger />
      <ProfileSummary showEditAction />
    </div>
  )
}
