import { expect, test } from '@playwright/test'
import type { Page } from '@playwright/test'

/**
 * 官网 E2E 冒烟：首页区块 → 商品列表 → 详情 → 下单入口 → 空态。
 *
 * **公开站，不需要登录**：这里没有任何鉴权 mock 或登录前置步骤。
 *
 * mock 的字段对照 `internal/catalog/http.go` 的 `productResponse` **手写**，
 * 不是对着前端类型凭空造的：
 *
 *   id(string) / name / group_id / product_type / service_type /
 *   console_template / purchase_template_key / display_name / remark /
 *   pricing_cents(周期→整数分) / setup_fee_cents / stock / status /
 *   sort_order / auto_setup
 *
 * 注意这里**没有** `price_from_cents` / `description` / `billing_cycle`——
 * 那三个只在 OpenAPI 的 `SiteProduct` 里，当前 handler 不输出。
 * 用它们做 mock 只会测到 mock 自己。
 */

/** 后端 `formatID()`：uint64 一律序列化成**字符串**，避免 2^53 精度丢失。 */
const BIG_ID = '9007199254740993' // 2^53 + 1，用 number 会被舍成 ...992

interface ProductDTO {
  id: string
  name: string
  group_id: string | null
  product_type: string
  service_type: string | null
  console_template: string
  purchase_template_key: string | null
  display_name: string | null
  remark: string | null
  pricing_cents: Record<string, number>
  setup_fee_cents: number
  stock: number
  status: string
  sort_order: number
  auto_setup: boolean
}

function product(overrides: Partial<ProductDTO> = {}): ProductDTO {
  return {
    id: '1',
    name: '云主机',
    group_id: null,
    product_type: 'vm',
    service_type: null,
    console_template: 'default',
    purchase_template_key: null,
    display_name: null,
    remark: null,
    pricing_cents: {},
    setup_fee_cents: 0,
    stock: -1,
    status: 'on_sale',
    sort_order: 0,
    auto_setup: true,
    ...overrides,
  }
}

function pageBody(items: ProductDTO[]) {
  return {
    data: items,
    meta: { page: 1, page_size: 50, total: items.length, total_pages: 1 },
    links: { self: '/api/v1/site/products?page=1', next: null, prev: null },
  }
}

/** 三级分组节点（`groupNodeResponse`）；测试按需拼装，只填页面用到的字段。 */
function groupNode(
  id: string,
  name: string,
  children: ReturnType<typeof groupNode>[] = [],
): Record<string, unknown> {
  return {
    id,
    level: children.length > 0 ? 1 : 2,
    parent_id: null,
    code: null,
    product_type: 'cloud_server',
    name,
    slug: null,
    description: null,
    icon: null,
    banner_image: null,
    sort_order: 0,
    visible: true,
    system: false,
    children,
  }
}

/**
 * 拦截本站全部 `/api/v1/site/**` 请求并按路径分发。
 *
 * 用单个 handler 而不是「列表 + 详情」两个 glob：后者会同时命中列表与详情，
 * 靠注册顺序决定胜负，用例一改顺序就静默错位。
 */
async function mockSite(
  page: Page,
  opts: {
    products?: ProductDTO[]
    detail?: ProductDTO
    groups?: Record<string, unknown>[]
  },
): Promise<void> {
  await page.route('**/api/v1/site/**', async (route) => {
    const path = new URL(route.request().url()).pathname

    // 详情：/api/v1/site/products/{id}
    const detailMatch = /^\/api\/v1\/site\/products\/([^/]+)$/.exec(path)
    if (detailMatch) {
      const id = decodeURIComponent(detailMatch[1] ?? '')
      const found =
        opts.detail ??
        opts.products?.find((p) => p.id === id) ??
        product({ id })
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(found),
      })
      return
    }

    // 列表：/api/v1/site/products
    if (path === '/api/v1/site/products') {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(pageBody(opts.products ?? [])),
      })
      return
    }

    // 分组树：/api/v1/site/product-groups（列表页左侧树）
    if (path === '/api/v1/site/product-groups') {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ groups: opts.groups ?? [] }),
      })
      return
    }

    // 其余 site 接口本组用例不涉及：给 404 而不是放行到真实后端，
    // 避免联调环境未启动时出现「一半 mock 一半真实」的假象。
    await route.fulfill({
      status: 404,
      contentType: 'application/problem+json',
      body: JSON.stringify({ type: 'about:blank', title: '资源不存在', status: 404 }),
    })
  })
}

test('首页渲染真实区块（产品分组 / 公告）', async ({ page }) => {
  // 首页自身会请求分组树与公告；其余 site 接口仍按 404 处理，
  // 保证用例只验证首页真正用到的两个接口。
  await page.route('**/api/v1/site/product-groups', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        groups: [
          {
            id: '11',
            level: 1,
            parent_id: null,
            code: 'cloud_server',
            product_type: 'cloud_server',
            name: '云服务器',
            slug: null,
            description: null,
            icon: null,
            banner_image: null,
            sort_order: 0,
            visible: true,
            system: true,
            children: [
              {
                id: '12',
                level: 2,
                parent_id: '11',
                code: 'cn-standard',
                product_type: 'cloud_server',
                name: '国内标准型',
                slug: null,
                description: '2 核 4G 起步，适合中小站点',
                icon: null,
                banner_image: null,
                sort_order: 0,
                visible: true,
                system: false,
                children: [],
              },
            ],
          },
        ],
      }),
    })
  })

  await page.route('**/api/v1/site/articles**', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        data: [
          {
            id: BIG_ID,
            kind: 'notice',
            category_id: null,
            category_name: null,
            title: '香港节点维护公告',
            slug: 'hk-maintenance',
            summary: '维护窗口内不影响已开通实例。',
            cover_image: null,
            is_pinned: true,
            is_recommended: false,
            sort_order: 0,
            view_count: 0,
            publish_at: '2026-11-01T00:00:00Z',
            created_at: null,
            updated_at: null,
          },
        ],
        meta: { page: 1, page_size: 8, total: 1, total_pages: 1 },
        links: { self: '/api/v1/site/articles?kind=notice', next: null, prev: null },
      }),
    })
  })

  await page.goto('/')

  // 首页不再重定向：Hero 在原地渲染
  await expect(page).toHaveURL(/\/$/)
  await expect(page.getByRole('heading', { name: '官网焕新 · 云上新体验' })).toBeVisible()

  // 产品分组来自真实契约（product_type 决定 tab 名，children 是卡片）
  await expect(page.getByRole('tab', { name: '云服务器' })).toBeVisible()
  await expect(page.getByText('国内标准型')).toBeVisible()

  // 公告取 kind=notice，置顶条目作为焦点
  await expect(page.getByText('香港节点维护公告')).toBeVisible()
  await expect(page.getByText('2026-11-01')).toBeVisible()

  // 3D 地球未迁移：静态占位在，且明确标注
  await expect(page.getByText('3D 效果未迁移')).toBeVisible()
})

test('商品列表：真实字段渲染（库存不限 / 金额整数分 / id 是字符串）', async ({ page }) => {
  await mockSite(page, {
    products: [
      product({
        id: BIG_ID,
        name: '云主机-标准型',
        display_name: '标准型云主机',
        remark: '2 核 4G，适合中小站点',
        pricing_cents: { month: 19900, year: 199000 },
        stock: -1,
      }),
      product({
        id: '2',
        name: '轻量应用服务器',
        pricing_cents: { month: 9900 },
        stock: 0,
      }),
    ],
  })

  await page.goto('/products')

  // 展示名优先于内部 name；remark 作为描述
  await expect(page.getByText('标准型云主机')).toBeVisible()
  await expect(page.getByText('2 核 4G，适合中小站点')).toBeVisible()

  // 19900 分 → ¥199.00；199000 分 → ¥1,990.00（千分位）
  await expect(page.getByText('¥199.00')).toBeVisible()
  await expect(page.getByText('¥1,990.00')).toBeVisible()
  // 9900 分 → ¥99.00（不能被写成 ¥9.90 或 ¥9900）
  await expect(page.getByText('¥99.00')).toBeVisible()

  // stock=-1 必须显示「不限」，不能把 -1 透给访客
  await expect(page.getByText('库存：不限')).toBeVisible()
  await expect(page.getByText(/^-1$/)).toHaveCount(0)
  // stock=0 是售罄，不是「0」
  await expect(page.getByText('库存：售罄')).toBeVisible()

  // id 必须是字符串：2^53+1 原样出现在链接里。
  // 若类型写成 number，这里会变成 9007199254740992。
  await expect(page.getByRole('link', { name: '标准型云主机' })).toHaveAttribute(
    'href',
    `/products/${BIG_ID}`,
  )
})

test('商品列表：左侧分组树过滤右侧商品', async ({ page }) => {
  await mockSite(page, {
    groups: [
      groupNode('11', '云服务器', [
        groupNode('12', '国内标准型'),
        groupNode('13', '香港节点'),
      ]),
      groupNode('21', '独立服务器'),
    ],
    products: [
      product({ id: '101', name: '国内-2核4G', group_id: '12', pricing_cents: { month: 19900 } }),
      product({ id: '102', name: '香港-4核8G', group_id: '13', pricing_cents: { month: 39900 } }),
      product({ id: '201', name: '独立-高防', group_id: '21', pricing_cents: { month: 99900 } }),
    ],
  })

  await page.goto('/products')

  // 默认「全部产品」：三个都在
  await expect(page.getByText('国内-2核4G')).toBeVisible()
  await expect(page.getByText('香港-4核8G')).toBeVisible()
  await expect(page.getByText('独立-高防')).toBeVisible()

  // 选中二级分组：只剩该分组商品，地址记下分组（刷新后可恢复）
  await page.getByText('国内标准型').click()
  await expect(page.getByText('国内-2核4G')).toBeVisible()
  await expect(page.getByText('香港-4核8G')).toHaveCount(0)
  await expect(page.getByText('独立-高防')).toHaveCount(0)
  await expect(page).toHaveURL(/\?group=12$/)

  // 选一级分组：包含全部后代分组（12 与 13 都在 11 下）
  await page.getByText('云服务器').click()
  await expect(page.getByText('国内-2核4G')).toBeVisible()
  await expect(page.getByText('香港-4核8G')).toBeVisible()
  await expect(page.getByText('独立-高防')).toHaveCount(0)
})

test('商品列表：分组下无商品时给出分类空态', async ({ page }) => {
  await mockSite(page, {
    groups: [groupNode('31', '空分组')],
    products: [],
  })

  await page.goto('/products?group=31')

  await expect(page.getByText('该分类下暂无在售产品')).toBeVisible()
})

test('商品详情页可打开', async ({ page }) => {
  const detail = product({
    id: BIG_ID,
    name: '云主机-标准型',
    display_name: '标准型云主机',
    remark: '适合中小站点',
    product_type: 'vm',
    pricing_cents: { month: 19900, year: 199000 },
    stock: -1,
  })
  await mockSite(page, { products: [detail], detail })

  await page.goto(`/products/${BIG_ID}`)

  await expect(page.getByText('标准型云主机')).toBeVisible()
  // 起售价取自 pricing_cents 的首档（月付）
  await expect(page.getByText('¥199.00').first()).toBeVisible()
  await expect(page.getByText('¥1,990.00')).toBeVisible()
  // stock=-1 可售：不是「暂时售罄」，购买入口可用。
  // Arco 的 Button 带 href 时渲染成 <a>，所以要按 link 角色定位。
  await expect(page.getByText('暂时售罄')).toHaveCount(0)
  await expect(page.getByRole('link', { name: '立即购买' })).toBeVisible()
  await expect(page.getByRole('link', { name: '← 返回产品列表' })).toBeVisible()
})

test('商品详情：立即购买进入站内结算入口', async ({ page }) => {
  const detail = product({
    id: '7',
    name: '云主机-标准型',
    display_name: '标准型云主机',
    pricing_cents: { month: 19900 },
    stock: -1,
  })
  await mockSite(page, { products: [detail], detail })

  await page.goto('/products/7')
  await page.getByRole('link', { name: '立即购买' }).click()

  await expect(page).toHaveURL(/\/checkout\/7$/)
})

test('商品详情：库存为 0 时购买按钮禁用而不是隐藏', async ({ page }) => {
  const detail = product({
    id: '8',
    name: '售罄机型',
    pricing_cents: { month: 19900 },
    stock: 0,
  })
  await mockSite(page, { products: [detail], detail })

  await page.goto('/products/8')

  await expect(page.getByText('暂时无法购买')).toBeVisible()
  await expect(page.getByRole('link', { name: '立即购买' })).toHaveCount(0)
  // 售罄原因写清楚，访客不会以为是链接失效
  await expect(page.getByText('该产品当前无库存，补货后可下单。')).toBeVisible()
})

test('下单入口页可达', async ({ page }) => {
  await mockSite(page, {
    products: [
      product({ id: '7', name: '云主机-标准型', display_name: '标准型云主机', stock: -1 }),
    ],
  })

  await page.goto('/checkout')

  await expect(page.getByRole('heading', { name: '选择商品' })).toBeVisible()
  await expect(page.getByText('标准型云主机')).toBeVisible()
  // 每个商品都能进到「选周期与配置」那一步
  await expect(page.getByRole('link', { name: /选择周期与配置/ })).toHaveAttribute(
    'href',
    '/checkout/7',
  )
})

test('空数据展示空态，不白屏', async ({ page }) => {
  await mockSite(page, { products: [] })

  await page.goto('/products')

  await expect(page.getByText('暂无产品')).toBeVisible()
  // 布局仍在（顶栏 + 页脚），说明是空态而不是整页崩掉。
  // 断言导航本身：产品页没有自渲染标题，用旧文案「产品服务」会永远找不到元素。
  await expect(page.getByRole('navigation', { name: '主导航' })).toBeVisible()
})

/**
 * 短信产品页：静态数据渲染（新后端尚无短信货架接口）。
 *
 * **不 mock**：页面本身不发任何请求，用例要验证的正是「没有后端也能渲染」。
 * 金额断言用整数分格式化的结果（¥19.00 / 两份 ¥38.00），
 * 顺带守住「金额只做整数运算」这条硬约束。
 */
test('短信产品页：静态货架与合计按整数分展示', async ({ page }) => {
  await page.goto('/products/sms')

  // 地址栏是静态段，不能被 `products/:id` 抢走
  await expect(page).toHaveURL(/\/products\/sms$/)

  // 页面主题（h1 视觉隐藏，仍在无障碍树里）
  await expect(
    page.getByRole('heading', { name: '短信服务 - 资源包选购与计价', level: 1 }),
  ).toHaveCount(1)

  // 货架与规格：价格来自 price_cents 的格式化结果
  await expect(page.getByRole('button', { name: '1000 条 / 30 天' })).toBeVisible()
  await expect(page.getByText('¥19.00 / 份')).toBeVisible()

  // 份数步进：两份 → 合计翻倍（整数分 × 份数，不经过浮点）
  await page.getByRole('button', { name: '增加一份' }).click()
  await expect(page.getByText('¥38.00')).toBeVisible()
  await expect(page.getByText('2 份 · 2,000 条')).toBeVisible()

  // 计费说明来自旧站文案，不是占位
  await expect(page.getByRole('heading', { name: '计费与限制', level: 2 })).toBeVisible()

  // 购买动作是真实的控制台登录跳转，不是死链
  await expect(page.getByRole('link', { name: '登录后购买' })).toHaveAttribute(
    'href',
    '/client/login?redirect=%2Fclient%2Fsms',
  )
})

/**
 * SEO 落地页：5 条路径与文案。
 *
 * 落地页是纯静态文案（不请求接口），所以**不 mock** —— 用例本身就验证
 * 「没有后端也能渲染」，mock 反而会把这一点掩盖掉。
 *
 * 旧站路径形如 `/<slug>`（`data/seoLandingMeta.js` 的 `path`），
 * 新站逐条对齐；这里逐条断言，防止将来有人把 5 条合并成一条 `:slug` 通配。
 */
const SEO_LANDING_CASES = [
  {
    path: '/cloud-server',
    heading: '稳定易用的云服务器',
    question: '云服务器适合哪些业务？',
  },
  {
    path: '/hong-kong-server',
    heading: '面向亚太业务的香港服务器',
    question: '香港服务器适合什么业务？',
  },
  {
    path: '/us-server',
    heading: '适合海外部署的美国服务器',
    question: '美国服务器适合国内业务吗？',
  },
  {
    path: '/high-defense-server',
    heading: '面向防护需求的高防服务器',
    question: '高防服务器和普通云服务器有什么区别？',
  },
  {
    path: '/cloud-pc',
    heading: '灵活可用的云电脑',
    question: '云电脑适合哪些人使用？',
  },
] as const

for (const item of SEO_LANDING_CASES) {
  test(`SEO 落地页：${item.path} 渲染文案与 JSON-LD`, async ({ page }) => {
    await page.goto(item.path)

    // 地址栏路径与旧站一致（没有前缀、没有被通配路由吃掉）
    await expect(page).toHaveURL(new RegExp(`${item.path}$`))

    // 主标题（每页唯一的 h1）与 FAQ（正文真实来自该页自己的文案）
    await expect(page.getByRole('heading', { name: item.heading, level: 1 })).toBeVisible()
    await expect(page.getByText(item.question)).toBeVisible()

    // 页面级结构化数据：Organization / WebSite / WebPage / BreadcrumbList
    const pageLd = await page.locator('#seo-landing-structured-data').textContent()
    expect(pageLd).not.toBeNull()
    const pageData: unknown = JSON.parse(pageLd ?? '[]')
    expect(Array.isArray(pageData)).toBe(true)
    const types = (Array.isArray(pageData) ? pageData : [])
      .map((node: unknown) =>
        typeof node === 'object' && node !== null && '@type' in node
          ? String((node as { '@type': unknown })['@type'])
          : '',
      )
      .filter((type) => type !== '')
    expect(types).toEqual(['Organization', 'WebSite', 'WebPage', 'BreadcrumbList'])

    // FAQ 富结果的 JSON-LD（旧站同样注入）
    const faqLd = await page.locator('#seo-landing-faq-structured-data').textContent()
    expect(faqLd).not.toBeNull()
    const faqData: unknown = JSON.parse(faqLd ?? '{}')
    expect(faqData).toMatchObject({ '@type': 'FAQPage' })

    // canonical 指向该页自身
    await expect(page.locator('link[rel="canonical"]')).toHaveAttribute(
      'href',
      new RegExp(`${item.path}$`),
    )
    // 标题直接取文案里的完整标题（已含品牌名，不再重复拼接）
    expect(await page.title()).toContain('创欧云')
  })
}

test('SEO 落地页：场景切换只换内容不换地址', async ({ page }) => {
  await page.goto('/cloud-server')

  // 默认选中第一个场景
  const firstTab = page.getByRole('button', { name: '企业官网与营销站' })
  const secondTab = page.getByRole('button', { name: '开发测试环境' })
  await expect(firstTab).toHaveAttribute('aria-pressed', 'true')

  await secondTab.click()
  await expect(secondTab).toHaveAttribute('aria-pressed', 'true')
  await expect(firstTab).toHaveAttribute('aria-pressed', 'false')
  // 内容区跟着切（同一块面板，不是标签页）
  await expect(page.getByRole('heading', { name: '开发测试环境', level: 3 })).toBeVisible()
  await expect(page).toHaveURL(/\/cloud-server$/)
})

test('SEO 落地页：站内跳转后清理 JSON-LD 与 canonical，未收录路径仍回落首页', async ({ page }) => {
  await page.goto('/cloud-server')
  await expect(page.locator('#seo-landing-structured-data')).toHaveCount(1)
  await expect(page.locator('link[rel="canonical"]')).toHaveCount(1)

  // 用**站内跳转**（点主导航）而不是 page.goto：后者是整页重载，
  // 卸载清理根本没机会执行，测不到 effect cleanup。
  await page.getByRole('navigation', { name: '主导航' }).getByRole('link', { name: '产品' }).click()
  await expect(page).toHaveURL(/\/products$/)

  // 上一页的 JSON-LD / canonical 必须被移除，否则产品页会带着落地页的
  // 结构化数据，canonical 也会把产品页声明成落地页的副本。
  await expect(page.locator('#seo-landing-structured-data')).toHaveCount(0)
  await expect(page.locator('#seo-landing-faq-structured-data')).toHaveCount(0)
  await expect(page.locator('link[rel="canonical"]')).toHaveCount(0)
  await expect(page.locator('meta[name="keywords"]')).toHaveCount(0)

  // 5 条之外的路径不被落地页吞掉，按通配回首页
  await page.goto('/not-a-real-landing')
  await expect(page).toHaveURL(/\/$/)
})
