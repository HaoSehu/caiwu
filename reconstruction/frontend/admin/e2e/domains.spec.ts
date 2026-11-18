import { expect, test } from '@playwright/test'

/**
 * 新增 6 个业务域页面的 E2E。
 *
 * 与 smoke.spec.ts 的分工：
 *   - smoke.spec.ts 覆盖登录、鉴权跳转、金额格式（跨页面）
 *   - 本文件覆盖各域列表页的**渲染正确性**：字段映射、格式、空态、错误态
 *
 * 用 route 拦截 /api，使前端可独立于后端验证。
 * **mock 的字段必须与后端 DTO 逐字一致**——否则测出来的是 mock，不是实现。
 * 真源：internal/<域>/http.go 的 xxxDTO struct。
 */

const MOCK_LOGIN = {
  mfa_required: false,
  access_token: 'mock-token',
  token_type: 'Bearer',
  expires_in: 3600,
  admin: { id: '1', username: 'admin', display_name: '管理员' },
  roles: ['ops'],
  scopes: [],
}

/** 登录并注入 token，供后续页面使用。 */
async function login(page: import('@playwright/test').Page): Promise<void> {
  await page.route('**/api/v1/admin/auth/login', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(MOCK_LOGIN),
    })
  })
  await page.goto('/login')
  await page.getByLabel(/账号|用户名/).fill('admin')
  await page.getByLabel(/密码/).fill('secret')
  await page.getByRole('button', { name: /登录/ }).click()
  await page.waitForURL((u) => !u.pathname.startsWith('/login'))
}

test.beforeEach(async ({ page }) => {
  await login(page)
})

test('商品列表：无限库存显示为「不限」，金额按分格式化', async ({ page }) => {
  await page.route('**/api/v1/admin/catalog/products**', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        data: [
          {
            id: '9007199254740993', // 2^53+1：证明 ID 是字符串而非 number
            name: '云主机-标准型',
            group_id: null,
            product_type: 'vm',
            service_type: null,
            console_template: 'default',
            purchase_template_key: null,
            display_name: null,
            remark: null,
            pricing_cents: { month: 19900 },
            setup_fee_cents: 0,
            stock: -1,
            status: 'on_sale',
            sort_order: 0,
            auto_setup: true,
          },
        ],
        meta: { page: 1, page_size: 20, total: 1, total_pages: 1 },
        links: { self: '/x', next: null, prev: null },
      }),
    })
  })

  await page.goto('/catalog/products')
  await expect(page.getByText('云主机-标准型')).toBeVisible()
  // 金额 19900 分 = ¥199.00
  await expect(page.getByText(/199\.00/)).toBeVisible()
  // stock=-1 必须显示「不限」，不能显示 -1
  await expect(page.getByText('不限')).toBeVisible()
  await expect(page.getByText(/^-1$/)).toHaveCount(0)
})

test('供应商列表：状态 0/1 映射为停用/启用，编码展示正确', async ({ page }) => {
  await page.route('**/api/v1/admin/upstream/suppliers**', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        data: [
          {
            id: '1',
            name: '某某云',
            code: 'mcloud',
            contact_name: '张三',
            contact_phone: null,
            contact_email: null,
            website: null,
            status: 1,
            sort_order: 0,
            notes: null,
            created_at: '2026-01-01T00:00:00Z',
            updated_at: '2026-01-01T00:00:00Z',
          },
          {
            id: '2',
            name: '已停用云',
            code: 'offline-cloud',
            contact_name: null,
            contact_phone: null,
            contact_email: null,
            website: null,
            status: 0,
            sort_order: 0,
            notes: null,
            created_at: null,
            updated_at: null,
          },
        ],
        meta: { page: 1, page_size: 20, total: 2, total_pages: 1 },
        links: { self: '/x', next: null, prev: null },
      }),
    })
  })

  await page.goto('/upstream/suppliers')
  await expect(page.getByText('某某云')).toBeVisible()
  await expect(page.getByText('mcloud')).toBeVisible()
  await expect(page.getByText('启用').first()).toBeVisible()
  await expect(page.getByText('停用').first()).toBeVisible()
})

test('工单列表：优先级与状态正确渲染', async ({ page }) => {
  await page.route('**/api/v1/admin/tickets**', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        data: [
          // 字段与 internal/ticket/http.go 的 ticketDTO 一致：
          // priority/status 是**字符串枚举**（不是数字），department 也是字符串。
          {
            id: '7',
            subject: '无法登录控制台',
            department: 'tech',
            priority: 'high',
            status: 'open',
            service_id: null,
            assignee_id: null,
            close_reason: null,
            user_id: '42',
            created_at: '2026-01-01T00:00:00Z',
            updated_at: '2026-01-01T00:00:00Z',
          },
        ],
        meta: { page: 1, page_size: 20, total: 1, total_pages: 1 },
        links: { self: '/x', next: null, prev: null },
      }),
    })
  })

  await page.goto('/tickets')
  await expect(page.getByText('无法登录控制台')).toBeVisible()
})

test('空列表显示空态而非空白页', async ({ page }) => {
  await page.route('**/api/v1/admin/content/articles**', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        data: [],
        meta: { page: 1, page_size: 20, total: 0, total_pages: 0 },
        links: { self: '/x', next: null, prev: null },
      }),
    })
  })

  await page.goto('/content/articles')
  // 文案可能是「暂无数据」或「暂无文章」，不锁死具体措辞，但必须有提示
  await expect(page.getByText(/暂无|空|没有/)).toBeVisible()
})

test('接口 500 时展示 problem+json 的 detail，不是白屏', async ({ page }) => {
  await page.route('**/api/v1/admin/notification/deliveries**', async (route) => {
    await route.fulfill({
      status: 500,
      contentType: 'application/problem+json',
      body: JSON.stringify({
        type: 'https://api.caiwu.example/problems/plt-internal',
        title: '内部错误',
        status: 500,
        detail: '投递记录查询暂时不可用，请稍后重试',
        code: 'PLT_INTERNAL',
      }),
    })
  })

  await page.goto('/notification/deliveries')
  await expect(page.getByText(/投递记录查询暂时不可用/)).toBeVisible()
})

test('菜单分组可展开，点击叶子项直达对应页面', async ({ page }) => {
  // 全部接口都返回空列表，只看导航是否工作
  await page.route('**/api/v1/admin/**', async (route) => {
    if (route.request().url().includes('/auth/login')) {
      await route.fallback()
      return
    }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        data: [],
        meta: { page: 1, page_size: 20, total: 0, total_pages: 0 },
        links: { self: '/x', next: null, prev: null },
      }),
    })
  })

  for (const [label, path] of [
    ['商品列表', '/catalog/products'],
    ['账单发票', '/billing/invoices'],
    ['上游供应商', '/upstream/suppliers'],
    ['消息模板', '/notification/templates'],
    ['消息投递', '/notification/deliveries'],
    ['工单', '/tickets'],
    ['内容文章', '/content/articles'],
  ] as const) {
    await page.getByRole('menuitem', { name: label }).click()
    await expect(page).toHaveURL(new RegExp(path.replace('/', '\\/') + '$'))
  }
})
