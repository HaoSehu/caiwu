<template>
  <page-container class="service-console-page">
    <detail-page-layout
      :mobile-view="isMobile ? 'detail' : undefined"
      title="服务控制台"
      back-text="返回用户详情"
      @back="goBack"
    >
      <!-- 页头右上角：手动刷新实例详情与上游状态（原工具栏动作条只剩这一个动作） -->
      <template #header-extra>
        <a-button :loading="loading || actionLoading === 'remote-status'" type="outline" @click="handleToolbarRefresh">
          刷新
        </a-button>
      </template>

      <!-- 概览：身份（标题 + 状态标签）与关键指标，由 DetailPageLayout 统一套一层卡片外框 -->
      <template v-if="ready" #summary>
        <a-spin :loading="loading">
          <section class="console-summary">
            <div class="console-summary__identity">
              <span class="identity-eyebrow">服务实例</span>
              <div class="identity-headline">
                <strong class="identity-title">{{ serviceConsoleTitle }}</strong>
                <!-- 两个标签语义不同，必须各自带前缀，否则同文案时看起来像重复渲染：
                     前者是开通/计费侧的实例状态（status），后者是上游主机电源状态（runtime.power_state）。
                     实测该实例两者都叫「运行中」，并排出现时用户无法分辨哪个管计费、哪个管开关机。 -->
                <a-tag :color="arcoTagColor(serviceStatusTheme(detail.status))">
                  实例{{ serviceStatusLabel(detail.status) }}
                </a-tag>
                <a-tag v-if="serviceRuntimeLabel" :color="arcoTagColor(serviceRuntimeTheme)">
                  电源{{ serviceRuntimeLabel }}
                </a-tag>
                <a-tooltip v-else content="上游暂未返回实例的电源状态">
                  <a-tag color="orange">电源状态未知</a-tag>
                </a-tooltip>
              </div>
              <p v-if="serviceConsolePath" class="identity-description">{{ serviceConsolePath }}</p>
            </div>
            <div class="console-summary__metrics">
              <div v-for="item in summaryMetrics" :key="item.label" class="summary-metric-card">
                <span class="metric-label">{{ item.label }}</span>
                <strong class="metric-value">{{ item.value }}</strong>
              </div>
            </div>
          </section>
        </a-spin>
      </template>

      <data-state
        v-if="!ready"
        :loading="loading"
        :error="Boolean(loadError)"
        :error-text="loadError"
        :empty="!loading && !loadError"
        description="暂无实例详情"
        @retry="loadDetail()"
      />

      <a-card v-else :bordered="false" class="general-card">
        <a-tabs :active-key="activeTab" @change="handleTabChange">
          <a-tab-pane key="overview" title="概览" />
          <a-tab-pane key="invoices" title="相关账单" />
          <a-tab-pane key="logs" title="操作日志" />
          <a-tab-pane key="tracking" title="历史跟踪" />
        </a-tabs>

        <section v-if="activeTab === 'overview'" class="console-overview">
          <a-alert v-if="detail.upstream?.remote_error" type="warning" :title="detail.upstream.remote_error" />

          <section class="console-section">
            <h3 class="console-section__title">实例操作</h3>
            <div class="console-actions">
              <a-button
                v-if="canPowerOn"
                size="small"
                :loading="actionLoading === 'power:on'"
                @click="handleServicePower('on')"
                >开机</a-button
              >
              <a-button
                v-if="canPowerOff"
                size="small"
                :loading="actionLoading === 'power:off'"
                status="danger"
                type="outline"
                @click="handleServicePower('off')"
                >关机</a-button
              >
              <a-button
                v-if="canReboot"
                size="small"
                :loading="actionLoading === 'power:reboot'"
                status="warning"
                type="outline"
                @click="handleServicePower('reboot')"
                >重启</a-button
              >
              <a-button size="small" :loading="actionLoading === 'remote-status'" @click="handleRefreshRemoteStatus"
                >刷新远程</a-button
              >
              <a-button
                size="small"
                :disabled="!serviceActions.password_reset"
                :loading="actionLoading === 'reset-password'"
                @click="openResetPasswordDialog"
                >重置密码</a-button
              >
              <a-button size="small" @click="openUpstreamDialog">上游绑定</a-button>
              <a-button size="small" @click="openPricingDialog">调价</a-button>
              <a-button size="small" @click="openNameDialog">改名称</a-button>
              <a-button v-if="canTransferService" size="small" @click="openTransferDialog">转移</a-button>
            </div>
          </section>

          <section class="console-section">
            <h3 class="console-section__title">连接信息</h3>
            <a-descriptions :column="descriptionColumns" bordered size="medium">
              <a-descriptions-item label="公网 IP">
                {{ fieldValue(detail.connection?.dedicated_ip || detail.upstream?.dedicated_ip) }}
              </a-descriptions-item>
              <a-descriptions-item label="登录账号">
                {{ fieldValue(detail.connection?.username) }}
              </a-descriptions-item>
              <a-descriptions-item label="登录端口">{{ serviceConnectionPort }}</a-descriptions-item>
              <a-descriptions-item v-if="detail.connection?.internal_ip" label="内网 IP">
                {{ detail.connection.internal_ip }}
              </a-descriptions-item>
            </a-descriptions>
          </section>

          <section v-if="serviceSpecs.length" class="console-section">
            <h3 class="console-section__title">规格参数</h3>
            <a-descriptions :column="descriptionColumns" bordered size="medium">
              <a-descriptions-item v-for="item in serviceSpecs" :key="item.label" :label="item.label">
                {{ item.value }}
              </a-descriptions-item>
            </a-descriptions>
          </section>

          <section class="console-section">
            <h3 class="console-section__title">订单与上游</h3>
            <a-descriptions :column="descriptionColumns" bordered size="medium">
              <a-descriptions-item label="账单号">
                {{ fieldValue(detail.invoice?.invoice_no || detail.order?.invoice_no) }}
              </a-descriptions-item>
              <a-descriptions-item label="上游">{{ serviceUpstreamText }}</a-descriptions-item>
              <a-descriptions-item label="创建时间">{{ formatDateTime(detail.created_at) }}</a-descriptions-item>
            </a-descriptions>
          </section>
        </section>

        <service-invoices-tab
          v-else-if="activeTab === 'invoices'"
          ref="invoicesTabRef"
          :user-id="userId"
          :service-id="serviceId"
        />
        <service-operation-logs-tab
          v-else-if="activeTab === 'logs'"
          ref="logsTabRef"
          :user-id="userId"
          :service-id="serviceId"
        />
        <service-tracking-tab
          v-else-if="activeTab === 'tracking'"
          ref="trackingTabRef"
          :user-id="userId"
          :service-id="serviceId"
        />
      </a-card>
    </detail-page-layout>

    <a-modal
      v-model:visible="resetPasswordVisible"
      title="重置登录密码"
      width="min(420px, calc(100vw - 32px))"
      ok-text="确定"
      :ok-loading="actionLoading === 'reset-password'"
      :on-before-ok="handleResetPassword"
      @cancel="resetPasswordVisible = false"
    >
      <a-form ref="resetPasswordFormRef" :model="resetPasswordForm" :rules="resetPasswordRules" label-align="right">
        <a-form-item label="新密码" field="password">
          <a-input v-model="resetPasswordForm.password" type="password" placeholder="至少 8 位" />
        </a-form-item>
      </a-form>
    </a-modal>

    <a-modal
      v-model:visible="upstreamVisible"
      title="上游绑定"
      width="min(520px, calc(100vw - 32px))"
      ok-text="确定"
      :ok-loading="upstreamSubmitting"
      :on-before-ok="submitUpstream"
      @cancel="upstreamVisible = false"
    >
      <a-form ref="upstreamFormRef" :model="upstreamForm" :rules="upstreamRules" label-align="right">
        <a-form-item label="上游接口" field="supplier_id">
          <a-select
            v-model="upstreamForm.supplier_id"
            allow-clear
            allow-search
            :loading="upstreamLoading"
            placeholder="请选择上游接口"
          >
            <a-option v-for="item in upstreamOptions" :key="item.id" :label="item.label" :value="item.id" />
          </a-select>
        </a-form-item>
        <a-form-item label="上游实例 ID" field="upstream_host_id">
          <a-input-number v-model="upstreamForm.upstream_host_id" :min="1" style="width: 100%" />
        </a-form-item>
      </a-form>
    </a-modal>

    <a-modal
      v-model:visible="pricingVisible"
      title="调整价格"
      width="min(620px, calc(100vw - 32px))"
      ok-text="确定"
      :ok-loading="pricingSubmitting"
      :on-before-ok="submitPricing"
      @cancel="pricingVisible = false"
    >
      <a-form ref="pricingFormRef" :model="pricingForm" :rules="pricingRules" label-align="right">
        <a-form-item label="购买价格" field="amount">
          <a-input-number v-model="pricingForm.amount" :min="0" :precision="2" style="width: 100%" />
        </a-form-item>
        <div v-if="pricingEntries.length" class="pricing-list">
          <div v-for="item in pricingEntries" :key="item.cycle" class="pricing-row">
            <div>
              <strong>{{ item.label }}</strong>
              <span>基础价 {{ item.base_amount ? formatMoney(item.base_amount) : '未配置' }}</span>
            </div>
            <a-switch v-model="pricingForm.locked_pricing[item.cycle].enabled" />
            <a-input-number
              v-model:model-value="pricingForm.locked_pricing[item.cycle].manual_amount as any"
              :min="0"
              :precision="2"
              placeholder="手动价"
            />
          </div>
        </div>
        <a-checkbox v-model="pricingForm.clear_locked_pricing">恢复默认续费价格</a-checkbox>
      </a-form>
    </a-modal>

    <a-modal
      v-model:visible="nameVisible"
      title="编辑实例名称"
      width="min(420px, calc(100vw - 32px))"
      ok-text="确定"
      :ok-loading="nameSubmitting"
      :on-before-ok="submitName"
      @cancel="nameVisible = false"
    >
      <a-form ref="nameFormRef" :model="nameForm" :rules="nameRules" label-align="right">
        <a-form-item label="实例名称" field="service_name">
          <a-input v-model="nameForm.service_name" :maxlength="120" placeholder="填写便于识别的实例名称" />
        </a-form-item>
      </a-form>
    </a-modal>

    <a-modal
      v-model:visible="transferVisible"
      title="转移实例归属"
      width="min(520px, calc(100vw - 32px))"
      ok-text="确定转移"
      :ok-loading="transferSubmitting"
      :ok-button-props="{ status: 'warning' }"
      :on-before-ok="submitTransfer"
      @cancel="transferVisible = false"
    >
      <div class="transfer-picker">
        <p class="transfer-picker__hint">
          当前归属用户 ID
          {{
            userId
          }}。转移后原用户不再持有该实例，历史订单与账单仍留在原账号；实例的自动续费会被关闭，接收方需要自行开启；双方操作日志都会记录本次变更。
        </p>
        <div class="transfer-picker__search">
          <a-input
            v-model="transferKeyword"
            allow-clear
            :disabled="transferLoading"
            placeholder="搜索用户 ID / 邮箱 / 手机号 / 昵称"
            @input="scheduleTransferSearch"
            @press-enter="searchTransferUsers"
            @clear="searchTransferUsers"
          />
          <a-button size="small" :loading="transferLoading" type="outline" @click="searchTransferUsers">搜索</a-button>
        </div>
        <div class="transfer-picker__list">
          <button
            v-for="item in transferResults"
            :key="item.value"
            type="button"
            :class="{ 'is-selected': transferTarget?.value === item.value }"
            @click="selectTransferUser(item)"
          >
            <strong>{{ item.title }}</strong>
            <span>{{ item.meta }}</span>
            <em>{{ transferTarget?.value === item.value ? '已选' : '选择' }}</em>
          </button>
          <a-empty v-if="!transferResults.length" description="暂无搜索结果" />
        </div>
        <div v-if="transferHasMore" class="transfer-picker__more">
          <a-button size="small" :loading="transferLoadingMore" type="text" @click="loadMoreTransferUsers"
            >加载更多（已显示 {{ transferResults.length }} / {{ transferTotal }}）</a-button
          >
        </div>
        <div class="transfer-picker__target">
          接收方：<strong>{{ transferTarget ? transferTarget.title : '未选择' }}</strong>
        </div>
        <a-input
          v-model="transferRemark"
          class="transfer-picker__remark"
          :maxlength="200"
          placeholder="转移备注（可选，最多 200 字）"
        />
      </div>
    </a-modal>
  </page-container>
</template>
<script setup lang="ts">
import './index.less';

import type { FieldRule, FormInstance } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { computed, onActivated, onMounted, reactive, ref } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import { supplierApi } from '@/api/supplier';
import type { AdminUser } from '@/api/user';
import { userApi } from '@/api/user';
import DataState from '@/components/data-state/index.vue';
import DetailPageLayout from '@/components/layout/DetailPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import { AdminPermissions } from '@/constants/permissions';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import {
  createLockedPricingForm,
  mergeServiceDetail,
  normalizeServiceDetail,
} from '@/pages/users/detail/serviceDetailModel';
import { serviceStatusLabel, serviceStatusTheme } from '@/pages/users/detail/statusDisplay';
import { arcoTagColor } from '@/utils/arcoStatus';
import { fieldValue, formatBillingCycle, formatDateTime, formatMoney } from '@/utils/format';
import { hasAdminPermission } from '@/utils/permission';
import { errorMessage } from '@/utils/userMessage';

import ServiceInvoicesTab from './components/ServiceInvoicesTab.vue';
import ServiceOperationLogsTab from './components/ServiceOperationLogsTab.vue';
import ServiceTrackingTab from './components/ServiceTrackingTab.vue';

defineOptions({ name: 'AdminUserServiceConsole' });

type Row = Record<string, any>;

/** 转移弹窗的接收方候选项，标题与副标题都直接取用户档案原始字段 */
interface TransferUserOption {
  value: number;
  title: string;
  meta: string;
  label: string;
}

type TabName = 'overview' | 'invoices' | 'logs' | 'tracking';

const VALID_TABS: TabName[] = ['overview', 'invoices', 'logs', 'tracking'];

const route = useRoute();
const router = useRouter();

const userId = computed(() => String(route.params.id || ''));
const serviceId = computed(() => Number(route.params.serviceId || 0));

// 手机端形态：与 CSS 断点同源；桌面端不渲染 data-mobile-view
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);
/** 概览 descriptions 的列数：桌面 2 列、平板 2 列、手机 1 列（纯展示，不参与数据口径） */
const descriptionColumns = computed(() => ({ xs: 1, sm: 1, md: 2, lg: 2, xl: 2, xxl: 2 }));
/** 实例标识：用户与被查看实例的组合，用于识别 keep-alive 复用后的参数变化 */
const serviceConsoleKey = computed(() => `${userId.value}:${serviceId.value}`);

const loading = ref(false);
const ready = ref(false);
const loadError = ref('');
const loaded = ref(false);
const detail = ref<Row>(normalizeServiceDetail({}));
// 竞态防护：重复点「刷新」或快速切换实例时只认最后一次请求的结果（docs/FRONTEND.md:27）
let detailRequestSeq = 0;
// 已加载的实例标识：路由参数变化但组件被 keep-alive 复用时（见 Content.vue 的 :key="route.path"），
// 只靠 onMounted 不会重新挂载，必须据此判断是否要重新拉取数据。
let loadedServiceKey = '';

const activeTab = ref<TabName>('overview');
const invoicesTabRef = ref<InstanceType<typeof ServiceInvoicesTab>>();
const logsTabRef = ref<InstanceType<typeof ServiceOperationLogsTab>>();
const trackingTabRef = ref<InstanceType<typeof ServiceTrackingTab>>();

const actionLoading = ref('');

const resetPasswordVisible = ref(false);
const resetPasswordForm = reactive({ password: '' });
const resetPasswordFormRef = ref<FormInstance>();
const resetPasswordRules: Record<string, FieldRule[]> = {
  password: [{ validator: (val: unknown) => String(val || '').length >= 8, message: '密码长度至少 8 位' }],
};

const upstreamVisible = ref(false);
const upstreamLoading = ref(false);
const upstreamSubmitting = ref(false);
const upstreamFormRef = ref<FormInstance>();
const upstreamOptions = ref<Array<{ id: number; label: string }>>([]);
const upstreamForm = reactive({
  supplier_id: undefined as number | undefined,
  upstream_host_id: undefined as number | undefined,
});

const pricingVisible = ref(false);
const pricingSubmitting = ref(false);
const pricingFormRef = ref<FormInstance>();
const pricingForm = reactive<{
  amount: number;
  locked_pricing: Record<
    string,
    { enabled: boolean; base_amount?: number | string | null; manual_amount?: number | null | '' }
  >;
  clear_locked_pricing: boolean;
}>({ amount: 0, locked_pricing: {}, clear_locked_pricing: false });

const nameVisible = ref(false);
const nameSubmitting = ref(false);
const nameForm = reactive({ service_name: '' });
const nameFormRef = ref<FormInstance>();
// 必填由校验规则驱动（docs/DESIGN.md §4.4），避免空名称直接提交
const nameRules: Record<string, FieldRule[]> = {
  service_name: [{ required: true, message: '请输入实例名称' }],
};

/**
 * 转移归属是写操作，入口与 /admin/identity/users/{user}/services/{service}/transfers 的权限码保持一致。
 * 只按权限判断、不按实例状态判断：运行中 / 暂停 / 已删除 / 异常都可转移，
 * 与后端 assertServiceTransferable 只在账单维度拦截的口径一致。
 */
const canTransferService = computed(() => hasAdminPermission(AdminPermissions.USER_MANAGE));

const transferVisible = ref(false);
const transferLoading = ref(false);
const transferLoadingMore = ref(false);
const transferSubmitting = ref(false);
const transferKeyword = ref('');
const transferResults = ref<TransferUserOption[]>([]);
const transferTarget = ref<TransferUserOption | null>(null);
const transferRemark = ref('');
const transferTotal = ref(0);

/** 接收方搜索分页：默认 20 条一页，避免「只给最新 20 个用户」且无法继续找的情况 */
const TRANSFER_PAGE_SIZE = 20;
const transferPage = ref(1);
const transferHasMore = computed(() => transferResults.value.length < transferTotal.value);

/**
 * 搜索请求序号：输入框连续触发时，只有最后一次请求的结果允许落地，
 * 否则先发后至的旧响应会覆盖新关键字的结果。
 */
let transferSearchSeq = 0;
let transferSearchTimer: ReturnType<typeof setTimeout> | null = null;

const serviceActions = computed<Row>(() => detail.value.actions || {});

const serviceSpecHiddenLabels = ['product_full_path', 'product_path_segments'];

const serviceSpecs = computed<Array<{ label: string; value: string }>>(() => {
  const specs = Array.isArray(detail.value?.specs) ? detail.value.specs : [];
  return specs
    .filter((item: Row) => {
      const label = String(item?.label || item?.name || '');
      return (
        label &&
        !label.startsWith('_') &&
        !label.endsWith('_product_group_name') &&
        !serviceSpecHiddenLabels.includes(label)
      );
    })
    .map((item: Row) => ({ label: String(item.label || item.name || '-'), value: String(item.value ?? '-') }));
});

const serviceConsoleTitle = computed(() => fieldValue(detail.value.name || detail.value.domain));

const serviceConsolePath = computed(() =>
  String(detail.value.product_full_path || detail.value.product?.display_name || '').trim(),
);

const serviceUpstreamText = computed(() => {
  const providerKey = String(detail.value.upstream?.provider_key || '').trim();
  const hostId = detail.value.upstream?.host_id;
  if (!providerKey && !hostId) return '-';
  return hostId ? `${providerKey || '未登记上游'} / host #${hostId}` : providerKey;
});

const serviceRuntimeLabel = computed(() =>
  String(detail.value.runtime?.power_label || detail.value.runtime?.description || '').trim(),
);

const serviceConnectionPort = computed(() => {
  const port = Number(detail.value.connection?.port || 0);
  return port > 0 ? String(port) : '-';
});

const serviceRuntimeTheme = computed<'success' | 'default' | 'warning'>(() => {
  const state = String(detail.value.runtime?.power_state || '').toLowerCase();
  if (state === 'running') return 'success';
  if (['stopped', 'stop', 'shutdown'].includes(state)) return 'default';
  return 'warning';
});

const availableActions = computed<string[]>(() => {
  const available = serviceActions.value.available;
  return Array.isArray(available) ? available : [];
});

const powerState = computed(() => String(detail.value.runtime?.power_state || '').toLowerCase());

const canPowerOn = computed(() => availableActions.value.includes('power:on') && powerState.value !== 'running');
const canPowerOff = computed(() => availableActions.value.includes('power:off') && powerState.value === 'running');
const canReboot = computed(() => availableActions.value.includes('power:reboot') && powerState.value === 'running');

const summaryMetrics = computed(() => [
  { label: '金额', value: formatMoney(detail.value.amount) },
  { label: '计费周期', value: fieldValue(detail.value.billing_cycle_label) },
  { label: '到期时间', value: formatDateTime(detail.value.expires_at) },
]);

const pricingEntries = computed(() =>
  Object.entries(pricingForm.locked_pricing || {}).map(([cycle, item]) => ({
    cycle,
    label: formatBillingCycle(cycle),
    base_amount: item?.base_amount || null,
  })),
);

const upstreamRules: Record<string, FieldRule[]> = {
  supplier_id: [{ validator: validateUpstreamPair, message: '选择上游接口时必须填写上游实例 ID' }],
  upstream_host_id: [{ validator: validateUpstreamPair, message: '填写上游实例 ID 时必须选择上游接口' }],
};
const pricingRules: Record<string, FieldRule[]> = {
  amount: [{ required: true, message: '请输入购买价格' }],
};

/** 上游接口与上游实例 ID 必须成对填写，单独填写视为无效绑定。 */
function validateUpstreamPair() {
  const supplierId = Number(upstreamForm.supplier_id || 0);
  const hostId = Number(upstreamForm.upstream_host_id || 0);
  return (supplierId <= 0 && hostId <= 0) || (supplierId > 0 && hostId > 0);
}

function toNumber(value: unknown) {
  const number = Number.parseFloat(String(value ?? 0));
  return Number.isFinite(number) ? number : 0;
}

function isValidationPass(result: unknown) {
  return result === true || result === undefined;
}

function applyTabFromRoute() {
  const tab = String(route.query.tab || '') as TabName;
  if (VALID_TABS.includes(tab)) activeTab.value = tab;
}

function handleTabChange(value: unknown) {
  const tab = String(value || '') as TabName;
  if (!VALID_TABS.includes(tab)) return;
  activeTab.value = tab;
  router.replace({ query: { ...route.query, tab: tab === 'overview' ? undefined : tab } });
}

async function loadDetail(options: { patchRemote?: boolean } = {}) {
  const patchRemote = options.patchRemote !== false;
  if (!userId.value || !serviceId.value) {
    loadError.value = '实例参数缺失';
    ready.value = true;
    return;
  }
  const currentSeq = ++detailRequestSeq;
  const requestKey = serviceConsoleKey.value;
  loading.value = true;
  loadError.value = '';
  try {
    // 首屏只取本地快照，避免等待上游四段串行网络往返；远程状态随后异步补丁
    const payload = await userApi.serviceDetail(userId.value, serviceId.value, false);
    if (currentSeq !== detailRequestSeq) return;
    detail.value = normalizeServiceDetail(payload);
    loadedServiceKey = requestKey;
    ready.value = true;
    loaded.value = true;
    if (patchRemote) {
      void loadRemoteStatusPatch();
    }
  } catch (error) {
    if (currentSeq !== detailRequestSeq) return;
    loadError.value = errorMessage(error, '加载实例详情失败');
    if (!loaded.value) {
      Message.error(loadError.value);
    }
  } finally {
    if (currentSeq === detailRequestSeq) loading.value = false;
  }
}

/** 页面已渲染后再异步补齐上游状态，失败不打断首屏（远程错误由告警条呈现） */
async function loadRemoteStatusPatch() {
  if (!userId.value || !serviceId.value) return;
  try {
    const payload = await userApi.serviceRemoteStatus(userId.value, serviceId.value);
    detail.value = mergeServiceDetail(detail.value, payload);
  } catch {
    // 静默失败：不阻断已渲染的本地快照，避免重复打扰
  }
}

/** 工具栏「刷新」= 重新拉本地快照 + 显式刷新远程状态；远程失败要给提示，不能静默丢弃用户意图 */
async function handleToolbarRefresh() {
  await loadDetail({ patchRemote: false });
  if (!ready.value || loadError.value) return;
  await handleRefreshRemoteStatus();
}

async function handleRefreshRemoteStatus() {
  actionLoading.value = 'remote-status';
  try {
    const payload = await userApi.serviceRemoteStatus(userId.value, serviceId.value);
    detail.value = mergeServiceDetail(detail.value, payload);
    Message.success('远程状态已刷新');
  } catch (error) {
    Message.error(errorMessage(error, '刷新远程状态失败'));
  } finally {
    actionLoading.value = '';
  }
}

/** 电源操作不可逆，需二次确认；指令下发后自动刷新远程状态。 */
function handleServicePower(action: 'on' | 'off' | 'reboot') {
  const label = { on: '开机', off: '关机', reboot: '重启' }[action];
  const dialog = Modal.confirm({
    title: `${label}确认`,
    content: `确认对实例执行“${label}”操作？`,
    okText: '确定',
    cancelText: '取消',
    async onOk() {
      actionLoading.value = `power:${action}`;
      try {
        const response = await userApi.servicePower(userId.value, serviceId.value, { action });
        if (response?.detail) {
          detail.value = mergeServiceDetail(detail.value, response.detail);
        }
        Message.success(response?.message || `${label}指令已下发`);
        dialog.close();
        await handleRefreshRemoteStatus();
      } catch (error) {
        Message.error(errorMessage(error, `${label}失败`));
      } finally {
        actionLoading.value = '';
      }
    },
  });
}

function openResetPasswordDialog() {
  resetPasswordForm.password = '';
  resetPasswordVisible.value = true;
  resetPasswordFormRef.value?.clearValidate?.();
}

async function handleResetPassword(): Promise<boolean> {
  const result = await resetPasswordFormRef.value?.validate?.();
  if (!isValidationPass(result)) return false;
  actionLoading.value = 'reset-password';
  try {
    await userApi.serviceResetPassword(userId.value, serviceId.value, { password: resetPasswordForm.password });
    Message.success('密码重置指令已下发');
    await loadDetail();
    return true;
  } catch (error) {
    Message.error(errorMessage(error, '密码重置失败'));
    return false;
  } finally {
    actionLoading.value = '';
  }
}

async function loadUpstreamOptions() {
  if (upstreamOptions.value.length) return;
  upstreamLoading.value = true;
  try {
    const response = await supplierApi.list({ status: 1, page: 1, page_size: 100 });
    upstreamOptions.value = (response.list || [])
      .map((item: Row) => {
        const name = String(item.name || `接口 #${item.id}`);
        const provider = String(item.provider_label || item.upstream_binding?.provider_key || '上游');
        return { id: Number(item.id), label: `${name} · ${provider}` };
      })
      .filter((item: { id: number }) => item.id > 0);
  } catch (error) {
    Message.error(errorMessage(error, '加载上游接口失败'));
  } finally {
    upstreamLoading.value = false;
  }
}

async function openUpstreamDialog() {
  await loadUpstreamOptions();
  upstreamForm.supplier_id = Number(detail.value.upstream?.supplier_id || 0) || undefined;
  upstreamForm.upstream_host_id = Number(detail.value.upstream?.host_id || 0) || undefined;
  upstreamVisible.value = true;
  upstreamFormRef.value?.clearValidate?.();
}

async function submitUpstream(): Promise<boolean> {
  const result = await upstreamFormRef.value?.validate?.();
  if (!isValidationPass(result)) return false;
  upstreamSubmitting.value = true;
  try {
    const payload = await userApi.updateServiceMeta(userId.value, serviceId.value, {
      supplier_id: upstreamForm.supplier_id ? Number(upstreamForm.supplier_id) : null,
      upstream_host_id: upstreamForm.upstream_host_id ? Number(upstreamForm.upstream_host_id) : null,
    });
    detail.value = mergeServiceDetail(detail.value, payload);
    Message.success('上游绑定已更新');
    return true;
  } catch (error) {
    Message.error(errorMessage(error, '更新上游绑定失败'));
    return false;
  } finally {
    upstreamSubmitting.value = false;
  }
}

function openPricingDialog() {
  pricingForm.amount = toNumber(detail.value.amount);
  pricingForm.locked_pricing = createLockedPricingForm(detail.value);
  pricingForm.clear_locked_pricing = false;
  pricingVisible.value = true;
  pricingFormRef.value?.clearValidate?.();
}

async function submitPricing(): Promise<boolean> {
  const result = await pricingFormRef.value?.validate?.();
  if (!isValidationPass(result)) return false;
  pricingSubmitting.value = true;
  try {
    const payload: Record<string, unknown> = { amount: toNumber(pricingForm.amount) };
    if (pricingForm.clear_locked_pricing) {
      payload.clear_locked_pricing = true;
    } else {
      payload.locked_pricing = Object.entries(pricingForm.locked_pricing || {}).reduce(
        (result, [cycle, item]) => {
          result[cycle] = {
            enabled: Boolean(item?.enabled),
            manual_amount:
              item?.manual_amount === '' || item?.manual_amount === null ? null : toNumber(item?.manual_amount),
          };
          return result;
        },
        {} as Record<string, { enabled: boolean; manual_amount: number | null }>,
      );
    }
    const response = await userApi.updateServiceMeta(userId.value, serviceId.value, payload);
    detail.value = mergeServiceDetail(detail.value, response);
    Message.success('价格信息已更新');
    return true;
  } catch (error) {
    Message.error(errorMessage(error, '更新价格信息失败'));
    return false;
  } finally {
    pricingSubmitting.value = false;
  }
}

function openNameDialog() {
  nameForm.service_name = String(detail.value.custom_service_name || detail.value.name || '');
  nameFormRef.value?.clearValidate?.();
  nameVisible.value = true;
}

async function submitName(): Promise<boolean> {
  const validateResult = await nameFormRef.value?.validate?.();
  if (validateResult && Object.keys(validateResult).length) return false;
  nameSubmitting.value = true;
  try {
    const response = await userApi.updateServiceMeta(userId.value, serviceId.value, {
      service_name: nameForm.service_name,
    });
    detail.value = mergeServiceDetail(detail.value, response);
    Message.success('实例名称已更新');
    return true;
  } catch (error) {
    Message.error(errorMessage(error, '更新实例名称失败'));
    return false;
  } finally {
    nameSubmitting.value = false;
  }
}

function normalizeTransferUser(row: AdminUser): TransferUserOption {
  const id = Number(row.id || 0);
  const email = String(row.email || '').trim();
  const phone = String(row.phone || '').trim();
  const nickname = String(row.nickname || row.display_name || '').trim();
  return {
    value: id,
    title: `#${id}${email ? ` / ${email}` : ''}`,
    meta: [phone, nickname].filter(Boolean).join(' / ') || '未填写联系方式',
    label: `#${id} ${email || phone || nickname}`.trim(),
  };
}

function toTransferOptions(list: AdminUser[] | undefined): TransferUserOption[] {
  return (
    (list || [])
      // 禁用账号（status=0）不能作为接收方，提前过滤掉，避免选到提交才报错
      .filter((item: AdminUser) => Number(item.status) !== 0)
      .map((item: AdminUser) => normalizeTransferUser(item))
      .filter((item: TransferUserOption) => item.value > 0)
  );
}

async function fetchTransferUsers(page: number): Promise<void> {
  const seq = ++transferSearchSeq;
  if (page <= 1) {
    transferLoading.value = true;
  } else {
    transferLoadingMore.value = true;
  }

  try {
    const keyword = String(transferKeyword.value || '').trim();
    // 统一走 keyword：后端 User::scopeSearch() 对纯数字已按 id OR 邮箱/手机号/昵称/公司/QQ
    // 组合匹配，前端再按数字类型拆成 user_id 精确查会让手机号、QQ 号永远搜不到。
    const response = await userApi.list({
      keyword: keyword || undefined,
      page,
      page_size: TRANSFER_PAGE_SIZE,
    });
    // 期间又发起了新的搜索：丢弃本次结果，避免先发后至的旧响应覆盖新关键字。
    if (seq !== transferSearchSeq) return;

    const options = toTransferOptions(response.list);
    transferPage.value = page;
    transferTotal.value = Number(response.total || 0);
    transferResults.value = page <= 1 ? options : [...transferResults.value, ...options];
  } catch (error) {
    if (seq !== transferSearchSeq) return;
    Message.error(errorMessage(error, '搜索用户失败'));
  } finally {
    if (seq === transferSearchSeq) {
      transferLoading.value = false;
      transferLoadingMore.value = false;
    }
  }
}

/**
 * 关键字为空时不查：返回「整表最新 20 个用户」对「挑接收方」没有意义，
 * 也容易误选。清空输入时只重置列表，等用户给出条件再搜。
 */
async function searchTransferUsers(): Promise<void> {
  clearTransferSearchTimer();

  if (String(transferKeyword.value || '').trim() === '') {
    transferSearchSeq++;
    transferResults.value = [];
    transferTotal.value = 0;
    transferPage.value = 1;
    transferLoading.value = false;
    transferLoadingMore.value = false;
    return;
  }

  await fetchTransferUsers(1);
}

function loadMoreTransferUsers(): void {
  if (transferLoading.value || transferLoadingMore.value) return;
  void fetchTransferUsers(transferPage.value + 1);
}

/** 输入过程中的自动搜索：300ms 防抖，避免每敲一个字都打一次接口 */
function scheduleTransferSearch(): void {
  clearTransferSearchTimer();
  transferSearchTimer = setTimeout(() => {
    transferSearchTimer = null;
    if (transferVisible.value) {
      void searchTransferUsers();
    }
  }, 300);
}

function clearTransferSearchTimer(): void {
  if (transferSearchTimer !== null) {
    clearTimeout(transferSearchTimer);
    transferSearchTimer = null;
  }
}

function selectTransferUser(item: TransferUserOption) {
  if (item.value === Number(userId.value)) {
    Message.warning('接收方不能是当前归属用户');
    return;
  }
  transferTarget.value = item;
}

function openTransferDialog() {
  clearTransferSearchTimer();
  transferSearchSeq++;
  transferKeyword.value = '';
  transferResults.value = [];
  transferTotal.value = 0;
  transferPage.value = 1;
  transferTarget.value = null;
  transferRemark.value = '';
  transferLoading.value = false;
  transferLoadingMore.value = false;
  transferVisible.value = true;
}

async function submitTransfer(): Promise<boolean> {
  const target = transferTarget.value;
  if (!target) {
    Message.warning('请先选择接收方用户');
    return false;
  }
  if (target.value === Number(userId.value)) {
    Message.warning('接收方不能是当前归属用户');
    return false;
  }
  transferSubmitting.value = true;
  try {
    await userApi.serviceTransfer(userId.value, serviceId.value, {
      target_user_id: target.value,
      remark: transferRemark.value.trim() || undefined,
    });
    Message.success('实例归属已转移');
  } catch (error) {
    Message.error(errorMessage(error, '转移实例归属失败'));
    return false;
  } finally {
    transferSubmitting.value = false;
  }
  // 归属变更后当前路径已不属于原用户，跳转到接收方控制台，避免详情接口 404。
  // 跳转与写请求分开处理：路由异常不能显示成「转移失败」，此时数据已经落库。
  await router.replace(`/admin/users/${target.value}/services/${serviceId.value}`).catch(() => {});
  return true;
}

function goBack() {
  router.push(`/admin/users/${userId.value}?tab=services`);
}

onMounted(async () => {
  applyTabFromRoute();
  await loadDetail();
});

// 标签页按 route.path 缓存组件实例（Content.vue 的 :key="route.path"），转移后 router.replace
// 跳到接收方控制台时，若目标标签此前打开过就会命中 keep-alive 而不重新挂载，只剩旧快照。
// 激活时比对实例标识：参数变了才重新拉取，一致则什么都不做，避免每次切标签都打接口。
onActivated(() => {
  // 首次挂载由 onMounted 负责拉取：keep-alive 组件会先 mounted 再 activated，
  // 此时 loadedServiceKey 还是空串，若在这里也判定「标识变化」就会连发两次详情请求
  // （首屏闪一次、远程补丁也跑两遍）。只有真正切换过实例（loadedServiceKey 非空且不同）才重拉。
  if (loadedServiceKey === '' || serviceConsoleKey.value === loadedServiceKey) return;
  applyTabFromRoute();
  void loadDetail();
});
</script>
