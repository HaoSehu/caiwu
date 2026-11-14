<template>
  <div class="page-container" :class="{ 'page-container--plain': plain }">
    <a-breadcrumb v-if="breadcrumbVisible && crumbs.length" class="page-container__breadcrumb">
      <a-breadcrumb-item v-for="(item, index) in crumbs" :key="item.to">
        <router-link v-if="index < crumbs.length - 1" :to="item.to">{{ item.title }}</router-link>
        <span v-else>{{ item.title }}</span>
      </a-breadcrumb-item>
    </a-breadcrumb>

    <div class="page-container__body">
      <slot />
    </div>
  </div>
</template>
<script setup lang="ts">
/**
 * 页面容器（docs/DESIGN.md §3.3 乙方案，2026-11-12 裁决）：
 * 完全对齐 Arco Pro —— 布局层不给 padding，由本组件提供 `0 20px 20px`（移动端 `0 12px 12px`），
 * 面包屑也在页面内首行（`margin: 16px 0`），不在顶栏。
 *
 * 为什么要统一：布局层给 padding 时，页面无法做通栏区块（如全宽表格、贴边提示条）；
 * 而 Arco Pro 的官方模板本身就是「每个页面自带 .container」。
 */
import { computed } from 'vue';
import { useRoute } from 'vue-router';

import type { LocalizedTitle } from '@/locales';
import { useLocale } from '@/locales/useLocale';
import { useSettingStore } from '@/store';

const props = withDefaults(
  defineProps<{
    /** 是否隐藏面包屑（登录页、结果页等不需要导航层级的页面） */
    showBreadcrumb?: boolean;
    /** 是否去掉左右内边距（需要通栏展示的页面，如媒体库） */
    plain?: boolean;
  }>(),
  {
    showBreadcrumb: true,
    plain: false,
  },
);

const { locale } = useLocale();
const route = useRoute();
const settingStore = useSettingStore();

// 页级开关（show-breadcrumb="false"）与全局设置（页面设置 → 显示面包屑）都要满足才渲染
const breadcrumbVisible = computed(() => props.showBreadcrumb && settingStore.showBreadcrumb);

const renderTitle = (title?: LocalizedTitle, fallback?: string) => {
  if (!title) return fallback || '';
  return title[locale.value as keyof LocalizedTitle] || fallback || '';
};

const crumbs = computed(() =>
  route.matched
    .filter((record) => record.meta?.title && !record.meta.hiddenBreadcrumb && !record.path.includes('/menu/'))
    .map((record) => ({
      to: record.path,
      title: renderTitle(record.meta.title as LocalizedTitle),
    })),
);
</script>
<style scoped lang="less">
.page-container {
  display: flex;
  flex-direction: column;
  padding: 0 20px 20px;

  &--plain {
    padding-right: 0;
    padding-left: 0;
  }
}

.page-container__breadcrumb {
  margin: 16px 0;
}

.page-container__body {
  display: flex;
  flex-direction: column;
  gap: 16px;
  min-width: 0;
}

@media (max-width: 991px) {
  .page-container {
    padding: 0 12px 12px;
  }

  .page-container__breadcrumb {
    margin: 12px 0;
  }
}
</style>
