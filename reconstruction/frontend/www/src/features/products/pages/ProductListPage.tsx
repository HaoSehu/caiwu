import { useMemo, useState } from 'react'
import { Alert, Card, Empty, Spin, Tree, Typography } from '@arco-design/web-react'
import { useQuery } from '@tanstack/react-query'
import { Link, useNavigate, useSearchParams } from 'react-router'

import { ApiError } from '@/api/problem'
import { listProductGroups } from '@/features/site/api'
import type { SiteProduct, SiteProductGroup } from '@/features/site/api'
import { formatCents } from '@/shared/format/money'
import { shouldHandleInApp } from '@/shared/site/link'
import { cycleLabel, priceRows, stockLabel } from '@/shared/site/productDisplay'

import { listAllProducts } from '../api'

/**
 * 产品列表页（官网）。
 *
 * 结构照搬旧站 `pages/website/products/index.vue` 的目录部分：
 *   左侧分类树（旧站是「地区 / 可用区」两级横向按钮，新后端是三级分组树）
 *   → 右侧商品卡片 → 点击进详情 → 详情页「立即购买」去下单。
 *
 * 旧站此页同时承载选型配置器、询价、优惠券与成本计算器（2460 行），
 * 那些属于「配置选型」而不是「浏览商品」，本批**不迁移**（见文件末尾说明）。
 *
 * 数据口径：
 *   - 分类树 `/site/product-groups`（三级，children 叶子为 `[]`）
 *   - 商品 `/site/products`（只含上架商品，**不支持 group_id 过滤**，
 *     因此前端取回后按选中节点及其后代裁剪，见 `features/products/api.ts`）
 *   - 价格是 `pricing_cents`（周期 → 整数分），一律 `formatCents`，页面不做金额算术
 */

/** 「全部产品」节点的 key。用不可能与后端数字 ID 冲突的前缀。 */
const ALL_KEY = '__all__'

/** Arco Tree 的节点数据：`TreeDataType` 允许附加字段，但根包没导出，这里按结构声明。 */
interface GroupTreeNode {
  key: string
  title: string
  isLeaf: boolean
  children: GroupTreeNode[]
}

/** 三级分组树 → Arco Tree 数据（多挂一个「全部产品」入口）。 */
function buildTree(groups: readonly SiteProductGroup[]): GroupTreeNode[] {
  const walk = (node: SiteProductGroup): GroupTreeNode => ({
    key: node.id,
    title: node.name,
    isLeaf: node.children.length === 0,
    children: node.children.map(walk),
  })
  return [
    { key: ALL_KEY, title: '全部产品', isLeaf: true, children: [] },
    ...groups.map(walk),
  ]
}

/** 收集可展开节点 key（有子节点的节点）。 */
function expandableKeys(groups: readonly SiteProductGroup[]): string[] {
  const keys: string[] = []
  const walk = (node: SiteProductGroup): void => {
    if (node.children.length > 0) {
      keys.push(node.id)
      node.children.forEach(walk)
    }
  }
  groups.forEach(walk)
  return keys
}

/** 建立 id → 节点索引，供选中后取后代集合。 */
function indexGroups(groups: readonly SiteProductGroup[]): Map<string, SiteProductGroup> {
  const map = new Map<string, SiteProductGroup>()
  const walk = (node: SiteProductGroup): void => {
    map.set(node.id, node)
    node.children.forEach(walk)
  }
  groups.forEach(walk)
  return map
}

/** 选中节点 + 全部后代的分组 ID（商品按 `group_id` 归属，直接命中）。 */
function groupIdSet(node: SiteProductGroup): Set<string> {
  const ids = new Set<string>()
  const walk = (n: SiteProductGroup): void => {
    ids.add(n.id)
    n.children.forEach(walk)
  }
  walk(node)
  return ids
}

export function ProductListPage() {
  // 选中分组放在 URL 里：刷新/分享链接后仍停在同一个分类
  const [searchParams, setSearchParams] = useSearchParams()
  const groupParam = searchParams.get('group') ?? ALL_KEY

  const groupsQuery = useQuery({
    queryKey: ['www', 'site', 'product-groups'],
    queryFn: listProductGroups,
  })
  const productsQuery = useQuery({
    queryKey: ['www', 'products', 'catalog'],
    queryFn: listAllProducts,
  })

  const groups = useMemo(() => groupsQuery.data?.groups ?? [], [groupsQuery.data])
  const treeData = useMemo(() => buildTree(groups), [groups])
  const groupIndex = useMemo(() => indexGroups(groups), [groups])
  // 展开状态：`null` 表示「用户还没动过」，此时用默认值（展开全部非叶节点）。
  // 不用 effect + setState：那是「渲染后再改一次状态」，会多一轮渲染；
  // 派生值直接算，用户点过后才切成受控值。
  const [userExpanded, setUserExpanded] = useState<string[] | null>(null)
  const defaultExpanded = useMemo(() => expandableKeys(groups), [groups])
  const expandedKeys = userExpanded ?? defaultExpanded

  // URL 里的分组可能已不存在（分组被删/链接过期）：静默回落到「全部」，不报错
  const selectedGroup = groupIndex.get(groupParam)
  const selectedKey = selectedGroup === undefined ? ALL_KEY : groupParam

  const products = useMemo(() => {
    const all = productsQuery.data?.items ?? []
    if (selectedGroup === undefined) return all
    const ids = groupIdSet(selectedGroup)
    return all.filter((p) => p.group_id !== null && ids.has(p.group_id))
  }, [productsQuery.data, selectedGroup])

  const handleSelect = (keys: string[]): void => {
    const key = keys[0]
    if (key === undefined) return
    if (key === ALL_KEY) setSearchParams({})
    else setSearchParams({ group: key })
  }

  return (
    <div>
      <style>{PAGE_CSS}</style>

      <div style={{ marginBottom: 16 }}>
        <Typography.Title heading={5} style={{ margin: 0 }}>
          产品与服务
        </Typography.Title>
        <Typography.Paragraph style={{ margin: '6px 0 0', color: 'var(--color-text-2)' }}>
          按分类浏览在售产品，点击产品查看价格与规格。
        </Typography.Paragraph>
      </div>

      <div className="www-products-layout">
        {/* 左：分类树。分组接口失败不阻断商品展示（商品接口是独立的） */}
        <aside
          aria-label="产品分类"
          style={{ border: '1px solid var(--color-border-2)', padding: 8, alignSelf: 'start' }}
        >
          <div style={{ fontSize: 13, color: 'var(--color-text-3)', padding: '4px 8px 8px' }}>
            产品分类
          </div>
          {groupsQuery.isPending ? (
            <Spin style={{ display: 'block', margin: '24px auto' }} />
          ) : null}
          {groupsQuery.isError ? (
            <div style={{ padding: '8px', fontSize: 13, color: 'var(--color-text-3)' }}>
              分类加载失败，可在右侧浏览全部产品。
            </div>
          ) : null}
          {!groupsQuery.isPending && !groupsQuery.isError ? (
            <Tree
              treeData={treeData}
              blockNode
              showLine
              selectedKeys={[selectedKey]}
              expandedKeys={expandedKeys}
              onExpand={(keys) => {
                setUserExpanded(keys)
              }}
              onSelect={(keys) => {
                handleSelect(keys)
              }}
            />
          ) : null}
        </aside>

        {/* 右：商品列表 */}
        <section aria-label="产品列表" style={{ minWidth: 0 }}>
          {productsQuery.isPending ? (
            <Spin tip="加载中…" style={{ display: 'block', margin: '80px auto' }} />
          ) : null}

          {productsQuery.isError ? <CatalogError error={productsQuery.error} /> : null}

          {productsQuery.data?.truncated === true ? (
            <Alert
              type="warning"
              showIcon
              style={{ marginBottom: 16 }}
              content={`商品总数超过单次加载上限（${productsQuery.data.total} 个），当前只展示已加载的部分，请按分类缩小范围。`}
            />
          ) : null}

          {!productsQuery.isPending && !productsQuery.isError ? (
            products.length === 0 ? (
              <Empty
                description={
                  selectedKey === ALL_KEY ? '暂无产品' : '该分类下暂无在售产品'
                }
              />
            ) : (
              <div className="www-products-grid">
                {products.map((product) => (
                  <ProductCard key={product.id} product={product} />
                ))}
              </div>
            )
          ) : null}
        </section>
      </div>
    </div>
  )
}

/** 商品卡片：整卡可点进详情，展示描述、各周期价格与库存。 */
function ProductCard({ product }: { product: SiteProduct }) {
  const navigate = useNavigate()
  const rows = priceRows(product.pricing_cents)
  const title = product.display_name ?? product.name
  const href = `/products/${encodeURIComponent(product.id)}`

  return (
    <Card
      style={{ border: '1px solid var(--color-border-2)', cursor: 'pointer' }}
      onClick={(event) => {
        // 整卡可点只是给鼠标的便利；修饰键点击保留浏览器原生行为（如新标签打开）
        if (shouldHandleInApp(event)) void navigate(href)
      }}
    >
      <div style={{ fontSize: 16, fontWeight: 500, lineHeight: '24px' }}>
        {/* 标题是真正的链接：键盘 Tab 与读屏依赖它，点击由卡片的 onClick 承担 */}
        <Link
          to={href}
          onClick={(event) => {
            // 链接自己会导航；阻止冒泡避免卡片再导航一次
            event.stopPropagation()
          }}
        >
          {title}
        </Link>
      </div>

      <Typography.Paragraph
        style={{ margin: '8px 0 0', minHeight: 40, color: 'var(--color-text-2)', fontSize: 13 }}
      >
        {product.remark ?? '暂无描述'}
      </Typography.Paragraph>

      <div style={{ marginTop: 8 }}>
        {rows.length === 0 ? (
          <span style={{ color: 'var(--color-text-3)', fontSize: 13 }}>价格待定</span>
        ) : (
          rows.map((row) => (
            <div key={row.cycle} style={{ display: 'flex', alignItems: 'baseline', gap: 6 }}>
              <span style={{ fontSize: 18, fontWeight: 500 }}>{formatCents(row.cents)}</span>
              <span style={{ fontSize: 12, color: 'var(--color-text-3)' }}>
                / {cycleLabel(row.cycle)}
              </span>
            </div>
          ))
        )}
      </div>

      <div style={{ marginTop: 8, fontSize: 12, color: 'var(--color-text-3)' }}>
        库存：{stockLabel(product.stock)}
      </div>
    </Card>
  )
}

/** 商品接口失败：RFC 9457 的 title/detail 优先，退化为通用文案。 */
function CatalogError({ error }: { error: unknown }) {
  if (error instanceof ApiError) {
    return (
      <Alert
        type="error"
        showIcon
        title={error.problem.title}
        content={error.problem.detail ?? '请稍后重试'}
        style={{ marginBottom: 16 }}
      />
    )
  }
  return (
    <Alert
      type="error"
      showIcon
      title="产品加载失败"
      content={error instanceof Error ? error.message : '请稍后重试'}
      style={{ marginBottom: 16 }}
    />
  )
}

/**
 * 本页响应式：窄屏改为上下布局（分类树在上），避免左右两栏在手机上挤压。
 * 只做布局切换，不做视觉装饰（项目方向：平实，无浮卡/渐变/发光）。
 */
const PAGE_CSS = `
.www-products-layout {
  display: grid;
  grid-template-columns: 240px minmax(0, 1fr);
  gap: 24px;
  align-items: start;
}
.www-products-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(260px, 1fr));
  gap: 16px;
}
@media (max-width: 768px) {
  .www-products-layout { grid-template-columns: minmax(0, 1fr); }
  .www-products-layout > aside { max-height: 260px; overflow: auto; }
}
`

/**
 * 旧站 `pages/website/products/index.vue`（2460 行）里**未迁移**的部分：
 *
 *   - 机器规格表（vCPU/内存/处理器/主频排序）与组合选型（CPU×内存分组）
 *   - 配置器（OS 选择、CPU/内存/带宽/数量选项）、移动端抽屉与 RangePicker
 *   - 实时询价、优惠券、会员折扣、成本明细面板与「合计」条
 *   - 库存轮询与售罄角标、登录态按钮文案（「登录购买」）
 *
 * 这些都属于「配置选型 + 报价」，依赖旧站 `domains/products/*` 的 normalizer
 * 与旧 API（`pricing_entries` / `primary_price` / 报价凭证），新后端当前
 * `/site/products` 只给 `pricing_cents` 与库存，没有配置项与询价契约。
 *
 * 新站用等价路径承接：列表 → 详情（价格/库存/开户费）→ `/checkout/:id`
 * （选周期与配置、匿名询价）→ 用户中心登录下单。配置器与成本计算器在
 * 新后端提供配置项契约后再补，不在这里用旧 normalizer 猜字段。
 */
