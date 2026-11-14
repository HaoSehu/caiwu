<template>
  <div class="form-page-layout" :data-mobile-view="mobileView">
    <a-form class="form-page-layout__form" :model="model" :rules="rules" :layout="layout" :disabled="disabled">
      <slot />
    </a-form>

    <!-- 固定底部操作条（Arco Pro views/form/group：height 60px，右对齐） -->
    <div v-if="$slots.actions" class="form-page-layout__footer">
      <slot name="actions" />
    </div>
  </div>
</template>
<script setup lang="ts">
/**
 * 表单页骨架（docs/DESIGN.md §5.1）：分组卡片 + 固定底部操作条。
 *
 * 2026-11-12 调整：
 * - 底部操作条按 Arco Pro 官方高度 60px；
 * - 透传 `model` / `rules` / `disabled` / `loading`，页面不再各自写 a-form 外层；
 * - `layout` 默认 vertical（Arco Pro 表单页口径），弹窗内表单仍用 right 对齐，不受影响。
 */
import type { FieldRule, FormInstance } from '@arco-design/web-vue';

withDefaults(
  defineProps<{
    model?: Record<string, unknown>;
    rules?: Record<string, FieldRule[]>;
    layout?: 'vertical' | 'horizontal' | 'inline';
    disabled?: boolean;
    loading?: boolean;
    mobileView?: string;
  }>(),
  {
    model: () => ({}),
    rules: undefined,
    layout: 'vertical',
    disabled: false,
    loading: false,
    mobileView: undefined,
  },
);

// 供页面通过 ref 调用 validate / clearValidate（页面也可自己持有 formRef）
defineExpose<{ formRef?: FormInstance }>({});
</script>
<style lang="less" scoped>
.form-page-layout {
  display: flex;
  flex-direction: column;
  gap: 16px;
  padding-bottom: 72px;
}

.form-page-layout__form {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.form-page-layout__footer {
  position: sticky;
  bottom: 0;
  z-index: 5;
  display: flex;
  gap: 8px;
  justify-content: flex-end;
  height: 60px;
  padding: 14px 0;
  background: var(--color-fill-2);
  border-top: 1px solid var(--color-border-2);
}

@media (max-width: 767.98px) {
  .form-page-layout__footer {
    :deep(.arco-btn) {
      flex: 1;
    }
  }
}
</style>
