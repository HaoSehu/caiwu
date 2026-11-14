<template>
  <section class="client-result-404">
    <div class="result-404-card">
      <p class="result-404-code" aria-hidden="true">404</p>
      <h1 class="result-404-title">页面不存在或已下线</h1>
      <p class="result-404-description">请检查地址是否输入正确，或返回控制台继续操作。</p>
      <div class="result-404-actions">
        <t-button theme="primary" @click="handleBackToConsole">返回控制台首页</t-button>
        <t-button v-if="canGoBack" variant="outline" @click="handleGoBack">返回上一页</t-button>
      </div>
    </div>
  </section>
</template>
<script setup lang="ts">
import { computed } from 'vue';
import { useRouter } from 'vue-router';

const router = useRouter();

// E-02：优先回到「上一个站内路径」而不是写死首页。控制台的标签页状态存在 sessionStorage，
// 用户在哪个列表点错地址是可以记住的；没有记录时再退回首页。
// 用 replace 而非 push：从 404 跳走若留下历史记录，用户点浏览器后退会立刻回到这个
// 不存在的地址，形成「退不出去」的死循环。replace 把 404 从会话历史里换掉。
const LAST_PATH_KEY = 'client:last-visited-path';

function readLastPath(): string {
  try {
    const value = window.sessionStorage.getItem(LAST_PATH_KEY);
    // 只接受站内绝对路径，避免把脏值（外链、协议相对地址）当成跳转目标
    if (!value || !value.startsWith('/') || value.startsWith('//')) return '';
    if (value.startsWith('/client/result-404') || value.startsWith('/404')) return '';
    return value;
  } catch {
    return '';
  }
}

function handleBackToConsole() {
  const lastPath = readLastPath();
  router.replace(lastPath || '/client/dashboard');
}

// E-03：直接输入地址打开时 history.state.back 为空，但会话里可能仍有上一条站内记录；
// 两者都没有才隐藏按钮，避免出现点了没反应的按钮。
const canGoBack = computed(() => {
  const state = window.history?.state as { back?: unknown } | null;
  if (state && typeof state.back === 'string') return true;
  return Boolean(readLastPath());
});

function handleGoBack() {
  const state = window.history?.state as { back?: unknown } | null;
  if (state && typeof state.back === 'string') {
    router.back();
    return;
  }
  handleBackToConsole();
}
</script>
<style scoped lang="less">
.client-result-404 {
  display: flex;
  flex: 1;
  align-items: center;
  justify-content: center;
  min-height: 60vh;
  // padding 由 Starter 布局层统一提供
}

.result-404-card {
  display: flex;
  flex-direction: column;
  gap: var(--td-comp-margin-s);
  align-items: center;
  width: min(100%, 26rem);
  padding: var(--td-comp-paddingTB-xxl) var(--td-comp-paddingLR-xl);
  text-align: center;
  background: var(--td-bg-color-container);
  border: thin solid var(--td-component-stroke);
  // 全站唯一漏掉圆角与阴影的卡片，补齐到与其它卡片一致
  border-radius: var(--td-radius-medium);
  box-shadow: var(--td-shadow-1);
}

.result-404-code {
  margin: 0;
  color: var(--td-brand-color);
  font: var(--td-font-headline-large);
  // E-05：font 简写已含字重与行高，不再在后面单独覆盖（顺序依赖极易被后续改动打破）
  line-height: 1;
}

.result-404-title {
  margin: var(--td-comp-margin-xs) 0 0;
  color: var(--td-text-color-primary);
  // 字体简写已含字重，后面的 font-weight 属于重复声明
  font: var(--td-font-title-large);
}

.result-404-description {
  margin: 0;
  color: var(--td-text-color-secondary);
  font: var(--td-font-body-medium);
}

.result-404-actions {
  display: flex;
  flex-wrap: wrap;
  gap: var(--td-comp-margin-s);
  justify-content: center;
  margin-top: var(--td-comp-margin-m);
}
</style>
