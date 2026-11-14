<template>
  <a-card :bordered="false" class="todo-panel">
    <template #title>
      <div class="todo-panel__heading">
        <span class="todo-panel__title">待办中心</span>
        <a-skeleton v-if="loading" :animation="true" class="todo-panel__tag-skeleton">
          <a-skeleton-line :rows="1" :line-height="20" :widths="['72px']" />
        </a-skeleton>
        <template v-else>
          <a-tag v-if="pendingTotal > 0" color="orange" size="small">{{ pendingTotal }} 项待处理</a-tag>
          <a-tag v-else color="green" size="small">暂无待处理</a-tag>
        </template>
      </div>
    </template>

    <div class="todo-grid">
      <button
        v-for="item in items"
        :key="item.key"
        type="button"
        class="todo-item"
        :class="{ 'is-pending': item.count > 0 }"
        :aria-label="`${item.label} ${item.count} ${item.unit}，前往处理`"
        @click="go(item.to)"
      >
        <span class="todo-item__icon" :class="`is-${item.tone}`">
          <component :is="item.icon" />
        </span>
        <span class="todo-item__main">
          <span class="todo-item__label">{{ item.label }}</span>
          <a-skeleton v-if="loading" :animation="true" class="todo-item__skeleton">
            <a-skeleton-line :rows="1" :line-height="22" :widths="['56px']" />
          </a-skeleton>
          <span v-else class="todo-item__count">
            <strong>{{ item.count }}</strong>
            <em>{{ item.unit }}</em>
          </span>
        </span>
        <icon-right class="todo-item__arrow" />
      </button>
    </div>
  </a-card>
</template>
<script setup lang="ts">
import { IconCheckCircle, IconFile, IconMessage, IconRight, IconSafe } from '@arco-design/web-vue/es/icon';
import { computed } from 'vue';
import { useRouter } from 'vue-router';

import type { DashboardStats } from '@/api/admin';

defineOptions({ name: 'DashboardTodoPanel' });

const props = defineProps<{
  todos?: DashboardStats['todos'];
  loading?: boolean;
}>();

const router = useRouter();

function toCount(value: unknown): number {
  const num = Number(value ?? 0);
  return Number.isFinite(num) ? num : 0;
}

const items = computed(() => [
  {
    key: 'unpaid_invoices',
    label: '待支付账单',
    unit: '笔',
    count: toCount(props.todos?.unpaid_invoices),
    icon: IconFile,
    tone: 'brand',
    to: '/admin/finance/invoices',
  },
  {
    key: 'open_tickets',
    label: '未处理工单',
    unit: '个',
    count: toCount(props.todos?.open_tickets),
    icon: IconMessage,
    tone: 'warning',
    to: '/admin/tickets',
  },
  {
    key: 'pending_verifications',
    label: '待审核实名',
    unit: '条',
    count: toCount(props.todos?.pending_verifications),
    icon: IconCheckCircle,
    tone: 'success',
    to: '/admin/users/verification',
  },
  {
    key: 'pending_withdrawals',
    label: '待处理提现',
    unit: '笔',
    count: toCount(props.todos?.pending_withdrawals),
    icon: IconSafe,
    tone: 'error',
    to: '/admin/referral/withdrawals',
  },
]);

const pendingTotal = computed(() => items.value.reduce((sum, item) => sum + item.count, 0));

function go(to: string) {
  router.push(to);
}
</script>
<style lang="less" scoped>
.todo-panel {
  // 让待办条目铺满卡片，首项文字与卡片标题左对齐
  :deep(.arco-card-body) {
    padding: 0;
  }
}

.todo-panel__heading {
  display: flex;
  align-items: center;
  gap: 8px;
}

.todo-panel__tag-skeleton {
  display: flex;
}

.todo-item__skeleton {
  display: flex;
}

.todo-panel__title {
  font-size: 16px;
  font-weight: 600;
}

.todo-grid {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
}

// 外层已是卡片，内层不再套边框方块：整条铺满卡片，用发丝分隔线切分，悬停整块高亮
.todo-item {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 16px 20px;
  color: inherit;
  cursor: pointer;
  background: transparent;
  border: 0;
  font: inherit;
  text-align: left;
  transition: background-color 0.2s ease;

  // 分隔线只在同一行的相邻项之间出现，行首不画
  & + & {
    border-left: 1px solid var(--color-border-2);
  }

  &:hover {
    background: var(--color-fill-2);
  }

  &:focus-visible {
    outline: 2px solid rgb(var(--primary-3));
    outline-offset: -2px;
  }
}

.todo-item__icon {
  display: flex;
  flex: none;
  align-items: center;
  justify-content: center;
  width: 40px;
  height: 40px;
  border-radius: var(--border-radius-medium);
  font-size: 20px;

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

  &.is-error {
    background: rgb(var(--danger-1));
    color: rgb(var(--danger-6));
  }
}

.todo-item__main {
  display: flex;
  min-width: 0;
  flex: 1;
  flex-direction: column;
  gap: 2px;
}

.todo-item__label {
  overflow: hidden;
  color: var(--color-text-2);
  font-size: 12px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.todo-item__count {
  display: flex;
  align-items: baseline;
  gap: 4px;

  strong {
    color: var(--color-text-1);
    font-size: 20px;
    font-weight: 600;
    font-variant-numeric: tabular-nums;
    line-height: 1.2;
  }

  em {
    color: var(--color-text-3);
    font-size: 12px;
    font-style: normal;
  }
}

/* 有待办时高亮数值，全部为 0 时保持中性灰，避免误报 */
.todo-item:not(.is-pending) .todo-item__count strong {
  color: var(--color-text-2);
}

.todo-item__arrow {
  flex: none;
  color: var(--color-text-3);
}

@media (max-width: 1200px) {
  .todo-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }

  // 两列时第 3 项换行成了行首，去掉它继承来的左分隔线
  .todo-item:nth-child(odd) {
    border-left: 0;
  }
}

@media (max-width: 767.98px) {
  .todo-grid {
    grid-template-columns: minmax(0, 1fr);
  }

  // 单列改成横向分隔线
  .todo-item + .todo-item {
    border-top: 1px solid var(--color-border-2);
    border-left: 0;
  }
}
</style>
