import { useMemo } from 'react'
import type { ReactNode } from 'react'
import {
  Alert,
  Button,
  Empty,
  Pagination,
  Skeleton,
  Space,
  Tag,
  Typography,
} from '@arco-design/web-react'
import { useQuery } from '@tanstack/react-query'
import { Link, useNavigate, useParams, useSearchParams } from 'react-router'

import { ApiError } from '@/api/problem'
import {
  getArticle,
  listArticleCategories,
  listArticles,
} from '@/features/site/api'
import type {
  ArticleKind,
  SiteArticleCategory,
  SiteArticleSummary,
} from '@/features/site/api'

/**
 * 公告 / 帮助两套内容栏目的公共实现。
 *
 * 为什么两套栏目共用一份：旧站 `pages/website/content/ContentListPage.vue` 与
 * `ContentDetailPage.vue` 就是「一个组件 + 一份 contentConfig」，公告与帮助只在
 * 标题、空态、时间字段名与路由前缀上不同。拆成两份会立刻开始漂移。
 *
 * 与旧站的口径差异（都由新后端契约决定，不是视觉取舍）：
 *   1. **没有搜索框**：旧站把 `keyword` 传给列表接口，新后端 `/site/articles`
 *      只接受 kind / category_id / page / page_size。前端无法做全量搜索，
 *      只过滤当前页会让「搜不到」变成谎话，因此先不摆一个无效输入框。
 *   2. **没有「热门文章」排序**：旧站用 `/site/content/overview` 的概览数据
 *      按 view_count 排序，新后端没有该接口；侧栏改为「最近更新」，
 *      直接取列表第一页，不伪造浏览量排序。
 *   3. **详情按 slug 取**：旧站 `/notices/:id` 传的是数字 ID，新接口是
 *      `/site/articles/{slug}`。URL 形状保持不变，段值改为 slug。
 */

interface ContentConfig {
  pageTitle: string
  detailTitle: string
  heroDescription: string
  emptyText: string
  allCategoryLabel: string
  secondaryTitle: string
  categoryTitle: string
  timeLabel: string
  routeBasePath: string
  shortcuts: readonly { readonly label: string; readonly to: string }[]
}

const CONFIG: Record<ArticleKind, ContentConfig> = {
  notice: {
    pageTitle: '官方公告',
    detailTitle: '公告详情',
    heroDescription: '查看平台最新通知、维护公告、产品更新与重要业务提醒。',
    emptyText: '暂无公告内容',
    allCategoryLabel: '所有分类',
    secondaryTitle: '最新活动',
    categoryTitle: '公告分类',
    timeLabel: '发布时间',
    routeBasePath: '/notices',
    shortcuts: [
      { label: '新闻动态', to: '/notices' },
      { label: '文档中心', to: '/help' },
      { label: '产品目录', to: '/products' },
    ],
  },
  help: {
    pageTitle: '帮助中心',
    detailTitle: '帮助详情',
    heroDescription: '快速查找购买、支付、续费、实例管理等常见操作指引。',
    emptyText: '暂无帮助内容',
    allCategoryLabel: '全部分类',
    secondaryTitle: '最近更新',
    categoryTitle: '帮助分类',
    timeLabel: '更新时间',
    routeBasePath: '/help',
    shortcuts: [
      { label: '文档中心', to: '/help' },
      { label: '新闻动态', to: '/notices' },
      { label: '产品目录', to: '/products' },
    ],
  },
}

/** 后端时间（RFC 3339）→ `YYYY-MM-DD`；缺失/非法显示 `--`，不透传原始串。 */
function formatDate(value: string | null): string {
  if (value === null || value === '') return '--'
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return '--'
  const pad = (n: number): string => String(n).padStart(2, '0')
  return `${String(date.getFullYear())}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}`
}

/** 分类树 → 扁平列表。选择项必须与文章的 `category_id` 精确对应，所以子分类也单列。 */
function flattenCategories(nodes: readonly SiteArticleCategory[]): SiteArticleCategory[] {
  const out: SiteArticleCategory[] = []
  const walk = (node: SiteArticleCategory): void => {
    out.push(node)
    node.children.forEach(walk)
  }
  nodes.forEach(walk)
  return out
}

/** RFC 9457 错误展示（本域自带一份，避免跨 feature import）。 */
function ProblemAlert({ error }: { error: unknown }): ReactNode {
  if (!(error instanceof ApiError)) {
    return (
      <Alert
        type="error"
        showIcon
        title="内容加载失败"
        content={error instanceof Error ? error.message : '请稍后重试'}
      />
    )
  }
  return (
    <Alert
      type="error"
      showIcon
      title={error.problem.title}
      content={error.problem.detail ?? '请稍后重试'}
    />
  )
}

/** 转义五个 HTML 元字符。markdown 渲染**先转义再拼标签**，注入的标签只会显示为文本。 */
function escapeHtml(text: string): string {
  return text
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;')
}

interface Heading {
  id: string
  label: string
  level: number
}

/**
 * 极简 Markdown → HTML。
 *
 * 为什么自己写而不是引 markdown-it：官网 `package.json` 不在本批可改范围，
 * 内容又需要可读的标题/列表/代码块。这里只实现旧站正文实际用到的子集
 * （标题、加粗、行内代码、代码块、有序/无序列表、引用、分隔线、链接）。
 *
 * 安全边界：
 *   1. 先对整段源文本做 HTML 转义，再拼装白名单标签，因此正文里的
 *      `<script>` / `onclick` 只会作为文字显示；
 *   2. 链接只接受 `http(s)://`，`javascript:` / `data:` 不会进入 href。
 * 正文由管理端录入，仍按不可信输入处理。
 */
function renderMarkdown(source: string): { html: string; headings: Heading[] } {
  const lines = source.replace(/\r\n?/g, '\n').split('\n')
  const out: string[] = []
  const headings: Heading[] = []
  let index = 0

  const inline = (text: string): string => {
    // text 已经过 escapeHtml；这里的替换只插入安全的行内标签
    return text
      .replace(/\*\*([^*]+)\*\*/g, '<strong>$1</strong>')
      .replace(/`([^`]+)`/g, '<code>$1</code>')
      .replace(
        /\[([^\]]+)\]\((https?:\/\/[^\s)]+)\)/g,
        '<a href="$2" target="_blank" rel="noopener noreferrer">$1</a>',
      )
  }

  const isBlockStart = (line: string): boolean =>
    /^(#{1,6}\s|```|>\s?|[-*+]\s|\d+\.\s)/.test(line) || line.trim() === ''

  while (index < lines.length) {
    const line = lines[index] ?? ''
    const trimmed = line.trim()

    if (trimmed === '') {
      index += 1
      continue
    }

    // 代码块：围栏内的内容不再做任何替换（只保留转义结果）
    if (trimmed.startsWith('```')) {
      index += 1
      const body: string[] = []
      while (index < lines.length && !(lines[index] ?? '').trim().startsWith('```')) {
        body.push(escapeHtml(lines[index] ?? ''))
        index += 1
      }
      index += 1 // 跳过结束围栏
      out.push(`<pre><code>${body.join('\n')}</code></pre>`)
      continue
    }

    const heading = /^(#{1,6})\s+(.*)$/.exec(trimmed)
    if (heading !== null) {
      const level = heading[1]?.length ?? 1
      const label = heading[2] ?? ''
      // 正文 h1 降级为 h2：页面自身已有 h1，避免同页出现两个一级标题
      const tag = Math.min(5, Math.max(2, level + 1))
      const id = `content-heading-${String(headings.length + 1)}`
      headings.push({ id, label: label.replace(/\*\*/g, ''), level: tag })
      out.push(`<h${String(tag)} id="${id}">${inline(escapeHtml(label))}</h${String(tag)}>`)
      index += 1
      continue
    }

    if (/^(-{3,}|\*{3,})$/.test(trimmed)) {
      out.push('<hr />')
      index += 1
      continue
    }

    if (trimmed.startsWith('>')) {
      const body: string[] = []
      while (index < lines.length && (lines[index] ?? '').trim().startsWith('>')) {
        body.push(inline(escapeHtml((lines[index] ?? '').replace(/^\s*>\s?/, ''))))
        index += 1
      }
      out.push(`<blockquote>${body.join('<br />')}</blockquote>`)
      continue
    }

    const listMatch = /^([-*+]|\d+\.)\s+/.exec(trimmed)
    if (listMatch !== null) {
      const ordered = /\d+\./.test(listMatch[1] ?? '')
      const items: string[] = []
      while (index < lines.length) {
        const current = (lines[index] ?? '').trim()
        const match = /^([-*+]|\d+\.)\s+(.*)$/.exec(current)
        if (match === null) break
        if (/\d+\./.test(match[1] ?? '') !== ordered) break
        items.push(`<li>${inline(escapeHtml(match[2] ?? ''))}</li>`)
        index += 1
      }
      const tag = ordered ? 'ol' : 'ul'
      out.push(`<${tag}>${items.join('')}</${tag}>`)
      continue
    }

    // 段落：直到空行或下一个块级起始；单换行按 `<br />` 处理（旧站 breaks: true）
    const paragraph: string[] = []
    while (index < lines.length && !isBlockStart(lines[index] ?? '')) {
      paragraph.push(inline(escapeHtml((lines[index] ?? '').trim())))
      index += 1
    }
    if (paragraph.length > 0) out.push(`<p>${paragraph.join('<br />')}</p>`)
  }

  return { html: out.join('\n'), headings }
}

/** 正文样式：只做可读性，不加装饰（平实方向）。 */
const CONTENT_CSS = `
.www-content-body { line-height: 1.85; color: var(--color-text-1); word-break: break-word; }
.www-content-body h2, .www-content-body h3, .www-content-body h4, .www-content-body h5 { margin: 24px 0 10px; }
.www-content-body p { margin: 12px 0; }
.www-content-body ul, .www-content-body ol { margin: 12px 0; padding-left: 22px; }
.www-content-body pre { margin: 12px 0; padding: 12px; overflow: auto; background: var(--color-fill-2); border-radius: 2px; }
.www-content-body code { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 13px; }
.www-content-body blockquote { margin: 12px 0; padding-left: 12px; border-left: 3px solid var(--color-border-2); color: var(--color-text-2); }
.www-content-body hr { margin: 20px 0; border: 0; border-top: 1px solid var(--color-border-2); }
.www-content-layout { display: grid; grid-template-columns: minmax(0, 1fr) 260px; gap: 32px; align-items: start; }
.www-content-tabs { display: flex; flex-wrap: wrap; gap: 8px; }
@media (max-width: 768px) {
  .www-content-layout { grid-template-columns: minmax(0, 1fr); }
}
`

/** 侧栏外壳：标题 + 内容，用 1px 分隔线而不是卡片阴影。 */
function SidebarBlock({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section
      aria-label={title}
      style={{ border: '1px solid var(--color-border-2)', padding: 16 }}
    >
      <div style={{ fontSize: 14, fontWeight: 600, marginBottom: 12 }}>{title}</div>
      {children}
    </section>
  )
}

/** 侧栏快捷入口：对应旧站 contentConfig 的 shortcuts。 */
function Shortcuts({ shortcuts }: { shortcuts: ContentConfig['shortcuts'] }) {
  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 8, fontSize: 13 }}>
      {shortcuts.map((item) => (
        <Link key={item.to} to={item.to}>
          {item.label}
        </Link>
      ))}
    </div>
  )
}

/** 分类侧栏（详情页）：点击回到列表并带上分类。 */
function CategoryNav({
  categories,
  activeId,
  basePath,
  title,
}: {
  categories: readonly SiteArticleCategory[]
  activeId: string | null
  basePath: string
  title: string
}) {
  return (
    <SidebarBlock title={title}>
      {categories.length === 0 ? (
        <span style={{ fontSize: 13, color: 'var(--color-text-3)' }}>暂无分类</span>
      ) : (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 6, fontSize: 13 }}>
          {categories.map((item) => (
            <Link
              key={item.id}
              to={`${basePath}?category=${encodeURIComponent(item.id)}`}
              aria-current={activeId === item.id ? 'page' : undefined}
              style={{
                color: activeId === item.id ? 'var(--color-text-1)' : 'var(--color-text-2)',
                fontWeight: activeId === item.id ? 600 : 400,
              }}
            >
              {item.name}
            </Link>
          ))}
        </div>
      )}
    </SidebarBlock>
  )
}

/** 列表行：标题 → 摘要 → 分类 / 时间 / 浏览量。 */
function ArticleRow({ article, kind, categoryFallback }: {
  article: SiteArticleSummary
  kind: ArticleKind
  categoryFallback: string
}) {
  return (
    <article style={{ padding: '16px 0', borderBottom: '1px solid var(--color-border-2)' }}>
      <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
        <Link
          to={`${CONFIG[kind].routeBasePath}/${encodeURIComponent(article.slug)}`}
          style={{ fontSize: 16, fontWeight: 500, color: 'var(--color-text-1)' }}
        >
          {article.title}
        </Link>
        {article.is_pinned ? <Tag color="arcoblue">置顶</Tag> : null}
      </div>
      {article.summary !== null && article.summary !== '' ? (
        <Typography.Paragraph
          style={{ margin: '8px 0 0', color: 'var(--color-text-2)', fontSize: 13 }}
        >
          {article.summary}
        </Typography.Paragraph>
      ) : null}
      <div
        style={{
          marginTop: 8,
          display: 'flex',
          gap: 16,
          flexWrap: 'wrap',
          fontSize: 12,
          color: 'var(--color-text-3)',
        }}
      >
        <span>{article.category_name ?? categoryFallback}</span>
        <span>{formatDate(article.publish_at ?? article.created_at)}</span>
        <span>浏览量：{article.view_count}</span>
      </div>
    </article>
  )
}

/** 公告 / 帮助列表页。 */
export function ContentListPage({ kind }: { kind: ArticleKind }) {
  const config = CONFIG[kind]
  const navigate = useNavigate()
  const [searchParams, setSearchParams] = useSearchParams()

  const rawCategory = searchParams.get('category')
  const categoryId = rawCategory === null || rawCategory === '' ? null : rawCategory
  const parsedPage = Number.parseInt(searchParams.get('page') ?? '1', 10)
  const page = Number.isInteger(parsedPage) && parsedPage > 0 ? parsedPage : 1

  const listQuery = useQuery({
    queryKey: ['www', 'content', kind, categoryId, page],
    queryFn: () =>
      listArticles(kind, {
        page,
        ...(categoryId === null ? {} : { category_id: categoryId }),
      }),
  })
  const categoriesQuery = useQuery({
    queryKey: ['www', 'content-categories'],
    queryFn: listArticleCategories,
  })
  // 侧栏「最近更新」：列表接口已按置顶/排序/发布时间排序，取首页 5 条即可
  const recentQuery = useQuery({
    queryKey: ['www', 'content', 'recent', kind],
    queryFn: () => listArticles(kind, { page: 1, page_size: 5 }),
  })

  const categories = useMemo(
    () => flattenCategories(categoriesQuery.data?.[kind] ?? []),
    [categoriesQuery.data, kind],
  )
  const articles = listQuery.data?.data ?? []

  const selectCategory = (next: string | null): void => {
    // 换分类必须回到第 1 页：第 3 页在更窄的分类下多半是空页
    setSearchParams(next === null ? {} : { category: next })
  }

  const activeCategory = categories.find((item) => item.id === categoryId)
  const categoryLabel = activeCategory?.name ?? config.allCategoryLabel

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 20 }}>
      <style>{CONTENT_CSS}</style>

      <header>
        <Typography.Title heading={4} style={{ margin: 0 }}>
          {config.pageTitle}
        </Typography.Title>
        <Typography.Paragraph style={{ margin: '6px 0 0', color: 'var(--color-text-2)' }}>
          {config.heroDescription}
        </Typography.Paragraph>
      </header>

      <div className="www-content-layout">
        <section aria-label={config.pageTitle} style={{ minWidth: 0 }}>
          <div className="www-content-tabs" style={{ marginBottom: 8 }}>
            <Button
              size="small"
              type={categoryId === null ? 'primary' : 'text'}
              aria-pressed={categoryId === null}
              onClick={() => {
                selectCategory(null)
              }}
            >
              {config.allCategoryLabel}
            </Button>
            {categories.map((item) => (
              <Button
                key={item.id}
                size="small"
                type={categoryId === item.id ? 'primary' : 'text'}
                aria-pressed={categoryId === item.id}
                onClick={() => {
                  selectCategory(item.id)
                }}
              >
                {item.name}
              </Button>
            ))}
          </div>

          {listQuery.isPending ? (
            <Skeleton animation text={{ rows: 8, width: ['60%', '90%', '80%', '50%', '85%', '70%', '40%', '75%'] }} />
          ) : null}

          {listQuery.isError ? <ProblemAlert error={listQuery.error} /> : null}

          {listQuery.isSuccess ? (
            articles.length === 0 ? (
              <div>
                <Empty description={config.emptyText} />
                <Space style={{ marginTop: 12 }}>
                  {categoryId === null ? null : (
                    <Button
                      onClick={() => {
                        selectCategory(null)
                      }}
                    >
                      查看全部分类
                    </Button>
                  )}
                  <Button
                    type="primary"
                    onClick={() => {
                      void navigate('/products')
                    }}
                  >
                    查看产品
                  </Button>
                </Space>
              </div>
            ) : (
              <>
                {articles.map((article) => (
                  <ArticleRow
                    key={article.id}
                    article={article}
                    kind={kind}
                    categoryFallback={categoryLabel}
                  />
                ))}
                <div style={{ marginTop: 16, display: 'flex', justifyContent: 'flex-end' }}>
                  <Pagination
                    current={listQuery.data.meta.page}
                    pageSize={listQuery.data.meta.page_size}
                    total={listQuery.data.meta.total}
                    showTotal
                    sizeCanChange={false}
                    onChange={(nextPage) => {
                      const next: Record<string, string> = { page: String(nextPage) }
                      if (categoryId !== null) next.category = categoryId
                      setSearchParams(next)
                    }}
                  />
                </div>
              </>
            )
          ) : null}
        </section>

        <aside style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
          <SidebarBlock title="更多栏目">
            <Shortcuts shortcuts={config.shortcuts} />
          </SidebarBlock>

          <SidebarBlock title={config.secondaryTitle}>
            {recentQuery.isPending ? (
              <span style={{ fontSize: 13, color: 'var(--color-text-3)' }}>加载中…</span>
            ) : null}
            {recentQuery.isError ? (
              <span style={{ fontSize: 13, color: 'var(--color-text-3)' }}>加载失败</span>
            ) : null}
            {recentQuery.isSuccess ? (
              recentQuery.data.data.length === 0 ? (
                <span style={{ fontSize: 13, color: 'var(--color-text-3)' }}>暂无数据</span>
              ) : (
                <div style={{ display: 'flex', flexDirection: 'column', gap: 8, fontSize: 13 }}>
                  {recentQuery.data.data.map((item) => (
                    <Link
                      key={item.id}
                      to={`${config.routeBasePath}/${encodeURIComponent(item.slug)}`}
                      style={{ color: 'var(--color-text-2)' }}
                    >
                      {item.title}
                    </Link>
                  ))}
                </div>
              )
            ) : null}
          </SidebarBlock>
        </aside>
      </div>
    </div>
  )
}

/** 公告 / 帮助详情页。 */
export function ContentDetailPage({ kind }: { kind: ArticleKind }) {
  const config = CONFIG[kind]
  const params = useParams<{ id: string }>()
  // 路径段沿用旧站 `:id` 形状，值实际是后端 `/site/articles/{slug}` 的 slug
  const slug = params.id ?? ''

  const articleQuery = useQuery({
    queryKey: ['www', 'content-detail', kind, slug],
    queryFn: () => getArticle(slug),
    enabled: slug !== '',
  })
  const categoriesQuery = useQuery({
    queryKey: ['www', 'content-categories'],
    queryFn: listArticleCategories,
  })

  const categories = useMemo(
    () => flattenCategories(categoriesQuery.data?.[kind] ?? []),
    [categoriesQuery.data, kind],
  )
  const article = articleQuery.data
  const rendered = useMemo(() => renderMarkdown(article?.content ?? ''), [article?.content])

  if (slug === '') {
    return <Alert type="error" showIcon title="缺少内容标识" />
  }

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <style>{CONTENT_CSS}</style>

      <nav aria-label="面包屑" style={{ fontSize: 13, display: 'flex', gap: 8, flexWrap: 'wrap' }}>
        <Link to={config.routeBasePath}>{config.pageTitle}</Link>
        <span style={{ color: 'var(--color-text-3)' }}>/</span>
        {/* 有分类就链到该分类的列表，没有就退化为纯文本（不造一个指向全量的假分类链接） */}
        {article?.category_id != null ? (
          <Link to={`${config.routeBasePath}?category=${encodeURIComponent(article.category_id)}`}>
            {article.category_name ?? config.categoryTitle}
          </Link>
        ) : (
          <span style={{ color: 'var(--color-text-3)' }}>
            {article?.category_name ?? config.categoryTitle}
          </span>
        )}
        <span style={{ color: 'var(--color-text-3)' }}>/</span>
        <span aria-current="page" style={{ color: 'var(--color-text-2)' }}>
          {article?.title ?? config.detailTitle}
        </span>
      </nav>

      <div className="www-content-layout">
        <section style={{ minWidth: 0 }}>
          {articleQuery.isPending ? <Skeleton animation text={{ rows: 10 }} /> : null}
          {articleQuery.isError ? (
            <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
              <ProblemAlert error={articleQuery.error} />
              <Link to={config.routeBasePath}>
                <Button>返回{config.pageTitle}</Button>
              </Link>
            </div>
          ) : null}

          {article !== undefined ? (
            <article>
              <Typography.Title heading={4} style={{ margin: 0 }}>
                {article.title}
              </Typography.Title>
              <div
                style={{
                  margin: '10px 0 0',
                  display: 'flex',
                  gap: 16,
                  flexWrap: 'wrap',
                  fontSize: 12,
                  color: 'var(--color-text-3)',
                }}
              >
                <span>分类：{article.category_name ?? '未分类'}</span>
                <span>
                  {config.timeLabel}：{formatDate(article.publish_at ?? article.updated_at ?? article.created_at)}
                </span>
                <span>阅读量：{article.view_count}</span>
              </div>
              <div style={{ borderTop: '1px solid var(--color-border-2)', margin: '16px 0' }} />
              {/*
                内容来自管理端录入的 Markdown：renderMarkdown 先转义 HTML，再只拼
                白名单标签，链接仅允许 http(s)。因此这里不是「信任的 HTML 直插」。
              */}
              <div
                className="www-content-body"
                dangerouslySetInnerHTML={{ __html: rendered.html }}
              />
            </article>
          ) : null}
        </section>

        <aside style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
          <CategoryNav
            categories={categories}
            activeId={article?.category_id ?? null}
            basePath={config.routeBasePath}
            title={config.categoryTitle}
          />

          {rendered.headings.length > 1 ? (
            <SidebarBlock title="目录结构">
              <div style={{ display: 'flex', flexDirection: 'column', gap: 6, fontSize: 13 }}>
                {rendered.headings.map((heading) => (
                  <a
                    key={heading.id}
                    href={`#${heading.id}`}
                    style={{
                      color: 'var(--color-text-2)',
                      paddingLeft: (heading.level - 2) * 12,
                    }}
                  >
                    {heading.label}
                  </a>
                ))}
              </div>
            </SidebarBlock>
          ) : null}
        </aside>
      </div>
    </div>
  )
}
