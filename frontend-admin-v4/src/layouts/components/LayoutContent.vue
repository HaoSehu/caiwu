<template>
  <a-layout :class="`${prefix}-layout`">
    <!-- 多标签栏：Arco Pro 用 a-affix + a-tag 形态，不是 a-tabs -->
    <a-affix
      v-if="settingStore.isUseTabsRouter"
      :class="`${prefix}-layout-tabs-affix`"
      :offset-top="LAYOUT_HEADER_HEIGHT"
    >
      <div :class="`${prefix}-layout-tabs-nav`">
        <div :class="`${prefix}-tabs-scroll`">
          <a-dropdown
            v-for="routeItem in tabRouters"
            :key="routeItem.path"
            :trigger="['contextMenu', 'click']"
            position="bl"
            :popup-visible="menuPath === routeItem.path ? menuVisible : false"
            @popup-visible-change="(visible: boolean) => handleMenuVisibleChange(visible, routeItem.path)"
          >
            <a-tag
              class="tabs-nav__tag"
              :class="[{ 'is-active': routeItem.path === route.path }]"
              :closable="!routeItem.isHome"
              size="medium"
              role="button"
              tabindex="0"
              @click="handleChangeCurrentTab(routeItem.path)"
              @keydown.enter.prevent="handleChangeCurrentTab(routeItem.path)"
              @close="handleRemove(routeItem.path)"
            >
              <span class="tab-item-wrapper" @auxclick="handleTabAuxClick($event, routeItem)">
                <icon-home v-if="routeItem.isHome" class="tab-item-home-icon" />
                <span class="tab-item-title">{{ renderTitle(routeItem.title) }}</span>
              </span>
            </a-tag>
            <template #content>
              <a-doption @click="handleRefresh(routeItem)">
                <template #icon><icon-refresh /></template>
                {{ t('layout.tagTabs.refresh') }}
              </a-doption>
              <a-doption :disabled="tabIndex(routeItem.path) <= 1" @click="handleCloseAhead(routeItem.path)">
                <template #icon><icon-arrow-left /></template>
                {{ t('layout.tagTabs.closeLeft') }}
              </a-doption>
              <a-doption
                :disabled="tabIndex(routeItem.path) >= tabRouters.length - 1"
                @click="handleCloseBehind(routeItem.path)"
              >
                <template #icon><icon-arrow-right /></template>
                {{ t('layout.tagTabs.closeRight') }}
              </a-doption>
              <a-doption :disabled="tabRouters.length <= 2" @click="handleCloseOther(routeItem.path)">
                <template #icon><icon-close-circle /></template>
                {{ t('layout.tagTabs.closeOther') }}
              </a-doption>
            </template>
          </a-dropdown>
        </div>
      </div>
    </a-affix>

    <!-- 内容滚动区：布局层不给 padding，页面用 PageContainer 提供（docs/DESIGN.md §3.3 乙方案） -->
    <a-layout-content id="main-content" :class="`${prefix}-content-scroll`">
      <l-content />
    </a-layout-content>

    <a-layout-footer v-if="settingStore.showFooter" :class="`${prefix}-footer-layout`">
      <l-footer />
    </a-layout-footer>
  </a-layout>
</template>
<script setup lang="ts">
import { IconArrowLeft, IconArrowRight, IconCloseCircle, IconHome, IconRefresh } from '@arco-design/web-vue/es/icon';
import { computed, nextTick, ref } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import { LAYOUT_HEADER_HEIGHT, prefix } from '@/config/global';
import type { LocalizedTitle } from '@/locales';
import { t } from '@/locales';
import { useLocale } from '@/locales/useLocale';
import { useSettingStore, useTabsRouterStore } from '@/store';
import type { TRouterInfo } from '@/types/interface';

import LContent from './Content.vue';
import LFooter from './Footer.vue';

const route = useRoute();
const router = useRouter();

const settingStore = useSettingStore();
const tabsRouterStore = useTabsRouterStore();
const tabRouters = computed(() => tabsRouterStore.tabRouters.filter((item) => item.isAlive || item.isHome));

const { locale } = useLocale();

// 右键菜单只允许同时打开一个；记录当前打开菜单的标签路径，其余标签不显示菜单
const menuVisible = ref(false);
const menuPath = ref('');

const tabIndex = (path: string) => tabRouters.value.findIndex((item) => item.path === path);

const handleMenuVisibleChange = (visible: boolean, path: string) => {
  menuVisible.value = visible;
  menuPath.value = visible ? path : '';
};

const handleChangeCurrentTab = (key: string | number) => {
  const target = tabsRouterStore.tabRouters.find((item) => item.path === key);
  router.push({ path: String(key), query: target?.query });
};

const handleRemove = (key: string | number) => {
  // 相邻标签必须从「渲染出来的标签」里取：tabRouterList 里还留着 keepAlive:false 的路由
  // （它们不渲染标签），按 store 下标取相邻会跳到用户看不到的页面上（审查 M2）。
  const visibleTabs = tabRouters.value;
  const closedPath = String(key);
  const closedIndex = visibleTabs.findIndex((item) => item.path === closedPath);
  const nextRouter = closedIndex >= 0 ? visibleTabs[closedIndex + 1] || visibleTabs[closedIndex - 1] : visibleTabs[0];

  tabsRouterStore.subtractCurrentTabRouter({ path: closedPath });
  if (nextRouter && closedPath === route.path) {
    router.push({ path: nextRouter.path, query: nextRouter.query });
  }
};

const renderTitle = (title?: LocalizedTitle) => {
  if (!title) return '';
  return title[locale.value as keyof LocalizedTitle] || '';
};

const handleRefresh = (target: TRouterInfo) => {
  // 必须按 path 定位：这里的 target 来自 tabRouters（已过滤掉非保活标签），
  // 其下标与 store 里 tabRouterList 的真实下标不一致，传下标会刷新错标签。
  tabsRouterStore.toggleTabRouterAlive(target.path);
  nextTick(() => {
    tabsRouterStore.toggleTabRouterAlive(target.path);
    router.replace({ path: target.path, query: target.query });
  });
  menuVisible.value = false;
};

const handleCloseAhead = (path: string) => {
  tabsRouterStore.subtractTabRouterAhead({ path });
  handleOperationEffect('ahead', path);
};

const handleCloseBehind = (path: string) => {
  tabsRouterStore.subtractTabRouterBehind({ path });
  handleOperationEffect('behind', path);
};

const handleCloseOther = (path: string) => {
  tabsRouterStore.subtractTabRouterOther({ path });
  handleOperationEffect('other', path);
};

// 处理非当前路由操作的副作用
const handleOperationEffect = (type: 'other' | 'ahead' | 'behind', path: string) => {
  const currentPath = router.currentRoute.value.path;
  // 与 handleRemove 同源：一律用渲染出来的标签列表，否则可能落到 keepAlive:false 的无标签页（审查 M2）。
  const visibleTabs = tabRouters.value;

  const currentIndex = visibleTabs.findIndex((item) => item.path === currentPath);
  const targetIndex = visibleTabs.findIndex((item) => item.path === path);
  // 存在三种情况需要刷新当前路由
  // 点击非当前路由的关闭其他、点击非当前路由的关闭左侧且当前路由小于触发路由、点击非当前路由的关闭右侧且当前路由大于触发路由
  const needRefreshRouter =
    (type === 'other' && currentIndex !== targetIndex) ||
    (type === 'ahead' && currentIndex < targetIndex) ||
    (type === 'behind' && currentIndex === -1);
  if (needRefreshRouter) {
    const nextRouteIndex = type === 'behind' ? visibleTabs.length - 1 : 1;
    const nextRouter = visibleTabs[nextRouteIndex];
    if (nextRouter) router.push({ path: nextRouter.path, query: nextRouter.query });
  }

  menuVisible.value = false;
};

const handleTabAuxClick = (event: MouseEvent, routeItem: TRouterInfo) => {
  if (event.button === 1 && !routeItem.isHome) {
    event.preventDefault();
    handleRemove(routeItem.path);
  }
};
</script>
