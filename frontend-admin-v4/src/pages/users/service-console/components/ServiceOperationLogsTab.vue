<template>
  <!-- 操作日志 tab 是服务控制台详情卡内的页签，不能套 ListPageLayout（会形成卡片套卡片）。
       结构：筛选行 → 表格（原生分页）→ 详情弹窗，三态由表格原生 loading + #empty 承担。 -->
  <section class="console-tab-section">
    <a-form :model="state.filters" layout="inline" class="console-tab-filterbar" @submit.prevent>
      <a-form-item>
        <a-select
          v-model="state.filters.category"
          allow-clear
          placeholder="操作分类"
          class="console-tab-filter"
          @change="search"
        >
          <a-option v-for="option in categoryOptions" :key="option.value" :label="option.label" :value="option.value" />
        </a-select>
      </a-form-item>
      <a-form-item>
        <a-input
          v-model="state.filters.keyword"
          allow-clear
          placeholder="搜索操作说明"
          class="console-toolbar__search"
          @press-enter="search"
          @clear="search"
        />
      </a-form-item>
      <a-form-item>
        <a-button type="outline" @click="search">查询</a-button>
        <a-button class="console-tab-filterbar__reset" @click="resetFilters">重置</a-button>
      </a-form-item>
    </a-form>
    <div class="console-table-scroll">
      <a-table
        row-key="id"
        :data="state.list"
        :columns="columns"
        :loading="state.loading"
        :pagination="pagination"
        aria-label="服务操作日志列表"
        @page-change="(page: number) => handlePageChange({ current: page, pageSize: pagination.pageSize } as any)"
      >
        <template #empty>
          <a-empty :description="state.loading ? '加载中…' : hasActiveFilters ? '未找到匹配结果' : '暂无操作日志'" />
        </template>
        <template #logTime="{ record }">{{ formatDateTime(record.created_at) }}</template>
        <template #logCategory="{ record }">
          <a-tag v-if="record.category_label" color="gray">{{ record.category_label }}</a-tag>
          <span v-else>-</span>
        </template>
        <template #logActor="{ record }">
          <div class="console-actor">
            <span>{{ fieldValue(record.actor_name || record.actor_label) }}</span>
            <span v-if="record.actor_type === 'admin'" class="console-actor__badge">管理员</span>
          </div>
        </template>
        <template #logOperation="{ record }">
          <a-button size="small" type="primary" @click="openDetail(record)">详情</a-button>
        </template>
      </a-table>
    </div>

    <a-modal v-model:visible="detailVisible" title="操作详情" width="min(560px, calc(100vw - 32px))" :footer="false">
      <div class="console-log-detail">
        <div class="console-log-detail__summary">{{ detailRow.summary || '-' }}</div>
        <div v-if="detailItems.length" class="console-log-detail__items">
          <div v-for="item in detailItems" :key="item.label" class="console-log-detail__item">
            <span>{{ item.label }}</span>
            <strong>{{ item.value }}</strong>
          </div>
        </div>
        <a-empty v-else description="暂无更多详情" />
      </div>
    </a-modal>
  </section>
</template>
<script setup lang="ts">
import type { TableColumnData } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { computed, onMounted, reactive, ref } from 'vue';

import type { PageParams } from '@/api/user';
import { userApi } from '@/api/user';
import { COMPACT_PAGE_SIZE_OPTIONS } from '@/constants/pagination';
import { fieldValue, formatDateTime } from '@/utils/format';
import { errorMessage } from '@/utils/userMessage';

type Row = Record<string, any>;

interface TabPageState {
  loading: boolean;
  list: Row[];
  total: number;
  page: number;
  pageSize: number;
  filters: Record<string, string>;
}

const props = defineProps<{ userId: number | string; serviceId: number | string }>();

/** 操作分类与后端 ServiceTransformService::OPERATION_CATEGORY_LABELS 一一对应。 */
const categoryOptions = [
  { label: '电源管理', value: 'power' },
  { label: '密码重置', value: 'password' },
  { label: '重装系统', value: 'reinstall' },
  { label: '续费管理', value: 'renew' },
  { label: '规格升级', value: 'upgrade' },
  { label: '端口转发', value: 'nat_forwarding' },
  { label: '安全组', value: 'security_group' },
  { label: '安全组规则', value: 'security_rule' },
  { label: 'VNC远程', value: 'vnc' },
  { label: '实例变更', value: 'service' },
];

const state = reactive<TabPageState>({
  loading: false,
  list: [],
  total: 0,
  page: 1,
  pageSize: 10,
  filters: { category: '', keyword: '' },
});

// 空态文案区分「未筛选但无数据」与「筛选后无匹配」（docs/DESIGN.md 术语表）
const hasActiveFilters = computed(() => Boolean(state.filters.category) || Boolean(state.filters.keyword));

const columns: TableColumnData[] = [
  // 列宽收敛：时间/操作人 180→170、分类 120→110、IP 保持 150（IPv4 下限）、
  // 说明为唯一弹性列吸收余量；「详情」按钮需 92px，90 会把按钮贴死单元格边缘。
  { title: '时间', dataIndex: 'logTime', width: 170, slotName: 'logTime' },
  { title: '动作', dataIndex: 'action_label', width: 160 },
  { title: '分类', dataIndex: 'logCategory', width: 110, slotName: 'logCategory' },
  { title: '说明', dataIndex: 'summary', width: 260, ellipsis: true, tooltip: true },
  { title: '操作人', dataIndex: 'logActor', width: 170, slotName: 'logActor' },
  { title: 'IP', dataIndex: 'ip_address', width: 150 },
  { title: '详情', dataIndex: 'logOperation', width: 100, slotName: 'logOperation' },
];

const pagination = computed(() => ({
  current: state.page,
  pageSize: state.pageSize,
  total: state.total,
  pageSizeOptions: COMPACT_PAGE_SIZE_OPTIONS,
  showJumper: true,
}));

/** 列表请求序号，用于丢弃过期响应 */
let requestSeq = 0;

const detailVisible = ref(false);
const detailRow = ref<Row>({});
const detailItems = computed<Array<{ label: string; value: string }>>(() => {
  const items = detailRow.value?.detail_items;
  return Array.isArray(items) ? items : [];
});

async function load() {
  const currentSeq = ++requestSeq;
  state.loading = true;
  try {
    const params: PageParams = {
      category: state.filters.category,
      keyword: state.filters.keyword.trim(),
      page: state.page,
      page_size: state.pageSize,
    };
    const response = await userApi.serviceOperationLogs(props.userId, props.serviceId, params);
    if (currentSeq !== requestSeq) return;
    state.list = Array.isArray(response.list) ? response.list : [];
    state.total = Number(response.total || 0);
    state.page = Number(response.page || state.page);
    state.pageSize = Number(response.page_size || state.pageSize);
  } catch (error) {
    if (currentSeq !== requestSeq) return;
    Message.error(errorMessage(error, '加载操作日志失败'));
  } finally {
    if (currentSeq === requestSeq) state.loading = false;
  }
}

function search() {
  state.page = 1;
  load();
}

/** 重置筛选并重新拉取；提交式筛选必须成对提供「查询/重置」（docs/DESIGN.md §5.1） */
function resetFilters() {
  state.filters.category = '';
  state.filters.keyword = '';
  search();
}

function handlePageChange(pageInfo: { current: number; pageSize: number; total: number }) {
  state.page = pageInfo.current;
  state.pageSize = pageInfo.pageSize;
  load();
}

function openDetail(row: Record<string, unknown>) {
  detailRow.value = { ...row };
  detailVisible.value = true;
}

defineExpose({ reload: load });

onMounted(load);
</script>
