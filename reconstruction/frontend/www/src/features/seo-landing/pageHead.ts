import { useEffect } from 'react'

import type { SeoLandingPageData } from './data/types'
import { pathOf } from './data/types'

/**
 * 落地页的 `<head>` 同步：标题、description、keywords、canonical 与 JSON-LD。
 *
 * 为什么不用 `<title>` / `<meta>` 直接写在 JSX 里：新站 `index.html` 是静态壳，
 * 5 条落地页共用同一个壳；React 19 虽然会提升 `<title>` / `<meta>`，但
 * 路由切换时旧节点是否移除取决于是否在同一棵树里，验证成本高。这里沿用旧站
 * `utils/pageMeta.js` 的做法——按 id 更新 `document.head` 里的单例节点，
 * 组件卸载时移除，语义确定。
 *
 * 只处理本域需要的字段，不做「全站 meta 框架」；接通用的 meta 体系时，
 * 本文件可以收敛成对该体系的调用。
 */

/** 站点公网地址（canonical / JSON-LD 的绝对 URL 前缀）。 */
const DEFAULT_SITE_URL = 'https://www.coyjs.cn'

const SITE_NAME = '创欧云'
const SITE_LANGUAGE = 'zh-CN'

const FAQ_SCRIPT_ID = 'seo-landing-faq-structured-data'
const PAGE_SCRIPT_ID = 'seo-landing-structured-data'

/** 只接受 http(s) 绝对地址，其余回落默认值：环境变量是构建期外部输入。 */
function resolveSiteUrl(): string {
  const raw = (import.meta.env.VITE_PUBLIC_SITE_URL ?? '').trim().replace(/\/+$/, '')
  if (raw === '') return DEFAULT_SITE_URL
  try {
    const url = new URL(raw)
    if (url.protocol !== 'http:' && url.protocol !== 'https:') return DEFAULT_SITE_URL
    return url.origin
  } catch {
    return DEFAULT_SITE_URL
  }
}

function absoluteUrl(siteUrl: string, path: string): string {
  return `${siteUrl}${path.startsWith('/') ? path : `/${path}`}`
}

/** 写入（或复用）一个 `meta[name=...]` 节点。 */
function writeMeta(name: string, content: string): void {
  let node = document.head.querySelector<HTMLMetaElement>(`meta[name="${name}"]`)
  if (node === null) {
    node = document.createElement('meta')
    node.setAttribute('name', name)
    document.head.appendChild(node)
  }
  node.setAttribute('content', content)
}

/** 写入 canonical 链接。 */
function writeCanonical(href: string): void {
  let node = document.head.querySelector<HTMLLinkElement>('link[rel="canonical"]')
  if (node === null) {
    node = document.createElement('link')
    node.setAttribute('rel', 'canonical')
    document.head.appendChild(node)
  }
  node.setAttribute('href', href)
}

/** 仅当节点的值仍是我们写入的值时才移除，避免抹掉别人（如将来的全站 meta 层）写的节点。 */
function removeMetaIfUnchanged(name: string, expected: string): void {
  const node = document.head.querySelector<HTMLMetaElement>(`meta[name="${name}"]`)
  if (node !== null && node.getAttribute('content') === expected) node.remove()
}

function removeCanonicalIfUnchanged(expected: string): void {
  const node = document.head.querySelector<HTMLLinkElement>('link[rel="canonical"]')
  if (node !== null && node.getAttribute('href') === expected) node.remove()
}

/** 写入/更新一段 JSON-LD；内容为空时移除节点。 */
function writeStructuredData(id: string, data: unknown): void {
  let node = document.getElementById(id)
  if (data === null) {
    if (node !== null) node.remove()
    return
  }
  if (node === null) {
    node = document.createElement('script')
    node.id = id
    node.setAttribute('type', 'application/ld+json')
    document.head.appendChild(node)
  }
  node.textContent = JSON.stringify(data)
}

/**
 * 页面级结构化数据：Organization / WebSite / WebPage / BreadcrumbList。
 * 与旧站 `data/seoLandingMeta.js` 的 `buildSeoLandingStructuredData` 对齐：
 * 字段与层级一致，只是由 JS 对象换成带类型的函数。
 */
function buildPageStructuredData(page: SeoLandingPageData, siteUrl: string): unknown[] {
  const homeUrl = `${siteUrl}/`
  const pageUrl = absoluteUrl(siteUrl, pathOf(page.slug))
  const organizationId = `${siteUrl}/#organization`
  const websiteId = `${siteUrl}/#website`

  return [
    {
      '@context': 'https://schema.org',
      '@type': 'Organization',
      '@id': organizationId,
      name: SITE_NAME,
      url: homeUrl,
      logo: absoluteUrl(siteUrl, '/branding/logo1.svg'),
    },
    {
      '@context': 'https://schema.org',
      '@type': 'WebSite',
      '@id': websiteId,
      name: SITE_NAME,
      url: homeUrl,
      inLanguage: SITE_LANGUAGE,
      publisher: { '@id': organizationId },
    },
    {
      '@context': 'https://schema.org',
      '@type': 'WebPage',
      '@id': `${pageUrl}#webpage`,
      url: pageUrl,
      name: page.title,
      headline: page.hero.title,
      description: page.description,
      keywords: page.keywords,
      inLanguage: SITE_LANGUAGE,
      isPartOf: { '@id': websiteId },
      about: {
        '@type': 'Service',
        name: page.keyword,
        description: page.hero.summary,
        provider: { '@id': organizationId },
      },
    },
    {
      '@context': 'https://schema.org',
      '@type': 'BreadcrumbList',
      itemListElement: [
        { '@type': 'ListItem', position: 1, name: '首页', item: homeUrl },
        {
          '@type': 'ListItem',
          position: 2,
          name: '产品与服务',
          item: absoluteUrl(siteUrl, '/products'),
        },
        { '@type': 'ListItem', position: 3, name: page.keyword, item: pageUrl },
      ],
    },
  ]
}

/** FAQPage 结构化数据（Google 对 FAQ 富结果的要求：主问答成对且非空）。 */
function buildFaqStructuredData(page: SeoLandingPageData): Record<string, unknown> | null {
  const items = page.faqs
    .filter((faq) => faq.question !== '' && faq.answer !== '')
    .slice(0, 6)
    .map((faq) => ({
      '@type': 'Question',
      name: faq.question,
      acceptedAnswer: { '@type': 'Answer', text: faq.answer },
    }))
  if (items.length === 0) return null
  return { '@context': 'https://schema.org', '@type': 'FAQPage', mainEntity: items }
}

/**
 * 应用一条落地页的 head 元数据；返回清理函数（切换路由时移除 JSON-LD）。
 *
 * 标题沿用旧站口径：数据里的 title 已含品牌名，直接作为 `document.title`。
 */
export function applySeoLandingHead(page: SeoLandingPageData): () => void {
  const siteUrl = resolveSiteUrl()
  const canonical = absoluteUrl(siteUrl, pathOf(page.slug))

  document.title = page.title
  writeMeta('description', page.description)
  writeMeta('keywords', page.keywords)
  writeCanonical(canonical)
  writeStructuredData(PAGE_SCRIPT_ID, buildPageStructuredData(page, siteUrl))
  writeStructuredData(FAQ_SCRIPT_ID, buildFaqStructuredData(page))

  return () => {
    writeStructuredData(PAGE_SCRIPT_ID, null)
    writeStructuredData(FAQ_SCRIPT_ID, null)
    // meta / canonical 也一起清：不清的话，从落地页跳到产品页后
    // canonical 仍指向落地页，搜索引擎会把产品页当成落地页的副本。
    // 只在值仍是本页写入的值时才删，不误删其它页面后续写入的同名节点。
    removeMetaIfUnchanged('description', page.description)
    removeMetaIfUnchanged('keywords', page.keywords)
    removeCanonicalIfUnchanged(canonical)
  }
}

/** 在组件挂载/数据变化时同步 head，卸载时清理 JSON-LD。 */
export function useSeoLandingHead(page: SeoLandingPageData): void {
  useEffect(() => applySeoLandingHead(page), [page])
}
