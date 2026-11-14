<template>
  <section class="register-bar-section">
    <div class="register-bar">
      <div class="register-bar__inner container">
        <h2 class="register-bar__title">
          现在注册，开启您的<span class="register-bar__title-keep"
            >互联网高速稳定之旅！</span
          >
        </h2>
        <button
          type="button"
          class="register-bar__button"
          @click="goRegister"
        >
          立即注册
        </button>
      </div>
    </div>
  </section>
</template>

<script setup>
import { navigateToConsole } from '@/utils/consoleUrl'

function goRegister() {
  navigateToConsole('/client/register')
}
</script>

<style scoped lang="scss">
.container {
  @include site-container;
}

.register-bar-section {
  padding: 24px 0 64px;
  background: $bg-color-card;
}

.register-bar {
  position: relative;
  overflow: hidden;
  border: 1px solid $color-primary-border;
  border-radius: 12px;
  @include site-container;
  background: linear-gradient(90deg, $color-primary-soft 0%, $bg-color-card 72%);
}

.register-bar__inner {
  position: relative;
  z-index: 1;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 24px;
  padding: 28px 40px;
}

.register-bar__title {
  margin: 0;
  color: $text-color-heading;
  font-size: clamp(18px, 2vw, 22px);
  font-weight: 600;
  letter-spacing: 0.01em;
}

.register-bar__button {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex-shrink: 0;
  min-width: 132px;
  height: 44px;
  padding: 0 26px;
  border: none;
  border-radius: $btn-border-radius;
  background: $color-primary;
  color: $text-color-inverse;
  font-size: 14px;
  font-weight: 600;
  cursor: pointer;
  transition:
    transform 0.22s cubic-bezier(0.22, 1, 0.36, 1),
    background 0.22s cubic-bezier(0.22, 1, 0.36, 1);
}

.register-bar__button:hover {
  transform: translateY(-1px);
  background: $color-primary-hover;
}

.register-bar__button:focus-visible {
  outline: 2px solid $color-primary-active;
  outline-offset: 3px;
}

.register-bar__button:active {
  transform: translateY(0);
}

@media (max-width: $breakpoint-nav) {
  .container {
    width: min(100%, calc(100% - 32px));
  }

  .register-bar__inner {
    flex-direction: column;
    align-items: flex-start;
    gap: 16px;
    padding: 24px 20px;
  }

  .register-bar__button {
    align-self: stretch;
  }
}

@media (max-width: $breakpoint-compact) {
  .register-bar {
    width: calc(100% - 24px);
  }

  .register-bar__title {
    font-size: 15px;
  }

  // 360px 下标题必须折行，保持「互联网…」整体不被拆开，避免单字孤行
  .register-bar__title-keep {
    white-space: nowrap;
  }
}
</style>
