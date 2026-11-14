<template>
  <auth-shell
    title="代登录中"
    nav-text="如需手动登录"
    nav-link-text="返回登录页"
    nav-to="/client/login"
    hero-title="正在校验本次身份切换请求"
    hero-description="验证通过后将自动进入控制台，本次跳转不会修改现有业务数据。"
  >
    <!-- A-12：代登录是纯异步状态机，读屏用户看不到图标与文字的切换。
         容器常驻并挂 aria-live，状态变化时把标题+说明整段播报出去。 -->
    <div
      class="login-as-result"
      :class="`login-as-result--${status}`"
      role="status"
      aria-live="polite"
      :aria-busy="status === 'loading'"
    >
      <div class="login-as-result__icon">
        <check-circle-icon v-if="status === 'success'" />
        <error-circle-icon v-else-if="status === 'error'" />
        <loading-icon v-else />
      </div>
      <h2 class="login-as-result__title">{{ resultTitle }}</h2>
      <p class="login-as-result__desc">{{ resultSubtitle }}</p>
      <t-space>
        <t-button v-if="status === 'error'" theme="primary" :loading="loading" @click="retryExchange">
          重试代登录
        </t-button>
        <t-button v-if="status !== 'loading'" variant="outline" @click="router.push('/client/login')">
          返回登录页
        </t-button>
      </t-space>
    </div>
  </auth-shell>
</template>
<script setup lang="ts">
import { toUserMessage } from '@caiwu/shared/runtime/http/userMessage';
import { CheckCircleIcon, ErrorCircleIcon, LoadingIcon } from 'tdesign-icons-vue-next';
import { MessagePlugin } from 'tdesign-vue-next/es/message/plugin';
import { computed, onBeforeUnmount, onMounted, ref } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import AuthShell from '@/components/auth/AuthShell.vue';
import { useUserStore } from '@/store';
import { resolveLoginRedirectPath } from '@/utils/loginRedirect';

interface RuntimeHandledError {
  __handled?: boolean;
  message?: string;
}

const route = useRoute();
const router = useRouter();
const userStore = useUserStore();
const status = ref<'loading' | 'success' | 'error'>('loading');
const loading = ref(false);
const openerOrigin = resolveOpenerOrigin();
const LOGIN_AS_READY_EVENT = 'caiwu:login-as-ready';
const LOGIN_AS_CODE_EVENT = 'caiwu:login-as-code';
const LOGIN_AS_MESSAGE_TIMEOUT_MS = 10000;
let messageTimer: number | null = null;

// 走统一口径：与路由守卫（permission.ts）、登录页、注册页同一套解码与拒绝规则，
// 免得这里漏掉 decodeURIComponent 或某天放宽 startswith 判断后成为开放重定向口子。
const redirectPath = computed(() => resolveLoginRedirectPath(route.query.redirect));

const resultTitle = computed(() => {
  if (status.value === 'success') return '代登录成功';
  if (status.value === 'error') return '代登录失败';
  return '正在处理代登录';
});

const resultSubtitle = computed(() => {
  if (status.value === 'success') return '已完成身份切换，正在进入客户端控制台。';
  if (status.value === 'error') return '代登录链路无效、已过期，或当前请求已被拒绝。';
  return '正在校验代登录凭证…';
});

function resolveOpenerOrigin() {
  const referrer = typeof document !== 'undefined' ? String(document.referrer || '').trim() : '';
  if (!referrer) {
    return '';
  }

  try {
    return new URL(referrer).origin;
  } catch {
    return '';
  }
}

function clearMessageTimer() {
  if (messageTimer !== null) {
    window.clearTimeout(messageTimer);
    messageTimer = null;
  }
}

async function runExchange(code: string) {
  if (!code) {
    status.value = 'error';
    MessagePlugin.error('缺少代登录凭证');
    return;
  }

  status.value = 'loading';
  loading.value = true;
  try {
    await userStore.exchangeLoginAsCode(code);
    status.value = 'success';
    MessagePlugin.success('代登录成功');
    await router.replace(redirectPath.value);
  } catch (error: unknown) {
    const runtimeError = error as RuntimeHandledError;
    status.value = 'error';
    if (!runtimeError.__handled) {
      MessagePlugin.error(toUserMessage(runtimeError.message, '代登录失败'));
    }
  } finally {
    loading.value = false;
  }
}

function handleMissingMessage(reason = '未检测到管理端发来的代登录凭证，请回到管理端重新发起。') {
  clearMessageTimer();
  status.value = 'error';
  MessagePlugin.error(reason);
}

function handleLoginAsMessage(event: MessageEvent) {
  if (!window.opener || event.source !== window.opener) {
    return;
  }

  if (!openerOrigin || event.origin !== openerOrigin) {
    return;
  }

  if (event.data?.type !== LOGIN_AS_CODE_EVENT) {
    return;
  }

  const code = typeof event.data?.code === 'string' ? event.data.code.trim() : '';
  if (!code) {
    handleMissingMessage('管理端返回的代登录凭证为空，请重新发起。');
    return;
  }

  clearMessageTimer();
  void runExchange(code);
}

function requestLoginAsCode() {
  if (!window.opener || !openerOrigin) {
    handleMissingMessage();
    return;
  }

  status.value = 'loading';
  loading.value = false;
  clearMessageTimer();
  messageTimer = window.setTimeout(() => {
    handleMissingMessage('等待管理端返回代登录凭证超时，请确认对话框未被拦截后重试。');
  }, LOGIN_AS_MESSAGE_TIMEOUT_MS);
  window.opener.postMessage({ type: LOGIN_AS_READY_EVENT }, openerOrigin);
}

function retryExchange() {
  requestLoginAsCode();
}

onMounted(() => {
  window.addEventListener('message', handleLoginAsMessage);
  requestLoginAsCode();
});

onBeforeUnmount(() => {
  clearMessageTimer();
  window.removeEventListener('message', handleLoginAsMessage);
});
</script>
<style lang="less" scoped>
.login-as-result {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: var(--td-comp-margin-m);
  padding: var(--td-comp-paddingTB-xxl) var(--td-comp-paddingLR-l);
  text-align: center;
}

.login-as-result__icon {
  display: inline-flex;
  // C-23：48px 正好是 display-medium 字号，不再写裸 3rem
  font-size: var(--td-font-size-display-medium);
  line-height: 1;

  .login-as-result--success & {
    color: var(--td-success-color);
  }

  .login-as-result--error & {
    color: var(--td-error-color);
  }

  .login-as-result--loading & {
    color: var(--td-brand-color);
    animation: login-as-spin 1s linear infinite;
  }
}

.login-as-result__title {
  margin: 0;
  color: var(--td-text-color-primary);
  font: var(--td-font-title-large);
}

.login-as-result__desc {
  max-width: 22rem;
  margin: 0;
  color: var(--td-text-color-secondary);
  font: var(--td-font-body-medium);
}

@keyframes login-as-spin {
  to {
    transform: rotate(360deg);
  }
}
</style>
