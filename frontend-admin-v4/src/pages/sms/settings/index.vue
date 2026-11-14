<template>
  <page-container>
    <a-card :bordered="false">
      <a-tabs v-model:active-key="activeTab" type="line" lazy-load>
        <!-- 智能检查 -->
        <a-tab-pane key="smart-check" title="智能检查">
          <a-spin :loading="smartCheckLoading">
            <template v-if="smartCheck">
              <a-alert type="info" class="sms-alert">
                {{ smartCheck.description }}
              </a-alert>

              <a-form :model="smartCheck" layout="vertical" class="sms-form">
                <a-form-item label="观察期（天）" extra="新开通租户在此期间不触发判定；改动不追溯已开通租户">
                  <a-input-number v-model="smartCheck.observation_days" :min="0" :max="90" />
                </a-form-item>
                <a-form-item label="告警冷却（小时）" extra="同一规则在该时间内不重复发信">
                  <a-input-number v-model="smartCheck.cooldown_hours" :min="1" :max="168" />
                </a-form-item>

                <a-table
                  row-key="code"
                  size="small"
                  :data="smartCheck.rules"
                  :columns="ruleColumns"
                  :pagination="false"
                >
                  <template #ruleThreshold="{ record }">
                    <a-input-number v-model="record.threshold" :min="1" :max="1000000" size="small" />
                  </template>
                  <template #ruleMultiplier="{ record }">
                    <a-input-number v-model="record.multiplier" :min="0" :max="100" size="small" />
                  </template>
                </a-table>

                <a-button type="primary" class="sms-save" :loading="smartCheckSaving" @click="saveSmartCheck">
                  保存全局设置
                </a-button>
              </a-form>

              <h3 class="sms-subtitle">最近命中</h3>
              <a-table
                row-key="id"
                size="small"
                :data="anomalies"
                :columns="anomalyColumns"
                :pagination="false"
                :scroll="{ x: 800 }"
              />
            </template>
          </a-spin>
        </a-tab-pane>

        <!-- 按量定价 -->
        <a-tab-pane key="pricing" title="按量定价">
          <a-spin :loading="pricingLoading">
            <template v-if="pricing">
              <a-alert type="info" class="sms-alert">
                资源包不足时超出部分按此单价计费；历史消息已快照单价，改价不影响已发送记录。
              </a-alert>

              <a-form :model="{}" layout="vertical" class="sms-form">
                <a-form-item label="默认单价（元/条）" extra="0 档兜底价，小批量按下单条数就近取档">
                  <a-input-number
                    :model-value="centsToYuan(pricing.default_unit_price_cents)"
                    :min="0"
                    :max="1000"
                    :step="0.001"
                    @update:model-value="setDefaultPriceYuan"
                  />
                </a-form-item>

                <a-form-item
                  label="阶梯"
                  extra="0 档即上方的「默认单价」，不用在这里重复；这里只填更大批量（起订条数 > 0）的价格，不需要阶梯就留空。"
                >
                  <div class="sms-tier-list">
                    <div v-for="(tier, index) in pricing.tiers" :key="index" class="sms-tier">
                      <label>起订条数</label>
                      <a-input-number v-model="tier.min_count" :min="0" size="small" />
                      <label>单价（元）</label>
                      <a-input-number
                        :model-value="centsToYuan(tier.unit_price_cents)"
                        :min="0"
                        :max="1000"
                        :step="0.001"
                        size="small"
                        @update:model-value="(value) => setTierPriceYuan(tier, value)"
                      />
                      <a-button type="text" size="mini" status="danger" @click="removeTier(index)">删除</a-button>
                    </div>
                    <a-button type="outline" size="small" @click="addTier">新增阶梯</a-button>
                  </div>
                </a-form-item>

                <a-button type="primary" :loading="pricingSaving" @click="savePricing">保存定价</a-button>
              </a-form>
            </template>
            <!-- 接口失败时 pricing 为 null：给可重试的空态，否则整片页签是白的 -->
            <a-empty v-else-if="!pricingLoading" description="定价配置未加载">
              <a-button type="primary" @click="loadPricing">重新加载</a-button>
            </a-empty>
          </a-spin>
        </a-tab-pane>

        <!-- 资源包货架 -->
        <a-tab-pane key="skus" title="资源包货架">
          <a-spin :loading="skusLoading">
            <div class="sms-toolbar">
              <span>以下货架项面向所有租户展示；售价由货架项自身维护（短信域自持价格）。</span>
              <a-button type="primary" @click="openSkuDialog">新增货架项</a-button>
            </div>

            <a-table row-key="id" :data="skus" :columns="skuColumns" :pagination="false" :scroll="{ x: 1320 }">
              <template #skuPrice="{ record }"> ¥{{ record.price }} </template>
              <template #skuUnit="{ record }">
                {{ record.unit_price_cents ? `¥${(record.unit_price_cents / 100).toFixed(4)}` : '--' }}
              </template>
              <template #skuStatus="{ record }">
                <a-tag :color="skuStatusMeta(record).color" size="small">{{ skuStatusMeta(record).label }}</a-tag>
              </template>
              <template #skuActions="{ record }">
                <a-space size="mini">
                  <a-button type="text" size="mini" @click="openSkuEdit(record)">编辑</a-button>
                  <a-button v-if="!record.status" type="text" size="mini" @click="toggleSkuStatus(record, true)">
                    上架
                  </a-button>
                  <a-button v-else type="text" size="mini" @click="toggleSkuStatus(record, false)"> 下架 </a-button>
                  <a-button type="text" size="mini" status="danger" @click="removeSku(record)">删除</a-button>
                </a-space>
              </template>
            </a-table>
          </a-spin>
        </a-tab-pane>

        <!-- 模板提交开关：关着时租户不能新建/提审模板 -->
        <a-tab-pane key="template" title="模板提交">
          <a-spin :loading="templateSubmitLoading">
            <div v-if="templateSubmit" class="sms-form">
              <p class="sms-hint">{{ templateSubmit.description }}</p>
              <a-form-item label="允许租户提交模板">
                <a-switch v-model="templateSubmit.enabled" />
              </a-form-item>
              <a-button type="primary" :loading="templateSubmitSaving" @click="saveTemplateSubmit">保存</a-button>
            </div>
            <a-empty v-else-if="!templateSubmitLoading" description="配置未加载">
              <a-button type="primary" @click="loadTemplateSubmit">重新加载</a-button>
            </a-empty>
          </a-spin>
        </a-tab-pane>
      </a-tabs>
    </a-card>

    <a-modal
      v-model:visible="skuDialogVisible"
      :title="editingSkuId ? '编辑货架项' : '新增货架项'"
      :ok-loading="skuSubmitting"
      :on-before-ok="submitSku"
    >
      <a-form :model="skuForm" layout="vertical">
        <a-form-item
          label="编码"
          required
          :extra="editingSkuId ? '编码即官网 /products/sms/{编码} 的定位，创建后不可修改' : '唯一，字母数字与下划线'"
        >
          <a-input v-model="skuForm.code" placeholder="如 sms_1000_30d" :disabled="Boolean(editingSkuId)" />
        </a-form-item>
        <a-form-item label="名称" required>
          <a-input v-model="skuForm.name" placeholder="如 1000 条 / 30 天" />
        </a-form-item>
        <a-form-item label="条数" required>
          <a-input-number v-model="skuForm.count" :min="1" style="width: 100%" />
        </a-form-item>
        <a-form-item label="有效期（天）" required>
          <a-input-number v-model="skuForm.valid_days" :min="1" :max="3650" style="width: 100%" />
        </a-form-item>
        <a-form-item
          label="售价（元）"
          required
          extra="短信是独立售卖域，价格由货架项自持，不再绑定商品；填 0 时该项不可购买"
        >
          <a-input-number v-model="skuForm.price_yuan" :min="0.01" :precision="2" style="width: 100%" />
        </a-form-item>
        <a-form-item label="单条成本">
          <span class="sms-tier-hint">{{ unitPriceHint }}</span>
        </a-form-item>
        <a-form-item label="排序">
          <a-input-number v-model="skuForm.sort_order" :min="0" style="width: 100%" />
        </a-form-item>
        <a-form-item label="描述">
          <a-textarea v-model="skuForm.description" :max-length="500" show-word-limit />
        </a-form-item>
        <a-form-item v-if="editingSkuId" label="上架">
          <a-switch v-model="skuForm.status" />
          <span class="sms-tier-hint">下架后官网货架不再展示，已售出的资源包仍可正常使用</span>
        </a-form-item>
      </a-form>
    </a-modal>
  </page-container>
</template>
<script setup lang="ts">
import type { TableColumnData } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { computed, onMounted, reactive, ref, watch } from 'vue';

import type { SmsPackageSkuRecord, SmsPricingPayload, SmsPricingTier, SmsSmartCheckSettings } from '@/api/admin/sms';
import { smsApi } from '@/api/admin/sms';
import PageContainer from '@/components/layout/PageContainer.vue';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminSmsSettings' });

const activeTab = ref('smart-check');

const smartCheck = ref<SmsSmartCheckSettings | null>(null);
const smartCheckLoading = ref(false);
const smartCheckSaving = ref(false);
const templateSubmit = ref<{ enabled: boolean; description: string } | null>(null);
const templateSubmitLoading = ref(false);
const templateSubmitSaving = ref(false);
const anomalies = ref<Array<Record<string, any>>>([]);

const ruleColumns: TableColumnData[] = [
  { title: '规则', dataIndex: 'label', width: 240 },
  { title: '阈值', slotName: 'ruleThreshold', width: 160 },
  { title: '倍数', slotName: 'ruleMultiplier', width: 160 },
];

const anomalyColumns: TableColumnData[] = [
  { title: '租户', dataIndex: 'user_id', width: 90 },
  { title: '规则', dataIndex: 'rule_label', width: 200 },
  { title: '指标 / 阈值', dataIndex: 'metric_value', width: 130 },
  { title: '状态', dataIndex: 'status_label', width: 130 },
  { title: '窗口', dataIndex: 'window_start', width: 170 },
  { title: '邮件', dataIndex: 'email_sent_at', width: 170 },
];

async function loadSmartCheck(): Promise<void> {
  smartCheckLoading.value = true;
  try {
    smartCheck.value = await smsApi.smartCheck();
    const res = await smsApi.anomalyEvents({ page: 1, page_size: 20 });
    anomalies.value = Array.isArray(res?.list) ? (res.list as Array<Record<string, any>>) : [];
  } catch (err) {
    Message.error(errorMessage(err, '加载智能检查设置失败'));
    smartCheck.value = null;
  } finally {
    smartCheckLoading.value = false;
  }
}

async function saveSmartCheck(): Promise<void> {
  const current = smartCheck.value;

  if (!current) return;

  smartCheckSaving.value = true;
  try {
    const rules: Record<string, { threshold: number; multiplier: number }> = {};
    current.rules.forEach((rule) => {
      rules[rule.code] = { threshold: rule.threshold, multiplier: rule.multiplier };
    });

    smartCheck.value = await smsApi.updateSmartCheck({
      observation_days: current.observation_days,
      cooldown_hours: current.cooldown_hours,
      rules,
    });
    Message.success('全局设置已保存');
  } catch (err) {
    Message.error(errorMessage(err, '保存失败'));
  } finally {
    smartCheckSaving.value = false;
  }
}

const pricing = ref<SmsPricingPayload | null>(null);
const pricingLoading = ref(false);
const pricingSaving = ref(false);

// 后端保证全局定价里一定有 0 档（否则小批量会算出 0 分/条），
// 所以接口返回的 tiers 总是含一条 min_count=0 的追底档。
// 它等价于上面的「默认单价」，在阶梯列表里重复展示会让人误以为多了一条阶梯，
// 而且删了保存又会被后端补回——列表与提交都统一只认 min_count > 0 的阶梯。
function editableTiers(tiers: SmsPricingPayload['tiers'] | undefined) {
  return (tiers ?? []).filter((tier) => Number(tier.min_count) > 0);
}

async function loadPricing(): Promise<void> {
  pricingLoading.value = true;
  try {
    const payload = await smsApi.pricing();
    pricing.value = { ...payload, tiers: editableTiers(payload.tiers) };
  } catch (err) {
    Message.error(errorMessage(err, '加载定价失败'));
    pricing.value = null;
  } finally {
    pricingLoading.value = false;
  }
}

// 页面以「元/条」录入，接口以「分」存储：转换只在这两个函数里做，
// 避免各处各写一份 /100、*100 后位数对不上。
function centsToYuan(cents: number | null | undefined): number {
  return Math.round(Number(cents) || 0) / 100;
}

function yuanToCents(yuan: number | string | null | undefined): number {
  return Math.max(0, Math.round((Number(yuan) || 0) * 100));
}

function setDefaultPriceYuan(value: number | undefined): void {
  if (!pricing.value) return;
  pricing.value.default_unit_price_cents = yuanToCents(value);
}

function setTierPriceYuan(tier: SmsPricingTier, value: number | undefined): void {
  tier.unit_price_cents = yuanToCents(value);
}

function addTier(): void {
  if (!pricing.value) return;
  const existing = pricing.value.tiers.map((tier) => Number(tier.min_count) || 0);
  const nextMin = existing.length ? Math.max(...existing) + 10000 : 10000;
  // 新档默认沿用当前单价，避免出现 0 元/条的阶档被随手保存
  pricing.value.tiers.push({
    min_count: nextMin,
    unit_price_cents: pricing.value.default_unit_price_cents || 0,
  });
}

function removeTier(index: number): void {
  if (!pricing.value) return;
  pricing.value.tiers.splice(index, 1);
}

async function savePricing(): Promise<void> {
  const current = pricing.value;

  if (!current) return;

  pricingSaving.value = true;
  try {
    const payload = await smsApi.updatePricing({
      default_unit_price_cents: current.default_unit_price_cents,
      // 仍按全量覆盖提交，但 0 档交给 default_unit_price_cents 表达，
      // 不把阶梯列表里的追底档重复写一遍
      tiers: editableTiers(current.tiers).map((tier) => ({
        min_count: tier.min_count,
        unit_price_cents: tier.unit_price_cents,
      })),
    });
    pricing.value = { ...payload, tiers: editableTiers(payload.tiers) };
    Message.success('定价已保存');
  } catch (err) {
    Message.error(errorMessage(err, '保存定价失败'));
  } finally {
    pricingSaving.value = false;
  }
}

const skus = ref<SmsPackageSkuRecord[]>([]);
const skusLoading = ref(false);

// 列宽必须写满，否则最后一列（描述）会被挤成几十像素、表头折成两行；
// 总宽与上面 table 的 scroll.x 保持一致，窄屏时整体横向滚动。
const skuColumns: TableColumnData[] = [
  { title: '编码', dataIndex: 'code', width: 150 },
  { title: '名称', dataIndex: 'name', width: 160 },
  { title: '条数', dataIndex: 'count', width: 90 },
  { title: '有效期（天）', dataIndex: 'valid_days', width: 130 },
  { title: '售价（元）', slotName: 'skuPrice', width: 110 },
  { title: '单条成本', slotName: 'skuUnit', width: 120 },
  { title: '状态', slotName: 'skuStatus', width: 100 },
  { title: '描述', dataIndex: 'description', width: 280, ellipsis: true, tooltip: true },
  // 操作列固定右侧：列多时横向滚动也能直接点到编辑/删除
  { title: '操作', slotName: 'skuActions', width: 170, fixed: 'right' },
];

async function loadSkus(): Promise<void> {
  skusLoading.value = true;
  try {
    const res = await smsApi.packageSkus();
    skus.value = Array.isArray(res?.list) ? res.list : [];
  } catch (err) {
    Message.error(errorMessage(err, '加载货架失败'));
    skus.value = [];
  } finally {
    skusLoading.value = false;
  }
}

const skuDialogVisible = ref(false);
const skuSubmitting = ref(false);
// null = 新增；有值 = 编辑该货架项（code 不可改，官网 /products/sms/{code} 靠它定位）
const editingSkuId = ref<number | null>(null);
const skuForm = reactive({
  code: '',
  name: '',
  count: 1000,
  valid_days: 30,
  price_yuan: 19,
  sort_order: 0,
  description: '',
  status: true,
});

// 单条成本只做展示：条数或售价变化时即时给出，便于运营比价
const unitPriceHint = computed(() => {
  const count = Number(skuForm.count) || 0;
  const yuan = Number(skuForm.price_yuan) || 0;

  if (count <= 0 || yuan <= 0) return '--';

  return `¥${(yuan / count).toFixed(4)} / 条`;
});

function openSkuDialog(): void {
  editingSkuId.value = null;
  Object.assign(skuForm, {
    code: '',
    name: '',
    count: 1000,
    valid_days: 30,
    price_yuan: 19,
    sort_order: 0,
    description: '',
    status: true,
  });
  skuDialogVisible.value = true;
}

function openSkuEdit(record: SmsPackageSkuRecord): void {
  editingSkuId.value = Number(record.id);
  Object.assign(skuForm, {
    code: record.code,
    name: record.name,
    count: Number(record.count) || 0,
    valid_days: Number(record.valid_days) || 0,
    price_yuan: Number(record.price) || 0,
    sort_order: Number(record.sort_order) || 0,
    description: record.description || '',
    status: record.status !== false,
  });
  skuDialogVisible.value = true;
}

// 状态列要区分「下架」与「上架但没配价」，否则下架的货架项会被误读成未配价
function skuStatusMeta(record: SmsPackageSkuRecord): { label: string; color: string } {
  if (record.status === false) return { label: '下架', color: 'gray' };
  if (!record.purchasable) return { label: '未配价', color: 'orange' };

  return { label: '可售', color: 'green' };
}

async function toggleSkuStatus(record: SmsPackageSkuRecord, next: boolean): Promise<void> {
  try {
    await smsApi.updatePackageSku(record.id, {
      name: record.name,
      count: Number(record.count) || 0,
      valid_days: Number(record.valid_days) || 0,
      price_cents: Math.round((Number(record.price) || 0) * 100),
      sort_order: Number(record.sort_order) || 0,
      description: record.description || '',
      status: next,
    });
    Message.success(next ? '已上架' : '已下架');
    await loadSkus();
  } catch (err) {
    Message.error(errorMessage(err, next ? '上架失败' : '下架失败'));
  }
}

function removeSku(record: SmsPackageSkuRecord): void {
  Modal.confirm({
    title: '删除货架项',
    content:
      `确认删除「${record.name}」？删除后官网货架不再展示；` +
      '已售出的资源包不受影响（条数、单价、有效期在发放时已快照），但若已有租户购买过，会自动改为下架处理。',
    okText: '删除',
    cancelText: '取消',
    okButtonProps: { status: 'danger' },
    onBeforeOk: async () => {
      try {
        const res = await smsApi.deletePackageSku(record.id);
        if (res?.mode === 'offline') {
          Message.warning('该货架项已有售出资源包，已改为下架（存量资源包不受影响）');
        } else {
          Message.success('货架项已删除');
        }
        await loadSkus();

        return true;
      } catch (err) {
        Message.error(errorMessage(err, '删除失败'));

        return false;
      }
    },
  });
}

async function submitSku(): Promise<boolean> {
  if (!skuForm.code.trim() || !skuForm.name.trim()) {
    Message.warning('请填写编码与名称');
    return false;
  }

  if (!skuForm.price_yuan || skuForm.price_yuan <= 0) {
    Message.warning('请填写大于 0 的售价');
    return false;
  }

  skuSubmitting.value = true;
  try {
    const payload: Record<string, unknown> = {
      name: skuForm.name.trim(),
      count: skuForm.count,
      valid_days: skuForm.valid_days,
      price_cents: Math.round(Number(skuForm.price_yuan) * 100),
      sort_order: skuForm.sort_order,
      description: skuForm.description.trim() || undefined,
    };

    if (editingSkuId.value) {
      // code 不提交：改码会让已经发出去的 /products/sms/{code} 全部失效
      payload.status = skuForm.status;
      await smsApi.updatePackageSku(editingSkuId.value, payload);
      Message.success('货架项已更新（已售出的资源包不受影响）');
    } else {
      payload.code = skuForm.code.trim();
      await smsApi.createPackageSku(payload);
      Message.success('货架项已创建');
    }

    await loadSkus();

    return true;
  } catch (err) {
    Message.error(errorMessage(err, editingSkuId.value ? '保存失败' : '创建失败'));

    return false;
  } finally {
    skuSubmitting.value = false;
  }
}

// 懒加载页签数据：只在实际切到该页时请求，避免进页即打三个接口
watch(activeTab, (tab) => {
  if (tab === 'pricing' && !pricing.value) void loadPricing();
  if (tab === 'skus' && skus.value.length === 0) void loadSkus();
  if (tab === 'template' && !templateSubmit.value) void loadTemplateSubmit();
});

async function loadTemplateSubmit(): Promise<void> {
  templateSubmitLoading.value = true;
  try {
    templateSubmit.value = await smsApi.templateSubmit();
  } catch (err) {
    Message.error(errorMessage(err, '加载模板提交配置失败'));
    templateSubmit.value = null;
  } finally {
    templateSubmitLoading.value = false;
  }
}

async function saveTemplateSubmit(): Promise<void> {
  if (!templateSubmit.value) return;

  templateSubmitSaving.value = true;
  try {
    templateSubmit.value = await smsApi.updateTemplateSubmit({ enabled: templateSubmit.value.enabled });
    Message.success('已保存');
  } catch (err) {
    Message.error(errorMessage(err, '保存失败'));
  } finally {
    templateSubmitSaving.value = false;
  }
}

onMounted(() => {
  void loadSmartCheck();
  void loadTemplateSubmit();
});
</script>
<style scoped lang="less">
.sms-alert {
  margin-bottom: 16px;
}

.sms-form {
  max-width: 720px;
}

.sms-hint {
  margin: 0 0 16px;
  color: var(--color-text-3);
  font-size: 12px;
  line-height: 1.6;
}

.sms-save {
  margin-top: 16px;
}

.sms-subtitle {
  margin: 24px 0 10px;
  font-size: 14px;
  font-weight: 600;
}

.sms-tier-list {
  display: flex;
  flex-direction: column;
  gap: 10px;
}

.sms-tier {
  display: flex;
  align-items: center;
  gap: 8px;

  label {
    color: var(--color-text-3);
    font-size: 12px;
  }

  :deep(.arco-input-number) {
    width: 120px;
  }
}

.sms-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  margin-bottom: 14px;
  color: var(--color-text-3);
  font-size: 13px;
}
</style>
