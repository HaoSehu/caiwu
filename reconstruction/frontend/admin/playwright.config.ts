import { defineConfig, devices } from '@playwright/test'

/**
 * E2E 配置。
 *
 * 只覆盖**关键路径**（执行卡 §五）：登录、跨域权限、金额展示。
 * 不追求覆盖率——E2E 的价值在于验证「能跑通」，不是替代单测。
 *
 * 后端未就绪时用 `mock` 模式（拦截 /api 请求返回固定响应），
 * 这样前端可以独立验证；接口就绪后把 `useMock` 关掉跑真实联调。
 */
const useMock = process.env.E2E_MOCK !== '0'

export default defineConfig({
  testDir: './e2e',
  fullyParallel: true,
  forbidOnly: !!process.env.CI,
  retries: process.env.CI ? 2 : 0,
  workers: process.env.CI ? 1 : undefined,
  reporter: process.env.CI ? 'github' : 'list',

  use: {
    baseURL: 'http://127.0.0.1:5173',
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
    url: 'http://127.0.0.1:5173',
    reuseExistingServer: !process.env.CI,
    env: { E2E_MOCK: useMock ? '1' : '0' },
  },
})
