<template>
  <div class="data-state">
    <LoadingState v-if="loading" text="加载中…" compact />
    <!--
      必须显式给 title：TDesign 的 t-empty 在缺省 title 时会回退成「暂无数据」，
      于是错误态会渲染成「暂无数据 / 网络异常」两行字，看起来像同时命中了空态和错误态。
    -->
    <t-empty v-else-if="error" title="加载失败" :description="errorText || '加载失败，请稍后重试'">
      <template #action>
        <t-button theme="primary" variant="outline" @click="emit('retry')">重新加载</t-button>
      </template>
    </t-empty>
    <t-empty v-else-if="empty" title="暂无数据" :description="description || '暂无数据'">
      <template v-if="$slots['empty-action']" #action>
        <slot name="empty-action" />
      </template>
    </t-empty>
    <slot v-else />
  </div>
</template>

<script setup lang="ts">
import LoadingState from './LoadingState.vue';

defineProps<{
  loading?: boolean;
  empty?: boolean;
  error?: boolean;
  errorText?: string;
  description?: string;
}>();

const emit = defineEmits<{
  (e: 'retry'): void;
}>();
</script>
