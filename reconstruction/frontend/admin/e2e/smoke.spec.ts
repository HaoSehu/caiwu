import { expect, test } from '@playwright/test'

/**
 * 关键路径 E2E：登录 → 用户列表 → 资金流水。
 *
 * 用 route 拦截 /api，使前端可独立于后端验证。
 * 接口就绪后去掉 mock 即可跑真实联调（`E2E_MOCK=0`）。
 */

/** 与 internal/identity/http.go 的 adminLoginResponse 逐字一致（少字段即测试失真）。 */
const MOCK_LOGIN = {
  mfa_required: false,
  access_token: 'mock-token',
  token_type: 'Bearer',
  /** 秒，不是绝对时刻 */
  expires_in: 3600,
  admin: { id: '1', username: 'admin', display_name: '管理员' },
  roles: ['ops'],
  /** 权限码并集；字段名是 scopes，不是 permissions */
  scopes: ['identity.user.list', 'finance.ledger.view'],
}

/**
 * 登录请求体断言用：后端 `adminLoginRequest` 只认 username/password，
 * 且 DecodeJSON 开了 DisallowUnknownFields——多一个 `account` 就会 422。
 */
let lastLoginBody: Record<string, unknown> | null = null

test.beforeEach(async ({ page }) => {
  lastLoginBody = null
  await page.route('**/api/v1/admin/auth/login', async (route) => {
    // 记录真实发出的请求体：mock 响应再真实，若请求体形状不对，
    // 联调时后端会 422，而测试仍然全绿——这正是本文件要防的失真。
    const raw = route.request().postData()
    lastLoginBody = raw ? (JSON.parse(raw) as Record<string, unknown>) : null
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(MOCK_LOGIN),
    })
  })

  await page.route('**/api/v1/admin/identity/users**', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        data: [
          // 字段与 internal/identity/http.go 的 adminUserDTO 一致：
          // id/user_id 是字符串，展示名是 display_name，没有 email。
          // 详情专用字段（real_name / verified_at / referral_* / admin_note 等）
          // 在 Go 侧没有 omitempty，列表行也会以零值发出，这里一并列出——
          // 漏掉它们会让前端守卫把响应判成非法形状。
          {
            id: '1',
            account: 'a@example.com',
            display_name: '甲',
            phone_masked: '138****0000',
            customer_type: 'personal',
            member_level_id: null,
            verification_status: 'verified',
            verified: true,
            status: 'active',
            total_sales_cents: 123456,
            company: '',
            real_name: '张三',
            verified_at: '2026-01-01T00:00:00Z',
            referral_code: null,
            referrer_user_id: null,
            admin_note: null,
            promotion_ambassador_id: null,
            last_login_at: '2026-01-01T00:00:00Z',
            last_login_ip: '203.0.113.1',
            created_at: '2026-01-01T00:00:00Z',
          },
          {
            id: '2',
            account: 'b@example.com',
            display_name: '乙',
            phone_masked: null,
            customer_type: 'company',
            member_level_id: null,
            verification_status: 'none',
            verified: false,
            status: 'disabled',
            total_sales_cents: 0,
            company: '乙公司',
            real_name: '',
            verified_at: null,
            referral_code: null,
            referrer_user_id: null,
            admin_note: null,
            promotion_ambassador_id: null,
            last_login_at: null,
            last_login_ip: null,
            created_at: '2026-01-02T00:00:00Z',
          },
        ],
        meta: { page: 1, page_size: 20, total: 2, total_pages: 1 },
        links: { self: '/api/v1/admin/identity/users?page=1', next: null, prev: null },
      }),
    })
  })

  // 金额用整数分：123456 分 = ¥1,234.56；-500 = -¥5.00
  // 字段与 internal/finance/http.go 的 adminLedgerEntryDTO 一致（嵌入的
  // ledgerEntryDTO 会展平）：id/user_id 是字符串，另有 account_type/currency。
  await page.route('**/api/v1/admin/finance/ledger**', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        data: [
          {
            id: '1',
            entry_no: 'FL20260101000000001ABCDEF',
            user_id: '1',
            account_type: 'balance',
            event_type: 'recharge',
            change_cents: 123456,
            balance_after_cents: 123456,
            currency: 'CNY',
            source_type: null,
            source_id: null,
            remark: '充值',
            created_at: '2026-01-01T00:00:00Z',
            account_id: '10',
            operator_type: 'client',
            operator_id: '1',
            operator_name: null,
            trace_id: null,
          },
          {
            id: '2',
            entry_no: 'FL20260101000000002ABCDEF',
            user_id: '1',
            account_type: 'balance',
            event_type: 'consumption',
            change_cents: -500,
            balance_after_cents: 122956,
            currency: 'CNY',
            source_type: null,
            source_id: null,
            remark: '消费',
            created_at: '2026-01-02T00:00:00Z',
            account_id: '10',
            operator_type: 'client',
            operator_id: '1',
            operator_name: null,
            trace_id: null,
          },
        ],
        meta: { page: 1, page_size: 20, total: 2, total_pages: 1 },
        links: { self: '/api/v1/admin/finance/ledger?page=1', next: null, prev: null },
      }),
    })
  })
})

test('未登录访问受保护页会跳转登录', async ({ page }) => {
  await page.goto('/identity/users')
  await expect(page).toHaveURL(/\/login/)
  await expect(page.getByText('财务管理后台')).toBeVisible()
})

test('登录后进入用户列表', async ({ page }) => {
  await page.goto('/login')
  await page.getByPlaceholder('管理员账号').fill('admin')
  await page.getByPlaceholder('密码').fill('secret')
  await page.getByRole('button', { name: '登录' }).click()

  // 请求体必须与后端 adminLoginRequest 一致：字段名是 username，
  // 且不能夹带 account（DisallowUnknownFields → 422）。
  // 用 poll 而不是立即断言：route handler 在测试进程里异步执行，
  // 点击返回时请求体未必已经记录（先等 URL 切换同样能保证，但 poll 更直接）。
  await expect.poll(() => lastLoginBody).toEqual({ username: 'admin', password: 'secret' })

  await expect(page).toHaveURL(/\/identity\/users/)
  await expect(page.getByText('a@example.com')).toBeVisible()
  await expect(page.getByText('已禁用')).toBeVisible()
})

test('资金流水按整数分正确格式化', async ({ page }) => {
  await page.goto('/login')
  await page.getByPlaceholder('管理员账号').fill('admin')
  await page.getByPlaceholder('密码').fill('secret')
  await page.getByRole('button', { name: '登录' }).click()

  await page.getByRole('menuitem', { name: '资金流水' }).click()

  // 123456 分 → ¥1,234.56（千分位 + 两位小数）
  // 注意：该值会同时出现在「变动额」与「变动后余额」两列，用 first() 避免 strict 冲突
  await expect(page.getByText('¥1,234.56').first()).toBeVisible()
  // -500 分 → -¥5.00（负数带符号）
  await expect(page.getByText('-¥5.00')).toBeVisible()
  // 变动后余额 122956 分 → ¥1,229.56
  await expect(page.getByText('¥1,229.56')).toBeVisible()
})

test('登录失败展示 problem+json 的 detail', async ({ page }) => {
  // 必须先移除 beforeEach 里注册的成功 handler，否则两个 handler 都会执行，
  // 先注册的那个（返回 200）会先 fulfill，本测试的 401 永远不生效。
  await page.unroute('**/api/v1/admin/auth/login')
  await page.route('**/api/v1/admin/auth/login', async (route) => {
    await route.fulfill({
      status: 401,
      contentType: 'application/problem+json',
      body: JSON.stringify({
        type: 'https://caiwu.example/problems/invalid-credentials',
        title: '登录失败',
        status: 401,
        detail: '账号或密码不正确',
        code: 'IDN_UNAUTHENTICATED',
      }),
    })
  })

  await page.goto('/login')
  await page.getByPlaceholder('管理员账号').fill('admin')
  await page.getByPlaceholder('密码').fill('wrong')
  await page.getByRole('button', { name: '登录' }).click()

  // 应展示 detail（更具体），不是 title。
  // Message 是挂到 body 的瞬时提示，用 alert 角色定位更稳。
  await expect(page.getByText('账号或密码不正确')).toBeVisible({ timeout: 10_000 })
})
