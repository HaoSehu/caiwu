import { useMemo, useState } from 'react'
import type { ReactNode } from 'react'
import { Button, Divider, Tag, Typography } from '@arco-design/web-react'
import { IconCheck, IconQuestionCircle } from '@arco-design/web-react/icon'
import { Link, useNavigate } from 'react-router'

import { consoleUrl } from '@/shared/site/constants'
import { shouldHandleInApp } from '@/shared/site/link'

import { SEO_LANDING_PAGES } from '../data'
import type {
  SeoLandingPageData,
  SeoLandingSlug,
  SeoLandingScenario,
} from '../data/types'
import { useSeoLandingHead } from '../pageHead'

/**
 * SEO 落地页（5 条共用）。
 *
 * 结构照搬旧站 `pages/website/seo-landing/index.vue`：
 *   Hero（卖点条 + 标题 + 摘要 + 双 CTA）→ 能力摘要条 → 产品能力卡片 →
 *   场景切换面板 → 开通流程 → FAQ → 注册条。
 *
 * 视觉按项目方向**重做**：平实——`<Card>` 一律 1px 边框、无阴影、无渐变、
 * 无发光；层级靠留白与分隔线表达。
 *
 * 文案不在这里拼「假数据」：旧站从数据的 title/description 派生出的
 * 卖点条、流程步骤与产品标签（因为数据结构里没有这些字段）在本组件里以
 * **纯函数**重算，口径与旧站一致。数据层只放逐字搬移的文案，不掺派生逻辑。
 */

const { Title, Paragraph, Text } = Typography

/** 卖点条：首项「场景 · 首个卖点」，其余卖点与关键词配对，再接 stats 的 label。 */
function heroNavItems(page: SeoLandingPageData): string[] {
  const { eyebrow, points, stats } = page.hero
  const first = points[0]
  const headline = first === undefined ? '' : eyebrow === '' ? first : `${eyebrow} · ${first}`
  return [
    headline,
    ...points.slice(1).map((point) => `${point} · ${page.keyword}`),
    ...stats.map((stat) => stat.label),
  ].filter((item) => item !== '')
}

/**
 * 场景要点：数据里 scenarios 只有 title/description，旧站按逗号/句号拆成分句，
 * 单句时补一条与场景绑定的说明。这里保持同一口径。
 */
function scenarioPoints(page: SeoLandingPageData, scenario: SeoLandingScenario): string[] {
  const clauses = scenario.description
    .split(/[，,。；;]/)
    .map((item) => item.trim())
    .filter((item) => item !== '')
  if (clauses.length >= 2) return clauses
  return [...clauses, `结合${page.keyword}按「${scenario.title}」的访问量调整配置。`]
}

/** 开通流程四步：标题/描述取当前页面已有字段，避免 5 页共用一套文案。 */
function processSteps(page: SeoLandingPageData): { index: string; title: string; description: string }[] {
  const related = page.relatedLinks.map((link) => link.label).join('、')
  return [
    { index: '01', title: page.hero.eyebrow, description: page.hero.summary },
    {
      index: '02',
      title: page.cta.primaryText,
      description: '在产品列表中筛选合适的规格、节点和服务周期。',
    },
    { index: '03', title: page.cta.title, description: page.cta.description },
    {
      index: '04',
      title: '持续维护',
      description:
        related === ''
          ? '通过公告、帮助中心和工单体系跟踪使用与售后问题。'
          : `通过${related}跟踪使用与售后问题。`,
    },
  ]
}

/**
 * 区块标题：居中，标题 + 说明。`id` 供区块的 `aria-labelledby` 使用。
 *
 * 字号显式压到 22px：Arco 的 `heading={2}` 默认接近 30px，比本页 h1（32px）
 * 只小一点，五个区块排下来会盖过主标题、看不出层级。平实版式靠字号差
 * 而不是字重/颜色差来分层。
 */
function SectionHeading({ id, title, desc }: { id: string; title: string; desc: string }) {
  return (
    <div style={{ textAlign: 'center', marginBottom: 24 }}>
      <Title id={id} heading={2} style={{ margin: 0, fontSize: 22 }}>
        {title}
      </Title>
      <Paragraph style={{ margin: '8px auto 0', maxWidth: 640, color: 'var(--color-text-2)' }}>
        {desc}
      </Paragraph>
    </div>
  )
}

/**
 * 小标题：保持标题层级连续。
 *
 * `level` 默认 3（用于「产品能力」「场景」「FAQ」等 h2 区块内部的卡片）；
 * 能力摘要条没有自己的区块标题，四项本身就是顶层内容，用 2 与旧站一致
 * （旧站这四个 `<h2>`），避免出现 h1 → h3 的跳级。
 */
function SubHeading({ level = 3, children }: { level?: 2 | 3; children: ReactNode }) {
  return (
    <Title heading={level} style={{ margin: 0, fontSize: 15 }}>
      {children}
    </Title>
  )
}

/**
 * 主 CTA 区（页面顶部与底部共用同一组按钮语义）。
 *
 * 站内目标用 `Button` 的 `href`（渲染成单个 `<a>`），无修饰键左键点击时改走
 * SPA 路由；不写成 `<Link><Button/></Link>`——那是 `<a><button>`，非法嵌套，
 * 键盘与读屏都会错乱（与详情页「立即购买」同一口径）。
 */
function CtaActions({ page, tone }: { page: SeoLandingPageData; tone: 'inline' | 'block' }) {
  const navigate = useNavigate()
  const size = tone === 'block' ? 'large' : 'default'
  return (
    <div style={{ display: 'flex', gap: 12, flexWrap: 'wrap', alignItems: 'center' }}>
      <Button
        type="primary"
        size={size}
        href={page.cta.primaryTo}
        onClick={(event) => {
          if (shouldHandleInApp(event)) {
            event.preventDefault()
            void navigate(page.cta.primaryTo)
          }
        }}
      >
        {page.cta.primaryText}
      </Button>
      <Button size={size} href={consoleUrl(page.cta.secondaryConsolePath)}>
        {page.cta.secondaryText}
      </Button>
    </div>
  )
}

/** 本页响应式：窄屏一列，宽屏两列/三列。只做布局，不做装饰。 */
const PAGE_CSS = `
.seo-hero { display: grid; grid-template-columns: minmax(0, 1fr) 280px; gap: 32px; align-items: start; padding: 24px 0 32px; border-bottom: 1px solid var(--color-border-2); }
.seo-hero__points { display: flex; flex-wrap: wrap; gap: 8px; list-style: none; margin: 0 0 16px; padding: 0; font-size: 12px; }
.seo-hero__points li { border: 1px solid var(--color-border-2); padding: 4px 10px; color: var(--color-text-2); }
.seo-hero__stats { border-left: 1px solid var(--color-border-2); padding-left: 20px; margin: 0; }
.seo-hero__stats div { padding: 10px 0; border-bottom: 1px dashed var(--color-border-2); }
.seo-hero__stats div:last-child { border-bottom: 0; }
.seo-strip { display: grid; grid-template-columns: repeat(auto-fit, minmax(220px, 1fr)); gap: 16px; margin: 32px 0; }
.seo-strip__item { border: 1px solid var(--color-border-2); padding: 16px; }
.seo-sections { display: flex; flex-direction: column; gap: 48px; margin-top: 48px; }
.seo-cards { display: grid; grid-template-columns: repeat(auto-fit, minmax(260px, 1fr)); gap: 16px; }
.seo-card { border: 1px solid var(--color-border-2); padding: 20px; display: flex; flex-direction: column; gap: 10px; }
.seo-tabs { display: flex; flex-wrap: wrap; gap: 8px; margin-bottom: 16px; }
.seo-solution { display: grid; grid-template-columns: 220px minmax(0, 1fr); border: 1px solid var(--color-border-2); }
.seo-solution__nav { display: flex; flex-direction: column; border-right: 1px solid var(--color-border-2); }
.seo-solution__nav button { text-align: left; border: 0; border-bottom: 1px solid var(--color-border-2); background: transparent; padding: 14px 16px; cursor: pointer; font-size: 14px; color: var(--color-text-2); }
.seo-solution__nav button.is-active { background: var(--color-fill-2); color: var(--color-text-1); font-weight: 500; }
.seo-solution__body { padding: 20px; }
.seo-process { display: grid; grid-template-columns: repeat(auto-fit, minmax(200px, 1fr)); gap: 16px; }
.seo-process__item { border-top: 2px solid var(--color-border-2); padding-top: 12px; }
.seo-faq { display: flex; flex-direction: column; gap: 0; border-top: 1px solid var(--color-border-2); }
.seo-faq__item { display: grid; grid-template-columns: minmax(0, 240px) minmax(0, 1fr); gap: 24px; padding: 16px 0; border-bottom: 1px solid var(--color-border-2); }
.seo-register { margin-top: 48px; border: 1px solid var(--color-border-2); background: var(--color-fill-2); padding: 24px; display: flex; gap: 24px; align-items: center; justify-content: space-between; flex-wrap: wrap; }
@media (max-width: 768px) {
  .seo-hero { grid-template-columns: minmax(0, 1fr); }
  .seo-hero__stats { border-left: 0; padding-left: 0; border-top: 1px solid var(--color-border-2); padding-top: 8px; }
  .seo-solution { grid-template-columns: minmax(0, 1fr); }
  .seo-solution__nav { flex-direction: row; overflow-x: auto; border-right: 0; border-bottom: 1px solid var(--color-border-2); }
  .seo-solution__nav button { border-bottom: 0; border-right: 1px solid var(--color-border-2); white-space: nowrap; }
  .seo-faq__item { grid-template-columns: minmax(0, 1fr); gap: 6px; }
}
`

export function SeoLandingPage({ slug }: { slug: SeoLandingSlug }) {
  const page = SEO_LANDING_PAGES[slug]
  // 切换场景只影响下方同一块内容，所以用 aria-pressed 表达选中态，
  // 不用 role="tab"（没有对应的 tabpanel，读屏会进入空标签页模式）。
  const [activeScenarioIndex, setActiveScenarioIndex] = useState(0)

  useSeoLandingHead(page)

  const points = useMemo(() => heroNavItems(page), [page])
  const steps = useMemo(() => processSteps(page), [page])
  const productTabs = useMemo(
    () => [page.keyword, page.hero.eyebrow, ...page.hero.points].slice(0, 5),
    [page],
  )

  const scenarios = page.scenarios
  const activeScenario = scenarios[activeScenarioIndex] ?? scenarios[0]
  const activePoints = activeScenario === undefined ? [] : scenarioPoints(page, activeScenario)

  return (
    <article>
      <style>{PAGE_CSS}</style>

      {/* Hero：左侧卖点与说明，右侧规格摘要 */}
      <section className="seo-hero" aria-labelledby="seo-hero-title">
        <div>
          <ul className="seo-hero__points" aria-label="核心卖点">
            {points.map((item) => (
              <li key={item}>{item}</li>
            ))}
          </ul>
          <Text style={{ fontSize: 12, color: 'var(--color-text-3)' }}>{page.hero.eyebrow}</Text>
          {/* 整页唯一的 h1：旧站同样以 hero 标题为 h1，其余区块用 h2/h3 */}
          <Title id="seo-hero-title" heading={1} style={{ margin: '6px 0 12px', fontSize: 32 }}>
            {page.hero.title}
          </Title>
          <Paragraph style={{ margin: '0 0 8px', color: 'var(--color-text-2)', maxWidth: 640 }}>
            {page.hero.summary}
          </Paragraph>
          <Paragraph style={{ margin: '0 0 20px', color: 'var(--color-text-3)', maxWidth: 640 }}>
            {page.description}
          </Paragraph>
          <CtaActions page={page} tone="inline" />
        </div>

        <dl className="seo-hero__stats" aria-label="规格摘要">
          {page.hero.stats.map((stat) => (
            <div key={stat.label}>
              <dt style={{ fontSize: 16, fontWeight: 600 }}>{stat.value}</dt>
              <dd style={{ margin: '2px 0 0', fontSize: 12, color: 'var(--color-text-3)' }}>
                {stat.label}
              </dd>
            </div>
          ))}
        </dl>
      </section>

      {/* 能力摘要条：三条能力 + 一个 CTA 格 */}
      <section aria-label="服务能力摘要">
        <div className="seo-strip">
          {page.features.slice(0, 3).map((feature) => (
            <div className="seo-strip__item" key={feature.title}>
              <SubHeading level={2}>{feature.title}</SubHeading>
              <div style={{ fontSize: 13, color: 'var(--color-text-2)', lineHeight: 1.7, marginTop: 6 }}>
                {feature.description}
              </div>
            </div>
          ))}
          <div className="seo-strip__item">
            <SubHeading level={2}>{page.cta.title}</SubHeading>
            <div style={{ fontSize: 13, color: 'var(--color-text-2)', lineHeight: 1.7, marginTop: 6 }}>
              {page.cta.description}
            </div>
            <Link to={page.cta.primaryTo} style={{ fontSize: 13, display: 'inline-block', marginTop: 8 }}>
              {page.cta.primaryText} →
            </Link>
          </div>
        </div>
      </section>

      <div className="seo-sections">
        {/* 产品能力 */}
        <section id="seo-products" aria-labelledby="seo-products-title">
          <SectionHeading
            id="seo-products-title"
            title={`安全、稳定、可信赖的${page.keyword}服务`}
            desc="围绕真实业务选型整理产品能力、适用场景和开通入口，让搜索进入的用户能直接完成判断。"
          />

          <div className="seo-tabs" aria-label="产品能力标签">
            {productTabs.map((tab) => (
              <Tag key={tab} color={tab === page.keyword ? 'arcoblue' : 'gray'}>
                {tab}
              </Tag>
            ))}
          </div>

          <div className="seo-cards">
            {page.features.map((feature, index) => (
              <div className="seo-card" key={feature.title}>
                <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
                  <SubHeading>{index === 0 ? page.keyword : feature.title}</SubHeading>
                  <Text style={{ fontSize: 12, color: 'var(--color-text-3)' }}>
                    {index === 0 ? '推荐' : '能力'}
                  </Text>
                </div>
                <div style={{ fontSize: 13, color: 'var(--color-text-2)', lineHeight: 1.7 }}>
                  {feature.description}
                </div>
                <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                  {[feature.title, page.keyword].map((tag) => (
                    <Tag key={tag} size="small">
                      {tag}
                    </Tag>
                  ))}
                </div>
                <div style={{ marginTop: 'auto', paddingTop: 8, display: 'flex', gap: 12 }}>
                  <Link to={page.cta.primaryTo} style={{ fontSize: 13 }}>
                    立即选购
                  </Link>
                  <Link to="/help" style={{ fontSize: 13 }}>
                    帮助文档
                  </Link>
                </div>
              </div>
            ))}
          </div>
        </section>

        {/* 场景 */}
        <section id="seo-solutions" aria-labelledby="seo-solutions-title">
          <SectionHeading
            id="seo-solutions-title"
            title={`为不同业务场景提供${page.keyword}方案`}
            desc="从访问区域、系统环境、带宽需求和售后协同出发，先明确场景，再选择资源。"
          />

          <div className="seo-solution">
            <nav className="seo-solution__nav" aria-label="场景列表">
              {scenarios.map((scenario, index) => (
                <button
                  key={scenario.title}
                  type="button"
                  className={index === activeScenarioIndex ? 'is-active' : undefined}
                  aria-pressed={index === activeScenarioIndex}
                  onClick={() => {
                    setActiveScenarioIndex(index)
                  }}
                >
                  {scenario.title}
                </button>
              ))}
            </nav>

            <div className="seo-solution__body">
              <Text style={{ fontSize: 12, color: 'var(--color-text-3)' }}>解决方案</Text>
              <Title heading={3} style={{ margin: '4px 0 8px', fontSize: 16 }}>
                {activeScenario?.title ?? ''}
              </Title>
              <Paragraph style={{ margin: '0 0 12px', color: 'var(--color-text-2)' }}>
                {activeScenario?.description ?? ''}
              </Paragraph>
              <ul style={{ listStyle: 'none', margin: '0 0 16px', padding: 0 }}>
                {activePoints.map((point, index) => (
                  <li
                    key={`${activeScenario?.title ?? ''}-${String(index)}`}
                    style={{ display: 'flex', gap: 8, padding: '4px 0', fontSize: 13 }}
                  >
                    <IconCheck style={{ color: 'var(--color-text-3)', marginTop: 3 }} />
                    <span style={{ color: 'var(--color-text-2)' }}>{point}</span>
                  </li>
                ))}
              </ul>
              <Divider style={{ margin: '0 0 12px' }} />
              <div style={{ fontSize: 13, display: 'flex', gap: 12, flexWrap: 'wrap' }}>
                <Text style={{ color: 'var(--color-text-3)' }}>相关产品：</Text>
                {page.relatedLinks.map((link) => (
                  <Link key={link.to} to={link.to}>
                    {link.label}
                  </Link>
                ))}
              </div>
            </div>
          </div>
        </section>

        {/* 开通流程 */}
        <section id="seo-process" aria-labelledby="seo-process-title">
          <SectionHeading
            id="seo-process-title"
            title={`从搜索了解，到开通${page.keyword}`}
            desc="把官网内容、产品列表、注册入口和工单咨询连起来，减少用户在多个页面之间反复寻找。"
          />
          <div className="seo-process">
            {steps.map((step) => (
              <div className="seo-process__item" key={step.index}>
                <Text style={{ fontSize: 12, color: 'var(--color-text-3)' }}>{step.index}</Text>
                <Title heading={3} style={{ margin: '6px 0', fontSize: 15 }}>
                  {step.title}
                </Title>
                <div style={{ fontSize: 13, color: 'var(--color-text-2)', lineHeight: 1.7 }}>
                  {step.description}
                </div>
              </div>
            ))}
          </div>
        </section>

        {/* FAQ */}
        <section id="seo-faq" aria-labelledby="seo-faq-title">
          <SectionHeading
            id="seo-faq-title"
            title={`选择${page.keyword}前的常见问题`}
            desc="FAQ 使用真实搜索问题组织，避免堆砌关键词，让页面正文更容易被理解和收录。"
          />
          <div className="seo-faq">
            {page.faqs.map((faq) => (
              <div className="seo-faq__item" key={faq.question}>
                <div style={{ display: 'flex', gap: 8 }}>
                  <IconQuestionCircle style={{ color: 'var(--color-text-3)', marginTop: 3 }} />
                  <Title heading={3} style={{ margin: 0, fontSize: 14 }}>
                    {faq.question}
                  </Title>
                </div>
                <div style={{ fontSize: 13, color: 'var(--color-text-2)', lineHeight: 1.8 }}>
                  {faq.answer}
                </div>
              </div>
            ))}
          </div>
        </section>
      </div>

      {/* 底部注册条 */}
      <section className="seo-register" aria-label="咨询与开通">
        <div>
          <Text style={{ fontSize: 12, color: 'var(--color-text-3)' }}>
            {page.keyword}咨询与开通
          </Text>
          <Title heading={2} style={{ margin: '6px 0', fontSize: 20 }}>
            {page.cta.title}
          </Title>
          <span style={{ fontSize: 13, color: 'var(--color-text-2)' }}>{page.cta.description}</span>
        </div>
        <CtaActions page={page} tone="block" />
      </section>
    </article>
  )
}
