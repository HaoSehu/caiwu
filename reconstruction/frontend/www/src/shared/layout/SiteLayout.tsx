import { useState } from 'react'
import type { ReactNode } from 'react'
import { Layout, Menu, Drawer, Button, Space, Typography } from '@arco-design/web-react'
import { IconMenu } from '@arco-design/web-react/icon'
import { Link, Outlet, useLocation, useNavigate } from 'react-router'

import {
  SITE_NAME,
  SITE_DESCRIPTION,
  ICP_RECORD,
  VALUE_ADDED_LICENSE,
  SUPPORT_CONTACTS,
  SUPPORT_GROUP_LINK,
  consoleUrl,
} from '@/shared/site/constants'

const { Header, Content, Footer } = Layout

/**
 * 官网布局。
 *
 * 结构与旧站 `frontend-user-v3-www/src/layout/WebsiteLayout.vue` 对齐：
 * 顶栏（品牌 + 5 个一级导航 + 登录/注册）→ 内容 → 页脚（品牌区 + 4 个链接分组 + 备案）。
 *
 * 视觉按项目方向重做：**平实**——无渐变头、无浮卡、无发光、无装饰动效；
 * 只用边框与留白分隔层次，因此顶栏与页脚都是纯白底 + 1px 分隔线。
 *
 * 与旧站的三处刻意差异（都不是视觉取舍，而是新站现状）：
 *   1. **没有 mega menu**：旧站二级面板（产品类型 tab、最新公告、帮助分类）
 *      依赖本批之外的接口与栏目页；导航先保持扁平，一级项与跳转关系不变。
 *   2. **没有「已登录」分支**：官网不读 claims（硬约束），登录/注册是两个外链，
 *      登录态与用户菜单归用户中心。
 *   3. 公告（/notices）、帮助（/help）、关于（/about）等栏目页尚未迁移：链接目标保持与旧站一致，
 *      落地前会命中路由通配回落。不把目标改指 /products——那会造出
 *      「看着能点、内容却是另一页」的假入口。
 */

/** 一级导航，与旧站 `layout/navigationData.js` 的 5 项一一对应。 */
const NAV_ITEMS = [
  { to: '/', label: '首页' },
  { to: '/products', label: '产品' },
  { to: '/notices', label: '公告' },
  { to: '/help', label: '帮助' },
  { to: '/about', label: '关于我们' },
] as const

/**
 * 页脚链接分组：对应旧站 WebsiteFooter.vue 的 4 列（产品 / 解决方案 / 支持 / 账户）。
 *
 * 产品列：旧站按 SEO 落地页逐个列出（云服务器 / 香港 / 美国 / 高防 / 云电脑）。
 * 这五个独立落地页尚未迁移，先给一个真实可达的「全部产品」；不拿五条同指
 * /products 的链接冒充五个入口——旧站自己修过这种「假可点」问题。
 */
const FOOTER_GROUPS = [
  {
    title: '产品',
    links: [{ to: '/products', label: '全部产品' }],
  },
  {
    title: '解决方案',
    links: [
      { to: '/high-defense-server', label: '游戏行业' },
      { to: '/hong-kong-server', label: '出海业务' },
    ],
  },
  {
    title: '支持',
    links: [
      { to: '/notices', label: '站点公告' },
      { to: '/help', label: '帮助中心' },
      { to: consoleUrl('/client/tickets'), label: '工单系统' },
      { to: '/about', label: '关于我们' },
      { to: '/terms', label: '服务条款' },
      { to: '/privacy', label: '隐私政策' },
    ],
  },
  {
    title: '账户',
    links: [
      { to: consoleUrl('/client/register'), label: '免费注册' },
      { to: consoleUrl('/client/login'), label: '账户登录' },
      { to: consoleUrl('/client/dashboard'), label: '进入控制台' },
      { to: consoleUrl('/client/verification'), label: '实名认证' },
    ],
  },
] as const

/**
 * 当前路径命中的导航项。
 *
 * 用前缀匹配让 `/products/7`、`/products/7/checkout` 仍高亮「产品」；
 * `'/'` 必须精确匹配，否则它会命中所有路径。
 */
function activeNavPath(pathname: string): string | null {
  if (pathname === '/') return '/'
  for (const item of NAV_ITEMS) {
    if (item.to !== '/' && (pathname === item.to || pathname.startsWith(`${item.to}/`))) {
      return item.to
    }
  }
  return null
}

/** 站内路径走 router Link（保留 SPA 导航），其余用原生 a。 */
function SmartLink(props: { to: string; children: ReactNode }) {
  const isInternal = props.to.startsWith('/') && !props.to.startsWith('//')
  if (isInternal) return <Link to={props.to}>{props.children}</Link>
  // 控制台是另一个部署（可能异域），必须新开标签：否则访客会离开官网且无法回来
  return (
    <a href={props.to} target="_blank" rel="noopener noreferrer">
      {props.children}
    </a>
  )
}

/** 顶栏品牌：文字标识。旧站的 logo 资源由后端配置下发，新后端暂无该接口。 */
function Brand() {
  return (
    <Link
      to="/"
      aria-label={SITE_NAME}
      style={{
        fontSize: 18,
        fontWeight: 600,
        color: 'var(--color-text-1)',
        whiteSpace: 'nowrap',
      }}
    >
      {SITE_NAME}
    </Link>
  )
}

/** 页脚品牌区：站名 + 一句话业务范围 + 联系方式。 */
function FooterBrand() {
  return (
    <div style={{ maxWidth: 320 }}>
      <div style={{ fontSize: 16, fontWeight: 600, marginBottom: 8 }}>{SITE_NAME}</div>
      <Typography.Paragraph style={{ color: 'var(--color-text-2)', marginBottom: 16 }}>
        {SITE_DESCRIPTION}
      </Typography.Paragraph>
      <ul style={{ listStyle: 'none', margin: 0, padding: 0, fontSize: 13 }}>
        {SUPPORT_CONTACTS.map((item) => (
          <li key={item.key} style={{ display: 'flex', gap: 8, lineHeight: '22px' }}>
            <span style={{ color: 'var(--color-text-3)', minWidth: 64 }}>{item.label}</span>
            {/* 只有 QQ 群在配置了链接时才可点；没链接的值是纯文本，不做假的 a */}
            {item.key === 'qq-group' && SUPPORT_GROUP_LINK !== '' ? (
              <a href={SUPPORT_GROUP_LINK} target="_blank" rel="noopener noreferrer">
                {item.value}
              </a>
            ) : (
              <span style={{ color: 'var(--color-text-2)' }}>{item.value}</span>
            )}
          </li>
        ))}
      </ul>
    </div>
  )
}

/**
 * 布局内的响应式规则。
 *
 * 写成组件内 `<style>`，而不是引一个全站 CSS 文件：本批只允许改三个文件，
 * 且这两条规则只服务本组件。媒体查询而非 JS 读窗口宽度——后者首帧会
 * 按默认宽度渲染出双份导航再跳变。
 */
const RESPONSIVE_CSS = `
.site-nav { display: block; }
.site-nav-toggle { display: none; }
.site-footer-top { grid-template-columns: minmax(240px, 320px) minmax(0, 1fr); }
@media (max-width: 768px) {
  .site-nav { display: none; }
  .site-nav-toggle { display: inline-flex; margin-left: auto; }
  .site-header-actions { display: none; }
  .site-footer-top { grid-template-columns: 1fr; }
}
`

export function SiteLayout() {
  const location = useLocation()
  const navigate = useNavigate()
  const [drawerOpen, setDrawerOpen] = useState(false)
  const active = activeNavPath(location.pathname)

  const closeDrawer = () => {
    setDrawerOpen(false)
  }

  return (
    <Layout style={{ minHeight: '100vh', background: '#fff' }}>
      <style>{RESPONSIVE_CSS}</style>

      <Header
        style={{
          background: '#fff',
          borderBottom: '1px solid var(--color-border-2)',
          height: 56,
          padding: '0 24px',
          display: 'flex',
          alignItems: 'center',
          gap: 24,
        }}
      >
        <Brand />

        <nav className="site-nav" aria-label="主导航" style={{ flex: 1 }}>
          <Space size={20}>
            {NAV_ITEMS.map((item) => (
              <Link
                key={item.to}
                to={item.to}
                aria-current={active === item.to ? 'page' : undefined}
                style={{
                  fontSize: 14,
                  color: active === item.to ? 'var(--color-text-1)' : 'var(--color-text-2)',
                  fontWeight: active === item.to ? 500 : 400,
                }}
              >
                {item.label}
              </Link>
            ))}
          </Space>
        </nav>

        <Space size={16} className="site-header-actions">
          <a href={consoleUrl('/client/login')} style={{ fontSize: 14 }}>
            登录
          </a>
          <a href={consoleUrl('/client/register')} style={{ fontSize: 14 }}>
            免费注册
          </a>
        </Space>

        <Button
          className="site-nav-toggle"
          type="text"
          aria-label="打开菜单"
          icon={<IconMenu />}
          onClick={() => {
            setDrawerOpen(true)
          }}
        />
      </Header>

      <Content style={{ padding: '24px', maxWidth: 1120, margin: '0 auto', width: '100%' }}>
        <Outlet />
      </Content>

      <Footer
        style={{
          background: '#fff',
          borderTop: '1px solid var(--color-border-2)',
          padding: '32px 24px 20px',
        }}
      >
        <div style={{ maxWidth: 1120, margin: '0 auto' }}>
          <div
            className="site-footer-top"
            style={{ display: 'grid', gap: 32, alignItems: 'start' }}
          >
            <FooterBrand />
            <div
              style={{
                display: 'grid',
                gridTemplateColumns: 'repeat(auto-fit, minmax(140px, 1fr))',
                gap: 24,
              }}
            >
              {FOOTER_GROUPS.map((group) => (
                <div key={group.title}>
                  <div style={{ fontSize: 14, fontWeight: 600, marginBottom: 12 }}>
                    {group.title}
                  </div>
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 8, fontSize: 13 }}>
                    {group.links.map((link) => (
                      <SmartLink key={`${group.title}-${link.label}`} to={link.to}>
                        {link.label}
                      </SmartLink>
                    ))}
                  </div>
                </div>
              ))}
            </div>
          </div>

          <div
            style={{
              borderTop: '1px solid var(--color-border-2)',
              marginTop: 24,
              paddingTop: 16,
              fontSize: 12,
              color: 'var(--color-text-3)',
              display: 'flex',
              flexWrap: 'wrap',
              gap: 16,
            }}
          >
            <span>
              © {new Date().getFullYear()} {SITE_NAME}. All rights reserved.
            </span>
            {/* 备案/许可证未配置时不渲染整行：空标签比没有更让人怀疑资质 */}
            {VALUE_ADDED_LICENSE !== null ? (
              <span>增值电信业务经营许可证：{VALUE_ADDED_LICENSE}</span>
            ) : null}
            {ICP_RECORD !== null ? (
              <a href="https://beian.miit.gov.cn/" target="_blank" rel="noopener nofollow">
                ICP 备案号：{ICP_RECORD}
              </a>
            ) : null}
          </div>
        </div>
      </Footer>

      {/* 移动端菜单：抽屉内放同一份一级导航 + 登录入口，与旧站一级项平铺一致。
          旧站的二级面板依赖各栏目接口，本批不做。 */}
      <Drawer
        width={280}
        title={SITE_NAME}
        footer={null}
        visible={drawerOpen}
        onCancel={closeDrawer}
      >
        <Menu
          mode="vertical"
          selectedKeys={active === null ? [] : [active]}
          onClickMenuItem={(key) => {
            closeDrawer()
            // router 的 navigate 返回 Promise；抽屉跳转是 fire-and-forget，
            // 用 void 显式丢弃（失败由路由自身的错误边界处理）
            void navigate(key)
          }}
        >
          {NAV_ITEMS.map((item) => (
            <Menu.Item key={item.to}>{item.label}</Menu.Item>
          ))}
        </Menu>
        <div style={{ borderTop: '1px solid var(--color-border-2)', margin: '16px 0' }} />
        <Space direction="vertical" size={12} style={{ width: '100%' }}>
          <a href={consoleUrl('/client/login')}>账户登录</a>
          <a href={consoleUrl('/client/register')}>免费注册</a>
        </Space>
      </Drawer>
    </Layout>
  )
}
