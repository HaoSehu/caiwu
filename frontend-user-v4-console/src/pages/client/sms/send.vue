<template>
  <section class="sms-send">
    <header class="sms-send__head">
      <div>
        <h1 class="sms-send__title">在线发送测试</h1>
        <p class="sms-send__desc">
          单次最多 {{ options?.max_phones ?? 10 }} 个号码。在线测试与 API 调用走同一计费链路，同样扣资源包/余额。
        </p>
      </div>
      <t-button variant="outline" @click="router.push('/client/sms')">返回概览</t-button>
    </header>

    <data-state
      :loading="optionsLoading"
      :error="!optionsLoading && Boolean(optionsError)"
      :error-text="optionsError"
      :empty="false"
      @retry="loadOptions"
    >
      <div class="sms-send__grid">
        <t-form label-align="top" class="sms-form">
          <t-form-item label="签名" help="只列出审核通过且已同步上游的签名">
            <t-select
              v-model="form.signature_id"
              :options="signatureOptions"
              placeholder="选择签名"
              :disabled="signatureOptions.length === 0"
            />
          </t-form-item>

          <t-form-item label="模板" help="选择模板后正文以模板为准；含变量的模板需要在下方填写变量值">
            <t-select
              v-model="form.template_id"
              :options="templateOptions"
              placeholder="选择模板（可选）"
              clearable
              @change="onTemplateChange"
            />
          </t-form-item>

          <t-form-item v-for="name in selectedTemplateVariables" :key="`var-${name}`" :label="`变量 ${name}`">
            <t-input v-model="form.variables[name]" :placeholder="`请输入 ${name} 的值`" />
          </t-form-item>

          <t-form-item label="号码" :help="`每行一个，或用逗号分隔，最多 ${options?.max_phones ?? 10} 个`">
            <t-textarea v-model="form.phones" :autosize="{ minRows: 3, maxRows: 6 }" placeholder="13800000000" />
          </t-form-item>

          <t-form-item label="短信正文" help="选择模板时以模板正文为准；不选模板则按这里的内容发送，正文需包含签名内容">
            <t-textarea v-model="form.content" :autosize="{ minRows: 3, maxRows: 6 }" :maxlength="2000" />
          </t-form-item>

          <t-button theme="primary" :loading="sending" :disabled="!canSend" @click="send">发送测试</t-button>
        </t-form>

        <aside class="sms-budget">
          <h2 class="sms-budget__title">发送预算</h2>
          <dl class="sms-kv">
            <div>
              <dt>资源包可用</dt>
              <dd>{{ (options?.package_available ?? 0).toLocaleString() }} 条</dd>
            </div>
            <div>
              <dt>账户余额</dt>
              <dd>{{ formatCents(options?.balance_cents) }}</dd>
            </div>
            <div>
              <dt>按量单价</dt>
              <dd>{{ formatCents(options?.unit_price_cents) }}/条</dd>
            </div>
          </dl>
          <p class="sms-hint">先扣资源包，不足部分从余额扣。被防刷拦截的号码不计费。</p>
          <p v-if="options && options.signatures.length === 0" class="sms-warn">
            还没有可用的签名，请先到「短信签名」申请并等待审核通过。
          </p>
        </aside>
      </div>
    </data-state>

    <section v-if="result" class="sms-result">
      <h2 class="sms-result__title">
        发送结果
        <t-tag :theme="resultTheme" variant="light" size="small">{{ resultLabel }}</t-tag>
      </h2>
      <dl class="sms-kv">
        <div>
          <dt>总数</dt>
          <dd>{{ result.total }}</dd>
        </div>
        <div>
          <dt>成功</dt>
          <dd>{{ result.success }}</dd>
        </div>
        <div>
          <dt>失败 / 拦截</dt>
          <dd>{{ result.failed }} / {{ result.blocked }}</dd>
        </div>
        <div>
          <dt>计费条数</dt>
          <dd>{{ result.billable_count }}</dd>
        </div>
      </dl>
      <table class="sms-table">
        <thead>
          <tr>
            <th scope="col">号码</th>
            <th scope="col">状态</th>
            <th scope="col">原因</th>
            <th scope="col">计费</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="item in result.items" :key="item.recipient">
            <td>{{ item.recipient }}</td>
            <td>{{ item.status }}</td>
            <td>{{ item.reason_text || '--' }}</td>
            <td>{{ item.billable_count }}</td>
          </tr>
        </tbody>
      </table>
    </section>
  </section>
</template>
<script setup lang="ts">
import DataState from '@caiwu/shared/user-v3/components/DataState.vue';
import { MessagePlugin } from 'tdesign-vue-next/es/message/plugin';
import { computed, onMounted, reactive, ref } from 'vue';
import { useRouter } from 'vue-router';

import smsApi from '@/api/domains/sms';
import { formatCents } from '@/domains/sms/useSmsCenter';
import type { SmsSendOptionsPayload, SmsTestSendResult } from '@/types/sms';

const router = useRouter();

const options = ref<SmsSendOptionsPayload | null>(null);
const optionsLoading = ref(false);
const optionsError = ref('');

const form = reactive({
  signature_id: undefined as number | undefined,
  template_id: undefined as number | undefined,
  phones: '',
  content: '',
  variables: {} as Record<string, string>,
});

const sending = ref(false);
const result = ref<SmsTestSendResult | null>(null);

const templateOptions = computed(() =>
  (options.value?.templates ?? []).map((item) => ({
    label: `${item.name}（${item.is_platform ? '平台预置' : item.scene_label}）`,
    value: item.id,
  })),
);

/** 当前选中模板声明的变量：选中后直接渲染成输入框，不要求用户手敲 ${var} */
const selectedTemplateVariables = computed(() => {
  const selected = (options.value?.templates ?? []).find((item) => item.id === form.template_id);

  return selected?.variables ?? [];
});

function onTemplateChange(value: unknown): void {
  const id = Number(value);
  const selected = (options.value?.templates ?? []).find((item) => item.id === id);

  form.variables = {};

  if (selected) {
    // 正文以模板为准（后端同样以模板覆盖 content），这里只做展示
    form.content = selected.content;
  }
}

const signatureOptions = computed(() =>
  (options.value?.signatures ?? []).map((item) => ({
    label: `${item.name}${item.is_default ? '（默认）' : ''}`,
    value: item.id,
    disabled: !item.sendable,
  })),
);

const parsedPhones = computed(() =>
  form.phones
    .split(/[\s,，;；]+/)
    .map((item) => item.trim())
    .filter((item) => item.length > 0),
);

const canSend = computed(
  () =>
    parsedPhones.value.length > 0 &&
    parsedPhones.value.length <= (options.value?.max_phones ?? 10) &&
    (form.content.trim() !== '' || form.template_id !== undefined) &&
    !sending.value,
);

async function loadOptions(): Promise<void> {
  optionsLoading.value = true;
  optionsError.value = '';
  try {
    const res = await smsApi.sendOptions();
    options.value = res.data ?? null;
  } catch (error) {
    optionsError.value = String((error as Error)?.message || '加载发送选项失败');
    options.value = null;
  } finally {
    optionsLoading.value = false;
  }
}

function buildIdempotencyKey(): string {
  // 幂等键在客户端生成：同一表单重复点击不会产生两条批次
  return `console-sms-${Date.now()}-${Math.random().toString(36).slice(2, 10)}`;
}

async function send(): Promise<void> {
  if (!canSend.value) {
    MessagePlugin.warning('请检查号码数量与正文/模板');
    return;
  }

  sending.value = true;
  try {
    const res = await smsApi.sendTest({
      phones: parsedPhones.value,
      content: form.template_id ? '' : form.content.trim(),
      template_id: form.template_id,
      variables: form.variables,
      signature_id: form.signature_id,
      idempotency_key: buildIdempotencyKey(),
    });
    result.value = (res.data ?? null) as SmsTestSendResult | null;
    MessagePlugin.success(res.message || '已提交发送');
    await loadOptions();
  } catch (error) {
    MessagePlugin.error(String((error as Error)?.message || '发送失败'));
  } finally {
    sending.value = false;
  }
}

const resultTheme = computed<'success' | 'warning' | 'danger' | 'default'>(() => {
  const status = String((result.value as Record<string, unknown> | null)?.status ?? '');

  if (status === 'success') return 'success';
  if (status === 'partial' || status === 'blocked') return 'warning';
  if (status === 'failed') return 'danger';

  return 'default';
});

const resultLabel = computed(() => {
  const status = String((result.value as Record<string, unknown> | null)?.status ?? '');

  if (status === 'success') return '发送成功';
  if (status === 'partial') return '部分成功';
  if (status === 'blocked') return '全部被拦截';
  if (status === 'failed') return '发送失败';

  return '待确认';
});

onMounted(() => {
  void loadOptions();
});
</script>
<style scoped lang="less">
.sms-send {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-l);
}

.sms-send__head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: var(--td-comp-margin-l);
}

.sms-send__title {
  margin: 0;
  font-size: var(--td-font-size-title-large);
  font-weight: 600;
}

.sms-send__desc {
  margin: var(--td-comp-margin-xxs) 0 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
  line-height: 1.6;
}

.sms-send__grid {
  display: grid;
  grid-template-columns: minmax(0, 1.6fr) minmax(0, 1fr);
  gap: var(--td-comp-margin-xl);
}

.sms-form {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-xxs);
}

.sms-budget {
  align-self: start;
  padding: var(--td-comp-margin-m) var(--td-comp-margin-l);
  border: thin solid var(--td-component-stroke);
  border-radius: var(--td-radius-small);
}

.sms-budget__title {
  margin: 0 0 var(--td-comp-margin-m);
  font-size: var(--td-font-size-body-medium);
  font-weight: 600;
}

.sms-kv {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: var(--td-comp-margin-m) var(--td-comp-margin-l);
  margin: 0 0 var(--td-comp-margin-m);

  dt {
    color: var(--td-text-color-secondary);
    font-size: var(--td-font-size-body-small);
  }

  dd {
    margin: 0.25rem 0 0;
    font-size: var(--td-font-size-body-large);
    font-weight: 600;
    font-variant-numeric: tabular-nums;
  }
}

.sms-hint {
  margin: 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
  line-height: 1.6;
}

.sms-warn {
  margin: var(--td-comp-margin-s) 0 0;
  color: var(--td-warning-color);
  font-size: var(--td-font-size-body-small);
}

.sms-result {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-m);
  padding-top: var(--td-comp-margin-l);
  border-top: thin solid var(--td-component-stroke);
}

.sms-result__title {
  display: flex;
  align-items: center;
  gap: var(--td-comp-margin-s);
  margin: 0;
  font-size: var(--td-font-size-body-medium);
  font-weight: 600;
}

.sms-table {
  width: 100%;
  border-collapse: collapse;
  font-size: var(--td-font-size-body-small);

  th,
  td {
    padding: var(--td-comp-margin-s) var(--td-comp-margin-s);
    border-bottom: thin solid var(--td-component-stroke);
    text-align: left;
  }

  th {
    color: var(--td-text-color-secondary);
    font-weight: 500;
  }
}

@media (max-width: @screen-lg-rem) {
  .sms-send__grid {
    grid-template-columns: minmax(0, 1fr);
  }
}
</style>
