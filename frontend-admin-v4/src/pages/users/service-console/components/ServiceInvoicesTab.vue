<template>
  <!-- 账单 tab 是服务控制台详情卡内的一个页签，不是独立列表页：
       这里不能再套 ListPageLayout（它会渲染第二张 a-card，形成卡片套卡片）。
       因此保留「筛选行 + 表格 + 表格原生分页」的单层结构，三态走表格原生 loading + #empty。 -->
  <section class="console-tab-section">
    <a-form :model="state.filters" layout="inline" class="console-tab-filterbar" @submit.prevent>
      <a-form-item>
        <a-select
          v-model="state.filters.status"
          allow-clear
          placeholder="状态"
          class="console-tab-filter"
          @change="search"
        >
          <a-option v-for="option in statusOptions" :key="option.value" :label="option.label" :value="option.value" />
        </a-select>
      </a-form-item>
      <a-form-item>
        <a-select
          v-model="state.filters.type"
          allow-clear
          placeholder="类型"
          class="console-tab-filter"
          @change="search"
        >
          <a-option v-for="option in typeOptions" :key="option.value" :label="option.label" :value="option.value" />
        </a-select>
      </a-form-item>
    </a-form>

    <div class="console-table-scroll">
      <a-table
        row-key="id"
        :data="state.list"
        :columns="columns"
        :loading="state.loading"
        :pagination="pagination"
        aria-label="服务账单列表"
        @page-change="(page: number) => handlePageChange({ current: page, pageSize: pagination.pageSize } as any)"
      >
        <template #empty>
          <a-empty :description="state.loading ? '加载中…' : hasActiveFilters ? '未找到匹配结果' : '暂无账单'" />
        </template>
        <template #invoiceAmount="{ record }">{{ formatMoney(record.amount) }}</template>
        <template #invoiceStatus="{ record }">
          <a-tag :color="arcoTagColor(invoiceStatusTheme(record.status))">{{
            invoiceStatusLabel(record.status)
          }}</a-tag>
        </template>
        <template #invoiceType="{ record }">{{ record.type_label || invoiceTypeLabel(record.type) }}</template>
        <template #invoicePeriod="{ record }">
          <div class="stack-cell">
            <strong>{{ formatDateTime(record.created_at) }}</strong>
            <span>支付 {{ record.paid_at ? formatDateTime(record.paid_at) : '未支付' }}</span>
          </div>
        </template>
        <template #invoiceOperation="{ record }">
          <div class="console-record-actions">
            <a-button size="small" type="primary" @click="goToInvoiceDetail(record)">详情</a-button>
            <a-button
              v-if="isCancelableInvoice(record)"
              size="small"
              status="danger"
              type="text"
              @click="handleCancelInvoice(record)"
              >取消</a-button
            >
          </div>
        </template>
      </a-table>
    </div>
  </section>
</template>
<script setup lang="ts">
import type { TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { INVOICE_STATUS_MAP, toSelectOptions } from '@caiwu/shared/statusConfig';
import { computed, onMounted, reactive } from 'vue';
import { useRouter } from 'vue-router';

import { adminApi } from '@/api/admin';
import type { PageParams } from '@/api/user';
import { userApi } from '@/api/user';
import { COMPACT_PAGE_SIZE_OPTIONS } from '@/constants/pagination';
import { invoiceStatusLabel, invoiceStatusTheme, invoiceTypeLabel } from '@/pages/users/detail/statusDisplay';
import { arcoTagColor } from '@/utils/arcoStatus';
import { formatDateTime, formatMoney } from '@/utils/format';
import { errorMessage } from '@/utils/userMessage';

type Row = Record<string, any>;

interface TabPageState {
  loading: boolean;
  list: Row[];
  total: number;
  page: number;
  pageSize: number;
  filters: Record<string, string | number>;
}

const props = defineProps<{ userId: number | string; serviceId: number | string }>();

const statusOptions = toSelectOptions(INVOICE_STATUS_MAP, false);
const typeOptions = [
  { label: '新购', value: 'new' },
  { label: '续费', value: 'renew' },
  { label: '充值', value: 'recharge' },
  { label: '扣款', value: 'deduction' },
  { label: '附加配置', value: 'upgrade' },
  { label: '退款', value: 'refund' },
  { label: '推荐奖励', value: 'referral_credit' },
  { label: '手工', value: 'manual' },
];

const state = reactive<TabPageState>({
  loading: false,
  list: [],
  total: 0,
  page: 1,
  pageSize: 10,
  filters: { status: '', type: '' },
});

// 空态文案区分「未筛选但无数据」与「筛选后无匹配」（docs/DESIGN.md 术语表）
const hasActiveFilters = computed(() => Boolean(state.filters.status) || Boolean(state.filters.type));

const router = useRouter();

/** 列表请求序号，用于丢弃过期响应 */
let requestSeq = 0;

/** 跳转财务账单详情页。 */
function goToInvoiceDetail(row: Record<string, unknown>) {
  const id = Number(row?.id ?? 0);
  if (!id) return;
  router.push(`/admin/finance/invoices/${id}`);
}

/** 仅未关联已支付订单的待支付账单可取消，与用户详情页账单 tab 保持一致。 */
function isCancelableInvoice(row: Record<string, unknown>): boolean {
  const order = (row?.order ?? {}) as Record<string, unknown>;
  const orderId = Number(order.id || row?.order_id || 0);
  const orderStatus = Number(order.status ?? -1);
  const invoiceStatus = Number(row?.status ?? -1);
  return orderId > 0 && orderStatus === 0 && invoiceStatus === 0;
}

// 与 users/detail 的账单表同一套收敛口径：生成/支付合并双行（省 190px），
// 金额 120→130（不得截断），编号加 ellipsis + tooltip（详情可看全文）。
const columns: TableColumnData[] = [
  { title: '账单编号', dataIndex: 'invoice_no', width: 170, ellipsis: true, tooltip: true },
  { title: '生成 / 支付', dataIndex: 'invoicePeriod', width: 170, slotName: 'invoicePeriod' },
  { title: '到期时间', dataIndex: 'due_date', width: 120 },
  { title: '金额', dataIndex: 'invoiceAmount', width: 130, align: 'right', slotName: 'invoiceAmount' },
  { title: '支付方式', dataIndex: 'payment_summary.gateway', width: 110, ellipsis: true },
  { title: '状态', dataIndex: 'invoiceStatus', width: 96, slotName: 'invoiceStatus' },
  { title: '账单类型', dataIndex: 'invoiceType', width: 110, slotName: 'invoiceType' },
  { title: '操作', dataIndex: 'invoiceOperation', width: 170, slotName: 'invoiceOperation' },
];

const pagination = computed(() => ({
  current: state.page,
  pageSize: state.pageSize,
  total: state.total,
  pageSizeOptions: COMPACT_PAGE_SIZE_OPTIONS,
  showJumper: true,
}));

async function load() {
  // 请求竞态防护：连续筛选/翻页时只允许最后一次请求回写结果（docs/FRONTEND.md）
  const currentSeq = ++requestSeq;
  state.loading = true;
  try {
    // service_id 由后端按账单归属实例过滤，其余筛选与用户维度账单保持一致
    const params: PageParams = {
      ...state.filters,
      service_id: props.serviceId,
      page: state.page,
      page_size: state.pageSize,
    };
    const response = await userApi.invoices(props.userId, params);
    if (currentSeq !== requestSeq) return;
    state.list = Array.isArray(response.list) ? response.list : [];
    state.total = Number(response.total || 0);
    state.page = Number(response.page || state.page);
    state.pageSize = Number(response.page_size || state.pageSize);
  } catch (error) {
    if (currentSeq !== requestSeq) return;
    Message.error(errorMessage(error, '加载账单列表失败'));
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

/** 取消账单需二次确认：取消后关联订单流程同步关闭。 */
function handleCancelInvoice(row: Record<string, unknown>) {
  const invoiceId = Number(row?.id || 0);
  if (!invoiceId) return;
  const dialog = Modal.confirm({
    title: '取消账单',
    content: '取消账单后将关闭关联流程，确认继续吗？',
    okText: '确定',
    cancelText: '取消',
    async onOk() {
      try {
        await adminApi.invoices.cancel(invoiceId);
        Message.success('账单已取消');
        dialog.close();
        await load();
      } catch (error) {
        Message.error(errorMessage(error, '取消账单失败'));
      }
    },
  });
}

defineExpose({ reload: load });

onMounted(load);
</script>
