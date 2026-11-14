<template>
  <a-card :bordered="false" class="service-overview" title="服务与资源概览">
    <template #extra><span class="service-overview__hint">服务实例运行与到期情况</span></template>

    <div class="service-metrics">
      <div class="service-metric">
        <span class="service-metric__label">累计服务</span>
        <a-skeleton v-if="loading" :animation="true" class="service-metric__skeleton">
          <a-skeleton-line :rows="1" :line-height="22" :widths="['32px']" />
        </a-skeleton>
        <template v-else>
          <span class="service-metric__value">{{ metrics.total }}</span>
          <span class="service-metric__unit">个</span>
        </template>
      </div>
      <div class="service-metric">
        <span class="service-metric__label">活跃服务</span>
        <a-skeleton v-if="loading" :animation="true" class="service-metric__skeleton">
          <a-skeleton-line :rows="1" :line-height="22" :widths="['32px']" />
        </a-skeleton>
        <template v-else>
          <span class="service-metric__value">{{ metrics.active }}</span>
          <span class="service-metric__unit">个</span>
        </template>
      </div>
      <button
        type="button"
        class="service-metric is-clickable"
        :class="{ 'is-warning': metrics.expiringSoon > 0 }"
        aria-label="查看 7 天内到期服务"
        @click="go('/admin/services')"
      >
        <span class="service-metric__label">7 天内到期</span>
        <a-skeleton v-if="loading" :animation="true" class="service-metric__skeleton">
          <a-skeleton-line :rows="1" :line-height="22" :widths="['32px']" />
        </a-skeleton>
        <template v-else>
          <span class="service-metric__value">{{ metrics.expiringSoon }}</span>
          <span class="service-metric__unit">个</span>
        </template>
      </button>
    </div>

    <div class="service-ratio">
      <div class="service-ratio__head">
        <span>活跃占比</span>
        <span class="service-ratio__percent">{{ activePercentText }}</span>
      </div>
      <div
        class="service-ratio__track"
        role="progressbar"
        :aria-valuenow="Math.round(activePercent)"
        aria-valuemin="0"
        aria-valuemax="100"
        :aria-label="`活跃服务占比 ${activePercentText}`"
      >
        <div class="service-ratio__bar" :style="{ width: `${activePercent}%` }" />
      </div>
      <p class="service-ratio__tip">
        {{
          metrics.expiringSoon > 0
            ? `${metrics.expiringSoon} 个服务将在 7 天内到期，请关注续费`
            : '近 7 天内暂无服务到期'
        }}
      </p>
    </div>
  </a-card>
</template>
<script setup lang="ts">
import { computed } from 'vue';
import { useRouter } from 'vue-router';

import type { DashboardStats } from '@/api/admin';

defineOptions({ name: 'DashboardServiceOverview' });

const props = defineProps<{
  counts?: DashboardStats['counts'];
  services?: DashboardStats['services'];
  loading?: boolean;
}>();

const router = useRouter();

function toCount(value: unknown): number {
  const num = Number(value ?? 0);
  return Number.isFinite(num) ? num : 0;
}

const metrics = computed(() => ({
  total: toCount(props.services?.total),
  active: toCount(props.counts?.active_services),
  expiringSoon: toCount(props.services?.expiring_soon),
}));

const activePercent = computed(() => {
  if (metrics.value.total <= 0) return 0;
  return Math.min(100, (metrics.value.active / metrics.value.total) * 100);
});

const activePercentText = computed(() => `${activePercent.value.toFixed(1)}%`);

function go(to: string) {
  router.push(to);
}
</script>
<style lang="less" scoped>
.service-overview__hint {
  color: var(--color-text-3);
  font-size: 12px;
}

.service-metrics {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 12px;
}

.service-metric {
  display: flex;
  align-items: baseline;
  gap: 4px;
  padding: 12px 14px;
  border: 1px solid transparent;
  border-radius: var(--border-radius-medium);
  background: var(--color-fill-2);
  color: inherit;
  font: inherit;
  text-align: left;

  &.is-clickable {
    cursor: pointer;
    transition:
      border-color 0.2s ease,
      background-color 0.2s ease;

    &:hover {
      border-color: rgb(var(--primary-6));
      background: rgb(var(--primary-1));
    }

    &:focus-visible {
      outline: 2px solid rgb(var(--primary-3));
      outline-offset: 2px;
    }
  }

  &.is-warning {
    background: rgb(var(--warning-1));
  }
}

.service-metric__skeleton {
  display: flex;
  margin-left: auto;
}

.service-metric__label {
  flex: none;
  color: var(--color-text-2);
  font-size: 12px;
}

.service-metric__value {
  margin-left: auto;
  color: var(--color-text-1);
  font-size: 20px;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
  line-height: 1.2;
}

.service-metric__unit {
  color: var(--color-text-3);
  font-size: 12px;
}

.service-ratio {
  margin-top: 16px;
}

.service-ratio__head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  color: var(--color-text-2);
  font-size: 12px;
}

.service-ratio__percent {
  color: var(--color-text-1);
  font-variant-numeric: tabular-nums;
  font-weight: 600;
}

.service-ratio__track {
  overflow: hidden;
  height: 8px;
  margin-top: 4px;
  border-radius: 999px;
  background: var(--color-fill-2);
}

.service-ratio__bar {
  height: 100%;
  border-radius: 999px;
  background: rgb(var(--primary-6));
  transition: width 0.3s ease;
}

.service-ratio__tip {
  margin: 8px 0 0;
  color: var(--color-text-3);
  font-size: 12px;
  line-height: 1.5;
}

@media (max-width: 767.98px) {
  .service-metrics {
    grid-template-columns: minmax(0, 1fr);
  }
}
</style>
