import { Layout, Menu } from '@arco-design/web-react'
import { useState } from 'react'
import { Outlet, useLocation, useNavigate } from 'react-router'
import { useAuth } from '../auth/useAuth'

const { Header, Sider, Content } = Layout
const MenuItem = Menu.Item
const SubMenu = Menu.SubMenu

/** 菜单分组：组 key 用于展开，叶子 key 必须与路由 path 完全一致（否则高亮失效）。 */
const MENU_GROUPS: { key: string; title: string; items: { key: string; title: string }[] }[] = [
  {
    key: 'catalog',
    title: '商品',
    items: [{ key: '/catalog/products', title: '商品列表' }],
  },
  {
    key: 'finance',
    title: '财务',
    items: [
      { key: '/finance/ledger', title: '资金流水' },
      { key: '/billing/invoices', title: '账单发票' },
    ],
  },
  {
    key: 'operations',
    title: '运营',
    items: [
      { key: '/upstream/suppliers', title: '上游供应商' },
      { key: '/notification/templates', title: '消息模板' },
      { key: '/notification/deliveries', title: '消息投递' },
      { key: '/tickets', title: '工单' },
      { key: '/content/articles', title: '内容文章' },
    ],
  },
  {
    key: 'identity',
    title: '用户',
    items: [
      { key: '/identity/users', title: '用户管理' },
      { key: '/identity/verifications', title: '实名审核' },
    ],
  },
]

/** 从 pathname 推导当前叶子 key：取命中前缀中最长的一条，避免 /notification 之类短前缀误判。 */
function resolveSelectedKey(pathname: string): string {
  let matched = ''
  for (const group of MENU_GROUPS) {
    for (const item of group.items) {
      const hit = pathname === item.key || pathname.startsWith(`${item.key}/`)
      if (hit && item.key.length > matched.length) matched = item.key
    }
  }
  return matched
}

function resolveGroupKey(selected: string): string | undefined {
  return MENU_GROUPS.find((g) => g.items.some((i) => i.key === selected))?.key
}

/**
 * 后台主框架。
 *
 * 视觉遵循项目既定方向：**平实的管理端**——无渐变头、无浮卡、无发光。
 * 用 Arco 默认的边框与层次，不额外加装饰。
 */
export function AppLayout() {
  const navigate = useNavigate()
  const location = useLocation()
  const clear = useAuth((s) => s.clear)

  // 菜单 key 与路由 path 同源，避免两处维护
  const selected = resolveSelectedKey(location.pathname)
  const groupKey = resolveGroupKey(selected)
  // 初始全展开（共 4 组，分组本身即信息层级）；切换页面时自动展开目标分组，
  // 直接改地址或跨组跳转都不会出现「选中项藏在折叠组里」。手动折叠仍有效。
  const [openKeys, setOpenKeys] = useState<string[]>(() => MENU_GROUPS.map((g) => g.key))
  const [openGroupFor, setOpenGroupFor] = useState(selected)
  if (selected !== openGroupFor) {
    setOpenGroupFor(selected)
    if (groupKey && !openKeys.includes(groupKey)) setOpenKeys([...openKeys, groupKey])
  }

  return (
    <Layout style={{ height: '100vh' }}>
      <Header
        style={{
          display: 'flex',
          alignItems: 'center',
          justifyContent: 'space-between',
          background: '#fff',
          borderBottom: '1px solid var(--color-border-2)',
          padding: '0 20px',
          height: 56,
        }}
      >
        <span style={{ fontSize: 16, fontWeight: 500 }}>财务管理后台</span>
        <a
          onClick={() => {
            clear()
            void navigate('/login', { replace: true })
          }}
          style={{ cursor: 'pointer' }}
        >
          退出登录
        </a>
      </Header>
      <Layout>
        <Sider width={200} style={{ background: '#fff', borderRight: '1px solid var(--color-border-2)' }}>
          <Menu
            selectedKeys={selected ? [selected] : []}
            openKeys={openKeys}
            onClickSubMenu={(_key, keys) => {
              setOpenKeys(keys)
            }}
            onClickMenuItem={(key) => {
              void navigate(key)
            }}
            style={{ width: '100%' }}
          >
            {MENU_GROUPS.map((group) => (
              <SubMenu key={group.key} title={group.title}>
                {group.items.map((item) => (
                  <MenuItem key={item.key}>{item.title}</MenuItem>
                ))}
              </SubMenu>
            ))}
          </Menu>
        </Sider>
        <Content style={{ padding: 20, overflow: 'auto', background: 'var(--color-fill-1)' }}>
          <Outlet />
        </Content>
      </Layout>
    </Layout>
  )
}
