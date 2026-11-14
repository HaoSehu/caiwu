<template>
  <a-drawer :visible="visible" :width="drawerSize" :title="headerTitle" :footer="false" @cancel="emit('close')">
    <div class="queue-jobs-toolbar">
      <span class="queue-jobs-toolbar__summary">
        {{ summaryText }}
        <a-tag v-if="canManage" size="small" color="arcoblue">可管理</a-tag>
        <a-tag v-else size="small">只读</a-tag>
      </span>
      <a-button
        v-if="canManage"
        status="danger"
        type="outline"
        size="small"
        :disabled="total === 0"
        @click="emit('clear')"
      >
        清空全部
      </a-button>
    </div>

    <div class="table-scroll">
      <a-table
        row-key="id"
        :data="rows"
        :columns="columns"
        :loading="loading"
        :hoverable="true"
        :pagination="false"
        :bordered="false"
        aria-label="队列任务列表"
      >
        <template #empty>
          <a-empty :description="loading ? '加载中…' : '暂无队列任务'" />
        </template>
        <template #job="{ record: row }">
          <div class="stack-cell">
            <strong>{{ fieldValue(row.display_name) }}</strong>
            <span
              >{{ fieldValue(row.queue) }}<template v-if="row.uuid"> · {{ row.uuid }}</template></span
            >
          </div>
        </template>
        <template #state="{ record: row }">
          <a-tag :color="stateColor(row.state)">{{ stateLabel(row.state) }}</a-tag>
        </template>
        <template #exception="{ record: row }">
          <span class="queue-exception" :title="fieldValue(row.exception)">{{ fieldValue(row.exception) }}</span>
        </template>
        <template #actions="{ record: row }">
          <a-popconfirm
            v-if="canManage"
            content="删除后将无法恢复，确认继续？"
            :ok-button-props="{ status: 'danger' }"
            ok-text="删除"
            @ok="removeJob(row)"
          >
            <a-button status="danger" type="text" size="small" :loading="deletingId === row.id">删除</a-button>
          </a-popconfirm>
          <span v-else class="muted-text">只读</span>
        </template>
      </a-table>
    </div>

    <div v-if="total > 0" class="queue-jobs-pagination">
      <a-pagination
        :current="page"
        :page-size="pageSize"
        :total="total"
        :page-size-options="PAGE_SIZE_OPTIONS"
        show-jumper
        @change="(page: number) => handlePageChange(page)"
      />
    </div>
    <a-empty v-else-if="!loading" description="队列为空" />
  </a-drawer>
</template>
<script setup lang="ts">
import type { TableColumnData } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { computed, ref, watch } from 'vue';

import { adminApi } from '@/api/admin';
import { PAGE_SIZE_OPTIONS } from '@/constants/pagination';
import { fieldValue } from '@/utils/format';
import { errorMessage } from '@/utils/userMessage';

type QueueKind = 'pending' | 'failed';
type RecordRow = Record<string, unknown>;

defineOptions({ name: 'QueueJobsDrawer' });

const props = defineProps<{
  visible: boolean;
  queue: QueueKind;
  canManage: boolean;
  drawerSize: string;
  /** 父级完成清空等操作后递增，触发抽屉重新加载 */
  refreshToken?: number;
}>();

const emit = defineEmits<{
  (e: 'close'): void;
  (e: 'changed'): void;
  (e: 'clear'): void;
}>();

const loading = ref(false);
/** 列表请求序号，用于丢弃过期响应 */
let requestSeq = 0;
const rows = ref<RecordRow[]>([]);
const total = ref(0);
const page = ref(1);
const pageSize = ref(20);
const deletingId = ref(0);

const headerTitle = computed(() => (props.queue === 'pending' ? '待处理队列任务' : '失败队列任务'));
const summaryText = computed(() =>
  props.queue === 'pending' ? `jobs 表共 ${total.value} 条待处理任务` : `failed_jobs 表累计 ${total.value} 条失败记录`,
);
const columns = computed<TableColumnData[]>(() => {
  if (props.queue === 'pending') {
    return [
      { dataIndex: 'id', title: 'ID', width: 76 },
      { dataIndex: 'job', title: '任务 / 队列', slotName: 'job', width: 260 },
      { dataIndex: 'state', title: '状态', slotName: 'state', width: 100 },
      { dataIndex: 'attempts', title: '尝试', width: 76, align: 'right' },
      { dataIndex: 'available_at', title: '可执行时间', width: 168 },
      { dataIndex: 'created_at', title: '入队时间', width: 168 },
      { dataIndex: 'actions', title: '操作', slotName: 'actions', fixed: 'right', width: 88 },
    ];
  }

  return [
    { dataIndex: 'id', title: 'ID', width: 76 },
    { dataIndex: 'job', title: '任务 / 队列', slotName: 'job', width: 260 },
    { dataIndex: 'exception', title: '异常摘要', slotName: 'exception', width: 360 },
    { dataIndex: 'attempts', title: '尝试', width: 76, align: 'right' },
    { dataIndex: 'failed_at', title: '失败时间', width: 168 },
    { dataIndex: 'actions', title: '操作', slotName: 'actions', fixed: 'right', width: 88 },
  ];
});

async function load() {
  if (!props.visible) return;
  // 请求竞态防护：快速翻页或切换队列时只允许最后一次请求回写结果（docs/FRONTEND.md）
  const currentSeq = ++requestSeq;
  loading.value = true;
  try {
    const response = await adminApi.schedules.queueJobs({
      queue: props.queue,
      page: page.value,
      page_size: pageSize.value,
    });
    if (currentSeq !== requestSeq) return;
    const list = Array.isArray(response.list) ? response.list : [];
    rows.value = list as RecordRow[];
    total.value = Number(response.total || 0);
  } catch (error) {
    if (currentSeq !== requestSeq) return;
    rows.value = [];
    total.value = 0;
    Message.error(errorMessage(error, '队列任务加载失败'));
  } finally {
    if (currentSeq === requestSeq) loading.value = false;
  }
}

// 只绑 @change：改每页条数时 TDesign 的 change 也携带新的 pageSize，再绑
// @page-size-change 会让同一次操作触发两次请求（两个事件各 load 一次）。
function handlePageChange(current: number) {
  page.value = Math.max(1, Number(current || 1));
  load();
}

async function removeJob(row: RecordRow) {
  const jobId = Number(row.id || 0);
  if (!jobId) return;
  deletingId.value = jobId;
  try {
    await adminApi.schedules.deleteQueueJob(props.queue, jobId);
    Message.success(`已删除任务 #${jobId}`);
    emit('changed');
    // 当前页删空后回退一页，避免停留在空页
    if (rows.value.length <= 1 && page.value > 1) {
      page.value -= 1;
    }
    await load();
  } catch (error) {
    Message.error(errorMessage(error, '队列任务删除失败'));
  } finally {
    deletingId.value = 0;
  }
}

function stateLabel(state: unknown) {
  const key = String(state || '');
  if (key === 'reserved') return '执行中';
  if (key === 'failed') return '失败';
  return '待处理';
}

function stateColor(state: unknown) {
  const key = String(state || '');
  if (key === 'reserved') return 'orange';
  if (key === 'failed') return 'red';
  return 'green';
}

// 切换队列（pending↔failed）时页码必须回到第 1 页，否则可能停留在空页
watch(
  () => props.queue,
  () => {
    page.value = 1;
  },
);

watch(
  () => [props.visible, props.queue, props.refreshToken],
  () => {
    if (!props.visible) return;
    load();
  },
  { immediate: true },
);
</script>
