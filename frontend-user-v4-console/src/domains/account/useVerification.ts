import { DialogPlugin } from 'tdesign-vue-next/es/dialog/plugin';
import { MessagePlugin } from 'tdesign-vue-next/es/message/plugin';
import { computed, onActivated, onBeforeUnmount, onDeactivated, reactive, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import { clientAuthApi } from '@/api/auth';
import { useUserStore } from '@/store';
import type { ClientUserInfo, ClientVerificationPayload } from '@/types/client';

const IDENTITY_CARD_PATTERN = /^(?:\d{15}|\d{17}[\dX])$/i;
const QR_SESSION_TTL_SECONDS = 300;

function pickQrUrl(payload: Record<string, unknown>) {
  return String(payload.qrcode_url || payload.qr_code_url || payload.scan_url || payload.url || '').trim();
}

function resolveMessage(error: unknown, fallback: string) {
  return error instanceof Error && error.message ? error.message : fallback;
}

function parseDateTime(value: unknown): number | null {
  const text = String(value || '').trim();
  if (!text) return null;
  const directTimestamp = new Date(text).getTime();
  if (Number.isFinite(directTimestamp)) return directTimestamp;

  const normalizedTimestamp = new Date(text.replace(/-/g, '/')).getTime();
  return Number.isFinite(normalizedTimestamp) ? normalizedTimestamp : null;
}

function resolveExpiresAt(payload: ClientVerificationPayload | null | undefined) {
  const data = payload || {};
  const explicitExpiresAt =
    parseDateTime(data.qrcode_expires_at) || parseDateTime(data.qr_code_expires_at) || parseDateTime(data.expires_at);
  if (explicitExpiresAt) return explicitExpiresAt;

  const seconds = Number(data.expires_in_seconds ?? data.expires_in ?? QR_SESSION_TTL_SECONDS);
  const ttlSeconds = Number.isFinite(seconds) && seconds > 0 ? seconds : QR_SESSION_TTL_SECONDS;

  return Date.now() + ttlSeconds * 1000;
}

function formatRemainingSeconds(seconds: number) {
  const normalized = Math.max(0, Math.floor(seconds));
  const minutes = Math.floor(normalized / 60);
  const remainSeconds = normalized % 60;

  return `${String(minutes).padStart(2, '0')}:${String(remainSeconds).padStart(2, '0')}`;
}

export function useVerification() {
  const route = useRoute();
  const router = useRouter();
  const userStore = useUserStore();

  const loading = ref(false);
  // C-04：加载失败要能在页面上重试，只在 toast 里报错会让页面停在空骨架
  const loadError = ref('');
  const verificationLoading = ref(false);
  // AC-06：刷新二维码与重新认证语义不同，必须各自独立 loading，避免互相变灰
  const refreshLoading = ref(false);
  const restartLoading = ref(false);
  const checkingStatus = ref(false);
  const showVerificationDialog = ref(false);
  const showVerifiedInfoDialog = ref(false);
  const verificationUrl = ref('');
  const verificationExpiresAt = ref(0);
  const verificationRemainingSeconds = ref(0);
  const certifyId = ref('');
  const canRestartVerification = ref(false);
  const verificationMessage = ref('');
  const form = reactive({
    id: '',
    email: '',
    nickname: '',
    phone: '',
    is_verified: 0,
    real_name: '',
    id_card_masked: '',
    verification_status: 0,
    verification_message: '',
  });
  const verificationForm = reactive({
    realName: '',
    idCard: '',
  });

  let pollingTimer: number | null = null;
  let expiryTimer: number | null = null;
  let pollFailureCount = 0;
  const closingSession = ref(false);

  const isVerified = computed(() => Number(form.is_verified || 0) === 1 || Number(form.verification_status || 0) === 2);
  const statusTheme = computed(() => (isVerified.value ? 'success' : 'warning'));
  const statusLabel = computed(() => (isVerified.value ? '已认证' : '待认证'));
  const statusTitle = computed(() => (isVerified.value ? '已完成实名认证' : '尚未完成实名认证'));
  const statusDescription = computed(() =>
    isVerified.value
      ? '当前账户已经通过实名校验，可继续购买需要实名的产品。'
      : '完成实名后，可继续购买受实名限制的商品并提升账户安全性。',
  );
  const canSubmit = computed(
    () => verificationForm.realName.trim().length > 0 && verificationForm.idCard.trim().length > 0,
  );
  const isVerificationQrExpired = computed(
    () => Boolean(verificationUrl.value) && verificationRemainingSeconds.value <= 0,
  );
  const verificationCountdownText = computed(() => formatRemainingSeconds(verificationRemainingSeconds.value));

  function syncFromUserInfo(info: ClientUserInfo = {}) {
    form.id = String(info.id || '');
    form.email = String(info.email || '');
    form.nickname = String(info.nickname || info.name || '');
    form.phone = String(info.phone || '');
    form.is_verified = Number(info.is_verified || 0);
    form.real_name = String(info.real_name || '');
    form.id_card_masked = String(info.id_card_masked || '');
    form.verification_status = Number(info.verification_status || 0);
    form.verification_message = String(info.verification_message || '');
    certifyId.value = String(info.verification_certify_id || certifyId.value || '');
  }

  async function refreshUserInfo() {
    const info = await userStore.getUserInfo();
    syncFromUserInfo(info);
  }

  async function loadProfile() {
    loading.value = true;
    try {
      if (!userStore.info?.name) {
        await refreshUserInfo();
      } else {
        syncFromUserInfo(userStore.info);
      }
      loadError.value = '';
    } catch (error: unknown) {
      loadError.value = resolveMessage(error, '实名信息加载失败');
      MessagePlugin.error(loadError.value);
    } finally {
      loading.value = false;
    }
  }

  function openVerificationEntry() {
    if (isVerified.value) {
      showVerifiedInfoDialog.value = true;
      return;
    }
    if (!verificationForm.realName && form.real_name) verificationForm.realName = form.real_name;
    // 仅当内存中仍有未过期二维码时继续展示当前会话；
    // 否则清空会话状态回到表单，重新提交以新建会话，避免复用数据库中的历史/过期 token。
    if (!verificationUrl.value) {
      clearVerificationSessionState();
      certifyId.value = '';
      verificationMessage.value = '';
    }
    showVerificationDialog.value = true;
  }

  function validateVerificationForm() {
    if (!verificationForm.realName.trim()) {
      MessagePlugin.warning('请输入真实姓名');
      return false;
    }
    if (!verificationForm.idCard.trim()) {
      MessagePlugin.warning('请输入身份证号');
      return false;
    }
    if (!IDENTITY_CARD_PATTERN.test(verificationForm.idCard.trim())) {
      MessagePlugin.warning('身份证号格式不正确');
      return false;
    }
    return true;
  }

  function applyVerificationPayload(payload: ClientVerificationPayload | null | undefined) {
    const data = payload || {};
    certifyId.value = String(data.certify_id || certifyId.value || '');
    verificationUrl.value = pickQrUrl(data);
    if (verificationUrl.value) {
      verificationExpiresAt.value = resolveExpiresAt(data);
      verificationMessage.value = '';
      startExpiryCountdown();
      return;
    }

    // 后端未返回可用链接（会话已失效）时回到表单状态，等待用户重新提交。
    stopExpiryCountdown();
    verificationExpiresAt.value = 0;
    verificationRemainingSeconds.value = 0;
  }

  async function submitVerification() {
    if (!validateVerificationForm()) return;
    verificationLoading.value = true;
    try {
      const res = await clientAuthApi.initVerification({
        realname: verificationForm.realName.trim(),
        idcard: verificationForm.idCard.trim(),
      });
      applyVerificationPayload(res.data);
      if (!verificationUrl.value) await refreshVerificationLink();
      if (verificationUrl.value) MessagePlugin.success('二维码已生成，请扫码继续认证');
      startPolling();
    } catch (error: unknown) {
      MessagePlugin.error(resolveMessage(error, '提交失败'));
    } finally {
      verificationLoading.value = false;
    }
  }

  async function refreshVerificationLink() {
    if (!certifyId.value) {
      MessagePlugin.warning('缺少认证会话，请重新提交实名信息');
      return;
    }
    if (isVerificationQrExpired.value) {
      clearVerificationSessionState();
      certifyId.value = '';
      verificationMessage.value = '二维码已失效，请重新提交认证';
      MessagePlugin.warning('二维码已失效，请重新提交认证');
      return;
    }
    if (refreshLoading.value) return;
    refreshLoading.value = true;
    try {
      const res = await clientAuthApi.verificationQrcode({ certify_id: certifyId.value });
      applyVerificationPayload(res.data);
      if (!verificationUrl.value) throw new Error('未获取到实名服务商链接');
      startPolling();
    } catch (error: unknown) {
      MessagePlugin.error(resolveMessage(error, '获取认证链接失败'));
    } finally {
      refreshLoading.value = false;
    }
  }

  function stopPolling() {
    if (pollingTimer !== null) {
      window.clearInterval(pollingTimer);
      pollingTimer = null;
    }
  }

  function stopExpiryCountdown() {
    if (expiryTimer !== null) {
      window.clearInterval(expiryTimer);
      expiryTimer = null;
    }
  }

  function updateExpiryCountdown() {
    if (!verificationExpiresAt.value) {
      verificationRemainingSeconds.value = 0;
      return;
    }

    verificationRemainingSeconds.value = Math.max(0, Math.ceil((verificationExpiresAt.value - Date.now()) / 1000));
    if (verificationRemainingSeconds.value > 0) return;

    // 二维码过期即会话失效：清空会话状态并回到表单，强制新建会话，避免复用过期 token。
    stopExpiryCountdown();
    stopPolling();
    if (verificationUrl.value) {
      clearVerificationSessionState();
      certifyId.value = '';
      canRestartVerification.value = false;
      verificationMessage.value = '二维码已失效，请重新提交认证';
      // AC-08：切回表单时提示一次，用户不会看到界面突变却不知道发生了什么
      MessagePlugin.warning('二维码已失效，请重新填写信息提交认证');
    }
  }

  function startExpiryCountdown() {
    stopExpiryCountdown();
    updateExpiryCountdown();
    if (!verificationUrl.value || verificationRemainingSeconds.value <= 0) return;

    expiryTimer = window.setInterval(updateExpiryCountdown, 1000);
  }

  function clearVerificationSessionState() {
    stopPolling();
    stopExpiryCountdown();
    verificationUrl.value = '';
    verificationExpiresAt.value = 0;
    verificationRemainingSeconds.value = 0;
  }

  function startPolling() {
    stopPolling();
    pollFailureCount = 0;
    // 回跳/查询场景可能没有二维码 URL，只要会话存在且对话框打开即持续轮询结果。
    if (!showVerificationDialog.value || !certifyId.value || isVerificationQrExpired.value) return;
    pollingTimer = window.setInterval(() => {
      void checkVerificationStatus(true);
    }, 3000);
  }

  async function checkVerificationStatus(silent = false) {
    if (!certifyId.value || checkingStatus.value) return;
    if (silent && isVerificationQrExpired.value) return;
    checkingStatus.value = true;
    try {
      const res = await clientAuthApi.verificationStatus({ certify_id: certifyId.value });
      pollFailureCount = 0;
      const payload = res.data || {};
      verificationMessage.value = String(payload.msg || payload.message || '');
      if (Number(payload.status) === 1) {
        MessagePlugin.success('认证成功');
        clearVerificationSessionState();
        showVerificationDialog.value = false;
        canRestartVerification.value = false;
        await refreshUserInfo();
      } else if (Number(payload.status) === 4) {
        canRestartVerification.value = false;
        if (!silent) MessagePlugin.warning(verificationMessage.value || '认证处理中，请稍后再试');
      } else {
        canRestartVerification.value = Boolean(payload.can_restart);
        if (!silent) MessagePlugin.warning(verificationMessage.value || '认证未完成');
      }
    } catch (error: unknown) {
      if (!silent) MessagePlugin.error(resolveMessage(error, '查询失败'));
      // 轮询请求连续失败达到阈值即熔断，避免断网/CORS 期间无限重试与弹窗。
      if (pollingTimer !== null) {
        pollFailureCount += 1;
        if (pollFailureCount >= 3) {
          stopPolling();
          pollFailureCount = 0;
          MessagePlugin.warning('网络异常，已停止自动查询，请稍后重试');
        }
      }
    } finally {
      checkingStatus.value = false;
    }
  }

  async function restartVerification() {
    if (restartLoading.value) return;
    restartLoading.value = true;
    canRestartVerification.value = false;
    stopPolling();
    try {
      const res = await clientAuthApi.restartVerification(certifyId.value);
      applyVerificationPayload(res.data);
      if (!verificationUrl.value) await refreshVerificationLink();
      if (verificationUrl.value) MessagePlugin.success('已重新生成二维码，请重新扫码');
      startPolling();
    } catch (error: unknown) {
      canRestartVerification.value = true;
      MessagePlugin.error(resolveMessage(error, '重新认证失败'));
    } finally {
      restartLoading.value = false;
    }
  }

  async function closeVerificationSession(silent = false) {
    if (closingSession.value) return;

    const closingCertifyId = certifyId.value;
    const shouldNotifyBackend = Boolean(closingCertifyId && verificationUrl.value);
    closingSession.value = true;
    clearVerificationSessionState();
    showVerificationDialog.value = false;

    try {
      if (shouldNotifyBackend) {
        await clientAuthApi.closeVerificationSession({ certify_id: closingCertifyId });
      }
      verificationMessage.value = '';
      if (!silent && shouldNotifyBackend) MessagePlugin.success('认证会话已关闭');
    } catch (error: unknown) {
      if (!silent) MessagePlugin.error(resolveMessage(error, '关闭认证会话失败'));
    } finally {
      closingSession.value = false;
      // 关闭会话后清空 certifyId，再次打开时回到表单并新建会话，避免复用旧 token。
      certifyId.value = '';
    }
  }

  /**
   * AC-07：关弹窗 ≠ 销毁会话。
   *
   * 原先「取消 / ESC / 点遮罩」都会 closeVerificationSession(true) —— 用户只是想收起弹窗
   * 看一眼别处，回来却必须重新填姓名与身份证号。现在关闭只收起（会话与二维码保持不变），
   * 真正销毁会话只由「关闭会话」按钮显式触发，并在销毁前二次确认。
   */
  function handleVerificationDialogClose() {
    showVerificationDialog.value = false;
  }

  /** 显式销毁会话：属于不可逆操作（二维码立即失效、需重新提交资料），必须二次确认。 */
  function confirmCloseVerificationSession() {
    const dialog = DialogPlugin.confirm({
      header: '关闭认证会话',
      body: '关闭后当前二维码立即失效，需要重新填写姓名与身份证号发起认证。确定关闭吗？',
      confirmBtn: { content: '关闭会话', theme: 'danger' },
      cancelBtn: '取消',
      onConfirm: async () => {
        dialog.setConfirmLoading(true);
        await closeVerificationSession(false);
        dialog.hide();
        dialog.destroy();
      },
    });
  }

  async function handleCallbackQuery() {
    if (route.query.verification_callback !== '1') return;

    const callbackCertifyId = typeof route.query.certify_id === 'string' ? route.query.certify_id : '';
    if (callbackCertifyId) certifyId.value = callbackCertifyId;
    if (!isVerified.value) showVerificationDialog.value = true;
    await checkVerificationStatus(false);

    // 认证处理中时持续轮询，直到出结果或用户关闭会话。
    if (!isVerified.value) startPolling();

    const query = { ...route.query };
    delete query.verification_callback;
    delete query.certify_id;
    delete query.result_status;
    delete query.result_message;
    delete query.t;
    await router.replace({ path: route.path, query });
  }

  // 实名认证服务商回调会把 verification_callback=1 等参数带回本页。
  // 只监听 verification_callback：处理完会删掉该参数并 replace，届时因标志位缺失直接返回，不会成环。
  watch(
    () => route.query.verification_callback,
    () => {
      void handleCallbackQuery();
    },
  );

  onBeforeUnmount(() => {
    stopPolling();
    stopExpiryCountdown();
  });

  // keep-alive 会把本页留在内存里，onBeforeUnmount 在切页签时不会触发。
  // 认证页有两个常驻定时器（1s 二维码倒计时、3s 轮询结果），离开页签必须停掉，
  // 否则用户在别的页面待着，后台仍在持续发请求、持续改倒计时。
  onDeactivated(() => {
    stopPolling();
    stopExpiryCountdown();
  });

  // 回到本页时按当前状态恢复：startExpiryCountdown 会自己判「没有 url / 已过期」，
  // startPolling 会自己判「对话框没开 / 没有 certifyId / 二维码已失效」，两者都可无条件调用。
  onActivated(() => {
    startExpiryCountdown();
    startPolling();
  });

  return {
    router,
    loading,
    loadError,
    verificationLoading,
    refreshLoading,
    restartLoading,
    checkingStatus,
    closingSession,
    showVerificationDialog,
    showVerifiedInfoDialog,
    verificationUrl,
    verificationRemainingSeconds,
    verificationCountdownText,
    isVerificationQrExpired,
    certifyId,
    canRestartVerification,
    verificationMessage,
    form,
    verificationForm,
    isVerified,
    statusTheme,
    statusLabel,
    statusTitle,
    statusDescription,
    canSubmit,
    loadProfile,
    refreshUserInfo,
    openVerificationEntry,
    submitVerification,
    refreshVerificationLink,
    checkVerificationStatus,
    restartVerification,
    closeVerificationSession,
    handleVerificationDialogClose,
    confirmCloseVerificationSession,
    handleCallbackQuery,
    stopPolling,
  };
}
