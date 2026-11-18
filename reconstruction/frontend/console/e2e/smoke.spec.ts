import { expect, test } from '@playwright/test'
import type { Page } from '@playwright/test'

/**
 * 关键路径 E2E：登录 → 账户首页余额 → 服务列表空态。
 *
 * 用 `page.route` 拦截 `/api/v1/client/*`，使前端可独立于后端验证。
 *
 * **所有 mock 字段都照后端 DTO 手写**（不是猜的）：
 *   - 登录响应：`internal/identity/http.go:894` 的 `tokenResponse`
 *     （只有 access_token / token_type / expires_in，**没有** permissions）
 *   - 余额：`internal/finance/http.go:475` 的 `balanceDTO`
 *   - 流水：`internal/finance/http.go:495` 的 `ledgerEntryDTO`
 *   - 资料：`internal/identity/http.go:959` 的 `clientProfileDTO`
 *   - 服务：`internal/catalog/http.go:395` 的 `serviceResponse`
 *
 * 金额一律整数分：前端 `formatCents` 负责加千分位与两位小数。
 */

/** 登录成功响应（`tokenResponse`）：client 登录不下发权限码。 */
const MOCK_LOGIN = {
  access_token: 'mock-token',
  token_type: 'Bearer',
  expires_in: 3600,
}

/** 余额（`balanceDTO`）：123456 分 = ¥1,234.56；500 分 = ¥5.00。 */
const MOCK_BALANCE = {
  currency: 'CNY',
  available_cents: 123456,
  frozen_cents: 500,
}

/** 空流水页（`httpx.NewPage` 信封：data + meta + links）。 */
const MOCK_EMPTY_LEDGER = {
  data: [],
  meta: { page: 1, page_size: 5, total: 0, total_pages: 0 },
  links: { self: '/api/v1/client/finance/ledger?page=1', next: null, prev: null },
}

/** 当前用户资料（`clientProfileDTO`，字段与后端逐字对齐）。 */
const MOCK_PROFILE = {
  id: '1',
  account: '13800000000',
  display_name: '测试用户',
  email: null,
  phone_masked: '138****0000',
  customer_type: 'personal',
  member_level_id: null,
  verification_status: 'none',
  verified: false,
  status: 'active',
  created_at: '2026-01-01T00:00:00Z',
}

/** 空服务列表（client 页大小 15）。 */
const MOCK_EMPTY_SERVICES = {
  data: [],
  meta: { page: 1, page_size: 15, total: 0, total_pages: 0 },
  links: { self: '/api/v1/client/services?page=1', next: null, prev: null },
}

/** 分组概览：`{ data: [...] }`，无分页信封。 */
const MOCK_EMPTY_OVERVIEW = { data: [] }

/** sessionStorage 键与形状（与 `shared/auth/useAuth.ts` 一致）。 */
const SESSION_KEY = 'caiwu.console.session'

/**
 * 预置登录态。
 *
 * 直接写 store 的持久化格式，而不是走登录表单：登录响应**不含权限码**，
 * 而 `/services` 等路由在 `Can` 守卫后按权限码渲染；用会话预置模拟
 * 「权限码已由其他途径下发」的已登录状态，避免测试绕过业务逻辑去点击。
 */
async function seedSession(page: Page, perms: readonly string[]): Promise<void> {
  await page.addInitScript(
    (payload: { key: string; value: string }) => {
      sessionStorage.setItem(payload.key, payload.value)
    },
    {
      key: SESSION_KEY,
      value: JSON.stringify({
        token: 'mock-token',
        exp: Date.now() + 3600_000,
        perms,
      }),
    },
  )
}

test.beforeEach(async ({ page }) => {
  await page.route('**/api/v1/client/auth/login', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(MOCK_LOGIN),
    })
  })

  await page.route('**/api/v1/client/finance/balance**', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(MOCK_BALANCE),
    })
  })

  await page.route('**/api/v1/client/finance/ledger**', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(MOCK_EMPTY_LEDGER),
    })
  })

  await page.route('**/api/v1/client/auth/me', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(MOCK_PROFILE),
    })
  })

  // overview 必须先于列表注册：Playwright 的 handler 后注册先匹配，
  // 但两者路径不同（列表是 /client/services，overview 是 /client/services/overview），
  // 这里仍显式把更具体的路径放后面，避免将来加通配时误伤。
  await page.route('**/api/v1/client/services**', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(MOCK_EMPTY_SERVICES),
    })
  })

  await page.route('**/api/v1/client/services/overview**', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(MOCK_EMPTY_OVERVIEW),
    })
  })
})

test('未登录访问受保护页会跳转登录', async ({ page }) => {
  await page.goto('/account')
  await expect(page).toHaveURL(/\/login/)
  await expect(page.getByText('用户中心')).toBeVisible()
})

test('登录成功进入账户首页', async ({ page }) => {
  await page.goto('/login')
  await page.getByPlaceholder('手机号 / 邮箱 / 用户名').fill('13800000000')
  await page.getByPlaceholder('密码').fill('secret')
  await page.getByRole('button', { name: '登录' }).click()

  await expect(page).toHaveURL(/\/account$/)
  await expect(page.getByText('可用余额')).toBeVisible()
})

test('登录失败展示 problem+json 的 detail', async ({ page }) => {
  // 必须先移除 beforeEach 的成功 handler，否则先注册的 200 会先 fulfill。
  await page.unroute('**/api/v1/client/auth/login')
  await page.route('**/api/v1/client/auth/login', async (route) => {
    await route.fulfill({
      status: 401,
      contentType: 'application/problem+json',
      body: JSON.stringify({
        // 字段与 errs.WriteProblem 一致（type 由 code 生成，title 取 code 表）
        type: 'https://api.caiwu.example/problems/idn-unauthenticated',
        title: '未认证',
        status: 401,
        detail: '账号或口令错误',
        instance: '/api/v1/client/auth/login',
        code: 'IDN_UNAUTHENTICATED',
        request_id: 'req-e2e-1',
      }),
    })
  })

  await page.goto('/login')
  await page.getByPlaceholder('手机号 / 邮箱 / 用户名').fill('13800000000')
  await page.getByPlaceholder('密码').fill('wrong')
  await page.getByRole('button', { name: '登录' }).click()

  // 应展示 detail（更具体），不是 title。
  await expect(page.getByText('账号或口令错误')).toBeVisible({ timeout: 10_000 })
  // 未登录成功，仍停在登录页
  await expect(page).toHaveURL(/\/login/)
})

test('账户页把整数分格式化为金额', async ({ page }) => {
  await seedSession(page, [])

  await page.goto('/account')

  await expect(page.getByText('可用余额')).toBeVisible()
  // 123456 分 → ¥1,234.56（千分位 + 两位小数）
  await expect(page.getByText('¥1,234.56').first()).toBeVisible()
  // 500 分 → ¥5.00（补足两位小数）
  await expect(page.getByText('¥5.00', { exact: true })).toBeVisible()
  // 空流水不白屏，明确显示空态
  await expect(page.getByText(/暂无流水记录/)).toBeVisible()
})

test('服务列表空数据展示空态而不白屏', async ({ page }) => {
  await seedSession(page, ['serviceconsole.service.view'])

  await page.goto('/services')

  await expect(page.getByRole('heading', { name: '我的服务' })).toBeVisible()
  await expect(page.getByText('还没有已开通的服务。')).toBeVisible()
})
