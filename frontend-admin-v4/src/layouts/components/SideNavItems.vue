<template>
  <template v-for="item in items" :key="item.path">
    <a-sub-menu v-if="hasChildren(item)" :key="String(item.path)">
      <template v-if="iconOf(item)" #icon>
        <component :is="iconOf(item)" />
      </template>
      <template #title>{{ renderTitle(item) }}</template>
      <side-nav-items :items="item.children || []" :level="level + 1" />
    </a-sub-menu>
    <a-menu-item v-else :key="resolvePath(item)">
      <template v-if="iconOf(item)" #icon>
        <component :is="iconOf(item)" />
      </template>
      {{ renderTitle(item) }}
    </a-menu-item>
  </template>
</template>
<script setup lang="ts">
import type { MenuRoute } from '@/types/interface';

defineOptions({ name: 'SideNavItems', inheritAttrs: false });

const props = withDefaults(
  defineProps<{
    items?: MenuRoute[];
    level?: number;
  }>(),
  {
    items: () => [],
    level: 0,
  },
);

// meta.single 表示该节点本身可点击、不展开子级（与旧 MenuContent 的语义一致）
const hasChildren = (item: MenuRoute) => Boolean(item.children?.length) && !item.meta?.single;

type MenuIcon = MenuRoute['icon'];

// 图标真源是 meta.icon（由 store 的 ADMIN_MENU_GROUPS 按分组下发），历史配置也可能挂在顶层 icon。
// store 里用 shallowRef 保存组件（避免组件对象被 reactive 深度代理），经 pinia 的 reactive 树读出时
// ref 会自动解包；这里额外兼容一次未解包的 Ref，防止在不经过响应式代理的场景下渲染出空节点。
const iconOf = (item: MenuRoute): MenuIcon | undefined => {
  const raw = (item.meta?.icon ?? item.icon) as unknown;
  if (raw && typeof raw === 'object' && 'value' in (raw as Record<string, unknown>)) {
    return (raw as { value?: MenuIcon }).value;
  }
  return raw as MenuIcon | undefined;
};

const resolvePath = (item: MenuRoute) => String(item.path || '');

const renderTitle = (item: MenuRoute) => {
  const title = item.meta?.title as Record<string, string> | string | undefined;
  if (!title) return '';
  if (typeof title === 'string') return title;
  return title.zh_CN || title['zh-CN'] || Object.values(title)[0] || '';
};

// props 只读，避免 TS 未使用告警
void props;
</script>
