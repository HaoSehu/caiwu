<template>
  <div :class="layoutCls">
    <!-- 左区：侧边布局是折叠按钮（Logo 在侧栏顶部）；顶部布局是 Logo + 横向菜单 -->
    <div :class="`${prefix}-header-left`">
      <brand-logo v-if="settingStore.showHeaderLogo" @home="goHome" />

      <a-button
        v-if="showCollapseButton"
        :class="`${prefix}-header-collapse`"
        type="text"
        shape="square"
        :aria-label="
          isMobileSidebarToggle
            ? settingStore.isMobileSidebarVisible
              ? '收起菜单'
              : '展开菜单'
            : collapsed
              ? '展开菜单'
              : '折叠菜单'
        "
        @click="changeCollapsed"
      >
        <template #icon>
          <icon-menu-unfold v-if="collapsed" />
          <icon-menu-fold v-else />
        </template>
      </a-button>

      <header-nav v-if="isTopLayout && !isMobile" />
    </div>

    <!-- 右区：工具按钮 + 用户菜单（官方为 outline circle） -->
    <div :class="`${prefix}-header-right`">
      <a-tooltip content="仪表盘" position="bottom">
        <a-button type="text" shape="circle" aria-label="仪表盘" @click="handleNav('/admin/dashboard')">
          <template #icon><icon-dashboard /></template>
        </a-button>
      </a-tooltip>

      <a-tooltip content="设置" position="bottom">
        <a-button type="text" shape="circle" aria-label="设置" @click="toggleSettingPanel">
          <template #icon><icon-settings /></template>
        </a-button>
      </a-tooltip>

      <a-dropdown trigger="click" position="br">
        <a-button type="text" :class="`${prefix}-header-user`">
          <template #icon><icon-user /></template>
          <span :class="`${prefix}-header-user-name`">{{ user.userInfo.name }}</span>
          <icon-down class="header-user-caret" />
        </a-button>
        <template #content>
          <a-doption @click="handleNav('/user/index')">
            <template #icon><icon-user /></template>
            {{ t('layout.header.user') }}
          </a-doption>
          <a-doption @click="openPasswordDialog">
            <template #icon><icon-lock /></template>
            修改密码
          </a-doption>
          <a-doption @click="handleLogout">
            <template #icon><icon-poweroff /></template>
            {{ t('layout.header.signOut') }}
          </a-doption>
        </template>
      </a-dropdown>
    </div>

    <a-modal
      v-model:visible="passwordVisible"
      title="修改密码"
      :width="520"
      :mask-closable="false"
      :ok-loading="passwordSaving"
      ok-text="确定"
      cancel-text="取消"
      :on-before-ok="submitPassword"
    >
      <a-form ref="passwordFormRef" :model="passwordForm" :rules="passwordRules" layout="vertical">
        <a-form-item field="current_password" label="当前密码">
          <a-input-password v-model="passwordForm.current_password" autocomplete="current-password" />
        </a-form-item>
        <a-form-item field="password" label="新密码">
          <a-input-password v-model="passwordForm.password" autocomplete="new-password" />
        </a-form-item>
        <a-form-item field="password_confirmation" label="确认新密码">
          <a-input-password v-model="passwordForm.password_confirmation" autocomplete="new-password" />
        </a-form-item>
      </a-form>
    </a-modal>
  </div>
</template>
<script setup lang="ts">
import type { FieldRule, FormInstance } from '@arco-design/web-vue';
import { Message } from '@arco-design/web-vue';
import {
  IconDashboard,
  IconDown,
  IconLock,
  IconMenuFold,
  IconMenuUnfold,
  IconPoweroff,
  IconSettings,
  IconUser,
} from '@arco-design/web-vue/es/icon';
import { computed, onMounted, onUnmounted, reactive, ref } from 'vue';
import { useRouter } from 'vue-router';

import { adminAuthApi } from '@/api/auth';
import { MOBILE_BREAKPOINT, prefix } from '@/config/global';
import { t } from '@/locales';
import { useSettingStore, useUserStore } from '@/store';
import { errorMessage } from '@/utils/userMessage';

import BrandLogo from './BrandLogo.vue';
import HeaderNav from './HeaderNav.vue';

const router = useRouter();
const settingStore = useSettingStore();
const user = useUserStore();

const passwordVisible = ref(false);
const passwordSaving = ref(false);
const passwordFormRef = ref<FormInstance>();
const passwordForm = reactive({
  current_password: '',
  password: '',
  password_confirmation: '',
});

const passwordRules: Record<string, FieldRule[]> = {
  current_password: [{ required: true, message: '请输入当前密码' }],
  password: [
    { required: true, message: '请输入新密码' },
    { minLength: 8, message: '新密码至少 8 位' },
  ],
  password_confirmation: [{ required: true, message: '请再次输入新密码' }],
};

const MOBILE_POINT = MOBILE_BREAKPOINT;
// 同步取初值：onMounted 前首帧就要按真实视口决定 aria-label 与图标，
// 否则手机端首屏会被读屏识别成「折叠菜单」。
const isMobile = ref(typeof window !== 'undefined' ? window.innerWidth < MOBILE_POINT : false);
const collapsed = computed(() => settingStore.isSidebarCompact);
// 手机端顶栏按钮控制的是侧栏抽屉的显隐，桌面端控制的是折叠态；aria-label 要跟着变。
const isMobileSidebarToggle = computed(() => isMobile.value);

const updateIsMobile = () => {
  isMobile.value = window.innerWidth < MOBILE_POINT;
};

onMounted(() => {
  updateIsMobile();
  window.addEventListener('resize', updateIsMobile);
});

onUnmounted(() => {
  window.removeEventListener('resize', updateIsMobile);
});

const layoutCls = computed(() => [`${prefix}-header-layout`]);

// 「顶部」布局没有侧栏，折叠按钮只在侧边布局（桌面）或移动端（抽屉开关）出现
const isTopLayout = computed(() => !settingStore.showSidebar);
const showCollapseButton = computed(() => isMobile.value || settingStore.showSidebar);

const goHome = () => {
  router.push('/admin/dashboard');
};

const changeCollapsed = () => {
  if (window.innerWidth < MOBILE_POINT) {
    settingStore.updateConfig({ isMobileSidebarVisible: !settingStore.isMobileSidebarVisible });
    return;
  }
  settingStore.updateConfig({ isSidebarCompact: !settingStore.isSidebarCompact });
};

const toggleSettingPanel = () => {
  settingStore.updateConfig({ showSettingPanel: true });
};

const handleNav = (path: string) => {
  router.push(path);
};

const openPasswordDialog = () => {
  passwordForm.current_password = '';
  passwordForm.password = '';
  passwordForm.password_confirmation = '';
  passwordVisible.value = true;
};

// 作为 a-modal 的 on-before-ok：返回 false 弹窗保持打开（校验或接口失败），
// 只有接口成功才返回 true，由弹窗自身关闭。
const submitPassword = async (): Promise<boolean> => {
  const invalid = await passwordFormRef.value?.validate();
  if (invalid) return false;

  passwordSaving.value = true;
  try {
    await adminAuthApi.updatePassword({ ...passwordForm });
    Message.success('密码已更新');
    return true;
  } catch (error) {
    Message.error(errorMessage(error, '修改密码失败'));
    return false;
  } finally {
    passwordSaving.value = false;
  }
};

// 退出登录必须真正清理会话：吊销服务端 token、清本地 token 与 userInfo、
// 丢弃标签页缓存并重置菜单，这一组动作统一由 userStore.logoutAdmin 负责。
// 只做 router.push 的话 token 仍在，用户按后退键或手输 /admin/* 会被守卫直接放行，等于没有登出。
// 也不要带 redirect：登出后再把人送回原页面与「退出」的语义相悖。
const handleLogout = async () => {
  // logoutAdmin 内部已是完整 try/catch/finally（接口失败也不阻断本地清理），不会再抛出
  await user.logoutAdmin();
  router.push('/admin/login');
};
</script>
