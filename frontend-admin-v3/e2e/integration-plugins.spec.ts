import type { Page } from '@playwright/test';

/* eslint-disable no-template-curly-in-string -- 短信模板占位符是业务原文，不是 JS 模板表达式 */
import { collectConsoleErrors, envelope, expect, mockAuthenticatedSession, test } from './fixtures';

/**
 * 集成插件页 · 短信预置模板只读展示。
 *
 * 背景：MC云短信改为 API 正文直发后，模板不再提交服务商审核；
 * 管理端只保留「预置短信模板」只读清单，不能再出现提交/审核入口。
 */
const SMS_PLUGIN = {
  id: 7,
  domain: 'sms',
  slug: 'stay33',
  key: 'stay33',
  name: 'MC云短信',
  version: '2.0.0',
  entry_class: 'Caiwu\\Plugins\\Sms\\Stay33\\Stay33Plugin',
  is_installed: true,
  is_enabled: true,
  installed_at: '2026-11-07 10:00:00',
};

const PRESETS = [
  {
    code: 'code',
    title: '验证码',
    content: '您的验证码为${code}。以上验证码5分钟内有效。',
    remark: '验证码',
    variables: ['code'],
  },
  {
    code: 'order_pay',
    title: '订单支付通知',
    content: '您的订单：${order_id} 支付成功，金额：${order_amount} 元！',
    remark: '支付成功通知',
    variables: ['order_id', 'order_amount'],
  },
];

async function mockApis(page: Page) {
  await page.route('**/v2/admin/integration-plugins**', async (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname;

    if (path.endsWith('/schema')) {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(envelope({ plugin_id: 7, domain: 'sms', slug: 'stay33', schema: [] })),
      });

      return;
    }

    if (path.endsWith('/tasks')) {
      const payload = request.postDataJSON() as { type?: string } | null;
      const result = payload?.type === 'sms_template_presets' ? { defaults: PRESETS } : {};

      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(
          envelope({
            id: 7,
            status: 'completed',
            message: '预置模板已加载',
            detail: { type: payload?.type || '', result },
          }),
        ),
      });

      return;
    }

    if (/\/integration-plugins\/7$/.test(path)) {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify(envelope({ plugin: SMS_PLUGIN })),
      });

      return;
    }

    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify(envelope({ list: [SMS_PLUGIN], total: 1, page: 1, page_size: 50 })),
    });
  });
}

test('短信插件预置模板：只读展示，不再出现提交审核入口', async ({ page }) => {
  const errors = collectConsoleErrors(page);
  await mockAuthenticatedSession(page);
  await mockApis(page);

  await page.goto('/admin/integration-plugins/sms', { waitUntil: 'domcontentloaded' });
  const card = page.locator('.plugin-card').filter({ hasText: 'MC云短信' });
  await card.getByRole('button', { name: '管理', exact: true }).click();

  await expect(page.getByText('预置短信模板')).toBeVisible();
  await expect(page.getByText('只读查看插件内置模板')).toBeVisible();

  await page.getByRole('button', { name: '加载预置模板' }).click();

  await expect(page.getByText('共 2 条预置模板')).toBeVisible();
  await expect(page.getByText('您的验证码为${code}。以上验证码5分钟内有效。')).toBeVisible();
  await expect(page.getByText('变量：order_id、order_amount')).toBeVisible();

  // 提审入口必须彻底移除
  await expect(page.getByRole('button', { name: '提交选中模板' })).toHaveCount(0);
  await expect(page.getByText('提交短信模板')).toHaveCount(0);
  await expect(page.getByText('刷新已提交列表')).toHaveCount(0);

  expect(errors).toEqual([]);
});
