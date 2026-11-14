<template>
  <a-breadcrumb v-if="crumbs.length" :class="`${prefix}-breadcrumb`">
    <a-breadcrumb-item v-for="(item, index) in crumbs" :key="item.to">
      <router-link v-if="index < crumbs.length - 1" :to="item.to">{{ item.title }}</router-link>
      <span v-else>{{ item.title }}</span>
    </a-breadcrumb-item>
  </a-breadcrumb>
</template>
<script setup lang="ts">
import { computed } from 'vue';
import { useRoute } from 'vue-router';

import { prefix } from '@/config/global';
import type { LocalizedTitle } from '@/locales';
import { useLocale } from '@/locales/useLocale';

const { locale } = useLocale();
const route = useRoute();

const renderTitle = (title?: LocalizedTitle, fallback?: string) => {
  if (!title) return fallback || '';
  return title[locale.value as keyof LocalizedTitle] || fallback || '';
};

const crumbs = computed(() => {
  return route.matched
    .filter((record) => record.meta?.title && !record.meta.hiddenBreadcrumb && !record.path.includes('/menu/'))
    .map((record) => ({
      to: record.path,
      title: renderTitle(record.meta.title as LocalizedTitle),
    }));
});
</script>
