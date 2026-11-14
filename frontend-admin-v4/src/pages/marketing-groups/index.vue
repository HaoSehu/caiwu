<template>
  <page-container class="marketing-groups-page">
    <list-page-layout :mobile-view="isMobile ? 'card' : undefined">
      <!-- 计数与口径说明放工具栏左侧，替代原卡片头部的 subtitle，避免说明型页头 -->
      <template #toolbar>
        <span class="muted-text">共 {{ groups.length }} 个营销组，按「等级 × 营销组」配置会员价格折扣</span>
      </template>

      <template #toolbar-right>
        <a-button v-if="canManage" type="primary" @click="openCreateDialog">
          <template #icon><icon-plus /></template>
          新建营销组
        </a-button>
      </template>

      <div v-if="!isMobile" class="table-scroll">
        <a-table
          row-key="id"
          :data="groups"
          :columns="columns"
          :loading="loading"
          :hoverable="true"
          :bordered="false"
          aria-label="营销分组列表"
          :pagination="false"
        >
          <template #empty>
            <a-empty :description="loading ? '加载中…' : '暂无营销组'" />
          </template>
          <template #name="{ record }">
            <div class="stack-cell">
              <strong>{{ record.name }}</strong>
              <span>排序 {{ Number(record.sort_order || 0) }}</span>
            </div>
          </template>
          <template #count="{ record }">
            <a-tag color="arcoblue">{{ Number(record.product_count || 0) }} 个商品</a-tag>
          </template>
          <template #actions="{ record }">
            <a-space v-if="canManage" size="small">
              <a-button type="primary" @click="openEditDialog(record)">编辑</a-button>
              <a-button type="primary" @click="openPickDialog(record)">圈选商品</a-button>
              <a-button status="danger" type="text" @click="handleDelete(record)">删除</a-button>
            </a-space>
            <span v-else class="muted-text">只读</span>
          </template>
        </a-table>
      </div>

      <div v-else class="mobile-list" data-mobile-view="card">
        <!-- 手机卡片列表自行包一层 spin：ListPageLayout 的默认插槽不承担加载态 -->
        <a-spin :loading="loading" class="marketing-groups-spin">
          <div v-if="groups.length" class="marketing-groups-cards">
            <article v-for="row in groups" :key="row.id" class="mg-mobile-card">
              <div class="mg-mobile-card__head">
                <div>
                  <strong>{{ row.name }}</strong>
                  <a-tag color="arcoblue">{{ Number(row.product_count || 0) }} 个商品</a-tag>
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
                  <a-button class="mg-mobile-card__more" shape="square" aria-label="更多操作" type="text">
                    <template #icon><icon-more /></template>
                  </a-button>
                </a-dropdown>
              </div>
              <dl>
                <div>
                  <dt>排序</dt>
                  <dd>{{ Number(row.sort_order || 0) }}</dd>
                </div>
              </dl>
            </article>
          </div>
          <a-empty v-else-if="!loading" description="暂无营销组" />
        </a-spin>
      </div>
    </list-page-layout>

    <a-modal
      v-model:visible="dialogVisible"
      :title="form.id ? '编辑营销组' : '新建营销组'"
      width="min(560px, calc(100vw - 32px))"
      ok-text="确定"
      :ok-loading="saving"
      :on-before-ok="submitForm"
    >
      <a-form ref="formRef" :model="form" :rules="rules" label-align="right">
        <a-form-item label="营销组名称" field="name">
          <a-input v-model="form.name" placeholder="例如：新用户专享组" maxlength="50" />
        </a-form-item>
        <a-form-item label="排序值" field="sort_order">
          <a-input-number v-model="form.sort_order" :min="0" :max="999999" />
        </a-form-item>
      </a-form>
    </a-modal>

    <a-modal
      v-model:visible="pickVisible"
      title="圈选商品"
      width="min(760px, calc(100vw - 32px))"
      ok-text="确定"
      :ok-loading="picking"
      @ok="submitPick"
    >
      <a-alert
        type="info"
        title="商品可归属多个营销组；同商品命中多条折扣时自动取最终价最低的一条。"
        class="pick-alert"
      />
      <product-binding-tree-select v-model="pickProductIds" mode="batch" placeholder="按商品目录勾选商品" />
    </a-modal>
  </page-container>
</template>
<script setup lang="ts">
import './index.less';

import type { FieldRule, FormInstance, TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { IconMore, IconPlus } from '@arco-design/web-vue/es/icon';
import { computed, onMounted, reactive, ref } from 'vue';

import type { MarketingProductGroupPayload, MarketingProductGroupRecord } from '@/api/admin';
import { adminApi } from '@/api/admin';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import type { MobileRecordCardAction } from '@/components/mobile-record-card/index.vue';
import ProductBindingTreeSelect from '@/components/product-binding-tree-select/index.vue';
import { AdminPermissions } from '@/constants/permissions';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { required } from '@/utils/formRules';
import { hasAdminPermission } from '@/utils/permission';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminMarketingGroups' });

interface GroupForm {
  id: number | string | null;
  name: string;
  sort_order: number;
}

const loading = ref(false);
const saving = ref(false);
const picking = ref(false);
const dialogVisible = ref(false);
const pickVisible = ref(false);
const formRef = ref<FormInstance>();
const groups = ref<MarketingProductGroupRecord[]>([]);
const pickTarget = ref<MarketingProductGroupRecord | null>(null);
const pickProductIds = ref<Array<number | string>>([]);
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);
// 路由只要求 PRODUCT_LIST，写操作必须另判 PRODUCT_MANAGE，否则只读岗能看到并点到写入口
const canManage = computed(() => hasAdminPermission(AdminPermissions.PRODUCT_MANAGE));

const form = reactive<GroupForm>(createDefaultForm());

const rules: Record<string, FieldRule[]> = {
  name: [required('请输入营销组名称')],
};

const columns: TableColumnData[] = [
  { dataIndex: 'name', title: '营销组', minWidth: 240, slotName: 'name' },
  { dataIndex: 'count', title: '商品数', width: 140, align: 'right', slotName: 'count' },
  { dataIndex: 'actions', title: '操作', fixed: 'right', width: 180, slotName: 'actions' },
];
const mobileActionOptions: MobileRecordCardAction[] = [
  { label: '编辑', value: 'edit' },
  { label: '圈选商品', value: 'pick' },
  { label: '删除', value: 'delete', theme: 'error' },
];

function createDefaultForm(): GroupForm {
  return {
    id: null,
    name: '',
    sort_order: 0,
  };
}

// 请求竞态防护：删除/新建后的静默刷新可能与首次加载并发，旧响应不得覆盖新数据
let loadRequestSeq = 0;

async function loadGroups() {
  const currentSeq = ++loadRequestSeq;
  loading.value = true;
  try {
    const response = await adminApi.marketingProductGroups.list();
    if (currentSeq !== loadRequestSeq) return;
    groups.value = response;
  } catch (error) {
    if (currentSeq !== loadRequestSeq) return;
    Message.error(errorMessage(error, '加载产品营销组失败'));
  } finally {
    if (currentSeq === loadRequestSeq) loading.value = false;
  }
}

function openCreateDialog() {
  Object.assign(form, createDefaultForm());
  dialogVisible.value = true;
}

function openEditDialog(row: MarketingProductGroupRecord) {
  Object.assign(form, {
    id: row.id,
    name: String(row.name || ''),
    sort_order: Number(row.sort_order || 0),
  });
  dialogVisible.value = true;
}

async function submitForm() {
  const result = await formRef.value?.validate?.();
  // 作为 a-modal 的 on-before-ok：校验不过返回 false，弹窗保持打开、输入不丢
  if (result && Object.keys(result).length) return false;

  const payload: MarketingProductGroupPayload = {
    name: form.name.trim(),
    sort_order: Number(form.sort_order || 0),
  };

  saving.value = true;
  try {
    if (form.id) {
      await adminApi.marketingProductGroups.update(form.id, payload);
      Message.success('营销组已更新');
    } else {
      await adminApi.marketingProductGroups.create(payload);
      Message.success('营销组已创建');
    }
    await loadGroups();
  } catch (error) {
    Message.error(errorMessage(error, '保存营销组失败'));
    return false;
  } finally {
    saving.value = false;
  }
  return true;
}

async function openPickDialog(row: MarketingProductGroupRecord) {
  pickTarget.value = row;
  pickProductIds.value = [];
  try {
    const detail = await adminApi.marketingProductGroups.show(row.id);
    pickProductIds.value = Array.isArray(detail.product_ids) ? detail.product_ids : [];
    pickVisible.value = true;
  } catch (error) {
    Message.error(errorMessage(error, '加载营销组商品失败'));
  }
}

async function submitPick() {
  if (!pickTarget.value) return;
  picking.value = true;
  try {
    await adminApi.marketingProductGroups.syncProducts(pickTarget.value.id, pickProductIds.value);
    Message.success('商品圈选已保存');
    pickVisible.value = false;
    await loadGroups();
  } catch (error) {
    Message.error(errorMessage(error, '保存商品圈选失败'));
  } finally {
    picking.value = false;
  }
}

function handleDelete(row: MarketingProductGroupRecord) {
  const dialog = Modal.confirm({
    title: '删除营销组',
    content: `确认删除营销组“${row.name}”吗？组内仍有商品或已配置折扣时无法删除。`,
    okText: '确定',
    async onOk() {
      /* okLoading 由页面状态驱动，见迁移手册 */
      try {
        await adminApi.marketingProductGroups.delete(row.id);
        Message.success('营销组已删除');
        dialog.close();
        await loadGroups();
      } catch (error) {
        Message.error(errorMessage(error, '删除营销组失败'));
      } finally {
        /* okLoading 由页面状态驱动，见迁移手册 */
      }
    },
  });
}

function handleMobileAction(row: MarketingProductGroupRecord, option: MobileRecordCardAction) {
  const action = String(option.value || '');
  if (action === 'edit') {
    openEditDialog(row);
    return;
  }
  if (action === 'pick') openPickDialog(row);
  if (action === 'delete') handleDelete(row);
}

onMounted(loadGroups);
</script>
