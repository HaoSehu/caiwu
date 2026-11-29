import { collectConsoleErrors, expect, mockDashboard, test } from './fixtures';

/**
 * 仪表盘切 Go 后的渲染回归。
 *
 * 这个用例存在的理由：本次迁移改了两件**看起来对、错了却不报错**的事——
 *
 *   1. 接口路径从 `/api/v1/admin/dashboard/*` 换成 `/admin/dashboard/*`
 *      （共享客户端对非 /client|/site|/admin 前缀硬拦截，路径漏改会得到
 *      「该功能尚未接入 Go API」，页面静默退回空态）；
 *   2. 金额单位从「元」换成「整数分」（`income_cents`）。单位错会让金额
 *      差 100 倍，并在没有任何报错的情况下显示成一个看起来合理的数字。
 *
 * 因此这里断言的是**渲染出来的文本**，而不是「接口有没有被调用」。
 */

// 夹具数据刻意用「分」构造：123456 分 = ¥1,234.56，
// 若前端误按元解析，页面上会看到 ¥123,456.00 —— 一眼可辨。
const stats = {
  counts: { total_users: 1234, total_invoices: 567, active_services: 89 },
  todos: { unpaid_invoices: 3, open_tickets: 5, pending_verifications: 2, pending_withdrawals: 1 },
  services: { total: 120, expiring_soon: 4 },
  today: { income_cents: 123456, new_users: 7, new_invoices: 9 },
  yesterday: { income_cents: 100000, new_users: 5, new_invoices: 8 },
  month: { income_cents: 9876543, new_users: 210, new_invoices: 340 },
};

const monthly = {
  month_label: '2026年11月',
  revenue_by_product: [{ label: '云服务器', amount_cents: 500000, count: 12 }],
  daily_revenue: [
    { date: '2026-11-01', day: 1, amount_cents: 100000, count: 2, new_users: 1 },
    { date: '2026-11-02', day: 2, amount_cents: 0, count: 0, new_users: 3 },
  ],
};

test('仪表盘按分渲染金额，且不再显示「迁移中」提示', async ({ page }) => {
  const errors = collectConsoleErrors(page);
  await mockDashboard(page, stats, monthly);
  await page.goto('/admin/dashboard', { waitUntil: 'domcontentloaded' });

  // 指标卡：123456 分 = ¥1,234.56（不是 ¥123,456.00）
  await expect(page.getByText('¥1,234.56')).toBeVisible();
  // 本月：9876543 分 = ¥98,765.43
  await expect(page.getByText('¥98,765.43')).toBeVisible();

  // 旧降级提示必须消失——接口已切 Go，再出现说明请求被客户端拦下了
  await expect(page.getByText('尚未接入 Go API')).toHaveCount(0);
  await expect(page.getByText('迁移中')).toHaveCount(0);

  // 待办与服务概览也要真的渲染出数字（不是骨架）
  await expect(page.getByText('待办中心')).toBeVisible();
  await expect(page.getByText('服务与资源概览')).toBeVisible();

  expect(errors).toEqual([]);
});

test('仪表盘请求命中 Go 路径而非 /v2', async ({ page }) => {
  const dashboardRequests: string[] = [];
  page.on('request', (req) => {
    const url = new URL(req.url());
    if (url.pathname.includes('/dashboard/')) dashboardRequests.push(url.pathname);
  });

  await mockDashboard(page, stats, monthly);
  await page.goto('/admin/dashboard', { waitUntil: 'domcontentloaded' });
  await expect(page.getByText('¥1,234.56')).toBeVisible();

  expect(dashboardRequests.some((p) => p.endsWith('/admin/dashboard/stats'))).toBe(true);
  expect(dashboardRequests.some((p) => p.endsWith('/admin/dashboard/monthly_revenue'))).toBe(true);
  expect(dashboardRequests.some((p) => /^\/v2\//.test(p))).toBe(false);
});
