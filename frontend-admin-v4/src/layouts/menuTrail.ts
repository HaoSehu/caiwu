import type { MenuRoute } from '@/types/interface';

/**
 * 在菜单树里找到目标路径所在的完整分支（含目标自身）。
 *
 * 侧栏用它推导「展开哪些分组」，顶栏用它给一级分组补选中态——两处必须同源，
 * 否则切换布局后高亮会不一致（顶层 Arco 子菜单的 children 是懒渲染的，
 * 不把父级 key 放进 selectedKeys，顶栏就拿不到「当前所在分组」）。
 */
export function findMenuTrail(items: MenuRoute[], target: string): string[] | null {
  const walk = (list: MenuRoute[], trail: string[]): string[] | null => {
    for (const item of list) {
      const path = String(item.path || '');
      const nextTrail = path ? [...trail, path] : trail;
      if (path === target) return nextTrail;
      if (item.children?.length) {
        const found = walk(item.children, nextTrail);
        if (found) return found;
      }
    }
    return null;
  };

  return walk(items, []);
}
