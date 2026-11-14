<template>
  <button :class="`${prefix}-brand-logo`" type="button" aria-label="返回工作台首页" @click="emit('home')">
    <img :src="logoMark" class="brand-logo-mark" alt="" aria-hidden="true" />
    <span v-if="!compact" class="brand-logo-text">{{ t('common.appName') }}</span>
  </button>
</template>
<script setup lang="ts">
import logoMark from '@/assets/logo-mark.svg?url';
import { prefix } from '@/config/global';
import { t } from '@/locales';

// 侧栏折叠态（48px）只留图标，顶栏是常规尺寸，不需要 compact。
// 视觉尺寸由 layout.less 的 `.admin-brand-logo` 统一提供，侧栏/顶栏只负责摆放位置。
defineProps({
  compact: {
    type: Boolean,
    default: false,
  },
});

const emit = defineEmits<{
  (e: 'home'): void;
}>();
</script>
