<template>
  <div class="top-panel">
    <a-card
      v-for="card in cards"
      :key="card.key"
      :bordered="false"
      class="stat-card"
      :class="{ 'is-clickable': Boolean(card.to) }"
      :tabindex="card.to ? 0 : undefined"
      :role="card.to ? 'link' : undefined"
      @click="go(card.to)"
      @keydown.enter.prevent="go(card.to)"
      @keydown.space.prevent="go(card.to)"
    >
      <div class="stat-card__body">
        <div class="stat-card__info">
          <span class="stat-card__label">{{ card.label }}</span>
          <div v-if="loading" class="stat-card__skeleton">
            <a-skeleton :animation="true">
              <a-skeleton-line :rows="1" :line-height="14" :widths="['56px']" />
              <a-skeleton-line :rows="1" :line-height="26" :widths="['116px']" />
              <a-skeleton-line :rows="1" :line-height="14" :widths="['84px']" />
            </a-skeleton>
          </div>
          <template v-else>
            <span class="stat-card__value" :title="card.value">{{ card.value }}</span>
            <div class="stat-card__meta">
              <span v-if="card.trend" class="stat-card__trend" :class="`is-${card.trend.direction}`">
                <component :is="trendIcon(card.trend.direction)" />
                {{ card.trend.text }}
              </span>
              <span v-if="card.hint" class="stat-card__hint">{{ card.hint }}</span>
            </div>
          </template>
        </div>
        <div class="stat-card__icon" :class="`is-${card.tone}`">
          <component :is="card.icon" />
        </div>
      </div>
    </a-card>
  </div>
</template>
<script setup lang="ts">
import {
  IconArrowDown,
  IconArrowUp,
  IconBarChart,
  IconMessage,
  IconSafe,
  IconUser,
} from '@arco-design/web-vue/es/icon';
import { computed } from 'vue';
import { useRouter } from 'vue-router';

import type { DashboardStats } from '@/api/admin';
import { formatMetricCents } from '@/utils/format';

defineOptions({ name: 'DashboardTopPanel' });

const props = defineProps<{
  stats: DashboardStats;
  loading?: boolean;
}>();

const router = useRouter();

/** 指标卡数量：正整数展示，空值归零 */
function countText(value: unknown): string {
  return String(Number(value ?? 0));
}

interface TrendInfo {
  direction: 'up' | 'down' | 'flat';
  text: string;
}

/**
 * 环比文案。昨日为 0 时不给百分比，避免出现除以零的误导性增幅。
 * 颜色遵循国内看板「涨红跌绿」约定，见样式 .stat-card__trend。
 */
function buildTrend(current: unknown, previous: unknown): TrendInfo | null {
  const cur = Number(current ?? 0);
  const prev = Number(previous ?? 0);
  if (!Number.isFinite(cur) || !Number.isFinite(prev)) return null;
  if (prev === 0) {
    if (cur === 0) return null;
    return { direction: 'up', text: '较昨日新增' };
  }

  const diff = cur - prev;
  if (diff === 0) {
    return { direction: 'flat', text: '较昨日持平' };
  }

  const percent = Math.abs((diff / prev) * 100);
  const percentText = percent >= 100 ? `${Math.round(percent)}%` : `${percent.toFixed(1)}%`;
  return {
    direction: diff > 0 ? 'up' : 'down',
    text: `较昨日 ${percentText}`,
  };
}

/** 环比方向图标：涨跌箭头只做视觉提示，文案已表达方向 */
function trendIcon(direction: TrendInfo['direction']) {
  return direction === 'down' ? IconArrowDown : IconArrowUp;
}

const cards = computed(() => [
  {
    key: 'today_income',
    label: '今日营业额',
    // income_cents 是整数分，formatMetricMoney 按元展示。
    value: formatMetricCents(props.stats?.today?.income_cents),
    trend: buildTrend(props.stats?.today?.income_cents, props.stats?.yesterday?.income_cents),
    hint: `今日新增账单 ${countText(props.stats?.today?.new_invoices)}`,
    icon: IconSafe,
    tone: 'brand',
    to: '/admin/finance/invoices',
  },
  {
    key: 'month_income',
    label: '本月营业额',
    value: formatMetricCents(props.stats?.month?.income_cents),
    trend: null,
    hint: `本月新增账单 ${countText(props.stats?.month?.new_invoices)}`,
    icon: IconBarChart,
    tone: 'success',
    to: '/admin/finance/invoices',
  },
  {
    key: 'open_tickets',
    label: '未处理工单',
    value: countText(props.stats?.todos?.open_tickets),
    trend: null,
    hint: `待支付账单 ${countText(props.stats?.todos?.unpaid_invoices)}`,
    icon: IconMessage,
    tone: 'warning',
    to: '/admin/tickets',
  },
  {
    key: 'today_new_users',
    label: '今日新增用户',
    value: countText(props.stats?.today?.new_users),
    trend: buildTrend(props.stats?.today?.new_users, props.stats?.yesterday?.new_users),
    hint: `累计用户 ${countText(props.stats?.counts?.total_users)}`,
    icon: IconUser,
    tone: 'brand',
    to: '/admin/users',
  },
]);

function go(to?: string) {
  if (to) router.push(to);
}
</script>
<style lang="less" scoped>
.top-panel {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 16px;
}

.stat-card {
  transition:
    box-shadow 0.2s ease,
    transform 0.2s ease;

  :deep(.arco-card-body) {
    padding: 20px;
  }

  &.is-clickable {
    cursor: pointer;

    &:hover {
      box-shadow: 0 4px 10px rgba(0, 0, 0, 0.1);
      transform: translateY(-1px);
    }

    &:focus-visible {
      outline: 2px solid rgb(var(--primary-3));
      outline-offset: 2px;
    }
  }
}

.stat-card__body {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}

.stat-card__info {
  display: flex;
  min-width: 0;
  flex-direction: column;
  gap: 4px;
}

.stat-card__label {
  color: var(--color-text-2);
  font-size: 12px;
  line-height: 1.4;
}

.stat-card__value {
  overflow: hidden;
  color: var(--color-text-1);
  font-size: 28px;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
  line-height: 1.2;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.stat-card__meta {
  display: flex;
  min-width: 0;
  align-items: center;
  gap: 8px;
}

.stat-card__trend {
  display: inline-flex;
  flex: none;
  align-items: center;
  gap: 2px;
  padding: 0 6px;
  border-radius: var(--border-radius-small);
  font-size: 12px;
  font-variant-numeric: tabular-nums;
  line-height: 18px;
  white-space: nowrap;

  :deep(.arco-icon) {
    font-size: 12px;
  }

  /* 国内看板约定：涨红跌绿，与欧美配色相反 */
  &.is-up {
    background: rgb(var(--danger-1));
    color: rgb(var(--danger-7));
  }

  &.is-down {
    background: rgb(var(--success-1));
    color: rgb(var(--success-7));
  }

  &.is-flat {
    background: var(--color-fill-2);
    color: var(--color-text-2);
  }
}

.stat-card__hint {
  overflow: hidden;
  color: var(--color-text-3);
  font-size: 12px;
  font-variant-numeric: tabular-nums;
  line-height: 1.4;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.stat-card__skeleton {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.stat-card__icon {
  display: flex;
  flex: none;
  align-items: center;
  justify-content: center;
  width: 48px;
  height: 48px;
  border-radius: var(--border-radius-large);

  :deep(.arco-icon) {
    font-size: 20px;
  }

  &.is-brand {
    background: rgb(var(--primary-1));
    color: rgb(var(--primary-6));
  }

  &.is-success {
    background: rgb(var(--success-1));
    color: rgb(var(--success-6));
  }

  &.is-warning {
    background: rgb(var(--warning-1));
    color: rgb(var(--warning-6));
  }
}

@media (max-width: 1024px) {
  .top-panel {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}

@media (max-width: 767.98px) {
  .top-panel {
    grid-template-columns: minmax(0, 1fr);
  }

  .stat-card__value {
    font-size: 20px;
  }
}
</style>
