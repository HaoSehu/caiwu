<template>
  <div>
    <!-- Arco Card 只渲染 #title / #extra / #cover / #actions(仅 meta 内)，不认 #subtitle。
         原先用 #subtitle 承载档位说明、用 #actions 放新建按钮，结果说明文字整段丢失、
         新建按钮被当成默认插槽追加到表格之后（截图里出现在表格下方右侧）。
         改为与其它列表页一致的 ListPageLayout：标题与计数进工具栏左侧，主操作进 toolbar-right。 -->
    <list-page-layout
      class="promotion-ambassadors-page"
      :mobile-view="isMobile ? 'card' : undefined"
      :error="Boolean(error) && !loading"
      :error-text="error || undefined"
      @retry="loadAmbassadors"
    >
      <template #toolbar>
        <span class="ambassadors-toolbar-title">
          <strong>推广大使档位</strong>
          <span class="muted-text"
            >共 {{ ambassadors.length }} 个档位 · 新购/续费返利按用户所属档位分别生效，未指派走全局设置</span
          >
        </span>
      </template>

      <template #toolbar-right>
        <a-button v-if="canManage" type="primary" @click="openCreateDialog">
          <template #icon><icon-plus /></template>
          新建大使档位
        </a-button>
      </template>

      <div v-if="!isMobile" class="table-scroll">
        <a-table
          row-key="id"
          :data="ambassadors"
          :columns="columns"
          :loading="loading"
          aria-label="推广大使列表"
          :pagination="false"
        >
          <template #empty>
            <a-empty :description="loading ? '加载中…' : '暂无数据'" />
          </template>
          <template #name="{ record }">
            <div class="stack-cell">
              <strong>{{ fieldValue(record.name) }}</strong>
            </div>
          </template>
          <template #rate="{ record }">
            <a-tag color="green">{{ formatPercent(record.reward_rate) }}</a-tag>
          </template>
          <template #renewalRate="{ record }">
            <a-tag color="orange">{{ formatPercent(record.renewal_reward_rate) }}</a-tag>
          </template>
          <template #status="{ record }">
            <a-tag :color="arcoTagColor(Number(record.status) === 1 ? 'success' : 'default')">
              {{ Number(record.status) === 1 ? '启用' : '停用' }}
            </a-tag>
          </template>
          <template #updatedAt="{ record }">{{ formatDateTime(record.updated_at) }}</template>
          <template #remark="{ record }">{{ fieldValue(record.remark) }}</template>
          <template #actions="{ record }">
            <a-space v-if="canManage" size="small">
              <a-button type="primary" @click="openEditDialog(record)">编辑</a-button>
              <a-button status="danger" type="text" @click="handleDelete(record)">删除</a-button>
            </a-space>
            <span v-else class="muted-text">只读</span>
          </template>
        </a-table>
      </div>

      <div v-else class="mobile-list" data-mobile-view="card">
        <article v-for="row in ambassadors" :key="row.id" class="ambassador-mobile-card">
          <div class="ambassador-mobile-card__head">
            <div>
              <strong>{{ fieldValue(row.name) }}</strong>
              <a-tag color="green">新购 {{ formatPercent(row.reward_rate) }}</a-tag>
              <a-tag color="orange">续费 {{ formatPercent(row.renewal_reward_rate) }}</a-tag>
            </div>
            <a-dropdown v-if="canManage" trigger="click" position="br">
              <template #content>
                <a-doption
                  v-for="option in mobileActionOptions"
                  :key="option.value"
                  :value="option.value"
                  :disabled="option.disabled"
                  @click="handleMobileAction(row, option)"
                >
                  {{ option.label || option.content }}
                </a-doption>
              </template>
              <a-button class="ambassador-mobile-card__more" shape="square" aria-label="更多操作" type="text">
                <template #icon><icon-more /></template>
              </a-button>
            </a-dropdown>
          </div>
          <dl>
            <div>
              <dt>状态</dt>
              <dd>
                <a-tag :color="arcoTagColor(Number(row.status) === 1 ? 'success' : 'default')">
                  {{ Number(row.status) === 1 ? '启用' : '停用' }}
                </a-tag>
              </dd>
            </div>
          </dl>
        </article>
      </div>
    </list-page-layout>

    <a-modal
      v-model:visible="dialogVisible"
      :title="form.id ? '编辑大使档位' : '新建大使档位'"
      width="min(720px, calc(100vw - 32px))"
      ok-text="确定"
      :ok-loading="saving"
      :on-before-ok="submitForm"
    >
      <a-form ref="formRef" :model="form" :rules="rules" label-align="right">
        <div class="ambassador-form-grid">
          <a-form-item label="大使名称" field="name">
            <a-input v-model="form.name" placeholder="例如：推广大使" />
          </a-form-item>
          <a-form-item label="新购返利（%）" field="reward_rate">
            <a-input-number v-model="form.reward_rate" :min="0" :max="100" :precision="2" />
          </a-form-item>
          <a-form-item label="续费返利（%）" field="renewal_reward_rate">
            <a-input-number v-model="form.renewal_reward_rate" :min="0" :max="100" :precision="2" />
          </a-form-item>
          <a-form-item label="状态" field="status">
            <a-switch
              v-model="form.status"
              :checked-value="1"
              :unchecked-value="0"
              checked-text="启用"
              unchecked-text="停用"
            />
          </a-form-item>
          <a-form-item class="ambassador-form-span" label="备注" field="remark">
            <a-textarea v-model="form.remark" :autosize="{ minRows: 3, maxRows: 5 }" :maxlength="255" />
          </a-form-item>
        </div>
      </a-form>
    </a-modal>
  </div>
</template>
<script setup lang="ts">
import './index.less';

import type { FieldRule, FormInstance, TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { IconMore, IconPlus } from '@arco-design/web-vue/es/icon';
import { computed, onMounted, reactive, ref } from 'vue';

import type { PromotionAmbassadorPayload, PromotionAmbassadorRecord } from '@/api/admin';
import { adminApi } from '@/api/admin';
import type { MobileRecordCardAction } from '@/components/mobile-record-card/index.vue';
import { AdminPermissions } from '@/constants/permissions';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { arcoTagColor } from '@/utils/arcoStatus';
import { fieldValue, formatDateTime } from '@/utils/format';
import { required } from '@/utils/formRules';
import { hasAdminPermission } from '@/utils/permission';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminPromotionAmbassadors' });

interface AmbassadorForm {
  id: number | string | null;
  name: string;
  reward_rate: number;
  renewal_reward_rate: number;
  status: number;
  remark: string;
}

// 推广大使档位写入口与后端 promotion.ambassador.manage 同权限码，只读岗不显示新建/编辑/删除
const canManage = computed(() => hasAdminPermission(AdminPermissions.PROMOTION_AMBASSADOR_MANAGE));

const loading = ref(false);
const error = ref('');
const saving = ref(false);
const dialogVisible = ref(false);
const formRef = ref<FormInstance>();
const ambassadors = ref<PromotionAmbassadorRecord[]>([]);
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

const form = reactive<AmbassadorForm>(createDefaultForm());

const rules: Record<string, FieldRule[]> = {
  name: [required('请输入大使名称')],
  reward_rate: [required('请输入新购返利比例')],
  renewal_reward_rate: [required('请输入续费返利比例')],
};

const columns: TableColumnData[] = [
  { dataIndex: 'name', title: '大使名称', minWidth: 220, slotName: 'name' },
  { dataIndex: 'rate', title: '新购返利', width: 130, align: 'right', slotName: 'rate' },
  { dataIndex: 'renewalRate', title: '续费返利', width: 130, align: 'right', slotName: 'renewalRate' },
  { dataIndex: 'status', title: '状态', width: 110, slotName: 'status' },
  { dataIndex: 'remark', title: '备注', minWidth: 180, slotName: 'remark' },
  { dataIndex: 'updatedAt', title: '更新时间', width: 170, slotName: 'updatedAt' },
  { dataIndex: 'actions', title: '操作', fixed: 'right', width: 130, slotName: 'actions' },
];
const mobileActionOptions: MobileRecordCardAction[] = [
  { label: '编辑', value: 'edit' },
  { label: '删除', value: 'delete', theme: 'error' },
];

function createDefaultForm(): AmbassadorForm {
  return {
    id: null,
    name: '',
    reward_rate: 0,
    renewal_reward_rate: 0,
    status: 1,
    remark: '',
  };
}

// 请求竞态防护：保存/删除后的静默刷新可能与首次加载并发，旧响应不得覆盖新数据
let loadRequestSeq = 0;

async function loadAmbassadors() {
  const currentSeq = ++loadRequestSeq;
  loading.value = true;
  error.value = '';
  try {
    const response = await adminApi.promotionAmbassadors.list();
    if (currentSeq !== loadRequestSeq) return;
    ambassadors.value = response || [];
  } catch (err) {
    if (currentSeq !== loadRequestSeq) return;
    // 骨架接管三态：错误态由 ListPageLayout 的 data-state 呈现（带重试入口），
    // 这里不再额外弹 Message，避免同一次失败出现「toast + 页内空表」两套反馈。
    error.value = errorMessage(err, '加载推广大使失败');
  } finally {
    if (currentSeq === loadRequestSeq) loading.value = false;
  }
}

function openCreateDialog() {
  Object.assign(form, createDefaultForm());
  dialogVisible.value = true;
}

function openEditDialog(row: PromotionAmbassadorRecord) {
  Object.assign(form, {
    id: row.id,
    name: String(row.name || ''),
    reward_rate: Number(row.reward_rate || 0),
    renewal_reward_rate: Number(row.renewal_reward_rate || 0),
    status: Number(row.status ?? 1),
    remark: String(row.remark || ''),
  });
  dialogVisible.value = true;
}

async function submitForm() {
  const result = await formRef.value?.validate?.();
  // 作为 a-modal 的 on-before-ok：校验不过返回 false，弹窗保持打开、输入不丢
  if (result && Object.keys(result).length) return false;

  const payload: PromotionAmbassadorPayload = {
    name: form.name.trim(),
    reward_rate: Number(form.reward_rate || 0),
    renewal_reward_rate: Number(form.renewal_reward_rate || 0),
    status: Number(form.status ?? 1),
    remark: form.remark.trim() || null,
  };

  saving.value = true;
  try {
    if (form.id) {
      await adminApi.promotionAmbassadors.update(form.id, payload);
      Message.success('大使档位已更新');
    } else {
      await adminApi.promotionAmbassadors.create(payload);
      Message.success('大使档位已创建');
    }
    await loadAmbassadors();
  } catch (error) {
    Message.error(errorMessage(error, '保存大使档位失败'));
    return false;
  } finally {
    saving.value = false;
  }
  return true;
}

function handleDelete(row: PromotionAmbassadorRecord) {
  const dialog = Modal.confirm({
    title: '删除大使档位',
    content: `确认删除大使档位“${fieldValue(row.name)}”吗？`,
    okText: '确定',
    async onOk() {
      /* okLoading 由页面状态驱动，见迁移手册 */
      try {
        await adminApi.promotionAmbassadors.delete(row.id);
        Message.success('大使档位已删除');
        dialog.close();
        await loadAmbassadors();
      } catch (error) {
        Message.error(errorMessage(error, '删除大使档位失败'));
      } finally {
        /* okLoading 由页面状态驱动，见迁移手册 */
      }
    },
  });
}

function handleMobileAction(row: PromotionAmbassadorRecord, option: MobileRecordCardAction) {
  const action = String(option.value || '');
  if (action === 'edit') {
    openEditDialog(row);
    return;
  }
  if (action === 'delete') handleDelete(row);
}

function formatPercent(value: unknown) {
  return `${Number(value || 0).toFixed(2)}%`;
}

onMounted(loadAmbassadors);
</script>
