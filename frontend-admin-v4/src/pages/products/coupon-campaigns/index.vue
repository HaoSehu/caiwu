<template>
  <!-- 活动券是优惠券页（products/coupons）的「活动券」子视图，宿主页面已用 PageContainer 包裹。
       本层仍做语义包裹，但隐藏面包屑并去掉左右内边距，避免出现双面包屑与双倍页面边距。 -->
  <page-container class="coupon-campaigns-page" plain :show-breadcrumb="false">
    <!-- 三态交给骨架：宽表格的空态若留在 a-table 的 #empty 里，会跟着 1482px 的内容宽度
         居中，768px 视口下被推到可视区之外（实测空态 x=108~1558，屏幕上一片空白）。
         传 :empty 后由 ListPageLayout 在表格之外渲染，任何视口都可见。 -->
    <list-page-layout
      :mobile-view="isMobile ? 'card' : undefined"
      :loading="loading"
      :empty="!loading && !campaigns.length"
      :empty-text="hasActiveFilters ? '未找到匹配结果' : '暂无优惠券活动'"
    >
      <!-- 空态下一步入口：空列表时用户唯一的去处就是新建活动，直接给按钮而不是让他自己找工具栏 -->
      <template #empty-action>
        <a-button v-if="canManage && !hasActiveFilters" type="primary" @click="openCampaignDialog()">
          <template #icon><icon-plus /></template>
          新建活动
        </a-button>
      </template>

      <template #filter>
        <a-input
          v-model="filters.keyword"
          class="campaigns-filter-keyword"
          allow-clear
          placeholder="搜索活动名称 / 描述 / 备注"
          @press-enter="handleSearch"
          @clear="handleSearch"
        >
          <template #suffix><icon-search /></template>
        </a-input>
        <a-select
          v-model="filters.status"
          class="campaigns-filter-status"
          allow-clear
          placeholder="状态"
          @change="handleSearch"
        >
          <a-option value="1" label="运行中" />
          <a-option value="0" label="已停用" />
        </a-select>
      </template>
      <template #filter-actions>
        <a-button type="primary" @click="handleSearch">查询</a-button>
        <a-button @click="resetFilters">重置</a-button>
      </template>

      <!-- 页面级新建动作放工具栏右侧（Arco Pro list/search-table 口径） -->
      <template #toolbar-right>
        <a-button :disabled="!canManage" type="primary" @click="openCampaignDialog()">
          <template #icon><icon-plus /></template>
          新建活动
        </a-button>
      </template>

      <div v-if="!isMobile && campaigns.length" class="table-scroll">
        <a-table
          row-key="id"
          :data="campaigns"
          :columns="columns"
          :loading="loading"
          :hoverable="true"
          :bordered="false"
          :pagination="false"
          aria-label="优惠券活动列表"
        >
          <template #campaign="{ record }">
            <div class="campaign-main">
              <div class="campaign-title-record">
                <strong>{{ record.name || '-' }}</strong>
                <a-tag size="small">自动发放</a-tag>
                <a-tag v-if="Number(record.generated_coupon_count || 0) > 0" size="small" color="gray">已生成</a-tag>
              </div>
              <span>{{ record.description || '暂无描述' }}</span>
            </div>
          </template>

          <template #schedule="{ record }">
            <div class="campaign-meta">
              <strong>{{ record.schedule_text || scheduleText(record) }}</strong>
              <span>下次执行：{{ record.next_run_at || '未配置' }}</span>
              <span>{{
                record.valid_duration_hours ? `生成后 ${record.valid_duration_hours} 小时失效` : '生成后长期有效'
              }}</span>
            </div>
          </template>

          <template #rule="{ record }">
            <div class="campaign-meta">
              <div class="campaign-title-record">
                <a-tag size="small" :color="arcoTagColor(discountTypeTheme(record.discount_type))">
                  {{ record.discount_type_label || discountTypeLabel(record.discount_type) }}
                </a-tag>
                <a-tag size="small" color="arcoblue">
                  {{ record.discount_scope_label || discountScopeLabel(record.discount_scope) }}
                </a-tag>
              </div>
              <strong>{{ record.discount_label || formatDiscount(record) }}</strong>
              <span>发放数量：{{ record.issue_quantity || 0 }} 张</span>
              <span>最低消费：{{ formatMoneyText(record.min_amount) }}</span>
              <span>{{ record.per_user_limit ? `每人可用 ${record.per_user_limit} 次` : '每人不限使用次数' }}</span>
            </div>
          </template>

          <template #latest="{ record }">
            <div class="campaign-meta">
              <span>{{ record.last_dispatched_at || '暂未发放' }}</span>
              <span v-if="record.last_coupon_name">最近批次：{{ record.last_coupon_name }}</span>
              <span v-if="record.last_coupon_code">券码：{{ record.last_coupon_code }}</span>
              <span>累计生成 {{ record.generated_coupon_count || 0 }} 批</span>
              <span class="campaign-meta__dim">更新 {{ String(formatDateTime(record.updated_at)).slice(0, 16) }}</span>
            </div>
          </template>

          <template #status="{ record }">
            <a-tag
              :color="
                arcoTagColor(Number(record.status) === 1 || record.display_status === 'active' ? 'success' : 'default')
              "
            >
              {{ record.display_status_label || (Number(record.status) === 1 ? '运行中' : '已停用') }}
            </a-tag>
          </template>

          <template #operation="{ record }">
            <!-- 桌面端也只保留「编辑」+「更多」：四个按钮并排需 268px，会顶穿声明列宽。
                 其余动作复用手机端同一套 mobileActionOptions / handleMobileAction，
                 disabled 判定（编辑锁定、运行中、繁忙、可删除）完全一致，无需重复维护。 -->
            <a-space size="small">
              <a-button
                size="small"
                :disabled="campaignEditDisabled(record)"
                type="primary"
                @click="openCampaignDialog(record)"
              >
                编辑
              </a-button>
              <a-dropdown trigger="click" position="br">
                <template #content>
                  <a-doption
                    v-for="action in mobileActionOptions(record)"
                    :key="action.value"
                    :value="action.value"
                    :disabled="action.disabled"
                    @click="handleMobileAction(action.value, record)"
                  >
                    {{ action.label || action.content }}
                  </a-doption>
                </template>
                <a-button size="small" type="text" aria-label="更多操作">
                  <template #icon><icon-more /></template>
                </a-button>
              </a-dropdown>
            </a-space>
          </template>
        </a-table>
      </div>

      <!-- 手机端形态契约：仅手机断点渲染，桌面端不渲染 data-mobile-view -->
      <div v-if="isMobile" class="campaign-mobile-list" data-mobile-view="card">
        <a-spin :loading="loading">
          <div v-if="campaigns.length" class="campaign-mobile-stack">
            <mobile-record-card
              v-for="row in campaigns"
              :key="row.id"
              :title="row.name || '-'"
              subtitle="自动发放"
              :description="row.description || ''"
              :status-label="row.display_status_label || (Number(row.status) === 1 ? '运行中' : '已停用')"
              :status-theme="Number(row.status) === 1 || row.display_status === 'active' ? 'success' : 'default'"
              :rows="campaignMobileRows(row)"
              :action-options="mobileActionOptions(row)"
              @action="handleCampaignCardAction(row, $event)"
            />
          </div>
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

    <a-drawer
      v-model:visible="dialogVisible"
      :title="form.id ? '编辑优惠券活动' : '新建优惠券活动'"
      width="min(820px, calc(100vw - 32px))"
      class="campaign-edit-drawer"
      :mask-closable="false"
      :footer="false"
      @close="handleDialogClosed"
    >
      <div class="campaign-drawer-shell">
        <a-form ref="formRef" class="campaign-drawer-form" :model="form" :rules="formRules" label-align="right">
          <section class="campaign-drawer-section" data-title="基础信息">
            <div class="campaign-form-grid">
              <a-form-item label="活动名称" field="name">
                <a-input v-model="form.name" maxlength="120" placeholder="例如：周五特惠" />
              </a-form-item>
              <a-form-item label="发放星期" field="weekdays">
                <a-select v-model="form.weekdays" multiple placeholder="至少选择一个星期">
                  <a-option v-for="item in weekdayOptions" :key="item.value" :label="item.label" :value="item.value" />
                </a-select>
              </a-form-item>
              <a-form-item label="发放时间" field="trigger_time">
                <a-time-picker v-model="form.trigger_time" allow-clear format="HH:mm:ss" placeholder="请选择发放时间" />
              </a-form-item>
              <a-form-item label="每批发放数量" field="issue_quantity">
                <a-input-number v-model="form.issue_quantity" :min="1" />
              </a-form-item>
              <a-form-item label="状态" field="status">
                <div class="campaign-switch-line">
                  <span>停用</span>
                  <a-switch v-model="form.status" :checked-value="1" :unchecked-value="0" />
                  <span>启用</span>
                </div>
              </a-form-item>
              <a-form-item label="排序值" field="sort_order">
                <a-input-number v-model="form.sort_order" :min="0" />
              </a-form-item>
            </div>
          </section>

          <section class="campaign-drawer-section" data-title="优惠规则">
            <div class="campaign-form-grid">
              <a-form-item label="优惠类型" field="discount_type">
                <a-select v-model="form.discount_type">
                  <a-option value="fixed" label="满减券" />
                  <a-option value="percentage" label="折扣券" />
                  <a-option value="override" label="覆盖价券（一口价）" />
                </a-select>
              </a-form-item>
              <a-form-item label="优惠阶段" field="discount_scope">
                <a-select v-model="form.discount_scope">
                  <a-option value="first_month" label="新购优惠" />
                  <a-option value="recurring" label="持续优惠" />
                  <a-option value="renew" label="续费优惠" />
                </a-select>
              </a-form-item>
              <a-form-item :label="discountValueLabel" field="discount_value">
                <a-input-number
                  v-model="form.discount_value"
                  :min="form.discount_type === 'override' ? 0.01 : 0"
                  :max="form.discount_type === 'percentage' ? 100 : 999999999"
                  :precision="form.discount_type === 'override' ? 2 : undefined"
                />
              </a-form-item>
              <a-form-item label="最低消费金额" field="min_amount">
                <a-input-number v-model="form.min_amount" :min="0" :precision="2" />
              </a-form-item>
              <a-form-item label="最高优惠金额" field="max_discount_amount">
                <a-input-number v-model="form.max_discount_amount" :min="0" :precision="2" />
              </a-form-item>
              <a-form-item label="有效时长（小时）" field="valid_duration_hours">
                <a-input-number v-model="form.valid_duration_hours" :min="1" />
              </a-form-item>
              <a-form-item label="每人可用次数" field="per_user_limit">
                <a-input-number v-model="form.per_user_limit" :min="1" />
              </a-form-item>
              <a-form-item label="仅限首单可用" field="first_order_only" help="与「仅老客」互斥">
                <a-switch v-model="form.first_order_only" />
              </a-form-item>
              <a-form-item label="仅老客可领" field="only_old_client" help="面向已有成交订单的用户；与「仅限首单」互斥">
                <a-switch v-model="form.only_old_client" />
              </a-form-item>
              <a-form-item
                label="与会员折扣叠加"
                field="is_discount"
                help="开启：券按会员折后价继续打折（默认）；关闭：本单已有会员折扣减免时该券不生效"
              >
                <a-switch v-model="form.is_discount" />
              </a-form-item>
            </div>
          </section>

          <section class="campaign-drawer-section" data-title="时间与范围">
            <div class="campaign-form-grid">
              <a-form-item label="适用计费周期" field="billing_cycles" class="form-span-2">
                <a-select v-model="form.billing_cycles" multiple allow-clear placeholder="留空表示全部周期可用">
                  <a-option
                    v-for="item in billingCycleOptions"
                    :key="item.value"
                    :label="item.label"
                    :value="item.value"
                  />
                </a-select>
              </a-form-item>
              <a-form-item label="适用商品" field="product_ids" class="form-span-2">
                <product-binding-tree-select
                  v-model="form.product_ids"
                  mode="batch"
                  placeholder="按分类批量选择适用商品，留空表示全站商品可用"
                />
              </a-form-item>
              <a-form-item label="需持有商品" field="requires_product_ids" class="form-span-2">
                <product-binding-tree-select
                  v-model="form.requires_product_ids"
                  mode="batch"
                  placeholder="用户名下须持有任一所选商品的运行中服务才能领/用，留空表示不限制"
                />
              </a-form-item>
            </div>
          </section>

          <section class="campaign-drawer-section" data-title="备注">
            <div class="campaign-form-grid">
              <a-form-item label="描述" field="description" class="form-span-2">
                <a-textarea v-model="form.description" :autosize="{ minRows: 3, maxRows: 5 }" maxlength="255" />
              </a-form-item>
              <a-form-item label="后台备注" field="remark" class="form-span-2">
                <a-textarea v-model="form.remark" :autosize="{ minRows: 3, maxRows: 5 }" maxlength="255" />
              </a-form-item>
            </div>
          </section>
        </a-form>

        <div class="campaign-drawer-footer">
          <a-button type="outline" @click="closeCampaignDrawer">取消</a-button>
          <a-button :loading="saving" type="primary" @click="submitForm">保存更改</a-button>
        </div>
      </div>
    </a-drawer>
  </page-container>
</template>
<script setup lang="ts">
import './index.less';

import type { FieldRule, FormInstance, TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { IconMore, IconPlus, IconSearch } from '@arco-design/web-vue/es/icon';
import { formatMoneyText } from '@caiwu/shared/finance';
import { computed, reactive, ref } from 'vue';

import type { CouponCampaignPayload, CouponCampaignRecord } from '@/api/admin';
import { adminApi } from '@/api/admin';
import ListPageLayout from '@/components/layout/ListPageLayout.vue';
import PageContainer from '@/components/layout/PageContainer.vue';
import MobileRecordCard from '@/components/mobile-record-card/index.vue';
import ProductBindingTreeSelect from '@/components/product-binding-tree-select/index.vue';
import { AdminPermissions } from '@/constants/permissions';
import { useListPage } from '@/hooks/useListPage';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { arcoTagColor } from '@/utils/arcoStatus';
import { formatDateTime } from '@/utils/format';
import { hasAdminPermission } from '@/utils/permission';
import { errorMessage } from '@/utils/userMessage';

interface CampaignForm {
  id: number | null;
  name: string;
  weekdays: number[];
  trigger_time: string;
  issue_quantity: number;
  valid_duration_hours: number | null;
  discount_type: string;
  discount_scope: string;
  discount_value: number;
  min_amount: number;
  max_discount_amount: number | null;
  billing_cycles: string[];
  product_ids: number[];
  requires_product_ids: number[];
  first_order_only: boolean;
  only_old_client: boolean;
  is_discount: boolean;
  per_user_limit: number | null;
  status: number;
  sort_order: number;
  description: string;
  remark: string;
}

const billingCycleOptions = [
  { label: '月付', value: 'monthly' },
  { label: '季付', value: 'quarterly' },
  { label: '半年付', value: 'semiannually' },
  { label: '年付', value: 'annually' },
];

const weekdayOptions = [
  { label: '周一', value: 1 },
  { label: '周二', value: 2 },
  { label: '周三', value: 3 },
  { label: '周四', value: 4 },
  { label: '周五', value: 5 },
  { label: '周六', value: 6 },
  { label: '周日', value: 0 },
];

const saving = ref(false);
const dialogVisible = ref(false);
const formRef = ref<FormInstance>();
const rowActionState = reactive<Record<string, string>>({});
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);
const canManage = computed(() => hasAdminPermission(AdminPermissions.COUPON_MANAGE));

interface CampaignFilter {
  keyword: string;
  status: string;
}

const {
  filters,
  list: campaigns,
  total,
  loading,
  pagination,
  loadList,
  handleSearch,
  resetFilters,
  handlePaginationChange,
  hasActiveFilters,
} = useListPage<CampaignFilter, CouponCampaignRecord>({
  defaultFilters: { keyword: '', status: '' },
  defaultPageSize: 20,
  onError: (error) => Message.error(errorMessage(error, '加载活动列表失败')),
  fetch: (params) => adminApi.couponCampaigns.list(params),
});

const form = reactive<CampaignForm>(createDefaultForm());

const formRules: Record<string, FieldRule[]> = {
  name: [{ required: true, message: '请输入活动名称' }],
  weekdays: [{ required: true, message: '至少选择一个发放星期' }],
  trigger_time: [{ required: true, message: '请输入发放时间' }],
  issue_quantity: [{ required: true, message: '请输入发放数量' }],
  discount_type: [{ required: true, message: '请选择优惠类型' }],
  discount_scope: [{ required: true, message: '请选择优惠阶段' }],
  discount_value: [{ required: true, message: '请输入优惠值' }],
};

// 覆盖价券：discount_value 即用户实付一口价（最低 0.01），标签随之切换
const discountValueLabel = computed(() => {
  if (form.discount_type === 'percentage') return '折扣值（折后价比例）';
  if (form.discount_type === 'override') return '覆盖价（用户实付）';
  return '优惠金额';
});

// 列宽收敛（1440 可用 1138px，原声明合计 1482px）：
// - 「更新时间」并入「最近发放」末行（改标题为「最近动态」）
// - 操作列只留「编辑 + 更多」，发放/停用/删除收进下拉（复用已有的 mobileActionOptions）
// - ID 72→84（6 位 ID 需 81px）；状态 110→88（只有一枚标签）
const columns: TableColumnData[] = [
  { dataIndex: 'id', title: 'ID', width: 84 },
  { dataIndex: 'campaign', title: '活动信息', width: 196, slotName: 'campaign' },
  { dataIndex: 'schedule', title: '调度规则', width: 216, slotName: 'schedule' },
  { dataIndex: 'rule', title: '优惠规则', width: 204, slotName: 'rule' },
  { dataIndex: 'latest', title: '最近动态', width: 184, slotName: 'latest' },
  { dataIndex: 'status', title: '状态', width: 88, slotName: 'status' },
  { dataIndex: 'operation', title: '操作', width: 164, fixed: 'right', slotName: 'operation' },
];

function createDefaultForm(): CampaignForm {
  return {
    id: null,
    name: '',
    weekdays: [5],
    trigger_time: '18:00:00',
    issue_quantity: 20,
    valid_duration_hours: 48,
    discount_type: 'percentage',
    discount_scope: 'first_month',
    discount_value: 80,
    min_amount: 0,
    max_discount_amount: null,
    billing_cycles: [],
    product_ids: [],
    requires_product_ids: [],
    first_order_only: false,
    only_old_client: false,
    is_discount: true,
    per_user_limit: 1,
    status: 1,
    sort_order: 0,
    description: '',
    remark: '',
  };
}

function resetForm() {
  Object.assign(form, createDefaultForm());
}

function handleDialogClosed() {
  formRef.value?.clearValidate?.();
  resetForm();
}

function closeCampaignDrawer() {
  dialogVisible.value = false;
  handleDialogClosed();
}

function campaignEditDisabled(row: CouponCampaignRecord) {
  return !canManage.value || isRowBusy(row.id) || row.can_update === false;
}

function campaignDeleteDisabled(row: CouponCampaignRecord) {
  return !canManage.value || isRowBusy(row.id) || row.can_delete === false;
}

function campaignLockReason(row: CouponCampaignRecord) {
  return String(row.lock_reason || '活动已生成优惠券批次，不允许删除；编辑仅影响后续批次');
}

async function openCampaignDialog(row?: CouponCampaignRecord) {
  if (!canManage.value) {
    Message.warning('您没有管理优惠券活动的权限');
    return;
  }
  resetForm();
  if (row) {
    form.id = Number(row.id);
    form.name = String(row.name || '');
    form.weekdays = Array.isArray(row.weekdays) ? row.weekdays.map(Number) : [5];
    form.trigger_time = String(row.trigger_time || '18:00:00');
    form.issue_quantity = Number(row.issue_quantity || 1);
    form.valid_duration_hours =
      row.valid_duration_hours === null || row.valid_duration_hours === undefined
        ? null
        : Number(row.valid_duration_hours || 0);
    form.discount_type = String(row.discount_type || 'fixed');
    form.discount_scope = String(row.discount_scope || 'first_month');
    form.discount_value = Number(row.discount_value_raw ?? row.discount_value ?? 0);
    form.min_amount = Number(row.min_amount_raw ?? row.min_amount ?? 0);
    form.max_discount_amount =
      row.max_discount_amount_raw === null || row.max_discount_amount_raw === undefined
        ? null
        : Number(row.max_discount_amount_raw || 0);
    form.billing_cycles = Array.isArray(row.billing_cycles) ? [...row.billing_cycles] : [];
    form.product_ids = Array.isArray(row.product_ids) ? row.product_ids.map(Number).filter(Boolean) : [];
    form.requires_product_ids = Array.isArray(row.requires_product_ids)
      ? row.requires_product_ids.map(Number).filter(Boolean)
      : [];
    form.first_order_only = Boolean(row.first_order_only);
    form.only_old_client = Boolean(row.only_old_client);
    form.is_discount = row.is_discount === undefined ? true : Boolean(row.is_discount);
    form.per_user_limit =
      row.per_user_limit === null || row.per_user_limit === undefined ? null : Number(row.per_user_limit || 0);
    form.status = Number(row.status ?? 1);
    form.sort_order = Number(row.sort_order || 0);
    form.description = String(row.description || '');
    form.remark = String(row.remark || '');
  }
  dialogVisible.value = true;
}

function buildPayload(): CouponCampaignPayload {
  return {
    name: form.name.trim(),
    description: form.description.trim() || null,
    weekdays: form.weekdays.map(Number),
    trigger_time: form.trigger_time || null,
    issue_quantity: Number(form.issue_quantity || 0),
    valid_duration_hours: form.valid_duration_hours === null ? null : Number(form.valid_duration_hours || 0),
    discount_type: form.discount_type,
    discount_scope: form.discount_scope,
    discount_value: Number(form.discount_value || 0),
    min_amount: Number(form.min_amount || 0),
    max_discount_amount: form.max_discount_amount === null ? null : Number(form.max_discount_amount || 0),
    billing_cycles: form.billing_cycles,
    product_ids: form.product_ids.map(Number).filter((id) => id > 0),
    requires_product_ids: form.requires_product_ids.map(Number).filter((id) => id > 0),
    first_order_only: Boolean(form.first_order_only),
    only_old_client: Boolean(form.only_old_client),
    is_discount: Boolean(form.is_discount),
    per_user_limit: form.per_user_limit === null ? null : Number(form.per_user_limit || 0),
    status: Number(form.status ?? 1),
    sort_order: Number(form.sort_order || 0),
    remark: form.remark.trim() || null,
  };
}

async function submitForm() {
  if (!canManage.value) {
    Message.warning('您没有管理优惠券活动的权限');
    return;
  }
  const validateResult = await formRef.value?.validate?.();
  if (validateResult && Object.keys(validateResult).length) return;
  if (!form.weekdays.length) {
    Message.warning('至少选择一个发放星期');
    return;
  }
  if (Number(form.discount_value || 0) <= 0) {
    Message.warning('优惠值必须大于 0');
    return;
  }
  if (form.discount_type === 'percentage' && Number(form.discount_value || 0) > 100) {
    Message.warning('折扣值不能大于 100');
    return;
  }
  if (form.discount_type === 'override' && Number(form.discount_value || 0) < 0.01) {
    Message.warning('覆盖价不能小于 0.01');
    return;
  }
  saving.value = true;
  try {
    const payload = buildPayload();
    if (form.id) {
      await adminApi.couponCampaigns.update(form.id, payload);
      Message.success('活动已更新');
    } else {
      await adminApi.couponCampaigns.create(payload);
      Message.success('活动已创建');
    }
    dialogVisible.value = false;
    await loadList();
  } catch (error) {
    Message.error(errorMessage(error, '保存活动失败'));
  } finally {
    saving.value = false;
  }
}

function rowKey(rowId: number | string) {
  return String(rowId || '');
}

function isRowBusy(rowId: number | string) {
  return Boolean(rowActionState[rowKey(rowId)]);
}

async function runRowAction(
  row: CouponCampaignRecord,
  action: string,
  fallbackMessage: string,
  task: () => Promise<void>,
) {
  const key = rowKey(row.id);
  if (!canManage.value) {
    Message.warning('您没有管理优惠券活动的权限');
    return;
  }
  if (!key || isRowBusy(row.id)) return;
  rowActionState[key] = action;
  try {
    await task();
  } catch (error) {
    Message.error(errorMessage(error, fallbackMessage));
  } finally {
    if (rowActionState[key] === action) delete rowActionState[key];
  }
}

function handleTrigger(row: CouponCampaignRecord) {
  if (!canManage.value) {
    Message.warning('您没有管理优惠券活动的权限');
    return;
  }
  const dialog = Modal.confirm({
    title: '立即发放',
    content: `确认立即发放活动「${row.name || row.id}」的新一批优惠券吗？`,
    okText: '确定',
    cancelText: '取消',
    async onOk() {
      await runRowAction(row, 'trigger', '发放活动批次失败', async () => {
        await adminApi.couponCampaigns.trigger(row.id);
        Message.success('活动批次已发放');
        dialog.close();
        await loadList();
      });
    },
  });
}

async function handleToggleStatus(row: CouponCampaignRecord) {
  if (!canManage.value) {
    Message.warning('您没有管理优惠券活动的权限');
    return;
  }
  await runRowAction(row, 'toggle', '更新活动状态失败', async () => {
    await adminApi.couponCampaigns.toggleStatus(row.id, Number(row.status) !== 1);
    Message.success('活动状态已更新');
    await loadList();
  });
}

function handleDelete(row: CouponCampaignRecord) {
  if (!canManage.value) {
    Message.warning('您没有管理优惠券活动的权限');
    return;
  }
  if (row.can_delete === false) {
    Message.warning(campaignLockReason(row));
    return;
  }
  const dialog = Modal.confirm({
    title: '删除活动',
    content: `确认删除活动「${row.name || row.id}」吗？仅未生成批次的活动可删除。`,
    okText: '确定',
    cancelText: '取消',
    async onOk() {
      await runRowAction(row, 'delete', '删除活动失败', async () => {
        await adminApi.couponCampaigns.delete(row.id);
        Message.success('活动已删除');
        dialog.close();
        await loadList();
      });
    },
  });
}

function mobileActionOptions(row: CouponCampaignRecord) {
  return [
    { label: '编辑', value: 'edit', disabled: campaignEditDisabled(row) },
    {
      label: '立即发放',
      value: 'trigger',
      disabled: !canManage.value || Number(row.status) !== 1 || isRowBusy(row.id),
    },
    {
      content: Number(row.status) === 1 ? '停用' : '启用',
      value: 'toggle',
      disabled: !canManage.value || isRowBusy(row.id),
    },
    { label: '删除', value: 'delete', disabled: campaignDeleteDisabled(row) },
  ];
}

function campaignMobileRows(row: CouponCampaignRecord) {
  return [
    { label: '调度', value: row.schedule_text || scheduleText(row), strong: true },
    { label: '优惠', value: row.discount_label || formatDiscount(row), strong: true },
    {
      label: '类型',
      value: `${row.discount_type_label || discountTypeLabel(row.discount_type)} / ${
        row.discount_scope_label || discountScopeLabel(row.discount_scope)
      }`,
    },
    { label: '数量', value: `${row.issue_quantity || 0} 张` },
    { label: '下次', value: row.next_run_at || '未配置' },
    { label: '生成', value: `${row.generated_coupon_count || 0} 批` },
    { label: '锁定', value: campaignLockReason(row), show: row.can_update === false || row.can_delete === false },
  ];
}

function handleCampaignCardAction(row: CouponCampaignRecord, action: unknown) {
  handleMobileAction(action, row);
}

function handleMobileAction(action: unknown, row: CouponCampaignRecord) {
  if (action === 'edit') openCampaignDialog(row);
  if (action === 'trigger') handleTrigger(row);
  if (action === 'toggle') handleToggleStatus(row);
  if (action === 'delete') handleDelete(row);
}

function discountTypeLabel(value: unknown) {
  if (value === 'percentage') return '折扣券';
  if (value === 'override') return '覆盖价券';
  return '满减券';
}

function discountTypeTheme(value: unknown) {
  if (value === 'fixed') return 'danger';
  if (value === 'override') return 'primary';
  return 'warning';
}

function discountScopeLabel(value: unknown) {
  const map: Record<string, string> = { first_month: '新购优惠', recurring: '持续优惠', renew: '续费优惠' };
  return map[String(value || '')] || '-';
}

function formatDiscount(row: CouponCampaignRecord) {
  const value = Number(row.discount_value_raw ?? row.discount_value ?? 0);
  return row.discount_type === 'percentage' ? `${value}%` : formatMoneyText(value);
}

function scheduleText(row: CouponCampaignRecord) {
  const weekdays = Array.isArray(row.weekdays) ? row.weekdays : [];
  const map = new Map(weekdayOptions.map((item) => [item.value, item.label]));
  const dayText = weekdays.length ? weekdays.map((item) => map.get(Number(item)) || item).join('、') : '未配置星期';
  return `${dayText} ${row.trigger_time || '未配置时间'}`;
}
</script>
