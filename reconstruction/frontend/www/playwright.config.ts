import { defineConfig, devices } from '@playwright/test'

/**
 * 官网 E2E 配置。
 *
 * 只覆盖**关键路径**：首页重定向、商品列表真实字段、详情页、下单入口、空态。
 * 不追求覆盖率——E2E 的价值在于验证「能跑通」，不是替代单测。
 *
 * 官网是**公开站**：不需要登录，因此没有鉴权相关的 mock 或前置步骤。
 * 用例内用 `page.route` 拦截 `/api/v1/site/*`，使前端可独立于后端验证；
 * 接口就绪后去掉 mock 即可跑真实联调。
 *
 * 与 admin 的差异只有端口与 webServer 命令：
 *   - 5257：E2E **专用**端口，与 `npm run dev` 的 5175 分开。
 *     起因是一次真实事故：本机残留的 console dev 进程抢占了 5175 并对外服务，
 *     `reuseExistingServer` 于是把**另一个前端**当成 www，五个用例全部
 *     因为落到用户中心登录页而失败——测试看起来在测 www，实际在测 console。
 *   - `--strictPort`：端口被占用时直接报错，而不是让 vite 静默换端口，
 *     否则 Playwright 等的是 A 端口、应用跑在 B 端口。
 *   - `reuseExistingServer: false`：永远由 Playwright 拉起自己的服务器，
 *     不把机器上未知进程的产物当成被测对象。
 * www 没有 mock 开关，拦截全部在用例里完成。
 */
const PORT = 5257
const BASE_URL = `http://127.0.0.1:${PORT}`

export default defineConfig({
  testDir: './e2e',
  fullyParallel: true,
  forbidOnly: !!process.env.CI,
  retries: process.env.CI ? 2 : 0,
  workers: process.env.CI ? 1 : undefined,
  reporter: process.env.CI ? 'github' : 'list',

  use: {
    baseURL: BASE_URL,
    trace: 'on-first-retry',
  },

  // 用系统已装的 Chrome / Edge，**不下载** Playwright 自带的 Chromium。
  // CI 上若无这两者，可临时设置 PLAYWRIGHT_BROWSERS_PATH 或改用 bundled chromium。
  projects: [
    {
      name: 'chrome',
      use: { ...devices['Desktop Chrome'], channel: 'chrome' },
    },
    {
      name: 'edge',
      use: { ...devices['Desktop Edge'], channel: 'msedge' },
    },
  ],

  webServer: {
    command: `npm run dev -- --port ${PORT} --strictPort`,
    url: BASE_URL,
    reuseExistingServer: false,
    timeout: 120_000,
  },
})
