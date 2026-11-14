<template>
  <result :title="t('pages.result.404.title')" :tip="t('pages.result.404.subtitle')" type="404">
    <div class="result-actions">
      <a-button @click="goHome">{{ t('pages.result.404.back') }}</a-button>
      <a-button type="outline" @click="goBack">{{ t('pages.result.404.backPrev') }}</a-button>
    </div>
  </result>
</template>
<script setup lang="ts">
import { useRouter } from 'vue-router';

import Result from '@/components/result/index.vue';
import { t } from '@/locales';

defineOptions({
  name: 'Result404',
});

const router = useRouter();

const goHome = () => router.push('/admin/dashboard');
const goBack = () => router.back();
</script>
