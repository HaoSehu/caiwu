<template>
  <page-container class="services-page">
    <list-page-layout :mobile-view="isMobile ? 'card' : undefined">
      <template #filter>
        <a-input
          v-model="filters.keyword"
          class="service-filter-keyword"
          allow-clear
          placeholder="搜索主机ID / 主机IP / 实例ID / 用户名 / 账单号"
          @press-enter="handleSearch"
          @clear="handleSearch"
        >
          <template #suffix><icon-search /></template>
        </a-input>
        <a-select
          v-model="filters.status"
          class="service-filter-status"
          allow-clear
          placeholder="主机状态"
          @change="handleSearch"
        >
          <a-option v-for="item in statusOptions" :key="item.value" :label="item.label" :value="item.value" />
        </a-select>
      </template>
      <template #filter-actions>
        <a-button type="primary" @click="handleSearch">查询</a-button>
        <a-button @click="resetFilters">重置</a-button>
      </template>

      <div v-if="!isMobile && selectedRowKeys.length" class="service-batch-bar">
        <span>已选 {{ selectedRowKeys.length }} 个服务</span>
        <a-space size="small">
          <a-button type="outline" @click="openHostnameDialog">批量主机名</a-button>
          <a-button type="text" @click="clearSelection">清空选择</a-button>
        </a-space>
      </div>

      <div v-if="!isMobile" class="table-scroll">
        <a-table
          row-key="id"
          :data="services"
          :columns="columns"
          :loading="loading"
          :row-selection="{ type: 'checkbox', showCheckedAll: true, onlyCurrent: true }"
          :selected-keys="selectedRowKeys"
          :pagination="false"
          aria-label="服务列表"
          @select="handleSelectChange"
          @select-all="handleSelectAll"
        >
          <template #empty>
            <a-empty :description="loading ? '加载中…' : hasActiveFilters ? '未找到匹配结果' : '暂无服务'" />
          </template>
          <template #service="{ record }">
            <div class="service-cell">
              <div class="service-primary">
                <strong>服务/实例 #{{ fieldValue(record.service_id || record.id) }}</strong>
                <a-tag v-if="record.invoice?.id">账单 #{{ record.invoice.id }}</a-tag>
              </div>
              <span v-if="record.invoice?.invoice_no">账单号 {{ record.invoice.invoice_no }}</span>
              <!-- 原「配置」列并入此处：产品全路径较长，用 ellipsis + title 兜底全文 -->
              <span
                :title="
                  String(record.product_full_path || record.product_display_name || record.product?.display_name || '')
                "
                >{{
                  fieldValue(
                    record.product_full_path ||
                      record.product_display_name ||
                      record.product?.display_name ||
                      (record.product_id ? `未配置规格 #${record.product_id}` : ''),
                  )
                }}</span
              >
            </div>
          </template>
          <template #host="{ record }">
            <div class="host-cell">
              <span v-if="record.upstream_host_id_text || record.upstream_host_id">
                <em>上游</em>{{ record.upstream_host_id_text || record.upstream_host_id }}
              </span>
              <span v-if="record.host_ips?.length"><em>IP</em>{{ record.host_ips.join(' / ') }}</span>
              <span v-if="record.host_username || record.connection?.username">
                <em>登录</em>{{ record.host_username || record.connection?.username }}
              </span>
              <span v-if="!hasHostInfo(record)" class="muted">-</span>
            </div>
          </template>
          <template #user="{ record }">
            <button type="button" class="user-link" :disabled="!record.user?.id" @click="goUserDetail(record)">
              <strong>{{ userName(record.user) }}</strong>
              <span :title="String(record.user?.email || '')">{{ fieldValue(record.user?.email) }}</span>
            </button>
          </template>
          <template #product="{ record }">
            {{
              fieldValue(
                record.product_full_path ||
                  record.product_display_name ||
                  record.product?.display_name ||
                  (record.product_id ? `未配置规格 #${record.product_id}` : ''),
              )
            }}
          </template>
          <template #status="{ record }">
            <status-tag :status-map="SERVICE_STATUS_MAP" :status="record.status" />
          </template>
          <template #billing="{ record }">
            <div class="billing-cell">
              <strong>{{ formatMoney(record.amount) }}</strong>
              <span>{{ billingCycleLabel(record.billing_cycle) }}</span>
            </div>
          </template>
          <template #expires="{ record }">
            <div class="stack-cell">
              <strong :class="{ 'expiring-soon': isExpiringSoon(record.expires_at) }">{{
                formatDateTime(record.expires_at)
              }}</strong>
              <span>开通 {{ String(formatDateTime(record.created_at)).slice(0, 16) }}</span>
            </div>
          </template>
        </a-table>
      </div>

      <div v-if="isMobile" class="service-mobile-list" data-mobile-view="card">
        <a-spin :loading="loading">
          <div v-if="services.length" class="service-mobile-stack">
            <mobile-record-card
              v-for="row in services"
              :key="row.id"
              :title="serviceTitle(row)"
              eyebrow="服务列表"
              :subtitle="
                fieldValue(
                  row.invoice?.invoice_no
                    ? `账单 ${row.invoice.invoice_no}`
                    : row.upstream_host_id_text || row.upstream_host_id,
                )
              "
              :description="
                fieldValue(row.product_full_path || row.product_display_name || row.product?.display_name || row.domain)
              "
              highlight-label="服务金额"
              :highlight-value="formatMoney(row.amount)"
              :status-map="SERVICE_STATUS_MAP"
              :status="row.status"
              :rows="serviceMobileRows(row)"
              :action-options="mobileActionOptions(row)"
              @action="(value) => handleMobileAction(value, row)"
            />
          </div>
          <a-empty v-else :description="hasActiveFilters ? '未找到匹配结果' : '暂无服务'" />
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

    <a-modal
      v-model:visible="hostnameDialogVisible"
      :title="hostnameRows.length > 1 ? '批量设置自定义主机名' : '设置自定义主机名'"
      width="min(920px, calc(100vw - 32px))"
      ok-text="确定"
      :ok-loading="hostnameSubmitting"
      @ok="submitHostnames"
    >
      <a-alert type="info" title="留空目标主机名会清空对应服务的自定义主机名。" />
      <div class="hostname-table">
        <a-table
          row-key="service_id"
          :data="hostnameRows"
          :columns="hostnameColumns"
          :loading="loading"
          max-height="420"
          :pagination="false"
          aria-label="主机名列表"
        >
          <template #service="{ record }">
            <div class="hostname-service">
              <strong>{{ fieldValue(record.service_name) }}</strong>
              <span>{{ fieldValue(record.product_name) }}</span>
              <span>{{ fieldValue(record.user_name) }}</span>
            </div>
          </template>
          <template #current="{ record }">
            <div class="hostname-current">
              <span>{{ fieldValue(record.current_domain) }}</span>
              <small v-if="record.current_custom_hostname">当前自定义：{{ record.current_custom_hostname }}</small>
            </div>
          </template>
          <template #hostname="{ record }">
            <a-input v-model="record.hostname" allow-clear maxlength="200" placeholder="留空则清空自定义主机名" />
          </template>
        </a-table>
      </div>
    </a-modal>
  </page-container>
</template>
<script setup lang="ts">
import './index.less';

import type { TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { IconSearch } from '@arco-design/web-vue/es/icon';
import { SERVICE_STATUS_MAP, toSelectOptions } from '@caiwu/shared/statusConfig';
import { computed, ref } from 'vue';
import { useRouter } from 'vue-router';

import type { ServiceListParams, ServiceRecord } from '@/api/service';
import { serviceApi } from '@/api/service';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import MobileRecordCard from '@/components/mobile-record-card/index.vue';
import StatusTag from '@/components/status-tag/index.vue';
import { useListPage } from '@/hooks/useListPage';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { fieldValue, formatDateTime, formatMoney, toRecord } from '@/utils/format';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminServices' });

interface HostnameRow {
  service_id: number;
  service_name: string;
  product_name: string;
  user_name: string;
  current_domain: string;
  current_custom_hostname: string;
  hostname: string;
}

interface ServiceFilter {
  keyword: string;
  status: string;
}

const router = useRouter();
const selectedRowKeys = ref<Array<string | number>>([]);
const hostnameDialogVisible = ref(false);
const hostnameSubmitting = ref(false);
const hostnameRows = ref<HostnameRow[]>([]);
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

const {
  filters,
  list: services,
  total,
  loading,
  pagination,
  loadList,
  handleSearch,
  resetFilters,
  handlePaginationChange,
  hasActiveFilters,
} = useListPage<ServiceFilter, ServiceRecord>({
  defaultFilters: { keyword: '', status: '' },
  defaultPageSize: 20,
  onError: (error) => Message.error(errorMessage(error, '加载服务列表失败')),
  // 换页后旧选中随数据变化失效，加载成功后清空多选（保持原行为）
  afterLoad: () => {
    selectedRowKeys.value = [];
  },
  fetch: (params) => {
    const requestParams: Record<string, unknown> = {
      page: params.page,
      page_size: params.page_size,
    };
    if (String(params.keyword || '').trim()) requestParams.keyword = String(params.keyword).trim();
    if (params.status !== '') requestParams.status = params.status;
    return serviceApi.list(requestParams as ServiceListParams);
  },
});

const statusOptions = computed(() =>
  toSelectOptions(SERVICE_STATUS_MAP, false).map((item) => ({ ...item, value: String(item.value) })),
);

// 列宽收敛（1440 可用 1138px，原声明合计 1500px）：
// - 「配置」列并入「服务」列第三行（产品全路径 320px，单独成列时必须 180px+ 且仍省略）
// - 「到期 / 开通」合并为双行堆叠（两列各 170px → 一列 190px）
// - 状态 110→96（标签实际最宽 86px）、主机 240→210（双 IP 行实测 171px）
// - 金额 130→145：¥1,288,800.00 需 130.3px，原 130 会把百万级金额截成省略号
const columns: TableColumnData[] = [
  { dataIndex: 'service', title: '服务', width: 270, slotName: 'service' },
  { dataIndex: 'host', title: '主机信息', width: 210, slotName: 'host' },
  { dataIndex: 'user', title: '用户', width: 170, slotName: 'user' },
  { dataIndex: 'status', title: '状态', width: 96, slotName: 'status' },
  { dataIndex: 'billing', title: '计费/金额', width: 145, align: 'right', slotName: 'billing' },
  { dataIndex: 'expires', title: '到期 / 开通', width: 200, slotName: 'expires' },
];

const hostnameColumns: TableColumnData[] = [
  { dataIndex: 'service_id', title: '服务ID', width: 90 },
  { dataIndex: 'service', title: '服务信息', minWidth: 240, slotName: 'service' },
  { dataIndex: 'current', title: '当前展示', minWidth: 170, slotName: 'current' },
  { dataIndex: 'hostname', title: '目标主机名', minWidth: 240, slotName: 'hostname' },
];

const selectedRows = computed(() => {
  const selected = new Set(selectedRowKeys.value.map((item) => String(item)));
  return services.value.filter((row) => selected.has(String(row.id)));
});

function handleSelectChange(keys: Array<string | number>) {
  // Arco 的 select 事件直接给「当前全部已选 keys」
  selectedRowKeys.value = [...keys];
}

function handleSelectAll(selected: boolean) {
  selectedRowKeys.value = selected ? services.value.map((item) => item.id) : [];
}

function clearSelection() {
  selectedRowKeys.value = [];
}

function openHostnameDialog() {
  if (!selectedRows.value.length) {
    Message.warning('请先选择需要批量设置的服务');
    return;
  }
  hostnameRows.value = selectedRows.value.map(buildHostnameRow);
  hostnameDialogVisible.value = true;
}

/** 主机名留空等于清空该服务的自定义主机名，提交前必须列出影响面并确认。 */
function confirmHostnameChanges() {
  const cleared = hostnameRows.value.filter((row) => !String(row.hostname || '').trim()).length;
  return new Promise<boolean>((resolve) => {
    const dialog = Modal.confirm({
      title: '确认批量设置主机名',
      content:
        cleared > 0
          ? `将更新 ${hostnameRows.value.length} 个服务，其中 ${cleared} 个主机名留空会被清空。`
          : `将更新 ${hostnameRows.value.length} 个服务的自定义主机名。`,
      okText: '确定',
      cancelText: '取消',
      onOk() {
        dialog.close();
        resolve(true);
      },
      onCancel() {
        resolve(false);
      },
      onClose() {
        resolve(false);
      },
    });
  });
}

async function submitHostnames() {
  if (!hostnameRows.value.length) return;
  if (!(await confirmHostnameChanges())) return;
  hostnameSubmitting.value = true;
  try {
    const response = await serviceApi.batchUpdateCustomHostnames({
      items: hostnameRows.value.map((row) => ({
        service_id: Number(row.service_id || 0),
        hostname: row.hostname || '',
      })),
    });
    Message.success(response.message || '自定义主机名已更新');
    hostnameDialogVisible.value = false;
    await loadList();
  } catch (error) {
    Message.error(errorMessage(error, '保存自定义主机名失败'));
  } finally {
    hostnameSubmitting.value = false;
  }
}

function buildHostnameRow(row: ServiceRecord): HostnameRow {
  return {
    service_id: Number(row.id || 0),
    service_name: String(row.service_id || row.id || ''),
    product_name: String(
      row.product_full_path ||
        row.product_display_name ||
        row.product?.display_name ||
        (row.product_id ? `未配置规格 #${row.product_id}` : ''),
    ),
    user_name: userName(row.user),
    current_domain: String(row.domain || ''),
    current_custom_hostname: String(row.custom_hostname || ''),
    hostname: String(row.custom_hostname || ''),
  };
}

function goUserDetail(row: ServiceRecord) {
  if (row.user?.id) {
    router.push({ name: 'AdminUserDetail', params: { id: String(row.user.id) } });
  }
}

function mobileActionOptions(row: ServiceRecord) {
  return [{ label: '查看用户', value: 'user', disabled: !row.user?.id }];
}

function handleMobileAction(value: unknown, row: ServiceRecord) {
  if (value === 'user') goUserDetail(row);
}

function serviceMobileRows(row: ServiceRecord) {
  return [
    { label: '用户', value: userName(row.user) },
    { label: '主机', value: hostSummary(row) },
    { label: '周期', value: billingCycleLabel(row.billing_cycle) },
    { label: '到期', value: formatDateTime(row.expires_at), strong: isExpiringSoon(row.expires_at) },
    { label: '开通', value: formatDateTime(row.created_at) },
  ];
}

function serviceTitle(row: ServiceRecord) {
  return `服务 ID ${fieldValue(row.service_id || row.id)}`;
}

function hostSummary(row: ServiceRecord) {
  if (row.host_ips?.length) return row.host_ips.join(' / ');
  return fieldValue(row.upstream_host_id_text || row.upstream_host_id || row.host_username || row.connection?.username);
}

function userName(user: unknown) {
  const record = toRecord(user);
  return fieldValue(record.username || record.nickname || record.display_name || record.email);
}

function hasHostInfo(row: ServiceRecord) {
  return Boolean(
    row.upstream_host_id_text ||
    row.upstream_host_id ||
    row.host_ips?.length ||
    row.host_username ||
    row.connection?.username,
  );
}

function billingCycleLabel(cycle: unknown) {
  const map: Record<string, string> = {
    monthly: '月付',
    quarterly: '季付',
    biannually: '半年付',
    annually: '年付',
    biennially: '两年付',
    triennially: '三年付',
    onetime: '一次性',
  };
  return map[String(cycle || '')] || fieldValue(cycle);
}

function isExpiringSoon(value: unknown) {
  if (!value) return false;
  const diff = new Date(String(value).replace(/-/g, '/')).getTime() - Date.now();
  return diff > 0 && diff < 7 * 24 * 3600 * 1000;
}
</script>
