import { defineConfig, devices } from '@playwright/test'

/**
 * E2E 配置。
 *
 * 只覆盖**关键路径**：登录、金额展示、服务列表空态。
 * 不追求覆盖率——E2E 的价值在于验证「能跑通」，不是替代单测。
 *
 * 所有 `/api/v1/client/*` 请求都由各 spec 用 `page.route` 拦截并返回按后端 DTO
 * 手写的响应，因此**不需要**后端在跑；webServer 只负责起 Vite。
 *
 * 端口与管理端错开（admin 5173 / console 5174，见 vite.config.ts）。
 */
export default defineConfig({
  testDir: './e2e',
  fullyParallel: true,
  forbidOnly: !!process.env.CI,
  retries: process.env.CI ? 2 : 0,
  workers: process.env.CI ? 1 : undefined,
  reporter: process.env.CI ? 'github' : 'list',

  use: {
    baseURL: 'http://127.0.0.1:5174',
    trace: 'on-first-retry',
  },

  // 用系统已装的 Chrome / Edge，**不下载** Playwright 自带的 Chromium。
  // 本机已有 Chrome 与 Edge；重复下载几百 MB 没有意义。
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
    command: 'npm run dev',
    url: 'http://127.0.0.1:5174',
    reuseExistingServer: !process.env.CI,
  },
})
