/// <reference types="vite/client" />

/**
 * 官网环境变量（只声明本域用到的键）。
 *
 * 为什么放在本域目录：硬约束是「只写 features/checkout-entry/」，不能改 `src/`
 * 根下的 `vite-env.d.ts`。这是纯类型声明，不影响运行期。
 *
 * 只有 `VITE_` 前缀的变量会被 Vite 注入浏览器端。
 */
interface ImportMetaEnv {
  /** 用户中心站点地址（如 `https://console.example.com`）；缺省时跳同源 `/login`。 */
  readonly VITE_USER_CENTER_SITE_URL?: string
  /** 旧版官网使用的同义变量名，作为兼容回退。 */
  readonly VITE_CONSOLE_SITE_URL?: string
}
