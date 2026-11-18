import { listProducts } from '@/features/site/api'
import type { SiteProduct } from '@/features/site/api'

/**
 * 产品列表页的取数。
 *
 * 为什么不直接用 `listProducts`：公开列表接口 `/site/products` **不支持**
 * `group_id` 过滤（只有管理端 `/admin/catalog/products` 支持），而页面左侧
 * 分组树要求「选中某个分组只看该分组商品」。服务端无法过滤，只能把候选集
 * 取回后在前端按分组裁剪。
 *
 * 分页上限是刻意设置的：`total_pages` 来自后端，若数据异常（例如误报巨大
 * 总数）无限翻页会把页面拖死。超过上限时不静默假装完整——调用方会看到
 * `truncated`，页面据此提示「仅显示部分商品」。
 */

/** 后端单页上限（超出会被 422）。 */
const PAGE_SIZE = 100

/** 最多翻 5 页（500 个商品）。官网目录规模远小于此，超出说明数据异常。 */
const MAX_PAGES = 5

export interface ProductCatalog {
  items: SiteProduct[]
  /** 后端声明的总数（可能大于已取回数量） */
  total: number
  /** 总页数超过上限：页面需要提示只展示了部分商品 */
  truncated: boolean
}

/** 取回上架商品（按后端分页聚合），最多 5 页。 */
export async function listAllProducts(): Promise<ProductCatalog> {
  const first = await listProducts({ page: 1, page_size: PAGE_SIZE })
  const items: SiteProduct[] = [...first.data]

  const pagesToLoad = Math.min(first.meta.total_pages, MAX_PAGES)
  for (let page = 2; page <= pagesToLoad; page += 1) {
    const next = await listProducts({ page, page_size: PAGE_SIZE })
    items.push(...next.data)
  }

  return {
    items,
    total: first.meta.total,
    truncated: first.meta.total_pages > MAX_PAGES,
  }
}
