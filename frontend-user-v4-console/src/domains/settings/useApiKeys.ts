import { DialogPlugin } from 'tdesign-vue-next/es/dialog/plugin';
import { MessagePlugin } from 'tdesign-vue-next/es/message/plugin';
import { computed, reactive, ref } from 'vue';

import apiKeyApi from '@/api/apiKeys';
import type {
  ApiCallLogFilters,
  ApiCallLogRecord,
  ApiKeyCreatedPayload,
  ApiKeyMode,
  ApiKeyRecord,
  ApiKeyScope,
} from '@/types/client';
import { getErrorMessage } from '@/utils/error';

/** scope 的展示文案：与 backend config/open_api.scopes 保持一致，改动需同步文档页。 */
export const API_KEY_SCOPE_LABELS: Record<ApiKeyScope, string> = {
  'service:read': '实例信息查询',
  'service:operate': '实例开机/关机/重启/重置密码/重装系统',
  'network:read': '安全组与端口转发查询',
  'network:write': '安全组与端口转发变更',
  'billing:read': '账单/订单/流水查询',
  'key:read': '本密钥调用记录查询',
};

/** 权限模板的展示口径：与后端 StoreApiKeyRequest::SCOPES_BY_MODE 对齐。 */
export const API_KEY_MODE_OPTIONS: Array<{ value: ApiKeyMode; label: string; desc: string }> = [
  { value: 'read', label: '只读', desc: '仅查询实例、网络、账单与本密钥调用记录' },
  {
    value: 'readwrite',
    label: '读写',
    desc: '在只读权限之外，可执行开关机、重置密码、重装系统与安全组/端口转发变更',
  },
];

/** 单用户密钥上限，与 config/open_api.max_keys_per_user 对齐；仅用于前端提前提示。 */
const MAX_KEYS_PER_USER = 2;

/** 密钥状态：后端没有 status 字段，按 disabled_at / expires_at 推导。 */
export type ApiKeyStatus = 'active' | 'disabled' | 'expired';

export function resolveApiKeyStatus(key: ApiKeyRecord): ApiKeyStatus {
  if (key.disabled_at) return 'disabled';
  if (key.expires_at && new Date(String(key.expires_at).replace(/-/g, '/')).getTime() <= Date.now()) {
    return 'expired';
  }
  return 'active';
}

export function resolveApiKeyStatusLabel(status: ApiKeyStatus): string {
  if (status === 'disabled') return '已禁用';
  if (status === 'expired') return '已过期';
  return '启用中';
}

export function resolveApiKeyStatusTheme(status: ApiKeyStatus): 'success' | 'warning' | 'danger' {
  if (status === 'disabled') return 'warning';
  if (status === 'expired') return 'danger';
  return 'success';
}

/** 由 scopes 反推权限模板：含任一写权限即视为读写档。 */
export function resolveApiKeyMode(scopes: ApiKeyScope[]): ApiKeyMode {
  return scopes.some((scope) => scope === 'service:operate' || scope === 'network:write') ? 'readwrite' : 'read';
}

/** IP 白名单展示：原始文本按行/逗号拆开后计数，0 条表示不限制。 */
export function countAllowedIps(value: string | null): number {
  if (!value) return 0;
  return value.split(/[\s,]+/).filter((item) => item.trim().length > 0).length;
}

function createEmptyForm() {
  return {
    name: '',
    mode: 'read' as ApiKeyMode,
    allowedIps: '',
    rateLimit: 60,
    neverExpires: true,
    expiresAt: '',
  };
}

export function useApiKeys() {
  const state = reactive({
    loading: false,
    submitting: false,
    error: '',
    list: [] as ApiKeyRecord[],
  });

  // 竞态防护：列表与调用记录各自按序号丢弃过期响应（对齐 useConsoleSecurity 的 requestSeq 模式）
  let listRequestSeq = 0;
  let callLogRequestSeq = 0;

  const createVisible = ref(false);
  const form = reactive(createEmptyForm());

  // 一次性密钥弹窗：创建成功后必须展示，且未勾选「我已保存」前不允许关闭
  const secretVisible = ref(false);
  const created = ref<ApiKeyCreatedPayload | null>(null);
  const savedConfirmed = ref(false);

  const callLogVisible = ref(false);
  const callLogKey = ref<ApiKeyRecord | null>(null);
  const callLogState = reactive({
    loading: false,
    error: '',
    list: [] as ApiCallLogRecord[],
    total: 0,
    page: 1,
    pageSize: 10,
  });

  const reachedLimit = computed(() => state.list.length >= MAX_KEYS_PER_USER);

  async function loadList(): Promise<void> {
    const requestSeq = ++listRequestSeq;
    state.loading = true;
    state.error = '';
    try {
      const res = await apiKeyApi.list();
      if (requestSeq !== listRequestSeq) return;
      state.list = Array.isArray(res.data?.list) ? res.data.list : [];
    } catch (error: unknown) {
      if (requestSeq !== listRequestSeq) return;
      state.error = getErrorMessage(error, '加载 API 密钥失败');
    } finally {
      if (requestSeq === listRequestSeq) state.loading = false;
    }
  }

  function openCreateDialog() {
    if (reachedLimit.value) {
      MessagePlugin.warning(`最多只能创建 ${MAX_KEYS_PER_USER} 个 API 密钥，请先删除不再使用的密钥`);
      return;
    }
    Object.assign(form, createEmptyForm());
    createVisible.value = true;
  }

  function resetSecretDialog() {
    secretVisible.value = false;
    created.value = null;
    savedConfirmed.value = false;
  }

  /**
   * 一次性密钥弹窗的关闭守卫：未勾选确认时直接吞掉关闭动作。
   *
   * 必须同时拦 @update:visible：TDesign 的 emitCloseEvent 是「先调 onClose、再发
   * update:visible(false)」，只拦 @close 时 v-model 仍会把 visible 置 false，弹窗照样关闭。
   */
  function handleSecretDialogClose(): boolean {
    if (!savedConfirmed.value) {
      MessagePlugin.warning('请先勾选「我已保存该密钥」再关闭');
      return false;
    }
    resetSecretDialog();
    return true;
  }

  /** 弹窗内部发起的关闭（ESC / 遮罩 / 右上角）统一走守卫，返回值表示是否允许关闭。 */
  function handleSecretVisibleChange(visible: boolean) {
    if (visible) {
      secretVisible.value = true;
      return;
    }
    handleSecretDialogClose();
  }

  async function submitCreate(): Promise<void> {
    if (state.submitting) return;
    const name = form.name.trim();
    if (!name) {
      MessagePlugin.warning('请输入密钥名称');
      return;
    }
    if (!form.neverExpires && !form.expiresAt) {
      MessagePlugin.warning('请选择过期时间，或勾选长期有效');
      return;
    }

    state.submitting = true;
    try {
      const res = await apiKeyApi.create({
        name,
        mode: form.mode,
        allowed_ips: form.allowedIps.trim() || null,
        rate_limit_per_minute: Number(form.rateLimit) || 60,
        expires_at: form.neverExpires ? null : form.expiresAt,
      });
      createVisible.value = false;
      created.value = res.data;
      savedConfirmed.value = false;
      secretVisible.value = true;
      await loadList();
    } catch (error: unknown) {
      MessagePlugin.error(getErrorMessage(error, '创建 API 密钥失败'));
    } finally {
      state.submitting = false;
    }
  }

  /** 禁用确认：禁用后该密钥立即无法调用开放 API，必须二次确认。 */
  async function disableKey(key: ApiKeyRecord): Promise<void> {
    const dialog = DialogPlugin.confirm({
      header: '禁用 API 密钥',
      body: `确定禁用“${key.name}”吗？禁用后该密钥立即无法调用开放 API，可随时重新启用。`,
      confirmBtn: '禁用',
      cancelBtn: '取消',
      onConfirm: async () => {
        dialog.setConfirmLoading(true);
        try {
          await apiKeyApi.disable(key.id);
          MessagePlugin.success('API 密钥已禁用');
          await loadList();
          dialog.hide();
        } catch (error: unknown) {
          MessagePlugin.error(getErrorMessage(error, '禁用 API 密钥失败'));
        } finally {
          dialog.setConfirmLoading(false);
        }
      },
    });
  }

  async function enableKey(key: ApiKeyRecord): Promise<void> {
    try {
      await apiKeyApi.enable(key.id);
      MessagePlugin.success('API 密钥已启用');
      await loadList();
    } catch (error: unknown) {
      MessagePlugin.error(getErrorMessage(error, '启用 API 密钥失败'));
    }
  }

  /** 删除确认：物理删除不可恢复，文案必须写明「只能重新创建」。 */
  async function removeKey(key: ApiKeyRecord): Promise<void> {
    const dialog = DialogPlugin.confirm({
      header: '删除 API 密钥',
      body: `确定删除“${key.name}”吗？删除后不可恢复，正在使用该密钥的程序会立即失效，只能重新创建。`,
      theme: 'danger',
      confirmBtn: { content: '删除', theme: 'danger' },
      cancelBtn: '取消',
      onConfirm: async () => {
        dialog.setConfirmLoading(true);
        try {
          await apiKeyApi.remove(key.id);
          MessagePlugin.success('API 密钥已删除');
          await loadList();
          dialog.hide();
        } catch (error: unknown) {
          MessagePlugin.error(getErrorMessage(error, '删除 API 密钥失败'));
        } finally {
          dialog.setConfirmLoading(false);
        }
      },
    });
  }

  async function loadCallLogs(filters: ApiCallLogFilters = {}): Promise<void> {
    const key = callLogKey.value;
    if (!key) return;

    const requestSeq = ++callLogRequestSeq;
    callLogState.loading = true;
    callLogState.error = '';
    try {
      const res = await apiKeyApi.callLogs(key.id, {
        page: filters.page ?? callLogState.page,
        page_size: filters.page_size ?? callLogState.pageSize,
        ...filters,
      });
      if (requestSeq !== callLogRequestSeq) return;
      callLogState.list = Array.isArray(res.data?.list) ? res.data.list : [];
      callLogState.total = Number(res.data?.total || 0);
      callLogState.page = Number(res.data?.page || filters.page || 1);
      callLogState.pageSize = Number(res.data?.page_size || filters.page_size || 10);
    } catch (error: unknown) {
      if (requestSeq !== callLogRequestSeq) return;
      callLogState.error = getErrorMessage(error, '加载调用记录失败');
    } finally {
      if (requestSeq === callLogRequestSeq) callLogState.loading = false;
    }
  }

  function openCallLogDialog(key: ApiKeyRecord) {
    callLogKey.value = key;
    callLogState.list = [];
    callLogState.total = 0;
    callLogState.page = 1;
    callLogState.pageSize = 10;
    callLogState.error = '';
    callLogVisible.value = true;
    void loadCallLogs({ page: 1 });
  }

  function closeCallLogDialog() {
    callLogVisible.value = false;
    callLogKey.value = null;
  }

  return {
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
    maxKeys: MAX_KEYS_PER_USER,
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
  };
}
