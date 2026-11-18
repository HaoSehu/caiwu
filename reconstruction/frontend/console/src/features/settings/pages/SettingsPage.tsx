import { Outlet, useLocation, useNavigate } from 'react-router'
import { Tabs } from '@arco-design/web-react'

/**
 * 设置域的外壳。
 *
 * 结构：`/settings` 是父级，子路由是具体设置分区（通知偏好 / API 密钥）。
 * 用路由而不是组件内 state 切换分区，理由：
 *   - 每个分区可被直接链接、刷新后停在同一分区
 *   - 分区各自管理查询，互不阻塞（通知偏好 503 不影响密钥列表）
 *
 * 视觉沿用用户端「平实列表流」：白底、无渐变、无卡片阴影。
 */

interface SettingsTab {
  key: string
  label: string
}

/** 分区定义；`key` 同时是相对 `/settings` 的路径段。 */
export const SETTINGS_TABS: readonly SettingsTab[] = [
  { key: 'notifications', label: '通知偏好' },
  { key: 'api-keys', label: 'API 密钥' },
]

/** 从当前路径推断选中分区；未知路径不选中任何项（不强行高亮第一个）。 */
function resolveTab(pathname: string): string | undefined {
  const last = pathname.replace(/\/+$/, '').split('/').pop()
  return SETTINGS_TABS.find((tab) => tab.key === last)?.key
}

export function SettingsPage() {
  const navigate = useNavigate()
  const location = useLocation()
  const activeTab = resolveTab(location.pathname)

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <h2 style={{ margin: 0, fontSize: 18, fontWeight: 500 }}>设置</h2>
      <Tabs
        type="line"
        // 未匹配到分区时不传 activeTab（exactOptionalPropertyTypes 下不能用 undefined）
        {...(activeTab !== undefined ? { activeTab } : {})}
        onChange={(key) => {
          void navigate(`/settings/${key}`)
        }}
      >
        {SETTINGS_TABS.map((tab) => (
          <Tabs.TabPane key={tab.key} title={tab.label} />
        ))}
      </Tabs>
      <Outlet />
    </div>
  )
}
