/**
 * 「去用户中心」的跳转目标。
 *
 * 官网面向**未登录访客**：本站不做鉴权、不嵌登录表单，也不在本站建单。
 * 「购买」只是把用户送到用户中心的下单/登录页。
 *
 * 目标地址优先级：
 *   1. `VITE_USER_CENTER_SITE_URL`（新约定）
 *   2. `VITE_CONSOLE_SITE_URL`（旧版官网沿用的变量名，兼容回退）
 *   3. 同源 `/login`
 *
 * 安全边界：环境变量是构建期外部输入，任何非 http(s) 的值一律忽略，
 * 防止 `javascript:` 之类的伪协议被写进 `<a href>`。
 */

const DEFAULT_PATH = '/login'

/**
 * 归一化配置的站点地址：只接受 http(s) 绝对地址，其余视为未配置。
 *
 * 只取 `origin`（丢掉路径）：用户中心的路由是根路径（`router.tsx` 里是 `/login`），
 * 若环境变量写成 `https://example.com/console`，拼出来会变成
 * `https://example.com/console/login` —— 那不是用户中心的路由，只会 404。
 */
function normalizeOrigin(raw: string | undefined): string {
  const text = (raw ?? '').trim().replace(/\/+$/, '')
  if (text === '') return ''
  try {
    const url = new URL(text)
    if (url.protocol !== 'http:' && url.protocol !== 'https:') return ''
    return url.origin
  } catch {
    return ''
  }
}

/** 用户中心源站；返回空串表示「未配置，走同源」。 */
export function resolveUserCenterOrigin(): string {
  const configured =
    normalizeOrigin(import.meta.env.VITE_USER_CENTER_SITE_URL) ||
    normalizeOrigin(import.meta.env.VITE_CONSOLE_SITE_URL)
  return configured
}

/**
 * 构造「去用户中心下单」的 URL。
 *
 * 带上 `product_id` / `billing_cycle`，让用户中心在登录后能直接恢复到同一商品，
 * 而不是把用户丢到空白首页。`config` 只含标量，序列化进查询串由用户中心自行解析
 * （官网不对用户中心做任何本地状态写入）。
 */
export function buildUserCenterCheckoutUrl(params: {
  productId?: string
  billingCycle?: string
}): string {
  const origin = resolveUserCenterOrigin()
  const path = DEFAULT_PATH

  // 站内相对路径不需要 URL 解析；带 origin 时用 URL 拼，避免手写分隔符出错
  const base = origin === '' ? path : `${origin}${path}`
  const url = new URL(base, origin === '' ? window.location.origin : undefined)

  if (params.productId) url.searchParams.set('product_id', params.productId)
  if (params.billingCycle) url.searchParams.set('billing_cycle', params.billingCycle)
  url.searchParams.set('from', 'www')

  // 站内相对路径：返回 pathname + search，避免把当前站点 origin 写死进 href
  if (origin === '') return `${url.pathname}${url.search}`
  return url.toString()
}
