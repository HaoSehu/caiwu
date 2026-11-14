<template>
  <a-tag :color="tagColor" class="status-tag" :class="[{ 'status-tag--purple': isPurple }]" :size="size">
    {{ label }}
  </a-tag>
</template>
<script setup lang="ts">
import { getStatusConfig } from '@caiwu/shared/statusConfig';
import { computed } from 'vue';

interface StatusConfig {
  label?: string;
  tagType?: string;
  color?: string;
}

const props = withDefaults(
  defineProps<{
    statusMap: Record<string, unknown>;
    status: unknown;
    size?: 'small' | 'medium' | 'large';
  }>(),
  {
    size: 'small',
  },
);

const config = computed<StatusConfig>(
  () => (getStatusConfig(props.statusMap, props.status as string | number) || {}) as StatusConfig,
);

const label = computed(() => config.value.label || String(props.status ?? '-'));

// statusConfig 的 tagType 是「框架无关语义」（success / warning / danger / info / primary / purple）。
// Arco 的 Tag 只接受 success / warning / danger / processing / blue / cyan / ... 等色名，
// 这里做一次语义映射，保持与其它端的颜色含义一致。
const ARCO_TAG_COLOR: Record<string, string> = {
  success: 'green',
  warning: 'orange',
  danger: 'red',
  info: 'gray',
  primary: 'arcoblue',
  blue: 'arcoblue',
  purple: 'purple',
};

const semantic = computed(() => String(config.value.tagType || config.value.color || 'default'));

const isPurple = computed(() => semantic.value === 'purple');

const tagColor = computed(() => {
  const mapped = ARCO_TAG_COLOR[semantic.value];
  // 语义名未命中时不传 color，走 Arco 默认灰底标签
  return mapped || undefined;
});
</script>
<style lang="less" scoped>
.status-tag {
  font-variant-numeric: tabular-nums;
}

.status-tag--purple {
  color: #8b5cf6;
  background: rgba(139, 92, 246, 0.12);
  border-color: transparent;
}
</style>
