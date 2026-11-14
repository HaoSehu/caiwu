<template>
  <page-container class="coupons-page">
    <!-- 优惠券列表 -->
    <template v-if="activeTab === 'coupons'">
      <a-alert
        v-if="!couponFeatureEnabled"
        type="warning"
        title="当前环境未启用优惠券功能，新增、编辑、启停和删除操作已禁用。"
      />

      <!-- 手机端为卡片形态；桌面端不渲染 data-mobile-view（e2e 契约） -->
      <list-page-layout
        :mobile-view="isMobile ? 'card' : undefined"
        :error="Boolean(error) && !loading"
        :error-text="error || undefined"
        @retry="loadList"
      >
        <template #filter>
          <a-input
            v-model="filters.keyword"
            class="coupons-filter-keyword"
            allow-clear
            placeholder="搜索优惠券名称 / 描述"
            @press-enter="handleSearch"
            @clear="handleSearch"
          >
            <template #suffix><icon-search /></template>
          </a-input>
          <a-select
            v-model="filters.status"
            class="coupons-filter-select"
            allow-clear
            placeholder="状态"
            @change="handleSearch"
          >
            <a-option value="1" label="生效中" />
            <a-option value="0" label="已停用" />
            <a-option value="expired" label="已过期" />
          </a-select>
          <a-select
            v-model="filters.discount_type"
            class="coupons-filter-select"
            allow-clear
            placeholder="类型"
            @change="handleSearch"
          >
            <a-option value="fixed" label="满减券" />
            <a-option value="percentage" label="折扣券" />
          </a-select>
          <a-select
            v-model="filters.discount_scope"
            class="coupons-filter-select"
            allow-clear
            placeholder="优惠阶段"
            @change="handleSearch"
          >
            <a-option value="first_month" label="新购优惠" />
            <a-option value="recurring" label="持续优惠" />
            <a-option value="renew" label="续费优惠" />
          </a-select>
          <a-select
            v-model="filters.distribution_type"
            class="coupons-filter-select"
            allow-clear
            placeholder="发放方式"
            @change="handleSearch"
          >
            <a-option value="public" label="公开优惠券" />
            <a-option value="private" label="私有优惠券" />
          </a-select>
        </template>
        <template #filter-actions>
          <a-button type="primary" @click="handleSearch">查询</a-button>
          <a-button @click="resetFilters">重置</a-button>
        </template>

        <!-- 页面级新建动作放工具栏右侧（Arco Pro list/search-table 口径） -->
        <template #toolbar-right>
          <a-button :disabled="!couponFeatureEnabled || !canManage" type="primary" @click="openCouponDialog()">
            <template #icon><icon-plus /></template>
            新建优惠券
          </a-button>
        </template>

        <div v-if="!isMobile" class="table-scroll">
          <a-table
            row-key="id"
            :data="coupons"
            :columns="columns"
            :loading="loading"
            :pagination="false"
            aria-label="优惠券列表"
          >
            <template #empty>
              <a-empty :description="loading ? '加载中…' : hasActiveFilters ? '未找到匹配结果' : '暂无优惠券'" />
            </template>
            <template #coupon="{ record }">
              <div class="coupon-main">
                <div class="coupon-title-record">
                  <strong>{{ record.name || '-' }}</strong>
                  <a-tag size="small">{{
                    record.distribution_type_label || distributionLabel(record.distribution_type)
                  }}</a-tag>
                  <a-tag v-if="record.coupon_campaign_name" size="small" color="orange">
                    活动：{{ record.coupon_campaign_name }}
                  </a-tag>
                  <a-tag v-if="couponHasLockedFields(record)" size="small" color="gray">部分锁定</a-tag>
                </div>
                <span>{{ record.description || '暂无描述' }}</span>
              </div>
            </template>

            <template #rule="{ record }">
              <div class="coupon-meta">
                <div class="coupon-title-record">
                  <a-tag size="small" :color="arcoTagColor(discountTypeTheme(record.discount_type))">
                    {{ record.discount_type_label || discountTypeLabel(record.discount_type) }}
                  </a-tag>
                  <a-tag size="small" color="arcoblue">
                    {{ record.discount_scope_label || discountScopeLabel(record.discount_scope) }}
                  </a-tag>
                </div>
                <strong>{{ record.discount_label || formatDiscount(record) }}</strong>
                <span>最低消费：{{ formatMoneyText(record.min_amount) }}</span>
                <span v-if="record.max_discount_amount"
                  >最高优惠：{{ formatMoneyText(record.max_discount_amount) }}</span
                >
              </div>
            </template>

            <template #usage="{ record }">
              <div class="coupon-meta">
                <span>已使用 {{ record.used_count || 0 }} 次</span>
                <span>{{ formatLimitText(record.total_usage_limit, record.remaining_stock, '总量') }}</span>
                <span>{{ formatLimitText(record.per_user_limit, null, '每人') }}</span>
              </div>
            </template>

            <template #status="{ record }">
              <!-- 状态原因（如「管理员已手动停用」）宽度开销大且属补充说明，改为 tag 的 title -->
              <a-tag
                :color="arcoTagColor(statusTheme(record.display_status))"
                :title="String(record.display_status_reason || '')"
              >
                {{ record.display_status_label || statusLabel(record) }}
              </a-tag>
            </template>

            <template #validity="{ record }">
              <div class="coupon-meta">
                <span :title="String(record.validity_text || '')">{{ validityText(record) }}</span>
                <span>{{ record.display_status_reason || '-' }}</span>
                <!-- 原「更新时间」列并入此处：审计字段只需知道大概何时动过，详情抽屉有完整时间 -->
                <span class="coupon-meta__dim">更新 {{ String(formatDateTime(record.updated_at)).slice(0, 16) }}</span>
              </div>
            </template>

            <template #operation="{ record }">
              <a-space v-if="!isMobile" size="mini">
                <a-button
                  size="mini"
                  :disabled="couponEditDisabled(record)"
                  type="primary"
                  @click="openCouponDialog(record)"
                >
                  编辑
                </a-button>
                <a-button
                  size="mini"
                  :loading="actionLoading === record.id"
                  :disabled="!couponFeatureEnabled || !canManage"
                  type="text"
                  @click="handleToggleStatus(record)"
                >
                  {{ Number(record.status) === 1 ? '停用' : '启用' }}
                </a-button>
                <a-button
                  size="mini"
                  :disabled="couponDeleteDisabled(record)"
                  status="danger"
                  type="text"
                  @click="handleDelete(record)"
                >
                  删除
                </a-button>
              </a-space>
              <a-dropdown v-else trigger="click" position="br">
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
                <a-button size="small" type="text">更多</a-button>
              </a-dropdown>
            </template>
          </a-table>
        </div>

        <div v-else class="coupon-mobile-list">
          <a-spin :loading="loading">
            <div v-if="coupons.length" class="coupon-mobile-stack">
              <mobile-record-card
                v-for="row in coupons"
                :key="row.id"
                :title="row.name || '-'"
                :subtitle="row.distribution_type_label || distributionLabel(row.distribution_type)"
                :description="row.description || ''"
                :status-label="row.display_status_label || statusLabel(row)"
                :status-theme="statusTheme(row.display_status)"
                :rows="couponMobileRows(row)"
                :action-options="mobileActionOptions(row)"
                @action="handleCouponCardAction(row, $event)"
              />
            </div>
            <a-empty v-else-if="!loading" :description="hasActiveFilters ? '未找到匹配结果' : '暂无优惠券'" />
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
        :title="form.id ? '编辑优惠券' : '新建优惠券'"
        width="min(820px, calc(100vw - 32px))"
        class="coupon-edit-drawer"
        :mask-closable="false"
        :footer="false"
        @close="handleDialogClosed"
      >
        <div class="coupon-drawer-shell">
          <a-alert
            v-if="lockedFields.length"
            type="warning"
            :title="`${lockReason}，部分关键字段不允许修改`"
            style="margin-bottom: 16px"
          />
          <a-form ref="formRef" class="coupon-drawer-form" :model="form" :rules="formRules" label-align="right">
            <section class="coupon-drawer-section" data-title="基础信息">
              <div class="coupon-form-grid">
                <a-form-item label="优惠券名称" field="name">
                  <a-input v-model="form.name" maxlength="120" placeholder="例如：新客首单立减券" />
                </a-form-item>
                <a-form-item label="发放方式" field="distribution_type">
                  <a-select v-model="form.distribution_type" :disabled="isFieldLocked('distribution_type')">
                    <a-option value="public" label="公开优惠券" />
                    <a-option value="private" label="私有优惠券" />
                  </a-select>
                </a-form-item>
                <a-form-item label="优惠类型" field="discount_type">
                  <a-select v-model="form.discount_type" :disabled="isFieldLocked('discount_type')">
                    <a-option value="fixed" label="满减券" />
                    <a-option value="percentage" label="折扣券" />
                    <a-option value="override" label="覆盖价券（一口价）" />
                  </a-select>
                </a-form-item>
                <a-form-item label="优惠阶段" field="discount_scope">
                  <a-select v-model="form.discount_scope" :disabled="isFieldLocked('discount_scope')">
                    <a-option value="first_month" label="新购优惠" />
                    <a-option value="recurring" label="持续优惠" />
                    <a-option value="renew" label="续费优惠" />
                  </a-select>
                </a-form-item>
              </div>
            </section>

            <section class="coupon-drawer-section" data-title="优惠规则">
              <div class="coupon-form-grid">
                <a-form-item :label="discountValueLabel" field="discount_value" :help="discountValueHelp">
                  <a-input-number
                    v-model="form.discount_value"
                    :min="form.discount_type === 'override' ? 0.01 : 0"
                    :max="form.discount_type === 'percentage' ? 100 : 999999999"
                    :precision="form.discount_type === 'override' ? 2 : undefined"
                  />
                </a-form-item>
                <a-form-item label="最低消费金额" field="min_amount" help="按会员折扣后的金额判定，与订单原价可能不同">
                  <a-input-number v-model="form.min_amount" :min="0" :precision="2" />
                </a-form-item>
                <a-form-item
                  label="最高优惠金额"
                  field="max_discount_amount"
                  help="限制单笔订单的减免金额上限；覆盖价券不适用（覆盖价即实付）"
                >
                  <a-input-number
                    v-model="form.max_discount_amount"
                    :min="0"
                    :precision="2"
                    placeholder="留空表示不限制"
                  />
                </a-form-item>
                <a-form-item
                  label="总发放次数上限"
                  field="total_usage_limit"
                  help="限制该券可被领取/直发的总张数；每张券仅可核销一次（退款后不返还）。「持续优惠」券绑定服务后每次续费会继续累计已使用次数，已使用数可能超过发放数"
                >
                  <a-input-number v-model="form.total_usage_limit" :min="0" placeholder="留空表示不限" />
                </a-form-item>
                <a-form-item
                  label="每人可用次数"
                  field="per_user_limit"
                  help="按该用户名下未取消的用券账单数计数（含待支付与已退款）；每人每券最多持有一张，设 1 可在退款后也禁止再次使用"
                >
                  <a-input-number v-model="form.per_user_limit" :min="0" placeholder="留空表示不限" />
                </a-form-item>
                <a-form-item label="排序值" field="sort_order">
                  <a-input-number v-model="form.sort_order" :min="0" />
                </a-form-item>
                <a-form-item label="状态" field="status">
                  <div class="coupon-switch-line">
                    <span>停用</span>
                    <a-switch v-model="form.status" :checked-value="1" :unchecked-value="0" />
                    <span>启用</span>
                  </div>
                </a-form-item>
                <a-form-item label="仅限首单可用" field="first_order_only" help="面向从未成交的用户；与「仅老客」互斥">
                  <a-switch v-model="form.first_order_only" />
                </a-form-item>
                <a-form-item
                  label="仅老客可用"
                  field="only_old_client"
                  help="面向已有成交订单的用户；与「仅限首单」互斥"
                >
                  <a-switch v-model="form.only_old_client" />
                </a-form-item>
                <a-form-item
                  label="与会员折扣叠加"
                  field="is_discount"
                  help="开启：券按会员折后价继续打折（默认）；关闭：本单已有会员折扣减免时该券不生效，二选一"
                >
                  <a-switch v-model="form.is_discount" />
                </a-form-item>
              </div>
            </section>

            <section class="coupon-drawer-section" data-title="时间与范围">
              <div class="coupon-form-grid">
                <a-form-item label="开始时间" field="starts_at">
                  <a-date-picker
                    v-model="form.starts_at"
                    allow-clear
                    enable-time-picker
                    mode="date"
                    format="YYYY-MM-DD HH:mm:ss"
                    value-type="YYYY-MM-DD HH:mm:ss"
                    placeholder="请选择开始时间，留空立即生效"
                  />
                </a-form-item>
                <a-form-item label="结束时间" field="expires_at">
                  <a-date-picker
                    v-model="form.expires_at"
                    allow-clear
                    enable-time-picker
                    mode="date"
                    format="YYYY-MM-DD HH:mm:ss"
                    value-type="YYYY-MM-DD HH:mm:ss"
                    placeholder="请选择结束时间，留空长期有效"
                  />
                </a-form-item>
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

            <section class="coupon-drawer-section" data-title="发放用户">
              <div class="user-picker-head">
                <div>
                  <strong>发放用户</strong>
                  <span>{{
                    form.distribution_type === 'private' ? '私有优惠券至少选择一个用户' : '公开优惠券无需指定客户'
                  }}</span>
                </div>
                <a-tag :color="arcoTagColor(form.distribution_type === 'private' ? 'primary' : 'default')">
                  {{ distributionLabel(form.distribution_type) }}
                </a-tag>
              </div>
              <div v-if="form.distribution_type === 'private'" class="user-picker-body">
                <div class="user-search-row">
                  <a-input
                    v-model="userSearchKeyword"
                    allow-clear
                    :disabled="userOptionsLoading"
                    placeholder="搜索用户 ID / 邮箱 / 手机号 / 昵称"
                    @press-enter="searchUsers"
                    @clear="searchUsers"
                  />
                </div>
                <div class="user-picker-grid">
                  <div>
                    <div class="user-picker-title">搜索结果 {{ userSearchResults.length }} 条</div>
                    <div class="user-list">
                      <button
                        v-for="item in userSearchResults"
                        :key="item.value"
                        type="button"
                        @click="toggleUserSelection(item)"
                      >
                        <strong>{{ item.title }}</strong>
                        <span>{{ item.meta }}</span>
                        <em>{{ form.user_ids.includes(item.value) ? '已选' : '添加' }}</em>
                      </button>
                      <a-empty v-if="!userSearchResults.length" description="暂无搜索结果" />
                    </div>
                  </div>
                  <div>
                    <div class="user-picker-title">已选用户 {{ selectedUsers.length }} 人</div>
                    <div class="user-list">
                      <button
                        v-for="item in selectedUsers"
                        :key="item.value"
                        type="button"
                        @click="removeSelectedUser(item.value)"
                      >
                        <strong>{{ item.title }}</strong>
                        <span>{{ item.meta }}</span>
                        <em>移除</em>
                      </button>
                      <a-empty v-if="!selectedUsers.length" description="还没有选择发放用户" />
                    </div>
                  </div>
                </div>
              </div>
              <a-alert v-else type="info" title="公开优惠券会在客户端公开列表展示，用户领取后再使用。" />
            </section>

            <section class="coupon-drawer-section" data-title="备注">
              <div class="coupon-form-grid">
                <a-form-item label="描述" field="description" class="form-span-2">
                  <a-textarea v-model="form.description" :autosize="{ minRows: 3, maxRows: 5 }" maxlength="255" />
                </a-form-item>
                <a-form-item label="后台备注" field="remark" class="form-span-2">
                  <a-textarea v-model="form.remark" :autosize="{ minRows: 3, maxRows: 5 }" maxlength="255" />
                </a-form-item>
              </div>
            </section>
          </a-form>

          <div class="coupon-drawer-footer">
            <a-button type="outline" @click="closeCouponDrawer">取消</a-button>
            <a-button :loading="saving" type="primary" @click="submitForm">保存更改</a-button>
          </div>
        </div>
      </a-drawer>
    </template>

    <!-- 活动券管理 -->
    <coupon-campaigns v-else />
  </page-container>
</template>
<script setup lang="ts">
import type { FieldRule, FormInstance, TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { IconPlus, IconSearch } from '@arco-design/web-vue/es/icon';
import { formatMoneyText } from '@caiwu/shared/finance';
import { computed, defineAsyncComponent, onMounted, reactive, ref, watch } from 'vue';
import { useRoute } from 'vue-router';

import type { CouponPayload, CouponRecord } from '@/api/admin';
import { adminApi } from '@/api/admin';
import type { AdminUser } from '@/api/user';
import { userApi } from '@/api/user';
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

defineOptions({ name: 'AdminCouponList' });

const CouponCampaigns = defineAsyncComponent(() => import('@/pages/products/coupon-campaigns/index.vue'));

import './index.less';

interface UserOption {
  value: number;
  title: string;
  meta: string;
  label: string;
}

interface CouponForm {
  id: number | null;
  name: string;
  distribution_type: string;
  discount_scope: string;
  discount_type: string;
  discount_value: number;
  min_amount: number;
  max_discount_amount: number | null;
  billing_cycles: string[];
  product_ids: number[];
  requires_product_ids: number[];
  first_order_only: boolean;
  only_old_client: boolean;
  is_discount: boolean;
  user_ids: number[];
  total_usage_limit: number | null;
  per_user_limit: number | null;
  status: number;
  sort_order: number;
  starts_at: string;
  expires_at: string;
  description: string;
  remark: string;
}

const billingCycleOptions = [
  { label: '月付', value: 'monthly' },
  { label: '季付', value: 'quarterly' },
  { label: '半年付', value: 'semiannually' },
  { label: '年付', value: 'annually' },
];

// ── Tab 切换（优惠券 / 活动券）──
const route = useRoute();
const activeTab = ref<'coupons' | 'campaigns'>(resolveCouponTab());

function resolveCouponTab() {
  return route.query.tab === 'campaigns' || route.meta.couponTab === 'campaigns' ? 'campaigns' : 'coupons';
}

function syncTabFromRoute() {
  activeTab.value = resolveCouponTab();
}

onMounted(syncTabFromRoute);
// keep-alive 缓存后本 watch 依然生效：限定在优惠券路由组内，否则离开后会把 activeTab
// 改回 coupons，导致异步子组件（优惠活动）重新挂载并重复请求商品树。
watch(
  () => [route.path, route.query.tab, route.meta.couponTab],
  () => {
    if (route.meta?.keepAliveName !== 'AdminCouponList') return;
    syncTabFromRoute();
  },
);

const saving = ref(false);
const actionLoading = ref<number | string | null>(null);
const dialogVisible = ref(false);
const formRef = ref<FormInstance>();
const couponFeatureEnabled = ref(false);
const userOptions = ref<UserOption[]>([]);
const userSearchResults = ref<UserOption[]>([]);
const userSearchKeyword = ref('');
const userOptionsLoading = ref(false);
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);
const canManage = computed(() => hasAdminPermission(AdminPermissions.COUPON_MANAGE));

interface CouponFilter {
  keyword: string;
  status: string;
  discount_type: string;
  discount_scope: string;
  distribution_type: string;
}

const {
  filters,
  list: coupons,
  total,
  loading,
  error,
  pagination,
  loadList,
  handleSearch: engineHandleSearch,
  resetFilters,
  handlePaginationChange,
  hasActiveFilters,
} = useListPage<CouponFilter, CouponRecord>({
  defaultFilters: { keyword: '', status: '', discount_type: '', discount_scope: '', distribution_type: '' },
  defaultPageSize: 20,
  onError: (error) => Message.error(errorMessage(error, '加载优惠券列表失败')),
  fetch: (params) => adminApi.coupons.list(params),
});

// 筛选条件变化时列表与功能开关并行刷新（分页切换只刷新列表）
function handleSearch() {
  engineHandleSearch();
  loadSummary();
}

const form = reactive<CouponForm>(createDefaultForm());
const lockedFields = ref<string[]>([]);
const lockReason = ref('');

// percentage 的 discount_value 语义是「折后价实付比例」而非折扣减免比例，
// 历史上多次被按打折数误填（填 8 用户只付 8%），表单内直接给出刻度提示
const discountValueHelp = computed(() => {
  if (form.discount_type === 'percentage') {
    return '填 80 表示 8 折，用户实付为折后价的 80%；误填 8 则用户只需付 8%';
  }
  if (form.discount_type === 'override') {
    return '覆盖价即用户实付一口价（如填 1 表示首月 ¥1），最低 ¥0.01，不产生 ¥0 账单';
  }
  return '';
});

const discountValueLabel = computed(() => {
  if (form.discount_type === 'percentage') return '折扣值（折后价比例）';
  if (form.discount_type === 'override') return '覆盖价（用户实付）';
  return '优惠金额';
});

const formRules: Record<string, FieldRule[]> = {
  name: [{ required: true, message: '请输入优惠券名称' }],
  distribution_type: [{ required: true, message: '请选择发放方式' }],
  discount_scope: [{ required: true, message: '请选择优惠阶段' }],
  discount_type: [{ required: true, message: '请选择优惠类型' }],
  discount_value: [{ required: true, message: '请输入优惠值' }],
};

const columns: TableColumnData[] = [
  // 列宽收敛（1440 可用 1138px，原声明合计 1440px）：
  // - 「更新时间」并入「有效期」第三行（审计字段，详情抽屉仍可查）
  // - ID 72→84：6 位 ID 需 82px，原 72 会把末位切掉
  // - 操作 160→192：三个 small 按钮实测需 228px，声明 160 会被内容顶穿
  // - 状态 110→86：标签最宽 86px，状态原因改为 tag 的 title
  { dataIndex: 'id', title: 'ID', width: 84 },
  { dataIndex: 'coupon', title: '优惠券信息', width: 186, slotName: 'coupon' },
  { dataIndex: 'rule', title: '优惠规则', width: 176, slotName: 'rule' },
  { dataIndex: 'usage', title: '使用情况', width: 172, slotName: 'usage' },
  { dataIndex: 'status', title: '状态', width: 86, slotName: 'status' },
  { dataIndex: 'validity', title: '有效期 / 更新', width: 228, slotName: 'validity' },
  { dataIndex: 'operation', title: '操作', width: 180, fixed: 'right', slotName: 'operation' },
];

const selectedUsers = computed(() => {
  return form.user_ids.map((id) => {
    const matched = userOptions.value.find((item) => item.value === Number(id));
    return matched || { value: Number(id), title: `#${id}`, meta: '用户信息加载中', label: `#${id}` };
  });
});

function createDefaultForm(): CouponForm {
  return {
    id: null,
    name: '',
    distribution_type: 'public',
    discount_scope: 'first_month',
    discount_type: 'fixed',
    discount_value: 0,
    min_amount: 0,
    max_discount_amount: null,
    billing_cycles: [],
    product_ids: [],
    requires_product_ids: [],
    first_order_only: false,
    only_old_client: false,
    is_discount: true,
    user_ids: [],
    total_usage_limit: null,
    per_user_limit: null,
    status: 1,
    sort_order: 0,
    starts_at: '',
    expires_at: '',
    description: '',
    remark: '',
  };
}

function resetForm() {
  Object.assign(form, createDefaultForm());
  userSearchKeyword.value = '';
  userSearchResults.value = [];
  lockedFields.value = [];
  lockReason.value = '';
}

function handleDialogClosed() {
  formRef.value?.clearValidate?.();
  resetForm();
}

function closeCouponDrawer() {
  dialogVisible.value = false;
  handleDialogClosed();
}

function couponEditDisabled(row: CouponRecord) {
  return !couponFeatureEnabled.value || !canManage.value || row.can_update === false;
}

function couponDeleteDisabled(row: CouponRecord) {
  return !couponFeatureEnabled.value || !canManage.value || row.can_delete === false;
}

function couponEditDisabledReason(row: CouponRecord) {
  return String(row.lock_reason || '已发放或活动生成的优惠券不允许修改');
}

function couponDeleteDisabledReason(row: CouponRecord) {
  return String(row.delete_reason || '该优惠券当前不允许删除');
}

function isFieldLocked(field: string): boolean {
  return lockedFields.value.includes(field);
}

function couponHasLockedFields(row: CouponRecord): boolean {
  return Array.isArray(row.locked_fields) && row.locked_fields.length > 0;
}

function normalizeUserOption(row: AdminUser): UserOption {
  const id = Number(row.id);
  return {
    value: id,
    title: `#${id} / ${row.email || '未填写邮箱'}`,
    meta: `${row.phone || '未填写手机号'}${row.nickname ? ` / ${row.nickname}` : ''}`,
    label: `#${id} / ${row.email || ''}${row.phone ? ` / ${row.phone}` : ''}${row.nickname ? ` / ${row.nickname}` : ''}`,
  };
}

function mergeUserOptions(items: UserOption[]) {
  const map = new Map(userOptions.value.map((item) => [item.value, item]));
  items.forEach((item) => map.set(item.value, item));
  userOptions.value = Array.from(map.values());
}

async function loadUserOptions(keyword = '') {
  userOptionsLoading.value = true;
  try {
    const trimmed = String(keyword || '').trim();
    const isUserId = /^\d+$/.test(trimmed);
    const response = await userApi.list({
      user_id: isUserId ? Number(trimmed) : undefined,
      keyword: !isUserId ? trimmed || undefined : undefined,
      page_size: 50,
    });
    const items = (response.list || []).map(normalizeUserOption);
    mergeUserOptions(items);
    userSearchResults.value = items;
  } catch (error) {
    Message.error(errorMessage(error, '加载用户列表失败'));
  } finally {
    userOptionsLoading.value = false;
  }
}

async function ensureSelectedUsersLoaded(userIds: number[]) {
  const missingIds = userIds.filter((id) => !userOptions.value.some((item) => item.value === Number(id)));
  if (!missingIds.length) return;
  const results = await Promise.all(
    missingIds.map(async (userId) => {
      const response = await userApi.list({ user_id: Number(userId), page_size: 1 });
      const row = response.list?.[0];
      return row ? normalizeUserOption(row) : null;
    }),
  );
  mergeUserOptions(results.filter(Boolean) as UserOption[]);
}

async function loadSummary() {
  try {
    const response = await adminApi.coupons.summary({
      keyword: filters.keyword || undefined,
      discount_type: filters.discount_type || undefined,
      discount_scope: filters.discount_scope || undefined,
      distribution_type: filters.distribution_type || undefined,
    });
    couponFeatureEnabled.value = Boolean(response.enabled);
  } catch (error) {
    couponFeatureEnabled.value = false;
    Message.error(errorMessage(error, '加载优惠券开关失败'));
  }
}

async function loadData() {
  await Promise.all([loadList(), loadSummary()]);
}

async function openCouponDialog(row?: CouponRecord) {
  if (!canManage.value) {
    Message.warning('您没有管理优惠券的权限');
    return;
  }
  if (!couponFeatureEnabled.value) {
    Message.warning('当前环境未启用优惠券功能');
    return;
  }
  if (row?.can_update === false) {
    Message.warning(couponEditDisabledReason(row));
    return;
  }
  resetForm();
  if (row) {
    lockedFields.value = Array.isArray(row.locked_fields) ? [...row.locked_fields] : [];
    lockReason.value = String(row.lock_reason || '');
    form.id = Number(row.id);
    form.name = String(row.name || '');
    form.distribution_type = String(row.distribution_type || 'public');
    form.discount_scope = String(row.discount_scope || 'first_month');
    form.discount_type = String(row.discount_type || 'fixed');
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
    form.user_ids = Array.isArray(row.user_ids) ? row.user_ids.map(Number).filter(Boolean) : [];
    form.total_usage_limit =
      row.total_usage_limit === null || row.total_usage_limit === undefined ? null : Number(row.total_usage_limit || 0);
    form.per_user_limit =
      row.per_user_limit === null || row.per_user_limit === undefined ? null : Number(row.per_user_limit || 0);
    form.status = Number(row.status ?? 1);
    form.sort_order = Number(row.sort_order || 0);
    form.starts_at = String(row.starts_at || '');
    form.expires_at = String(row.expires_at || '');
    form.description = String(row.description || '');
    form.remark = String(row.remark || '');
  }
  dialogVisible.value = true;
  if (form.user_ids.length) await ensureSelectedUsersLoaded(form.user_ids);
  await loadUserOptions('');
}

function buildPayload(): CouponPayload {
  return {
    name: form.name.trim(),
    description: form.description.trim() || null,
    distribution_type: form.distribution_type,
    discount_scope: form.discount_scope,
    discount_type: form.discount_type,
    discount_value: Number(form.discount_value || 0),
    min_amount: Number(form.min_amount || 0),
    max_discount_amount: form.max_discount_amount === null ? null : Number(form.max_discount_amount || 0),
    billing_cycles: form.billing_cycles,
    product_ids: form.product_ids.map(Number).filter((id) => id > 0),
    requires_product_ids: form.requires_product_ids.map(Number).filter((id) => id > 0),
    first_order_only: Boolean(form.first_order_only),
    only_old_client: Boolean(form.only_old_client),
    is_discount: Boolean(form.is_discount),
    user_ids: form.distribution_type === 'private' ? form.user_ids.map(Number).filter((id) => id > 0) : [],
    total_usage_limit: form.total_usage_limit === null ? null : Number(form.total_usage_limit || 0),
    per_user_limit: form.per_user_limit === null ? null : Number(form.per_user_limit || 0),
    status: Number(form.status ?? 1),
    sort_order: Number(form.sort_order || 0),
    starts_at: form.starts_at || null,
    expires_at: form.expires_at || null,
    remark: form.remark.trim() || null,
  };
}

async function submitForm() {
  if (!canManage.value) {
    Message.warning('您没有管理优惠券的权限');
    return;
  }
  if (!couponFeatureEnabled.value) {
    Message.warning('当前环境未启用优惠券功能');
    return;
  }
  const validateResult = await formRef.value?.validate?.();
  if (validateResult && Object.keys(validateResult).length) return;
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
  if (form.distribution_type === 'private' && !form.user_ids.length) {
    Message.warning('私有优惠券至少需要选择一个发放用户');
    return;
  }
  saving.value = true;
  try {
    const payload = buildPayload();
    if (form.id) {
      await adminApi.coupons.update(form.id, payload);
      Message.success('优惠券已更新');
    } else {
      await adminApi.coupons.create(payload);
      Message.success('优惠券已创建');
    }
    dialogVisible.value = false;
    await loadData();
  } catch (error) {
    Message.error(errorMessage(error, '保存优惠券失败'));
  } finally {
    saving.value = false;
  }
}

async function handleToggleStatus(row: CouponRecord) {
  if (!canManage.value) {
    Message.warning('您没有管理优惠券的权限');
    return;
  }
  if (!couponFeatureEnabled.value) {
    Message.warning('当前环境未启用优惠券功能');
    return;
  }
  actionLoading.value = row.id;
  try {
    await adminApi.coupons.toggleStatus(row.id, Number(row.status) !== 1);
    Message.success('优惠券状态已更新');
    await loadData();
  } catch (error) {
    Message.error(errorMessage(error, '更新优惠券状态失败'));
  } finally {
    actionLoading.value = null;
  }
}

function handleDelete(row: CouponRecord) {
  if (!canManage.value) {
    Message.warning('您没有管理优惠券的权限');
    return;
  }
  if (!couponFeatureEnabled.value) {
    Message.warning('当前环境未启用优惠券功能');
    return;
  }
  if (row.can_delete === false) {
    Message.warning(couponDeleteDisabledReason(row));
    return;
  }
  const dialog = Modal.confirm({
    title: '删除优惠券',
    content: `确认删除优惠券「${row.name || row.id}」吗？未使用的领取和发放记录会一并清理。`,
    okText: '确定',
    cancelText: '取消',
    async onOk() {
      actionLoading.value = row.id;
      try {
        await adminApi.coupons.delete(row.id);
        Message.success('优惠券已删除');
        dialog.close();
        await loadData();
      } catch (error) {
        Message.error(errorMessage(error, '删除优惠券失败'));
      } finally {
        actionLoading.value = null;
      }
    },
  });
}

function mobileActionOptions(row: CouponRecord) {
  return [
    { label: '编辑', value: 'edit', disabled: couponEditDisabled(row) },
    {
      content: Number(row.status) === 1 ? '停用' : '启用',
      value: 'toggle',
      disabled: !couponFeatureEnabled.value || !canManage.value,
    },
    { label: '删除', value: 'delete', disabled: couponDeleteDisabled(row) },
  ];
}

function couponMobileRows(row: CouponRecord) {
  return [
    { label: '优惠', value: row.discount_label || formatDiscount(row), strong: true },
    {
      label: '类型',
      value: `${row.discount_type_label || discountTypeLabel(row.discount_type)} / ${
        row.discount_scope_label || discountScopeLabel(row.discount_scope)
      }`,
    },
    { label: '门槛', value: formatMoneyText(row.min_amount) },
    { label: '库存', value: row.total_usage_limit ? `${row.remaining_stock ?? 0} / ${row.total_usage_limit}` : '不限' },
    { label: '有效期', value: row.validity_text || validityText(row) },
    { label: '活动', value: row.coupon_campaign_name || '', show: Boolean(row.coupon_campaign_name) },
  ];
}

function handleCouponCardAction(row: CouponRecord, action: unknown) {
  handleMobileAction(action, row);
}

function handleMobileAction(action: unknown, row: CouponRecord) {
  if (action === 'edit') openCouponDialog(row);
  if (action === 'toggle') handleToggleStatus(row);
  if (action === 'delete') handleDelete(row);
}

function searchUsers() {
  loadUserOptions(userSearchKeyword.value);
}

function toggleUserSelection(item: UserOption) {
  if (form.user_ids.includes(item.value)) {
    form.user_ids = form.user_ids.filter((id) => id !== item.value);
  } else {
    form.user_ids = [...form.user_ids, item.value];
  }
}

function removeSelectedUser(userId: number) {
  form.user_ids = form.user_ids.filter((id) => id !== Number(userId));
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

function distributionLabel(value: unknown) {
  return value === 'private' ? '私有优惠券' : '公开优惠券';
}

function statusTheme(value: unknown) {
  if (value === 'active') return 'success';
  if (value === 'expired') return 'warning';
  return 'default';
}

function statusLabel(row: CouponRecord) {
  if (row.display_status === 'expired') return '已过期';
  return Number(row.status) === 1 ? '生效中' : '已停用';
}

function formatDiscount(row: CouponRecord) {
  const value = Number(row.discount_value_raw ?? row.discount_value ?? 0);
  return row.discount_type === 'percentage' ? `${value}%` : formatMoneyText(value);
}

function formatLimitText(limit: unknown, remain: unknown, label: string) {
  if (!limit) return `${label}：不限`;
  if (label === '总量') return `${label}：${limit} 次，剩余 ${remain ?? 0} 次`;
  return `${label}：${limit} 次`;
}

function validityText(row: CouponRecord) {
  if (!row.starts_at && !row.expires_at) return '长期有效';
  // 列表里只到日期（YYYY-MM-DD），不带时分：完整时间已由后端 validity_text 提供时优先用它；
  // 自拼兜底文案若带完整时间戳会超过 200px，在双行堆叠里被迫折行、读起来割裂。
  const brief = (value?: string | null) => (value ? String(value).slice(0, 10) : '');
  const start = brief(row.starts_at);
  const end = brief(row.expires_at);
  if (!start && !end) return '长期有效';
  return `${start || '立即生效'} 至 ${end || '长期'}`;
}

onMounted(async () => {
  // 列表由引擎自动加载，此处补功能开关与用户搜索选项
  await Promise.all([loadSummary(), loadUserOptions('')]);
});
</script>
