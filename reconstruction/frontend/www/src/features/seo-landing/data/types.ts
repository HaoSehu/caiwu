/**
 * SEO 落地页文案的类型与 slug 清单。
 *
 * 文案来源：旧站 `frontend-user-v3-www/src/data/seoLanding/*.js`（5 份，逐字搬移）。
 * 与旧站 JS 的差异只在**类型**：旧站是运行期对象，这里给出显式接口，
 * 页面按接口取值，避免「按猜测的字段名取值」。
 *
 * 刻意不搬的字段（都有替代，不是丢内容）：
 *   - `routeName`：Vue Router 的路由名，React Router 的路由表不按名字跳转。
 *   - `path`：5 条旧路径都形如 `/<slug>`，统一由 slug 推导（见 `pathOf`），
 *     避免数据里再写一份会漂移的字面量。
 *
 * `visual` 保留在数据里但不渲染：它是旧站 hero 右侧装饰性示意图
 * （`/img/website/solutions/*.svg`，本身带渐变），素材尚未迁移到新站。
 * 保留字段是为了这份数据仍是旧文案的完整映射；页面不渲染它，
 * 因为新站的视觉方向明确不要渐变插画，且空 `src` 只会渲染裂图。
 *
 * `changefreq` / `priority` 保留：属于页面自身的 SEO 元数据，将来生成 sitemap 直接用；
 * 新站当前还没有 sitemap 生成器。
 */

/** 5 条落地页的 slug，同时是路由段（`/<slug>`）。 */
export const SEO_LANDING_SLUGS = [
  'cloud-server',
  'hong-kong-server',
  'us-server',
  'high-defense-server',
  'cloud-pc',
] as const

export type SeoLandingSlug = (typeof SEO_LANDING_SLUGS)[number]

/** 页面路径：5 条旧站路径都是 `/<slug>`，统一推导而不是逐份写死。 */
export function pathOf(slug: SeoLandingSlug): string {
  return `/${slug}`
}

export interface SeoLandingHeroStat {
  value: string
  label: string
}

export interface SeoLandingHero {
  eyebrow: string
  title: string
  summary: string
  points: string[]
  stats: SeoLandingHeroStat[]
}

export interface SeoLandingFeature {
  title: string
  description: string
}

export interface SeoLandingScenario {
  title: string
  description: string
}

export interface SeoLandingFaq {
  question: string
  answer: string
}

export interface SeoLandingRelatedLink {
  label: string
  to: string
}

export interface SeoLandingCta {
  title: string
  description: string
  primaryText: string
  primaryTo: string
  secondaryText: string
  /** 用户中心内的绝对路径，如 `/client/register`。 */
  secondaryConsolePath: string
}

export interface SeoLandingVisual {
  /** 旧站的示意图地址。素材未迁移，页面不渲染，只作为迁移映射保留。 */
  src: string
  alt: string
}

/** 一份落地页的全部文案。 */
export interface SeoLandingPageData {
  slug: SeoLandingSlug
  keyword: string
  title: string
  description: string
  keywords: string
  /** sitemap 提示，当前未消费。 */
  changefreq: string
  /** sitemap 提示，当前未消费。 */
  priority: string
  hero: SeoLandingHero
  visual: SeoLandingVisual
  features: SeoLandingFeature[]
  scenarios: SeoLandingScenario[]
  faqs: SeoLandingFaq[]
  relatedLinks: SeoLandingRelatedLink[]
  cta: SeoLandingCta
}
