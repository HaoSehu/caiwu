import type { Page } from '@playwright/test';

import { envelope, expect, mockAuthenticatedSession, test } from './fixtures';

// 服务控制台用例：标签懒加载、监控范围切换竞态、安全组失败重试。
// 接口全部 mock，不依赖本地后端。CLOUD_TABS 无 nat，懒加载用「操作日志 / 财务日志」验证。
//
// ⚠️ 当前状态（2026-11-21）：**本文件全部用例会失败**，原因不是用例写错，而是
// 控制台外壳仍然只依赖 `/api/api/v1/*`（详情 / runtime / connection / monitor /
// operation-logs / security-groups），而共享 HTTP 客户端对 `/api/v1/...` 有硬拦截：
//
//   shared/runtime/http/client.ts: `if (!/^\/(?:client|site|admin)\//.test(path)) throw "该功能尚未接入 Go API"`
//
// 请求在客户端就被拒绝、根本不会离开浏览器，所以控制台入口页取不到详情，
// 会立刻 `router.replace({ name: 'ClientServices' })` 退回列表页。
// 这不是可以靠补 mock 绕过的：mock 拦的是网络层，而拒绝发生在其之前。
//
// 要让本文件恢复，需要先把服务控制台外壳（详情、运行态、连接、监控、操作日志、
// 安全组）接到 Go 路由上；在此之前，`npm run test:e2e:go` **不包含本文件**。
// 唯一已经切到 Go 的是财务标签的数据源（`/api/v1/client/finance/services/{id}/ledger`），
// 但它挂在同一个不可达的外壳里，浏览器层无法单独验证。

const SERVICE_DETAIL = {
  id: 1,
  name: '云服务器 E2E-01',
  status: 1,
  status_tone: 'success',
  console_template: '',
  machine_category: { key: 'cloud', label: '云服务器' },
  product: { id: 1, name: '云服务器', type: 'cloud', type_label: '云服务器', display_name: '云服务器 S1' },
  amount: '99.00',
  billing_cycle: 'monthly',
  billing_cycle_label: '月付',
};

function jsonOk(data: unknown) {
  return { status: 200, contentType: 'application/json', body: JSON.stringify(envelope(data)) };
}

function jsonFail(message: string) {
  return { status: 500, contentType: 'application/json', body: JSON.stringify({ code: 500, message, data: null }) };
}

/** 控制台首屏的三个基础端点（详情 / 运行状态 / 连接信息）。 */
async function mockConsoleBase(page: Page) {
  await page.route('**/api/v1/client/services/1', (route) => route.fulfill(jsonOk({ service: SERVICE_DETAIL })));
  await page.route('**/api/v1/client/services/1/runtime', (route) => {
    return route.fulfill(jsonOk({ runtime: { power_state: 'running', power_label: '运行中' } }));
  });
  await page.route('**/api/v1/client/services/1/connection', (route) => {
    return route.fulfill(jsonOk({ connection: { dedicated_ip: '203.0.113.10' } }));
  });
}

/** 按范围构造监控 batch 响应：3h 为旧特征数据，其余范围为各自特征数据。 */
function buildMonitorPayload(range: string) {
  const label = range === '3h' ? 'CPU 负载（3 小时窗口）' : `CPU 负载（${range} 窗口）`;

  return {
    supported: true,
    range: { preset: range },
    charts: [
      {
        type: 'cpu',
        label,
        chart: {
          unit: '%',
          y_max: 100,
          list: [
            { time: '10:00', timestamp: 1767223200, value: 12 },
            { time: '10:05', timestamp: 1767223500, value: 18 },
          ],
        },
        summary: { latest: { text: `${range} 最新 12%`, time: '10:05' } },
      },
    ],
  };
}

/** 打开实例控制台入口，等待详情加载完成（侧栏出现）。 */
async function openConsole(page: Page) {
  await page.goto('/client/services/1', { waitUntil: 'domcontentloaded' });
  const sidebar = page.locator('button.console-sidebar-item');
  await expect(sidebar.filter({ hasText: '控制台总览' })).toBeVisible();
  return sidebar;
}

test('服务控制台：标签懒加载——首屏不发监控/日志/财务请求，切到对应标签才拉取', async ({ page }) => {
  await mockAuthenticatedSession(page);
  await mockConsoleBase(page);

  // CLOUD_TABS 注册表无 nat 标签，懒加载只验证 monitor / logs / ledger 三类请求
  const counters = { monitor: 0, logs: 0, ledger: 0 };
  await page.route('**/api/v1/client/services/1/monitor/batch*', (route) => {
    counters.monitor += 1;
    return route.fulfill(jsonOk({ supported: true, charts: [] }));
  });
  await page.route('**/api/v1/client/services/1/operation-logs*', (route) => {
    counters.logs += 1;
    return route.fulfill(
      jsonOk({
        list: [
          {
            id: 1,
            created_at: '2026-01-01 10:00:00',
            action_label: '开机',
            summary: 'E2E 开机操作',
            actor_name: '测试用户',
            ip_address: '1.2.3.4',
          },
        ],
        total: 1,
        summary: {
          total: 1,
          today_total: 1,
          latest_created_at: '2026-01-01 10:00:00',
          service_name: '云服务器 E2E-01',
        },
      }),
    );
  });
  await page.route('**/api/v1/client/finance/services/1/ledger*', (route) => {
    counters.ledger += 1;
    // Go 平铺契约：一次请求同时给出列表、分页元数据与全服务汇总（无 PHP 信封）
    return route.fulfill({
      json: {
        data: [],
        meta: { page: 1, page_size: 10, total: 0, total_pages: 0 },
        summary: { income_cents: 0, expense_cents: 0, refund_cents: 0 },
        links: {},
      },
    });
  });

  const sidebar = await openConsole(page);

  // 懒加载是负向断言，只能靠观测窗口：先等概览面板真正渲染完成（可观察状态），
  // 再给一段短宽限让挂载期的异步副作用请求有机会发出，避免把「还没挂载」误判成「没有请求」。
  await expect(page.locator('.console-overview-grid')).toBeVisible();
  await page.waitForTimeout(300);
  expect(counters.monitor).toBe(0);
  expect(counters.logs).toBe(0);
  expect(counters.ledger).toBe(0);

  // 切到「操作日志」才发请求，且渲染出日志内容
  await sidebar.filter({ hasText: '操作日志' }).click();
  await expect.poll(() => counters.logs, { timeout: 10_000 }).toBe(1);
  await expect(page.getByText('E2E 开机操作')).toBeVisible();

  // 切到「财务日志」才发一次请求（服务流水自带全服务汇总，不再单独拉汇总）
  await sidebar.filter({ hasText: '财务日志' }).click();
  await expect.poll(() => counters.ledger, { timeout: 10_000 }).toBe(1);
  await expect(page.getByText('共 0 条')).toBeVisible();
  // 日志已成功加载过（loadedTabs 置位），切走后不应重复拉取
  expect(counters.logs).toBe(1);
});

test('服务控制台：监控范围切换竞态——慢的旧响应不得覆盖新范围数据', async ({ page }) => {
  await mockAuthenticatedSession(page);
  await mockConsoleBase(page);

  await page.route('**/api/v1/client/services/1/monitor/batch*', async (route) => {
    const range = new URL(route.request().url()).searchParams.get('range') || '';
    if (range === '3h') {
      // 默认范围的慢响应：延迟返回旧特征数据，requestSeq 竞态防护应将其丢弃
      await new Promise((resolve) => setTimeout(resolve, 2500));
      return route.fulfill(jsonOk(buildMonitorPayload('3h')));
    }
    return route.fulfill(jsonOk(buildMonitorPayload(range || '3h')));
  });

  const sidebar = await openConsole(page);

  // 把「3h 慢响应已返回」绑定成可等待的事实。必须在点击前注册，否则响应可能先到而被错过。
  const slowResponseArrived = page.waitForResponse(
    (response) => response.url().includes('/monitor/batch') && response.url().includes('range=3h'),
    { timeout: 15_000 },
  );

  // 进入监控标签触发默认范围（3h，慢）请求，随后立刻切换到 24h（快）
  await sidebar.filter({ hasText: '监控信息' }).click();
  await page.getByText('24 小时', { exact: true }).click();

  // 新范围数据先到达并渲染
  await expect(page.getByText('CPU 负载（24h 窗口）')).toBeVisible({ timeout: 10_000 });
  // 慢的旧响应确实返回之后，再断言它既没有覆盖新数据，也没有渲染旧数据
  await slowResponseArrived;
  await expect(page.getByText('CPU 负载（24h 窗口）')).toBeVisible();
  await expect(page.getByText('CPU 负载（3 小时窗口）')).toHaveCount(0);
});

test('服务控制台：重置密码弹窗的随机生成必须是强密码——无长串重复字符且四类字符齐全', async ({ page }) => {
  await mockAuthenticatedSession(page);

  // 「重置密码」菜单项受 actions.password_reset 控制，这里放开该动作
  await page.route('**/api/v1/client/services/1', (route) => {
    return route.fulfill(
      jsonOk({ service: { ...SERVICE_DETAIL, actions: { password_reset: true, reinstall: true, power: true } } }),
    );
  });
  await page.route('**/api/v1/client/services/1/runtime', (route) => {
    return route.fulfill(jsonOk({ runtime: { power_state: 'running', power_label: '运行中' } }));
  });
  await page.route('**/api/v1/client/services/1/connection', (route) => {
    return route.fulfill(jsonOk({ connection: { dedicated_ip: '203.0.113.10' } }));
  });

  await openConsole(page);

  // 打开「更多」→「重置密码」
  await page.getByRole('button', { name: '更多' }).click();
  await page.locator('.t-dropdown__item', { hasText: '重置密码' }).click();

  const dialog = page.locator('.t-dialog').filter({ hasText: '重置实例密码' });
  await expect(dialog).toBeVisible();

  // 连续生成 3 次：旧实现 Array.from({length:12}).fill(pick(all)) 只求值一次，
  // 16 位里有 12~13 位是同一字符（线上曾生成 8X8888r83188888 这类弱密码）。
  for (let round = 0; round < 3; round += 1) {
    await dialog.locator('.dice-icon-button').click();
    const password = await dialog.locator('input').nth(0).inputValue();
    const confirmation = await dialog.locator('input').nth(1).inputValue();

    expect(password).toBe(confirmation);
    expect(password).toHaveLength(16);
    expect(password).toMatch(/[a-z]/);
    expect(password).toMatch(/[A-Z]/);
    expect(password).toMatch(/\d/);
    expect(password).toMatch(/[!@#$%^&*_\-+=]/);

    const counts = new Map<string, number>();
    for (const char of password) counts.set(char, (counts.get(char) || 0) + 1);
    // 修复后 20 万次采样：单一字符最多重复 5 次、唯一字符最少 8 个；阈值留足余量仍能拦住旧实现
    expect(Math.max(...counts.values())).toBeLessThanOrEqual(6);
    expect(counts.size).toBeGreaterThanOrEqual(6);
  }
});

test('服务控制台：安全组首次加载失败展示错误态，切回后自动重试成功', async ({ page }) => {
  await mockAuthenticatedSession(page);
  await mockConsoleBase(page);

  let groupsFailing = true;
  const counters = { groups: 0 };
  // 注意 glob 的 `*` 不跨 `/`，列表与 rules 子路径必须分开拦截
  await page.route('**/api/v1/client/services/1/security-groups/*/rules', (route) => {
    return route.fulfill(
      jsonOk({
        list: [
          {
            id: 1,
            direction: 'in',
            direction_label: '入站',
            protocol: 'tcp',
            protocol_label: 'TCP',
            port: '80',
            ip: '0.0.0.0/0',
            description: 'HTTP 入站',
          },
        ],
      }),
    );
  });
  await page.route('**/api/v1/client/services/1/security-groups', (route) => {
    counters.groups += 1;
    if (groupsFailing) {
      return route.fulfill(jsonFail('加载安全组失败'));
    }
    return route.fulfill(
      jsonOk({
        supported: true,
        can_create: true,
        groups: [
          {
            id: 1,
            name: 'E2E 安全组',
            description: 'E2E 安全组描述',
            is_applied: true,
            can_view: true,
            can_add_rule: true,
          },
        ],
      }),
    );
  });

  const sidebar = await openConsole(page);

  // 首次进入安全组：持续 500 → 错误态提示，不出内容。
  // HTTP 层对 5xx 有自动重试（约 300ms 起、指数退避），错误提示要等重试耗尽才出现；
  // toBeVisible 自带轮询，直接等它即可，不再用固定等待。
  await sidebar.filter({ hasText: '安全组' }).click();
  await expect(page.locator('.console-inline-alert')).toBeVisible({ timeout: 15_000 });
  await expect(page.getByText('E2E 安全组描述')).toHaveCount(0);
  expect(counters.groups).toBeGreaterThanOrEqual(1);

  // 切回总览再切回安全组：失败未置位 loadedTabs → 自动重新请求并成功
  groupsFailing = false;
  const countBeforeRetry = counters.groups;
  await sidebar.filter({ hasText: '控制台总览' }).click();
  await sidebar.filter({ hasText: '安全组' }).click();
  await expect(page.getByText('E2E 安全组描述')).toBeVisible({ timeout: 10_000 });
  await expect(page.getByText('1 条规则')).toBeVisible();
  await expect(page.getByText('HTTP 入站').first()).toBeVisible();
  await expect.poll(() => counters.groups, { timeout: 10_000 }).toBeGreaterThan(countBeforeRetry);
});
