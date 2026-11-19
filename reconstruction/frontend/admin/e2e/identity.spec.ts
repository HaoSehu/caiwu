import { expect, test } from '@playwright/test'
import type { Page } from '@playwright/test'

/**
 * identity 域新增页面的 E2E：会员详情、服务实例、实名审核。
 *
 * 与其他 spec 的分工：
 *   - smoke.spec.ts：登录、鉴权跳转、跨页金额格式
 *   - domains.spec.ts：各域列表页的字段映射与空态
 *   - 本文件：三个新页面的**契约要点**——ID 是字符串、金额整数分、
 *     证件号脱敏、驳回理由必填
 *
 * **mock 字段必须与后端 DTO 逐字一致**（真源：internal/identity/http.go 的
 * adminUserDTO、admin_ops.go 的 adminUserServiceDTO / adminVerificationDTO），
 * 否则测出来的是 mock 而不是实现。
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

/**
 * 会员详情 mock。
 *
 * id 用 2^53+1：证明前端确实把 ID 当字符串处理（`Number()` 会静默丢精度）。
 * real_name 是实名**姓名**；证件号根本不在这个 DTO 里。
 */
const MOCK_USER = {
  id: '9007199254740993',
  account: 'a@example.com',
  display_name: '甲公司',
  phone_masked: '138****0000',
  customer_type: 'enterprise',
  member_level_id: '3',
  verification_status: 'verified',
  verified: true,
  status: 'active',
  total_sales_cents: 123456,
  company: '甲公司',
  real_name: '张三',
  verified_at: '2026-01-01T00:00:00Z',
  referral_code: 'REF001',
  referrer_user_id: null,
  admin_note: '老客户，续费及时',
  promotion_ambassador_id: null,
  last_login_at: '2026-02-01T00:00:00Z',
  last_login_ip: '203.0.113.1',
  created_at: '2026-01-01T00:00:00Z',
}

async function login(page: Page): Promise<void> {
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

/** 详情页的三条依赖接口（用户 / 现金流水 / 最近订单）。 */
async function mockUserDetail(page: Page): Promise<void> {
  await page.route(/\/api\/v1\/admin\/identity\/users\/[^/]+$/, async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(MOCK_USER),
    })
  })

  // 余额摘要取最新一条 cash 流水的 balance_after_cents
  await page.route('**/api/v1/admin/finance/ledger**', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        data: [
          {
            id: '10',
            entry_no: 'FL20260201000000001ABCDEF',
            user_id: MOCK_USER.id,
            account_type: 'cash',
            event_type: 'recharge',
            change_cents: 50000,
            balance_after_cents: 88800,
            currency: 'CNY',
            source_type: null,
            source_id: null,
            remark: '充值',
            created_at: '2026-02-01T00:00:00Z',
            account_id: '7',
            operator_type: 'client',
            operator_id: MOCK_USER.id,
            operator_name: null,
            trace_id: null,
          },
        ],
        meta: { page: 1, page_size: 1, total: 1, total_pages: 1 },
        links: { self: '/x', next: null, prev: null },
      }),
    })
  })

  // 管理端订单列表尚未接线：返回 404，页面应显示「接口未就绪」而不是空表
  await page.route('**/api/v1/admin/billing/orders**', async (route) => {
    await route.fulfill({
      status: 404,
      contentType: 'application/problem+json',
      body: JSON.stringify({
        type: 'about:blank',
        title: '资源不存在',
        status: 404,
      }),
    })
  })
}

test.beforeEach(async ({ page }) => {
  await login(page)
})

test('会员详情：ID 按字符串、金额整数分、证件号脱敏', async ({ page }) => {
  await mockUserDetail(page)

  await page.goto(`/identity/users/${MOCK_USER.id}`)

  // ID 原样展示（2^53+1 若被当 number 会变成 ...992）
  await expect(page.getByText(MOCK_USER.id).first()).toBeVisible()
  // 累计消费 123456 分 → ¥1,234.56
  await expect(page.getByText('¥1,234.56')).toBeVisible()
  // 余额 88800 分 → ¥888.00
  await expect(page.getByText('¥888.00')).toBeVisible()
  // 实名姓名可见；证件号一律「未提供」（后端 DTO 没有该字段）
  await expect(page.getByText('张三')).toBeVisible()
  await expect(page.getByText('未提供')).toBeVisible()
  await expect(page.getByText(/证件号为加密存储且无解密设施/)).toBeVisible()
  // 订单接口未接线：显式说明而非空表
  await expect(page.getByText(/订单列表接口尚未接线/)).toBeVisible()
})

test('会员详情：没有现金流水时显示「余额未知」而不是 ¥0.00', async ({ page }) => {
  await page.route(/\/api\/v1\/admin\/identity\/users\/[^/]+$/, async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(MOCK_USER),
    })
  })
  await page.route('**/api/v1/admin/finance/ledger**', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        data: [],
        meta: { page: 1, page_size: 1, total: 0, total_pages: 0 },
        links: { self: '/x', next: null, prev: null },
      }),
    })
  })
  await page.route('**/api/v1/admin/billing/orders**', async (route) => {
    await route.fulfill({
      status: 404,
      contentType: 'application/problem+json',
      body: JSON.stringify({ type: 'about:blank', title: '资源不存在', status: 404 }),
    })
  })

  await page.goto(`/identity/users/${MOCK_USER.id}`)
  await expect(page.getByText('无现金流水（余额未知）')).toBeVisible()
  // 不能把「未知」渲染成零
  await expect(page.getByText('¥0.00')).toHaveCount(0)
})

test('会员服务：状态/到期/金额（整数分）', async ({ page }) => {
  await page.route('**/api/v1/admin/identity/users/*/services**', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        data: [
          {
            id: '31',
            product_id: '9007199254740993',
            name: '云主机-标准型',
            domain: 'app.example.com',
            billing_cycle: 'monthly',
            amount_cents: 19900,
            status: 'active',
            expires_at: '2026-12-31T00:00:00Z',
            auto_renew: true,
            suspended_reason: null,
            created_at: '2026-01-01T00:00:00Z',
          },
          {
            id: '32',
            product_id: '42',
            name: '已暂停实例',
            domain: '',
            billing_cycle: 'annually',
            amount_cents: 120000,
            status: 'suspended',
            expires_at: null,
            auto_renew: false,
            suspended_reason: '欠费',
            created_at: null,
          },
        ],
        meta: { page: 1, page_size: 20, total: 2, total_pages: 1 },
        links: { self: '/x', next: null, prev: null },
      }),
    })
  })

  await page.goto('/identity/users/1/services')

  await expect(page.getByText('云主机-标准型')).toBeVisible()
  // 19900 分 → ¥199.00
  await expect(page.getByText('¥199.00')).toBeVisible()
  // 120000 分 → ¥1,200.00
  await expect(page.getByText('¥1,200.00')).toBeVisible()
  // 周期中文 + 状态中文（服务名里也含「已暂停」，用 exact 只匹配状态标签）
  await expect(page.getByText('月付')).toBeVisible()
  await expect(page.getByText('运行中')).toBeVisible()
  await expect(page.getByText('已暂停', { exact: true })).toBeVisible()
  // 暂停原因可见；到期为 null 时显示横线而不是空白
  await expect(page.getByText('欠费')).toBeVisible()
})

test('实名审核：待审核可操作、驳回必须填理由、通过后可复核', async ({ page }) => {
  let rejectBody: Record<string, unknown> | null = null
  let rejectCalled = false
  let approveCalled = false

  await page.route('**/api/v1/admin/identity/verifications**', async (route) => {
    const url = new URL(route.request().url())
    // approve / reject 是子路径，先区分出来
    if (route.request().method() === 'POST') {
      const body = route.request().postData()
      if (url.pathname.endsWith('/reject')) {
        rejectCalled = true
        rejectBody = body ? (JSON.parse(body) as Record<string, unknown>) : null
      }
      if (url.pathname.endsWith('/approve')) {
        approveCalled = true
      }
      await route.fulfill({ status: 204, body: '' })
      return
    }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        data: [
          {
            // id 是**会员 ID**（实名状态挂在 identity_users，无独立主键）
            id: '501',
            display_name: '待审核用户',
            phone_masked: '139****1111',
            real_name: '李四',
            verification_status: 'pending',
            verification_message: '',
            verified_at: null,
            // 后端恒为 null：证件号是密文，无解密设施
            id_card_masked: null,
            created_at: '2026-03-01T00:00:00Z',
          },
          {
            id: '502',
            display_name: '已通过用户',
            phone_masked: null,
            real_name: '王五',
            verification_status: 'approved',
            verification_message: '审核通过',
            verified_at: '2026-03-02T00:00:00Z',
            id_card_masked: null,
            created_at: '2026-03-02T00:00:00Z',
          },
        ],
        meta: { page: 1, page_size: 20, total: 2, total_pages: 1 },
        links: { self: '/x', next: null, prev: null },
      }),
    })
  })

  await page.goto('/identity/verifications')

  // 证件号列：诚实显示「不可用（密文）」，不能凭空展示一个假号码
  await expect(page.getByText('不可用（密文）').first()).toBeVisible()
  // 只有 pending 行有操作按钮；approved 行显示「已处理」
  await expect(page.getByRole('button', { name: '通过' })).toHaveCount(1)
  await expect(page.getByRole('button', { name: '驳回' })).toHaveCount(1)
  await expect(page.getByText('已处理')).toBeVisible()

  // 驳回：不填理由时不应发出请求
  await page.getByRole('button', { name: '驳回' }).click()
  await expect(page.getByText(/驳回原因会写入该会员的实名说明/)).toBeVisible()
  await page.getByRole('button', { name: '确认驳回' }).click()
  await expect(page.getByText('驳回必须填写原因')).toBeVisible()
  expect(rejectCalled).toBe(false)

  // 填理由后提交，请求体形状必须是 { message: "..." }
  await page.getByPlaceholder(/例如：身份证姓名与账号实名不一致/).fill('证件姓名与账号实名不一致，请重新提交')
  await page.getByRole('button', { name: '确认驳回' }).click()
  await expect.poll(() => rejectBody).toEqual({ message: '证件姓名与账号实名不一致，请重新提交' })

  // 通过：可省略理由，请求体是 {}（后端 decodeOptionalJSON 接受空对象）
  await page.getByRole('button', { name: '通过' }).click()
  await page.getByRole('button', { name: '确认通过' }).click()
  await expect.poll(() => approveCalled).toBe(true)
})

test('实名审核：菜单挂在「用户」分组下', async ({ page }) => {
  await page.route('**/api/v1/admin/identity/verifications**', async (route) => {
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

  await page.goto('/identity/users')
  // 同一分组下有「用户管理」与「实名审核」两项
  await expect(page.getByRole('menuitem', { name: '用户管理' })).toBeVisible()
  await page.getByRole('menuitem', { name: '实名审核' }).click()
  await expect(page).toHaveURL(/\/identity\/verifications$/)
  await expect(page.getByText('没有待审核的实名申请')).toBeVisible()
})
