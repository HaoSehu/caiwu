<template>
  <page-container>
    <list-page-layout
      :mobile-view="isMobile ? 'card' : undefined"
      :loading="loading"
      :empty="!loading && !error && list.length === 0"
      :error="!loading && Boolean(error)"
      :error-text="error"
      empty-text="暂无租户短信账户"
      @retry="loadList"
    >
      <template #filter>
        <a-form-item field="keyword" label="关键字">
          <a-input
            v-model="filters.keyword"
            class="sms-filter__keyword"
            placeholder="昵称 / 邮箱 / 用户 ID"
            allow-clear
            @press-enter="search"
          />
        </a-form-item>
        <a-form-item field="payg_enabled" label="按量计费">
          <a-select v-model="filters.payg_enabled" class="sms-filter__select" placeholder="全部" allow-clear>
            <a-option value="1">已开启</a-option>
            <a-option value="0">未开启</a-option>
          </a-select>
        </a-form-item>
        <a-form-item field="has_package" label="资源包">
          <a-select v-model="filters.has_package" class="sms-filter__select" placeholder="全部" allow-clear>
            <a-option value="1">有可用余量</a-option>
            <a-option value="0">无可用余量</a-option>
          </a-select>
        </a-form-item>
      </template>
      <template #filter-actions>
        <a-button type="primary" @click="search">查询</a-button>
        <a-button @click="reset">重置</a-button>
      </template>

      <a-table
        row-key="user_id"
        :data="list"
        :columns="columns"
        :loading="loading"
        :pagination="{
          current: page,
          pageSize,
          total,
          showTotal: true,
          showJumper: true,
          showPageSize: true,
          pageSizeOptions: PAGE_SIZE_OPTIONS,
        }"
        :scroll="{ x: 1200 }"
        @page-change="onPageChange"
        @page-size-change="onPageSizeChange"
      >
        <template #account="{ record }">
          <div class="sms-account">
            <strong>{{ record.nickname || `用户 #${record.user_id}` }}</strong>
            <span>{{ record.email || '--' }}</span>
          </div>
        </template>
        <template #remaining="{ record }">
          <div class="sms-account">
            <strong>{{ record.available_remaining ?? 0 }}</strong>
            <span>过期 {{ record.expired_remaining ?? 0 }} · {{ record.active_pack_count ?? 0 }} 个包</span>
          </div>
        </template>
        <template #month="{ record }">
          <div class="sms-account">
            <strong>{{ record.month_count ?? 0 }} 条</strong>
            <span>{{ formatCents(record.month_amount_cents) }}</span>
          </div>
        </template>
        <template #payg="{ record }">
          <a-tag :color="record.payg_enabled ? 'green' : 'gray'" size="small">
            {{ record.payg_enabled ? '已开启' : '未开启' }}
          </a-tag>
        </template>
        <template #billing="{ record }">
          <a-tag :color="record.billing_status === 'ok' ? 'green' : 'red'" size="small">
            {{ record.billing_status === 'ok' ? '正常' : '欠费' }}
          </a-tag>
        </template>
        <template #operations="{ record }">
          <a-space size="mini">
            <a-button type="text" size="mini" @click="openDetail(record)">详情</a-button>
            <a-button v-if="canAdjust" type="text" size="mini" @click="openGrant(record)"> 发放 </a-button>
          </a-space>
        </template>
      </a-table>
    </list-page-layout>

    <!-- 账户详情：资源包、按量扣费、防刷与智能检查配置 -->
    <a-drawer v-model:visible="detailVisible" :width="isMobile ? '100%' : 720" title="短信账户详情" :footer="false">
      <a-spin :loading="detailLoading">
        <template v-if="detail">
          <a-descriptions :column="isMobile ? 1 : 2" bordered size="small">
            <a-descriptions-item label="用户">{{ detail.account?.nickname || '--' }}</a-descriptions-item>
            <a-descriptions-item label="可用余量">
              {{ detail.account?.available_remaining ?? 0 }} 条
            </a-descriptions-item>
            <a-descriptions-item label="按量计费">
              {{ detail.account?.payg_enabled ? '已开启' : '未开启' }}
            </a-descriptions-item>
            <a-descriptions-item label="计费状态">
              {{ detail.account?.billing_status === 'ok' ? '正常' : '欠费' }}
            </a-descriptions-item>
            <a-descriptions-item label="防刷">{{
              detail.anti_abuse?.enabled ? '已启用' : '未启用'
            }}</a-descriptions-item>
            <a-descriptions-item label="智能检查">
              {{ detail.smart_check?.enabled ? '已启用' : '未启用' }}
            </a-descriptions-item>
          </a-descriptions>

          <h3 class="sms-subtitle">资源包</h3>
          <a-table row-key="id" size="small" :data="detail.packages || []" :columns="packColumns" :pagination="false">
            <template #packStatus="{ record }">
              <a-tag :color="record.usable ? 'green' : 'gray'" size="small">
                {{ record.usable ? '可用' : record.status }}
              </a-tag>
            </template>
          </a-table>

          <h3 class="sms-subtitle">本月按量扣费</h3>
          <a-table
            row-key="id"
            size="small"
            :data="detail.recent_charges || []"
            :columns="chargeColumns"
            :pagination="false"
          />
        </template>
      </a-spin>
    </a-drawer>

    <!-- 发放资源包：资产写入，必须填原因 -->
    <a-modal
      v-model:visible="grantVisible"
      title="发放资源包"
      :ok-loading="granting"
      :on-before-ok="submitGrant"
      @cancel="resetGrant"
    >
      <a-form :model="grantForm" layout="vertical">
        <a-form-item label="目标用户">
          <a-input :model-value="grantTarget?.nickname || ''" disabled />
        </a-form-item>
        <a-form-item label="条数" required>
          <a-input-number v-model="grantForm.count" :min="1" :max="1000000" style="width: 100%" />
        </a-form-item>
        <a-form-item label="有效期（天）" required>
          <a-input-number v-model="grantForm.valid_days" :min="1" :max="3650" style="width: 100%" />
        </a-form-item>
        <a-form-item label="原因" required extra="会写入审计日志，客服与财务据此核对，不允许无原因加包">
          <a-textarea v-model="grantForm.remark" :max-length="255" show-word-limit />
        </a-form-item>
      </a-form>
    </a-modal>
  </page-container>
</template>
<script setup lang="ts">
import type { TableColumnData } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { computed, onMounted, reactive, ref } from 'vue';

import type { SmsAccountRecord } from '@/api/admin/sms';
import { smsApi } from '@/api/admin/sms';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import { PAGE_SIZE_OPTIONS } from '@/constants/pagination';
import { AdminPermissions } from '@/constants/permissions';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { hasAdminPermission } from '@/utils/permission';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminSmsAccounts' });

const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);
const canAdjust = computed(() => hasAdminPermission(AdminPermissions.SMS_PACKAGE_ADJUST));

const list = ref<SmsAccountRecord[]>([]);
const loading = ref(false);
const error = ref('');
const page = ref(1);
const pageSize = ref(20);
const total = ref(0);

const filters = reactive({ keyword: '', payg_enabled: '', has_package: '' });

const columns: TableColumnData[] = [
  { title: '租户', dataIndex: 'user_id', slotName: 'account', width: 220 },
  { title: '可用余量', slotName: 'remaining', width: 160 },
  { title: '本月用量', slotName: 'month', width: 140 },
  { title: '按量计费', slotName: 'payg', width: 100 },
  { title: '计费状态', slotName: 'billing', width: 100 },
  { title: '24h 拦截', dataIndex: 'blocked_24h', width: 100 },
  { title: '最近发送', dataIndex: 'last_sent_at', width: 170 },
  { title: '操作', slotName: 'operations', width: 140, fixed: 'right' },
];

const packColumns: TableColumnData[] = [
  { title: '资源包号', dataIndex: 'package_no', width: 180 },
  { title: '名称', dataIndex: 'name', width: 140 },
  { title: '剩余', dataIndex: 'remaining_count', width: 90 },
  { title: '到期', dataIndex: 'expires_at', width: 170 },
  { title: '状态', slotName: 'packStatus', width: 90 },
];

const chargeColumns: TableColumnData[] = [
  { title: '批次', dataIndex: 'message_id', width: 160 },
  { title: '条数', dataIndex: 'quantity', width: 90 },
  { title: '金额', dataIndex: 'amount_cents', width: 110 },
  { title: '状态', dataIndex: 'status', width: 100 },
  { title: '时间', dataIndex: 'created_at', width: 170 },
];

function formatCents(cents?: number): string {
  return `¥${((Number(cents) || 0) / 100).toFixed(2)}`;
}

function queryParams(): Record<string, unknown> {
  const params: Record<string, unknown> = { page: page.value, page_size: pageSize.value };

  if (filters.keyword.trim()) params.keyword = filters.keyword.trim();
  if (filters.payg_enabled !== '') params.payg_enabled = filters.payg_enabled === '1';
  if (filters.has_package !== '') params.has_package = filters.has_package === '1';

  return params;
}

async function loadList(): Promise<void> {
  loading.value = true;
  error.value = '';
  try {
    const res = await smsApi.accounts(queryParams() as never);
    list.value = Array.isArray(res?.list) ? res.list : [];
    total.value = Number(res?.total ?? 0);
  } catch (err) {
    error.value = errorMessage(err, '加载短信账户失败');
    list.value = [];
    total.value = 0;
  } finally {
    loading.value = false;
  }
}

function search(): void {
  page.value = 1;
  void loadList();
}

function reset(): void {
  filters.keyword = '';
  filters.payg_enabled = '';
  filters.has_package = '';
  search();
}

function onPageChange(next: number): void {
  page.value = next;
  void loadList();
}

function onPageSizeChange(next: number): void {
  pageSize.value = next;
  page.value = 1;
  void loadList();
}

// 详情
const detailVisible = ref(false);
const detailLoading = ref(false);
const detail = ref<Record<string, any> | null>(null);

async function openDetail(record: SmsAccountRecord): Promise<void> {
  detailVisible.value = true;
  detailLoading.value = true;
  detail.value = null;
  try {
    const res = await smsApi.account(record.user_id);
    detail.value = (res ?? null) as Record<string, any> | null;
  } catch (err) {
    Message.error(errorMessage(err, '加载账户详情失败'));
    detailVisible.value = false;
  } finally {
    detailLoading.value = false;
  }
}

// 发放
const grantVisible = ref(false);
const granting = ref(false);
const grantTarget = ref<SmsAccountRecord | null>(null);
const grantForm = reactive({ count: 1000, valid_days: 30, remark: '' });

function openGrant(record: SmsAccountRecord): void {
  grantTarget.value = record;
  grantForm.count = 1000;
  grantForm.valid_days = 30;
  grantForm.remark = '';
  grantVisible.value = true;
}

function resetGrant(): void {
  grantTarget.value = null;
}

async function submitGrant(): Promise<boolean> {
  const target = grantTarget.value;

  if (!target) return false;

  if (grantForm.remark.trim().length < 2) {
    Message.warning('请填写发放原因（至少 2 个字）');
    return false;
  }

  granting.value = true;
  try {
    await smsApi.grantPackage(target.user_id, {
      count: grantForm.count,
      valid_days: grantForm.valid_days,
      remark: grantForm.remark.trim(),
    });
    Message.success('资源包已发放');
    await loadList();
    return true;
  } catch (err) {
    Message.error(errorMessage(err, '发放失败'));
    return false;
  } finally {
    granting.value = false;
  }
}

onMounted(() => {
  void loadList();
});
</script>
<style scoped lang="less">
@import '../styles/filters.less';

.sms-account {
  display: flex;
  flex-direction: column;
  gap: 2px;

  span {
    color: var(--color-text-3);
    font-size: 12px;
  }
}

.sms-subtitle {
  margin: 20px 0 10px;
  font-size: 14px;
  font-weight: 600;
}
</style>
