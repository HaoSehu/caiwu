import { envelope, expect, mockAuthenticatedSession, test } from './fixtures';

/**
 * 控制台 API 密钥页（/client/account/api-keys）与接入文档页（/client/api-docs）。
 *
 * 全部接口由 route mock 承接，不依赖本地后端与真实密钥。
 * 重点覆盖三件不能回归的事：
 * 1. 明文 API Key 只在创建后弹窗出现一次，未勾选确认不允许关闭；
 * 2. 列表只展示掩码（•••• + 末 4 位），任何位置都不出现明文；
 * 3. 禁用/删除必须二次确认，取消不得发请求。
 */

function jsonOk(data: unknown) {
  return { status: 200, contentType: 'application/json', body: JSON.stringify(envelope(data)) };
}

const KEY_ACTIVE = {
  id: 11,
  name: '对账脚本',
  api_id: 'AKIDabcdefgh12345678',
  secret_hint: 'Kd1x',
  scopes: ['service:read', 'network:read', 'billing:read', 'key:read'],
  allowed_ips: null as string | null,
  rate_limit_per_minute: 60,
  expires_at: null as string | null,
  last_used_at: '2026-11-11 10:20:30',
  last_used_ip: '203.0.113.10',
  disabled_at: null as string | null,
  created_at: '2026-11-10 09:00:00',
};

const KEY_DISABLED = {
  ...KEY_ACTIVE,
  id: 12,
  name: '旧运维脚本',
  api_id: 'AKIDzzzzzzzz87654321',
  secret_hint: 'Qr7m',
  last_used_at: null as string | null,
  last_used_ip: '',
  disabled_at: '2026-11-11 08:00:00',
};

const CREATED_SECRET = 'sk_live_'.concat('e2eSecretValueForAssert1234');

function mockList(page: import('@playwright/test').Page, list: unknown[]) {
  return page.route('**/api/v2/client/api-keys', (route) => route.fulfill(jsonOk({ list })));
}

test('密钥列表：只展示掩码与 API ID，不出现明文 Key', async ({ page }) => {
  await mockAuthenticatedSession(page);
  await mockList(page, [KEY_ACTIVE, KEY_DISABLED]);

  await page.goto('/client/account/api-keys', { waitUntil: 'domcontentloaded' });

  await expect(page.getByText('对账脚本')).toBeVisible();
  await expect(page.getByText('AKIDabcdefgh12345678')).toBeVisible();
  await expect(page.getByText('••••Kd1x')).toBeVisible();
  await expect(page.getByRole('row', { name: /旧运维脚本/ })).toBeVisible();
  // 任何明文都不应出现在页面上
  await expect(page.locator('body')).not.toContainText('sk_live_');
});

test('空态：给出创建入口', async ({ page }) => {
  await mockAuthenticatedSession(page);
  await mockList(page, []);

  await page.goto('/client/account/api-keys', { waitUntil: 'domcontentloaded' });

  await expect(page.getByText('尚未创建 API 密钥')).toBeVisible();
  await expect(page.getByRole('button', { name: '创建第一个密钥' })).toBeVisible();
});

test('创建密钥：成功后的弹窗展示一次性明文，未勾选确认时关闭按钮被拦截', async ({ page }) => {
  await mockAuthenticatedSession(page);

  await page.route('**/api/v2/client/api-keys', (route) => {
    if (route.request().method() === 'POST') {
      return route.fulfill(
        jsonOk({
          ...KEY_ACTIVE,
          id: 21,
          name: '新密钥',
          secret: CREATED_SECRET,
          secret_once: true,
          secret_notice: 'API Key 仅在此处显示一次，请立即保存；关闭后无法再次查看，丢失只能删除重建。',
        }),
      );
    }
    return route.fulfill(jsonOk({ list: [] }));
  });

  await page.goto('/client/account/api-keys', { waitUntil: 'domcontentloaded' });
  await page.getByRole('button', { name: '创建第一个密钥' }).click();

  await page.getByPlaceholder('例如：财务对账脚本').fill('新密钥');
  await page.getByRole('button', { name: '创建', exact: true }).click();

  await expect(page.getByText('请立即保存 API 密钥')).toBeVisible();
  await expect(page.getByText(CREATED_SECRET)).toBeVisible();
  // 未勾选时「我已保存」不可点
  const confirmButton = page.getByRole('button', { name: '我已保存' });
  await expect(confirmButton).toBeDisabled();

  await page.getByText('我已保存该密钥，并理解关闭后无法再次查看').click();
  await expect(confirmButton).toBeEnabled();
  await confirmButton.click();
  await expect(page.locator('.t-dialog:visible')).toHaveCount(0);
});

test('禁用密钥：取消确认不发请求，确认后才调用禁用接口', async ({ page }) => {
  await mockAuthenticatedSession(page);
  await mockList(page, [KEY_ACTIVE]);

  let disableCalls = 0;
  await page.route('**/api/v2/client/api-keys/11/disablings', (route) => {
    disableCalls += 1;
    return route.fulfill(jsonOk({ ...KEY_ACTIVE, disabled_at: '2026-11-11 12:00:00' }));
  });

  await page.goto('/client/account/api-keys', { waitUntil: 'domcontentloaded' });

  await page.getByRole('button', { name: '禁用', exact: true }).click();
  const confirmDialog = page.locator('.t-dialog').filter({ hasText: '确定禁用' });
  await expect(confirmDialog).toBeVisible();

  await confirmDialog.getByRole('button', { name: '取消' }).click();
  // TDesign 关闭后保留节点、仅切换为隐藏，不能用 toHaveCount(0)
  await expect(confirmDialog).toBeHidden();
  expect(disableCalls).toBe(0);

  await page.getByRole('button', { name: '禁用', exact: true }).click();
  await confirmDialog.getByRole('button', { name: '禁用' }).click();
  await expect.poll(() => disableCalls).toBe(1);
});

test('一次性密钥弹窗：未勾选时 ESC 与遮罩都不能关闭，勾选后才能关', async ({ page }) => {
  await mockAuthenticatedSession(page);

  await page.route('**/api/v2/client/api-keys', (route) => {
    if (route.request().method() === 'POST') {
      return route.fulfill(
        jsonOk({
          ...KEY_ACTIVE,
          id: 22,
          name: '守卫用例',
          secret: CREATED_SECRET,
          secret_once: true,
          secret_notice: 'API Key 仅在此处显示一次。',
        }),
      );
    }
    return route.fulfill(jsonOk({ list: [] }));
  });

  await page.goto('/client/account/api-keys', { waitUntil: 'domcontentloaded' });
  await page.getByRole('button', { name: '创建第一个密钥' }).click();
  await page.getByPlaceholder('例如：财务对账脚本').fill('守卫用例');
  await page.getByRole('button', { name: '创建', exact: true }).click();

  const secretDialog = page.locator('.t-dialog').filter({ hasText: '请立即保存 API 密钥' });
  await expect(secretDialog).toBeVisible();

  // ESC：TDesign 关闭事件先调 onClose 再发 update:visible(false)，
  // 只拦 @close 拦不住，必须以单向 :visible + @update:visible 守卫。
  await page.keyboard.press('Escape');
  await expect(secretDialog).toBeVisible();

  // 点遮罩：同样必须被守卫吞掉
  await page.mouse.click(8, 8);
  await expect(secretDialog).toBeVisible();

  await page.getByText('我已保存该密钥，并理解关闭后无法再次查看').click();
  await page.getByRole('button', { name: '我已保存' }).click();
  await expect(secretDialog).toBeHidden();
});

test('接入文档页：展示鉴权头、规范串与接口清单', async ({ page }) => {
  await mockAuthenticatedSession(page);
  await mockList(page, []);

  await page.goto('/client/api-docs', { waitUntil: 'domcontentloaded' });

  await expect(page.getByRole('heading', { name: '1. 鉴权头', level: 2 })).toBeVisible();
  await expect(page.getByText(/Authorization: CAIWU-HMAC-SHA256 api_id=/).first()).toBeVisible();
  await expect(page.getByRole('heading', { name: '4. 接口清单', level: 2 })).toBeVisible();
  await expect(page.getByText('/api/open/v1/services/{id}/power-actions').first()).toBeVisible();
  await expect(page.getByRole('heading', { name: '6. 错误码', level: 2 })).toBeVisible();
});
