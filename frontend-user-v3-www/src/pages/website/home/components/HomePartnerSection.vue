<template>
  <section class="partner-section">
    <div class="container partner-section__head">
      <h2 class="partner-section__title">优质合作伙伴 共建创欧云计算生态</h2>
      <p class="partner-section__desc">以优质资源与服务领航开拓，助力更多企业高效上云</p>
    </div>

    <div class="partner-section__marquee-wrap" ref="marqueeWrapRef">
      <div
        v-for="strip in partnerStrips"
        :key="strip.id"
        class="partner-section__marquee-row"
        :class="{
          'partner-section__marquee-row--reverse': strip.direction === 'reverse',
          'is-paused': !isMarqueeActive,
        }"
      >
        <div
          class="partner-section__marquee-track"
          :style="{ '--speed': strip.speed }"
        >
          <img
            class="partner-section__strip"
            :src="strip.src"
            :alt="strip.alt"
            :width="strip.width"
            height="80"
            loading="lazy"
            decoding="async"
          />
          <img
            class="partner-section__strip"
            :src="strip.src"
            :alt="strip.alt"
            :width="strip.width"
            height="80"
            loading="lazy"
            decoding="async"
            aria-hidden="true"
          />
        </div>
      </div>
    </div>
  </section>
</template>

<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref } from 'vue'
import { partnerStrips } from '@/data/homePartners'

const marqueeWrapRef = ref<HTMLElement | null>(null)
// 离屏/减弱动效时暂停跑马灯，避免不可见动画空转
const isMarqueeActive = ref(true)
let marqueeVisibilityObserver: IntersectionObserver | null = null

onMounted(() => {
  if (
    typeof window !== 'undefined' &&
    window.matchMedia?.('(prefers-reduced-motion: reduce)').matches
  ) {
    isMarqueeActive.value = false
    return
  }

  if (typeof window !== 'undefined' && 'IntersectionObserver' in window) {
    marqueeVisibilityObserver = new IntersectionObserver((entries) => {
      isMarqueeActive.value = entries[0]?.isIntersecting ?? true
    }, { threshold: 0 })
    if (marqueeWrapRef.value) {
      marqueeVisibilityObserver.observe(marqueeWrapRef.value)
    }
  }
})

onBeforeUnmount(() => {
  marqueeVisibilityObserver?.disconnect()
  marqueeVisibilityObserver = null
})
</script>

<style scoped lang="scss">
@use '@/assets/styles/variables' as *;

.partner-section {
  background: $bg-color-card;
  padding: 72px 0 64px;

  &__head {
    text-align: center;
    margin-bottom: 40px;
  }

  &__title {
    // 与 HomeProductTabs / HomeSolutionSection / HomeNewsSection 的标题规格保持一致
    font-size: clamp(26px, 2.4vw, 30px);
    font-weight: 700;
    color: $text-color-primary;
    line-height: 1.3;
    margin: 0 0 12px;
  }

  &__desc {
    font-size: clamp(14px, 1.6vw, 16px);
    color: $text-color-secondary;
    margin: 0;
    line-height: 1.6;
  }

  &__marquee-wrap {
    display: flex;
    flex-direction: column;
    gap: 10px;
    overflow: hidden;
  }

  &__marquee-row {
    overflow: hidden;
    width: 100%;

    .partner-section__marquee-track {
      display: flex;
      animation: partner-marquee-scroll var(--speed, 20s) linear infinite;
      width: max-content;
    }

    &--reverse .partner-section__marquee-track {
      animation-direction: reverse;
    }

    &.is-paused .partner-section__marquee-track {
      animation-play-state: paused;
    }
  }

  &__strip {
    flex-shrink: 0;
    height: 80px;
    width: auto;
    object-fit: contain;
    display: block;
  }
}

@media (prefers-reduced-motion: reduce) {
  .partner-section__marquee-track {
    animation: none;
  }
}

@keyframes partner-marquee-scroll {
  from { transform: translateX(0); }
  to { transform: translateX(-50%); }
}

@media (max-width: $breakpoint-compact) {
  .partner-section {
    padding: 48px 0 40px;

    &__head {
      margin-bottom: 28px;
    }

    &__marquee-wrap {
      gap: 6px;
    }

    &__strip {
      max-height: 56px;
    }
  }
}

// 手机形态（≤767.98px）：标题区补容器留白（.partner-section__head 原先没有
// .container 的宽度约束，靠 section 自身 0 内边距贴边），并收紧标题字号。
@media (max-width: $breakpoint-mobile-max) {
  .partner-section {
    padding: 40px 0 32px;

    &__head {
      width: calc(100% - 24px);
      margin: 0 auto 20px;
    }

    &__title {
      font-size: 20px;
      line-height: 1.35;
    }

    &__desc {
      font-size: 13px;
      line-height: 1.7;
    }
  }
}
</style>
