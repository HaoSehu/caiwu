<template>
  <auth-shell
    title="找回密码"
    nav-text="想起密码了？"
    nav-link-text="返回登录"
    :nav-to="loginLink"
    cta-text="返回产品页"
    cta-to="/products"
    hero-title="重置密码后，继续进入控制台"
    hero-description="找回登录凭证后，可继续处理服务、账单与账户安全设置。"
  >
    <!-- A-11：校验结果的读屏通道，节点常驻（v-if 挂载不会被播报）。 -->
    <p class="client-auth-live" role="status" aria-live="polite">{{ liveText }}</p>
    <t-form ref="formRef" class="client-auth-form" :data="form" :rules="rules" label-width="0" @submit="handleSubmit">
      <t-form-item name="account">
        <label class="client-auth-field">
          <span class="client-auth-label is-required">手机号 / 邮箱<span class="sr-only">（必填）</span></span>
          <t-input
            id="forgot-account"
            v-model="form.account"
            size="large"
            clearable
            autocomplete="username"
            placeholder="请输入注册手机号或邮箱"
          />
        </label>
      </t-form-item>

      <t-form-item name="code">
        <label class="client-auth-field">
          <span class="client-auth-label is-required">验证码<span class="sr-only">（必填）</span></span>
          <div class="client-auth-code-row">
            <t-input id="forgot-code" v-model="form.code" size="large" maxlength="6" placeholder="请输入验证码" />
            <t-button
              variant="outline"
              :disabled="countdown > 0"
              :loading="sendingCode || captchaLoading"
              @click="handleSendCode"
            >
              {{ countdown > 0 ? `${countdown}s` : '发送验证码' }}
            </t-button>
          </div>
        </label>
      </t-form-item>

      <t-form-item name="password">
        <label class="client-auth-field client-auth-field--password">
          <span class="client-auth-label is-required">新密码<span class="sr-only">（必填）</span></span>
          <t-input
            id="forgot-password"
            v-model="form.password"
            size="large"
            :type="showPassword ? 'text' : 'password'"
            clearable
            autocomplete="new-password"
            placeholder="请输入至少 6 位新密码"
          >
            <template #prefix-icon><lock-on-icon /></template>
            <template #suffix>
              <password-toggle v-model="showPassword" />
            </template>
          </t-input>
        </label>
      </t-form-item>

      <t-form-item name="password_confirmation">
        <label class="client-auth-field client-auth-field--password">
          <span class="client-auth-label is-required">确认新密码<span class="sr-only">（必填）</span></span>
          <t-input
            id="forgot-password-confirm"
            v-model="form.password_confirmation"
            size="large"
            :type="showConfirmPassword ? 'text' : 'password'"
            clearable
            autocomplete="new-password"
            placeholder="请再次输入新密码"
            @enter="submitForm"
          >
            <template #prefix-icon><lock-on-icon /></template>
            <template #suffix>
              <password-toggle v-model="showConfirmPassword" />
            </template>
          </t-input>
        </label>
      </t-form-item>

      <t-button
        class="client-auth-submit"
        block
        size="large"
        theme="primary"
        :loading="loading"
        :disabled="loading"
        @click="submitForm"
      >
        重置密码
      </t-button>
    </t-form>
  </auth-shell>
</template>
<script setup lang="ts">
import { toUserMessage } from '@caiwu/shared/runtime/http/userMessage';
import { LockOnIcon } from 'tdesign-icons-vue-next';
import type { FormInstanceFunctions, FormRule, FormValidateMessage, SubmitContext } from 'tdesign-vue-next';
import { MessagePlugin } from 'tdesign-vue-next/es/message/plugin';
import { computed, onBeforeUnmount, reactive, ref } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import { clientAuthApi } from '@/api/auth';
import AuthShell from '@/components/auth/AuthShell.vue';
import PasswordToggle from '@/components/auth/PasswordToggle.vue';
import { useGeeTestCaptcha } from '@/composables/useGeeTestCaptcha';
import { buildAccountPayload, detectAccountType, normalizeAccountValue } from '@/utils/account';

interface ResetPasswordForm {
  account: string;
  code: string;
  password: string;
  password_confirmation: string;
}

interface RuntimeHandledError {
  __handled?: boolean;
  message?: string;
}

const route = useRoute();
const router = useRouter();
const formRef = ref<FormInstanceFunctions<ResetPasswordForm>>();
const loading = ref(false);
const sendingCode = ref(false);
const countdown = ref(0);
const showPassword = ref(false);
const showConfirmPassword = ref(false);
const { loading: captchaLoading, runWithCaptcha } = useGeeTestCaptcha();
let countdownTimer: ReturnType<typeof setInterval> | null = null;

const loginLink = computed(() => ({
  path: '/client/login',
  query: route.query.redirect ? { redirect: route.query.redirect } : {},
}));

const form = reactive<ResetPasswordForm>({
  account: '',
  code: '',
  password: '',
  password_confirmation: '',
});

const rules: Record<keyof ResetPasswordForm, FormRule[]> = {
  account: [
    {
      validator: (value: string) => ({
        result: Boolean(detectAccountType(value)),
        message: '请输入正确的手机号或邮箱',
        type: 'error',
      }),
      trigger: 'blur',
    },
  ],
  code: [
    { required: true, message: '请输入验证码', type: 'error', trigger: 'blur' },
    { len: 6, message: '验证码为 6 位', type: 'error', trigger: 'blur' },
  ],
  password: [
    { required: true, message: '请输入新密码', type: 'error', trigger: 'blur' },
    { min: 6, message: '密码长度不能少于 6 位', type: 'error', trigger: 'blur' },
  ],
  password_confirmation: [
    { required: true, message: '请再次输入新密码', type: 'error', trigger: 'blur' },
    {
      validator: (value: string) => ({
        result: value === form.password,
        message: '两次输入的密码不一致',
        type: 'error',
      }),
      trigger: 'blur',
    },
  ],
};

function clearTimer() {
  if (countdownTimer) {
    clearInterval(countdownTimer);
    countdownTimer = null;
  }
}

function startCountdown() {
  clearTimer();
  countdown.value = 60;
  countdownTimer = setInterval(() => {
    countdown.value -= 1;
    if (countdown.value <= 0) {
      clearTimer();
      countdown.value = 0;
    }
  }, 1000);
}

async function handleSendCode() {
  if (sendingCode.value || countdown.value > 0) return;
  const accountPayload = buildAccountPayload(form.account);
  if (!accountPayload) {
    MessagePlugin.warning('请先输入正确的手机号或邮箱');
    return;
  }

  sendingCode.value = true;
  try {
    await runWithCaptcha(async (captcha: unknown) => {
      if (accountPayload.accountType === 'phone') {
        await clientAuthApi.sendPhoneCode({ phone: accountPayload.phone, purpose: 'reset_password', captcha });
      } else {
        await clientAuthApi.sendEmailCode({ email: accountPayload.email, purpose: 'reset_password', captcha });
      }
    });

    MessagePlugin.success(`${accountPayload.accountType === 'phone' ? '短信' : '邮箱'}验证码已发送`);
    startCountdown();
  } catch (error: unknown) {
    const runtimeError = error as RuntimeHandledError;
    if (!runtimeError.__handled) {
      MessagePlugin.error(toUserMessage(runtimeError.message, '验证码发送失败'));
    }
  } finally {
    sendingCode.value = false;
  }
}

async function submitForm() {
  if (loading.value) return;
  if (!validateForm()) {
    return;
  }
  await runResetPassword();
}

async function handleSubmit(ctx: SubmitContext) {
  if (loading.value) return;
  if (ctx.validateResult !== true || !validateForm()) return;
  await runResetPassword();
}

// A-11：校验失败的读屏播报文案。
const liveText = ref('');

function setFormErrors(errors: Partial<Record<keyof ResetPasswordForm, string>>) {
  liveText.value = Object.values(errors).filter(Boolean).join('；');
  const validateMessage: FormValidateMessage<ResetPasswordForm> = {
    account: errors.account ? [{ type: 'error', message: errors.account }] : [],
    code: errors.code ? [{ type: 'error', message: errors.code }] : [],
    password: errors.password ? [{ type: 'error', message: errors.password }] : [],
    password_confirmation: errors.password_confirmation
      ? [{ type: 'error', message: errors.password_confirmation }]
      : [],
  };
  formRef.value?.setValidateMessage(validateMessage);
}

function validateForm() {
  const errors: Partial<Record<keyof ResetPasswordForm, string>> = {};
  if (!detectAccountType(form.account)) {
    errors.account = '请输入正确的手机号或邮箱';
  }
  if (!form.code) {
    errors.code = '请输入验证码';
  } else if (form.code.length !== 6) {
    errors.code = '验证码为 6 位';
  }
  if (!form.password) {
    errors.password = '请输入新密码';
  } else if (form.password.length < 6) {
    errors.password = '密码长度不能少于 6 位';
  }
  if (!form.password_confirmation) {
    errors.password_confirmation = '请再次输入新密码';
  } else if (form.password_confirmation !== form.password) {
    errors.password_confirmation = '两次输入的密码不一致';
  }

  if (Object.keys(errors).length > 0) {
    setFormErrors(errors);
    return false;
  }

  liveText.value = '';
  formRef.value?.clearValidate();
  return true;
}

async function runResetPassword() {
  if (loading.value) return;
  loading.value = true;
  try {
    await clientAuthApi.resetPassword({
      account: normalizeAccountValue(form.account),
      code: form.code,
      password: form.password,
      password_confirmation: form.password_confirmation,
    });
    MessagePlugin.success('密码已重置，请重新登录');
    await router.push({
      path: '/client/login',
      query: { account: normalizeAccountValue(form.account) },
    });
  } catch (error: unknown) {
    const runtimeError = error as RuntimeHandledError;
    if (!runtimeError.__handled) {
      MessagePlugin.error(toUserMessage(runtimeError.message, '密码重置失败'));
    }
  } finally {
    loading.value = false;
  }
}

onBeforeUnmount(() => {
  clearTimer();
});
</script>
<style scoped lang="less">
@import './shared-auth.less';
</style>
