<template>
  <!-- 手机端形态标记：仅手机断点渲染 data-mobile-view，供逐页适配清点（计划「统一判定口径」第 9 条） -->
  <div class="record-detail-page" :data-mobile-view="isMobile ? 'detail' : undefined">
    <!-- 顶部操作条 -->
    <div v-if="showToolbar" class="record-detail-toolbar">
      <a-button v-if="showBack" type="text" class="record-detail-toolbar__back" @click="emit('back')">
        <template #icon><icon-left /></template>
        {{ backText }}
      </a-button>
      <div v-else />
      <div class="record-detail-toolbar__actions">
        <slot name="toolbar-actions" />
        <a-button v-if="showRefresh" type="outline" :loading="loading" @click="emit('refresh')">
          <template #icon><icon-refresh /></template>
          刷新
        </a-button>
      </div>
    </div>

    <!-- 首次进入的三态统一复用本地 DataState（与列表页同一套加载/空态表达）；
         已加载完成后的刷新仍用 a-spin 原位覆盖，避免整页被替换（审查条目 A5）。
         首屏加载优先出骨架（与摘要卡同构），比居中 spinner 更少跳版；
         错误态与真实空态仍交给 DataState 区分文案（审查条目 P2-12） -->
    <div v-if="!ready && loading && !error" class="record-detail-skeleton" aria-busy="true">
      <a-skeleton :animation="true" class="record-detail-skeleton__summary">
        <a-skeleton-line :rows="3" :widths="['96px', '220px', '320px']" :line-height="16" :line-spacing="12" />
      </a-skeleton>
      <div class="record-detail-skeleton__metrics">
        <a-skeleton v-for="slot in 3" :key="slot" :animation="true" class="record-detail-skeleton__metric">
          <a-skeleton-line :rows="2" :widths="['56px', '88px']" :line-height="16" :line-spacing="8" />
        </a-skeleton>
      </div>
      <a-skeleton :animation="true" class="record-detail-skeleton__body">
        <a-skeleton-line :rows="1" :widths="['100%']" :line-height="220" />
      </a-skeleton>
    </div>
    <data-state
      v-else-if="!ready"
      :loading="loading"
      :error="error"
      :error-text="errorText"
      :empty="!loading && !error"
      :description="emptyText"
      @retry="emit('retry')"
    />
    <a-spin v-else :loading="loading" :size="16" class="record-detail-spin">
      <div class="record-detail-shell">
        <!-- 顶部核心摘要卡片 -->
        <section class="record-detail-summary">
          <div class="record-detail-summary__identity">
            <span v-if="eyebrow" class="identity-eyebrow">{{ eyebrow }}</span>
            <div class="identity-headline">
              <strong class="identity-title">{{ title || '-' }}</strong>
              <a-tooltip content="复制编号" position="top">
                <a-button
                  v-if="title"
                  type="text"
                  shape="square"
                  size="small"
                  class="copy-btn"
                  @click="copyText(title)"
                >
                  <template #icon><icon-copy /></template>
                </a-button>
              </a-tooltip>
              <a-tag v-if="statusLabel" :color="resolveTagColor(statusTheme)" class="identity-status-tag">
                {{ statusLabel }}
              </a-tag>
            </div>
            <div class="identity-sub-row">
              <span v-if="description" class="identity-description">{{ description }}</span>
              <!-- 关联快速动作药丸 -->
              <div v-if="$slots.relations" class="record-detail-relations">
                <slot name="relations" />
              </div>
            </div>
          </div>

          <!-- 右侧关键指标卡组 -->
          <div v-if="visibleMetrics.length" class="record-detail-summary__metrics">
            <div v-for="metric in visibleMetrics" :key="metric.label" class="summary-metric-card">
              <span class="metric-label">{{ metric.label }}</span>
              <strong class="metric-value" :class="{ 'is-primary': metric.primary }">
                {{ displayValue(metric.value) }}
              </strong>
            </div>
          </div>
        </section>

        <!-- 内容主体卡片 -->
        <section class="record-detail-body">
          <a-tabs
            v-if="visibleTabs.length > 1"
            :active-key="activeTab"
            class="record-detail-tabs"
            hide-content
            @change="(value: string | number) => emit('update:activeTab', String(value))"
          >
            <a-tab-pane v-for="tab in visibleTabs" :key="tab.value" :title="tab.label" />
          </a-tabs>
          <div class="record-detail-body__content">
            <slot :name="`tab-${currentTab}`" />
          </div>
        </section>
      </div>
    </a-spin>
  </div>
</template>
<script setup lang="ts">
import { IconCopy, IconLeft, IconRefresh } from '@arco-design/web-vue/es/icon';
import { computed } from 'vue';

import DataState from '@/components/data-state/index.vue';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { copyToClipboard } from '@/utils/format';

export interface RecordDetailMetric {
  label: string;
  value?: string | number | null;
  primary?: boolean;
  show?: boolean;
}

export interface RecordDetailTab {
  value: string;
  label: string;
  show?: boolean;
}

const props = withDefaults(
  defineProps<{
    loading?: boolean;
    ready?: boolean;
    /** 首次加载失败：与 loading / empty 三态互斥，交由 DataState 呈现失败与重试 */
    error?: boolean;
    errorText?: string;
    showBack?: boolean;
    showRefresh?: boolean;
    showToolbar?: boolean;
    backText?: string;
    eyebrow?: string;
    title?: string;
    description?: string;
    statusLabel?: string;
    statusTheme?: string;
    metrics?: RecordDetailMetric[];
    tabs?: RecordDetailTab[];
    activeTab?: string;
    emptyText?: string;
  }>(),
  {
    loading: false,
    ready: false,
    error: false,
    errorText: '',
    showBack: true,
    showRefresh: true,
    showToolbar: true,
    backText: '返回',
    eyebrow: '详情',
    title: '',
    description: '',
    statusLabel: '',
    statusTheme: 'default',
    metrics: () => [],
    tabs: () => [{ value: 'basic', label: '基本信息' }],
    activeTab: 'basic',
    emptyText: '暂无详情',
  },
);

const emit = defineEmits<{
  (event: 'back'): void;
  (event: 'refresh'): void;
  (event: 'retry'): void;
  (event: 'update:activeTab', value: string): void;
}>();

const visibleMetrics = computed(() => props.metrics.filter((item) => item.show !== false && item.label !== '状态'));
const visibleTabs = computed(() => props.tabs.filter((item) => item.show !== false));
const currentTab = computed(() => props.activeTab || visibleTabs.value[0]?.value || 'basic');

// 手机端形态：与 CSS 断点同源（window.innerWidth < MOBILE_BREAKPOINT）
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

function displayValue(value: string | number | null | undefined) {
  if (value === null || value === undefined || value === '') return '-';
  return String(value);
}

// statusConfig 的语义名 → Arco Tag 色名（与 StatusTag / mobile-record-card 同一套映射）
const ARCO_TAG_COLOR: Record<string, string> = {
  success: 'green',
  warning: 'orange',
  danger: 'red',
  info: 'gray',
  primary: 'arcoblue',
  blue: 'arcoblue',
  purple: 'purple',
};

function resolveTagColor(theme?: string): string | undefined {
  if (!theme) return undefined;
  return ARCO_TAG_COLOR[theme];
}

function copyText(text: string) {
  void copyToClipboard(text);
}
</script>
<style lang="less" scoped>
.record-detail-page {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.record-detail-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  min-height: 36px;

  &__back {
    padding: 0 4px;
    color: var(--color-text-2);
    font-weight: 500;

    &:hover {
      color: rgb(var(--primary-6));
    }
  }

  &__actions {
    display: flex;
    align-items: center;
    gap: 8px;
  }
}

.record-detail-shell {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

/* a-spin 包裹层需要占满宽度，否则内容区按内容收缩 */
.record-detail-spin {
  width: 100%;
}

/* 首屏骨架：与 .record-detail-summary 同一套留白与圆角，加载完成不跳版 */
.record-detail-skeleton {
  display: flex;
  flex-direction: column;
  gap: 16px;
  padding: 20px;
  background: var(--color-bg-2);
  border-radius: var(--border-radius-large);
  box-shadow: 0 1px 2px rgba(0, 0, 0, 0.06);
}

.record-detail-skeleton__summary {
  display: flex;
}

.record-detail-skeleton__metrics {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 12px;
}

.record-detail-skeleton__metric {
  padding: 12px;
  background: var(--color-fill-2);
  border-radius: var(--border-radius-medium);
}

.record-detail-skeleton__body {
  display: flex;
}

@media (max-width: 767.98px) {
  .record-detail-skeleton {
    padding: 16px;
  }

  .record-detail-skeleton__metrics {
    grid-template-columns: minmax(0, 1fr);
  }

  /* 工具栏操作按钮数量多时在手机端换行整行铺开，避免挤压标题行 */
  .record-detail-toolbar {
    flex-wrap: wrap;
    min-height: 0;

    &__actions {
      flex-wrap: wrap;
      width: 100%;
    }

    // 用 :deep()：工具栏按钮由各详情页通过 slot 传入，不带本组件的 scoped 属性，
    // 直接写 .arco-btn 只会命中组件自己渲染的那颗（如「刷新」）
    &__actions :deep(.arco-btn) {
      // 固定 50% 两列。原来用 flex: 1 1 calc(50% - 4px)：按钮数量为奇数时
      // 最后那颗会被拉伸到整行宽，看起来像误放的大按钮
      flex: 0 0 calc(50% - 4px);
      min-width: 0;
    }
  }
}

/* 顶部概览大卡片 */
.record-detail-summary {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 24px;
  padding: 20px 24px;
  background: var(--color-bg-2);
  border: 1px solid var(--color-border-2);
  border-radius: var(--border-radius-large);
  box-shadow: 0 1px 2px rgba(0, 0, 0, 0.06);

  &__identity {
    display: flex;
    flex: 1;
    flex-direction: column;
    gap: 8px;
    min-width: 0;

    .identity-eyebrow {
      color: var(--color-text-3);
      font-size: 12px;
      letter-spacing: 0.5px;
    }

    .identity-headline {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 10px;

      .identity-title {
        color: var(--color-text-1);
        font-weight: 600;
        font-size: 20px;
        line-height: 1.25;
      }

      .copy-btn {
        color: var(--color-text-3);

        &:hover {
          color: rgb(var(--primary-6));
        }
      }

      .identity-status-tag {
        padding: 2px 10px;
        font-size: 14px;
        font-weight: 500;
        border-radius: var(--border-radius-small);
      }
    }

    .identity-sub-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 14px;

      .identity-description {
        color: var(--color-text-2);
        font-size: 14px;
      }
    }
  }

  &__metrics {
    display: flex;
    flex-shrink: 0;
    align-items: stretch;
    gap: 12px;

    .summary-metric-card {
      display: flex;
      flex-direction: column;
      justify-content: center;
      gap: 4px;
      min-width: 120px;
      padding: 10px 18px;
      text-align: right;
      background: var(--color-fill-2);
      border-radius: var(--border-radius-medium);

      .metric-label {
        color: var(--color-text-3);
        font-size: 12px;
      }

      .metric-value {
        color: var(--color-text-1);
        font-weight: 600;
        font-size: 20px;
        line-height: 1.3;
        font-variant-numeric: tabular-nums;

        &.is-primary {
          color: rgb(var(--primary-6));
        }
      }
    }
  }
}

.record-detail-relations {
  display: flex;
  align-items: center;
  gap: 8px;
}

/* 主体卡片 */
.record-detail-body {
  overflow: hidden;
  background: var(--color-bg-2);
  border: 1px solid var(--color-border-2);
  border-radius: var(--border-radius-large);
  box-shadow: 0 1px 2px rgba(0, 0, 0, 0.06);

  .record-detail-tabs {
    padding: 0 16px;
    background: var(--color-bg-2);
  }

  &__content {
    padding: 20px 24px;
  }
}

@media (max-width: 1024px) {
  .record-detail-summary {
    flex-direction: column;
    align-items: stretch;

    &__metrics {
      justify-content: flex-start;
      padding-bottom: 4px;
      overflow-x: auto;
    }
  }
}

@media (max-width: 767.98px) {
  .record-detail-summary {
    padding: 16px;

    &__identity {
      .identity-headline .identity-title {
        font-size: 20px;
      }
    }

    &__metrics {
      display: grid;
      grid-template-columns: repeat(2, 1fr);
      width: 100%;

      .summary-metric-card {
        min-width: 0;
        padding: 8px 12px;
        text-align: left;

        .metric-value {
          font-size: 16px;
        }
      }
    }
  }

  .record-detail-body__content {
    padding: 16px;
  }
}
</style>
