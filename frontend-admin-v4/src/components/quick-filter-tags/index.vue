<template>
  <div class="quick-filter-tags">
    <button
      v-for="item in options"
      :key="item.key"
      type="button"
      class="quick-filter-tag"
      :class="{ 'is-active': modelValue === item.key }"
      :aria-pressed="modelValue === item.key"
      @click="select(item.key)"
    >
      {{ item.label }}
    </button>
  </div>
</template>
<script setup lang="ts">
import type { QuickFilterOption } from '@/domains/finance/dateFilters';
import { QUICK_FILTER_OPTIONS } from '@/domains/finance/dateFilters';

// 快捷筛选标签：用原生 button 而不是 a-tag，因为这里需要真实的键盘可达与 aria-pressed，
// 颜色与选中态由下方样式表达（未选中 = 浅灰底，选中 = 品牌色浅底 + 品牌色文字）。
withDefaults(
  defineProps<{
    modelValue?: string;
    options?: QuickFilterOption[];
  }>(),
  {
    modelValue: '',
    options: () => QUICK_FILTER_OPTIONS,
  },
);

const emit = defineEmits<{
  (event: 'update:modelValue', value: string): void;
  (event: 'change', value: string): void;
}>();

function select(key: string) {
  emit('update:modelValue', key);
  emit('change', key);
}
</script>
<style scoped lang="less">
.quick-filter-tags {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  margin-bottom: 12px;
}

.quick-filter-tag {
  display: inline-flex;
  align-items: center;
  min-height: 32px;
  padding: 0 12px;
  color: var(--color-text-2);
  font-size: 14px;
  cursor: pointer;
  background: var(--color-fill-2);
  border: 1px solid transparent;
  border-radius: var(--border-radius-medium);
  transition:
    color 0.2s,
    background-color 0.2s;

  &:hover {
    color: var(--color-text-1);
    background: var(--color-fill-3);
  }

  &:focus-visible {
    outline: 2px solid rgb(var(--primary-6));
    outline-offset: 1px;
  }

  &.is-active {
    color: rgb(var(--primary-6));
    font-weight: 500;
    background: rgb(var(--primary-1));
    border-color: rgb(var(--primary-3));
  }
}

@media (max-width: 767.98px) {
  .quick-filter-tag {
    min-height: 36px;
  }
}
</style>
