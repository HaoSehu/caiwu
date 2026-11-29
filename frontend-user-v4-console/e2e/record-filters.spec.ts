import type { Page } from '@playwright/test';

import { envelope, expect, mockAuthenticatedSession, test } from './fixtures';

// 筛选「清空」语义：t-select 的 clearable 清空后值是 undefined 而不是空串
// （node_modules/tdesign-vue-next/es/select/select.mjs:596-607 的 onClear 走 setInnerValue(void 0)）。
// 若 hasActiveFilters 只判 `!== ''`，用户点掉状态筛选后空态仍会说「未找到匹配结果」，
// 并给出一个「清除筛选条件」按钮——筛选早已清空，这个按钮点了什么也不会发生。

const EMPTY_PAGE = { list: [] as Record<string, unknown>[], total: 0, page: 1, page_size: 20 };

async function mockEmptyOrders(page: Page) {
  await page.route('**/api/v1/client/billing/orders*', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(envelope(EMPTY_PAGE)),
    });
  });
}

test('订单列表：清空状态筛选后空态回到「暂无订单记录」，不再谎报命中筛选', async ({ page }) => {
  await mockAuthenticatedSession(page);
  await mockEmptyOrders(page);

  await page.goto('/client/orders', { waitUntil: 'domcontentloaded' });

  // 初始无筛选：空态文案是业务空态
  await expect(page.getByText('暂无订单记录')).toBeVisible();

  // 选中一个状态 → 变成「命中筛选但 0 条」
  const statusSelect = page.locator('.record-toolbar .t-select').first();
  await statusSelect.click();
  await page.getByText('待支付', { exact: true }).last().click();
  await expect(page.getByText('未找到匹配结果')).toBeVisible();

  // 点清空图标：值是 undefined（不是空串），空态必须回到业务空态
  await statusSelect.hover();
  await statusSelect.locator('.t-input__suffix-clear').click();

  await expect(page.getByText('暂无订单记录')).toBeVisible();
  await expect(page.getByText('未找到匹配结果')).toHaveCount(0);
  await expect(page.getByRole('button', { name: '清除筛选条件' })).toHaveCount(0);
});

// 快捷标签与显式日期区间的双向一致：
// - URL 只带 start_date/end_date 时，标签要按区间反查回写，不能默认点亮「全部」；
// - 自定义区间没有对应标签时，四个标签都不选中。
const fmtYmd = (date: Date) =>
  `${date.getFullYear()}-${String(date.getMonth() + 1).padStart(2, '0')}-${String(date.getDate()).padStart(2, '0')}`;

async function mockEmptyInvoices(page: Page) {
  await page.route('**/api/v1/client/billing/invoices*', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(envelope(EMPTY_PAGE)),
    });
  });
}

test('账单列表：仅带日期区间的 URL 会反查高亮对应快捷标签', async ({ page }) => {
  await mockAuthenticatedSession(page);
  await mockEmptyInvoices(page);

  const end = new Date();
  const start = new Date();
  start.setDate(end.getDate() - 6);
  await page.goto(`/client/invoices?start_date=${fmtYmd(start)}&end_date=${fmtYmd(end)}`, {
    waitUntil: 'domcontentloaded',
  });

  await expect(page.getByRole('button', { name: '最近7天' })).toHaveAttribute('aria-pressed', 'true');
  await expect(page.getByRole('button', { name: '全部', exact: true })).toHaveAttribute('aria-pressed', 'false');
});

test('账单列表：自定义日期区间时四个快捷标签都不选中', async ({ page }) => {
  await mockAuthenticatedSession(page);
  await mockEmptyInvoices(page);

  await page.goto('/client/invoices?start_date=2026-01-01&end_date=2026-01-15', {
    waitUntil: 'domcontentloaded',
  });

  for (const label of ['全部', '最近7天', '本月', '待支付']) {
    await expect(page.getByRole('button', { name: label, exact: true })).toHaveAttribute('aria-pressed', 'false');
  }
});
