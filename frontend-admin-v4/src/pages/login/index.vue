<template>
  <div class="login-container" :data-mobile-view="isMobile ? 'form' : undefined">
    <div class="login-card">
      <div class="login-header">
        <img :src="logoMark" class="login-logo" alt="" aria-hidden="true" />
        <h1>管理后台</h1>
        <p>{{ mfaChallenge ? '请输入身份验证器中的 6 位动态码' : '请登录您的管理员账号' }}</p>
      </div>

      <a-form
        v-if="!mfaChallenge"
        ref="formRef"
        :model="formData"
        :rules="formRules"
        layout="vertical"
        @submit="handleLogin"
      >
        <a-form-item field="account" label="账号">
          <a-input
            v-model="formData.account"
            placeholder="请输入管理员账号"
            size="large"
            allow-clear
            autocomplete="username"
          />
        </a-form-item>
        <a-form-item field="password" label="密码">
          <a-input-password
            v-model="formData.password"
            placeholder="请输入密码"
            size="large"
            allow-clear
            autocomplete="current-password"
          />
        </a-form-item>
        <a-form-item class="login-submit-item">
          <a-button html-type="submit" type="primary" size="large" long :loading="loading">登录</a-button>
          <span class="sr-only" role="alert" aria-live="assertive">{{ errorMessage }}</span>
        </a-form-item>
      </a-form>

      <a-form
        v-else
        ref="mfaFormRef"
        :model="mfaFormData"
        :rules="mfaFormRules"
        layout="vertical"
        @submit="handleVerifyMfa"
      >
        <a-form-item field="code" label="动态验证码">
          <a-input
            v-model="mfaFormData.code"
            placeholder="6 位动态码，或一条恢复码"
            size="large"
            allow-clear
            autocomplete="one-time-code"
            :max-length="32"
          />
        </a-form-item>
        <a-form-item class="login-submit-item">
          <a-button html-type="submit" type="primary" size="large" long :loading="loading">验证并登录</a-button>
          <a-button type="text" size="large" long :disabled="loading" @click="handleBackToPassword">
            返回账号密码登录
          </a-button>
          <span class="sr-only" role="alert" aria-live="assertive">{{ errorMessage }}</span>
        </a-form-item>
      </a-form>

      <div class="login-footer">
        <span>© {{ currentYear }} 创欧云管理后台</span>
      </div>
    </div>
  </div>
</template>
<script setup lang="ts">
import type { FieldRule, FormInstance } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import { computed, ref } from 'vue';
import { useRouter } from 'vue-router';

// 品牌图形统一走 src/assets 的无文字云标（与侧栏/顶栏 BrandLogo 同源），
// 本项目用 vite-svg-loader，必须加 ?url 才是可用的图片地址
import logoMark from '@/assets/logo-mark.svg?url';
import { hasPermissionInList } from '@/constants/permissions';
import { MOBILE_MEDIA_QUERY, useMediaQuery } from '@/hooks/useMediaQuery';
import { getPermissionStore, useUserStore } from '@/store';
import { errorMessage as resolveErrorMessage } from '@/utils/userMessage';

// 手机端形态标记只在手机断点渲染（计划「统一判定口径」第 9 条）
const isMobile = useMediaQuery(MOBILE_MEDIA_QUERY);

const router = useRouter();
const userStore = useUserStore();
const permissionStore = getPermissionStore();
const formRef = ref<FormInstance>();
const mfaFormRef = ref<FormInstance>();
const loading = ref(false);
const errorMessage = ref('');
const currentYear = computed(() => new Date().getFullYear());

const formData = ref({
  account: '',
  password: '',
});

const formRules: Record<string, FieldRule[]> = {
  account: [{ required: true, message: '请输入账号' }],
  password: [{ required: true, message: '请输入密码' }],
};

// 双因素第二步状态：挑战凭证只在内存里，不写 localStorage/Cookie，
// 刷新页面即失效，与后端「5 分钟一次性」的语义保持一致。
const mfaChallenge = ref('');
const mfaFormData = ref({ code: '' });
const mfaFormRules: Record<string, FieldRule[]> = {
  code: [{ required: true, message: '请输入动态验证码' }],
};

function canAccessPath(path: string): boolean {
  const resolved = router.resolve(path);
  // 未注册路由（已下架/角色权限不全）不应放行，交由兜底处理
  if (resolved.matched.length === 0) return false;
  const required = resolved.meta?.permission as string | undefined;
  if (!required || required === '') return true;
  return hasPermissionInList(userStore.userInfo?.permissions || [], required);
}

/**
 * 登录成功后的统一收尾：建菜单 → 选落地页 → 处理 redirect。
 * 账号密码登录与双因素登录都必须走同一段逻辑，避免两条路径行为分叉。
 */
async function enterConsole(): Promise<void> {
  Message.success('登录成功');
  // 先构建权限菜单，无仪表盘权限角色也能落到其首个可访问页面而非 403
  if (!permissionStore.menuBuilt || !userStore.userInfo?.name) {
    try {
      await permissionStore.setupMenus(userStore.userInfo?.permissions || []);
    } catch {
      errorMessage.value = '菜单初始化失败，请刷新页面重试';
      Message.error(errorMessage.value);
      return;
    }
  }
  const fallbackPath = permissionStore.firstAccessibleAdminPath;
  if (!canAccessPath(fallbackPath)) {
    errorMessage.value = '当前账号无可用页面，请联系管理员';
    Message.error(errorMessage.value);
    return;
  }
  const redirect = router.currentRoute.value.query.redirect;
  if (redirect && typeof redirect === 'string') {
    try {
      const decoded = decodeURIComponent(redirect);
      // redirect 目标若不在当前角色权限内，回退到首个可访问页面，避免落入 403
      if (decoded.startsWith('/') && !decoded.startsWith('//') && canAccessPath(decoded)) {
        router.push(decoded);
      } else {
        router.push(fallbackPath);
      }
    } catch {
      router.push(fallbackPath);
    }
  } else {
    router.push(fallbackPath);
  }
}

function handleBackToPassword() {
  mfaChallenge.value = '';
  mfaFormData.value.code = '';
  errorMessage.value = '';
}

async function handleLogin() {
  const errors = await formRef.value?.validate();
  if (errors) return;

  loading.value = true;
  try {
    const result = await userStore.login({
      account: formData.value.account,
      password: formData.value.password,
    });

    if (result.mfaRequired) {
      if (!result.challengeToken) {
        errorMessage.value = '双因素登录凭证获取失败，请重新登录';
        Message.error(errorMessage.value);
        return;
      }
      mfaChallenge.value = result.challengeToken;
      mfaFormData.value.code = '';
      errorMessage.value = '';
      return;
    }

    await enterConsole();
  } catch (error) {
    // 统一走 resolveErrorMessage：CORS/断网/超时等传输层失败没有中文服务端消息，
    // 直接取 error.message 会把英文的 "Network Error" 抛给用户（FRONTEND.md 禁止）。
    // 有服务端中文消息时（如「用户名或密码错误」）会原样透传。
    const msg = resolveErrorMessage(error, networkHint());
    errorMessage.value = msg;
    Message.error(msg);
  } finally {
    loading.value = false;
  }
}

/** 传输层失败（无 response）时给可操作的提示，而不是笼统的「登录失败」。 */
function networkHint(): string {
  const offline = typeof navigator !== 'undefined' && navigator.onLine === false;
  if (offline) return '网络连接已断开，请检查网络后重试';
  return '无法连接服务器，请检查网络或联系管理员';
}

async function handleVerifyMfa() {
  const errors = await mfaFormRef.value?.validate();
  if (errors) return;

  loading.value = true;
  try {
    await userStore.completeMfaLogin(mfaChallenge.value, mfaFormData.value.code.trim());
    mfaChallenge.value = '';
    mfaFormData.value.code = '';
    await enterConsole();
  } catch (error) {
    const msg = resolveErrorMessage(error, '验证失败，请重新登录');
    errorMessage.value = msg;
    Message.error(msg);
    // 后端挑战凭证一次性消费：验证码错一次、或挑战过期/环境校验失败，都必须退回密码登录。
    // 判定同时看后端错误码与文案——只靠文案时，一旦后端改措辞就会静默留在无法成功的第二步。
    const status = (error as { response?: { status?: number } })?.response?.status;
    const code = Number((error as { response?: { data?: { code?: number } } })?.response?.data?.code || 0);
    // 401/403/410 都是挑战不可再用；422 的「登录已失效」同理。
    if (status === 401 || status === 403 || status === 410 || code === 40100 || code === 40300 || code === 41000) {
      handleBackToPassword();
    } else if (msg.includes('重新登录')) {
      handleBackToPassword();
    }
  } finally {
    loading.value = false;
  }
}
</script>
<style lang="less" scoped>
// 登录页按 docs/DESIGN.md §2：内容区白底、单张 Arco 默认白卡，不再使用径向渐变光斑装饰。
.login-container {
  // 100dvh 让移动端地址栏收起/展开时高度不跳变；100vh 作为旧内核回退。
  min-height: 100vh;
  min-height: 100dvh;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 40px 20px;
  background: var(--color-fill-1);
}

.login-card {
  width: 100%;
  max-width: 420px;
  padding: 40px 40px 28px;
  background: var(--color-bg-2);
  border: 1px solid var(--color-border-2);
  border-radius: var(--border-radius-large);
}

.login-logo {
  display: block;
  width: auto;
  height: 40px;
  margin: 0 auto 12px;
}

.login-header {
  text-align: center;
  margin-bottom: 28px;
  padding-bottom: 20px;
  border-bottom: 1px solid var(--color-border-2);

  h1 {
    margin-bottom: 6px;
    color: var(--color-text-1);
    font-size: 20px;
    font-weight: 600;
    letter-spacing: -0.01em;
    line-height: 1.4;
  }

  p {
    color: var(--color-text-2);
    font-size: 14px;
    line-height: 1.6;
  }
}

.login-submit-item {
  :deep(.arco-form-item-wrapper-col) {
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
}

.login-footer {
  margin-top: 24px;
  color: var(--color-text-3);
  font-size: 12px;
  line-height: 1.6;
  text-align: center;
}

@media (max-width: 767.98px) {
  .login-container {
    padding: 24px 16px;
  }

  .login-card {
    padding: 28px 20px 20px;
    border-radius: var(--border-radius-medium);
  }

  .login-header {
    margin-bottom: 22px;
    padding-bottom: 16px;
  }

  .login-footer {
    margin-top: 20px;
  }
}
</style>
