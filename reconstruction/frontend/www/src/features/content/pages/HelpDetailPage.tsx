import { ContentDetailPage } from './contentShared'

/**
 * 帮助详情页（`/help/:id`）。
 *
 * 与公告详情共用渲染：正文、分类侧栏、目录结构都一致；
 * 唯一差异是时间字段标签为「更新时间」（见 contentShared 的 CONFIG）。
 */
export function HelpDetailPage() {
  return <ContentDetailPage kind="help" />
}
