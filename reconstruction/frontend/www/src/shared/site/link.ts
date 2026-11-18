/**
 * 「这个点击是否该由站内路由接管」。
 *
 * 用它而不是无条件 `preventDefault()`：`<a href>` 上保留浏览器原生行为
 * 是用户习惯（Ctrl/⌘+点击、Shift+点击新窗口、中键、右键菜单），
 * 全部拦掉会让「在新标签打开」失效。
 *
 * 只接管**无修饰键的左键点击**，其余交给浏览器。
 * 判断放在公共层，因为列表卡片与详情购买按钮要同一口径。
 *
 * 字段声明为可选：Arco 的 `Button.onClick` 只给 `Event` 类型，
 * React 的 `MouseEvent` 是结构兼容的；运行期两者都带这些字段，
 * 缺失时按「普通左键」处理（键盘触发的 click 也走站内路由）。
 */
export interface ClickLike {
  button?: number
  metaKey?: boolean
  ctrlKey?: boolean
  shiftKey?: boolean
  altKey?: boolean
  defaultPrevented?: boolean
}

export function shouldHandleInApp(event: ClickLike): boolean {
  if (event.defaultPrevented === true) return false
  if ((event.button ?? 0) !== 0) return false
  if (event.metaKey === true || event.ctrlKey === true) return false
  if (event.shiftKey === true || event.altKey === true) return false
  return true
}
