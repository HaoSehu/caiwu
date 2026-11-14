<template>
  <page-container class="user-center-page">
    <a-card :bordered="false" title="个人信息" class="profile-card">
      <a-spin :loading="loading">
        <a-form
          ref="formRef"
          :model="formData"
          :rules="formRules"
          layout="vertical"
          :disabled="!editing"
          @submit="handleSave"
        >
          <div class="profile-grid">
            <a-form-item label="用户名" field="username">
              <a-input v-model="formData.username" disabled />
              <template #help>用户名不可修改</template>
            </a-form-item>
            <a-form-item label="昵称" field="nickname">
              <a-input v-model="formData.nickname" placeholder="请输入昵称" :maxlength="30" />
            </a-form-item>
            <a-form-item label="邮箱" field="email">
              <a-input v-model="formData.email" disabled />
            </a-form-item>
            <a-form-item label="角色" field="role">
              <a-tag color="arcoblue">{{ formData.role || '-' }}</a-tag>
            </a-form-item>
          </div>
          <div class="profile-actions">
            <a-space v-if="!editing">
              <a-button type="primary" @click="startEdit">编辑资料</a-button>
            </a-space>
            <a-space v-else>
              <a-button html-type="submit" :loading="saving" type="primary">保存</a-button>
              <a-button @click="cancelEdit">取消</a-button>
            </a-space>
          </div>
        </a-form>
      </a-spin>
    </a-card>

    <a-card :bordered="false" title="双重验证" class="mfa-card">
      <a-spin :loading="mfaLoading">
        <div class="mfa-status">
          <span class="mfa-status-label">当前状态</span>
          <a-tag :color="arcoTagColor(mfaEnabled ? 'success' : 'warning')">
            {{ mfaEnabled ? '已启用' : '未启用' }}
          </a-tag>
        </div>

        <a-alert type="info">
          启用后登录需要输入身份验证器（如 Google Authenticator、1Password）中的 6 位动态码；
          这是防止密码泄漏后账号被直接接管的关键一道闸。
        </a-alert>

        <!-- 绑定第一步：展示密钥与 otpauth 链接，由管理员自行录入认证器 -->
        <template v-if="!mfaEnabled && mfaSetupData">
          <a-alert
            class="mfa-setup-alert"
            type="info"
            :title="`请把下面的密钥手动添加到身份验证器（有效期 ${mfaSetupData.expires_in / 60} 分钟）`"
          />
          <a-form
            ref="mfaEnableFormRef"
            :model="mfaEnableForm"
            :rules="mfaEnableRules"
            layout="vertical"
            class="mfa-form"
          >
            <a-form-item label="密钥">
              <a-input :value="mfaSetupData.secret" readonly />
            </a-form-item>
            <a-form-item label="otpauth">
              <a-input :value="mfaSetupData.otpauth_uri" readonly />
            </a-form-item>
            <a-form-item label="动态码" field="code">
              <a-input v-model="mfaEnableForm.code" placeholder="输入认证器生成的 6 位动态码" :maxlength="6" />
            </a-form-item>
          </a-form>
          <a-space>
            <a-button :loading="mfaSubmitting" type="primary" @click="handleEnableMfa">确认启用</a-button>
            <a-button :disabled="mfaSubmitting" @click="cancelMfaSetup">取消</a-button>
          </a-space>
        </template>

        <!-- 绑定成功：恢复码只显示这一次，关闭后无法再次查看 -->
        <template v-if="recoveryCodes.length > 0">
          <a-alert
            class="mfa-setup-alert"
            type="warning"
            title="恢复码仅显示这一次，请立即保存到安全位置。手机丢失时可用其中任意一条登录。"
          />
          <div class="mfa-recovery-codes">
            <code v-for="code in recoveryCodes" :key="code">{{ code }}</code>
          </div>
          <a-button @click="recoveryCodes = []">我已保存</a-button>
        </template>

        <!-- 未启用且未开始绑定 -->
        <a-button
          v-if="!mfaEnabled && !mfaSetupData && recoveryCodes.length === 0"
          class="mfa-setup-button"
          :loading="mfaSubmitting"
          type="primary"
          @click="handleSetupMfa"
        >
          启用双重验证
        </a-button>

        <!-- 已启用：解绑需要密码 + 动态码两因子 -->
        <template v-if="mfaEnabled">
          <a-form
            ref="mfaDisableFormRef"
            :model="mfaDisableForm"
            :rules="mfaDisableRules"
            layout="vertical"
            class="mfa-form"
          >
            <a-form-item label="当前密码" field="password">
              <a-input v-model="mfaDisableForm.password" type="password" placeholder="请输入当前登录密码" />
            </a-form-item>
            <a-form-item label="动态码" field="code">
              <a-input v-model="mfaDisableForm.code" placeholder="动态码或一条恢复码" :maxlength="32" />
            </a-form-item>
          </a-form>
          <a-button :loading="mfaSubmitting" status="danger" type="outline" @click="handleDisableMfa">
            解绑双重验证
          </a-button>
        </template>
      </a-spin>
    </a-card>
  </page-container>
</template>
<script setup lang="ts">
import type { FieldRule, FormInstance } from '@arco-design/web-vue';
import { Message, Modal } from '@arco-design/web-vue';
import { onMounted, reactive, ref } from 'vue';

import { adminAuthApi } from '@/api/auth';
import PageContainer from '@/components/layout/PageContainer.vue';
import { useUserStore } from '@/store';
import { arcoTagColor } from '@/utils/arcoStatus';
import { errorMessage } from '@/utils/userMessage';

// 路由 name 是 UserIndex（src/router/modules/user.ts:14），KeepAlive 的 include 按组件 name 匹配；
// 不显式声明时会退化为文件名推断的 index，导致该页缓存静默失效（审查 L2）。
defineOptions({ name: 'UserIndex' });

interface MfaSetupResult {
  secret: string;
  otpauth_uri: string;
  issuer: string;
  expires_in: number;
}

const userStore = useUserStore();

const formRef = ref<FormInstance>();
const loading = ref(false);
const saving = ref(false);
const editing = ref(false);

const formData = reactive({
  username: '',
  nickname: '',
  email: '',
  role: '',
});

const formRules: Record<string, FieldRule[]> = {
  nickname: [
    { required: true, message: '请输入昵称' },
    { max: 30, message: '昵称最多 30 个字符' },
  ],
};

const mfaLoading = ref(false);
const mfaSubmitting = ref(false);
const mfaEnabled = ref(false);
const mfaSetupData = ref<MfaSetupResult | null>(null);
const recoveryCodes = ref<string[]>([]);

const mfaEnableFormRef = ref<FormInstance>();
const mfaEnableForm = reactive({ code: '' });
const mfaEnableRules: Record<string, FieldRule[]> = {
  code: [{ required: true, message: '请输入动态验证码' }],
};

const mfaDisableFormRef = ref<FormInstance>();
const mfaDisableForm = reactive({ password: '', code: '' });
const mfaDisableRules: Record<string, FieldRule[]> = {
  password: [{ required: true, message: '请输入当前密码' }],
  code: [{ required: true, message: '请输入动态验证码' }],
};

const fetchProfile = async () => {
  loading.value = true;
  try {
    const info = await userStore.getUserInfo();
    formData.username = ((info as Record<string, unknown>).username as string) || '';
    formData.nickname = ((info as Record<string, unknown>).nickname as string) || '';
    formData.email = ((info as Record<string, unknown>).email as string) || '';
    formData.role = ((info as Record<string, unknown>).role as string) || '';
    // 后端 /auth/info 返回 mfa_enabled，是双因素状态的唯一真源，
    // 不额外加一个只为展示的接口。
    mfaEnabled.value = Boolean((info as Record<string, unknown>).mfa_enabled);
  } catch {
    // getUserInfo 内部已处理错误
  } finally {
    loading.value = false;
  }
};

onMounted(() => {
  fetchProfile();
});

const startEdit = () => {
  editing.value = true;
};

const cancelEdit = () => {
  editing.value = false;
  fetchProfile();
};

const handleSave = async () => {
  const result = await formRef.value?.validate?.();
  if (result && Object.keys(result).length) return;

  saving.value = true;
  try {
    await adminAuthApi.updateProfile({ nickname: formData.nickname });
    Message.success('资料已更新');
    editing.value = false;
    // 同步更新 store 中的用户信息
    userStore.userInfo = {
      ...userStore.userInfo,
      name: formData.nickname || userStore.userInfo.name,
      nickname: formData.nickname,
    };
  } catch (error) {
    Message.error(errorMessage(error, '保存失败'));
  } finally {
    saving.value = false;
  }
};

const handleSetupMfa = async () => {
  mfaSubmitting.value = true;
  try {
    const res = (await adminAuthApi.mfaSetup()) as MfaSetupResult;
    mfaSetupData.value = res;
    mfaEnableForm.code = '';
    Message.success('已生成绑定密钥，请录入身份验证器');
  } catch (error) {
    Message.error(errorMessage(error, '生成绑定密钥失败'));
  } finally {
    mfaSubmitting.value = false;
  }
};

const cancelMfaSetup = () => {
  mfaSetupData.value = null;
  mfaEnableForm.code = '';
};

const handleEnableMfa = async () => {
  const result = await mfaEnableFormRef.value?.validate?.();
  if (result && Object.keys(result).length) return;

  mfaSubmitting.value = true;
  try {
    const res = (await adminAuthApi.mfaEnable({ code: mfaEnableForm.code.trim() })) as {
      recovery_codes?: string[];
    };
    mfaEnabled.value = true;
    mfaSetupData.value = null;
    mfaEnableForm.code = '';
    recoveryCodes.value = res.recovery_codes || [];
    Message.success('双重验证已启用');
  } catch (error) {
    Message.error(errorMessage(error, '启用失败'));
  } finally {
    mfaSubmitting.value = false;
  }
};

/** 解绑双重验证不可逆，提交前二次确认。 */
function confirmDisableMfa() {
  return new Promise<boolean>((resolve) => {
    const dialog = Modal.confirm({
      title: '确认解绑双重验证',
      content: '解绑后该账号登录将不再校验动态口令，且恢复码全部失效。确认继续？',
      okText: '确定解绑',
      cancelText: '取消',
      onOk() {
        dialog.close();
        resolve(true);
      },
      onCancel() {
        resolve(false);
      },
      onClose() {
        resolve(false);
      },
    });
  });
}

const handleDisableMfa = async () => {
  const result = await mfaDisableFormRef.value?.validate?.();
  if (result && Object.keys(result).length) return;
  if (!(await confirmDisableMfa())) return;

  mfaSubmitting.value = true;
  try {
    await adminAuthApi.mfaDisable({
      password: mfaDisableForm.password,
      code: mfaDisableForm.code.trim(),
    });
    mfaEnabled.value = false;
    mfaDisableForm.password = '';
    mfaDisableForm.code = '';
    Message.success('双重验证已解绑');
  } catch (error) {
    Message.error(errorMessage(error, '解绑失败'));
  } finally {
    mfaSubmitting.value = false;
  }
};
</script>
<style lang="less" scoped>
.profile-card {
  max-width: 760px;
}

.profile-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 0 20px;
}

.profile-actions {
  display: flex;
  justify-content: flex-end;
}

.mfa-card {
  max-width: 760px;
}

.mfa-status {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 12px;
}

.mfa-status-label {
  font-size: 14px;
  color: var(--color-text-2);
}

.mfa-form {
  margin-top: 12px;
}

.mfa-setup-alert {
  margin-top: 12px;
}

.mfa-setup-button {
  margin-top: 12px;
}

.mfa-recovery-codes {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(140px, 1fr));
  gap: 8px;
  margin: 12px 0 16px;

  code {
    padding: 8px 10px;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 14px;
    letter-spacing: 0.06em;
    background: var(--color-fill-2);
    border-radius: var(--border-radius-small);
    text-align: center;
  }
}

@media (max-width: 767.98px) {
  .profile-grid {
    grid-template-columns: 1fr;
  }

  .profile-card,
  .mfa-card {
    max-width: none;
  }
}
</style>
