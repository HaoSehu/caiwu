<template>
  <page-container>
    <div class="referral-page">
      <template v-if="activeTab === 'overview'">
        <section class="referral-metrics">
          <a-card v-for="item in overviewMetrics" :key="item.label" :bordered="false">
            <span>{{ item.label }}</span>
            <strong>{{ item.value }}</strong>
          </a-card>
        </section>

        <a-card :bordered="false" :loading="overviewLoading">
          <template #title>推广达人排行</template>
          <div class="table-scroll" :data-mobile-view="isMobile ? 'scroll' : undefined">
            <a-table
              row-key="id"
              :data="overview.top_referrers"
              :columns="overviewColumns"
              :loading="overviewLoading"
              aria-label="推荐概览列表"
              :pagination="false"
            >
              <template #empty>
                <a-empty :description="overviewLoading ? '加载中…' : '暂无数据'" />
              </template>
              <template #user="{ record }">
                <div class="stack-cell">
                  <strong>{{ userName(record) }}</strong>
                  <span>{{ fieldValue(record.email) }}</span>
                </div>
              </template>
              <template #level="{ record }">
                <div class="stack-cell">
                  <strong>{{ fieldValue(record.promotion_ambassador?.name || '未指派') }}</strong>
                  <span>{{
                    record.promotion_ambassador?.reward_rate
                      ? formatPercent(record.promotion_ambassador.reward_rate)
                      : '默认比例'
                  }}</span>
                  <span v-if="record.promotion_ambassador?.renewal_reward_rate">
                    续费 {{ formatPercent(record.promotion_ambassador.renewal_reward_rate) }}
                  </span>
                </div>
              </template>
              <template #sales="{ record }">{{ formatMoney(record.total_sales_amount) }}</template>
              <template #frozen="{ record }">{{ formatMoney(record.referral_frozen_amount) }}</template>
              <template #available="{ record }">{{ formatMoney(record.referral_available_amount) }}</template>
              <template #withdrawing="{ record }">{{ formatMoney(record.referral_withdrawing_amount) }}</template>
              <template #withdrawn="{ record }">{{ formatMoney(record.referral_withdrawn_amount) }}</template>
            </a-table>
          </div>
        </a-card>
      </template>

      <template v-else-if="activeTab === 'rewards'">
        <a-card :bordered="false">
          <div class="referral-filter">
            <a-input
              v-model="rewardFilters.keyword"
              class="referral-filter-keyword"
              allow-clear
              placeholder="搜索推荐人 / 被推荐人 / 账单号"
              @press-enter="handleRewardSearch"
              @clear="handleRewardSearch"
            >
              <template #suffix><icon-search /></template>
            </a-input>
            <a-select
              v-model="rewardFilters.status"
              class="referral-filter-status"
              allow-clear
              placeholder="奖励状态"
              @change="handleRewardSearch"
            >
              <a-option v-for="item in rewardStatusOptions" :key="item.value" :label="item.label" :value="item.value" />
            </a-select>
            <div class="referral-filter-actions">
              <a-button type="primary" @click="handleRewardSearch">查询</a-button>
              <a-button @click="resetRewardFilters">重置</a-button>
            </div>
          </div>
        </a-card>

        <a-card :bordered="false" :loading="rewardsLoading">
          <template #title>奖励记录</template>
          <div v-if="!isMobile && rewardList.length" class="table-scroll">
            <a-table
              row-key="id"
              :data="rewardList"
              :columns="rewardColumns"
              :loading="rewardsLoading"
              aria-label="推荐奖励记录列表"
              :pagination="false"
            >
              <template #relation="{ record }">
                <div class="stack-cell">
                  <strong>{{ userName(record.referrer) }}</strong>
                  <span>下级：{{ userName(record.referred_user) }}</span>
                </div>
              </template>
              <template #order="{ record }">
                <div class="stack-cell">
                  <strong>{{ fieldValue(record.order?.order_no) }}</strong>
                  <span>{{ rewardProductName(record) }}</span>
                </div>
              </template>
              <template #orderAmount="{ record }">{{ formatMoney(record.order_amount) }}</template>
              <template #rate="{ record }">{{ formatPercent(record.reward_rate) }}</template>
              <template #amount="{ record }">{{ formatMoney(record.reward_amount) }}</template>
              <template #status="{ record }">
                <a-tag :color="arcoTagColor(rewardStatusTheme(record.status))">{{
                  rewardStatusLabel(record.status)
                }}</a-tag>
              </template>
              <template #time="{ record }">
                <div class="stack-cell">
                  <strong>{{ formatDateTime(record.rewarded_at) }}</strong>
                  <span>{{
                    record.released_at
                      ? `释放：${formatDateTime(record.released_at)}`
                      : `可用：${formatDateTime(record.available_at)}`
                  }}</span>
                </div>
              </template>
              <template #remark="{ record }">{{ fieldValue(record.remark) }}</template>
            </a-table>
          </div>

          <!-- 宽表格（列宽合计 1409px）的空态不能留在 #empty 里：会跟着内容宽度居中，
             768px 视口下被推到可视区之外，屏幕看起来一片空白。移到表格外由卡片承载。 -->
          <a-empty
            v-if="!isMobile && !rewardList.length && !rewardsLoading"
            :description="hasActiveRewardFilters ? '未找到匹配结果' : '暂无奖励记录'"
          />

          <div v-if="isMobile" class="mobile-list" data-mobile-view="card">
            <article v-for="row in rewardList" :key="row.id" class="referral-mobile-card">
              <div class="referral-mobile-card__head">
                <strong>{{ userName(row.referrer) }}</strong>
                <a-tag :color="arcoTagColor(rewardStatusTheme(row.status))">{{ rewardStatusLabel(row.status) }}</a-tag>
              </div>
              <dl>
                <div>
                  <dt>下级</dt>
                  <dd>{{ userName(row.referred_user) }}</dd>
                </div>
                <div>
                  <dt>订单</dt>
                  <dd>{{ fieldValue(row.order?.order_no) }}</dd>
                </div>
                <div>
                  <dt>奖励金额</dt>
                  <dd>{{ formatMoney(row.reward_amount) }}</dd>
                </div>
                <div>
                  <dt>奖励比例</dt>
                  <dd>{{ formatPercent(row.reward_rate) }}</dd>
                </div>
              </dl>
            </article>
          </div>

          <div v-if="rewardTotal > 0" class="pagination-row">
            <a-pagination
              :current="rewardPagination.page"
              :page-size="rewardPagination.page_size"
              :total="rewardTotal"
              :page-size-options="rewardPagination.pageSizeOptions"
              show-jumper
              @change="(page: number) => handleRewardPageChange({ current: page, pageSize: 20 } as any)"
            />
          </div>
        </a-card>
      </template>

      <template v-else>
        <a-card :bordered="false">
          <div class="referral-filter">
            <a-input
              v-model="withdrawalFilters.keyword"
              class="referral-filter-keyword"
              allow-clear
              placeholder="搜索用户 / 邮箱 / 账号 / 备注"
              @press-enter="handleWithdrawalSearch"
              @clear="handleWithdrawalSearch"
            >
              <template #suffix><icon-search /></template>
            </a-input>
            <a-select
              v-model="withdrawalFilters.status"
              class="referral-filter-status"
              allow-clear
              placeholder="提现状态"
              @change="handleWithdrawalSearch"
            >
              <a-option
                v-for="item in withdrawalStatusOptions"
                :key="item.value"
                :label="item.label"
                :value="item.value"
              />
            </a-select>
            <div class="referral-filter-actions">
              <a-button type="primary" @click="handleWithdrawalSearch">查询</a-button>
              <a-button @click="resetWithdrawalFilters">重置</a-button>
            </div>
          </div>
        </a-card>

        <a-card :bordered="false" :loading="withdrawalsLoading">
          <template #title>提现记录</template>
          <div v-if="!isMobile && withdrawalList.length" class="table-scroll">
            <a-table
              row-key="id"
              :data="withdrawalList"
              :columns="withdrawalColumns"
              :loading="withdrawalsLoading"
              aria-label="提现记录列表"
              :pagination="false"
            >
              <template #user="{ record }">
                <div class="stack-cell">
                  <strong>{{ userName(record.user) }}</strong>
                  <span>{{ fieldValue(record.user?.email) }}</span>
                </div>
              </template>
              <template #amount="{ record }">{{ formatMoney(record.amount) }}</template>
              <template #method="{ record }">
                <div class="stack-cell">
                  <strong>{{ withdrawalMethodLabel(record.method) }}</strong>
                  <span>{{ fieldValue(record.account_name) }} / {{ fieldValue(record.account_no) }}</span>
                </div>
              </template>
              <template #status="{ record }">
                <a-tag :color="arcoTagColor(withdrawalStatusTheme(record.status))">{{
                  withdrawalStatusLabel(record.status)
                }}</a-tag>
              </template>
              <template #time="{ record }">
                <div class="stack-cell">
                  <strong>{{ formatDateTime(record.created_at) }}</strong>
                  <span>{{ record.processed_at ? `处理：${formatDateTime(record.processed_at)}` : '待审核' }}</span>
                </div>
              </template>
              <template #operator="{ record }">
                <div class="stack-cell">
                  <strong>{{ fieldValue(record.operator) }}</strong>
                  <span>{{ fieldValue(record.remark) }}</span>
                  <span v-if="record.payment_no">流水号：{{ fieldValue(record.payment_no) }}</span>
                </div>
              </template>
              <template #actions="{ record }">
                <a-space v-if="Number(record.status) === 0 && canReviewWithdrawal" size="small">
                  <a-button type="primary" @click="openWithdrawalDialog('approve', record)">通过</a-button>
                  <a-button status="danger" type="text" @click="openWithdrawalDialog('reject', record)">拒绝</a-button>
                </a-space>
                <a-space v-else-if="canConfirmPayment(record)" size="small">
                  <a-button type="primary" @click="openWithdrawalDialog('confirm-payment', record)">
                    确认打款
                  </a-button>
                  <a-button status="danger" type="text" @click="openWithdrawalDialog('fail-payment', record)">
                    标记失败
                  </a-button>
                </a-space>
                <span v-else class="muted-text">已处理</span>
              </template>
            </a-table>
          </div>

          <!-- 同上：提现表列宽合计 1300px，空态留在 #empty 里会被推到可视区外 -->
          <a-empty
            v-if="!isMobile && !withdrawalList.length && !withdrawalsLoading"
            :description="hasActiveWithdrawalFilters ? '未找到匹配结果' : '暂无提现记录'"
          />

          <div v-if="isMobile" class="mobile-list" data-mobile-view="card">
            <!-- 手机卡片列表必须自带三态：桌面表格靠 a-table 的 #empty 兜底，
               而卡片列表是 v-for 直出，列表为空时整块消失，页面上只剩卡片标题（实测 375px 下
               appText 仅 16 字符）。这里补 loading / empty 两种表达，文案口径与桌面表格一致。 -->
            <a-spin :loading="withdrawalsLoading" style="width: 100%">
              <div v-if="withdrawalList.length">
                <article v-for="row in withdrawalList" :key="row.id" class="referral-mobile-card">
                  <div class="referral-mobile-card__head">
                    <strong>{{ userName(row.user) }}</strong>
                    <a-tag :color="arcoTagColor(withdrawalStatusTheme(row.status))">{{
                      withdrawalStatusLabel(row.status)
                    }}</a-tag>
                  </div>
                  <dl>
                    <div>
                      <dt>金额</dt>
                      <dd>{{ formatMoney(row.amount) }}</dd>
                    </div>
                    <div>
                      <dt>方式</dt>
                      <dd>{{ withdrawalMethodLabel(row.method) }}</dd>
                    </div>
                    <div>
                      <dt>账号</dt>
                      <dd>{{ fieldValue(row.account_no) }}</dd>
                    </div>
                    <div>
                      <dt>申请时间</dt>
                      <dd>{{ formatDateTime(row.created_at) }}</dd>
                    </div>
                  </dl>
                  <div v-if="Number(row.status) === 0 && canReviewWithdrawal" class="referral-mobile-card__actions">
                    <a-button type="primary" @click="openWithdrawalDialog('approve', row)">通过</a-button>
                    <a-button status="danger" type="outline" @click="openWithdrawalDialog('reject', row)"
                      >拒绝</a-button
                    >
                  </div>
                  <div v-else-if="canConfirmPayment(row)" class="referral-mobile-card__actions">
                    <a-button type="primary" @click="openWithdrawalDialog('confirm-payment', row)"> 确认打款 </a-button>
                    <a-button status="danger" type="outline" @click="openWithdrawalDialog('fail-payment', row)">
                      标记失败
                    </a-button>
                  </div>
                </article>
              </div>
              <a-empty
                v-else-if="!withdrawalsLoading"
                :description="hasActiveWithdrawalFilters ? '未找到匹配结果' : '暂无提现申请'"
              />
            </a-spin>
          </div>

          <div v-if="withdrawalTotal > 0" class="pagination-row">
            <a-pagination
              :current="withdrawalPagination.page"
              :page-size="withdrawalPagination.page_size"
              :total="withdrawalTotal"
              :page-size-options="withdrawalPagination.pageSizeOptions"
              show-jumper
              @change="(page: number) => handleWithdrawalPageChange({ current: page, pageSize: 20 } as any)"
            />
          </div>
        </a-card>
      </template>

      <a-modal
        v-model:visible="withdrawalDialog.visible"
        :title="withdrawalDialogTitle"
        width="min(520px, calc(100vw - 32px))"
        ok-text="确定"
        cancel-text="取消"
        :ok-button-props="{
          status: withdrawalDialog.mode === 'reject' || withdrawalDialog.mode === 'fail-payment' ? 'danger' : 'normal',
        }"
        :ok-loading="withdrawalSubmitting"
        @ok="submitWithdrawalAction"
      >
        <div class="withdrawal-dialog">
          <p>申请 #{{ withdrawalDialog.row?.id || '-' }}， 金额 {{ formatMoney(withdrawalDialog.row?.amount) }}</p>
          <a-input
            v-if="withdrawalDialog.mode === 'confirm-payment'"
            v-model="withdrawalDialog.paymentNo"
            placeholder="打款流水号（必填）"
            :maxlength="120"
          />
          <a-textarea
            v-model="withdrawalDialog.remark"
            :placeholder="withdrawalRemarkPlaceholder"
            :autosize="{ minRows: 3, maxRows: 5 }"
            :maxlength="255"
          />
        </div>
      </a-modal>
    </div>
  </page-container>
</template>
<script setup lang="ts">
import './index.less';

import type { TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { IconSearch } from '@arco-design/web-vue/es/icon';
import { REWARD_STATUS_MAP, toLabelMap, toSelectOptions, toTagTypeMap } from '@caiwu/shared/statusConfig';
import { computed, onMounted, reactive, ref, watch } from 'vue';
import { useRoute } from 'vue-router';

import type { ReferralListParams, ReferralOverview, ReferralRewardRecord, ReferralWithdrawalRecord } from '@/api/admin';
import { adminApi } from '@/api/admin';
import PageContainer from '@/components/layout/PageContainer.vue';
import { AdminPermissions } from '@/constants/permissions';
import { useListPage } from '@/hooks/useListPage';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { arcoTagColor } from '@/utils/arcoStatus';
import { fieldValue, formatDateTime, formatMoney, toRecord } from '@/utils/format';
import { hasAdminPermission } from '@/utils/permission';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminReferral' });

type ReferralTab = 'overview' | 'rewards' | 'withdrawals';
type WithdrawalMode = 'approve' | 'reject' | 'confirm-payment' | 'fail-payment';

const route = useRoute();
const validTabs: ReferralTab[] = ['overview', 'rewards', 'withdrawals'];
const activeTab = ref<ReferralTab>(resolveRouteTab());

function normalizeTab(value: unknown): ReferralTab | null {
  return validTabs.includes(value as ReferralTab) ? (value as ReferralTab) : null;
}

function resolveRouteTab(): ReferralTab {
  return normalizeTab(route.query.tab) || normalizeTab(route.meta.referralTab) || 'overview';
}

watch(
  () => [route.path, route.query.tab, route.meta.referralTab],
  () => {
    // keep-alive 缓存后本 watch 依然生效：限定本页路由，避免离开后按其它页 meta 重算 tab
    // 并 refreshCurrentTab()，把本页三个接口带到其它页面上重复请求。
    // 用 meta.keepAliveName 判断而非路由名：同组三条路由（AdminReferral / AdminReferralRewards /
    // AdminReferralWithdrawals）共用一个 keepAliveName，按路由名写死会漏掉后两者。
    if (route.meta?.keepAliveName !== 'AdminReferral') return;
    const next = resolveRouteTab();
    if (activeTab.value !== next) {
      activeTab.value = next;
      refreshCurrentTab();
    }
  },
);
const overviewLoading = ref(false);
const withdrawalSubmitting = ref(false);
// 空态文案区分「未筛选但无数据」与「筛选后无匹配」（docs/DESIGN.md 术语表）
// 提现审核按钮必须在前后端同时按 finance.withdraw 收口：仅按 status 渲染等于把资金写入入口暴露给只读角色。
const canReviewWithdrawal = computed(() => hasAdminPermission(AdminPermissions.FINANCE_WITHDRAW));

const hasActiveRewardFilters = computed(() => Boolean(rewardFilters.keyword.trim()) || rewardFilters.status !== '');
const hasActiveWithdrawalFilters = computed(
  () => Boolean(withdrawalFilters.keyword.trim()) || withdrawalFilters.status !== '',
);

const overview = ref<ReferralOverview>({
  summary: {},
  top_referrers: [],
});

interface ReferralFilter {
  keyword: string;
  status: string | number;
}

// 奖励记录与提现记录各自独立筛选/分页，引擎实例化两次，互不串状态
const {
  filters: rewardFilters,
  list: rewardList,
  total: rewardTotal,
  loading: rewardsLoading,
  pagination: rewardPagination,
  loadList: loadRewards,
  handleSearch: handleRewardSearch,
  resetFilters: resetRewardFilters,
  handlePaginationChange: handleRewardPageChange,
} = useListPage<ReferralFilter, ReferralRewardRecord>({
  defaultFilters: { keyword: '', status: '' },
  defaultPageSize: 20,
  onError: (error) => Message.error(errorMessage(error, '加载奖励记录失败')),
  fetch: (params) => {
    const requestParams: Record<string, unknown> = { page: params.page, page_size: params.page_size };
    if (String(params.keyword || '').trim()) requestParams.keyword = String(params.keyword).trim();
    if (params.status !== '') requestParams.status = params.status;
    return adminApi.referral.rewards(requestParams as ReferralListParams);
  },
});

const {
  filters: withdrawalFilters,
  list: withdrawalList,
  total: withdrawalTotal,
  loading: withdrawalsLoading,
  pagination: withdrawalPagination,
  loadList: loadWithdrawals,
  handleSearch: handleWithdrawalSearch,
  resetFilters: resetWithdrawalFilters,
  handlePaginationChange: handleWithdrawalPageChange,
} = useListPage<ReferralFilter, ReferralWithdrawalRecord>({
  defaultFilters: { keyword: '', status: '' },
  defaultPageSize: 20,
  onError: (error) => Message.error(errorMessage(error, '加载提现记录失败')),
  fetch: (params) => {
    const requestParams: Record<string, unknown> = { page: params.page, page_size: params.page_size };
    if (String(params.keyword || '').trim()) requestParams.keyword = String(params.keyword).trim();
    if (params.status !== '') requestParams.status = params.status;
    return adminApi.referral.withdrawals(requestParams as ReferralListParams);
  },
});

const withdrawalDialog = reactive<{
  visible: boolean;
  mode: WithdrawalMode;
  row: ReferralWithdrawalRecord | null;
  paymentNo: string;
  remark: string;
}>({
  visible: false,
  mode: 'approve',
  row: null,
  paymentNo: '',
  remark: '',
});

const withdrawalDialogTitle = computed(() => {
  if (withdrawalDialog.mode === 'approve') return '通过提现申请';
  if (withdrawalDialog.mode === 'reject') return '拒绝提现申请';
  if (withdrawalDialog.mode === 'fail-payment') return '标记打款失败';
  return '确认打款';
});

const withdrawalRemarkPlaceholder = computed(() => {
  if (withdrawalDialog.mode === 'approve') return '通过备注，可留空';
  if (withdrawalDialog.mode === 'reject') return '拒绝原因，必填';
  if (withdrawalDialog.mode === 'fail-payment') return '打款失败原因，必填（如账号不存在、被退回）';
  return '打款备注，可留空';
});

const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

const rewardLabelMap = toLabelMap(REWARD_STATUS_MAP);
const rewardTypeMap = toTagTypeMap(REWARD_STATUS_MAP);
const rewardStatusOptions = computed(() => toSelectOptions(REWARD_STATUS_MAP, false));
// 筛选含「已打款(3)」：打款确认通道打通后该状态可达，财务需要能筛出已出款记录核对。
const withdrawalStatusOptions = [
  { label: '待审核', value: 0 },
  { label: '已通过', value: 1 },
  { label: '已拒绝', value: 2 },
  { label: '已打款', value: 3 },
  { label: '打款失败', value: 4 },
];

const overviewMetrics = computed(() => {
  const summary = toRecord(overview.value.summary);
  return [
    { label: '累计销售额', value: formatMoney(summary.total_sales_amount) },
    { label: '冻结奖励', value: formatMoney(summary.frozen_amount) },
    { label: '可提现奖励', value: formatMoney(summary.available_amount) },
    { label: '已提现奖励', value: formatMoney(summary.withdrawn_amount) },
  ];
});

const overviewColumns: TableColumnData[] = [
  { dataIndex: 'user', title: '推广用户', minWidth: 220, slotName: 'user' },
  { dataIndex: 'level', title: '推广大使', minWidth: 150, slotName: 'level' },
  { dataIndex: 'sales', title: '累计销售额', width: 130, align: 'right', slotName: 'sales' },
  { dataIndex: 'frozen', title: '冻结中', width: 120, align: 'right', slotName: 'frozen' },
  { dataIndex: 'available', title: '可提现', width: 120, align: 'right', slotName: 'available' },
  { dataIndex: 'withdrawing', title: '提现中', width: 120, align: 'right', slotName: 'withdrawing' },
  { dataIndex: 'withdrawn', title: '已提现', width: 120, align: 'right', slotName: 'withdrawn' },
];

const rewardColumns: TableColumnData[] = [
  { dataIndex: 'id', title: 'ID', width: 80 },
  { dataIndex: 'relation', title: '推荐关系', width: 220, slotName: 'relation' },
  { dataIndex: 'order', title: '订单 / 配置', width: 220, slotName: 'order' },
  { dataIndex: 'orderAmount', title: '订单金额', width: 120, align: 'right', slotName: 'orderAmount' },
  { dataIndex: 'rate', title: '比例', width: 100, align: 'right', slotName: 'rate' },
  { dataIndex: 'amount', title: '奖励金额', width: 120, align: 'right', slotName: 'amount' },
  { dataIndex: 'status', title: '状态', width: 110, slotName: 'status' },
  { dataIndex: 'time', title: '时间', width: 190, slotName: 'time' },
  { dataIndex: 'remark', title: '备注', width: 180, slotName: 'remark' },
];

const withdrawalColumns: TableColumnData[] = [
  { dataIndex: 'id', title: 'ID', width: 80 },
  { dataIndex: 'user', title: '申请用户', width: 220, slotName: 'user' },
  { dataIndex: 'amount', title: '提现金额', width: 120, align: 'right', slotName: 'amount' },
  { dataIndex: 'method', title: '提现方式', width: 220, slotName: 'method' },
  { dataIndex: 'status', title: '状态', width: 110, slotName: 'status' },
  { dataIndex: 'time', title: '申请 / 处理时间', width: 220, slotName: 'time' },
  { dataIndex: 'operator', title: '处理信息', width: 200, slotName: 'operator' },
  { dataIndex: 'actions', title: '操作', fixed: 'right', width: 130, slotName: 'actions' },
];

async function loadOverview() {
  overviewLoading.value = true;
  try {
    const response = await adminApi.referral.overview();
    overview.value = {
      summary: response.summary || {},
      top_referrers: response.top_referrers || [],
    };
  } catch (error) {
    Message.error(errorMessage(error, '加载推广概览失败'));
  } finally {
    overviewLoading.value = false;
  }
}

function refreshCurrentTab() {
  if (activeTab.value === 'overview') return loadOverview();
  if (activeTab.value === 'rewards') return loadRewards();
  return loadWithdrawals();
}

function openWithdrawalDialog(mode: WithdrawalMode, row: ReferralWithdrawalRecord) {
  withdrawalDialog.mode = mode;
  withdrawalDialog.row = row;
  withdrawalDialog.paymentNo = '';
  withdrawalDialog.remark = '';
  withdrawalDialog.visible = true;
}

/**
 * 打款确认入口：仅「已通过」的支付宝提现有此动作。
 * 余额方式审核通过时资金已转入站内余额，后端会直接拒绝打款确认，前端不展示按钮。
 */
function canConfirmPayment(row: ReferralWithdrawalRecord) {
  return Number(row.status) === 1 && row.method !== 'balance' && canReviewWithdrawal.value;
}

/** 提现「通过」会把资金打给用户且无法撤回，二次确认需明确金额与账号 */
function confirmApproveWithdrawal(remark: string) {
  const row = withdrawalDialog.row;
  return new Promise<boolean>((resolve) => {
    const dialog = Modal.confirm({
      title: '确认通过提现',
      content: `即将通过申请 #${row?.id || '-'}，金额 ${formatMoney(row?.amount)}，收款账号 ${
        fieldValue(row?.account_no) || '-'
      }。通过后资金即进入打款流程，无法撤销。${remark ? `备注：${remark}` : ''}`,
      okText: '确定',
      cancelText: '取消',
      onOk() {
        dialog.close();
        resolve(true);
      },
      onCancel() {
        dialog.close();
        resolve(false);
      },
      onClose() {
        resolve(false);
      },
    });
  });
}

async function submitWithdrawalAction() {
  if (!withdrawalDialog.row) return;
  const remark = withdrawalDialog.remark.trim();
  if ((withdrawalDialog.mode === 'reject' || withdrawalDialog.mode === 'fail-payment') && !remark) {
    Message.warning(withdrawalDialog.mode === 'reject' ? '请输入拒绝原因' : '请输入打款失败原因');
    return;
  }
  const paymentNo = withdrawalDialog.paymentNo.trim();
  if (withdrawalDialog.mode === 'confirm-payment' && !paymentNo) {
    Message.warning('请输入打款流水号');
    return;
  }

  // 通过提现是不可逆的资金操作，必须在真正提交前再做一次强化确认（docs/DESIGN.md §4.4）
  if (withdrawalDialog.mode === 'approve' && !(await confirmApproveWithdrawal(remark))) return;

  withdrawalSubmitting.value = true;
  try {
    if (withdrawalDialog.mode === 'approve') {
      await adminApi.referral.approveWithdrawal(withdrawalDialog.row.id, { remark: remark || undefined });
      Message.success('提现申请已通过');
    } else if (withdrawalDialog.mode === 'confirm-payment') {
      await adminApi.referral.confirmWithdrawalPayment(withdrawalDialog.row.id, {
        payment_no: paymentNo,
        remark: remark || undefined,
      });
      Message.success('打款已确认');
    } else if (withdrawalDialog.mode === 'fail-payment') {
      await adminApi.referral.failWithdrawalPayment(withdrawalDialog.row.id, { reason: remark });
      Message.success('已标记打款失败，资金已退回可提现余额');
    } else {
      await adminApi.referral.rejectWithdrawal(withdrawalDialog.row.id, { remark });
      Message.success('提现申请已拒绝');
    }
    withdrawalDialog.visible = false;
    await Promise.allSettled([loadOverview(), loadWithdrawals()]);
  } catch (error) {
    Message.error(errorMessage(error, '处理提现申请失败'));
  } finally {
    withdrawalSubmitting.value = false;
  }
}

function rewardStatusLabel(status: unknown) {
  return rewardLabelMap[String(status ?? '')] || fieldValue(status);
}

function rewardStatusTheme(status: unknown) {
  const value = rewardTypeMap[String(status ?? '')] || 'default';
  if (value === 'info') return 'default';
  if (value === 'purple') return 'primary';
  return value;
}

function withdrawalStatusLabel(status: unknown) {
  const labels: Record<string, string> = {
    0: '待审核',
    1: '已通过',
    2: '已拒绝',
    3: '已打款',
    4: '打款失败',
  };
  return labels[String(status ?? '')] || fieldValue(status);
}

function withdrawalStatusTheme(status: unknown) {
  const themes: Record<string, 'warning' | 'success' | 'danger' | 'default'> = {
    0: 'warning',
    1: 'success',
    2: 'danger',
    3: 'success',
    4: 'danger',
  };
  return themes[String(status ?? '')] || 'default';
}

function withdrawalMethodLabel(method: unknown) {
  const labels: Record<string, string> = {
    alipay: '支付宝',
    balance: '余额转回',
  };
  return labels[String(method ?? '')] || fieldValue(method);
}

function rewardProductName(row: ReferralRewardRecord) {
  return fieldValue(row.order?.product_spec_display || row.order?.product_display_name || row.product?.display_name);
}

function userName(user: unknown) {
  const record = toRecord(user);
  return fieldValue(record.display_name || record.nickname || record.email || (record.id ? `用户 #${record.id}` : ''));
}

function formatPercent(value: unknown) {
  return `${Number(value || 0).toFixed(2)}%`;
}

onMounted(() => {
  // 奖励/提现列表由两个引擎实例自动加载，此处只补推广大使概览
  loadOverview();
});
</script>
