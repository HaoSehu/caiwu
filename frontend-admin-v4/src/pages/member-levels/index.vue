<template>
  <page-container class="member-levels-page">
    <list-page-layout :mobile-view="isMobile ? 'card' : undefined">
      <!-- 标题与档位计数放工具栏左侧，替代原卡片 header 的 title/subtitle，避免说明型页头 -->
      <template #toolbar>
        <span class="member-levels-toolbar-title">
          <strong>等级列表</strong>
          <span class="muted-text">共 {{ total }} 个档位</span>
        </span>
      </template>

      <template #toolbar-right>
        <a-button v-if="canManage" type="primary" @click="openCreateDialog">
          <template #icon><icon-plus /></template>
          新建等级
        </a-button>
      </template>

      <div v-if="!isMobile" class="table-scroll">
        <a-table
          row-key="id"
          :data="levels"
          :columns="columns"
          :loading="loading"
          :hoverable="true"
          :bordered="false"
          aria-label="会员等级列表"
          :pagination="false"
        >
          <template #empty>
            <a-empty :description="loading ? '加载中…' : '暂无等级'" />
          </template>
          <template #level="{ record }">
            <div class="stack-cell">
              <strong>{{ fieldValue(record.name) }}</strong>
            </div>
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

      <!-- 手机端形态契约：仅手机断点渲染，桌面端不渲染 data-mobile-view -->
      <div v-else class="member-mobile-list" data-mobile-view="card">
        <!-- 手机卡片自行包一层 spin：骨架的默认插槽不承担加载态 -->
        <a-spin :loading="loading" class="member-mobile-spin">
          <div v-if="levels.length" class="member-mobile-stack">
            <article v-for="row in levels" :key="row.id" class="member-mobile-card">
              <div class="member-mobile-card__head">
                <div>
                  <strong>{{ fieldValue(row.name) }}</strong>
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
                  <a-button class="member-mobile-card__more" shape="square" aria-label="更多操作" type="text">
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
          <a-empty v-else-if="!loading" description="暂无等级" />
        </a-spin>
      </div>
    </list-page-layout>

    <a-modal
      v-model:visible="dialogVisible"
      :title="form.id ? '编辑会员等级' : '新建会员等级'"
      width="min(720px, calc(100vw - 32px))"
      ok-text="确定"
      :ok-loading="saving"
      :on-before-ok="submitForm"
    >
      <a-form ref="formRef" :model="form" :rules="rules" label-align="right">
        <div class="member-form-grid">
          <a-form-item label="等级名称" field="name">
            <a-input v-model="form.name" placeholder="例如：黄金会员" />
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
          <a-form-item class="member-form-span" label="备注" field="remark">
            <a-textarea v-model="form.remark" :autosize="{ minRows: 3, maxRows: 5 }" :maxlength="255" />
          </a-form-item>
        </div>
      </a-form>

      <section v-if="form.id && matrixLoaded" class="discount-matrix-section">
        <div class="discount-matrix-head">
          <strong>产品组价格折扣</strong>
          <span
            >按「等级 ×
            营销组」为新购与续费打折；百分比为折后保留比例（90=九折），未配置不打折；保存等级时一并生效</span
          >
        </div>

        <div v-if="matrixGroups.length" class="discount-matrix-table">
          <div class="matrix-head">
            <span class="col-group">营销组</span>
            <span class="col-type">折扣类型</span>
            <span class="col-value">数值</span>
          </div>
          <div v-for="item in matrixGroups" :key="item.id" class="matrix-row">
            <span class="col-group">
              <strong>{{ item.name }}</strong>
              <em>{{ Number(item.product_count || 0) }} 个商品</em>
            </span>
            <a-select
              v-model="item.discountType"
              class="col-type"
              :options="discountTypeOptions"
              allow-clear
              :aria-label="`${item.name} 折扣类型`"
              placeholder="无折扣"
            />
            <div class="col-value">
              <a-input-number
                v-if="item.discountType === 1"
                v-model="item.discountValue"
                :min="1"
                :max="100"
                :precision="2"
                :aria-label="`${item.name} 折后保留百分比`"
                placeholder="折后保留百分比"
              />
              <a-input-number
                v-else-if="item.discountType === 2"
                v-model="item.discountValue"
                :min="0.01"
                :precision="2"
                :aria-label="`${item.name} 固定减免金额`"
                placeholder="固定减免金额"
              />
              <span v-else class="matrix-none">原价</span>
            </div>
          </div>
        </div>

        <a-empty v-else description="暂无营销组，请先到「营销推广 > 商品营销 > 产品营销组」创建并圈选商品" />
      </section>
    </a-modal>
  </page-container>
</template>
<script setup lang="ts">
import './index.less';

import type { FieldRule, FormInstance, TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { IconMore, IconPlus } from '@arco-design/web-vue/es/icon';
import { computed, reactive, ref } from 'vue';

import type { MemberLevelPayload, MemberLevelRecord } from '@/api/admin';
import { adminApi } from '@/api/admin';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import type { MobileRecordCardAction } from '@/components/mobile-record-card/index.vue';
import { AdminPermissions } from '@/constants/permissions';
import { useListPage } from '@/hooks/useListPage';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { arcoTagColor } from '@/utils/arcoStatus';
import { fieldValue, formatDateTime } from '@/utils/format';
import { required } from '@/utils/formRules';
import { hasAdminPermission } from '@/utils/permission';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminMemberLevels' });

interface MemberLevelForm {
  id: number | string | null;
  name: string;
  status: number;
  remark: string;
}

interface MatrixGroupRow {
  id: number | string;
  name: string;
  product_count: number | null;
  /** 1=百分比（折后保留） 2=固定金额；null=无折扣 */
  discountType: 1 | 2 | null;
  discountValue: number;
}

// 会员等级写入口与后端 level.manage 同权限码，只读岗不显示新建/编辑/删除
const canManage = computed(() => hasAdminPermission(AdminPermissions.MEMBER_LEVEL_MANAGE));

const saving = ref(false);
const matrixLoaded = ref(false);
const dialogVisible = ref(false);
const formRef = ref<FormInstance>();
const matrixGroups = ref<MatrixGroupRow[]>([]);
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

// 会员等级是后端一次性返回的全量档位（MemberLevelController::index 固定 page=1、page_size=条数），
// 接入统一列表引擎只为拿到请求竞态防护、统一错误提示与三态空文案，不渲染分页器。
const {
  list: levels,
  total,
  loading,
  loadList,
} = useListPage<Record<string, never>, MemberLevelRecord>({
  defaultFilters: {},
  onError: (error) => Message.error(errorMessage(error, '加载会员等级失败')),
  fetch: async () => {
    const list = await adminApi.memberLevels.list();
    return { list, total: list.length };
  },
});

const discountTypeOptions = [
  { label: '百分比（折后保留，90=九折）', value: 1 },
  { label: '固定金额减免', value: 2 },
];

const form = reactive<MemberLevelForm>(createDefaultForm());

const rules: Record<string, FieldRule[]> = {
  name: [required('请输入等级名称')],
};

const columns: TableColumnData[] = [
  { dataIndex: 'level', title: '等级信息', minWidth: 220, slotName: 'level' },
  { dataIndex: 'status', title: '状态', width: 110, slotName: 'status' },
  { dataIndex: 'remark', title: '备注', minWidth: 180, slotName: 'remark' },
  { dataIndex: 'updatedAt', title: '更新时间', width: 170, slotName: 'updatedAt' },
  { dataIndex: 'actions', title: '操作', fixed: 'right', width: 130, slotName: 'actions' },
];
const mobileActionOptions: MobileRecordCardAction[] = [
  { label: '编辑', value: 'edit' },
  { label: '删除', value: 'delete', theme: 'error' },
];

function createDefaultForm(): MemberLevelForm {
  return {
    id: null,
    name: '',
    status: 1,
    remark: '',
  };
}

function openCreateDialog() {
  Object.assign(form, createDefaultForm());
  dialogVisible.value = true;
}

function openEditDialog(row: MemberLevelRecord) {
  Object.assign(form, {
    id: row.id,
    name: String(row.name || ''),
    status: Number(row.status ?? 1),
    remark: String(row.remark || ''),
  });
  dialogVisible.value = true;
  loadMatrix(row.id);
}

async function submitForm() {
  const result = await formRef.value?.validate?.();
  // 作为 a-modal 的 on-before-ok：校验不过返回 false，弹窗保持打开、输入不丢
  if (result && Object.keys(result).length) return false;

  const payload = buildPayload();
  if (!payload) return false;

  // syncGroupDiscounts 是整表覆盖写，矩阵未加载成功就提交会把该等级原有折扣全部清空
  if (form.id && !matrixLoaded.value) {
    Message.warning('折扣矩阵未加载成功，请重试');
    return false;
  }

  saving.value = true;
  try {
    if (form.id) {
      await adminApi.memberLevels.update(form.id, payload);
    } else {
      await adminApi.memberLevels.create(payload);
    }

    // 编辑时折扣矩阵随等级一并保存（矩阵未加载成功的情况已在上方拦截）
    if (form.id) {
      try {
        await adminApi.memberLevels.syncGroupDiscounts(form.id, buildDiscountRules());
      } catch (error) {
        Message.error(errorMessage(error, '等级信息已保存，但折扣矩阵同步失败'));
        return false;
      }
    }

    Message.success(form.id ? '会员等级已更新' : '会员等级已创建');
    await loadList();
  } catch (error) {
    Message.error(errorMessage(error, '保存会员等级失败'));
    return false;
  } finally {
    saving.value = false;
  }
  return true;
}

function buildPayload(): MemberLevelPayload | null {
  return {
    name: form.name.trim(),
    status: Number(form.status ?? 1),
    remark: form.remark.trim() || null,
  };
}

// 矩阵加载请求序号：连续打开不同等级时，旧响应不得覆盖新等级的矩阵与已加载标记
let matrixRequestSeq = 0;

async function loadMatrix(levelId: number | string) {
  const seq = ++matrixRequestSeq;
  matrixLoaded.value = false;
  matrixGroups.value = [];
  try {
    const data = await adminApi.memberLevels.groupDiscounts(levelId);
    if (seq !== matrixRequestSeq) return;
    matrixGroups.value = (data.groups || []).map((group) => {
      const rawType = group.discount ? Number(group.discount.discount_type) : 0;

      return {
        id: group.id,
        name: group.name,
        product_count: group.product_count ?? null,
        discountType: (rawType === 1 || rawType === 2 ? rawType : null) as 1 | 2 | null,
        discountValue: group.discount ? Number(group.discount.discount_value) : 0,
      };
    });
    // 只有成功拿到数据才算已加载：失败时保持 false，避免保存时以空矩阵覆盖线上折扣
    matrixLoaded.value = true;
  } catch (error) {
    if (seq !== matrixRequestSeq) return;
    Message.error(errorMessage(error, '加载折扣矩阵失败'));
  }
}

function buildDiscountRules() {
  return (
    matrixGroups.value
      // 清空下拉会得到 undefined，必须显式限定有效折扣类型，避免发出缺 discount_type 的规则
      .filter((item) => item.discountType === 1 || item.discountType === 2)
      .map((item) => ({
        marketing_product_group_id: item.id,
        discount_type: item.discountType,
        discount_value: Number(item.discountValue || 0),
      }))
  );
}

function handleDelete(row: MemberLevelRecord) {
  const dialog = Modal.confirm({
    title: '删除会员等级',
    content: `确认删除等级“${fieldValue(row.name)}”吗？`,
    okText: '确定',
    async onOk() {
      /* okLoading 由页面状态驱动，见迁移手册 */
      try {
        await adminApi.memberLevels.delete(row.id);
        Message.success('会员等级已删除');
        dialog.close();
        await loadList();
      } catch (error) {
        Message.error(errorMessage(error, '删除会员等级失败'));
      } finally {
        /* okLoading 由页面状态驱动，见迁移手册 */
      }
    },
  });
}

function handleMobileAction(row: MemberLevelRecord, option: MobileRecordCardAction) {
  const action = String(option.value || '');
  if (action === 'edit') {
    openEditDialog(row);
    return;
  }
  if (action === 'delete') handleDelete(row);
}
</script>
