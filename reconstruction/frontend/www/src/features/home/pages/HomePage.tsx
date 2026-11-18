import { useMemo, useState } from 'react'
import type { ReactNode } from 'react'
import { Button, Card, Carousel, Empty, Spin, Tabs, Typography } from '@arco-design/web-react'
import { useQuery } from '@tanstack/react-query'
import { Link } from 'react-router'

import {
  listArticles,
  listProductGroups,
} from '@/features/site/api'
import type { SiteArticleSummary, SiteProductGroup } from '@/features/site/api'
import { consoleUrl } from '@/shared/site/constants'
import {
  ACCESS_FLOW,
  CAPABILITIES,
  GROW_POINTS,
  HERO_SLIDES,
  PRODUCT_TYPE_LABEL,
  REGIONS,
  RELATED_TILES,
  SOLUTIONS,
} from '@/features/home/content'

/**
 * 官网首页。
 *
 * 区块顺序照搬旧站 `pages/website/home/index.vue`：
 *   Hero 轮播 → 产品分类 → 全球网络 → 企业能力 → 解决方案 → 合作伙伴 → 资讯 → 注册条。
 *
 * 视觉按项目方向**重做**：平实——无渐变头、无浮卡、无发光、无装饰动效。
 * 旧站的视频背景、3D 地球、跑马灯在这里全部省略（见各区块注释）。
 *
 * 数据接新后端：产品区块用 `/site/product-groups` 的真实分组树，
 * 资讯区块用 `/site/articles?kind=notice`。**不复用旧站 normalizer**——
 * 新 DTO 的字段名（`children` / `is_pinned` 布尔 / `publish_at`）与旧站 JSON 完全不同。
 */

const { Paragraph, Title } = Typography

/** 时间格式化为 `YYYY-MM-DD`；非法/缺失一律 `--`，不把原始串透给访客。 */
function formatDate(value: string | null): string {
  if (value === null) return '--'
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return '--'
  const pad = (n: number): string => String(n).padStart(2, '0')
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}`
}

/** 区块通用标题：左标题 + 说明，右侧可选入口。 */
function SectionHead(props: {
  title: string
  desc: string
  moreTo?: string
  moreLabel?: string
}) {
  return (
    <div
      style={{
        display: 'flex',
        alignItems: 'flex-end',
        justifyContent: 'space-between',
        gap: 16,
        marginBottom: 24,
      }}
    >
      <div>
        <Title heading={4} style={{ margin: 0 }}>
          {props.title}
        </Title>
        <Paragraph style={{ margin: '6px 0 0', color: 'var(--color-text-2)' }}>
          {props.desc}
        </Paragraph>
      </div>
      {props.moreTo !== undefined ? (
        <Link to={props.moreTo} style={{ whiteSpace: 'nowrap', fontSize: 14 }}>
          {props.moreLabel ?? '查看全部'} →
        </Link>
      ) : null}
    </div>
  )
}

/** 区块外壳：统一上下留白与 1px 分隔线（替代旧站的分块背景）。 */
function Section(props: { children: ReactNode; divider?: boolean }) {
  return (
    <section
      style={{
        padding: '40px 0',
        borderBottom: props.divider === false ? undefined : '1px solid var(--color-border-2)',
      }}
    >
      {props.children}
    </section>
  )
}

/**
 * Hero。
 *
 * 旧站是 5 屏自动轮播 + 视频背景。视频素材未迁移，自动播放属于装饰动效，
 * 与「平实」方向冲突，因此改为**手动切换**的静态轮播（Arco Carousel，关自动播放）。
 * 文案沿用旧站默认 5 屏。
 */
function HeroSection() {
  return (
    <Section>
      <Carousel autoPlay={false} indicatorType="dot" style={{ height: 320 }}>
        {HERO_SLIDES.map((slide) => (
          <div
            key={slide.key}
            style={{
              height: 320,
              padding: '48px 40px',
              border: '1px solid var(--color-border-2)',
              borderRadius: 4,
              background: '#fff',
              display: 'flex',
              flexDirection: 'column',
              justifyContent: 'center',
              boxSizing: 'border-box',
            }}
          >
            <Title heading={2} style={{ margin: 0, maxWidth: 720 }}>
              {slide.title}
            </Title>
            <Paragraph
              style={{
                margin: '16px 0 0',
                maxWidth: 720,
                color: 'var(--color-text-2)',
                fontSize: 15,
                lineHeight: '26px',
              }}
            >
              {slide.desc}
            </Paragraph>
            <div style={{ marginTop: 24, display: 'flex', gap: 12 }}>
              <Link to={slide.primaryTo}>
                <Button type="primary">{slide.primaryLabel}</Button>
              </Link>
              <Link to={slide.secondaryTo}>
                <Button>{slide.secondaryLabel}</Button>
              </Link>
            </div>
          </div>
        ))}
      </Carousel>
    </Section>
  )
}

/** 一级分组 → tab 键：用 product_type；缺失时退化为 id（不猜分类名）。 */
function groupTabKey(group: SiteProductGroup): string {
  return group.product_type ?? `group-${group.id}`
}

/**
 * 产品分类区块。
 *
 * 结构对齐旧站：tab（产品大类）+ 卡片网格（二级分类）。
 * 新后端分组树是三级：`groups` 为一级，`children` 为二级。
 * 一级的 `product_type` 作为 tab，一级下的二级子节点作为卡片；
 * 一级没有子节点时用一级自身充当卡片，避免整屏空白。
 *
 * 卡片统一指向 `/products`：旧站的「分组落地页」尚未迁移，
 * 不给每张卡片编一个不存在的地址（旧站自己修过这种假入口）。
 */
function ProductSection() {
  const [activeTab, setActiveTab] = useState<string>('')
  const { data, isPending, isError } = useQuery({
    queryKey: ['www', 'site', 'product-groups'],
    queryFn: listProductGroups,
  })

  // `data?.groups ?? []` 每次渲染都是新数组，直接进 useMemo 依赖会让 tab 计算每帧重算
  const groups = useMemo(() => data?.groups ?? [], [data])
  const tabs = useMemo(() => {
    const seen = new Map<string, string>()
    for (const group of groups) {
      const key = groupTabKey(group)
      if (!seen.has(key)) {
        seen.set(key, PRODUCT_TYPE_LABEL[key] ?? key)
      }
    }
    return [...seen.entries()].map(([key, label]) => ({ key, label }))
  }, [groups])

  const currentKey = activeTab !== '' ? activeTab : (tabs[0]?.key ?? '')
  const cards = groups
    .filter((group) => groupTabKey(group) === currentKey)
    .flatMap((group) => (group.children.length > 0 ? group.children : [group]))

  return (
    <Section>
      <SectionHead
        title="安全、稳定、可信赖的产品与服务"
        desc="按业务场景选择云服务器、独立服务器与配套服务，价格与库存以产品页为准。"
        moreTo="/products"
        moreLabel="全部产品"
      />

      {isPending ? <Spin style={{ display: 'block', margin: '40px auto' }} /> : null}
      {isError ? <Empty description="产品分类加载失败，请稍后重试" /> : null}

      {!isPending && !isError ? (
        tabs.length === 0 ? (
          <Empty description="暂无产品分类" />
        ) : (
          <Tabs activeTab={currentKey} onChange={setActiveTab} type="line">
            {tabs.map((tab) => (
              <Tabs.TabPane key={tab.key} title={tab.label}>
                <div
                  style={{
                    display: 'grid',
                    gridTemplateColumns: 'repeat(auto-fill, minmax(240px, 1fr))',
                    gap: 16,
                    paddingTop: 8,
                  }}
                >
                  {cards.map((card) => (
                    <Card
                      key={card.id}
                      title={card.name}
                      style={{ border: '1px solid var(--color-border-2)' }}
                      extra={
                        <Link to="/products" style={{ fontSize: 13 }}>
                          查看产品 →
                        </Link>
                      }
                    >
                      <Paragraph
                        style={{
                          margin: 0,
                          minHeight: 44,
                          color: 'var(--color-text-2)',
                          fontSize: 13,
                        }}
                      >
                        {card.description ?? '点击查看该分类下的在售产品。'}
                      </Paragraph>
                    </Card>
                  ))}
                </div>
              </Tabs.TabPane>
            ))}
          </Tabs>
        )
      ) : null}
    </Section>
  )
}

/**
 * 全球网络区块。
 *
 * 旧站这里是一个 Three.js 点阵地球 + 地区切换。**3D 效果未迁移**：
 * 地球模型与渲染组件未搬过来，本区块用静态面板占位，保留地区切换与接入流程，
 * 信息结构不变；后续单独迁移 3D 时只替换面板内部。
 */
function GlobalNetworkSection() {
  const [regionKey, setRegionKey] = useState(REGIONS[0]?.key ?? '')
  const region = REGIONS.find((item) => item.key === regionKey) ?? REGIONS[0]

  return (
    <Section>
      <SectionHead
        title="全球云计算资源 BGP 链路"
        desc="多地资源与优质网络接入，贴近用户访问路径，优化业务体验。"
      />

      <div
        style={{
          display: 'grid',
          gridTemplateColumns: 'minmax(0, 1fr) minmax(0, 2fr)',
          gap: 24,
          alignItems: 'start',
        }}
      >
        <div>
          <Tabs
            activeTab={regionKey}
            onChange={setRegionKey}
            type="line"
            style={{ marginBottom: 16 }}
          >
            {REGIONS.map((item) => (
              <Tabs.TabPane key={item.key} title={item.label} />
            ))}
          </Tabs>

          <ol
            aria-label="业务接入流程"
            style={{
              display: 'flex',
              flexWrap: 'wrap',
              gap: 8,
              listStyle: 'none',
              margin: '0 0 16px',
              padding: 0,
              fontSize: 13,
              color: 'var(--color-text-2)',
            }}
          >
            {ACCESS_FLOW.map((step, index) => (
              <li key={step}>
                {step}
                {index < ACCESS_FLOW.length - 1 ? ' →' : ''}
              </li>
            ))}
          </ol>

          <Link to="/products">
            <Button type="primary">{region?.cta ?? '选择云服务器'}</Button>
          </Link>
        </div>

        {/* 3D 点阵地球未迁移：静态占位保留面板位置与地区语义 */}
        <div
          aria-label={`资源区域：${region?.label ?? '全球节点'}（3D 效果未迁移）`}
          style={{
            minHeight: 240,
            border: '1px solid var(--color-border-2)',
            borderRadius: 4,
            background: 'var(--color-fill-1)',
            display: 'flex',
            alignItems: 'center',
            justifyContent: 'center',
            flexDirection: 'column',
            gap: 8,
            color: 'var(--color-text-3)',
            fontSize: 13,
          }}
        >
          <div style={{ fontSize: 16, color: 'var(--color-text-2)' }}>
            {region?.label ?? '全球节点'}
          </div>
          <div>3D 效果未迁移</div>
        </div>
      </div>
    </Section>
  )
}

/** 企业能力区块：4 张能力卡 + 一组落地卖点。内容为旧站静态文案。 */
function CapabilitiesSection() {
  return (
    <Section>
      <SectionHead
        title="提供企业一站式产品与服务 云上服务能力"
        desc="覆盖资源开通、业务部署、运维响应与安全保障，帮助企业把云资源使用流程串联起来。"
        moreTo="/products"
        moreLabel="探索全部产品"
      />

      <div
        style={{
          display: 'grid',
          gridTemplateColumns: 'repeat(auto-fit, minmax(180px, 1fr))',
          gap: 16,
          marginBottom: 24,
        }}
      >
        {CAPABILITIES.map((item) => (
          <Card
            key={item.index}
            style={{ border: '1px solid var(--color-border-2)' }}
          >
            <div style={{ fontSize: 12, color: 'var(--color-text-3)' }}>{item.index}</div>
            <div style={{ fontSize: 16, fontWeight: 600, marginTop: 8 }}>{item.title}</div>
            <div style={{ fontSize: 12, color: 'var(--color-text-3)', marginTop: 4 }}>
              {item.en}
            </div>
          </Card>
        ))}
      </div>

      <div
        style={{
          display: 'grid',
          gridTemplateColumns: 'minmax(0, 1fr) minmax(0, 1fr)',
          gap: 24,
          border: '1px solid var(--color-border-2)',
          borderRadius: 4,
          padding: 24,
        }}
      >
        <div>
          <Title heading={5} style={{ margin: 0 }}>让业务，从容生长</Title>
          <Paragraph style={{ margin: '8px 0 12px', color: 'var(--color-text-2)' }}>
            从企业官网到业务系统，用适合当前规模的云资源起步，为应用部署和后续扩展留足空间。
          </Paragraph>
          <ul style={{ margin: 0, paddingLeft: 18, color: 'var(--color-text-2)', lineHeight: '26px' }}>
            {GROW_POINTS.map((point) => (
              <li key={point}>{point}</li>
            ))}
          </ul>
          <Link to="/products" style={{ display: 'inline-block', marginTop: 16 }}>
            <Button type="primary">选购国内云服务器</Button>
          </Link>
        </div>
        <div style={{ display: 'grid', gridTemplateColumns: 'repeat(2, 1fr)', gap: 12 }}>
          {RELATED_TILES.map((tile) => (
            <Card key={tile.title} style={{ border: '1px solid var(--color-border-2)' }}>
              <div style={{ fontSize: 14, fontWeight: 600 }}>{tile.title}</div>
              <div style={{ fontSize: 13, color: 'var(--color-text-2)', marginTop: 4 }}>
                {tile.desc}
              </div>
            </Card>
          ))}
        </div>
      </div>
    </Section>
  )
}

/** 行业解决方案：7 个行业卡，说明 + 要点，入口保持旧站的两个去向。 */
function SolutionsSection() {
  return (
    <Section>
      <SectionHead
        title="为千行百业提供全面的解决方案"
        desc="按行业场景组合资源、网络与运维能力，落地路径与产品入口保持一站可达。"
      />

      <div
        style={{
          display: 'grid',
          gridTemplateColumns: 'repeat(auto-fill, minmax(300px, 1fr))',
          gap: 16,
        }}
      >
        {SOLUTIONS.map((solution) => (
          <Card
            key={solution.key}
            title={
              <span>
                <span
                  style={{
                    fontSize: 12,
                    color: 'var(--color-text-3)',
                    border: '1px solid var(--color-border-2)',
                    borderRadius: 2,
                    padding: '1px 6px',
                    marginRight: 8,
                  }}
                >
                  {solution.label}
                </span>
                {solution.title}
              </span>
            }
            style={{ border: '1px solid var(--color-border-2)' }}
          >
            <Paragraph style={{ margin: 0, color: 'var(--color-text-2)', fontSize: 13 }}>
              {solution.description}
            </Paragraph>
            <ul
              style={{
                margin: '12px 0 0',
                paddingLeft: 18,
                fontSize: 13,
                color: 'var(--color-text-2)',
                lineHeight: '24px',
              }}
            >
              {solution.points.map((point) => (
                <li key={point}>{point}</li>
              ))}
            </ul>
            <div style={{ marginTop: 16, display: 'flex', gap: 16, fontSize: 13 }}>
              <Link to="/products">查看方案产品 →</Link>
              <Link to="/help">咨询方案 →</Link>
            </div>
          </Card>
        ))}
      </div>
    </Section>
  )
}

/**
 * 合作伙伴区块。
 *
 * 旧站是 5 行 Logo 条幅跑马灯，图片资产（`/img/website/partners/*.webp`）
 * 尚未迁移到新站。**素材未迁移**，这里只保留区块标题与说明；
 * 不放空 img（裂图），也不编造伙伴名称。
 */
function PartnersSection() {
  return (
    <Section>
      <SectionHead
        title="优质合作伙伴 共建创欧云计算生态"
        desc="以优质资源与服务领航开拓，助力更多企业高效上云。"
      />
      <div
        style={{
          border: '1px dashed var(--color-border-2)',
          borderRadius: 4,
          padding: '24px 16px',
          textAlign: 'center',
          fontSize: 13,
          color: 'var(--color-text-3)',
        }}
      >
        合作伙伴标识素材未迁移
      </div>
    </Section>
  )
}

/**
 * 资讯动态区块。
 *
 * 取 `kind=notice`：旧站首页只展示公告。焦点取置顶（`is_pinned`），否则最新一条；
 * 其余按发布时间倒序。链接指向 `/notices`——公告详情页尚未迁移，
 * 不用 `/notices/{id}` 制造一个会落到通配路由的死链。
 */
function NewsSection() {
  const { data, isPending, isError } = useQuery({
    queryKey: ['www', 'site', 'articles', 'notice', 8],
    queryFn: () => listArticles('notice', { page: 1, page_size: 8 }),
  })

  const items = data?.data ?? []
  const featured: SiteArticleSummary | null =
    items.find((item) => item.is_pinned) ?? items[0] ?? null
  const rest = items.filter((item) => item.id !== featured?.id).slice(0, 6)

  return (
    <Section>
      <SectionHead
        title="资讯动态"
        desc="行业动态、活动公告与产品发布。"
        moreTo="/notices"
      />

      {isPending ? <Spin style={{ display: 'block', margin: '32px auto' }} /> : null}
      {isError ? <Empty description="资讯加载失败，请稍后重试" /> : null}

      {!isPending && !isError ? (
        featured === null ? (
          <Empty description="暂无动态" />
        ) : (
          <div
            style={{
              display: 'grid',
              gridTemplateColumns: 'minmax(0, 1fr) minmax(0, 1fr)',
              gap: 24,
              alignItems: 'start',
            }}
          >
            <Card
              style={{ border: '1px solid var(--color-border-2)' }}
              title={
                <Link to="/notices" style={{ fontSize: 16 }}>
                  {featured.title}
                </Link>
              }
              extra={
                <span style={{ fontSize: 12, color: 'var(--color-text-3)' }}>
                  {formatDate(featured.publish_at ?? featured.updated_at)}
                </span>
              }
            >
              <Paragraph style={{ margin: 0, color: 'var(--color-text-2)' }}>
                {featured.summary ?? '点击查看完整内容。'}
              </Paragraph>
              <Link to="/notices" style={{ display: 'inline-block', marginTop: 12, fontSize: 13 }}>
                阅读全文 →
              </Link>
            </Card>

            <div>
              <div
                style={{
                  display: 'flex',
                  justifyContent: 'space-between',
                  fontSize: 14,
                  fontWeight: 600,
                  paddingBottom: 8,
                  borderBottom: '1px solid var(--color-border-2)',
                }}
              >
                <span>最新公告</span>
                <span style={{ fontWeight: 400, color: 'var(--color-text-3)' }}>
                  {rest.length} 条
                </span>
              </div>
              {rest.length === 0 ? (
                <div style={{ padding: '16px 0', fontSize: 13, color: 'var(--color-text-3)' }}>
                  暂无更多公告
                </div>
              ) : (
                <ul style={{ listStyle: 'none', margin: 0, padding: 0 }}>
                  {rest.map((item) => (
                    <li
                      key={item.id}
                      style={{
                        display: 'flex',
                        gap: 12,
                        padding: '10px 0',
                        borderBottom: '1px solid var(--color-border-2)',
                        fontSize: 13,
                      }}
                    >
                      <span
                        style={{
                          color: 'var(--color-text-3)',
                          whiteSpace: 'nowrap',
                          fontVariantNumeric: 'tabular-nums',
                        }}
                      >
                        {formatDate(item.publish_at ?? item.updated_at)}
                      </span>
                      <Link to="/notices" style={{ color: 'var(--color-text-1)' }}>
                        {item.title}
                      </Link>
                    </li>
                  ))}
                </ul>
              )}
            </div>
          </div>
        )
      ) : null}
    </Section>
  )
}

/** 注册引导条：跳用户中心注册页（异域部署时由 consoleUrl 拼源站）。 */
function RegisterSection() {
  return (
    <Section divider={false}>
      <div
        style={{
          display: 'flex',
          alignItems: 'center',
          justifyContent: 'space-between',
          gap: 16,
          flexWrap: 'wrap',
          border: '1px solid var(--color-border-2)',
          borderRadius: 4,
          padding: '20px 24px',
        }}
      >
        <Title heading={5} style={{ margin: 0 }}>
          现在注册，开启您的互联网高速稳定之旅！
        </Title>
        <a href={consoleUrl('/client/register')} target="_blank" rel="noopener noreferrer">
          <Button type="primary">立即注册</Button>
        </a>
      </div>
    </Section>
  )
}

/**
 * 首页。
 *
 * 旧站在 `/v2/site/home` 失败时显示整页错误条。新站没有聚合接口，
 * 各区块自带空态；这里不再造一个跨区块的错误条——加载失败就在对应区块内说明，
 * 避免「产品挂了却提示整页网络故障」。
 */
export function HomePage() {
  return (
    <div>
      <HeroSection />
      <ProductSection />
      <GlobalNetworkSection />
      <CapabilitiesSection />
      <SolutionsSection />
      <PartnersSection />
      <NewsSection />
      <RegisterSection />
    </div>
  )
}
