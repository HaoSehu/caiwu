import { ContentListPage } from './contentShared'

/**
 * 帮助列表页（`/help`）。
 *
 * 分类来源是 `listArticleCategories()` 的 `help` 树（与公告的 notice 树分开，
 * 后端 `kind` 必填不猜默认值）。
 */
export function HelpListPage() {
  return <ContentListPage kind="help" />
}
