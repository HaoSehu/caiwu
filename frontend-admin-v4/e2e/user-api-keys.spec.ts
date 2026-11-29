import type { Page } from '@playwright/test';

import { collectConsoleErrors, envelope, expect, mockAuthenticatedSession, test } from './fixtures';

/**
 * 管理端用户详情 · API 密钥标签。
 *
 * 只验证前端：标签页可达、只读列表渲染（掩码，无明文）、禁用/删除需二次确认、空态文案。
 * 密钥签发与验签由后端 Feature 测试覆盖，这里不伪造真实链路。
 * 管理端不提供创建入口——密钥明文只能由用户本人在控制台创建时保存一次。
 */

const JSON_HEADERS = { status: 200, contentType: 'application/json' };

const USER_DETAIL_RESPONSE = {
  user: {
    id: 1,
    email: 'e2e@example.com',
    phone: '13800000000',
    nickname: '测试用户',
    company: '',
    qq: '',
    status: 1,
    is_verified: 1,
    balance: '100.00',
    credit_limit: '0.00',
    created_at: '2026-10-01 09:00:00',
    last_login_at: null as string | null,
    admin_note: '',
  },
  stats: {},
  referral: {},
};

const API_KEYS_RESPONSE = {
  list: [
    {
      id: 11,
      user_id: 1,
      name: '对账脚本',
      api_id: 'AKIDabcdefgh12345678',
      secret_hint: 'Kd1x',
      scopes: ['service:read', 'billing:read'],
      allowed_ips: '203.0.113.0/24',
      rate_limit_per_minute: 60,
      expires_at: null as string | null,
      last_used_at: '2026-11-11 10:20:30' as string | null,
      last_used_ip: '203.0.113.10',
      disabled_at: null as string | null,
      created_at: '2026-11-10 09:00:00',
    },
    {
      id: 12,
      user_id: 1,
      name: '旧运维脚本',
      api_id: 'AKIDzzzzzzzz87654321',
      secret_hint: 'Qr7m',
      scopes: ['service:read', 'service:operate'],
      allowed_ips: null,
      rate_limit_per_minute: 120,
      expires_at: null as string | null,
      last_used_at: null as string | null,
      last_used_ip: '',
      disabled_at: '2026-11-11 08:00:00' as string | null,
      created_at: '2026-11-09 09:00:00',
    },
  ],
  total: 2,
  page: 1,
  page_size: 20,
};

// 末尾通配：请求层会给 GET 追加 `?_t=` 防缓存参数
const USER_DETAIL_PATH = '**/api/v1/admin/users/1*';
const API_KEYS_PATH = '**/api/v1/admin/users/1/api-keys*';
const EMPTY_OPTIONS = envelope({ list: [] as Record<string, unknown>[] });

async function mockUserDetailPage(page: Page, apiKeys: unknown = API_KEYS_RESPONSE) {
  await mockAuthenticatedSession(page);
  await page.route(USER_DETAIL_PATH, (route) => route.fulfill(jsonResponse(envelope(USER_DETAIL_RESPONSE))));
  await page.route('**/api/v1/admin/member-levels*', (route) => route.fulfill(jsonResponse(EMPTY_OPTIONS)));
  await page.route('**/api/v1/admin/promotion-ambassadors*', (route) => route.fulfill(jsonResponse(EMPTY_OPTIONS)));
  await page.route('**/api/v1/admin/coupon-product-groups**', (route) => route.fulfill(jsonResponse(EMPTY_OPTIONS)));
  await page.route(API_KEYS_PATH, (route) => route.fulfill(jsonResponse(envelope(apiKeys))));
}

function jsonResponse(body: unknown) {
  return { ...JSON_HEADERS, body: JSON.stringify(body) };
}

test('API 密钥标签：只渲染掩码与 API ID，不出现明文', async ({ page }) => {
  const errors = collectConsoleErrors(page);
  await mockUserDetailPage(page);

  await page.goto('/admin/users/1?tab=apiKeys', { waitUntil: 'domcontentloaded' });

  // TDesign 的 tab 头不是 ARIA role=tab，按精确文本定位（类名随版本变化，不写死）
  await expect(page.getByText('API 密钥', { exact: true }).first()).toBeVisible();
  await expect(page.getByText('对账脚本')).toBeVisible();
  await expect(page.getByText('AKIDabcdefgh12345678')).toBeVisible();
  await expect(page.getByText('••••Kd1x')).toBeVisible();
  await expect(page.getByLabel('用户 API 密钥列表').getByText('已禁用')).toBeVisible();
  await expect(page.locator('body')).not.toContainText('sk_live_');

  expect(errors, `控制台不应有 JS 异常：\n${errors.join('\n')}`).toEqual([]);
});

test('API 密钥标签：空态文案明确，且不提供创建入口', async ({ page }) => {
  await mockUserDetailPage(page, { list: [] as Record<string, unknown>[], total: 0, page: 1, page_size: 20 });

  await page.goto('/admin/users/1?tab=apiKeys', { waitUntil: 'domcontentloaded' });

  await expect(page.getByText('该用户尚未创建 API 密钥')).toBeVisible();
  await expect(page.getByRole('button', { name: /创建.*密钥/ })).toHaveCount(0);
});

test('API 密钥标签：禁用需二次确认，取消不发请求', async ({ page }) => {
  await mockUserDetailPage(page);

  let disableCalls = 0;
  await page.route('**/api/v1/admin/users/1/api-keys/11/disablings', (route) => {
    disableCalls += 1;
    return route.fulfill(jsonResponse(envelope({ ...API_KEYS_RESPONSE.list[0], disabled_at: '2026-11-11 12:00:00' })));
  });

  await page.goto('/admin/users/1?tab=apiKeys', { waitUntil: 'domcontentloaded' });

  const rowDisable = page.getByLabel('用户 API 密钥列表').getByRole('button', { name: '禁用', exact: true });
  await rowDisable.click();
  const confirmDialog = page.locator('.arco-modal').filter({ hasText: '确定禁用' });
  await expect(confirmDialog).toBeVisible();

  await confirmDialog.getByRole('button', { name: '取消' }).click();
  await expect(confirmDialog).toBeHidden();
  expect(disableCalls).toBe(0);

  await rowDisable.click();
  await confirmDialog.getByRole('button', { name: '禁用', exact: true }).click();
  await expect.poll(() => disableCalls).toBe(1);
});
