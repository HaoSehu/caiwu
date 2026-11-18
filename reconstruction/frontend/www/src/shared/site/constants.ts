/**
 * 官网的站点身份常量。
 *
 * 为什么是常量而不是接口：
 *   旧站这些值来自运营可配置的后端接口 `/v2/site/config`（见旧站
 *   `src/app/stores/siteBranding.ts`）。新后端**暂无站点配置接口**，官网又必须
 *   先有站名、备案信息与联系方式才能渲染页脚，所以这一批先固化为常量。
 *
 *   代价是改文案必须重新发布。等后端提供站点配置接口后，本文件收敛为一个
 *   provider（带默认值兜底），调用方签名保持不变。
 *
 * 备案号 / 增值电信许可证刻意留 `null`：
 *   旧站的默认值是空串，真实值只存在于运营配置里。这里**不编造**号码；
 *   未配置时页脚不渲染对应行，拿到真实值后填进来即可。
 */

/** 站点名（页头品牌、页脚版权、document.title 共用）。 */
export const SITE_NAME = '创欧云'

/** 页脚品牌描述：说明业务范围，不写营销口号。 */
export const SITE_DESCRIPTION = '为企业与开发者提供稳定、安全、高性价比的云计算与 IDC 服务。'

/** ICP 备案号；`null` 表示尚未取得/未配置，页脚不展示。 */
export const ICP_RECORD: string | null = null

/** 增值电信业务经营许可证号；`null` 表示未配置，页脚不展示。 */
export const VALUE_ADDED_LICENSE: string | null = null

/**
 * 官方 QQ 群链接；空串表示未配置，此时群号只做文本展示，不做成链接。
 *
 * 显式断言为 `string`：否则 TS 把类型收窄成字面量 `''`，
 * 页脚里的「是否可点」判断会被 lint 判为恒假，将来填上链接也编译不过。
 */
export const SUPPORT_GROUP_LINK = '' as string

/** 页脚联系方式。值沿用旧站默认占位，避免页脚出现空白标签。 */
export const SUPPORT_CONTACTS = [
  { key: 'qq-group', label: '官方QQ群', value: '待补充群号' },
  { key: 'cooperation-email', label: '合作邮箱', value: 'support@example.com' },
  { key: 'service-hours', label: '服务时间', value: '工作日 9:00 - 22:00' },
] as const

/**
 * 用户中心（控制台）源站。
 *
 * 与各 feature 目录下的 `consoleUrl.ts` 读取同一组构建期变量（新约定名优先、旧名回退）。
 * 这里没有直接复用它们：`shared/` 不允许反向依赖 `features/`，而这两个文件的
 * 职责是「下单/登录入口」的 URL 组装，不是站内布局的通用工具。
 *
 * 只取 `origin`：控制台路由挂在根路径（`/client/*`），把环境变量里的路径段
 * 拼进来会得到控制台上不存在的地址。
 */
function resolveUserCenterOrigin(): string {
  const candidates = [
    import.meta.env.VITE_USER_CENTER_SITE_URL,
    import.meta.env.VITE_CONSOLE_SITE_URL,
  ]
  for (const raw of candidates) {
    const text = (raw ?? '').trim().replace(/\/+$/, '')
    if (text === '') continue
    try {
      const url = new URL(text)
      if (url.protocol === 'http:' || url.protocol === 'https:') return url.origin
    } catch {
      // 非绝对地址视为未配置：宁可回落同源，也不把半截配置写进 href
    }
  }
  return ''
}

/**
 * 拼用户中心地址。
 *
 * @param path 控制台内的绝对路径，如 `/client/login`
 *
 * 未配置源站时返回同源路径——只在「官网与控制台同域部署」时成立；
 * 异域部署必须显式配置环境变量，否则会落到官网自己的通配路由。
 *
 * 路径只接受站内相对路径：拒绝 `//host` 与带 scheme 的值，防止把页脚
 * 变成开放重定向入口。
 */
export function consoleUrl(path: string): string {
  const safePath =
    path.startsWith('/') && !path.startsWith('//') && !/^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(path)
      ? path
      : '/client/dashboard'
  const origin = resolveUserCenterOrigin()
  return origin === '' ? safePath : `${origin}${safePath}`
}
