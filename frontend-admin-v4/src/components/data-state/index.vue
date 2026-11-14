<template>
  <div class="data-state">
    <div v-if="loading" class="data-state__loading" role="status" aria-live="polite">
      <a-spin :size="24" />
      <span class="data-state__text">加载中…</span>
    </div>

    <!-- 错误态：Arco Result 默认很高，这里压到与空态接近的高度，避免三态切换跳版 -->
    <div v-else-if="error" class="data-state__error" role="alert">
      <icon-exclamation-circle-fill class="data-state__error-icon" />
      <p class="data-state__error-text">{{ errorText || '加载失败，请稍后重试' }}</p>
      <a-button type="outline" size="small" @click="emit('retry')">重新加载</a-button>
    </div>

    <!-- 空态：description 必须走默认插槽里的文本，不能只靠 `:description` 属性。
         Arco Empty 一旦收到默认插槽，就只渲染插槽内容（`arco-empty-description` 里不放 props.description），
         而这里为了放「下一步入口」必然要传默认插槽 —— 于是只写 `:description` 时
         文案整段消失，只剩一张空插图（实测 coupon-campaigns@375 空态只有图、没有「暂无优惠券活动」）。 -->
    <a-empty v-else-if="empty" class="data-state__empty">
      <span class="data-state__empty-text">{{ description || '暂无数据' }}</span>
      <slot name="empty-action" />
    </a-empty>

    <slot v-else />
  </div>
</template>
<script setup lang="ts">
/**
 * 三态容器（docs/DESIGN.md §5.1）。
 *
 * 2026-11-12 修复：原实现把 `#empty-action` 挂到 `<a-empty>` 不存在的 `#extra` 插槽上，
 * 空态操作入口永远不会渲染（Arco Empty 只有 image 与默认插槽）。
 * 同时把 error 态从整块 `a-result`（约 300px）压到与空态同量级，避免三态切换跳版。
 */
import { IconExclamationCircleFill } from '@arco-design/web-vue/es/icon';

defineProps<{
  loading?: boolean;
  empty?: boolean;
  error?: boolean;
  errorText?: string;
  description?: string;
}>();

const emit = defineEmits<{
  (e: 'retry'): void;
}>();
</script>
<style lang="less" scoped>
.data-state {
  width: 100%;
}

.data-state__loading,
.data-state__error {
  display: flex;
  flex-direction: column;
  gap: 12px;
  align-items: center;
  justify-content: center;
  padding: 40px 16px;
}

.data-state__text {
  color: var(--color-text-3);
  font-size: 14px;
}

.data-state__error-icon {
  color: rgb(var(--danger-6));
  font-size: 28px;
}

.data-state__error-text {
  margin: 0;
  color: var(--color-text-2);
  font-size: 14px;
  text-align: center;
}

.data-state__empty {
  padding: 32px 16px;
}

// 空态文案沿用 Arco Empty 的描述档样式（次级色 / 14px），避免改成默认插槽后丢失排版
.data-state__empty-text {
  display: block;
  margin-top: 8px;
  color: var(--color-text-3);
  font-size: 14px;
  line-height: 1.5;
}
</style>
