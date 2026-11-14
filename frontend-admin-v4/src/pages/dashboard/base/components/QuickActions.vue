<template>
  <a-card :bordered="false" class="quick-actions" title="快捷入口">
    <template #extra><span class="quick-actions__hint">常用管理页面一键直达</span></template>
    <div v-if="visibleActions.length" class="quick-grid">
      <button
        v-for="action in visibleActions"
        :key="action.key"
        type="button"
        class="quick-item"
        :aria-label="`前往${action.label}`"
        @click="go(action.to)"
      >
        <span class="quick-item__icon">
          <component :is="action.icon" />
        </span>
        <span class="quick-item__label">{{ action.label }}</span>
      </button>
    </div>
    <a-empty v-else class="quick-empty" description="暂无可访问的快捷入口" />
  </a-card>
</template>
<script setup lang="ts">
import {
  IconApps,
  IconFile,
  IconMessage,
  IconSafe,
  IconSettings,
  IconStorage,
  IconTag,
  IconUser,
} from '@arco-design/web-vue/es/icon';
import { computed } from 'vue';
import { useRouter } from 'vue-router';

import { AdminPermissions } from '@/constants/permissions';
import { hasAdminPermission } from '@/utils/permission';

defineOptions({ name: 'DashboardQuickActions' });

const router = useRouter();

const actions = [
  {
    key: 'invoices',
    label: '账单管理',
    to: '/admin/finance/invoices',
    icon: IconSafe,
    permission: AdminPermissions.INVOICE_LIST,
  },
  {
    key: 'orders',
    label: '订单管理',
    to: '/admin/finance/orders',
    icon: IconFile,
    permission: AdminPermissions.ORDER_LIST,
  },
  {
    key: 'tickets',
    label: '工单处理',
    to: '/admin/tickets',
    icon: IconMessage,
    permission: AdminPermissions.TICKET_LIST,
  },
  { key: 'users', label: '用户管理', to: '/admin/users', icon: IconUser, permission: AdminPermissions.USER_LIST },
  {
    key: 'services',
    label: '服务实例',
    to: '/admin/services',
    icon: IconStorage,
    permission: AdminPermissions.PRODUCT_LIST,
  },
  {
    key: 'products',
    label: '商品管理',
    to: '/admin/products',
    icon: IconApps,
    permission: AdminPermissions.PRODUCT_LIST,
  },
  { key: 'coupons', label: '优惠券', to: '/admin/coupons', icon: IconTag, permission: AdminPermissions.PRODUCT_LIST },
  {
    key: 'logs',
    label: '系统日志',
    to: '/admin/logs/runtime',
    icon: IconSettings,
    permission: AdminPermissions.LOG_LIST,
  },
];

// 只展示当前账号有权限进入的入口，避免点击后落到 403
const visibleActions = computed(() => actions.filter((action) => hasAdminPermission(action.permission)));

function go(to: string) {
  router.push(to);
}
</script>
<style lang="less" scoped>
.quick-actions__hint {
  color: var(--color-text-3);
  font-size: 12px;
}

.quick-grid {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 12px;
}

.quick-item {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 12px 14px;
  border: 1px solid transparent;
  border-radius: var(--border-radius-medium);
  background: var(--color-fill-2);
  color: inherit;
  cursor: pointer;
  font: inherit;
  transition:
    border-color 0.2s ease,
    background-color 0.2s ease,
    color 0.2s ease;

  &:hover {
    border-color: rgb(var(--primary-6));
    background: rgb(var(--primary-1));
    color: rgb(var(--primary-6));
  }

  &:focus-visible {
    outline: 2px solid rgb(var(--primary-3));
    outline-offset: 2px;
  }
}

.quick-item__icon {
  display: flex;
  flex: none;
  align-items: center;
  justify-content: center;
  font-size: 18px;
  color: rgb(var(--primary-6));
}

.quick-item__label {
  overflow: hidden;
  font-size: 14px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.quick-empty {
  padding: 24px 0;
}

@media (max-width: 1200px) {
  .quick-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}
</style>
