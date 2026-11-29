import type { Page } from '@playwright/test';
import { expect, test } from '@playwright/test';

import type { ClientMePayload } from '../src/types/client';
import { E2E_CLIENT_TOKEN, seedClientSession } from './fixtures';

const id = '9007199254740993';
const base = '/api/v1/client';
const invoicesPath = `${base}/billing/invoices`;
const detailPath = `${invoicesPath}/${id}`;
const balancePath = `${base}/finance/balance`;
const payPath = `${detailPath}/pay/balance`;
const payPage = `/client/invoices/${id}/pay`;
const profile: ClientMePayload = {
  id: '508',
  account: 'member@example.test',
  display_name: '会员',
  email: 'member@example.test',
  phone_masked: null,
  customer_type: 'personal',
  member_level_id: null,
  verification_status: 'verified',
  verified: true,
  status: 'active',
  created_at: '2026-01-01T00:00:00Z',
};
const payButton = (page: Page) => page.getByRole('button', { name: '余额支付', exact: true });

async function setup(page: Page, balance: number | null, commitOnError = false) {
  await seedClientSession(page);
  const events: string[] = [];
  const posts: { path: string; body: string | null; headers: Record<string, string> }[] = [];
  let paid = false;
  const invoice = () => ({
    id,
    invoice_no: 'INV_BIG',
    order_id: null as string | null,
    type: 'renew',
    currency: 'CNY',
    status: paid ? 'paid' : 'unpaid',
    amount_cents: 12345,
    payable_cents: 12345,
    paid_cents: paid ? 12345 : 12000,
    refund_cents: 0,
    created_at: '2026-01-01T00:00:00Z',
    due_at: null as string | null,
    paid_at: paid ? '2026-01-02T00:00:00Z' : null,
  });
  await page.route('**/api/**', (route) => {
    const req = route.request();
    const { pathname: path, searchParams } = new URL(req.url());
    const method = req.method();
    events.push(`${method} ${path}`);
    if (method !== 'GET') posts.push({ path, body: req.postData(), headers: req.headers() });
    if (path === `${base}/auth/me` && method === 'GET') return route.fulfill({ json: profile });
    if (path === balancePath && method === 'GET' && balance !== null) {
      return route.fulfill({
        json: { currency: 'CNY', available_cents: paid ? balance - 345 : balance, frozen_cents: 0 },
      });
    }
    if (path === invoicesPath && method === 'GET') {
      expect([...searchParams.entries()].sort()).toEqual([
        ['page', '1'],
        ['page_size', '20'],
      ]);
      return route.fulfill({
        json: { data: [invoice()], meta: { page: 1, page_size: 20, total: 1, total_pages: 1 }, links: {} },
      });
    }
    if (path === detailPath && method === 'GET') return route.fulfill({ json: invoice() });
    if (path === payPath && method === 'POST') {
      if (posts.length === 1) {
        paid = commitOnError;
        return route.fulfill({
          status: 503,
          json: { status: 503, code: 'SYSTEM_UNAVAILABLE', detail: '付款响应暂不可用' },
        });
      }
      paid = true;
      return route.fulfill({ json: invoice() });
    }
    return route.fulfill({ status: 404, json: { status: 404, code: 'NOT_FOUND', detail: '暂不可用' } });
  });
  return { events, posts };
}

async function confirmPayment(page: Page) {
  await payButton(page).click();
  const confirm = page.getByRole('button', { name: '确认支付', exact: true });
  await expect(page.getByText(/本次从可用余额扣款/)).toContainText('¥3.45');
  await confirm.click();
}

test('partial payment, ambiguous rejection, then explicit retry after reload with the original key', async ({
  page,
}) => {
  const { events, posts } = await setup(page, 345);
  await page.goto('/client/invoices');
  await expect(page.getByText('INV_BIG', { exact: true })).toBeVisible();
  const view = page.getByRole('link', { name: '查看', exact: true });
  await expect(view).toHaveAttribute('href', `/client/invoices/${id}`);
  await view.click();
  await page.getByRole('link', { name: '去支付', exact: true }).click();
  await expect(page).toHaveURL(new RegExp(`${payPage}$`));
  await confirmPayment(page);
  await expect(payButton(page)).toBeEnabled();
  await expect
    .poll(() => events.slice(events.indexOf(`POST ${payPath}`) + 1))
    .toEqual(expect.arrayContaining([`GET ${detailPath}`, `GET ${balancePath}`]));
  expect(posts).toHaveLength(1);
  await page.reload();
  await confirmPayment(page);
  await expect(page.getByText('已支付', { exact: true })).toBeVisible();
  await expect(payButton(page)).toHaveCount(0);
  await expect(page.locator('dt').filter({ hasText: '可用余额' }).locator('+ dd')).toHaveText('¥0.00');
  expect(posts).toHaveLength(2);
  const key = posts[0].headers['idempotency-key'];
  expect(key).toMatch(/^[\w-]{16,128}$/);
  for (const post of posts) {
    expect(post.path).toBe(payPath);
    expect(post.body ?? '').toBe('');
    expect(post.headers.authorization).toBe(`Bearer ${E2E_CLIENT_TOKEN}`);
    expect(post.headers['idempotency-key']).toBe(key);
    expect(post.headers['x-idempotency-key']).toBeUndefined();
  }
  expect(events.some((event) => event.includes('/api/api/v1/'))).toBe(false);
});

test('a lost response after commit is resolved by GET without a second payment', async ({ page }) => {
  const { posts } = await setup(page, 345, true);
  await page.goto(payPage);
  await confirmPayment(page);
  await expect(page.getByText('已支付', { exact: true })).toBeVisible();
  await page.reload();
  await expect(page.getByText('已支付', { exact: true })).toBeVisible();
  await expect(payButton(page)).toHaveCount(0);
  expect(posts).toHaveLength(1);
});

for (const balance of [344, null]) {
  test(`balance ${balance ?? 'unavailable'} cannot authorize the outstanding 345 cents`, async ({ page }) => {
    const { posts } = await setup(page, balance);
    await page.goto(payPage);
    await expect(page.getByText(balance === null ? /账户资料或余额暂不可用/ : '可用余额不足')).toBeVisible();
    await expect(payButton(page)).toBeDisabled();
    await expect(page.getByRole('button', { name: '确认支付', exact: true })).toBeHidden();
    expect(posts).toHaveLength(0);
  });
}
