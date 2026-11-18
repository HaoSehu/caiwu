/// <reference types="vite/client" />

/**
 * 本域用到的环境变量（只声明本域读取的键）。
 *
 * 放在本域目录而不是 `src/` 根：硬约束是「只写本次新建的 feature 目录」。
 * 这是纯类型声明，运行期不影响任何行为。
 */
interface ImportMetaEnv {
  /**
   * 官网公网地址（用于 canonical 与 JSON-LD 的绝对 URL），如 `https://www.example.com`。
   * 未配置时回落到旧站同款默认值（见 `pageHead.ts` 的 `DEFAULT_SITE_URL`）。
   */
  readonly VITE_PUBLIC_SITE_URL?: string
}
