<template>
  <page-container>
    <div class="integration-plugins-page" :data-mobile-view="isMobile ? 'card' : undefined">
      <a-card :bordered="false">
        <div class="plugins-toolbar">
          <a-tabs :active-key="activeDomain" @change="handleDomainChange">
            <a-tab-pane v-for="tab in domainTabs" :key="tab.value" :title="tab.label" />
          </a-tabs>
          <a-space>
            <a-button v-if="canManagePlugins" type="primary" :loading="scanning" @click="scanPlugins">
              扫描插件
            </a-button>
          </a-space>
        </div>
      </a-card>

      <div v-if="loading" class="plugins-state">
        <a-spin tip="正在加载插件" />
      </div>
      <a-empty v-else-if="plugins.length === 0" description="当前目录没有可安装插件" />
      <template v-else>
        <p v-if="pluginTotal > plugins.length" class="plugins-truncated">
          当前目录共 {{ pluginTotal }} 个插件，本页展示前 {{ plugins.length }} 个；请按域切换查看其余插件。
        </p>
        <section class="plugin-grid">
          <article v-for="plugin in plugins" :key="`${plugin.domain}:${plugin.slug}`" class="plugin-card">
            <div class="plugin-card__main">
              <div class="plugin-card__icon">
                {{ domainLabel(plugin.domain).slice(0, 1) }}
              </div>
              <div class="plugin-card__body">
                <div class="plugin-card__title">
                  <strong>{{ plugin.name }}</strong>
                  <a-tag :color="plugin.is_enabled ? 'green' : plugin.is_installed ? 'orange' : undefined">
                    {{ pluginStatusText(plugin) }}
                  </a-tag>
                  <a-tag v-if="plugin.has_update" color="orange">有可用更新</a-tag>
                </div>
                <p>{{ plugin.slug }} / {{ plugin.key }}</p>
                <div class="plugin-meta">
                  <span>{{ domainLabel(plugin.domain) }}</span>
                  <span>v{{ plugin.version || '-' }}</span>
                </div>
                <div class="plugin-observability">
                  <a-tag v-if="plugin.latest_runtime_log" size="small" :color="runtimeStatusColor(plugin)">
                    {{ latestRuntimeText(plugin) }}
                  </a-tag>
                </div>
              </div>
            </div>

            <div class="plugin-actions">
              <a-button
                v-if="!plugin.is_installed && canManagePlugins"
                type="primary"
                :loading="actionLoading === actionKey(plugin, 'install')"
                @click="installPlugin(plugin)"
              >
                安装
              </a-button>
              <template v-else>
                <a-button type="outline" @click="openConfig(plugin)">{{ canManagePlugins ? '管理' : '查看' }}</a-button>
                <a-button
                  v-if="canManagePlugins && plugin.has_update"
                  type="primary"
                  :loading="actionLoading === actionKey(plugin, 'upgrade')"
                  @click="upgradePlugin(plugin)"
                >
                  同步升级
                </a-button>
                <a-button
                  v-if="plugin.is_enabled && canManagePlugins"
                  status="warning"
                  type="outline"
                  :loading="actionLoading === actionKey(plugin, 'disable')"
                  @click="disablePlugin(plugin)"
                >
                  停用
                </a-button>
                <a-button
                  v-else-if="canManagePlugins"
                  status="success"
                  type="outline"
                  :loading="actionLoading === actionKey(plugin, 'enable')"
                  :disabled="isEnableDisabled(plugin)"
                  :title="enableDisabledReason(plugin)"
                  @click="enablePlugin(plugin)"
                >
                  启用
                </a-button>
                <a-button
                  v-if="canTestPlugins"
                  type="text"
                  :loading="actionLoading === actionKey(plugin, 'health')"
                  @click="healthCheck(plugin)"
                >
                  检测
                </a-button>
                <a-button v-if="plugin.id && plugin.is_enabled" type="text" @click="openRuntimeLogs(plugin)">
                  日志
                </a-button>
                <a-button
                  v-if="canManagePlugins && !plugin.is_enabled"
                  status="danger"
                  type="text"
                  :loading="actionLoading === actionKey(plugin, 'delete')"
                  @click="deletePlugin(plugin)"
                >
                  删除
                </a-button>
              </template>
            </div>
          </article>
        </section>
      </template>

      <a-drawer
        v-model:visible="configVisible"
        :width="560"
        :title="currentPlugin ? `${currentPlugin.name} 管理` : '插件管理'"
        @cancel="configVisible = false"
      >
        <template v-if="currentPlugin">
          <div class="plugin-detail">
            <dl>
              <div>
                <dt>插件目录</dt>
                <dd>{{ currentPlugin.slug }}</dd>
              </div>
              <div>
                <dt>业务标识</dt>
                <dd>{{ currentPlugin.key }}</dd>
              </div>
              <div>
                <dt>入口类</dt>
                <dd>{{ currentPlugin.entry_class || '-' }}</dd>
              </div>
              <div>
                <dt>安装时间</dt>
                <dd>{{ formatDateTime(currentPlugin.installed_at) }}</dd>
              </div>
            </dl>
          </div>

          <a-form :model="configForm" layout="vertical" class="plugin-config-form">
            <template v-for="field in visibleSchema" :key="field.key">
              <a-divider v-if="field.type === 'divider'" align="left">{{ fieldLabel(field) }}</a-divider>
              <a-alert
                v-else-if="field.type === 'notice'"
                class="plugin-config-notice"
                :type="noticeTheme(field)"
                :title="field.content || field.description || fieldLabel(field)"
              />
              <a-form-item v-else :label="fieldLabel(field)" :class="fieldWidthClass(field)">
                <a-switch
                  v-if="field.type === 'switch'"
                  v-model="configForm[field.key]"
                  :disabled="!canManagePlugins || field.disabled"
                />
                <a-select
                  v-else-if="field.type === 'select' || field.type === 'multi_select'"
                  v-model="configForm[field.key]"
                  :multiple="field.type === 'multi_select'"
                  :placeholder="fieldPlaceholder(field)"
                  :disabled="!canManagePlugins || field.disabled"
                  allow-clear
                >
                  <a-option
                    v-for="option in fieldOptions(field)"
                    :key="String(option.value)"
                    :label="option.label"
                    :value="option.value"
                  />
                </a-select>
                <a-radio-group
                  v-else-if="field.type === 'radio'"
                  v-model="configForm[field.key]"
                  :disabled="!canManagePlugins || field.disabled"
                >
                  <a-radio
                    v-for="option in fieldOptions(field)"
                    :key="String(option.value)"
                    :value="option.value"
                    :label="option.label"
                  />
                </a-radio-group>
                <a-checkbox-group
                  v-else-if="field.type === 'checkbox'"
                  v-model="configForm[field.key]"
                  :disabled="!canManagePlugins || field.disabled"
                >
                  <a-checkbox v-for="option in fieldOptions(field)" :key="String(option.value)" :value="option.value">
                    {{ option.label }}
                  </a-checkbox>
                </a-checkbox-group>
                <a-input-number
                  v-else-if="field.type === 'number'"
                  v-model="configForm[field.key]"
                  :min="field.min ?? 0"
                  :max="field.max"
                  :step="field.step"
                  :placeholder="fieldPlaceholder(field)"
                  :disabled="!canManagePlugins || field.disabled"
                />
                <a-input v-else-if="field.type === 'readonly'" :model-value="readonlyValue(field)" readonly />
                <div v-else-if="isSmtpAccountsField(field)" class="smtp-account-manager">
                  <div v-if="smtpAccounts.length" class="smtp-account-list">
                    <div
                      v-for="(account, index) in smtpAccounts"
                      :key="`${account.__index ?? 'new'}-${index}`"
                      class="smtp-account-item"
                    >
                      <div class="smtp-account-item__main">
                        <div class="smtp-account-item__title">
                          <strong>{{ account.host || '-' }}</strong>
                          <a-tag :color="account.enabled === false ? undefined : 'green'">
                            {{ account.enabled === false ? '已暂停' : '已开启' }}
                          </a-tag>
                        </div>
                        <div class="smtp-account-item__meta">
                          <span>{{ account.username || '-' }}</span>
                          <span>端口 {{ account.port || '-' }}</span>
                          <span>{{ account.encryption || '自动加密' }}</span>
                          <span>{{
                            account.password_configured || account.password ? '密码已配置' : '密码未配置'
                          }}</span>
                        </div>
                      </div>
                      <a-dropdown
                        v-if="smtpAccountActionOptions(account).length"
                        trigger="click"
                        position="br"
                        @select="(value: unknown) => handleSmtpAccountAction(String(value), index)"
                      >
                        <a-button type="text" shape="square" aria-label="更多操作">
                          <icon-more />
                        </a-button>
                        <template #content>
                          <a-doption
                            v-for="option in smtpAccountActionOptions(account)"
                            :key="String(option.value)"
                            :value="option.value"
                          >
                            {{ option.content }}
                          </a-doption>
                        </template>
                      </a-dropdown>
                    </div>
                  </div>
                  <a-empty v-else description="暂无 SMTP 账号" />
                  <a-button
                    v-if="canManagePlugins"
                    type="outline"
                    class="smtp-account-add"
                    @click="openSmtpAccountDialog()"
                  >
                    新建账号
                  </a-button>
                </div>
                <secret-input
                  v-else-if="isSecretTextareaField(field)"
                  v-model="configForm[field.key]"
                  multiline
                  :auto-size="{ minRows: textareaMinRows(field), maxRows: 10 }"
                  :has-value="fieldHasSecretValue(field)"
                  :placeholder="fieldPlaceholder(field)"
                  :disabled="!canManagePlugins || field.disabled"
                  :reset-key="`plugin:${currentPlugin?.id || 'new'}:${field.key}`"
                  :can-reveal="canRevealPluginSecrets"
                  :reveal="() => revealPluginSecret(field)"
                  @edited-change="(value: boolean) => (editedSecretKeys[field.key] = value)"
                  @reveal-error="(error: unknown) => Message.error(errorMessage(error, '读取密钥失败'))"
                />
                <a-textarea
                  v-else-if="field.type === 'textarea' || field.type === 'json'"
                  v-model="configForm[field.key]"
                  :auto-size="{ minRows: textareaMinRows(field), maxRows: 10 }"
                  :placeholder="fieldPlaceholder(field)"
                  :disabled="!canManagePlugins || field.disabled"
                />
                <a-input
                  v-else-if="isSecretInputField(field)"
                  :model-value="secretInputDisplayValue(field)"
                  :placeholder="fieldPlaceholder(field)"
                  :disabled="!canManagePlugins || field.disabled"
                  @focus="handleSecretFocus(field)"
                  @update:model-value="(value: string) => handleSecretInput(field, value)"
                >
                  <template v-if="fieldHasSecretValue(field) && canRevealPluginSecrets" #suffix>
                    <span
                      class="plugin-secret-toggle"
                      role="button"
                      tabindex="0"
                      :aria-label="isSecretVisible(field) ? '隐藏明文' : '显示明文'"
                      @click.stop="toggleSecretVisibility(field)"
                      @keydown.enter.prevent.stop="toggleSecretVisibility(field)"
                      @keydown.space.prevent.stop="toggleSecretVisibility(field)"
                    >
                      <icon-eye-invisible v-if="isSecretVisible(field)" />
                      <icon-eye v-else />
                    </span>
                  </template>
                </a-input>
                <a-input
                  v-else
                  v-model="configForm[field.key]"
                  :type="inputType(field) === 'password' ? 'password' : 'text'"
                  :placeholder="fieldPlaceholder(field)"
                  :disabled="!canManagePlugins || field.disabled"
                />
              </a-form-item>
            </template>
          </a-form>

          <div v-if="canTestPlugins && supportsSmsTest" class="plugin-test-section">
            <a-divider />
            <div class="plugin-test-section__header">
              <strong>发送测试短信</strong>
              <span class="plugin-test-section__hint">向指定手机号发送一条验证码测试短信</span>
            </div>
            <a-space direction="vertical" fill>
              <a-input v-model="smsTestPhone" placeholder="请输入手机号码" :max-length="20" />
              <a-button long type="outline" :loading="smsTesting" @click="sendTestSms"> 发送测试短信 </a-button>
            </a-space>
          </div>

          <div v-if="canTestPlugins && supportsSmsPresets" class="plugin-test-section">
            <a-divider />
            <div class="plugin-test-section__header">
              <strong>预置短信模板</strong>
              <span class="plugin-test-section__hint">只读查看插件内置模板；发送按业务模板渲染，不提交服务商审核</span>
            </div>
            <a-space direction="vertical" fill>
              <a-button long type="text" :loading="smsPresetsLoading" @click="loadSmsPresets">
                {{ smsPresets.length ? '重新加载预置模板' : '加载预置模板' }}
              </a-button>
              <div v-if="smsPresets.length" class="plugin-test-section__hint">
                共 {{ smsPresets.length }} 条预置模板
              </div>
              <div v-if="smsPresets.length" class="sms-preset-group">
                <div v-for="preset in smsPresets" :key="preset.code || preset.title" class="sms-preset-item">
                  <strong>{{ preset.title }}</strong>
                  <span class="sms-preset-item__content">{{ preset.content }}</span>
                  <span v-if="preset.variables?.length" class="sms-preset-item__variables">
                    变量：{{ preset.variables.join('、') }}
                  </span>
                </div>
              </div>
            </a-space>
          </div>
        </template>

        <template #footer>
          <a-space>
            <a-button @click="configVisible = false">关闭</a-button>
            <a-button
              v-if="canManagePlugins"
              type="primary"
              :loading="savingConfig"
              :disabled="!currentPlugin?.id"
              @click="saveConfig"
            >
              保存
            </a-button>
          </a-space>
        </template>
      </a-drawer>

      <a-modal
        v-model:visible="smtpAccountDialogVisible"
        :title="editingSmtpAccountIndex >= 0 ? '编辑 SMTP 账号' : '新建 SMTP 账号'"
        :width="520"
        ok-text="确定"
        :ok-loading="savingConfig"
        :mask-closable="false"
        @ok="confirmSmtpAccount"
      >
        <a-form :model="smtpAccountForm" layout="vertical" class="smtp-account-form">
          <a-form-item label="SMTP 主机">
            <a-input v-model="smtpAccountForm.host" placeholder="请输入 SMTP 主机" />
          </a-form-item>
          <a-form-item label="SMTP 端口">
            <a-input-number v-model="smtpAccountForm.port" :min="1" :max="65535" />
          </a-form-item>
          <a-form-item label="账号">
            <a-input v-model="smtpAccountForm.username" placeholder="请输入账号" />
          </a-form-item>
          <a-form-item label="密码">
            <secret-input
              v-if="editingSmtpAccountIndex >= 0 && smtpAccountForm.password_configured"
              v-model="smtpAccountForm.password"
              :has-value="smtpAccountForm.password_configured"
              placeholder="已配置，留空表示不修改"
              :reset-key="`smtp:${currentPlugin?.id || 'new'}:${smtpAccountForm.__index ?? editingSmtpAccountIndex}`"
              :can-reveal="canRevealPluginSecrets"
              :reveal="revealSmtpAccountPassword"
              @edited-change="(value: boolean) => (smtpAccountPasswordEdited = value)"
              @reveal-error="(error: unknown) => Message.error(errorMessage(error, '读取 SMTP 密码失败'))"
            />
            <a-input
              v-else
              v-model="smtpAccountForm.password"
              type="password"
              :placeholder="editingSmtpAccountIndex >= 0 ? '已配置，留空表示不修改' : '请输入密码'"
            />
          </a-form-item>
          <a-form-item label="发件名称">
            <a-input v-model="smtpAccountForm.from_name" placeholder="请输入发件名称" />
          </a-form-item>
          <a-form-item label="加密方式">
            <a-select v-model="smtpAccountForm.encryption" allow-clear>
              <a-option label="自动" value="" />
              <a-option label="SSL" value="ssl" />
              <a-option label="TLS" value="tls" />
              <a-option label="无" value="none" />
            </a-select>
          </a-form-item>
          <a-form-item label="状态">
            <a-switch v-model="smtpAccountForm.enabled" />
          </a-form-item>
        </a-form>
      </a-modal>
      <a-modal
        v-model:visible="emailTestVisible"
        title="发送测试邮件"
        :width="480"
        ok-text="发送测试"
        :ok-loading="emailTesting"
        :mask-closable="false"
        :on-before-ok="sendTestEmail"
      >
        <a-form :model="emailTestForm" layout="vertical" class="email-test-form">
          <a-form-item
            label="收件人邮箱"
            field="to"
            :validate-status="emailTestErrors.to ? 'error' : undefined"
            :help="emailTestErrors.to || undefined"
          >
            <a-input v-model="emailTestForm.to" placeholder="请输入收件人邮箱" @change="clearEmailTestError('to')" />
          </a-form-item>
        </a-form>
      </a-modal>
    </div>
  </page-container>
</template>
<script setup lang="ts">
import './index.less';

import { Message, Modal } from '@arco-design/web-vue';
import { IconEye, IconEyeInvisible, IconMore } from '@arco-design/web-vue/es/icon';
import { computed, onMounted, reactive, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import type {
  IntegrationPluginConfigSchema,
  IntegrationPluginDomain,
  IntegrationPluginRecord,
  IntegrationPluginUpgradeResponse,
} from '@/api/admin/plugins';
import { pluginsApi } from '@/api/admin/plugins';
import PageContainer from '@/components/layout/PageContainer.vue';
import SecretInput from '@/components/secret-input/index.vue';
import { AdminPermissions } from '@/constants/permissions';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { formatDateTime } from '@/utils/format';
import { hasAdminPermission } from '@/utils/permission';
import { errorMessage } from '@/utils/userMessage';

defineOptions({ name: 'AdminIntegrationPlugins' });

const router = useRouter();
const route = useRoute();
// 与 index.less 的 `max-width: 767.98px` 同源；插件列表本身是卡片网格，手机端单列即卡片形态。
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

interface SmtpAccountForm {
  __index: number | null;
  host: string;
  port: number;
  username: string;
  password: string;
  from_name: string;
  encryption: string;
  enabled: boolean;
  password_configured: boolean;
}

const domainTabs: Array<{ value: IntegrationPluginDomain; label: string }> = [
  { value: 'captcha', label: '人机验证' },
  { value: 'verification', label: '实名认证' },
  { value: 'payment', label: '支付渠道' },
  { value: 'mail', label: '邮件发送' },
  { value: 'sms', label: '短信发送' },
  { value: 'upstream', label: '上游开通' },
  { value: 'addons', label: '功能扩展' },
];

const singleEnabledDomains = new Set<IntegrationPluginDomain>(['captcha', 'verification', 'mail', 'sms']);
const activeDomain = ref<IntegrationPluginDomain>(resolveRouteDomain());
const plugins = ref<IntegrationPluginRecord[]>([]);
const loading = ref(false);
const scanning = ref(false);
const savingConfig = ref(false);
const actionLoading = ref('');
const configVisible = ref(false);
const currentPlugin = ref<IntegrationPluginRecord | null>(null);
const configForm = reactive<Record<string, any>>({});
const smtpAccountDialogVisible = ref(false);
const editingSmtpAccountIndex = ref(-1);
const smtpAccountForm = reactive<SmtpAccountForm>({
  __index: null,
  host: '',
  port: 465,
  username: '',
  password: '',
  from_name: '',
  encryption: '',
  enabled: true,
  password_configured: false,
});

const currentSchema = computed(() => currentPlugin.value?.config_schema || []);
const visibleSchema = computed(() => currentSchema.value.filter((field) => isFieldVisible(field)));
const smtpAccounts = computed<SmtpAccountForm[]>(() => (Array.isArray(configForm.accounts) ? configForm.accounts : []));

const emailTestVisible = ref(false);
const emailTesting = ref(false);
const testingAccountIndex = ref(-1);
const emailTestForm = reactive({ to: '' });
const emailTestErrors = reactive<Record<'to', string>>({
  to: '',
});
const canManagePlugins = computed(() => hasAdminPermission(AdminPermissions.INTEGRATION_PLUGIN_MANAGE));
const canTestPlugins = computed(() => hasAdminPermission(AdminPermissions.INTEGRATION_PLUGIN_TEST));
const canRevealPluginSecrets = computed(() => hasAdminPermission(AdminPermissions.INTEGRATION_PLUGIN_SECRET_REVEAL));
const EMAIL_PATTERN = /^[^\s@]+@[^\s@][^\s.@]*\.[^\s@]+$/;

const smsTestPhone = ref('');
const smsTesting = ref(false);
const smsPresetsLoading = ref(false);
const smsPresets = ref<
  Array<{ code?: string; title?: string; content?: string; remark?: string; variables?: string[] }>
>([]);
const smtpAccountPasswordEdited = ref(false);
const MASKED_SECRET_VALUE = '********';
const visibleSecretKeys = reactive<Record<string, boolean>>({});
const loadedSecretValues = reactive<Record<string, string>>({});
const editedSecretKeys = reactive<Record<string, boolean>>({});
const loadingSecretKeys = reactive<Record<string, boolean>>({});

onMounted(loadPlugins);

function normalizeDomain(value: unknown): IntegrationPluginDomain | null {
  const domain = Array.isArray(value) ? value[0] : value;
  return domainTabs.some((item) => item.value === domain) ? (domain as IntegrationPluginDomain) : null;
}

function resolveRouteDomain(): IntegrationPluginDomain {
  return normalizeDomain(route.query.domain) || normalizeDomain(route.meta.pluginDomain) || 'captcha';
}

// 七个域各有一条独立路由（system.ts 的 integration-plugins/<domain>），切 tab 走
// router.replace 而不是 push：同一页面换域不该在标签栏新增标签，也不能改 route.path
// 之外的东西——Content.vue 的 keep-alive key 是 route.path，path 一变组件就重建。
function handleDomainChange(value: unknown) {
  const domain = normalizeDomain(value);
  if (!domain || domain === activeDomain.value) return;
  const query = { ...route.query };
  delete query.domain;
  void router.replace({ path: `/admin/integration-plugins/${domain}`, query });
}

watch(
  () => [route.path, route.query.domain, route.meta.pluginDomain],
  () => {
    // keep-alive 缓存后本 watch 依然生效：限定本页路由组，避免离开后按其它页 meta 重算域并 loadPlugins()。
    // 用 meta.keepAliveName 判断而非路由名前缀：七个域的路由名是 AdminCaptchaPlugins /
    // AdminPaymentPlugins 等，并不以 AdminIntegrationPlugins 开头。
    if (route.meta?.keepAliveName !== 'AdminIntegrationPlugins') return;
    const nextDomain = resolveRouteDomain();
    if (nextDomain === activeDomain.value) return;
    activeDomain.value = nextDomain;
    loadPlugins();
  },
);

// 后端列表接口按 page/page_size 内存分页（ListIntegrationPluginsRequest 上限 50），
// 这里必须显式要满一页并接住 total，否则默认第一页 50 条会把超出部分静默截断。
const PLUGIN_PAGE_SIZE = 50;
const pluginTotal = ref(0);

async function loadPlugins() {
  loading.value = true;
  try {
    const response = await pluginsApi.list({ domain: activeDomain.value, page: 1, page_size: PLUGIN_PAGE_SIZE });
    plugins.value = response.list || [];
    pluginTotal.value = Number(response.total ?? plugins.value.length);
  } catch (error) {
    Message.error(errorMessage(error, '加载插件列表失败'));
  } finally {
    loading.value = false;
  }
}

async function scanPlugins() {
  if (!canManagePlugins.value) {
    Message.warning('当前账号无插件管理权限');
    return;
  }

  scanning.value = true;
  try {
    const response = await pluginsApi.scan({ domain: activeDomain.value });
    plugins.value = response.list || [];
    Message.success('插件目录扫描完成');
  } catch (error) {
    Message.error(errorMessage(error, '扫描插件失败'));
  } finally {
    scanning.value = false;
  }
}

async function installPlugin(plugin: IntegrationPluginRecord) {
  if (!canManagePlugins.value) return;

  await runAction(plugin, 'install', async () => {
    const installed = await pluginsApi.install({ domain: plugin.domain, slug: plugin.slug });
    Message.success('插件安装成功');
    await loadPlugins();
    if (installed.id) openConfig(installed);
  });
}

async function upgradePlugin(plugin: IntegrationPluginRecord) {
  if (!canManagePlugins.value) return;
  if (!plugin.id) return;

  // 升级只同步版本/配置结构登记，不改已保存的配置值；结构变化在结果消息中反馈。
  const dialog = Modal.confirm({
    title: '同步升级插件',
    content: `把插件「${plugin.name}」的版本与配置结构登记同步为磁盘上的最新内容？已保存的配置值不会被改动。`,
    okText: '同步升级',
    async onOk() {
      dialog.close();
      await runAction(plugin, 'upgrade', async () => {
        const result = await pluginsApi.upgrade(plugin.id as string | number);
        Message.success(upgradeResultMessage(plugin, result));
        await loadPlugins();
        if (configVisible.value && String(currentPlugin.value?.id ?? '') === String(plugin.id)) {
          await openConfig(plugin);
        }
      });
    },
  });
}

function upgradeResultMessage(plugin: IntegrationPluginRecord, result: IntegrationPluginUpgradeResponse): string {
  const diff = result.upgrade_diff || {};
  const added = (diff.added || []).length;
  const removed = (diff.removed || []).length;
  const changed = (diff.changed || []).length;
  const version = result.plugin?.version || plugin.version || '?';

  if (added + removed + changed === 0) {
    return `已同步至 v${version}，配置结构无变化`;
  }

  return `已同步至 v${version}，配置结构变化 ${added + removed + changed} 处（新增 ${added}、移除 ${removed}、调整 ${changed}）`;
}

async function enablePlugin(plugin: IntegrationPluginRecord) {
  if (!canManagePlugins.value) return;
  if (!plugin.id) return;
  const disabledReason = enableDisabledReason(plugin);
  if (disabledReason) {
    Message.warning(disabledReason);
    return;
  }

  await runAction(plugin, 'enable', async () => {
    await pluginsApi.enable(plugin.id as string | number);
    Message.success('插件已启用');
    await loadPlugins();
  });
}

async function disablePlugin(plugin: IntegrationPluginRecord) {
  if (!canManagePlugins.value) return;
  if (!plugin.id) return;
  await runAction(plugin, 'disable', async () => {
    await pluginsApi.disable(plugin.id as string | number);
    Message.success('插件已停用');
    await loadPlugins();
  });
}

const BINDING_TABLE_LABELS: Record<string, string> = {
  integration_plugin_bindings: '插件绑定',
  supplier_plugin_bindings: '供应商绑定',
  product_upstream_bindings: '商品上游绑定',
  service_upstream_bindings: '服务上游绑定',
};

function bindingSummary(plugin: IntegrationPluginRecord): string {
  return Object.entries(plugin.binding_counts || {})
    .filter(([, count]) => Number(count) > 0)
    .map(([table, count]) => `${BINDING_TABLE_LABELS[table] || table} ${count} 条`)
    .join('、');
}

function deletePlugin(plugin: IntegrationPluginRecord) {
  if (!canManagePlugins.value) return;
  if (!plugin.id) return;

  // 插件仍被业务绑定引用时，卸载会硬删这些绑定且无法恢复，必须让管理员看到影响范围再确认。
  const summary = bindingSummary(plugin);
  const force = Number(plugin.business_reference_count || 0) > 0 || summary !== '';

  const dialog = Modal.confirm({
    title: force ? '强制卸载插件' : '删除插件',
    content: force
      ? `插件「${plugin.name}」仍被业务数据引用${summary ? `（${summary}）` : ''}。卸载会一并删除这些绑定关系且无法恢复，确定继续吗？`
      : `确定删除插件「${plugin.name}」的安装记录和配置吗？插件目录文件不会被删除。`,
    okText: '确定',
    async onOk() {
      dialog.close();
      await runAction(plugin, 'delete', async () => {
        await pluginsApi.remove(plugin.id as string | number, force);
        Message.success('插件已删除');
        await loadPlugins();
        if (currentPlugin.value?.id === plugin.id) configVisible.value = false;
      });
    },
  });
}

async function healthCheck(plugin: IntegrationPluginRecord) {
  if (!canTestPlugins.value) return;
  if (!plugin.id) return;
  await runAction(plugin, 'health', async () => {
    const result = await pluginsApi.healthCheck(plugin.id as string | number);
    Message.success(String(result.message || '插件加载正常'));
  });
}

async function openConfig(plugin: IntegrationPluginRecord) {
  if (!plugin.id) return;
  try {
    const detail = await pluginsApi.detail(plugin.id);
    currentPlugin.value = detail;
    // 预置模板按插件读取，切换插件时先清空，避免展示上一个插件的清单
    smsPresets.value = [];
    fillConfigForm(detail);
    configVisible.value = true;
  } catch (error) {
    Message.error(errorMessage(error, '加载插件配置失败'));
  }
}

async function saveConfig() {
  if (!canManagePlugins.value) {
    Message.warning('当前账号无插件管理权限');
    return;
  }

  if (!currentPlugin.value?.id) return false;
  savingConfig.value = true;
  try {
    const payload = buildConfigPayload();
    const detail = await pluginsApi.updateConfig(currentPlugin.value.id, payload);
    currentPlugin.value = detail;
    fillConfigForm(detail);
    Message.success('插件配置已保存');
    await loadPlugins();
  } catch (error) {
    Message.error(errorMessage(error, '保存插件配置失败'));
  } finally {
    savingConfig.value = false;
  }
}

async function runAction(plugin: IntegrationPluginRecord, action: string, callback: () => Promise<void>) {
  actionLoading.value = actionKey(plugin, action);
  try {
    await callback();
  } catch (error) {
    Message.error(errorMessage(error, '操作失败'));
  } finally {
    actionLoading.value = '';
  }
}

function fillConfigForm(plugin: IntegrationPluginRecord) {
  Object.keys(configForm).forEach((key) => delete configForm[key]);
  resetSecretState();
  const config = plugin.config || {};
  (plugin.config_schema || []).forEach((field) => {
    if (isDisplayOnlyField(field) && field.type !== 'readonly') {
      return;
    }

    if (isSmtpAccountsField(field)) {
      configForm[field.key] = smtpAccountPreview(field, plugin).map((account) => ({
        ...account,
        password: '',
      }));
      return;
    }

    if (fieldHasSecretValue(field, plugin)) {
      configForm[field.key] = '';
      return;
    }

    const value = config[field.key] ?? field.default ?? field.value ?? defaultFieldValue(field);
    if (field.type === 'json') {
      configForm[field.key] = typeof value === 'string' ? value : JSON.stringify(value || [], null, 2);
    } else if (field.type === 'multi_select' || field.type === 'checkbox') {
      configForm[field.key] = Array.isArray(value) ? value : [];
    } else if (field.type === 'switch') {
      configForm[field.key] = Boolean(value);
    } else {
      configForm[field.key] = value;
    }
  });
}

function buildConfigPayload() {
  const payload: Record<string, unknown> = {};
  currentSchema.value.forEach((field) => {
    if (isDisplayOnlyField(field)) {
      return;
    }

    const value = configForm[field.key];
    if (isSmtpAccountsField(field)) {
      payload[field.key] = smtpAccounts.value.map((account) => ({
        __index: account.__index,
        host: account.host,
        port: Number(account.port || 0),
        username: account.username,
        password: account.password,
        from_name: account.from_name,
        encryption: account.encryption,
        enabled: account.enabled !== false,
      }));
      return;
    }

    if (fieldHasSecretValue(field)) {
      if (!editedSecretKeys[field.key] || isBlankSecretValue(value)) return;
    }

    if (field.type === 'json') {
      payload[field.key] = parseJsonField(value, fieldLabel(field));
    } else {
      payload[field.key] = value;
    }
  });
  return payload;
}

function parseJsonField(value: unknown, label: string) {
  if (Array.isArray(value) || (value && typeof value === 'object')) return value;
  const raw = String(value || '').trim();
  if (!raw) return [];
  try {
    return JSON.parse(raw);
  } catch {
    throw new Error(`${label} 必须是合法 JSON`);
  }
}

function fieldLabel(field: IntegrationPluginConfigSchema) {
  return field.label || field.title || field.key;
}

/**
 * 短信测试入口只对 `sms` 域（平台通知短信驱动）开放。
 *
 * `upstream` 域的售卖上游（mcloud）不再提供插件级测试入口：售卖链路要求
 * 每次发送都带租户签名与平台通道，插件层面无从构造一次合法发送；
 * 通道连通性请在「短信 → 通道」里按通道测试（需填上游已审核签名）。
 */
function pluginCapabilities(plugin: IntegrationPluginRecord | null): string[] {
  const capabilities = plugin?.capabilities;
  return Array.isArray(capabilities) ? capabilities.map((item) => String(item)) : [];
}

const supportsSmsTest = computed(() => {
  const plugin = currentPlugin.value;
  if (!plugin || plugin.domain !== 'sms') return false;

  // sms 域通知驱动：message/verify_code 任一即可测
  const capabilities = pluginCapabilities(plugin);

  return capabilities.includes('message') || capabilities.includes('verify_code');
});

const supportsSmsPresets = computed(() => {
  const plugin = currentPlugin.value;
  if (!plugin || plugin.domain !== 'sms') return false;

  const capabilities = pluginCapabilities(plugin);

  return capabilities.includes('message') || capabilities.includes('verify_code');
});

function fieldPlaceholder(field: IntegrationPluginConfigSchema) {
  if (field.placeholder) return field.placeholder;
  if (fieldHasSecretValue(field)) return '已配置，留空表示不修改';
  if (field.type === 'json') return '请输入 JSON 数组或对象';
  return `请输入${fieldLabel(field)}`;
}

function inputType(field: IntegrationPluginConfigSchema) {
  if (field.secret || field.type === 'password') return 'password';
  if (field.type === 'email') return 'email';
  if (field.type === 'url') return 'url';
  if (field.type === 'phone') return 'tel';
  return 'text';
}

function isSecretInputField(field: IntegrationPluginConfigSchema) {
  return !isSmtpAccountsField(field) && Boolean(field.secret || field.type === 'password');
}

function isSecretTextareaField(field: IntegrationPluginConfigSchema) {
  return !isSmtpAccountsField(field) && Boolean(field.secret) && (field.type === 'textarea' || field.type === 'json');
}

function secretInputDisplayValue(field: IntegrationPluginConfigSchema) {
  if (!fieldHasSecretValue(field)) return configForm[field.key] ?? '';
  if (isSecretVisible(field)) return configForm[field.key] ?? loadedSecretValues[field.key] ?? '';
  if (editedSecretKeys[field.key]) return configForm[field.key] ?? '';
  return MASKED_SECRET_VALUE;
}

function handleSecretFocus(field: IntegrationPluginConfigSchema) {
  if (!fieldHasSecretValue(field) || isSecretVisible(field) || editedSecretKeys[field.key]) return;
  configForm[field.key] = '';
  editedSecretKeys[field.key] = true;
}

function handleSecretInput(field: IntegrationPluginConfigSchema, value: string) {
  if (
    fieldHasSecretValue(field) &&
    !isSecretVisible(field) &&
    !editedSecretKeys[field.key] &&
    value === MASKED_SECRET_VALUE
  ) {
    return;
  }

  configForm[field.key] = value;
  if (fieldHasSecretValue(field)) {
    editedSecretKeys[field.key] = true;
  }
}

function isSecretVisible(field: IntegrationPluginConfigSchema) {
  return Boolean(visibleSecretKeys[field.key]);
}

async function toggleSecretVisibility(field: IntegrationPluginConfigSchema) {
  if (!canRevealPluginSecrets.value) return;
  if (!currentPlugin.value?.id || loadingSecretKeys[field.key]) return;

  if (isSecretVisible(field)) {
    visibleSecretKeys[field.key] = false;
    editedSecretKeys[field.key] = false;
    return;
  }

  if (loadedSecretValues[field.key] !== undefined) {
    configForm[field.key] = loadedSecretValues[field.key];
    visibleSecretKeys[field.key] = true;
    editedSecretKeys[field.key] = false;
    return;
  }

  loadingSecretKeys[field.key] = true;
  try {
    const response = await pluginsApi.revealSecret(currentPlugin.value.id, field.key);
    const value = response.value;
    loadedSecretValues[field.key] = typeof value === 'string' ? value : JSON.stringify(value ?? '');
    configForm[field.key] = loadedSecretValues[field.key];
    visibleSecretKeys[field.key] = true;
    editedSecretKeys[field.key] = false;
  } catch (error) {
    Message.error(errorMessage(error, '读取密钥失败'));
  } finally {
    loadingSecretKeys[field.key] = false;
  }
}

async function revealPluginSecret(field: IntegrationPluginConfigSchema) {
  if (!canRevealPluginSecrets.value) return '';
  if (!currentPlugin.value?.id) return '';
  const response = await pluginsApi.revealSecret(currentPlugin.value.id, field.key);
  return response.value;
}

function resetSecretState() {
  [visibleSecretKeys, loadedSecretValues, editedSecretKeys, loadingSecretKeys].forEach((store) => {
    Object.keys(store).forEach((key) => delete store[key]);
  });
}

function textareaMinRows(field: IntegrationPluginConfigSchema) {
  if (field.rows && field.rows > 0) return field.rows;
  return field.type === 'json' ? 6 : 4;
}

function readonlyValue(field: IntegrationPluginConfigSchema) {
  const value = configForm[field.key] ?? field.value ?? field.default ?? '';
  if (Array.isArray(value) || (value && typeof value === 'object')) return JSON.stringify(value);
  return String(value);
}

function noticeTheme(field: IntegrationPluginConfigSchema) {
  if (field.theme === 'success' || field.theme === 'warning' || field.theme === 'error') return field.theme;
  return 'info';
}

function fieldWidthClass(field: IntegrationPluginConfigSchema) {
  return field.width === 'half' ? 'plugin-config-form__item--half' : '';
}

function isDisplayOnlyField(field: IntegrationPluginConfigSchema) {
  return field.type === 'notice' || field.type === 'divider' || field.type === 'readonly';
}

function defaultFieldValue(field: IntegrationPluginConfigSchema): boolean | unknown[] | string {
  if (field.type === 'switch') return false;
  if (field.type === 'multi_select' || field.type === 'checkbox') return [];
  return '';
}

function isFieldVisible(field: IntegrationPluginConfigSchema) {
  if (field.visible === false) return false;
  const condition = field.visible_when;
  if (!condition?.field) return true;

  const currentValue = configForm[condition.field];
  const expectedValue = condition.value;
  if (condition.operator === 'neq') return currentValue !== expectedValue;
  if (condition.operator === 'in') return Array.isArray(expectedValue) && expectedValue.includes(currentValue);
  if (condition.operator === 'not_in') return Array.isArray(expectedValue) && !expectedValue.includes(currentValue);
  return currentValue === expectedValue;
}

function fieldHasSecretValue(field: IntegrationPluginConfigSchema, plugin = currentPlugin.value) {
  return Boolean(field.secret && plugin?.has_secret_values?.[field.key]);
}

function isBlankSecretValue(value: unknown) {
  if (value === null || value === undefined) return true;
  if (typeof value === 'string') return value.trim() === '';
  return false;
}

function isSmtpAccountsField(field: IntegrationPluginConfigSchema) {
  return field.key === 'accounts' && field.secret && field.type === 'json';
}

function smtpAccountPreview(field: IntegrationPluginConfigSchema, plugin = currentPlugin.value): SmtpAccountForm[] {
  const preview = plugin?.secret_previews?.[field.key];
  if (!preview || preview.type !== 'smtp_accounts' || !Array.isArray(preview.items)) return [];

  return preview.items.map((item) => ({
    __index: Number.isFinite(Number(item.index)) ? Number(item.index) : null,
    host: String(item.host || ''),
    username: String(item.username || ''),
    port: Number(item.port || 465),
    encryption: String(item.encryption || ''),
    from_name: String(item.from_name || ''),
    enabled: item.enabled !== false,
    password: '',
    password_configured: Boolean(item.password_configured),
  }));
}

function smtpAccountActionOptions(account: SmtpAccountForm) {
  const actions = [];
  if (canManagePlugins.value) {
    actions.push({ content: account.enabled === false ? '开启' : '暂停', value: 'toggle' });
    actions.push({ label: '编辑', value: 'edit' });
  }
  if (canTestPlugins.value) {
    actions.push({ label: '发送测试邮件', value: 'test' });
  }
  if (canManagePlugins.value) {
    actions.push({ label: '删除', value: 'delete' });
  }
  return actions;
}

async function handleSmtpAccountAction(action: string, index: number) {
  if (action === 'edit') {
    openSmtpAccountDialog(index);
    return;
  }

  if (action === 'test') {
    if (!canTestPlugins.value) return;
    testingAccountIndex.value = index;
    emailTestForm.to = '';
    clearEmailTestErrors();
    emailTestVisible.value = true;
    return;
  }

  if (action === 'toggle') {
    if (!canManagePlugins.value) return;
    const account = smtpAccounts.value[index];
    if (!account) return;
    account.enabled = account.enabled === false;
    await saveConfig();
    return;
  }

  if (action === 'delete') {
    if (!canManagePlugins.value) return;
    const dialog = Modal.confirm({
      title: '删除 SMTP 账号',
      content: '确定删除这个 SMTP 账号吗？',
      okText: '确定',
      async onOk() {
        dialog.close();
        smtpAccounts.value.splice(index, 1);
        await saveConfig();
      },
    });
  }
}

function openSmtpAccountDialog(index = -1) {
  if (!canManagePlugins.value) return;

  editingSmtpAccountIndex.value = index;
  smtpAccountPasswordEdited.value = false;
  const account = index >= 0 ? smtpAccounts.value[index] : null;
  Object.assign(smtpAccountForm, {
    __index: account?.__index ?? null,
    host: account?.host ?? '',
    port: Number(account?.port || 465),
    username: account?.username ?? '',
    password: '',
    from_name: account?.from_name ?? '',
    encryption: account?.encryption ?? '',
    enabled: account?.enabled !== false,
    password_configured: Boolean(account?.password_configured),
  });
  smtpAccountDialogVisible.value = true;
}

async function confirmSmtpAccount() {
  if (!canManagePlugins.value) return;

  if (smtpAccountForm.host.trim() === '' || smtpAccountForm.username.trim() === '') {
    Message.error('请填写 SMTP 主机和账号');
    return;
  }

  if (editingSmtpAccountIndex.value < 0 && smtpAccountForm.password.trim() === '') {
    Message.error('新增 SMTP 账号需要填写密码');
    return;
  }

  const payload = {
    __index: smtpAccountForm.__index,
    host: smtpAccountForm.host.trim(),
    port: Number(smtpAccountForm.port || 465),
    username: smtpAccountForm.username.trim(),
    password: editingSmtpAccountIndex.value >= 0 && !smtpAccountPasswordEdited.value ? '' : smtpAccountForm.password,
    from_name: smtpAccountForm.from_name.trim(),
    encryption: smtpAccountForm.encryption,
    enabled: smtpAccountForm.enabled,
    password_configured: smtpAccountForm.password.trim() !== '' || smtpAccountForm.password_configured,
  };

  if (editingSmtpAccountIndex.value >= 0) {
    smtpAccounts.value.splice(editingSmtpAccountIndex.value, 1, payload);
  } else {
    smtpAccounts.value.push(payload);
  }

  smtpAccountDialogVisible.value = false;
  await saveConfig();
}

async function revealSmtpAccountPassword() {
  if (!canRevealPluginSecrets.value) return '';
  if (!currentPlugin.value?.id) return '';
  const response = await pluginsApi.revealSecret(currentPlugin.value.id, 'accounts');
  const accounts = Array.isArray(response.value) ? response.value : [];
  const index = smtpAccountForm.__index ?? editingSmtpAccountIndex.value;
  const account = accounts[Number(index)];
  return account && typeof account === 'object' ? String((account as Record<string, unknown>).password || '') : '';
}

async function sendTestEmail(): Promise<boolean> {
  // 作为 a-modal 的 on-before-ok：校验不过返回 false，弹窗保持打开、输入不丢
  if (!canTestPlugins.value) return false;

  clearEmailTestErrors();

  const to = emailTestForm.to.trim();

  if (!to) {
    emailTestErrors.to = '请输入收件人邮箱';
    return false;
  }

  if (!EMAIL_PATTERN.test(to)) {
    emailTestErrors.to = '请输入正确的邮箱地址';
    return false;
  }

  if (!currentPlugin.value?.id) return false;

  emailTesting.value = true;
  try {
    await pluginsApi.testEmail(currentPlugin.value.id, {
      account_index: testingAccountIndex.value,
      to,
    });
    Message.success('测试邮件发送成功');
  } catch (error) {
    const fieldErrors = extractFieldErrors(error);
    if (fieldErrors.to) {
      Object.assign(emailTestErrors, fieldErrors);
    }
    Message.error(errorMessage(error, '测试邮件发送失败'));
    return false;
  } finally {
    emailTesting.value = false;
  }
  return true;
}

function clearEmailTestError(field: keyof typeof emailTestErrors) {
  emailTestErrors[field] = '';
}

function clearEmailTestErrors() {
  Object.keys(emailTestErrors).forEach((field) => {
    emailTestErrors[field as keyof typeof emailTestErrors] = '';
  });
}

interface FieldErrorPayload {
  response?: { data?: { data?: { errors?: Record<string, string[]> } } };
}

function extractFieldErrors(error: unknown) {
  const errors = (error as FieldErrorPayload)?.response?.data?.data?.errors;
  return {
    to: firstError(errors?.to),
  };
}

function firstError(messages: unknown): string {
  if (Array.isArray(messages)) return String(messages[0] || '');
  return '';
}

async function sendTestSms() {
  if (!canTestPlugins.value) return;

  const phone = smsTestPhone.value.trim();
  if (!phone) {
    Message.error('请输入手机号码');
    return;
  }
  if (!currentPlugin.value?.id) return false;

  smsTesting.value = true;
  try {
    await pluginsApi.testSms(currentPlugin.value.id, { phone });
    Message.success('测试短信发送成功');
    smsTestPhone.value = '';
  } catch (error) {
    Message.error(errorMessage(error, '测试短信发送失败'));
  } finally {
    smsTesting.value = false;
  }
}

/** 只读加载插件内置模板；不提供提交/审核入口 */
async function loadSmsPresets() {
  if (!canTestPlugins.value || !currentPlugin.value?.id) return;

  smsPresetsLoading.value = true;
  try {
    const result = await pluginsApi.listSmsTemplatePresets(currentPlugin.value.id);
    const defaults = (result as { detail?: { result?: { defaults?: unknown } } })?.detail?.result?.defaults;
    smsPresets.value = Array.isArray(defaults) ? (defaults as typeof smsPresets.value) : [];
  } catch (error) {
    Message.error(errorMessage(error, '加载预置模板失败'));
  } finally {
    smsPresetsLoading.value = false;
  }
}

function fieldOptions(field: IntegrationPluginConfigSchema) {
  const options = field.options;
  if (Array.isArray(options)) {
    return options.map((item) => ({
      label: String(item.label ?? item.value ?? ''),
      value: item.value ?? item.label ?? '',
    }));
  }
  return Object.entries(options || {}).map(([value, label]) => ({ label: String(label), value }));
}

function domainLabel(domain: string) {
  return domainTabs.find((item) => item.value === domain)?.label || domain;
}

function isEnableDisabled(plugin: IntegrationPluginRecord) {
  return enableDisabledReason(plugin) !== '';
}

function enableDisabledReason(plugin: IntegrationPluginRecord) {
  const apiReason = typeof plugin.enable_disabled_reason === 'string' ? plugin.enable_disabled_reason.trim() : '';
  if (apiReason) return apiReason;
  if (plugin.is_enabled || !singleEnabledDomains.has(plugin.domain)) return '';

  const currentPluginId = String(plugin.id ?? '');
  const enabledPlugin = plugins.value.find(
    (item) => item.domain === plugin.domain && item.is_enabled && String(item.id ?? '') !== currentPluginId,
  );
  if (!enabledPlugin) return '';

  return `当前功能域已启用「${enabledPlugin.name}」，请先停用后再启用其他插件`;
}

function pluginStatusText(plugin: IntegrationPluginRecord) {
  if (plugin.is_enabled) return '已启用';
  if (plugin.is_installed) return '已安装';
  return '未安装';
}

function latestRuntimeText(plugin: IntegrationPluginRecord) {
  const log = plugin.latest_runtime_log;
  if (!log) return '暂无运行记录';
  const status = String(log.status || '').toLowerCase();
  const statusText = status === 'failed' ? '失败' : status === 'success' ? '成功' : status || '未知';
  return `最近运行 ${statusText}`;
}

function runtimeStatusColor(plugin: IntegrationPluginRecord) {
  const status = String(plugin.latest_runtime_log?.status || '').toLowerCase();
  if (status === 'failed') return 'red';
  if (status === 'success') return 'green';
  return undefined;
}

function openRuntimeLogs(plugin: IntegrationPluginRecord) {
  if (!plugin.id) return;
  router.push({
    path: '/admin/logs/runtime',
    query: {
      plugin_id: String(plugin.id),
    },
  });
}

function actionKey(plugin: IntegrationPluginRecord, action: string) {
  return `${plugin.domain}:${plugin.slug}:${action}`;
}
</script>
