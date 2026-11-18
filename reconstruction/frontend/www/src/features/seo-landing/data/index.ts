import { cloudPcPage } from './cloud-pc'
import { cloudServerPage } from './cloud-server'
import { highDefenseServerPage } from './high-defense-server'
import { hongKongServerPage } from './hong-kong-server'
import type { SeoLandingPageData, SeoLandingSlug } from './types'
import { usServerPage } from './us-server'

/**
 * slug → 文案。
 *
 * 与旧站的区别：旧站让 5 个薄壳各自静态引入一份数据，以便按路由拆 chunk；
 * 新站当前**没有路由级代码拆分**（`router.tsx` 里所有页面都是静态 import），
 * 这里用同一张表保持结构清晰。单份文案约 3KB，合计约 15KB，先不做拆分；
 * 将来接路由级 lazy 时，把这张表换成 `import()` 即可，页面组件签名不变。
 */
export const SEO_LANDING_PAGES: Record<SeoLandingSlug, SeoLandingPageData> = {
  'cloud-server': cloudServerPage,
  'hong-kong-server': hongKongServerPage,
  'us-server': usServerPage,
  'high-defense-server': highDefenseServerPage,
  'cloud-pc': cloudPcPage,
}

export type {
  SeoLandingPageData,
  SeoLandingSlug,
} from './types'
export { SEO_LANDING_SLUGS, pathOf } from './types'
