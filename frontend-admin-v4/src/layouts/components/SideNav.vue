<template>
  <!-- 桌面端跟随布局开关；移动端必须始终有抽屉导航（顶部布局没有横向菜单位） -->
  <template v-if="settingStore.showSidebar || isMobile">
    <!-- 桌面端：固定侧栏，顶部是品牌区（Logo），下方菜单滚动 -->
    <a-layout-sider
      v-if="!isMobile"
      :class="sideNavCls"
      :width="LAYOUT_SIDER_WIDTH"
      :collapsed-width="LAYOUT_SIDER_COLLAPSED_WIDTH"
      :collapsed="collapsed"
      :hide-trigger="true"
      :collapsible="false"
    >
      <div :class="`${prefix}-side-nav-inner`">
        <div :class="`${prefix}-side-nav-logo`">
          <brand-logo :compact="collapsed" @home="goHome" />
        </div>

        <div :class="`${prefix}-side-nav-scroll`">
          <a-menu
            :class="menuCls"
            :selected-keys="selectedKeys"
            :open-keys="openKeys"
            :collapsed="collapsed"
            :accordion="false"
            :auto-open-selected="true"
            :level-indent="LAYOUT_MENU_LEVEL_INDENT"
            @menu-item-click="handleMenuClick"
            @sub-menu-click="onSubMenuClick"
          >
            <side-nav-items :items="menu" :level="0" />
          </a-menu>
        </div>

        <span :class="`${prefix}-side-nav-version`">
          <span>v{{ pgk.version }}</span>
        </span>
      </div>
    </a-layout-sider>

    <!-- 移动端：抽屉侧栏（官方 default-layout.vue 用 a-drawer placement="left"） -->
    <a-drawer
      v-else
      :visible="settingStore.isMobileSidebarVisible"
      placement="left"
      :width="mobileDrawerWidth"
      :footer="false"
      :closable="false"
      :mask-closable="true"
      :class="`${prefix}-mobile-sider-drawer`"
      unmount-on-close
      @cancel="closeMobileSidebar"
    >
      <div :class="`${prefix}-side-nav-inner`">
        <div :class="`${prefix}-side-nav-logo`">
          <brand-logo @home="goHome" />
        </div>

        <div :class="`${prefix}-side-nav-scroll`">
          <a-menu
            :class="menuCls"
            :selected-keys="selectedKeys"
            :open-keys="openKeys"
            :accordion="false"
            :auto-open-selected="true"
            :level-indent="LAYOUT_MENU_LEVEL_INDENT"
            @menu-item-click="handleMenuClick"
            @sub-menu-click="onSubMenuClick"
          >
            <side-nav-items :items="menu" :level="0" />
          </a-menu>
        </div>
      </div>
    </a-drawer>
  </template>
</template>
<script setup lang="ts">
import type { PropType } from 'vue';
import { computed, onMounted, onUnmounted, ref, watch } from 'vue';
import { useRouter } from 'vue-router';

import {
  LAYOUT_MENU_LEVEL_INDENT,
  LAYOUT_SIDER_COLLAPSED_WIDTH,
  LAYOUT_SIDER_WIDTH,
  MOBILE_BREAKPOINT,
  prefix,
} from '@/config/global';
import { findMenuTrail } from '@/layouts/menuTrail';
import { getActive } from '@/router';
import { useSettingStore } from '@/store';
import type { MenuRoute, ModeType } from '@/types/interface';

import pgk from '../../../package.json';
import BrandLogo from './BrandLogo.vue';
import SideNavItems from './SideNavItems.vue';

const { menu } = defineProps({
  menu: {
    type: Array as PropType<MenuRoute[]>,
    default: () => [],
  },
  theme: {
    type: String as PropType<ModeType>,
    default: 'light',
  },
});

const MOBILE_POINT = MOBILE_BREAKPOINT;

const router = useRouter();
const settingStore = useSettingStore();
const isMobile = ref(typeof window !== 'undefined' ? window.innerWidth < MOBILE_POINT : false);

// 手机端抽屉宽度：官方未指定（Arco Drawer 默认 250）。菜单文字最长为 5 个汉字 + 图标，
// 240px 足够；再窄的长菜单会省掉右侧留白，也更窄屏友好（320px 屏下取 72vw = 230px）。
const mobileDrawerWidth = 'min(72vw, 240px)';

// 桌面端折叠态跟随设置；移动端始终展开（抽屉内不需要折叠）
const collapsed = computed(() => (isMobile.value ? false : settingStore.isSidebarCompact));

const selectedKeys = computed<string[]>(() => {
  const active = getActive();
  return active ? [active] : [];
});

// 展开的分组路径：默认展开当前页面所在分支，用户点击后按其选择覆盖
const openKeys = ref<string[]>([]);

const syncOpenKeys = () => {
  const active = getActive();
  if (!active) {
    openKeys.value = [];
    return;
  }

  // 先按当前路径自身找分支：分组的 path 是 /admin/menu/xxx 这类虚拟路径，叶子（如 /admin/sms/accounts）
  // 的上级并不等于它的路径前缀，只做前缀裁剪会一直匹配不到，侧栏就停在收起态。
  const selfTrail = findMenuTrail(menu as MenuRoute[], active);
  if (selfTrail && selfTrail.length > 1) {
    openKeys.value = selfTrail.filter((path) => path !== active);
    return;
  }

  // 兜底：菜单树里只有父路径（带 query/额外段的路由），父路径逐级尝试：
  // /admin/products/specs → /admin/products → /admin
  const parts = active.split('/').filter(Boolean);
  for (let index = parts.length - 1; index >= 0; index -= 1) {
    const candidate = `/${parts.slice(0, index).join('/')}`;
    const trail = findMenuTrail(menu as MenuRoute[], candidate);
    if (trail) {
      openKeys.value = trail.filter((path) => path !== candidate);
      return;
    }
  }
  openKeys.value = [];
};

watch(
  () => getActive(),
  () => syncOpenKeys(),
);

// 菜单数据异步构建完成后重算展开分支，否则刷新时分组会停留在收起态
watch(
  () => menu,
  () => syncOpenKeys(),
);

const onSubMenuClick = (key: string) => {
  if (!key) return;
  openKeys.value = openKeys.value.includes(key)
    ? openKeys.value.filter((item) => item !== key)
    : [...openKeys.value, key];
};

const sideNavCls = computed(() => [`${prefix}-sidebar-layout`, { [`${prefix}-sidebar-collapsed`]: collapsed.value }]);

const menuCls = computed(() => [`${prefix}-side-nav`, { [`${prefix}-side-nav-collapsed`]: collapsed.value }]);

const closeMobileSidebar = () => {
  settingStore.updateConfig({ isMobileSidebarVisible: false });
};

// Logo 是「回工作台」入口：移动端抽屉里点击后要顺手收起抽屉，否则会盖住目标页面
const goHome = () => {
  router.push('/admin/dashboard');
  if (isMobile.value) closeMobileSidebar();
};

const handleMenuClick = (key: string) => {
  if (!key) return;
  router.push(key);
  if (isMobile.value) closeMobileSidebar();
};

const syncViewport = () => {
  const mobile = window.innerWidth < MOBILE_POINT;
  const nextCompact = !mobile && window.innerWidth <= 1200;
  const nextMobileVisible = mobile ? settingStore.isMobileSidebarVisible : false;

  // resize 高频触发：仅在计算结果变化时写入 store，避免无意义的全局重渲染
  if (
    isMobile.value === mobile &&
    settingStore.isSidebarCompact === nextCompact &&
    settingStore.isMobileSidebarVisible === nextMobileVisible
  ) {
    return;
  }

  isMobile.value = mobile;
  settingStore.updateConfig({
    isSidebarCompact: nextCompact,
    isMobileSidebarVisible: nextMobileVisible,
  });
};

onMounted(() => {
  syncViewport();
  syncOpenKeys();
  window.addEventListener('resize', syncViewport);
});

onUnmounted(() => {
  window.removeEventListener('resize', syncViewport);
});
</script>
