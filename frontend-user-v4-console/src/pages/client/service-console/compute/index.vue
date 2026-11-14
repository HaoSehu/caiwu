<template>
  <section class="service-console service-console--compute" :data-mobile-view="isMobile ? 'detail' : undefined">
    <console-breadcrumb />

    <data-state
      :loading="detailLoading"
      :error="Boolean(detailError)"
      :error-text="detailError"
      :empty="!detailLoading && !detailError && (!Number(detail.id || 0) || detail.console_available === false)"
      :description="consoleUnavailableText"
      @retry="handleRetry"
    >
      <console-header />
      <console-alerts />
      <console-workbench :nav-items="consoleNavItems" />
    </data-state>

    <console-dialogs />
  </section>
</template>
<script setup lang="ts">
import DataState from '@caiwu/shared/user-v3/components/DataState.vue';
import { computed, watch } from 'vue';
import { useRouter } from 'vue-router';

import { useDeviceLayout } from '@/composables/useDeviceLayout';
import { isNatConsole } from '@/domains/services/console/useConsoleCore';
import { useServiceConsole } from '@/domains/services/useServiceConsole';

import ConsoleAlerts from '../components/ConsoleAlerts.vue';
import ConsoleBreadcrumb from '../components/ConsoleBreadcrumb.vue';
import ConsoleDialogs from '../components/ConsoleDialogs.vue';
import ConsoleHeader from '../components/ConsoleHeader.vue';
import ConsoleWorkbench from '../components/ConsoleWorkbench.vue';
import { provideServiceConsoleContext } from '../components/context';
import { resolveConsoleNavItems } from '../components/registry';

const router = useRouter();
const { isMobile } = useDeviceLayout();
const serviceConsole = useServiceConsole();
provideServiceConsoleContext(serviceConsole);

const { detail, detailError, detailLoading, availableTabs, bootstrap } = serviceConsole;
// 标签集合随详情动态变化（actions.vnc=false 时隐藏 VNC），不能再用构建期常量
const consoleNavItems = computed(() => resolveConsoleNavItems(availableTabs.value));

// 后端 fail-closed（模板未注册/无控制台）时给一句明确说明，而不是渲染空壳控制台
const consoleUnavailableText = computed(() => {
  if (!Number(detail.value.id || 0)) {
    return '未找到该实例的控制台信息';
  }

  const reason = String(detail.value.console_unavailable_reason || '').trim();

  return reason !== '' ? `暂不支持该实例的在线控制台：${reason}` : '暂不支持该实例的在线控制台';
});

function handleRetry() {
  void bootstrap();
}

watch(
  () => Number(detail.value.id || 0),
  (id) => {
    if (id > 0 && isNatConsole(detail.value)) {
      void router.replace({ name: 'ClientNatConsole', params: { id: String(id) } });
    }
  },
);
</script>
<style src="../components/styles.less" lang="less"></style>
