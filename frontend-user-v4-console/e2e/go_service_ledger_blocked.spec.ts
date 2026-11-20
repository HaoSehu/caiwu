import { expect, mockAuthenticatedSession, test } from './fixtures';

/**
 * 服务流水在**浏览器层**的可达性守卫。
 *
 * 背景：财务标签的数据源已经切到 Go
 * （`GET /api/v1/client/finance/services/{id}/ledger`），但它挂在服务控制台外壳里，
 * 而外壳的详情 / 运行态 / 连接 / 监控 / 操作日志仍只打 `/api/v2/*`。共享 HTTP
 * 客户端对 `/v2/...` 有硬拦截（见 `shared/runtime/http/client.ts`：
 * `if (!/^\/(?:client|site|admin)\//.test(path)) throw "该功能尚未接入 Go API"`），
 * 请求在客户端即被拒绝、不会离开浏览器。
 *
 * 因此**当前无法**在浏览器里打开财务标签。本文件把这个事实固定下来：
 *   1. 断言 `/v2/...` 请求确实不会离开浏览器（这是设计，不是故障）；
 *   2. 断言服务控制台入口会把用户退回列表页（可观察的现状）。
 *
 * 一旦控制台外壳接到 Go，这两条断言会失败——那正是需要把它们删掉、改为
 * 真正的「切换标签 → 看到流水」用例的信号。不要让它们悄悄变绿。
 *
 * 金额、ID、汇总口径的可执行断言在以下位置，且**不依赖浏览器**：
 *   - `tests/serviceLedger.test.mjs`（解析与字段校验）
 *   - `reconstruction/cmd/adapter/integration_service_ledger_test.go`（真实 MySQL 归账）
 *   - `reconstruction/internal/finance/http_test.go`（HTTP 错误映射）
 */

test('服务财务标签当前不可达：控制台外壳仍依赖 /v2，被 Go 客户端守卫拦在浏览器内', async ({ page }) => {
  await mockAuthenticatedSession(page);

  // 记录所有真正离开浏览器的 /api/v2 请求；客户端守卫生效时这里应为空。
  const escaped: string[] = [];
  page.on('request', (request) => {
    if (request.url().includes('/api/v2/')) escaped.push(request.url());
  });

  await page.goto('/client/services/1', { waitUntil: 'domcontentloaded' });
  // 入口页若拿不到详情会退回列表；给足重定向与首屏渲染的时间。
  await expect
    .poll(() => new URL(page.url()).pathname, { timeout: 15_000 })
    .toBe('/client/services');

  expect(escaped, '若有 /v2 请求离开浏览器，说明客户端守卫已放宽——请改为真实流水用例').toEqual([]);

  // 侧栏不应出现：控制台没有真正打开。
  await expect(page.locator('button.console-sidebar-item')).toHaveCount(0);
});
