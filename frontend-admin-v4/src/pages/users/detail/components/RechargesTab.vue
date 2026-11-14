<template>
  <!-- 页签内列表：结构与 ListPageLayout 同构（筛选 → 分隔线 → 工具栏 → 表格）。
       外层白卡由用户详情页的 tabs 卡承担，这里不再套 a-card（禁止卡片套卡片）。 -->
  <div class="user-detail-tab">
    <a-form :model="state.filters" layout="inline" class="user-detail-tab__filter" @submit.prevent>
      <a-form-item>
        <a-select
          v-model="state.filters.direction"
          class="user-detail-tab__filter-control"
          allow-clear
          placeholder="方向"
          @change="search"
        >
          <a-option label="充值入账" value="in" />
          <a-option label="退款冲抵" value="out" />
        </a-select>
      </a-form-item>
    </a-form>

    <a-divider class="user-detail-tab__divider" />

    <div class="user-detail-tab__toolbar">
      <a-button v-if="canRecharge" type="primary" @click="emit('recharge')">
        <template #icon><icon-plus /></template>
        手动充值
      </a-button>
    </div>

    <div class="table-scroll">
      <a-table
        row-key="id"
        :data="state.list"
        :columns="columns"
        :loading="state.loading"
        :pagination="pagination"
        :bordered="false"
        :hoverable="true"
        aria-label="用户充值记录列表"
        @page-change="(page: number) => handlePageChange({ current: page, pageSize: pagination.pageSize } as any)"
      >
        <template #empty>
          <a-empty :description="hasActiveFilters ? '未找到匹配结果' : '暂无数据'" />
        </template>
        <template #recordTime="{ record }">{{ formatDateTime(record.created_at) }}</template>
        <template #recordAmount="{ record }">
          <span :class="record.direction === 'out' ? 'amount-down' : 'amount-up'">{{ signedAmount(record) }}</span>
        </template>
        <template #recordEntryType="{ record }">
          <a-tag :color="arcoTagColor(record.direction === 'out' ? 'danger' : 'success')">{{
            entryTypeLabel(record.entry_type)
          }}</a-tag>
        </template>
        <template #recordInvoice="{ record }">{{ record.invoice_no || '-' }}</template>
      </a-table>
    </div>
  </div>
</template>
<script setup lang="ts">
import type { TableColumnData } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { IconPlus } from '@arco-design/web-vue/es/icon';
import { computed, onMounted, reactive } from 'vue';

import type { PageParams, UserRechargeRecord } from '@/api/user';
import { userApi } from '@/api/user';
import { COMPACT_PAGE_SIZE_OPTIONS } from '@/constants/pagination';
import { AdminPermissions } from '@/constants/permissions';
import { arcoTagColor } from '@/utils/arcoStatus';
import { formatDateTime, formatMoney } from '@/utils/format';
import { hasAdminPermission } from '@/utils/permission';
import { errorMessage } from '@/utils/userMessage';

const props = defineProps<{ userId: number | string }>();
const emit = defineEmits<{ (event: 'recharge'): void }>();

const canRecharge = computed(() => hasAdminPermission(AdminPermissions.USER_RECHARGE));

const ENTRY_TYPE_LABELS: Record<string, string> = {
  third_party_payment: '在线支付',
  manual_recharge: '手工充值',
  account_recharge: '余额充值',
  refund_offset: '退款冲抵',
};

interface TabPageState {
  loading: boolean;
  list: UserRechargeRecord[];
  total: number;
  page: number;
  pageSize: number;
  filters: Record<string, string | number>;
}

const state = reactive<TabPageState>({
  loading: false,
  list: [],
  total: 0,
  page: 1,
  pageSize: 10,
  filters: { direction: '' },
});

// 空态文案区分「未筛选但无数据」与「筛选后无匹配」（docs/DESIGN.md 术语表）
const hasActiveFilters = computed(() => Boolean(state.filters.direction));

/** 列表请求序号，用于丢弃过期响应 */
let requestSeq = 0;

const columns: TableColumnData[] = [
  { title: '时间', dataIndex: 'recordTime', width: 180, slotName: 'recordTime' },
  { title: '充值单号', dataIndex: 'record_no', width: 220 },
  { title: '方式', dataIndex: 'recordEntryType', width: 120, slotName: 'recordEntryType' },
  { title: '金额', dataIndex: 'recordAmount', width: 140, align: 'right', slotName: 'recordAmount' },
  { title: '关联账单', dataIndex: 'recordInvoice', width: 200, slotName: 'recordInvoice' },
  { title: '操作人', dataIndex: 'operator_name', width: 140 },
  { title: '备注', dataIndex: 'remark', ellipsis: true },
];

const pagination = computed(() => ({
  current: state.page,
  pageSize: state.pageSize,
  total: state.total,
  pageSizeOptions: COMPACT_PAGE_SIZE_OPTIONS,
  showJumper: true,
}));

function entryTypeLabel(value: unknown) {
  return ENTRY_TYPE_LABELS[String(value)] || String(value || '-');
}

// 后端退款冲抵记录的 amount 本身已带负号（FinanceDocumentService 的 refund_offset），
// 因此这里只能由 formatMoney 统一排负号，不能再按 direction 手工拼一次前缀，
// 否则会渲染成「--¥100.00」（docs/DESIGN.md §6 金额符号口径）。
function signedAmount(row: UserRechargeRecord) {
  return formatMoney(row.amount);
}

async function load() {
  // 请求竞态防护：连续筛选/翻页时只允许最后一次请求回写结果（docs/FRONTEND.md）
  const currentSeq = ++requestSeq;
  state.loading = true;
  try {
    const params: PageParams = { ...state.filters, page: state.page, page_size: state.pageSize };
    const response = await userApi.rechargeRecords(props.userId, params);
    if (currentSeq !== requestSeq) return;
    state.list = Array.isArray(response.list) ? response.list : [];
    state.total = Number(response.total || 0);
    state.page = Number(response.page || state.page);
    state.pageSize = Number(response.page_size || state.pageSize);
  } catch (error) {
    if (currentSeq !== requestSeq) return;
    Message.error(errorMessage(error, '加载充值记录失败'));
  } finally {
    if (currentSeq === requestSeq) state.loading = false;
  }
}

function search() {
  state.page = 1;
  load();
}

function handlePageChange(pageInfo: { current: number; pageSize: number; total: number }) {
  state.page = pageInfo.current;
  state.pageSize = pageInfo.pageSize;
  load();
}

defineExpose({ reload: load });

onMounted(load);
</script>
<style lang="less" scoped>
/* 页签内列表的区块节奏对齐 ListPageLayout：筛选 → 16px 分隔线 → 工具栏 → 表格。
   外层白卡与内边距由父级详情页的 tabs 卡提供，这里只负责纵向排布。 */
.user-detail-tab {
  display: flex;
  min-width: 0;
  flex-direction: column;
}

.user-detail-tab__filter {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  align-items: center;

  /* Arco 的 inline 表单自带右/下外边距，与骨架一致地清零，改由 gap 控制 */
  :deep(.arco-form-item) {
    margin-right: 0;
    margin-bottom: 0;
  }
}

.user-detail-tab__filter-control {
  width: 9rem;
}

.user-detail-tab__divider {
  margin: 16px 0;
}

.user-detail-tab__toolbar {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  align-items: center;
  margin-bottom: 16px;
}

/* 金额涨跌色：父级 index.less 把这组类写在 `.user-detail-page` 作用域里，父 scope 属性
   不会落到子组件内部节点，涨跌色此前实际不生效。这里在子组件自身补一份，
   取值与父级一致（success-7 / danger-7），类名保持不变以兼容 e2e 选择器。 */
.amount-up {
  color: rgb(var(--success-7));
}

.amount-down {
  color: rgb(var(--danger-7));
}

@media (max-width: 767.98px) {
  .user-detail-tab__filter {
    flex-direction: column;
    align-items: stretch;
  }

  .user-detail-tab__filter-control {
    width: 100%;
  }
}
</style>
