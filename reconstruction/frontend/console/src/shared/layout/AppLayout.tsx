import { Layout, Menu } from '@arco-design/web-react'
import { Outlet, useLocation, useNavigate } from 'react-router'
import { useAuth } from '../auth/useAuth'

const { Header, Content } = Layout

/**
 * 用户中心主框架。
 *
 * 视觉遵循项目既定方向：**平实的用户端**——无渐变头、无浮卡、无发光。
 * 与管理端的差异（执行卡 §三）：
 *   - 用**顶部导航**而不是侧边栏：用户端菜单项少（5～6 个），
 *     侧栏会占掉大量水平空间，且移动端侧栏体验差。
 *   - 顶部导航在窄屏横向滚动，不做汉堡抽屉（先骨架，后续按需补）。
 *
 * 导航项与路由前缀对应，避免两处维护。
 */

interface NavItem {
  readonly key: string
  readonly label: string
}

/** 一级导航；与 router.tsx 的受保护子路由保持一致。 */
const NAV_ITEMS: readonly NavItem[] = [
  { key: '/account', label: '账户' },
  { key: '/finance', label: '财务' },
  { key: '/services', label: '我的服务' },
  { key: '/tickets', label: '工单' },
  { key: '/settings', label: '设置' },
]

export function AppLayout() {
  const navigate = useNavigate()
  const location = useLocation()
  const clear = useAuth((s) => s.clear)

  // 取**最长**匹配前缀（按长度降序取第一个），避免 `/settings` 与 `/services`
  // 这类同前缀导航在将来扩充时互相误判
  const selected =
    NAV_ITEMS.filter((item) => location.pathname.startsWith(item.key)).sort(
      (a, b) => b.key.length - a.key.length,
    )[0]?.key ?? '/account'

  return (
    <Layout style={{ minHeight: '100vh' }}>
      <Header
        style={{
          display: 'flex',
          alignItems: 'center',
          justifyContent: 'space-between',
          gap: 24,
          background: '#fff',
          borderBottom: '1px solid var(--color-border-2)',
          padding: '0 20px',
          height: 56,
        }}
      >
        <span style={{ fontSize: 16, fontWeight: 500, whiteSpace: 'nowrap' }}>用户中心</span>
        <Menu
          mode="horizontal"
          selectedKeys={[selected]}
          onClickMenuItem={(key) => navigate(key)}
          style={{ flex: 1, minWidth: 0, borderBottom: 'none' }}
        >
          {NAV_ITEMS.map((item) => (
            <Menu.Item key={item.key}>{item.label}</Menu.Item>
          ))}
        </Menu>
        <a
          onClick={() => {
            clear()
            void navigate('/login', { replace: true })
          }}
          style={{ cursor: 'pointer', whiteSpace: 'nowrap' }}
        >
          退出登录
        </a>
      </Header>
      <Content style={{ padding: 20, background: 'var(--color-fill-1)' }}>
        <Outlet />
      </Content>
    </Layout>
  )
}
