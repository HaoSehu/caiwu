<template>
  <div class="detail-page-layout" :data-mobile-view="mobileView">
    <!-- 第一层：页头（a-page-header：返回 + 标题 + 副标题 + 右侧操作组） -->
    <div class="detail-page-layout__header">
      <a-page-header
        :title="title"
        :subtitle="subtitle"
        :show-back="showBack"
        class="detail-page-layout__page-header"
        @back="handleBack"
      >
        <template v-if="$slots['header-extra']" #extra>
          <slot name="header-extra" />
        </template>
      </a-page-header>
    </div>

    <!-- 第二层：概览（a-descriptions 或指标卡，由页面提供） -->
    <a-card v-if="$slots.summary" :bordered="false" class="general-card detail-page-layout__summary">
      <slot name="summary" />
    </a-card>

    <!-- 第三层及以后（tabs / 主体 / 抽屉）由页面自理：不同详情页的字段量与形态差异极大，
         骨架不接管，否则会变成一个塞满 if 的巨型组件（见设计文档 §4.3）。 -->
    <slot />
  </div>
</template>
<script setup lang="ts">
/**
 * 详情页骨架（docs/DESIGN.md §5.1，收窄为「页头 + 概览外框」）。
 *
 * 设计取舍（2026-11-12）：详情页之间字段量差 3 倍以上（订单 879 行 / 账单整页是抽屉 / 服务控制台 885 行），
 * 共同部分只有「返回 + 标题 + 概览」。因此骨架只做这两层，tabs 与主体由页面提供，
 * 避免把四种完全不同的详情形态硬塞进一个组件。
 */
import { useRouter } from 'vue-router';

const props = withDefaults(
  defineProps<{
    title?: string;
    subtitle?: string;
    showBack?: boolean;
    backTo?: string;
    backText?: string;
    mobileView?: string;
  }>(),
  {
    title: '',
    subtitle: '',
    showBack: true,
    backTo: '',
    backText: '返回',
    mobileView: undefined,
  },
);

const emit = defineEmits<{
  (e: 'back'): void;
}>();

const router = useRouter();

const handleBack = () => {
  emit('back');
  if (props.backTo) {
    router.push(props.backTo);
    return;
  }
  router.back();
};
</script>
<style lang="less" scoped>
.detail-page-layout {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.detail-page-layout__header {
  padding: 0 4px;
}

.detail-page-layout__summary {
  :deep(.arco-card-body) {
    padding: 20px;
  }
}

@media (max-width: 767.98px) {
  .detail-page-layout__summary {
    :deep(.arco-card-body) {
      padding: 12px;
    }
  }
}
</style>
