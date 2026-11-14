<template>
  <l-header v-if="settingStore.showHeader" />
</template>
<script setup lang="ts">
import { useSettingStore } from '@/store';

import LHeader from './Header.vue';

const settingStore = useSettingStore();
</script>
