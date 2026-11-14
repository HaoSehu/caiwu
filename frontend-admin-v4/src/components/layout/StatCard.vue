<template>
  <div class="stat-card" :class="{ 'stat-card--clickable': clickable }">
    <div class="stat-card__head">
      <span class="stat-card__label">{{ label }}</span>
      <component :is="icon" v-if="icon" class="stat-card__icon" :class="`is-${tone}`" />
    </div>
    <div v-if="loading" class="stat-card__skeleton">
      <a-skeleton :animation="true">
        <a-skeleton-line :rows="1" :line-height="28" :widths="['60%']" />
      </a-skeleton>
    </div>
    <div v-else-if="formatted" class="stat-card__formatted">{{ formatted }}</div>
    <a-statistic
      v-else
      :value="value"
      :precision="precision"
      :prefix="prefix"
      :suffix="suffix"
      :value-from="animated ? valueFrom : undefined"
      :animation="animated"
      class="stat-card__value"
    />
    <div v-if="hint || $slots.footer" class="stat-card__footer">
      <slot name="footer">{{ hint }}</slot>
    </div>
  </div>
</template>
<script setup lang="ts">
/**
 * 统一指标卡（取代 TopPanel / ServiceOverview / TodoPanel 三套手写实现）。
 *
 * 数值用 Arco 的 a-statistic：自带前缀/后缀/精度/千分位与等宽数字，
 * 不再各页手写 `font-variant-numeric: tabular-nums` 与字号档位。
 */
import type { Component } from 'vue';

withDefaults(
  defineProps<{
    label: string;
    /** 数值；金额等格式化后的字符串请用 formatted 传入 */
    value?: number;
    /** 已格式化的展示值（如带币种符号或千分位的字符串），优先于 value */
    formatted?: string;
    precision?: number;
    prefix?: string;
    suffix?: string;
    hint?: string;
    icon?: Component;
    tone?: 'primary' | 'success' | 'warning' | 'danger' | 'neutral';
    loading?: boolean;
    animated?: boolean;
    valueFrom?: number;
    clickable?: boolean;
  }>(),
  {
    value: 0,
    formatted: '',
    precision: undefined,
    prefix: '',
    suffix: '',
    hint: '',
    icon: undefined,
    tone: 'primary',
    loading: false,
    animated: true,
    valueFrom: 0,
    clickable: false,
  },
);
</script>
<style lang="less" scoped>
.stat-card {
  display: flex;
  flex-direction: column;
  gap: 8px;
  min-width: 0;
  padding: 16px 20px;
  background: var(--color-bg-2);
  border: 1px solid var(--color-border-2);
  border-radius: var(--border-radius-medium);

  &--clickable {
    cursor: pointer;
    transition: border-color 0.2s;

    &:hover {
      border-color: rgb(var(--primary-5));
    }
  }
}

.stat-card__head {
  display: flex;
  gap: 8px;
  align-items: center;
  justify-content: space-between;
}

.stat-card__label {
  color: var(--color-text-2);
  font-size: 14px;
}

.stat-card__icon {
  color: var(--color-text-3);
  font-size: 18px;

  &.is-primary {
    color: rgb(var(--primary-6));
  }

  &.is-success {
    color: rgb(var(--success-6));
  }

  &.is-warning {
    color: rgb(var(--warning-6));
  }

  &.is-danger {
    color: rgb(var(--danger-6));
  }
}

.stat-card__formatted {
  font-weight: 600;
  font-size: 24px;
  font-variant-numeric: tabular-nums;
}

.stat-card__value {
  :deep(.arco-statistic-value) {
    font-weight: 600;
    font-size: 24px;
    font-variant-numeric: tabular-nums;
  }
}

.stat-card__footer {
  color: var(--color-text-3);
  font-size: 12px;
}
</style>
