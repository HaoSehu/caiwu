import type { Page } from '@playwright/test';
import { expect, test } from '@playwright/test';

import type { ClientMePayload } from '../src/types/client';

const account = 'member@example.test';
const password = 'testOnlyPassword';
const token = 'member_test_token';
const id = '9007199254740993';
const profile: ClientMePayload = {
  id,
  account,
  display_name: 'Go Member',
  email: account,

  phone_masked: null,
  customer_type: 'personal',
  member_level_id: null,

  verification_status: 'verified',
  verified: true,
  status: 'active',

  created_at: '2025-01-01T00:00:00Z',
};

async function login(
  page: Page,
  options: { rejectLogin?: boolean; balance?: number | null; failProfile?: boolean } = {},
) {
  const calls: { path: string; method: string; auth?: string; payload: unknown }[] = [];
  await page.route('**/api/**', async (route) => {
    const req = route.request();
    const path = new URL(req.url()).pathname;
    calls.push({ path, method: req.method(), auth: req.headers().authorization, payload: req.postDataJSON() });
    if (path === '/api/v1/client/auth/login') {
      return options.rejectLogin
        ? route.fulfill({
            status: 401,
            json: { status: 401, code: 'AUTH_INVALID_CREDENTIALS', detail: '账号或密码错误' },
          })
        : route.fulfill({ json: { access_token: token, token_type: 'Bearer', expires_in: 3600 } });
    }
    if (path === '/api/v1/client/auth/me') {
      return options.failProfile
        ? route.fulfill({ status: 503, json: { status: 503, code: 'SYSTEM_UNAVAILABLE', detail: '资料暂时无法读取' } })
        : route.fulfill({ json: profile });
    }
    if (path === '/api/v1/client/finance/balance' && options.balance !== null) {
      return route.fulfill({ json: { currency: 'CNY', available_cents: options.balance ?? 12345, frozen_cents: 0 } });
    }
    return route.fulfill({ status: 404, json: { status: 404, code: 'NOT_FOUND', detail: '资源不存在' } });
  });
  await page.goto('/client/login?redirect=%2Fclient%2Fprofile');
  await page.locator('#login-account input').fill(account);
  await page.locator('#login-password input').fill(password);
  await page.getByRole('button', { name: '登录', exact: true }).click();
  return calls;
}

const balanceField = (page: Page) =>
  page.locator('.profile-form .t-form__item').filter({ hasText: '账户余额' }).locator('input');

test('password login loads the Go profile and finance balance with the new bearer', async ({ page }) => {
  const calls = await login(page);
  await expect(page).toHaveURL(/\/client\/profile$/);
  await expect(page.locator('.profile-id-row input')).toHaveValue(id);
  await expect(balanceField(page)).toHaveValue(/123\.45$/);
  expect(calls.filter((c) => c.path.endsWith('/auth/login'))).toEqual([
    { path: '/api/v1/client/auth/login', method: 'POST', auth: undefined, payload: { account, password } },
  ]);
  for (const path of ['/api/v1/client/auth/me', '/api/v1/client/finance/balance']) {
    const reads = calls.filter((c) => c.path === path);
    expect(reads.length).toBeGreaterThan(0);
    expect(reads.every((c) => c.method === 'GET' && c.auth === `Bearer ${token}`)).toBe(true);
  }
  expect(calls.some((c) => c.path.startsWith('/api/api/v1/'))).toBe(false);
});

test('rejected credentials stay on the login form without protected reads', async ({ page }) => {
  const calls = await login(page, { rejectLogin: true });
  await expect(page.getByText('账号或密码错误').first()).toBeVisible();
  await expect(page).toHaveURL(/\/client\/login\?/);
  expect(calls.some((c) => /\/(?:auth\/me|finance\/balance)$/.test(c.path))).toBe(false);
});

test('a missing finance account is not zero; a real zero is displayed after refresh', async ({ page }) => {
  const options: { balance: number | null } = { balance: null };
  await login(page, options);
  await expect(page).toHaveURL(/\/client\/profile$/);
  await expect(page.locator('.profile-id-row input')).toHaveValue(id);
  await expect(balanceField(page)).toHaveValue(/[-—暂未不可]/);
  options.balance = 0;
  await page.reload();
  await expect(balanceField(page)).toHaveValue(/0\.00$/);
});

test('a transient profile failure does not require entering credentials again', async ({ page }) => {
  const options = { failProfile: true };
  const calls = await login(page, options);
  await expect.poll(() => calls.some((c) => c.path.endsWith('/auth/me'))).toBe(true);
  await expect(page.getByText(/资料.*(失败|稍后|暂|未|不可)/).first()).toBeVisible();
  options.failProfile = false;
  await page.goto('/client/profile');
  await expect(page.locator('.profile-id-row input')).toHaveValue(id);
  expect(calls.filter((c) => c.path.endsWith('/auth/login'))).toHaveLength(1);
});
