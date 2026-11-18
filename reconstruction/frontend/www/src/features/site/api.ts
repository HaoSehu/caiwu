import { getJSON } from '@/api/client'
import type { Page } from '@/api/client'

/**
 * 官网（公开站）数据访问层。
 *
 * 契约来源：**后端代码**，不是 `api/openapi.yaml`。
 * 两者当前不一致（例如商品：handler 给 `pricing_cents` + `remark`，OpenAPI 给
 * `price_from_cents` + `summary`）。官网是展示面，宁可对着实际响应写类型，
 * 也不照 OpenAPI 声明——按 OpenAPI 读会得到 undefined，价格格式化直接抛错白屏。
 *
 * 官网是**匿名站点**：这些接口都在 `/api/v1/site/*`，服务端不读 claims。
 * 本层只负责路径与类型，不做字段转换，也不做缓存（TanStack Query 负责）。
 */

/** 分页参数（服务端约束：page ≥ 1，page_size 1..100，默认 20）。 */
export interface ListParams {
  page?: number
  page_size?: number
}

/**
 * `GET /api/v1/site/products` 的列表项，逐字对照
 * `internal/catalog/http.go` 的 `productResponse`。
 */
export interface SiteProduct {
  /** 对外 ID 一律字符串（后端 uint64，JS number 在 2^53 以上会静默丢精度） */
  id: string
  name: string
  group_id: string | null
  /** 产品类型码，如 `cloud_server` */
  product_type: string
  service_type: string | null
  console_template: string
  purchase_template_key: string | null
  display_name: string | null
  remark: string | null
  /** 各计费周期价格，**整数分**；键为 `BillingCycle` 值（monthly / annually …） */
  pricing_cents: Record<string, number>
  /** 开户费，**整数分** */
  setup_fee_cents: number
  /** 库存；-1 表示不限（与建表注释一致） */
  stock: number
  status: string
  sort_order: number
  auto_setup: boolean
  /**
   * 配置项原始 JSON（后端 `json.RawMessage`，形态未固化）。
   *
   * 用 `unknown` 而不是 `any`：调用方必须先窄化再读字段，
   * 否则就是「按猜测的字段名取值」——正是要避免的写法。
   */
  config_options?: unknown
  /** 购买前置条件的原始 JSON，同上 */
  purchase_requires?: unknown
}

/** `GET /api/v1/site/product-groups` 的响应信封（不是分页，没有 data/meta）。 */
export interface SiteProductGroupTree {
  groups: SiteProductGroup[]
}

/**
 * 三级商品分组节点（`groupNodeResponse`）。
 *
 * `children` 后端保证非 null（叶子是 `[]`），因此这里不声明可选。
 */
export interface SiteProductGroup {
  id: string
  level: number
  parent_id: string | null
  code: string | null
  product_type: string | null
  name: string
  slug: string | null
  description: string | null
  icon: string | null
  banner_image: string | null
  sort_order: number
  visible: boolean
  /** 系统内置分组（运营不可删） */
  system: boolean
  children: SiteProductGroup[]
}

/** 内容类型：公告与帮助是两套独立导航，服务端要求显式指定，不猜默认值。 */
export type ArticleKind = 'notice' | 'help'

/** `GET /api/v1/site/articles` 的列表项（`publicArticleSummaryDTO`，不含正文）。 */
export interface SiteArticleSummary {
  id: string
  kind: ArticleKind
  category_id: string | null
  category_name: string | null
  title: string
  slug: string
  summary: string | null
  cover_image: string | null
  is_pinned: boolean
  is_recommended: boolean
  sort_order: number
  view_count: number
  /** RFC 3339；未到发布时刻时为 null */
  publish_at: string | null
  created_at: string | null
  updated_at: string | null
}

/** `GET /api/v1/site/articles/{slug}` 的详情（`publicArticleDetailDTO`）。 */
export interface SiteArticleDetail extends SiteArticleSummary {
  /** 正文（Markdown/HTML 形态由内容管理端决定，渲染前需按场景处理） */
  content: string
  keywords: string | null
  require_reread_at: string | null
}

/** 文章分类树节点（`categoryNodeDTO`）。 */
export interface SiteArticleCategory {
  id: string
  kind: ArticleKind
  name: string
  slug: string
  description: string | null
  sort_order: number
  parent_id: string | null
  children: SiteArticleCategory[]
}

/** `GET /api/v1/site/article-categories`：按类型分两棵根列表。 */
export interface SiteArticleCategories {
  notice: SiteArticleCategory[]
  help: SiteArticleCategory[]
}

/** 公告/帮助列表的查询参数（`category_id` 为空表示不过滤）。 */
export interface ListArticlesParams extends ListParams {
  category_id?: string
}

/** 商品列表（只含上架商品）。 */
export function listProducts(params: ListParams = {}): Promise<Page<SiteProduct>> {
  return getJSON<Page<SiteProduct>>('/api/v1/site/products', {
    page: params.page,
    page_size: params.page_size,
  })
}

/**
 * 商品详情。
 *
 * 路径参数是**数字 ID**（后端按 uint64 解析，非数字返回 422），不是 slug；
 * 响应体直接是商品对象，没有 `data` 信封。
 */
export function getProduct(id: string): Promise<SiteProduct> {
  return getJSON<SiteProduct>(`/api/v1/site/products/${encodeURIComponent(id)}`)
}

/** 商品分组树（公开端已按可见性裁剪）。 */
export function listProductGroups(): Promise<SiteProductGroupTree> {
  return getJSON<SiteProductGroupTree>('/api/v1/site/product-groups')
}

/**
 * 公告或帮助列表。
 *
 * `kind` 必须显式传：服务端对缺失/非法 kind 直接 422，不静默退化成公告，
 * 避免「参数拼错 → 页面悄悄变成另一个栏目」这种难排查的问题。
 */
export function listArticles(
  kind: ArticleKind,
  params: ListArticlesParams = {},
): Promise<Page<SiteArticleSummary>> {
  return getJSON<Page<SiteArticleSummary>>('/api/v1/site/articles', {
    kind,
    page: params.page,
    page_size: params.page_size,
    category_id: params.category_id,
  })
}

/**
 * 文章详情按 **slug** 读取。
 *
 * 后端会先校验 slug 语法（大写、下划线、`..` 等一律 422），
 * 前端照常编码即可；不存在/未发布统一返回 404，不区分原因（反枚举）。
 */
export function getArticle(slug: string): Promise<SiteArticleDetail> {
  return getJSON<SiteArticleDetail>(`/api/v1/site/articles/${encodeURIComponent(slug)}`)
}

/** 文章分类树（公告、帮助各一棵）。 */
export function listArticleCategories(): Promise<SiteArticleCategories> {
  return getJSON<SiteArticleCategories>('/api/v1/site/article-categories')
}
