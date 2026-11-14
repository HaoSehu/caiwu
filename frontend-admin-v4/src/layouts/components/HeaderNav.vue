<template>
  <a-menu
    :class="`${prefix}-header-nav`"
    mode="horizontal"
    :selected-keys="selectedKeys"
    :auto-open-selected="true"
    @menu-item-click="handleMenuClick"
  >
    <side-nav-items :items="menu" :level="0" />
  </a-menu>
</template>
<script setup lang="ts">
import { storeToRefs } from 'pinia';
import { computed } from 'vue';
import { useRouter } from 'vue-router';

import { prefix } from '@/config/global';
import { findMenuTrail } from '@/layouts/menuTrail';
import { getActive } from '@/router';
import { usePermissionStore } from '@/store';
import type { MenuRoute } from '@/types/interface';

import SideNavItems from './SideNavItems.vue';

// 顶部导航布局用的横向菜单：与侧栏共用 SideNavItems（一级带图标、二级起走 Arco 的弹出层），
// 选中态与路由同源（getActive），切换布局不会出现两个「当前页」。
const router = useRouter();
const permissionStore = usePermissionStore();
const { routers: menuRouters } = storeToRefs(permissionStore);

const menu = computed(() => menuRouters.value as MenuRoute[]);

const selectedKeys = computed<string[]>(() => {
  const active = getActive();
  if (!active) return [];
  // 顶栏只渲染一级：把父级分组一并放进选中集，Arco 才会高亮「当前所在分组」
  return findMenuTrail(menu.value, active) ?? [active];
});

const handleMenuClick = (key: string) => {
  if (!key) return;
  router.push(key);
};
</script>
