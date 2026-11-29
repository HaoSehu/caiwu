import { envelope, expect, mockAuthenticatedSession, test } from './fixtures';

/**
 * 财务账单列表的列口径：
 * - 优惠 / 优惠券两列已从列表移除（折扣信息只在账单详情查看）；
 * - 新增「计费周期」列：billing_cycle 是下单时按商品定价周期写入的英文键，
 *   前端翻成 一个月 / 三个月 / 半年 / 一年 / 按量，不允许把英文键原样漏出。
 */

const INVOICES_RESPONSE = {
  list: [
    {
      id: 1,
      invoice_no: 'E2E202610230001',
      user: { nickname: '测试用户', email: 'e2e@example.com' },
      product_full_path: '云服务器 / 标准型',
      type: 'new',
      type_label: '新购',
      amount: '99.00',
      billing_cycle: 'annually',
      paid_amount: '99.00',
      status: 1,
      created_at: '2026-10-23 10:00:00',
      paid_at: '2026-10-23 10:01:00',
      finished_at: '2026-10-23 10:01:00',
    },
  ],
  total: 1,
  page: 1,
  page_size: 20,
};

test('账单列表：展示计费周期，不再展示优惠/优惠券列', async ({ page }) => {
  await mockAuthenticatedSession(page);
  await page.route('**/api/v1/admin/invoices*', (route) => {
    return route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(envelope(INVOICES_RESPONSE)),
    });
  });

  await page.goto('/admin/finance/invoices', { waitUntil: 'domcontentloaded' });

  await expect(page.getByText('E2E202610230001')).toBeVisible();

  // 计费周期：billing_cycle=annually → 一年
  // 注意：「类型」与「计费周期」已合并为一列双行堆叠（省 96px 宽），表头文本同时保留两个词，
  // 但单元格不再以「一年」为整格文本，故改为按行定位后在该行内找文本。
  await expect(page.getByRole('columnheader', { name: '计费周期' })).toBeVisible();
  const invoiceRow = page.getByRole('row').filter({ hasText: 'E2E202610230001' });
  await expect(invoiceRow.getByText('一年')).toBeVisible();

  // 优惠 / 优惠券列已移除
  await expect(page.getByRole('columnheader', { name: '优惠', exact: true })).toHaveCount(0);
  await expect(page.getByRole('columnheader', { name: '优惠券', exact: true })).toHaveCount(0);

  // 创建时间 / 结束时间：已支付账单的结束时间即支付完成时间。
  // 两者同样合并为一列双行堆叠，故断言改为行内文本。
  await expect(page.getByRole('columnheader', { name: '创建时间' })).toBeVisible();
  await expect(page.getByRole('columnheader', { name: '结束时间' })).toBeVisible();
  await expect(invoiceRow.getByText('2026-10-23 10:01:00')).toBeVisible();
});
