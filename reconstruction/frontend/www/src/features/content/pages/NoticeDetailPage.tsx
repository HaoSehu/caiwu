import { ContentDetailPage } from './contentShared'

/**
 * 公告详情页（`/notices/:id`）。
 *
 * 路径段名沿用旧站的 `:id`，值实际是后端 `/site/articles/{slug}` 的 slug；
 * URL 结构与旧站一致，只是标识不再是数字主键（新接口不接受数字 ID）。
 */
export function NoticeDetailPage() {
  return <ContentDetailPage kind="notice" />
}
