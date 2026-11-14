<template>
  <a-drawer
    v-model:visible="showSettingPanel"
    :width="360"
    :footer="false"
    title="页面设置"
    @cancel="handleCloseDrawer"
  >
    <!-- auto-label-width：360px 抽屉里默认的 5/24 标签列只有 68px（含 16px 内边距），
         4 个汉字就会被折成两行；交给 Arco 按最长标签撑开，标签不再换行 -->
    <a-form :model="formData" layout="horizontal" label-align="left" auto-label-width>
      <a-form-item label="导航布局" field="layout">
        <a-radio-group v-model="formData.layout" type="button">
          <a-radio value="side">侧边</a-radio>
          <a-radio value="top">顶部</a-radio>
        </a-radio-group>
      </a-form-item>

      <a-form-item label="显示面包屑" field="showBreadcrumb">
        <a-switch v-model="formData.showBreadcrumb" />
      </a-form-item>

      <a-form-item label="显示页脚" field="showFooter">
        <a-switch v-model="formData.showFooter" />
      </a-form-item>

      <a-form-item label="多标签页" field="isUseTabsRouter">
        <a-switch v-model="formData.isUseTabsRouter" />
      </a-form-item>
    </a-form>
  </a-drawer>
</template>
<script setup lang="ts">
import { computed, ref, watchEffect } from 'vue';

import STYLE_CONFIG from '@/config/style';
import { useSettingStore } from '@/store';

const settingStore = useSettingStore();

const initStyleConfig = () => {
  // 浅拷贝一份，避免直接改写 STYLE_CONFIG 这个模块级单例
  const styleConfig = { ...STYLE_CONFIG };
  for (const key in styleConfig) {
    // 用 hasOwnProperty.call 而非 Object.hasOwn：后者要 Chrome 93 / Safari 15.4，超出仓库声明的浏览器基线
    if (Object.prototype.hasOwnProperty.call(styleConfig, key)) {
      (styleConfig[key as keyof typeof styleConfig] as any) = settingStore[key as keyof typeof styleConfig];
    }
  }

  // 顶栏不再提供开关（壳层靠它承载面包屑/工具区，隐藏后没有恢复入口），
  // 这里直接纠正历史持久化下来的 showHeader=false。
  styleConfig.showHeader = true;
  styleConfig.hideHeaderLogo = false;

  return styleConfig;
};

const formData = ref({ ...initStyleConfig() });

// 设置项即时生效：任一开关变更都写回 store
watchEffect(() => {
  const { layout, showHeader, showBreadcrumb, showFooter, isUseTabsRouter, hideHeaderLogo } = formData.value;
  settingStore.updateConfig({ layout, showHeader, showBreadcrumb, showFooter, isUseTabsRouter, hideHeaderLogo });
});

const showSettingPanel = computed({
  get() {
    return settingStore.showSettingPanel;
  },
  set(newVal: boolean) {
    settingStore.updateConfig({ showSettingPanel: newVal });
  },
});

const handleCloseDrawer = () => {
  settingStore.updateConfig({ showSettingPanel: false });
};
</script>
