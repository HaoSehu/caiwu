<template>
  <article class="mobile-record-card" :class="{ 'is-selectable': selectable, 'is-selected': selected }">
    <label v-if="selectable" class="mobile-record-card__select">
      <a-checkbox
        :model-value="selected"
        @change="(value: boolean | (string | number | boolean)[]) => emit('select', Boolean(value))"
      />
    </label>
    <div class="mobile-record-card__head">
      <div class="mobile-record-card__title">
        <span v-if="eyebrow" class="mobile-record-card__eyebrow">{{ eyebrow }}</span>
        <strong>{{ title || '-' }}</strong>
        <a-tag v-if="subtitle">{{ subtitle }}</a-tag>
      </div>
      <div class="mobile-record-card__tools">
        <status-tag v-if="statusMap" :status-map="statusMap" :status="status ?? ''" />
        <a-tag v-else-if="statusLabel" :color="statusTagColor">{{ statusLabel }}</a-tag>
        <a-dropdown v-if="actionOptions.length" trigger="click" position="br" @select="handleAction">
          <a-button class="mobile-record-card__more" type="text" shape="square" aria-label="更多操作">
            <template #icon><icon-more /></template>
          </a-button>
          <template #content>
            <a-doption v-for="(option, index) in normalizedActions" :key="index" :value="option.value">
              {{ option.label }}
            </a-doption>
          </template>
        </a-dropdown>
      </div>
    </div>

    <p v-if="description" class="mobile-record-card__description">{{ description }}</p>

    <div v-if="highlightLabel || highlightValue" class="mobile-record-card__highlight">
      <span>{{ highlightLabel }}</span>
      <strong>{{ displayValue(highlightValue) }}</strong>
    </div>

    <dl v-if="visibleRows.length" class="mobile-record-card__rows">
      <div v-for="row in visibleRows" :key="row.label">
        <dt>{{ row.label }}</dt>
        <dd :class="{ 'is-strong': row.strong }">{{ displayValue(row.value) }}</dd>
      </div>
    </dl>
  </article>
</template>
<script setup lang="ts">
import { IconMore } from '@arco-design/web-vue/es/icon';
import { computed } from 'vue';

import StatusTag from '@/components/status-tag/index.vue';

export interface MobileRecordCardRow {
  label: string;
  value?: string | number | null;
  show?: boolean;
  strong?: boolean;
}

// 操作项同时接受两种写法：TDesign 时代的 { content, value, theme, divider }
// （现有调用方都在用）与 Arco 原生的 { label, value }，统一归一后再渲染。
// theme / divider 在 Arco 下不产生视觉差异，保留字段是为了不要求调用方同步删改。
export interface MobileRecordCardAction {
  label?: string;
  content?: string;
  value: string | number;
  disabled?: boolean;
  theme?: string;
  divider?: boolean;
}

const props = withDefaults(
  defineProps<{
    title: string;
    subtitle?: string;
    eyebrow?: string;
    description?: string;
    highlightLabel?: string;
    highlightValue?: string | number | null;
    statusLabel?: string;
    statusTheme?: string;
    statusMap?: Record<string, any>;
    status?: number | string;
    rows?: MobileRecordCardRow[];
    actionOptions?: MobileRecordCardAction[];
    selectable?: boolean;
    selected?: boolean;
  }>(),
  {
    subtitle: '',
    eyebrow: '',
    description: '',
    highlightLabel: '',
    highlightValue: '',
    statusLabel: '',
    statusTheme: 'default',
    statusMap: undefined,
    status: undefined,
    rows: () => [],
    actionOptions: () => [],
    selectable: false,
    selected: false,
  },
);

const emit = defineEmits<{
  (event: 'action', value: unknown): void;
  (event: 'select', value: boolean): void;
}>();

const visibleRows = computed(() => props.rows.filter((row) => row.show !== false));

const normalizedActions = computed(() =>
  props.actionOptions.map((option) => ({
    value: option.value,
    label: option.label ?? option.content ?? String(option.value),
  })),
);

// statusConfig 的语义名 → Arco Tag 色名
const STATUS_TAG_COLOR: Record<string, string> = {
  success: 'green',
  warning: 'orange',
  danger: 'red',
  info: 'gray',
  primary: 'arcoblue',
  blue: 'arcoblue',
  purple: 'purple',
};

const statusTagColor = computed(() => STATUS_TAG_COLOR[props.statusTheme] || undefined);

function displayValue(value: string | number | null | undefined) {
  if (value === null || value === undefined || value === '') return '-';
  return String(value);
}

function handleAction(value: unknown) {
  emit('action', value);
}
</script>
<style lang="less" scoped>
.mobile-record-card {
  position: relative;
  overflow: hidden;
  background: var(--color-bg-2);
  border: 1px solid var(--color-border-2);
  border-radius: var(--border-radius-large);
}

.mobile-record-card.is-selected {
  background: var(--color-fill-1);
  border-color: rgb(var(--primary-3));
}

.mobile-record-card__select {
  position: absolute;
  top: 8px;
  left: 10px;
  z-index: 1;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 28px;
  height: 28px;
}

.mobile-record-card.is-selectable .mobile-record-card__head {
  padding-left: 44px;
}

.mobile-record-card__head {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto;
  gap: 8px;
  align-items: center;
  min-height: 54px;
  padding: 10px 12px;
  border-bottom: 1px solid var(--color-border-2);
}

.mobile-record-card__title {
  display: flex;
  flex-direction: column;
  gap: 4px;
  align-items: flex-start;
  min-width: 0;
}

.mobile-record-card__eyebrow {
  color: var(--color-text-3);
  font-weight: 600;
  font-size: 12px;
  line-height: 1;
}

.mobile-record-card__title strong {
  max-width: 100%;
  overflow: hidden;
  color: var(--color-text-1);
  font-weight: 600;
  font-size: 14px;
  line-height: 20px;
  white-space: nowrap;
  text-overflow: ellipsis;
}

.mobile-record-card__tools {
  display: flex;
  gap: 4px;
  align-items: center;
  min-width: 0;
}

.mobile-record-card__more {
  width: 44px;
  min-width: 44px;
  height: 44px;
  min-height: 44px;
  padding: 0;
  color: var(--color-text-3);
}

.mobile-record-card__description {
  display: -webkit-box;
  overflow: hidden;
  padding: 8px 12px;
  margin: 0;
  color: var(--color-text-2);
  font-size: 12px;
  line-height: 20px;
  border-bottom: 1px solid var(--color-border-2);
  -webkit-box-orient: vertical;
  -webkit-line-clamp: 2;
}

.mobile-record-card__highlight {
  display: flex;
  gap: 10px;
  align-items: baseline;
  justify-content: space-between;
  padding: 10px 12px 8px;
  border-bottom: 1px solid var(--color-border-2);
}

.mobile-record-card__highlight span {
  color: var(--color-text-3);
  font-size: 12px;
}

.mobile-record-card__highlight strong {
  color: rgb(var(--primary-6));
  font-weight: 600;
  font-size: 20px;
  line-height: 1.2;
  font-variant-numeric: tabular-nums;
}

.mobile-record-card__rows {
  display: grid;
  grid-template-columns: 1fr;
  gap: 0;
  padding: 8px 12px 9px;
  margin: 0;
}

.mobile-record-card__rows div {
  display: grid;
  grid-template-columns: 62px minmax(0, 1fr);
  align-items: center;
  min-width: 0;
  padding: 3px 0;
}

.mobile-record-card__rows dt {
  color: var(--color-text-3);
  font-size: 12px;
  line-height: 20px;
}

.mobile-record-card__rows dd {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  min-width: 0;
  margin: 0;
  overflow: hidden;
  color: var(--color-text-1);
  font-weight: 500;
  font-size: 14px;
  line-height: 20px;
  text-align: right;
  white-space: nowrap;
  text-overflow: ellipsis;
}

.mobile-record-card__rows dd.is-strong {
  font-weight: 600;
}

.mobile-record-card :deep(.arco-tag) {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  box-sizing: border-box;
  min-width: 44px;
  padding-right: 8px;
  padding-left: 8px;
}
</style>
