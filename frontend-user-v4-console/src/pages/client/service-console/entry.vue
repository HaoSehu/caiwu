<template>
  <section class="service-console-entry" :data-mobile-view="isMobile ? 'detail' : undefined">
    <t-loading :loading="loading" text="正在打开实例控制台" />
  </section>
</template>
<script setup lang="ts">
import { MessagePlugin } from 'tdesign-vue-next/es/message/plugin';
import { computed, onMounted, ref } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import servicesApi from '@/api/domains/services';
import { useDeviceLayout } from '@/composables/useDeviceLayout';
import { isNatConsole, normalizeConsoleDetail, rememberConsoleDetail } from '@/domains/services/console/useConsoleCore';
import type { ConsoleServiceDetail } from '@/types/client';
import { getErrorMessage } from '@/utils/error';

const route = useRoute();
const router = useRouter();
const { isMobile } = useDeviceLayout();
const loading = ref(true);
const serviceId = computed(() => Number(route.params.id));

onMounted(async () => {
  const id = serviceId.value;

  if (!Number.isFinite(id) || id <= 0) {
    await router.replace({ name: 'ClientServices' });
    return;
  }

  try {
    const response = await servicesApi.serviceDetail(id);
    const service = normalizeConsoleDetail((response.data || {}) as ConsoleServiceDetail);
    // 类型判定已拿到完整详情，交给目标页复用，避免进入控制台时重复请求同一份详情
    rememberConsoleDetail(id, service);
    await router.replace({
      name: isNatConsole(service) ? 'ClientNatConsole' : 'ClientComputeConsole',
      params: { id: String(id) },
    });
  } catch (error: unknown) {
    MessagePlugin.error(getErrorMessage(error, '实例控制台加载失败'));
    await router.replace({ name: 'ClientServices' });
  } finally {
    loading.value = false;
  }
});
</script>
<style scoped lang="less">
.service-console-entry {
  display: flex;
  align-items: center;
  justify-content: center;
  min-height: 15rem;
}
</style>
