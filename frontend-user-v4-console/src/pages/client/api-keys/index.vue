<template>
  <section class="client-api-keys-page">
    <h1 class="sr-only">API 密钥</h1>

    <!-- 平面区块：顶部说明一行 + 操作按钮；不套卡片、不用指标卡（DESIGN.md §5.2） -->
    <div class="api-keys-head">
      <p class="api-keys-desc">
        用于第三方程序调用本平台的开放 API。API ID 可公开；API Key 只在创建时显示一次，请创建后立即妥善保存。
        <router-link class="api-keys-link" :to="{ name: 'ClientApiDocs' }">查看接入文档</router-link>
      </p>
      <t-button theme="primary" :disabled="reachedLimit" @click="openCreateDialog">
        {{ reachedLimit ? `已达上限（${maxKeys} 个）` : '创建密钥' }}
      </t-button>
    </div>

    <data-state
      :loading="state.loading"
      :error="!state.loading && Boolean(state.error)"
      :error-text="state.error"
      :empty="!state.loading && !state.error && state.list.length === 0"
      description="尚未创建 API 密钥"
      @retry="loadList"
    >
      <template #empty-action>
        <t-button theme="primary" @click="openCreateDialog">创建第一个密钥</t-button>
      </template>

      <!-- 桌面：表格 -->
      <div v-if="isDesktop" class="api-keys-table">
        <t-table
          row-key="id"
          :data="state.list"
          :columns="columns"
          :pagination="null"
          table-layout="fixed"
          aria-label="API 密钥列表"
        >
          <template #keyName="{ row }">
            <strong>{{ row.name }}</strong>
            <p class="api-keys-sub">
              <template v-if="row.last_used_at">最近调用 {{ row.last_used_at }}</template>
              <template v-else>尚未调用</template>
            </p>
          </template>
          <template #keyApiId="{ row }">
            <span class="api-keys-code">{{ row.api_id }}</span>
            <t-button variant="text" size="small" aria-label="复制 API ID" @click="copyApiId(row)"> 复制 </t-button>
          </template>
          <template #keySecret="{ row }">
            <span class="api-keys-code">••••{{ row.secret_hint }}</span>
          </template>
          <template #keyScope="{ row }">{{ modeLabel(row) }}</template>
          <template #keyStatus="{ row }">
            <t-tag :theme="statusTheme(row)" variant="light">{{ statusLabel(row) }}</t-tag>
          </template>
          <template #keyAction="{ row }">
            <t-button variant="text" size="small" @click="openCallLogDialog(row)">调用记录</t-button>
            <t-button v-if="row.disabled_at" variant="text" size="small" @click="enableKey(row)">启用</t-button>
            <t-button v-else variant="text" size="small" @click="disableKey(row)">禁用</t-button>
            <t-button variant="text" size="small" theme="danger" @click="removeKey(row)">删除</t-button>
          </template>
        </t-table>
      </div>

      <!-- 移动：卡片列表 -->
      <ul v-else class="api-keys-cards">
        <li v-for="row in state.list" :key="row.id" class="api-keys-card">
          <div class="api-keys-card__head">
            <strong>{{ row.name }}</strong>
            <t-tag :theme="statusTheme(row)" variant="light">{{ statusLabel(row) }}</t-tag>
          </div>
          <dl class="api-keys-card__meta">
            <div>
              <span>API ID</span><span class="api-keys-code">{{ row.api_id }}</span>
            </div>
            <div>
              <span>API Key</span><span class="api-keys-code">••••{{ row.secret_hint }}</span>
            </div>
            <div>
              <span>权限</span><span>{{ modeLabel(row) }}</span>
            </div>
            <div>
              <span>限流</span><span>{{ row.rate_limit_per_minute }} 次/分钟</span>
            </div>
            <div>
              <span>最近调用</span><span>{{ row.last_used_at || '--' }}</span>
            </div>
            <div>
              <span>创建时间</span><span>{{ row.created_at || '--' }}</span>
            </div>
          </dl>
          <div class="api-keys-card__actions">
            <t-button size="small" variant="outline" @click="copyApiId(row)">复制 API ID</t-button>
            <t-button size="small" variant="outline" @click="openCallLogDialog(row)">调用记录</t-button>
            <t-button v-if="row.disabled_at" size="small" variant="outline" @click="enableKey(row)">启用</t-button>
            <t-button v-else size="small" variant="outline" @click="disableKey(row)">禁用</t-button>
            <t-button size="small" variant="outline" theme="danger" @click="removeKey(row)">删除</t-button>
          </div>
        </li>
      </ul>
    </data-state>

    <!-- 创建对话框 -->
    <t-dialog
      v-model:visible="createVisible"
      header="创建 API 密钥"
      width="min(32rem, calc(100vw - 2rem))"
      :confirm-btn="{ content: '创建', loading: state.submitting }"
      :close-btn="!state.submitting"
      :close-on-esc-keydown="!state.submitting"
      :close-on-overlay-click="!state.submitting"
      :destroy-on-close="true"
      @confirm="submitCreate"
    >
      <t-form label-align="top" class="api-keys-form">
        <t-form-item label="名称" required>
          <t-input v-model="form.name" maxlength="50" placeholder="例如：财务对账脚本" />
        </t-form-item>
        <t-form-item label="权限范围" required>
          <t-radio-group v-model="form.mode">
            <t-radio v-for="option in API_KEY_MODE_OPTIONS" :key="option.value" :value="option.value">
              {{ option.label }}
              <span class="api-keys-hint">{{ option.desc }}</span>
            </t-radio>
          </t-radio-group>
        </t-form-item>
        <t-form-item label="IP 白名单">
          <t-input
            v-model="form.allowedIps"
            type="textarea"
            :autosize="{ minRows: 2, maxRows: 4 }"
            placeholder="每行一个 IP 或 CIDR，如 203.0.113.10、10.0.0.0/8；留空表示不限制"
          />
        </t-form-item>
        <t-form-item label="每分钟请求上限">
          <t-input-number v-model="form.rateLimit" :min="1" :max="600" theme="normal" />
        </t-form-item>
        <t-form-item label="有效期">
          <div class="api-keys-expiry">
            <t-switch v-model="form.neverExpires" />
            <span>长期有效</span>
            <t-date-picker
              v-if="!form.neverExpires"
              v-model="form.expiresAt"
              value-type="YYYY-MM-DD"
              placeholder="选择过期日期"
            />
          </div>
        </t-form-item>
      </t-form>
    </t-dialog>

    <!--
      一次性密钥弹窗：未勾选确认前不允许关闭。
      不能用 v-model:visible —— TDesign 的 emitCloseEvent 先调 onClose 再发 update:visible(false)，
      守卫里 return 拦不住 v-model 的赋值，弹窗照样关掉。这里改成单向 :visible + 显式拦截。
    -->
    <t-dialog
      :visible="secretVisible"
      header="请立即保存 API 密钥"
      width="min(34rem, calc(100vw - 2rem))"
      :close-btn="false"
      :close-on-esc-keydown="false"
      :close-on-overlay-click="false"
      :footer="false"
      @update:visible="handleSecretVisibleChange"
      @close="handleSecretDialogClose"
    >
      <t-alert theme="warning" :message="created?.secret_notice || 'API Key 仅显示一次，关闭后无法再次查看。'" />
      <dl class="api-keys-secret">
        <div>
          <dt>API ID</dt>
          <dd>
            <span class="api-keys-code">{{ created?.api_id }}</span>
            <t-button variant="text" size="small" @click="copySecret('api_id')">复制</t-button>
          </dd>
        </div>
        <div>
          <dt>API Key</dt>
          <dd>
            <span class="api-keys-code">{{ created?.secret }}</span>
            <t-button variant="text" size="small" @click="copySecret('secret')">复制</t-button>
          </dd>
        </div>
      </dl>
      <t-checkbox v-model="savedConfirmed">我已保存该密钥，并理解关闭后无法再次查看</t-checkbox>
      <div class="api-keys-secret__footer">
        <t-button theme="primary" :disabled="!savedConfirmed" @click="handleSecretDialogClose">我已保存</t-button>
      </div>
    </t-dialog>

    <!-- 调用记录 -->
    <t-dialog
      v-model:visible="callLogVisible"
      :header="`调用记录${callLogKey ? ` · ${callLogKey.name}` : ''}`"
      width="min(48rem, calc(100vw - 2rem))"
      :footer="false"
      @close="closeCallLogDialog"
    >
      <data-state
        :loading="callLogState.loading"
        :error="!callLogState.loading && Boolean(callLogState.error)"
        :error-text="callLogState.error"
        :empty="!callLogState.loading && !callLogState.error && callLogState.list.length === 0"
        description="暂无调用记录"
        @retry="loadCallLogs({ page: callLogState.page })"
      >
        <t-table
          row-key="id"
          :data="callLogState.list"
          :columns="callLogColumns"
          :pagination="null"
          table-layout="auto"
        >
          <template #logStatus="{ row }">
            <t-tag :theme="row.status >= 400 ? 'danger' : 'success'" variant="light">{{ row.status }}</t-tag>
          </template>
        </t-table>
      </data-state>
      <div v-if="callLogState.total > callLogState.pageSize" class="api-keys-pager">
        <t-pagination
          :current="callLogState.page"
          :page-size="callLogState.pageSize"
          :total="callLogState.total"
          @change="handleCallLogPageChange"
        />
      </div>
    </t-dialog>
  </section>
</template>
<script setup lang="ts">
import DataState from '@caiwu/shared/user-v3/components/DataState.vue';
import type { PrimaryTableCol, TableRowData } from 'tdesign-vue-next';
import { onActivated, onMounted } from 'vue';

import { useDeviceLayout } from '@/composables/useDeviceLayout';
import {
  API_KEY_MODE_OPTIONS,
  resolveApiKeyMode,
  resolveApiKeyStatus,
  resolveApiKeyStatusLabel,
  resolveApiKeyStatusTheme,
  useApiKeys,
} from '@/domains/settings/useApiKeys';
import type { ApiKeyRecord } from '@/types/client';
import { copyText } from '@/utils/format';

const { isDesktop } = useDeviceLayout();

const {
  state,
  createVisible,
  form,
  secretVisible,
  created,
  savedConfirmed,
  callLogVisible,
  callLogKey,
  callLogState,
  reachedLimit,
  maxKeys,
  loadList,
  openCreateDialog,
  handleSecretDialogClose,
  handleSecretVisibleChange,
  submitCreate,
  disableKey,
  enableKey,
  removeKey,
  loadCallLogs,
  openCallLogDialog,
  closeCallLogDialog,
} = useApiKeys();

const columns: PrimaryTableCol<TableRowData>[] = [
  { colKey: 'name', title: '名称', cell: 'keyName', width: '26%' },
  { colKey: 'api_id', title: 'API ID', cell: 'keyApiId', width: '25%' },
  { colKey: 'secret_hint', title: 'API Key', cell: 'keySecret', width: '12%' },
  { colKey: 'scopes', title: '权限', cell: 'keyScope', width: '10%' },
  { colKey: 'status', title: '状态', cell: 'keyStatus', width: '9%' },
  { colKey: 'action', title: '操作', cell: 'keyAction', width: '18%' },
];

const callLogColumns: PrimaryTableCol<TableRowData>[] = [
  { colKey: 'created_at', title: '时间', width: '17%' },
  { colKey: 'method', title: '方法', width: '9%' },
  { colKey: 'path', title: '路径', width: '34%' },
  { colKey: 'status', title: '状态', cell: 'logStatus', width: '10%' },
  { colKey: 'business_code', title: '业务码', width: '10%' },
  { colKey: 'duration_ms', title: '耗时(ms)', width: '10%' },
  { colKey: 'ip_address', title: 'IP', width: '20%' },
];

// 状态推导的单一来源在 domain 层；页面只做展示映射。
function statusOf(row: ApiKeyRecord) {
  return resolveApiKeyStatus(row);
}
function statusLabel(row: ApiKeyRecord) {
  return resolveApiKeyStatusLabel(statusOf(row));
}
function statusTheme(row: ApiKeyRecord) {
  return resolveApiKeyStatusTheme(statusOf(row));
}
function modeLabel(row: ApiKeyRecord) {
  const mode = resolveApiKeyMode(row.scopes);
  return API_KEY_MODE_OPTIONS.find((option) => option.value === mode)?.label || mode;
}

async function copyApiId(row: ApiKeyRecord) {
  await copyText(row.api_id, { successMsg: 'API ID 已复制' });
}

async function copySecret(field: 'api_id' | 'secret') {
  const value = field === 'secret' ? created.value?.secret : created.value?.api_id;
  await copyText(value, {
    successMsg: field === 'secret' ? 'API Key 已复制' : 'API ID 已复制',
    errorMsg: '当前浏览器不支持自动复制，请手动选择文本复制',
  });
}

function handleCallLogPageChange(pageInfo: { current: number; pageSize: number }) {
  callLogState.page = pageInfo.current;
  callLogState.pageSize = pageInfo.pageSize;
  void loadCallLogs({ page: pageInfo.current, page_size: pageInfo.pageSize });
}

onMounted(() => {
  void loadList();
});

// keep-alive 下重新进入页面要刷新「最近调用」等易变字段
onActivated(() => {
  void loadList();
});
</script>
<style scoped lang="less">
// 页面边距由布局层统一提供（桌面 20px 24px，≤991px 12px，docs/FRONTEND.md §5）；
// 根类带 client- 前缀，才能在 ≤991px 命中 theme.css 的 padding: 0 归零规则。
.client-api-keys-page {
  background: var(--td-bg-color-container);
}

.api-keys-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: var(--td-comp-margin-l);
  padding-bottom: var(--td-comp-margin-l);
  border-bottom: thin solid var(--td-component-stroke);
}

.api-keys-desc {
  margin: 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-body-medium);
  line-height: 1.7;
}

.api-keys-link {
  margin-left: var(--td-comp-margin-s);
  color: var(--td-brand-color);
}

.api-keys-table {
  margin-top: var(--td-comp-margin-l);
}

.api-keys-sub {
  margin: var(--td-comp-margin-xs) 0 0;
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-body-small);
}

.api-keys-code {
  font-family: var(--caiwu-code-font, ui-monospace, Menlo, Consolas, monospace);
  font-variant-numeric: tabular-nums;
  word-break: break-all;
}

.api-keys-cards {
  margin: var(--td-comp-margin-l) 0 0;
  padding: 0;
  list-style: none;
}

.api-keys-card {
  padding: var(--td-comp-margin-l) 0;
  border-bottom: thin solid var(--td-component-stroke);

  &:last-child {
    border-bottom: 0;
  }
}

.api-keys-card__head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--td-comp-margin-s);
}

.api-keys-card__meta {
  margin: var(--td-comp-margin-s) 0 0;

  > div {
    display: flex;
    justify-content: space-between;
    gap: var(--td-comp-margin-s);
    padding: var(--td-comp-margin-xs) 0;
    font-size: var(--td-font-body-small);
  }

  dt,
  > div > span:first-child {
    color: var(--td-text-color-secondary);
  }
}

.api-keys-card__actions {
  display: flex;
  flex-wrap: wrap;
  gap: var(--td-comp-margin-s);
  margin-top: var(--td-comp-margin-s);
}

.api-keys-hint {
  display: block;
  margin-left: var(--td-comp-margin-s);
  color: var(--td-text-color-secondary);
  font-size: var(--td-font-body-small);
}

.api-keys-expiry {
  display: flex;
  align-items: center;
  gap: var(--td-comp-margin-s);
}

.api-keys-secret {
  margin: var(--td-comp-margin-l) 0;

  > div {
    display: flex;
    flex-direction: column;
    gap: var(--td-comp-margin-xs);
    padding: var(--td-comp-margin-s) 0;
    border-bottom: thin solid var(--td-component-stroke);
  }

  dt {
    color: var(--td-text-color-secondary);
    font-size: var(--td-font-body-small);
  }

  dd {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--td-comp-margin-s);
    margin: 0;
  }
}

.api-keys-secret__footer {
  display: flex;
  justify-content: flex-end;
  margin-top: var(--td-comp-margin-l);
}

.api-keys-pager {
  display: flex;
  justify-content: flex-end;
  margin-top: var(--td-comp-margin-l);
}

@media (max-width: @screen-mobile-max) {
  .api-keys-head {
    flex-direction: column;
    align-items: stretch;
  }
}
</style>
