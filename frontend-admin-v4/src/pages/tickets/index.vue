<template>
  <page-container class="tickets-page">
    <list-page-layout :mobile-view="isMobile ? 'card' : undefined">
      <template #filter>
        <a-input
          v-model="filters.keyword"
          class="tickets-filter-keyword"
          allow-clear
          placeholder="搜索工单标题或 ID"
          @press-enter="handleSearch"
          @clear="handleSearch"
        >
          <template #suffix><icon-search /></template>
        </a-input>
        <a-select
          v-model="filters.status"
          class="tickets-filter-status"
          allow-clear
          placeholder="工单状态"
          @change="handleSearch"
        >
          <a-option v-for="option in statusOptions" :key="option.value" :label="option.label" :value="option.value" />
        </a-select>
        <a-select
          v-model="filters.priority"
          class="tickets-filter-priority"
          allow-clear
          placeholder="优先级"
          @change="handleSearch"
        >
          <a-option v-for="option in priorityOptions" :key="option.value" :label="option.label" :value="option.value" />
        </a-select>
        <a-select
          v-model="filters.department"
          class="tickets-filter-department"
          allow-clear
          placeholder="工单分类"
          @change="handleSearch"
        >
          <a-option
            v-for="option in departmentOptions"
            :key="option.value"
            :label="option.label"
            :value="option.value"
          />
        </a-select>
      </template>
      <template #filter-actions>
        <a-button type="primary" @click="handleSearch">查询</a-button>
        <a-button @click="resetFilters">重置</a-button>
      </template>

      <div v-if="!isMobile" class="table-scroll">
        <a-table
          row-key="id"
          :data="list"
          :columns="columns"
          :loading="loading"
          aria-label="工单列表"
          :pagination="false"
        >
          <template #empty>
            <a-empty :description="loading ? '加载中…' : hasActiveFilters ? '未找到匹配结果' : '暂无工单记录'" />
          </template>
          <template #subject="{ record }">
            <button class="ticket-subject" type="button" @click="openDetail(record.id)">
              {{ record.subject || '-' }}
            </button>
          </template>
          <template #user="{ record }">
            <button class="ticket-user" type="button" @click="goUserDetail(record.user?.id || record.user_id)">
              {{ userName(record) }}
            </button>
          </template>
          <template #assignee="{ record }">{{ assigneeName(record) }}</template>
          <template #status="{ record }">
            <status-tag :status-map="TICKET_STATUS_MAP" :status="record.status" />
          </template>
          <template #priority="{ record }">
            <a-tag :color="arcoTagColor(priorityTheme(record.priority))">{{ priorityLabel(record.priority) }}</a-tag>
          </template>
          <template #department="{ record }">{{ departmentLabel(record.department) }}</template>
          <template #updatedAt="{ record }">{{ formatDateTime(record.updated_at || record.created_at) }}</template>
          <template #operation="{ record }">
            <a-button size="small" type="primary" @click="openDetail(record.id)">查看</a-button>
          </template>
        </a-table>
      </div>

      <!-- 手机端形态契约：9 列固定表格在 375px 无法表达，改为卡片；data-mobile-view 由 ListPageLayout 声明。
           桌面表格与手机卡片用同源的 isMobile 二选一渲染，避免两套空态并存。 -->
      <div v-if="isMobile" class="tickets-mobile-list">
        <a-spin :loading="loading">
          <div v-if="list.length" class="tickets-mobile-stack">
            <article v-for="row in list" :key="row.id" class="tickets-mobile-card">
              <div class="tickets-mobile-card__head">
                <button class="tickets-mobile-card__subject" type="button" @click="openDetail(row.id)">
                  {{ row.subject || '-' }}
                </button>
                <status-tag :status-map="TICKET_STATUS_MAP" :status="row.status" />
              </div>
              <dl class="tickets-mobile-card__meta">
                <div>
                  <dt>编号</dt>
                  <dd>#{{ row.id }}</dd>
                </div>
                <div>
                  <dt>用户</dt>
                  <dd>
                    <button
                      class="tickets-mobile-card__user"
                      type="button"
                      @click="goUserDetail(row.user?.id || row.user_id)"
                    >
                      {{ userName(row) }}
                    </button>
                  </dd>
                </div>
                <div>
                  <dt>优先级</dt>
                  <dd>
                    <a-tag :color="arcoTagColor(priorityTheme(row.priority))">{{ priorityLabel(row.priority) }}</a-tag>
                  </dd>
                </div>
                <div>
                  <dt>分类</dt>
                  <dd>{{ departmentLabel(row.department) }}</dd>
                </div>
                <div>
                  <dt>处理人</dt>
                  <dd>{{ assigneeName(row) }}</dd>
                </div>
                <div>
                  <dt>最后更新</dt>
                  <dd>{{ formatDateTime(row.updated_at || row.created_at) }}</dd>
                </div>
              </dl>
              <div class="tickets-mobile-card__actions">
                <a-button type="primary" @click="openDetail(row.id)">查看详情</a-button>
              </div>
            </article>
          </div>
          <a-empty v-else :description="hasActiveFilters ? '未找到匹配结果' : '暂无工单记录'" />
        </a-spin>
      </div>

      <template v-if="total > 0" #pagination>
        <a-pagination
          :current="pagination.page"
          :page-size="pagination.page_size"
          :total="total"
          :page-size-options="pagination.pageSizeOptions"
          show-jumper
          @change="(current: number) => handlePaginationChange({ current, pageSize: pagination.page_size })"
        />
      </template>
    </list-page-layout>
  </page-container>
</template>
<script setup lang="ts">
import './index.less';

import type { TableColumnData } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { IconSearch } from '@arco-design/web-vue/es/icon';
import { TICKET_STATUS_MAP } from '@caiwu/shared/statusConfig';
import { useRouter } from 'vue-router';

import type { TicketRecord } from '@/api/admin';
import { adminApi } from '@/api/admin';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import StatusTag from '@/components/status-tag/index.vue';
import { useListPage } from '@/hooks/useListPage';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { arcoTagColor } from '@/utils/arcoStatus';
import { formatDateTime } from '@/utils/format';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminTickets' });

const DEFAULT_STATUS_FILTER = 'ongoing';

const router = useRouter();
// 手机端形态：与 index.less 的 max-width: 767.98px 同源，用于桌面表格/移动卡片二选一渲染
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

interface TicketFilter {
  keyword: string;
  status: string | number;
  priority: string | number;
  department: string;
}

const {
  filters,
  list,
  total,
  loading,
  hasActiveFilters,
  pagination,
  handleSearch,
  resetFilters,
  handlePaginationChange,
} = useListPage<TicketFilter, TicketRecord>({
  defaultFilters: {
    keyword: '',
    status: DEFAULT_STATUS_FILTER,
    priority: '',
    department: '',
  },
  defaultPageSize: 20,
  onError: (error) => Message.error(errorMessage(error, '加载工单列表失败')),
  fetch: (params) => adminApi.tickets.list(params),
});

const columns: TableColumnData[] = [
  { title: 'ID', dataIndex: 'id', width: 70 },
  { title: '标题', dataIndex: 'subject', minWidth: 200, slotName: 'subject' },
  { title: '用户', dataIndex: 'user', width: 170, slotName: 'user' },
  { title: '处理人', dataIndex: 'assignee', width: 130, slotName: 'assignee' },
  { title: '状态', dataIndex: 'status', width: 100, slotName: 'status' },
  { title: '优先级', dataIndex: 'priority', width: 90, slotName: 'priority' },
  { title: '分类', dataIndex: 'department', width: 96, slotName: 'department' },
  { title: '最后更新', dataIndex: 'updatedAt', width: 170, slotName: 'updatedAt' },
  { title: '操作', dataIndex: 'operation', width: 80, slotName: 'operation' },
];

const statusOptions = [
  { label: '进行中', value: DEFAULT_STATUS_FILTER },
  { label: '开启', value: 0 },
  { label: '客户回复', value: 1 },
  { label: '员工回复', value: 2 },
  { label: '已关闭', value: 3 },
];
const priorityOptions = [
  { label: '低', value: 1 },
  { label: '中', value: 2 },
  { label: '高', value: 3 },
  { label: '紧急', value: 4 },
];
const departmentOptions = [
  { label: '销售', value: 'sales' },
  { label: '技术支持', value: 'support' },
  { label: '财务', value: 'billing' },
  { label: '投诉', value: 'abuse' },
];

function openDetail(id: number | string) {
  router.push(`/admin/ticket-conversations/${id}`);
}

function goUserDetail(userId: unknown) {
  if (!userId) return;
  router.push(`/admin/users/${userId}`);
}

function userName(item: TicketRecord) {
  const user = item.user || {};
  return String(user.nickname || user.display_name || user.email || `用户 #${item.user_id || '-'}`);
}

function assigneeName(item: TicketRecord) {
  const assignee = item.assignee || {};
  return String(assignee.nickname || assignee.username || '未指派');
}

function departmentLabel(value: unknown) {
  return departmentOptions.find((item) => item.value === value)?.label || String(value || '--');
}

function priorityLabel(value: unknown) {
  return priorityOptions.find((item) => item.value === Number(value))?.label || '--';
}

function priorityTheme(value: unknown): 'default' | 'success' | 'warning' | 'danger' {
  const number = Number(value);
  if (number === 2) return 'success';
  if (number === 3) return 'warning';
  if (number === 4) return 'danger';
  return 'default';
}
</script>
