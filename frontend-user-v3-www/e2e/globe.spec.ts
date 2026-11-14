import { test, expect } from "@playwright/test";

// 首页全球网络区块：本地 GLB 地球的懒加载、持续自转与减弱动效下的地区聚焦。
// 模型只在滚到附近时才请求，避免首屏承担 3D 资源。
test.describe("首页全球网络地球", () => {
  test("滚动到区块后才加载本地模型，并持续自转", async ({ page }) => {
    const globeRequests: string[] = [];
    page.on("request", (request) => {
      if (request.url().includes("world-globe.glb")) {
        globeRequests.push(request.url());
      }
    });

    // 视口压低，确保首屏离全球网络区块足够远，能验证“未接近不加载”
    await page.setViewportSize({ width: 1280, height: 600 });
    await page.goto("/", { waitUntil: "domcontentloaded" });
    await expect(page.locator(".global-network")).toBeVisible();
    await page.waitForTimeout(300);
    expect(globeRequests.length).toBe(0);

    await page.locator(".global-network .globe").scrollIntoViewIfNeeded();
    const canvas = page.locator(".world-globe-3d canvas").first();
    await expect(canvas).toBeVisible({ timeout: 15_000 });
    await expect
      .poll(() => globeRequests.length, { timeout: 15_000 })
      .toBeGreaterThan(0);

    // 不依赖任何第三方嵌入
    await expect(page.locator('iframe[src*="globestudio"]')).toHaveCount(0);

    const first = await canvas.screenshot();
    await page.waitForTimeout(900);
    const second = await canvas.screenshot();
    expect(Buffer.compare(first, second)).not.toBe(0);
  });

  test("减弱动效下切换地区仍会把地球转到目标", async ({ page }) => {
    await page.emulateMedia({ reducedMotion: "reduce" });
    await page.setViewportSize({ width: 1280, height: 900 });
    await page.goto("/", { waitUntil: "domcontentloaded" });

    await page.locator(".global-network .globe").scrollIntoViewIfNeeded();
    const canvas = page.locator(".world-globe-3d canvas").first();
    await expect(canvas).toBeVisible({ timeout: 15_000 });
    await page.waitForTimeout(500);

    const before = await canvas.screenshot();
    await page.getByRole("tab", { name: "中国大陆" }).click();
    await page.waitForTimeout(400);
    const after = await canvas.screenshot();
    expect(Buffer.compare(before, after)).not.toBe(0);
  });

  test("模型加载失败时显示错误提示而不是空白", async ({ page }) => {
    await page.route("**/models/world-globe.glb", (route) =>
      route.fulfill({ status: 404, body: "not found" }),
    );
    await page.setViewportSize({ width: 1280, height: 900 });
    await page.goto("/", { waitUntil: "domcontentloaded" });

    await page.locator(".global-network .globe").scrollIntoViewIfNeeded();
    await expect(page.locator(".globe__error")).toBeVisible({
      timeout: 15_000,
    });
    await expect(page.locator(".globe__spinner")).toHaveCount(0);
  });

  // 无障碍回归：初始「全球节点」不在 tab 列表内，若三个 tab 全是 tabindex=-1，
  // 键盘用户用 Tab 永远进不了 tablist（WCAG 2.1.1）。至少要有 1 个可聚焦 tab。
  test("地区 tab 在未选中状态下仍有可聚焦入口", async ({ page }) => {
    await page.setViewportSize({ width: 1280, height: 900 });
    await page.goto("/", { waitUntil: "domcontentloaded" });

    // 全球网络是异步组件：先等区块出现（滚动只会影响地球是否挂载，不影响 tab 渲染）
    const tablist = page.locator(".global-network__tabs");
    await tablist.scrollIntoViewIfNeeded();
    await expect(tablist).toBeVisible({ timeout: 15_000 });
    await expect(tablist.locator('[role="tab"]')).toHaveCount(3);
    // 三个 tab 必须恰好有一个可聚焦入口：全部 -1 会让键盘用户进不去（WCAG 2.1.1）
    const tabIndexes = await tablist
      .locator('[role="tab"]')
      .evaluateAll((nodes) => nodes.map((node) => node.getAttribute("tabindex")));
    expect(tabIndexes.filter((value) => value === "0")).toHaveLength(1);

    // 键盘进入 tablist 后右方向键应切到下一个地区
    await tablist.locator('[role="tab"][tabindex="0"]').focus();
    await page.keyboard.press("ArrowRight");
    await expect(tablist.locator('[role="tab"][aria-selected="true"]')).toHaveCount(1);
  });
});
