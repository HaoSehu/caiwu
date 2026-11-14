<template>
  <section class="solution-section">
    <div class="container solution-section__head">
      <h2 class="solution-section__title">为千行百业提供全面的解决方案</h2>
      <p class="solution-section__desc">
        面向丰富的业务场景，提供覆盖行业与技术的解决方案。
      </p>
    </div>

    <div class="container solution-cards">
      <router-link
        v-for="(solution, index) in industrySolutions"
        :key="solution.key"
        :to="solution.productPath"
        class="solution-card"
        :class="{ 'is-featured': index === 0 }"
        :aria-label="`${solution.title}：${solution.description}`"
      >
        <picture class="solution-card__picture">
          <source
            media="(max-width: 767.98px)"
            :srcset="solution.imageSmall"
          />
          <img
            class="solution-card__image"
            :src="solution.image"
            :alt="solution.title"
            width="1600"
            height="900"
            loading="lazy"
            decoding="async"
          />
        </picture>
        <div class="solution-card__body">
          <span class="solution-card__label">{{ solution.label }}</span>
          <h3 class="solution-card__title">{{ solution.title }}</h3>
          <template v-if="index === 0">
            <p class="solution-card__desc">{{ solution.description }}</p>
            <ul class="solution-card__points">
              <li v-for="point in solution.points" :key="point">
                <span class="solution-card__point-icon"><check-icon /></span>
                {{ point }}
              </li>
            </ul>
          </template>
          <span class="solution-card__cta">
            查看方案
            <arrow-right-icon />
          </span>
        </div>
      </router-link>
    </div>
  </section>
</template>

<script setup>
import { ArrowRightIcon, CheckIcon } from "tdesign-icons-vue-next";
import { industrySolutions } from "@/data/homeSolutions";
</script>

<style scoped lang="scss">
@use "@/assets/styles/variables" as *;

.container {
  @include site-container;
}

.solution-section {
  position: relative;
  padding: 72px 0 0;
  background: $bg-color-card;
}

.solution-section__head {
  text-align: center;
  margin-bottom: 44px;
}

.solution-section__title {
  margin: 0;
  color: $text-color-heading;
  font-size: clamp(26px, 2.4vw, 30px);
  font-weight: 700;
  line-height: 1.28;
  letter-spacing: -0.01em;
}

.solution-section__desc {
  max-width: 640px;
  margin: 12px auto 0;
  color: $text-color-secondary;
  font-size: 14px;
  line-height: 1.8;
}

.solution-cards {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 16px;
  padding-bottom: 72px;
}

.solution-card {
  position: relative;
  display: block;
  min-height: 220px;
  border-radius: 0;
  overflow: hidden;
  text-decoration: none;
  isolation: isolate;
  box-shadow: none;

  &::after {
    content: "";
    position: absolute;
    inset: 0;
    z-index: 1;
    background: linear-gradient(
      180deg,
      rgba(4, 16, 40, 0.32) 0%,
      rgba(4, 16, 40, 0.6) 68%,
      rgba(4, 16, 40, 0.9) 100%
    );
  }

  &:hover {
    .solution-card__image {
      transform: scale(1.05);
    }

    .solution-card__cta {
      gap: 10px;
    }
  }
}

.solution-card__picture {
  position: absolute;
  inset: 0;
  display: block;
}

.solution-card__image {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
  object-fit: cover;
  filter: saturate(0.88) brightness(0.86);
  transition: transform 0.6s cubic-bezier(0.22, 1, 0.36, 1);
}

.solution-card__body {
  position: absolute;
  inset: 0;
  z-index: 2;
  display: flex;
  flex-direction: column;
  justify-content: flex-end;
  padding: 22px;
  color: $text-color-inverse;
}

.solution-card__label {
  color: rgba(255, 255, 255, 0.66);
  font-size: 12px;
  font-weight: 500;
  letter-spacing: 0.06em;
}

.solution-card__title {
  margin: 4px 0 0;
  color: $text-color-inverse;
  font-size: 20px;
  font-weight: 600;
  line-height: 1.35;
}

.solution-card__desc {
  max-width: 480px;
  margin: 14px 0 0;
  color: rgba(255, 255, 255, 0.78);
  font-size: 14px;
  line-height: 1.8;
}

.solution-card__points {
  display: grid;
  gap: 8px;
  margin: 18px 0 0;
  padding: 0;
  list-style: none;
}

.solution-card__points li {
  display: flex;
  align-items: center;
  gap: 8px;
  color: rgba(255, 255, 255, 0.84);
  font-size: 13px;
  line-height: 1.6;
}

.solution-card__point-icon {
  display: inline-flex;
  flex: 0 0 auto;
  align-items: center;
  justify-content: center;
  width: 18px;
  height: 18px;
  border-radius: 50%;
  background: rgba(255, 255, 255, 0.16);
  color: #cfe0ff;
  font-size: 11px;
}

.solution-card__cta {
  display: inline-flex;
  align-items: center;
  align-self: flex-start;
  gap: 6px;
  margin-top: 14px;
  color: $text-color-inverse;
  font-size: 13px;
  font-weight: 600;
  transition: gap 0.24s cubic-bezier(0.22, 1, 0.36, 1);
}

.solution-card__cta .t-icon {
  font-size: 13px;
}

// 首个方案作为主推卡：横向铺满，文案固定在左侧，右侧保留完整图像主体
.solution-card.is-featured {
  grid-column: 1 / -1;
  min-height: 360px;

  &::after {
    background: linear-gradient(
      90deg,
      rgba(4, 16, 40, 0.94) 0%,
      rgba(4, 16, 40, 0.72) 48%,
      rgba(4, 16, 40, 0.18) 100%
    );
  }
}

.solution-card.is-featured .solution-card__body {
  justify-content: center;
  width: min(560px, 100%);
  padding: 40px;
}

.solution-card.is-featured .solution-card__title {
  font-size: clamp(24px, 2.6vw, 32px);
}

@media (max-width: $breakpoint-wide) {
  .solution-cards {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}

@media (max-width: $breakpoint-nav) {
  .solution-section {
    padding-top: 56px;
  }

  .solution-section__head {
    margin-bottom: 28px;
  }

  .solution-cards {
    padding-bottom: 48px;
  }

  .solution-card.is-featured {
    min-height: 320px;
  }

  .solution-card.is-featured .solution-card__body {
    padding: 28px;
  }
}

@media (max-width: $breakpoint-compact) {
  .solution-section {
    padding-top: 44px;
  }

  .solution-section__title {
    font-size: 20px;
  }

  .solution-section__desc {
    font-size: 13px;
  }

  .solution-card {
    min-height: 200px;
  }

  .solution-card.is-featured {
    min-height: 0;
  }

  .solution-card.is-featured .solution-card__body {
    position: relative;
    inset: auto;
    width: 100%;
  }

  .solution-card.is-featured .solution-card__title {
    font-size: 22px;
  }
}

// 手机形态（≤767.98px）：改为单列图片卡片流，每张卡完整展示背景图与方案名
@media (max-width: $breakpoint-mobile-max) {
  .container {
    width: calc(100% - 24px);
  }

  .solution-section {
    padding: 40px 0 0;
  }

  .solution-section__head {
    margin-bottom: 20px;
  }

  .solution-section__title {
    font-size: 20px;
    line-height: 1.35;
  }

  .solution-section__desc {
    margin-top: 10px;
    font-size: 13px;
    line-height: 1.7;
  }

  .solution-cards {
    grid-template-columns: minmax(0, 1fr);
    gap: 12px;
    padding-bottom: 32px;
  }

  .solution-card {
    min-height: 180px;
    border-radius: 12px;
  }

  .solution-card.is-featured {
    min-height: 0;
  }

  .solution-card.is-featured .solution-card__body {
    width: 100%;
    padding: 22px;
  }

  .solution-card.is-featured .solution-card__title {
    font-size: 20px;
  }

  .solution-card__title {
    font-size: 18px;
  }
}
</style>
