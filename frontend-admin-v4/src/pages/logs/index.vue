<template>
  <page-container>
    <div class="logs-page">
      <a-card :bordered="false">
        <div class="page-tabs-toolbar">
          <a-tabs :active-key="activeTab" @change="handleTabChange">
            <a-tab-pane v-for="tab in logTabOptions" :key="tab.value" :title="tab.label">
              <template #title>
                <span :class="{ 'tab-group-first': tab.groupStart }">{{ tab.label }}</span>
              </template>
            </a-tab-pane>
          </a-tabs>
        </div>
      </a-card>

      <template v-if="isLogTab(activeTab)">
        <a-card :bordered="false">
          <div class="log-filter-grid" :class="`log-filter-grid--${activeTab}`">
            <a-select
              v-if="showFilter('level')"
              v-model="filters.level"
              allow-clear
              placeholder="日志级别"
              @change="handleLogSearch"
            >
              <a-option v-for="item in logLevelOptions" :key="item" :label="item" :value="item" />
            </a-select>
            <a-select
              v-if="showFilter('task_key')"
              v-model="filters.task_key"
              allow-clear
              placeholder="任务名称"
              @change="handleLogSearch"
            >
              <a-option v-for="item in taskLogOptions" :key="item.value" :label="item.label" :value="item.value" />
            </a-select>
            <a-select
              v-if="showFilter('method')"
              v-model="filters.method"
              allow-clear
              placeholder="请求方法"
              @change="handleLogSearch"
            >
              <a-option v-for="item in methodOptions" :key="item" :label="item" :value="item" />
            </a-select>
            <a-input
              v-if="showFilter('module')"
              v-model="filters.module"
              allow-clear
              placeholder="模块，例如 auth / order"
              @press-enter="handleLogSearch"
              @clear="handleLogSearch"
            />
            <a-select
              v-if="showFilter('user_type')"
              v-model="filters.user_type"
              allow-clear
              placeholder="调用端"
              @change="handleLogSearch"
            >
              <a-option label="管理员" value="admin" />
              <a-option label="客户" value="client" />
              <a-option label="访客" value="guest" />
            </a-select>
            <a-select
              v-if="showFilter('actor_type')"
              v-model="filters.actor_type"
              allow-clear
              placeholder="操作者类型"
              @change="handleLogSearch"
            >
              <a-option label="管理员" value="admin" />
              <a-option label="客户" value="client" />
              <a-option label="系统" value="system" />
              <a-option label="子账号" value="sub_account" />
            </a-select>
            <a-select
              v-if="showFilter('status')"
              v-model="filters.status"
              allow-clear
              :placeholder="statusPlaceholder"
              @change="handleLogSearch"
            >
              <a-option
                v-for="item in statusOptions"
                :key="String(item.value)"
                :label="item.label"
                :value="item.value"
              />
            </a-select>
            <a-input
              v-if="showFilter('phone')"
              v-model="filters.phone"
              allow-clear
              placeholder="输入接收手机号"
              @press-enter="handleLogSearch"
              @clear="handleLogSearch"
            />
            <a-input
              v-if="showFilter('email')"
              v-model="filters.email"
              allow-clear
              placeholder="输入收件邮箱"
              @press-enter="handleLogSearch"
              @clear="handleLogSearch"
            />
            <a-select
              v-if="showFilter('gateway')"
              v-model="filters.gateway"
              allow-clear
              placeholder="支付网关"
              @change="handleLogSearch"
            >
              <a-option v-for="item in gatewayOptions" :key="item.value" :label="item.label" :value="item.value" />
            </a-select>
            <a-input
              v-if="showFilter('plugin_id')"
              v-model="filters.plugin_id"
              allow-clear
              placeholder="插件 ID"
              @press-enter="handleLogSearch"
              @clear="handleLogSearch"
            />
            <a-input
              v-if="showFilter('gateway_key')"
              v-model="filters.gateway_key"
              allow-clear
              placeholder="业务网关 key"
              @press-enter="handleLogSearch"
              @clear="handleLogSearch"
            />
            <a-input
              v-if="showFilter('driver_key')"
              v-model="filters.driver_key"
              allow-clear
              placeholder="驱动 key"
              @press-enter="handleLogSearch"
              @clear="handleLogSearch"
            />
            <a-input
              v-if="showFilter('trace_id')"
              v-model="filters.trace_id"
              allow-clear
              placeholder="Trace ID"
              @press-enter="handleLogSearch"
              @clear="handleLogSearch"
            />
            <a-select
              v-if="showFilter('action')"
              v-model="filters.action"
              allow-clear
              placeholder="网关操作"
              @change="handleLogSearch"
            >
              <a-option
                v-for="item in gatewayActionOptions"
                :key="item.value"
                :label="item.label"
                :value="item.value"
              />
            </a-select>
            <a-select
              v-if="showFilter('result_status')"
              v-model="filters.result_status"
              allow-clear
              placeholder="结果状态"
              @change="handleLogSearch"
            >
              <a-option
                v-for="item in gatewayResultOptions"
                :key="String(item.value)"
                :label="item.label"
                :value="item.value"
              />
            </a-select>
            <a-input
              v-if="showFilter('keyword')"
              v-model="filters.keyword"
              allow-clear
              :placeholder="keywordPlaceholder"
              @press-enter="handleLogSearch"
              @clear="handleLogSearch"
            >
              <template #suffix><icon-search /></template>
            </a-input>
            <a-date-picker
              v-if="showFilter('date')"
              v-model="filters.start_date"
              allow-clear
              format="YYYY-MM-DD"
              value-format="YYYY-MM-DD"
              placeholder="开始日期"
              @change="handleLogSearch"
            />
            <a-date-picker
              v-if="showFilter('date')"
              v-model="filters.end_date"
              allow-clear
              format="YYYY-MM-DD"
              value-format="YYYY-MM-DD"
              placeholder="结束日期"
              @change="handleLogSearch"
            />
            <div class="log-filter-actions">
              <a-button type="primary" @click="handleLogSearch">查询</a-button>
              <a-button @click="() => resetLogFilters()">重置</a-button>
            </div>
          </div>

          <div v-if="!isMobile" class="table-scroll">
            <a-table
              row-key="id"
              :data="logRows"
              :columns="logTableColumns"
              :loading="logLoading"
              :hoverable="true"
              :pagination="false"
              :bordered="false"
              aria-label="系统日志列表"
            >
              <template #empty>
                <a-empty :description="logLoading ? '加载中…' : hasLogActiveFilters ? '未找到匹配结果' : '暂无日志'" />
              </template>
              <template #time="{ record: row }">{{ formatDate(row.time || row.created_at || row.sent_at) }}</template>
              <template #primary="{ record: row }">
                <div class="stack-cell">
                  <strong>{{ primaryTitle(row) }}</strong>
                  <span>{{ primarySubText(row) }}</span>
                </div>
              </template>
              <template #request="{ record: row }">
                <div class="request-cell">
                  <div>
                    <a-tag>{{ fieldValue(row.method) }}</a-tag>
                    <strong>{{ fieldValue(row.path) }}</strong>
                  </div>
                  <span>{{ fieldValue(row.request_id || '无请求号') }}</span>
                </div>
              </template>
              <template #level="{ record: row }">
                <a-tag :color="levelColor(row.level)">{{ fieldValue(row.level) }}</a-tag>
              </template>
              <template #status="{ record: row }">
                <a-tag :color="statusColor(statusValue(row))">{{ statusLabel(statusValue(row)) }}</a-tag>
              </template>
              <template #httpStatus="{ record: row }">
                <a-tag :color="httpStatusColor(row.status)">{{ fieldValue(row.status) }}</a-tag>
              </template>
              <template #message="{ record: row }">
                <div v-if="isTextLog" class="log-message">
                  <a-tag v-if="messageTag(row)" size="small" class="log-message__tag">{{ messageTag(row) }}</a-tag>
                  <span class="log-message__body">
                    <template v-for="(seg, si) in parseMessageSegments(row)" :key="si">
                      <span v-if="seg.type === 'text'">{{ seg.text }}</span>
                      <a-tag
                        v-else
                        size="small"
                        class="log-message__id-tag"
                        :title="idSegmentTitle(seg)"
                        @click="copyId(seg.label, seg.id)"
                        >{{ seg.label }}:{{ seg.id }}</a-tag
                      >
                    </template>
                  </span>
                </div>
                <span v-else class="line-clamp">{{ messageText(row) }}</span>
              </template>
              <template #error="{ record: row }">
                <span :class="{ 'danger-text': row.error_msg }">{{ fieldValue(row.error_msg) }}</span>
              </template>
              <template #gateway="{ record: row }">
                {{ gatewayLabel(row.gateway) }}
              </template>
              <template #result_status="{ record: row }">
                <a-tag :color="gatewayResultStatusColor(row.result_status)">{{
                  gatewayResultStatusLabel(row.result_status)
                }}</a-tag>
              </template>
              <template #actions="{ record: row }">
                <a-button type="text" @click="openDetail(row)">详情</a-button>
              </template>
            </a-table>
          </div>

          <div v-else class="logs-mobile-list" data-mobile-view="card">
            <a-spin :loading="logLoading">
              <div v-if="logRows.length" class="log-mobile-stack">
                <article
                  v-for="row in logRows"
                  :key="String(row.id || row.order_no || row.sent_no)"
                  class="log-mobile-card"
                >
                  <div class="log-mobile-card__head">
                    <span class="log-mobile-card__time">{{
                      formatDate(row.time || row.created_at || row.sent_at)
                    }}</span>
                    <a-tag v-if="row.level" :color="levelColor(row.level)" size="small">{{
                      fieldValue(row.level)
                    }}</a-tag>
                    <a-tag v-if="isTextLog && messageTag(row)" size="small">{{ messageTag(row) }}</a-tag>
                    <a-tag v-if="logStatusValue(row)" :color="statusColor(logStatusValue(row))" size="small">{{
                      statusLabel(logStatusValue(row))
                    }}</a-tag>
                    <a-tag v-if="row.result_status" :color="gatewayResultStatusColor(row.result_status)" size="small">{{
                      gatewayResultStatusLabel(row.result_status)
                    }}</a-tag>
                  </div>
                  <div class="log-mobile-card__body">{{ logCardMessage(row) }}</div>
                  <div class="log-mobile-card__meta">
                    <a-tag v-if="row.method" size="small">{{ fieldValue(row.method) }}</a-tag>
                    <span v-if="row.path" class="muted-text">{{ fieldValue(row.path) }}</span>
                    <span v-if="row.gateway" class="muted-text">网关: {{ gatewayLabel(row.gateway) }}</span>
                    <span v-if="row.gateway_key" class="muted-text">业务 key: {{ fieldValue(row.gateway_key) }}</span>
                    <span v-if="row.driver_key" class="muted-text">驱动 key: {{ fieldValue(row.driver_key) }}</span>
                    <span v-if="row.plugin_key" class="muted-text">插件: {{ fieldValue(row.plugin_key) }}</span>
                    <span v-if="row.trace_id" class="muted-text">Trace: {{ fieldValue(row.trace_id) }}</span>
                    <span v-if="row.status" class="muted-text">HTTP {{ fieldValue(row.status) }}</span>
                  </div>
                  <div class="log-mobile-card__actions">
                    <a-button type="text" size="small" @click="openDetail(row)">详情</a-button>
                  </div>
                </article>
              </div>
              <a-empty v-else :description="hasLogActiveFilters ? '未找到匹配结果' : '暂无日志'" />
            </a-spin>
          </div>

          <div v-if="total > 0" class="pagination-row">
            <a-pagination
              :current="logPagination.page"
              :page-size="logPagination.page_size"
              :total="total"
              :page-size-options="logPagination.pageSizeOptions"
              show-jumper
              show-total
              @change="(current: number) => handleLogPageChange({ current, pageSize: logPagination.page_size })"
            />
          </div>
        </a-card>
      </template>

      <template v-else-if="activeTab === 'schedules'">
        <a-card v-if="!canViewSchedules" :bordered="false">
          <a-alert type="warning" title="当前账号缺少 schedule.view 权限，无法查看定时任务。" />
        </a-card>
        <template v-else>
          <a-card v-if="scheduleEnvAlerts.length > 0" :bordered="false" class="schedule-env-card">
            <div class="schedule-env-grid">
              <article
                v-for="alert in scheduleEnvAlerts"
                :key="alert.key"
                class="schedule-env-item"
                :class="`schedule-env-item--${alert.theme}`"
              >
                <div class="schedule-env-item__head">
                  <a-tag :color="alertColor(alert.theme)">{{ alert.label }}</a-tag>
                  <strong>{{ alert.value }}</strong>
                </div>
                <span v-if="alert.detail" class="schedule-env-item__detail">{{ alert.detail }}</span>
                <div v-if="alert.actions === 'queue'" class="schedule-env-item__actions">
                  <a-button size="small" type="outline" @click="openQueueJobs(alert.queueKind)"> 查看 </a-button>
                  <a-button
                    v-if="canManageQueueJobs"
                    size="small"
                    type="outline"
                    status="danger"
                    :disabled="Number(alert.value) === 0"
                    @click="openClearQueue(alert.queueKind)"
                  >
                    清空
                  </a-button>
                </div>
              </article>
            </div>
          </a-card>

          <a-card :bordered="false" :loading="scheduleLoading" :data-mobile-view="isMobile ? 'scroll' : undefined">
            <template #title>已注册任务</template>
            <template #extra
              ><span class="schedule-task-count">共 {{ scheduleTasks.length }} 个任务</span></template
            >
            <div class="schedule-task-toolbar">
              <div class="schedule-task-stats" aria-label="任务来源统计">
                <div class="schedule-task-stat">
                  <span>系统任务</span>
                  <strong>{{ scheduleSystemTasks.length }}</strong>
                </div>
                <div class="schedule-task-stat schedule-task-stat--third-party">
                  <span>第三方任务</span>
                  <strong>{{ scheduleThirdPartyTasks.length }}</strong>
                </div>
              </div>
              <a-radio-group v-model="scheduleSourceFilter" type="button" class="schedule-task-filter">
                <a-radio v-for="item in scheduleSourceOptions" :key="item.value" :value="item.value">
                  {{ item.label }}
                </a-radio>
              </a-radio-group>
            </div>
            <div class="schedule-task-groups">
              <section v-for="group in visibleScheduleTaskGroups" :key="group.key" class="schedule-task-group">
                <div class="schedule-task-group__head">
                  <div>
                    <h3>{{ group.title }}</h3>
                    <p>{{ group.description }}</p>
                  </div>
                  <a-tag :color="alertColor(group.theme)">{{ group.tasks.length }} 个任务</a-tag>
                </div>
                <div v-if="group.tasks.length" class="table-scroll">
                  <a-table
                    row-key="key"
                    :data="group.tasks"
                    :columns="scheduleColumns"
                    :loading="scheduleLoading"
                    :hoverable="true"
                    :pagination="false"
                    :bordered="false"
                    aria-label="调度任务列表"
                  >
                    <template #empty>
                      <a-empty description="暂无任务" />
                    </template>
                    <template #task="{ record: row }">
                      <div class="stack-cell schedule-task-cell">
                        <div class="schedule-task-cell__name">
                          <strong>{{ fieldValue(row.title || row.key) }}</strong>
                          <a-tag size="small" :color="alertColor(scheduleTaskSourceTheme(row))">
                            {{ fieldValue(row.source_label || group.title) }}
                          </a-tag>
                        </div>
                        <span>{{ fieldValue(row.category) }}</span>
                      </div>
                    </template>
                    <template #cycle="{ record: row }">
                      <div class="stack-cell">
                        <strong>{{ formatScheduleCycle(row) }}</strong>
                        <span>{{ fieldValue(row.expression) }}</span>
                      </div>
                    </template>
                    <template #last="{ record: row }">{{
                      fieldValue(row.last_run_at || toRecord(row.last_log).time)
                    }}</template>
                    <template #level="{ record: row }">
                      <a-tag :color="levelColor(toRecord(row.last_log).level)">
                        {{ fieldValue(toRecord(row.last_log).level || '待执行') }}
                      </a-tag>
                    </template>
                    <template #next="{ record: row }">{{ fieldValue(row.next_run_at) }}</template>
                    <template #actions="{ record: row }">
                      <a-button
                        v-if="row.manual_triggerable"
                        type="outline"
                        size="small"
                        :loading="triggeringKey === row.key"
                        :disabled="!canTriggerSchedules"
                        @click="triggerTask(row)"
                      >
                        立即执行
                      </a-button>
                      <span v-else class="muted-text">自动</span>
                    </template>
                  </a-table>
                </div>
                <a-empty v-else :description="`暂无${group.title}`" />
              </section>
            </div>
          </a-card>
        </template>
      </template>

      <log-cleanup-panel v-else :can-manage="canManageLogCleanup" :reload-token="cleanupReloadToken" />

      <log-detail-drawer
        :visible="detailVisible"
        :current-log="currentLog"
        :active-tab="activeTab"
        :drawer-size="drawerSize"
        @close="closeDetailDrawer"
      />

      <queue-jobs-drawer
        :visible="queueDrawerVisible"
        :queue="queueDrawerKind"
        :can-manage="canManageQueueJobs"
        :drawer-size="queueDrawerSize"
        :refresh-token="queueRefreshToken"
        @close="queueDrawerVisible = false"
        @changed="loadScheduleOverview"
        @clear="openClearQueue(queueDrawerKind)"
      />

      <a-modal
        :visible="clearQueueDialogVisible"
        :title="clearQueueDialogTitle"
        :width="460"
        ok-text="确定"
        :ok-loading="clearingQueue"
        :ok-button-props="{ status: 'danger' }"
        :mask-closable="false"
        @cancel="clearQueueDialogVisible = false"
        @ok="confirmClearQueue"
      >
        <p class="clear-queue-hint">{{ clearQueueDialogHint }}</p>
        <a-input v-model="clearQueueConfirmText" allow-clear placeholder="请输入 立即清空" />
      </a-modal>
    </div>
  </page-container>
</template>
<script setup lang="ts">
import './index.less';

import type { TableColumnData } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { IconSearch } from '@arco-design/web-vue/es/icon';
import { computed, onMounted, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import type { LogListParams, PaginatedList } from '@/api/admin';
import { adminApi } from '@/api/admin';
import PageContainer from '@/components/layout/PageContainer.vue';
import { AdminPermissions, hasPermissionInList } from '@/constants/permissions';
import { useListPage } from '@/hooks/useListPage';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { useUserStore } from '@/store';
import { copyToClipboard, fieldValue, formatDateTime, toRecord } from '@/utils/format';
import { errorMessage } from '@/utils/userMessage';

import LogCleanupPanel from './components/LogCleanupPanel.vue';
import LogDetailDrawer from './components/LogDetailDrawer.vue';
import QueueJobsDrawer from './components/QueueJobsDrawer.vue';

defineOptions({ name: 'AdminLogs' });

type LogTab = 'activity' | 'runtime' | 'admin-logins' | 'api' | 'sms' | 'email' | 'tasks' | 'gateway';
type LogsTab = LogTab | 'schedules' | 'cleanup';
type RecordRow = Record<string, unknown>;

const route = useRoute();
const router = useRouter();
const userStore = useUserStore();
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);
const validTabs: LogsTab[] = [
  'activity',
  'runtime',
  'admin-logins',
  'api',
  'sms',
  'email',
  'tasks',
  'gateway',
  'schedules',
  'cleanup',
];
const activeTab = ref<LogsTab>(resolveRouteTab());
const scheduleLoading = ref(false);
const scheduleSourceFilter = ref<'all' | 'system' | 'third_party'>('all');
const triggeringKey = ref('');
const detailVisible = ref(false);
const currentLog = ref<RecordRow | null>(null);
const scheduleOverview = ref<Record<string, unknown>>({ tasks: [], recent_logs: [] });
// 日志清理概览与表单在 LogCleanupPanel 内部自持；父级只在切换 tab 时自增 token 触发它重新拉取
const cleanupReloadToken = ref(0);

type QueueKind = 'pending' | 'failed';
const queueDrawerVisible = ref(false);
const queueDrawerKind = ref<QueueKind>('pending');
const queueRefreshToken = ref(0);
const clearQueueDialogVisible = ref(false);
const clearQueueKind = ref<QueueKind>('pending');
const clearQueueConfirmText = ref('');
const clearingQueue = ref(false);

interface LogFilter {
  keyword: string;
  level: string;
  task_key: string;
  method: string;
  module: string;
  user_type: string;
  actor_type: string;
  status: string | number;
  phone: string;
  email: string;
  start_date: string;
  end_date: string;
  gateway: string;
  gateway_key: string;
  driver_key: string;
  plugin_id: string;
  trace_id: string;
  action: string;
  result_status: string;
}

const DEFAULT_LOG_FILTERS: LogFilter = {
  keyword: '',
  level: '',
  task_key: '',
  method: '',
  module: '',
  user_type: '',
  actor_type: '',
  status: '',
  phone: '',
  email: '',
  start_date: '',
  end_date: '',
  gateway: '',
  gateway_key: '',
  driver_key: '',
  plugin_id: '',
  trace_id: '',
  action: '',
  result_status: '',
};

// 日志中心使用单引擎 + 按 Tab 白名单动态构建筛选（fetch 内按 currentLogMeta 取参），
// 组件树数据与清理任务表单不经过引擎
const {
  filters,
  list: logRows,
  total,
  loading: logLoading,
  pagination: logPagination,
  loadList: logLoadList,
  handleSearch: handleLogSearch,
  handlePaginationChange: handleLogPageChange,
  hasActiveFilters: hasLogActiveFilters,
} = useListPage<LogFilter, RecordRow>({
  defaultFilters: DEFAULT_LOG_FILTERS,
  defaultPageSize: 20,
  immediate: false,
  afterLoad: () => {
    messageSegmentsCache.clear();
  },
  onError: (error) => Message.error(errorMessage(error, `加载${currentLogMeta.value.title}失败`)),
  fetch: (params) => {
    const requestParams: LogListParams = { page: params.page, page_size: params.page_size };
    for (const key of currentLogMeta.value.filters) {
      if (key === 'date') {
        if (String(params.start_date || '').trim()) requestParams.start_date = String(params.start_date).trim();
        if (String(params.end_date || '').trim()) requestParams.end_date = String(params.end_date).trim();
        continue;
      }
      const value = (params as unknown as Record<string, unknown>)[key];
      if (value !== '' && value !== null && value !== undefined) {
        (requestParams as Record<string, unknown>)[key] = typeof value === 'string' ? value.trim() : value;
      }
    }
    // schedules/cleanup Tab 不经过列表引擎，此处仅对日志 Tab 发请求
    return requestLogList(isLogTab(activeTab.value) ? activeTab.value : 'api', requestParams);
  },
});

const logLevelOptions = ['DEBUG', 'INFO', 'NOTICE', 'WARNING', 'ERROR', 'CRITICAL', 'ALERT', 'EMERGENCY'];
const methodOptions = ['GET', 'POST', 'PUT', 'PATCH', 'DELETE', 'OPTIONS', 'HEAD'];
const httpStatusOptions = [200, 201, 204, 400, 401, 403, 404, 422, 500].map((value) => ({
  label: String(value),
  value,
}));
const notifyStatusOptions = [
  { label: '待发送', value: 'pending' },
  { label: '发送成功', value: 'success' },
  { label: '发送失败', value: 'failed' },
];
const adminLoginStatusOptions = [
  { label: '登录成功', value: 'success' },
  { label: '登录失败', value: 'failed' },
];
const gatewayOptions = [
  { label: '支付宝', value: 'alipay' },
  { label: '微信支付', value: 'wechat' },
  { label: 'Stripe', value: 'stripe' },
  { label: '支付宝当面付（历史）', value: 'alipay_f2f' },
];
const gatewayActionOptions = [
  { label: '预下单', value: 'precreate' },
  { label: '回调通知', value: 'notify' },
  { label: '主动查询', value: 'query' },
  { label: '退款', value: 'refund' },
];
const gatewayResultOptions = [
  { label: '成功', value: 'success' },
  { label: '失败', value: 'failed' },
  { label: '处理中', value: 'pending' },
  { label: '未知', value: 'unknown' },
];
const taskLogOptions = [
  { value: 'refresh-hosting-panel-auth', label: '接口认证刷新' },
  { value: 'service-auto-renew', label: '服务自动续费' },
  { value: 'referral-release-rewards', label: '推荐奖励释放' },
  { value: 'service-lifecycle-maintenance', label: '服务生命周期维护' },
  { value: 'service-status-sync', label: '用户产品状态同步' },
  { value: 'billing-maintenance', label: '账单自动化维护' },
  { value: 'product-upstream-config-sync', label: '上游产品配置同步' },
  { value: 'coupon-campaign-dispatch', label: '优惠券活动发放' },
  { value: 'ticket-auto-close', label: '工单自动关闭' },
  { value: 'order-cleanup', label: '账单与充值清理' },
];
const logMeta: Record<LogTab, { title: string; description: string; filters: string[]; keyword: string }> = {
  activity: {
    title: '业务审计日志',
    description: '记录后台业务操作、系统事件与审计轨迹。',
    filters: ['keyword', 'module', 'actor_type', 'date'],
    keyword: '描述、操作者、模块或 IP',
  },
  runtime: {
    title: '运行日志',
    description: '查看应用运行日志、警告与错误信息。',
    filters: ['level', 'plugin_id', 'gateway_key', 'driver_key', 'trace_id', 'keyword', 'date'],
    keyword: '日志内容、插件 key 或 Trace ID',
  },
  'admin-logins': {
    title: '管理员登录日志',
    description: '记录管理员账号最近登录情况。',
    filters: ['keyword', 'date'],
    keyword: '账号、昵称、角色或 IP',
  },
  api: {
    title: 'API 日志',
    description: '审计后台与客户端接口访问情况。',
    filters: ['keyword', 'method', 'module', 'user_type', 'status', 'date'],
    keyword: '路径、模块、请求号或 IP',
  },
  sms: {
    title: '短信日志',
    description: '查看短信发送状态、请求号与失败原因。',
    filters: ['phone', 'plugin_id', 'driver_key', 'trace_id', 'keyword', 'status'],
    keyword: '搜索模板编号、请求号或内容',
  },
  email: {
    title: '邮件日志',
    description: '查看邮件发送状态、失败原因与内容摘要。',
    filters: ['email', 'plugin_id', 'driver_key', 'trace_id', 'keyword', 'status'],
    keyword: '搜索模板编号、主题或正文关键词',
  },
  tasks: {
    title: '自动任务日志',
    description: '聚合展示调度任务执行结果、错误级别和原始日志内容。',
    filters: ['task_key', 'status', 'level', 'keyword', 'date'],
    keyword: '任务名称或日志内容',
  },
  gateway: {
    title: '网关日志',
    description: '支付网关请求/响应日志，含交易号、状态与错误信息。',
    filters: ['keyword', 'gateway', 'gateway_key', 'plugin_id', 'trace_id', 'action', 'result_status', 'date'],
    keyword: '交易号、网关名、Trace ID 或错误信息',
  },
};

const baseLogColumns: Record<LogTab, TableColumnData[]> = {
  activity: [
    { dataIndex: 'time', slotName: 'time', title: '记录时间', width: 170 },
    { dataIndex: 'primary', slotName: 'primary', title: '操作者', width: 180 },
    { dataIndex: 'module', title: '模块', width: 120 },
    { dataIndex: 'action', title: '动作', width: 160, ellipsis: true },
    { dataIndex: 'message', slotName: 'message', title: '描述', width: 360 },
    { dataIndex: 'ip_address', title: 'IP', width: 140 },
    { dataIndex: 'trace_id', title: 'Trace ID', width: 170, ellipsis: true },
    { dataIndex: 'actions', slotName: 'actions', title: '操作', fixed: 'right', width: 90 },
  ],
  runtime: [
    { dataIndex: 'time', slotName: 'time', title: '记录时间', width: 170 },
    { dataIndex: 'level', slotName: 'level', title: '级别', width: 100 },
    { dataIndex: 'plugin_key', title: '插件 key / 来源', width: 120, ellipsis: true },
    { dataIndex: 'trace_id', title: 'Trace ID', width: 180, ellipsis: true },
    { dataIndex: 'message', slotName: 'message', title: '日志内容', width: 520 },
    { dataIndex: 'actions', slotName: 'actions', title: '操作', fixed: 'right', width: 90 },
  ],
  'admin-logins': [
    { dataIndex: 'primary', slotName: 'primary', title: '账号信息', width: 200 },
    { dataIndex: 'role_name', title: '角色', width: 130 },
    { dataIndex: 'status', slotName: 'status', title: '状态', width: 110 },
    { dataIndex: 'failure_reason', title: '失败原因', width: 140, ellipsis: true },
    { dataIndex: 'browser', title: '浏览器', width: 130, ellipsis: true },
    { dataIndex: 'operating_system', title: '操作系统', width: 130, ellipsis: true },
    { dataIndex: 'ip_address', title: '登录 IP', width: 150 },
    { dataIndex: 'time', slotName: 'time', title: '登录时间', width: 170 },
    { dataIndex: 'actions', slotName: 'actions', title: '操作', fixed: 'right', width: 90 },
  ],
  api: [
    { dataIndex: 'request', slotName: 'request', title: '请求', minWidth: 320 },
    { dataIndex: 'httpStatus', slotName: 'httpStatus', title: '状态码', width: 100 },
    { dataIndex: 'module', title: '模块', minWidth: 120 },
    { dataIndex: 'primary', slotName: 'primary', title: '调用端', minWidth: 160 },
    { dataIndex: 'ip_address', title: 'IP', minWidth: 140 },
    { dataIndex: 'time', slotName: 'time', title: '记录时间', width: 170 },
    { dataIndex: 'actions', slotName: 'actions', title: '操作', fixed: 'right', width: 90 },
  ],
  sms: [
    { dataIndex: 'id', title: 'ID', width: 72 },
    { dataIndex: 'primary', slotName: 'primary', title: '接收信息', width: 200 },
    { dataIndex: 'template_code', title: '模板编号', width: 116, ellipsis: true },
    { dataIndex: 'message', slotName: 'message', title: '内容摘要', width: 240 },
    { dataIndex: 'status', slotName: 'status', title: '状态', width: 100 },
    { dataIndex: 'driver_key', title: '驱动 key', width: 112, ellipsis: true },
    { dataIndex: 'trace_id', title: 'Trace ID', width: 150, ellipsis: true },
    { dataIndex: 'request_id', title: '请求号', width: 150, ellipsis: true },
    { dataIndex: 'error', slotName: 'error', title: '错误信息', width: 190 },
    { dataIndex: 'time', slotName: 'time', title: '创建时间', width: 156 },
    { dataIndex: 'actions', slotName: 'actions', title: '操作', fixed: 'right', width: 80 },
  ],
  email: [
    { dataIndex: 'id', title: 'ID', width: 72 },
    { dataIndex: 'primary', slotName: 'primary', title: '收件信息', width: 200 },
    { dataIndex: 'template_code', title: '模板编号', width: 116, ellipsis: true },
    { dataIndex: 'subject', title: '主题', width: 200, ellipsis: true },
    { dataIndex: 'message', slotName: 'message', title: '正文摘要', width: 240 },
    { dataIndex: 'status', slotName: 'status', title: '状态', width: 100 },
    { dataIndex: 'driver_key', title: '驱动 key', width: 112, ellipsis: true },
    { dataIndex: 'trace_id', title: 'Trace ID', width: 150, ellipsis: true },
    { dataIndex: 'error', slotName: 'error', title: '错误信息', width: 190 },
    { dataIndex: 'time', slotName: 'time', title: '创建时间', width: 156 },
    { dataIndex: 'actions', slotName: 'actions', title: '操作', fixed: 'right', width: 80 },
  ],
  tasks: [
    { dataIndex: 'time', slotName: 'time', title: '记录时间', width: 170 },
    { dataIndex: 'primary', slotName: 'primary', title: '任务', width: 220 },
    { dataIndex: 'status', slotName: 'status', title: '状态', width: 110 },
    { dataIndex: 'level', slotName: 'level', title: '级别', width: 100 },
    { dataIndex: 'duration_ms', title: '耗时(ms)', width: 110, align: 'right' },
    { dataIndex: 'message', slotName: 'message', title: '摘要', width: 360 },
    { dataIndex: 'actions', slotName: 'actions', title: '操作', fixed: 'right', width: 90 },
  ],
  gateway: [
    { dataIndex: 'time', slotName: 'time', title: '记录时间', width: 170 },
    { dataIndex: 'gateway', slotName: 'gateway', title: '网关', width: 110 },
    { dataIndex: 'gateway_key', title: '业务 key', width: 120, ellipsis: true },
    { dataIndex: 'action', title: '操作', width: 110 },
    { dataIndex: 'out_trade_no', title: '商户单号', width: 180, ellipsis: true },
    { dataIndex: 'trade_no', title: '交易号', width: 180, ellipsis: true },
    { dataIndex: 'trace_id', title: 'Trace ID', width: 170, ellipsis: true },
    { dataIndex: 'result_status', slotName: 'result_status', title: '结果', width: 90 },
    { dataIndex: 'error_msg', title: '错误信息', width: 150, ellipsis: true },
    { dataIndex: 'actions', slotName: 'actions', title: '操作', fixed: 'right', width: 90 },
  ],
};
const scheduleColumns: TableColumnData[] = [
  { dataIndex: 'task', slotName: 'task', title: '任务名称', minWidth: 260 },
  { dataIndex: 'cycle', slotName: 'cycle', title: '刷新周期', minWidth: 180 },
  { dataIndex: 'last', slotName: 'last', title: '最后执行', width: 170 },
  { dataIndex: 'level', slotName: 'level', title: '状态', width: 110 },
  { dataIndex: 'next', slotName: 'next', title: '下次执行', width: 170 },
  { dataIndex: 'actions', slotName: 'actions', title: '操作', fixed: 'right', width: 120 },
];
const currentLogMeta = computed(() => (isLogTab(activeTab.value) ? logMeta[activeTab.value] : logMeta.api));
const logTableColumns = computed(() => (isLogTab(activeTab.value) ? baseLogColumns[activeTab.value] : []));
const isTextLog = computed(() => activeTab.value === 'runtime' || activeTab.value === 'tasks');
const keywordPlaceholder = computed(() => currentLogMeta.value.keyword);
const statusPlaceholder = computed(() => {
  if (activeTab.value === 'api') return '全部状态码';
  if (activeTab.value === 'tasks') return '全部任务状态';
  if (activeTab.value === 'admin-logins') return '全部登录结果';
  return '全部发送状态';
});
const taskStatusOptions = [
  { label: '成功', value: 'success' },
  { label: '失败', value: 'failed' },
  { label: '跳过', value: 'skipped' },
];
const statusOptions = computed(() => {
  if (activeTab.value === 'api') return httpStatusOptions;
  if (activeTab.value === 'tasks') return taskStatusOptions;
  if (activeTab.value === 'admin-logins') return adminLoginStatusOptions;
  return notifyStatusOptions;
});
const drawerSize = computed(() => (isMobile.value ? '100%' : '700px'));
const scheduleTasks = computed(() => asArray(scheduleOverview.value.tasks));
const scheduleSystemTasks = computed(() =>
  scheduleTasks.value.filter((task) => scheduleTaskSourceType(task) === 'system'),
);
const scheduleThirdPartyTasks = computed(() =>
  scheduleTasks.value.filter((task) => scheduleTaskSourceType(task) === 'third_party'),
);
const scheduleSourceOptions = computed(() => [
  { label: `全部 ${scheduleTasks.value.length}`, value: 'all' },
  { label: `系统 ${scheduleSystemTasks.value.length}`, value: 'system' },
  { label: `第三方 ${scheduleThirdPartyTasks.value.length}`, value: 'third_party' },
]);
const scheduleTaskGroups = computed(() => [
  {
    key: 'system',
    title: '系统任务',
    description: '核心自动化',
    theme: 'primary' as const,
    tasks: scheduleSystemTasks.value,
  },
  {
    key: 'third_party',
    title: '第三方任务',
    description: '插件 / Addon / Hook',
    theme: 'warning' as const,
    tasks: scheduleThirdPartyTasks.value,
  },
]);
const visibleScheduleTaskGroups = computed(() => {
  if (scheduleSourceFilter.value === 'all') return scheduleTaskGroups.value;
  return scheduleTaskGroups.value.filter((group) => group.key === scheduleSourceFilter.value);
});
const scheduleEnvironment = computed(() => toRecord(scheduleOverview.value.environment));
const scheduleMutex = computed(() => toRecord(scheduleEnvironment.value.schedule_mutex));
const scheduleAutomationConfig = computed(() => toRecord(scheduleEnvironment.value.automation_config));
const scheduleEnvAlerts = computed(() => {
  const env = scheduleEnvironment.value;
  if (Object.keys(env).length === 0) return [];
  const alerts: Array<{
    key: string;
    label: string;
    value: string;
    detail?: string;
    theme: 'success' | 'warning' | 'danger';
    actions?: 'queue';
    queueKind?: QueueKind;
  }> = [];

  const mutex = scheduleMutex.value;
  const mutexEnabled = Boolean(mutex.enabled);
  alerts.push({
    key: 'mutex',
    label: '调度互斥',
    value: mutexEnabled ? '已启用' : '降级中',
    detail: mutexEnabled
      ? String(mutex.mode || 'without_overlapping')
      : `${mutex.reason || '未知原因'}（${mutex.cache_store || '未知缓存'}/${mutex.os_family || '未知系统'}）`,
    theme: mutexEnabled ? 'success' : 'warning',
  });

  const businessQueue = String(env.business_queue || '');
  const backupQueue = String(env.backup_queue || '');
  const automationQueue = String(env.automation_queue || '');
  if (businessQueue && automationQueue) {
    alerts.push({
      key: 'queue_isolation',
      label: '队列隔离',
      value: '业务、备份与定时已分离',
      // 备份队列独立成组后可回填该槽位是否已生效，避免备份与业务抢同一队列时被误判为已隔离
      detail: backupQueue
        ? `业务：${businessQueue}；备份：${backupQueue}；定时：${automationQueue}`
        : `业务：${businessQueue}；定时：${automationQueue}`,
      theme: 'success',
    });
  }

  const pendingJobs = env.pending_jobs;
  if (typeof pendingJobs === 'number') {
    alerts.push({
      key: 'pending_jobs',
      label: '待处理任务',
      value: String(pendingJobs),
      detail: env.queue_runtime_mode ? `队列模式：${env.queue_runtime_mode}` : undefined,
      theme: pendingJobs > 50 ? 'danger' : pendingJobs > 10 ? 'warning' : 'success',
      actions: 'queue',
      queueKind: 'pending',
    });
  }

  const failedJobs = env.failed_jobs;
  if (typeof failedJobs === 'number') {
    alerts.push({
      key: 'failed_jobs',
      label: '失败队列任务',
      value: String(failedJobs),
      detail: failedJobs > 0 ? 'failed_jobs 表累计失败记录，建议排查后重试或清理' : undefined,
      theme: failedJobs > 0 ? 'danger' : 'success',
      actions: 'queue',
      queueKind: 'failed',
    });
  }

  const automationStatus = String(scheduleAutomationConfig.value.status || 'loaded');
  if (automationStatus !== 'loaded') {
    alerts.push({
      key: 'automation_config',
      label: '自动化配置',
      value: automationStatus === 'fallback_default' ? '回退默认' : automationStatus,
      detail: String(scheduleAutomationConfig.value.fallback_reason || '配置读取失败'),
      theme: 'warning',
    });
  }

  return alerts;
});
const canViewSchedules = computed(() => hasPermission(AdminPermissions.SCHEDULE_VIEW));
const canTriggerSchedules = computed(() => hasPermission(AdminPermissions.SCHEDULE_TRIGGER));
const canManageQueueJobs = computed(() => hasPermission(AdminPermissions.SCHEDULE_QUEUE_MANAGE));
const canManageLogCleanup = computed(() => hasPermission(AdminPermissions.LOG_MANAGE));

// 11 条日志路由共用本组件，原先只能靠左侧菜单切换子视图，页内没有任何可见的切换入口
// （审查报告 P2-7）。这里按菜单的三个分组把 10 个子视图排成一行 tab：
// 运行访问（业务审计/运行/API/管理员登录/网关）、通知日志（短信/邮件）、任务维护（自动任务/定时任务/日志清理）。
// 分组之间用 .tab-group-first 画一条竖分隔线（样式早已在 index.less 预留但无消费方）。
interface LogTabOption {
  value: LogsTab;
  label: string;
  /** 该 tab 是否为分组首项，模板据此加 .tab-group-first 画竖分隔线 */
  groupStart?: boolean;
}

const logTabOptions = computed<LogTabOption[]>(() => {
  const options: LogTabOption[] = [
    { value: 'activity', label: '业务审计' },
    { value: 'runtime', label: '运行日志' },
    { value: 'api', label: 'API 日志' },
    { value: 'admin-logins', label: '管理员登录' },
    { value: 'gateway', label: '网关日志' },
    { value: 'sms', label: '短信日志', groupStart: true },
    { value: 'email', label: '邮件日志' },
    { value: 'tasks', label: '自动任务', groupStart: true },
  ];
  // 定时任务路由的 meta.permission 是 SCHEDULE_VIEW，无权限时不该出现在 tab 里（点了只会被踢到 403）
  if (canViewSchedules.value) {
    options.push({ value: 'schedules', label: '定时任务' });
  }
  options.push({ value: 'cleanup', label: '日志清理' });
  return options;
});
const queueDrawerSize = computed(() => (isMobile.value ? '100%' : '960px'));
const clearQueueDialogTitle = computed(() => (clearQueueKind.value === 'pending' ? '清空待处理队列' : '清空失败队列'));
const clearQueueDialogHint = computed(() =>
  clearQueueKind.value === 'pending'
    ? '将删除 jobs 表中的全部待处理任务，任务不会再次执行，删除后无法恢复。'
    : '将清空 failed_jobs 表中的全部失败记录，删除后无法恢复。',
);
function resolveTabValue(value: unknown): LogsTab | null {
  const tab = Array.isArray(value) ? value[0] : value;
  return validTabs.includes(tab as LogsTab) ? (tab as LogsTab) : null;
}

function resolveRouteTab(): LogsTab {
  return resolveTabValue(route.query.tab) || resolveTabValue(route.meta.logTab) || 'api';
}

// tab 到路由 path 的映射：每个子视图都有独立路由（system.ts 的 logs/*），
// 切 tab 走 router.replace 复用既有的 watch（下方 watch 负责重置筛选 + 重新拉取），
// 不在模板里重复一遍加载逻辑。替换而非 push：页内切换不该新增浏览器历史。
const logTabPath: Record<LogsTab, string> = {
  activity: '/admin/logs/activity',
  runtime: '/admin/logs/runtime',
  'admin-logins': '/admin/logs/admin-logins',
  api: '/admin/logs/api',
  sms: '/admin/logs/sms',
  email: '/admin/logs/email',
  tasks: '/admin/logs/tasks',
  gateway: '/admin/logs/gateway',
  schedules: '/admin/logs/schedules',
  cleanup: '/admin/logs/cleanup',
};

function handleTabChange(value: unknown) {
  const tab = resolveTabValue(value);
  if (!tab || tab === activeTab.value) return;
  // 不带 query：切 tab 等于换筛选上下文，沿用旧 tab 的查询条件会串味
  void router.replace({ path: logTabPath[tab] });
}

function isLogTab(value: LogsTab): value is LogTab {
  return ['activity', 'runtime', 'admin-logins', 'api', 'sms', 'email', 'tasks', 'gateway'].includes(value);
}

function showFilter(name: string) {
  return currentLogMeta.value.filters.includes(name);
}

function refreshCurrentTab() {
  if (isLogTab(activeTab.value)) return logLoadList();
  if (activeTab.value === 'schedules') return loadScheduleOverview();
  // 清理面板自持加载，父级只递增 token 通知它重新拉取
  cleanupReloadToken.value += 1;
  return undefined;
}

function applyRouteFilterQuery() {
  for (const key of currentLogMeta.value.filters) {
    if (key === 'date') continue;
    const queryValue = route.query[key];
    if (queryValue === undefined) continue;

    const normalizedValue = Array.isArray(queryValue) ? queryValue[0] : queryValue;
    if (normalizedValue !== null && key in filters) {
      (filters as unknown as Record<string, string | number>)[key] = String(normalizedValue);
    }
  }
}

function requestLogList(tab: LogTab, params: LogListParams): Promise<PaginatedList> {
  const map = {
    activity: adminApi.logs.activity,
    runtime: adminApi.logs.runtime,
    'admin-logins': adminApi.logs.adminLogins,
    api: adminApi.logs.api,
    sms: adminApi.logs.sms,
    email: adminApi.logs.email,
    tasks: adminApi.logs.tasks,
    gateway: adminApi.logs.gateway,
  };
  return map[tab](params);
}

function resetLogFilters(shouldLoad = true) {
  Object.assign(filters, DEFAULT_LOG_FILTERS);
  logPagination.page = 1;
  if (shouldLoad && isLogTab(activeTab.value)) logLoadList();
}

async function loadScheduleOverview() {
  if (!canViewSchedules.value) return;
  scheduleLoading.value = true;
  try {
    scheduleOverview.value = { ...(await adminApi.schedules.overview()) };
  } catch (error) {
    scheduleOverview.value = { tasks: [], recent_logs: [] };
    Message.error(errorMessage(error, '定时任务状态加载失败'));
  } finally {
    scheduleLoading.value = false;
  }
}

function openQueueJobs(kind: QueueKind | undefined) {
  queueDrawerKind.value = kind === 'failed' ? 'failed' : 'pending';
  queueDrawerVisible.value = true;
}

function openClearQueue(kind: QueueKind | undefined) {
  if (!canManageQueueJobs.value) {
    Message.warning('当前账号缺少 schedule.queue_manage 权限');
    return;
  }
  clearQueueKind.value = kind === 'failed' ? 'failed' : 'pending';
  clearQueueConfirmText.value = '';
  clearQueueDialogVisible.value = true;
}

async function confirmClearQueue() {
  const confirmText = clearQueueConfirmText.value.trim();
  if (confirmText !== '立即清空') {
    Message.warning('确认文本必须为 立即清空');
    return;
  }
  clearingQueue.value = true;
  try {
    const response = await adminApi.schedules.clearQueueJobs(clearQueueKind.value, confirmText);
    const detail = (response as { detail?: { queue?: { deleted_count?: number } } }).detail;
    const deletedCount = Number(detail?.queue?.deleted_count || 0);
    const kindLabel = clearQueueKind.value === 'pending' ? '待处理队列' : '失败队列';
    Message.success(`${kindLabel}已清空，共删除 ${deletedCount} 条任务`);
    clearQueueDialogVisible.value = false;
    clearQueueConfirmText.value = '';
    queueRefreshToken.value += 1;
    await loadScheduleOverview();
  } catch (error) {
    Message.error(errorMessage(error, '队列清空失败'));
  } finally {
    clearingQueue.value = false;
  }
}

async function triggerTask(row: RecordRow) {
  if (!canTriggerSchedules.value) {
    Message.warning('当前账号缺少 schedule.trigger 权限');
    return;
  }

  const task = String(row.key || '');
  if (!task) return;
  triggeringKey.value = task;
  try {
    const response = await adminApi.schedules.trigger({ task });
    const modeText =
      {
        sync: '同步执行',
        after_response: '后台立即执行',
        queue: '已进入队列',
      }[String(response.execution_mode || '').toLowerCase()] || '已提交执行';
    Message.success(`${fieldValue(row.title || row.key)}${modeText}`);
    await loadScheduleOverview();
  } catch (error) {
    Message.error(errorMessage(error, `${fieldValue(row.title || row.key)}执行失败`));
  } finally {
    triggeringKey.value = '';
  }
}

const detailRequestSeq = ref(0);

async function openDetail(row: RecordRow) {
  currentLog.value = row as RecordRow;
  detailVisible.value = true;
  const seq = ++detailRequestSeq.value;

  if (!isLogTab(activeTab.value) || row.id === undefined || row.id === null || row.id === '') {
    return;
  }

  try {
    const detail = await adminApi.logs.detail(activeTab.value, row.id as string | number);
    if (seq !== detailRequestSeq.value) return;
    currentLog.value = { ...(row as RecordRow), ...detail };
  } catch (error) {
    if (seq !== detailRequestSeq.value) return;
    Message.error(errorMessage(error, '加载日志详情失败'));
  }
}

function closeDetailDrawer() {
  detailRequestSeq.value += 1;
  detailVisible.value = false;
  currentLog.value = null;
}

function primaryTitle(row: RecordRow) {
  if (activeTab.value === 'admin-logins') return fieldValue(row.admin_username);
  if (activeTab.value === 'api') return fieldValue(row.actor_name || userTypeLabel(row.user_type));
  if (activeTab.value === 'activity') return fieldValue(row.actor_name || userTypeLabel(row.actor_type));
  if (activeTab.value === 'sms') return fieldValue(row.phone);
  if (activeTab.value === 'email') return fieldValue(row.to_email);
  if (activeTab.value === 'tasks') return fieldValue(row.task_title || row.task_key);
  return fieldValue(row.id);
}

function primarySubText(row: RecordRow) {
  if (activeTab.value === 'admin-logins') return fieldValue(row.admin_nickname || row.actor_name || '未设置昵称');
  if (activeTab.value === 'api') return userTypeLabel(row.user_type);
  if (activeTab.value === 'activity')
    return fieldValue(row.subject_type ? `${row.subject_type} #${row.subject_id ?? ''}` : '');
  if (activeTab.value === 'sms' || activeTab.value === 'email') return `发送时间：${formatDate(row.sent_at)}`;
  if (activeTab.value === 'tasks') return fieldValue(row.task_key);
  return '';
}

function messageText(row: RecordRow) {
  if (activeTab.value === 'email') return contentPreview(row.content);
  return fieldValue(row.message || row.content);
}

function messageTag(row: RecordRow): string {
  const text = messageText(row);
  const match = text.match(/^\[([^\]]+)\]/);
  return match ? match[1] : '';
}

function messageBody(row: RecordRow): string {
  const text = messageText(row);
  return text.replace(/^\[[^\]]+\]\s*/, '');
}

type MessageSegment = { type: 'text'; text: string } | { type: 'id'; label: string; id: string };

const ID_PATTERNS: Array<{ label: string; regex: RegExp }> = [
  { label: 'Invoice ID', regex: /Invoice\s*ID\s*[:：]\s*(\d+)/gi },
  { label: 'Order ID', regex: /Order\s*ID\s*[:：]\s*(\d+)/gi },
  { label: 'Host ID', regex: /Host\s*ID\s*[:：]\s*(\d+)/gi },
  { label: 'User ID', regex: /User\s*ID\s*[:：]\s*(\d+)/gi },
  { label: 'Service ID', regex: /Service\s*ID\s*[:：]\s*(\d+)/gi },
  { label: 'Ticket ID', regex: /Ticket\s*ID\s*[:：]\s*(\d+)/gi },
  { label: 'Payment ID', regex: /Payment\s*ID\s*[:：]\s*(\d+)/gi },
  { label: 'Product ID', regex: /Product\s*ID\s*[:：]\s*(\d+)/gi },
  { label: 'Supplier ID', regex: /Supplier\s*ID\s*[:：]\s*(\d+)/gi },
  { label: 'Admin ID', regex: /Admin\s*ID\s*[:：]\s*(\d+)/gi },
  { label: 'Transaction ID', regex: /Transaction\s*ID\s*[:：]\s*(\d+)/gi },
];

const messageSegmentsCache = new Map<string, MessageSegment[]>();

function parseMessageSegments(row: RecordRow): MessageSegment[] {
  const text = messageBody(row);
  if (!text) return [{ type: 'text', text: '-' }];

  const cached = messageSegmentsCache.get(text);
  if (cached) return cached;

  const matches: Array<{ index: number; end: number; label: string; id: string }> = [];

  for (const pattern of ID_PATTERNS) {
    pattern.regex.lastIndex = 0;
    let match: RegExpExecArray | null = pattern.regex.exec(text);
    while (match !== null) {
      matches.push({
        index: match.index,
        end: match.index + match[0].length,
        label: pattern.label,
        id: match[1],
      });
      match = pattern.regex.exec(text);
    }
  }

  let segments: MessageSegment[];
  if (matches.length === 0) {
    segments = [{ type: 'text', text }];
  } else {
    matches.sort((a, b) => a.index - b.index);

    segments = [];
    let cursor = 0;

    for (const m of matches) {
      if (m.index > cursor) {
        segments.push({ type: 'text', text: text.slice(cursor, m.index) });
      }
      segments.push({ type: 'id', label: m.label, id: m.id });
      cursor = m.end;
    }

    if (cursor < text.length) {
      segments.push({ type: 'text', text: text.slice(cursor) });
    }
  }

  messageSegmentsCache.set(text, segments);
  return segments;
}

function copyId(label: string, id: string) {
  const value = `${label}:${id}`;
  void copyToClipboard(value, `已复制 ${value}`);
  const routePath = routeForIdSegment(label, id);
  if (routePath) {
    router.push(routePath);
  }
}

function idSegmentTitle(seg: Extract<MessageSegment, { type: 'id' }>) {
  return routeForIdSegment(seg.label, seg.id)
    ? `点击复制并跳转 ${seg.label}:${seg.id}`
    : `点击复制 ${seg.label}:${seg.id}`;
}

function routeForIdSegment(label: string, id: string) {
  const cleanId = String(id || '').trim();
  if (!cleanId) return '';
  // 仅保留目标页会消费参数的跳转；Host/Service/Product 目标页不读 query，避免空转
  const routes: Record<string, string> = {
    'Order ID': `/admin/finance/orders/${cleanId}`,
    'User ID': `/admin/users/${cleanId}`,
    'Ticket ID': `/admin/ticket-conversations/${cleanId}`,
  };
  return routes[label] || '';
}

function statusLabel(status: unknown) {
  if (activeTab.value === 'admin-logins') {
    const key = String(status || '').toLowerCase();
    if (key === 'success') return '登录成功';
    if (key === 'failed') return '登录失败';
    return sourceLabel(status);
  }
  const statusKey = String(status || '').toLowerCase();
  if (activeTab.value === 'tasks') {
    return String({ success: '成功', failed: '失败', skipped: '跳过' }[statusKey] || fieldValue(status));
  }
  return String({ success: '发送成功', failed: '发送失败', pending: '待发送' }[statusKey] || fieldValue(status));
}

function statusValue(row: RecordRow) {
  return activeTab.value === 'admin-logins' ? row.status || row.source : row.status;
}

/** 为移动端卡片提取状态值（兼容多种日志类型） */
function logStatusValue(row: RecordRow) {
  if (activeTab.value === 'admin-logins') return row.status || row.source;
  if (row.result_status) return row.result_status;
  return row.status;
}

/** 为移动端卡片提取核心消息文本 */
function logCardMessage(row: RecordRow) {
  const text = messageText(row);
  if (text) {
    const cleaned = String(text).replace(/\n+/g, ' ').trim();
    return cleaned.length > 160 ? `${cleaned.slice(0, 160)}…` : cleaned;
  }
  return primaryTitle(row) || primarySubText(row) || '-';
}

// 语义色 → Arco Tag 色名（success/warning/danger 为 shared/statusConfig 的框架无关语义）
const ARCO_TAG_COLOR: Record<string, string> = {
  success: 'green',
  warning: 'orange',
  danger: 'red',
  primary: 'arcoblue',
  info: 'gray',
  default: undefined as unknown as string,
};

function alertColor(theme: unknown) {
  return ARCO_TAG_COLOR[String(theme || '')] || undefined;
}

function statusColor(status: unknown) {
  if (activeTab.value === 'admin-logins') {
    const key = String(status || '').toLowerCase();
    if (key === 'success') return 'green';
    if (key === 'failed') return 'red';
    return ['operation_log', 'activity_log'].includes(String(status)) ? 'green' : 'orange';
  }
  return (
    {
      success: 'green',
      failed: 'red',
      pending: 'orange',
      skipped: 'orange',
    }[String(status || '').toLowerCase()] || undefined
  );
}

function levelColor(level: unknown) {
  return (
    {
      DEBUG: undefined as unknown as string,
      INFO: 'green',
      NOTICE: 'arcoblue',
      WARNING: 'orange',
      ERROR: 'red',
      CRITICAL: 'red',
      ALERT: 'red',
      EMERGENCY: 'red',
      SUCCESS: 'green',
    }[String(level || '').toUpperCase()] || undefined
  );
}

function httpStatusColor(status: unknown) {
  const code = Number(status || 0);
  if (code >= 500) return 'red';
  if (code >= 400) return 'orange';
  if (code >= 200) return 'green';
  return undefined;
}

function userTypeLabel(value: unknown) {
  return (
    {
      admin: '管理员',
      client: '客户',
      guest: '访客',
    }[String(value || '').toLowerCase()] || '系统'
  );
}

function sourceLabel(value: unknown) {
  return (
    {
      activity_log: '活动日志',
      operation_log: '操作日志',
      admin_snapshot: '账号快照',
      admin_login_log: '登录日志',
    }[String(value || '').toLowerCase()] || '未知来源'
  );
}

function hasPermission(permission: string) {
  const permissions = userStore.userInfo?.permissions || [];
  return hasPermissionInList(permissions, permission);
}

function formatDate(value: unknown) {
  return formatDateTime(value);
}

function asArray(value: unknown): RecordRow[] {
  return Array.isArray(value) ? (value as RecordRow[]) : [];
}

function scheduleTaskSourceType(row: RecordRow) {
  return String(row.source_type || '').trim() === 'third_party' ? 'third_party' : 'system';
}

function scheduleTaskSourceTheme(row: RecordRow) {
  return scheduleTaskSourceType(row) === 'third_party' ? 'warning' : 'primary';
}

function contentPreview(value: unknown) {
  const text = String(value ?? '')
    .replace(/<style[\s\S]*?<\/style>/gi, ' ')
    .replace(/<script[\s\S]*?<\/script>/gi, ' ')
    .replace(/<[^>]+>/g, ' ')
    .replace(/&nbsp;/gi, ' ')
    .replace(/\s+/g, ' ')
    .trim();
  if (!text) return '-';
  return text.length > 96 ? `${text.slice(0, 96)}…` : text;
}

function gatewayResultStatusLabel(value: unknown) {
  return (
    {
      success: '成功',
      failed: '失败',
      pending: '处理中',
    }[String(value || '').toLowerCase()] ||
    fieldValue(value) ||
    '未知'
  );
}

function gatewayLabel(value: unknown) {
  const key = String(value || '').toLowerCase();
  return gatewayOptions.find((item) => item.value === key)?.label || fieldValue(value);
}

function gatewayResultStatusColor(value: unknown) {
  return (
    {
      success: 'green',
      failed: 'red',
      pending: 'orange',
    }[String(value || '').toLowerCase()] || undefined
  );
}

function formatScheduleCycle(row: RecordRow) {
  const expression = String(row.expression || '').trim();
  if (!expression) return '--';
  if (expression === '* * * * *') return '每 1 分钟';
  if (expression === '0 * * * *') return '每 1 小时';
  const everyMinutesMatch = expression.match(/^\*\/(\d+) \* \* \* \*$/);
  if (everyMinutesMatch) return `每 ${everyMinutesMatch[1]} 分钟`;
  const fixedMinuteHourlyMatch = expression.match(/^(\d{1,2}) \* \* \* \*$/);
  if (fixedMinuteHourlyMatch) return `每小时第 ${fixedMinuteHourlyMatch[1]} 分钟`;
  const dailyMatch = expression.match(/^(\d{1,2}) (\d{1,2}) \* \* \*$/);
  if (dailyMatch) return `每天 ${String(dailyMatch[2]).padStart(2, '0')}:${String(dailyMatch[1]).padStart(2, '0')}`;
  return '自定义周期';
}

watch(
  () => [route.path, route.query.tab, route.meta.logTab],
  () => {
    // 本页 meta.keepAlive === false 不参与缓存，但仍会被其它页面的路由变化唤醒：
    // 不限定在本模块路由内时，离开日志后会按目标页 meta 解析出另一个 tab 并重新拉日志。
    // 日志各 tab 都落在 /admin/logs* 路径下（含 AdminScheduleTasks 的 /admin/logs/schedules），
    // 用路径前缀判断，避免再维护一份路由名白名单。
    if (!String(route.path || '').startsWith('/admin/logs')) return;
    const nextTab = resolveRouteTab();
    if (nextTab === activeTab.value) return;
    activeTab.value = nextTab;
    resetLogFilters(false);
    applyRouteFilterQuery();
    refreshCurrentTab();
  },
);

onMounted(() => {
  applyRouteFilterQuery();
  refreshCurrentTab();
});
</script>
