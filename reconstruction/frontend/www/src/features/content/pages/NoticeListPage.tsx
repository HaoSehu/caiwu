import { ContentListPage } from './contentShared'

/**
 * 公告列表页（`/notices`）。
 *
 * 与帮助页共用同一份实现：旧站 `notices/index.vue` 与 `help/index.vue` 都只是
 * 给 `ContentListPage` 传 `content-type="notice" | "help"`，两页的结构完全一致。
 */
export function NoticeListPage() {
  return <ContentListPage kind="notice" />
}
