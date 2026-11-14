<template>
  <div :class="`${prefix}-wrapper`">
    <a href="#main-content" class="skip-to-content">{{ $t('layout.skipToContent') }}</a>
    <a-layout :class="mainLayoutCls">
      <layout-side-nav />
      <a-layout :class="`${prefix}-main-layout`">
        <a-layout-header v-if="settingStore.showHeader" :class="`${prefix}-header`">
          <layout-header />
        </a-layout-header>
        <layout-content />
      </a-layout>
    </a-layout>
    <setting-com />
  </div>
</template>
<script setup lang="ts">
import '@/style/layout.less';

import { computed, onMounted, watch } from 'vue';
import { useRoute } from 'vue-router';

import { prefix } from '@/config/global';
import type { LocalizedTitle } from '@/locales';
import { useSettingStore, useTabsRouterStore } from '@/store';

import LayoutContent from './components/LayoutContent.vue';
import LayoutHeader from './components/LayoutHeader.vue';
import LayoutSideNav from './components/LayoutSideNav.vue';
import SettingCom from './setting.vue';

const route = useRoute();
const settingStore = useSettingStore();
const tabsRouterStore = useTabsRouterStore();

const mainLayoutCls = computed(() => [
  `${prefix}-layout-main`,
  { [`${prefix}-layout-with-sider`]: settingStore.showSidebar },
]);

// 标签页缓存：按 route.path 建标签（docs/FRONTEND.md §3「标签缓存键是 route.path」）。
const appendNewRoute = () => {
  const {
    path,
    query,
    meta: { title },
    name,
  } = route;
  const titleObj = (typeof title === 'string' ? { zh_CN: title } : title) as LocalizedTitle;
  tabsRouterStore.appendTabRouterList({ path, query, title: titleObj, name, isAlive: true, meta: route.meta });
};

onMounted(() => {
  appendNewRoute();
});

watch(
  () => route.path,
  () => {
    appendNewRoute();
    // 内容区由 LayoutContent 滚动，这里沿用旧的滚动复位行为。
    document.querySelector(`.${prefix}-content-scroll`)?.scrollTo({ top: 0, behavior: 'auto' });
  },
);
</script>
