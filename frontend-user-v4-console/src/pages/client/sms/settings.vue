<template>
  <section class="sms-settings">
    <header class="sms-settings__head">
      <div>
        <h1 class="sms-settings__title">短信设置</h1>
        <p class="sms-settings__desc">防刷设置会拦截发送；智能检查只发告警、不拦截。两者互不影响。</p>
      </div>
      <t-button variant="outline" @click="router.push('/client/sms')">返回概览</t-button>
    </header>

    <!-- 防刷（拦截型） -->
    <section class="sms-panel">
      <div class="sms-panel__head">
        <h2 class="sms-panel__title">防刷设置</h2>
        <t-tag theme="danger" variant="light" size="small">命中即不发送、不计费</t-tag>
      </div>
      <p class="sms-panel__desc">
        限制单个手机号的发送频率与本账号每日总量。命中以下规则时，该号码不会被发送、也不会计费。
      </p>

      <data-state
        :loading="antiAbuseLoading"
        :error="!antiAbuseLoading && Boolean(antiAbuseError)"
        :error-text="antiAbuseError"
        :empty="false"
        @retry="loadAntiAbuse"
      >
        <t-form v-if="antiAbuse" label-align="top" class="sms-form">
          <t-form-item label="启用防刷">
            <t-switch v-model="antiAbuse.enabled" />
          </t-form-item>
          <div class="sms-form__grid">
            <t-form-item label="同一手机号发送间隔（秒）" help="0 表示不限制">
              <t-input-number v-model="antiAbuse.interval_seconds" :min="0" :max="86400" theme="normal" />
            </t-form-item>
            <t-form-item label="单手机号每小时上限" help="0 表示不限制">
              <t-input-number v-model="antiAbuse.phone_hour_limit" :min="0" :max="1000" theme="normal" />
            </t-form-item>
            <t-form-item label="单手机号每天上限" help="0 表示不限制">
              <t-input-number v-model="antiAbuse.phone_day_limit" :min="0" :max="10000" theme="normal" />
            </t-form-item>
            <t-form-item label="本账号每天发送上限" help="0 表示不限制">
              <t-input-number v-model="antiAbuse.account_day_limit" :min="0" :max="1000000" theme="normal" />
            </t-form-item>
          </div>
          <t-button theme="primary" :loading="antiAbuseSaving" @click="saveAntiAbuse">保存防刷设置</t-button>
        </t-form>
      </data-state>

      <details class="sms-details">
        <summary>最近拦截记录</summary>
        <table v-if="guardEvents.length > 0" class="sms-table">
          <thead>
            <tr>
              <th scope="col">命中时间</th>
              <th scope="col">规则</th>
              <th scope="col">号码</th>
              <th scope="col">当前 / 上限</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="row in guardEvents" :key="row.id">
              <td>{{ row.hit_at }}</td>
              <td>{{ row.rule_label }}</td>
              <td>{{ row.recipient }}</td>
              <td>{{ row.current_value }} / {{ row.limit_value }}</td>
            </tr>
          </tbody>
        </table>
        <p v-else class="sms-hint">暂无拦截记录。</p>
      </details>
    </section>

    <!-- 智能检查（告警型） -->
    <section class="sms-panel">
      <div class="sms-panel__head">
        <h2 class="sms-panel__title">智能检查</h2>
        <t-tag theme="warning" variant="light" size="small">只发提醒，不拦截</t-tag>
      </div>
      <p class="sms-panel__desc">
        开启后自动识别用量异常：本小时条数突增、接收号码数暴增、同一号码被高频发送、发送被额度拦截。
        命中规则会给你绑定的邮箱发一封「用量异常提醒」（可关闭）。
      </p>
      <p class="sms-panel__desc sms-panel__desc--strong">
        这不是封禁，也不会自动拦截发送——拦截由下方「防刷设置」里的发送上限负责。
        新账号在观察期内不会触发判定，开关即时生效。
      </p>

      <data-state
        :loading="smartCheckLoading"
        :error="!smartCheckLoading && Boolean(smartCheckError)"
        :error-text="smartCheckError"
        :empty="false"
        @retry="loadSmartCheck"
      >
        <t-form v-if="smartCheck" label-align="top" class="sms-form">
          <t-form-item label="启用智能检查">
            <t-switch v-model="smartCheck.enabled" />
          </t-form-item>
          <t-form-item label="告警邮箱" help="留空则使用账号绑定邮箱">
            <t-input v-model="smartCheck.alert_email" placeholder="用于接收用量异常提醒" />
          </t-form-item>
          <p v-if="smartCheck.observation.in_observation" class="sms-hint">
            当前处于观察期（至 {{ smartCheck.observation.until || '--' }}），期间不触发判定。
          </p>

          <table class="sms-table">
            <thead>
              <tr>
                <th scope="col">规则</th>
                <th scope="col">阈值</th>
                <th scope="col">倍数</th>
                <th scope="col">来源</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="rule in smartCheck.rules" :key="rule.code">
                <td>{{ rule.label }}</td>
                <td>
                  <t-input-number v-model="rule.threshold" :min="1" :max="1000000" theme="normal" size="small" />
                </td>
                <td>
                  <t-input-number v-model="rule.multiplier" :min="0" :max="100" theme="normal" size="small" />
                </td>
                <td>{{ rule.source === 'tenant' ? '本租户覆盖' : '平台默认' }}</td>
              </tr>
            </tbody>
          </table>

          <t-button theme="primary" :loading="smartCheckSaving" @click="saveSmartCheck">保存智能检查</t-button>
        </t-form>
      </data-state>

      <details class="sms-details">
        <summary>最近命中记录</summary>
        <table v-if="anomalyEvents.length > 0" class="sms-table">
          <thead>
            <tr>
              <th scope="col">命中时间</th>
              <th scope="col">规则</th>
              <th scope="col">指标值 / 阈值</th>
              <th scope="col">状态</th>
              <th scope="col">邮件</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="row in anomalyEvents" :key="row.id">
              <td>{{ row.window_start }}</td>
              <td>{{ row.rule_label }}</td>
              <td>{{ row.metric_value }} / {{ row.threshold }}</td>
              <td>{{ row.status_label }}</td>
              <td>{{ row.email_sent_at || '未发送' }}</td>
            </tr>
          </tbody>
        </table>
        <p v-else class="sms-hint">暂无命中记录。</p>
      </details>
    </section>

    <!-- 接入信息 -->
    <section class="sms-panel">
      <h2 class="sms-panel__title">接入信息</h2>
      <p class="sms-panel__desc">API Key 明文只在创建时展示一次。调用短信接口需要 <code>sms:send</code> 权限。</p>
      <data-state
        :loading="accessLoading"
        :error="!accessLoading && Boolean(accessError)"
        :error-text="accessError"
        :empty="false"
        @retry="loadAccess"
      >
        <template v-if="access">
          <dl class="sms-kv">
            <div>
              <dt>API ID</dt>
              <dd class="sms-code">{{ access.api_id || '尚未创建密钥' }}</dd>
            </div>
            <div>
              <dt>API Key</dt>
              <dd class="sms-code">{{ access.secret_hint ? `••••${access.secret_hint}` : '--' }}</dd>
            </div>
            <div>
              <dt>短信权限</dt>
              <dd>
                <t-tag :theme="access.sms_scope_granted ? 'success' : 'warning'" variant="light" size="small">
                  {{ access.sms_scope_granted ? '已授予 sms:send' : '未授予 sms:send' }}
                </t-tag>
              </dd>
            </div>
          </dl>
          <div class="sms-panel__actions">
            <t-button variant="outline" @click="router.push(access.api_manage_path)">管理 API 密钥</t-button>
            <t-button variant="outline" @click="router.push(access.docs_path)">查看接入文档</t-button>
          </div>
        </template>
      </data-state>
    </section>
  </section>
</template>
<script setup lang="ts">
import DataState from '@caiwu/shared/user-v3/components/DataState.vue';
import { MessagePlugin } from 'tdesign-vue-next/es/message/plugin';
import { onMounted, ref } from 'vue';
import { useRouter } from 'vue-router';

import smsApi from '@/api/domains/sms';
import type {
  SmsAccessInfoPayload,
  SmsAnomalyEventRecord,
  SmsAntiAbuseSettings,
  SmsGuardEventRecord,
  SmsSmartCheckSettings,
} from '@/types/sms';

const router = useRouter();

const antiAbuse = ref<SmsAntiAbuseSettings | null>(null);
const antiAbuseLoading = ref(false);
const antiAbuseError = ref('');
const antiAbuseSaving = ref(false);
const guardEvents = ref<SmsGuardEventRecord[]>([]);

async function loadAntiAbuse(): Promise<void> {
  antiAbuseLoading.value = true;
  antiAbuseError.value = '';
  try {
    const res = await smsApi.antiAbuse();
    antiAbuse.value = res.data ?? null;

    const events = await smsApi.guardEvents({ page: 1, page_size: 10 });
    guardEvents.value = Array.isArray(events.data?.list) ? events.data.list : [];
  } catch (error) {
    antiAbuseError.value = String((error as Error)?.message || '加载防刷设置失败');
    antiAbuse.value = null;
  } finally {
    antiAbuseLoading.value = false;
  }
}

async function saveAntiAbuse(): Promise<void> {
  const current = antiAbuse.value;

  if (!current) return;

  antiAbuseSaving.value = true;
  try {
    const res = await smsApi.updateAntiAbuse({
      enabled: current.enabled,
      interval_seconds: current.interval_seconds,
      phone_hour_limit: current.phone_hour_limit,
      phone_day_limit: current.phone_day_limit,
      account_day_limit: current.account_day_limit,
    });
    antiAbuse.value = res.data ?? current;
    MessagePlugin.success('防刷设置已保存');
  } catch (error) {
    MessagePlugin.error(String((error as Error)?.message || '保存失败'));
  } finally {
    antiAbuseSaving.value = false;
  }
}

const smartCheck = ref<SmsSmartCheckSettings | null>(null);
const smartCheckLoading = ref(false);
const smartCheckError = ref('');
const smartCheckSaving = ref(false);
const anomalyEvents = ref<SmsAnomalyEventRecord[]>([]);

async function loadSmartCheck(): Promise<void> {
  smartCheckLoading.value = true;
  smartCheckError.value = '';
  try {
    const res = await smsApi.smartCheck();
    smartCheck.value = res.data ?? null;

    const events = await smsApi.anomalyEvents({ page: 1, page_size: 10 });
    anomalyEvents.value = Array.isArray(events.data?.list) ? events.data.list : [];
  } catch (error) {
    smartCheckError.value = String((error as Error)?.message || '加载智能检查设置失败');
    smartCheck.value = null;
    anomalyEvents.value = [];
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

    const res = await smsApi.updateSmartCheck({
      enabled: current.enabled,
      alert_email: current.alert_email || undefined,
      rules,
    });
    smartCheck.value = res.data ?? current;
    MessagePlugin.success('智能检查设置已保存');
  } catch (error) {
    MessagePlugin.error(String((error as Error)?.message || '保存失败'));
  } finally {
    smartCheckSaving.value = false;
  }
}

const access = ref<SmsAccessInfoPayload | null>(null);
const accessLoading = ref(false);
const accessError = ref('');

async function loadAccess(): Promise<void> {
  accessLoading.value = true;
  accessError.value = '';
  try {
    const res = await smsApi.accessInfo();
    access.value = res.data ?? null;
  } catch (error) {
    accessError.value = String((error as Error)?.message || '加载接入信息失败');
    access.value = null;
  } finally {
    accessLoading.value = false;
  }
}

onMounted(() => {
  void loadAntiAbuse();
  void loadSmartCheck();
  void loadAccess();
});
</script>
<style scoped lang="less">
.sms-settings {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-l);
}

.sms-settings__head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: var(--td-comp-margin-l);
}

.sms-settings__title {
  margin: 0;
  font-size: var(--td-font-size-title-large);
  font-weight: 600;
}

.sms-settings__desc {
  margin: var(--td-comp-margin-xxs) 0 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
}

.sms-panel {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-m);
  padding: var(--td-comp-margin-l);
  border: thin solid var(--td-component-stroke);
  border-radius: var(--td-radius-small);
}

.sms-panel__head {
  display: flex;
  align-items: center;
  gap: var(--td-comp-margin-s);
}

.sms-panel__title {
  margin: 0;
  font-size: var(--td-font-size-body-medium);
  font-weight: 600;
}

.sms-panel__desc {
  margin: 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
  line-height: 1.6;
}

.sms-panel__desc--strong {
  color: var(--td-text-color-primary);
}

.sms-panel__actions {
  display: flex;
  gap: var(--td-comp-margin-s);
}

.sms-form {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-s);
}

.sms-form__grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 0 var(--td-comp-margin-xl);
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

.sms-kv {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: var(--td-comp-margin-m) var(--td-comp-margin-l);
  margin: 0;

  dt {
    color: var(--td-text-color-secondary);
    font-size: var(--td-font-size-body-small);
  }

  dd {
    margin: 0.25rem 0 0;
    font-weight: 600;
  }
}

.sms-code {
  font-family: var(--td-font-family-monospace, monospace);
  font-size: var(--td-font-size-body-small);
}

.sms-hint {
  margin: 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-size-body-small);
}

.sms-details {
  summary {
    cursor: pointer;
    color: var(--td-text-color-secondary);
    font-size: var(--td-font-size-body-small);
  }
}

@media (max-width: @screen-lg-rem) {
  .sms-form__grid,
  .sms-kv {
    grid-template-columns: minmax(0, 1fr);
  }

  .sms-table {
    display: block;
    overflow-x: auto;
    white-space: nowrap;
  }
}
</style>
