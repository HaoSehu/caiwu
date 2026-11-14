<template>
  <page-container class="users-verification-page">
    <verification-panel />
  </page-container>
</template>
<script setup lang="ts">
import PageContainer from '@/components/layout/PageContainer.vue';
import VerificationPanel from '@/pages/users/components/VerificationPanel.vue';

defineOptions({
  name: 'AdminUserVerification',
});
</script>
