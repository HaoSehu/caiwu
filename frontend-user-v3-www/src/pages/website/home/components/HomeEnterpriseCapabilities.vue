<template>
  <section class="capabilities">
    <div class="container">
      <header class="capabilities__head">
        <div class="capabilities__head-copy">
          <p class="capabilities__kicker">企业产品与服务</p>
          <h2 class="capabilities__title">
            提供企业一站式产品与服务<br />
            <span class="capabilities__accent">云上服务能力</span>
          </h2>
          <p class="capabilities__desc">
            覆盖资源开通、业务部署、运维响应与安全保障，帮助企业把云资源使用流程串联起来。
          </p>
          <router-link to="/products" class="capabilities__more">
            探索全部产品
            <arrow-right-icon />
          </router-link>
        </div>
      </header>

      <div class="capabilities__grid">
        <article
          v-for="item in capabilities"
          :key="item.index"
          class="capability-card"
        >
          <span class="capability-card__index">{{ item.index }}</span>
          <h3 class="capability-card__title">{{ item.title }}</h3>
          <p class="capability-card__en">{{ item.en }}</p>
          <img
            class="capability-card__icon"
            :src="item.icon"
            alt=""
            width="84"
            height="84"
            loading="lazy"
            decoding="async"
          />
        </article>
      </div>

      <div class="capabilities__panel">
        <div class="capabilities__panel-copy">
          <h3 class="capabilities__panel-title">让业务，从容生长</h3>
          <p class="capabilities__panel-desc">
            从企业官网到业务系统，用适合当前规模的云资源起步，为应用部署和后续扩展留足空间。
          </p>
          <ul class="capabilities__points">
            <li v-for="point in growPoints" :key="point">
              <span class="capabilities__point-icon"><check-icon /></span>
              {{ point }}
            </li>
          </ul>
          <button
            type="button"
            class="capabilities__cta"
            @click="router.push('/products')"
          >
            选购国内云服务器
            <arrow-right-icon />
          </button>
        </div>

        <div class="capabilities__tiles">
          <router-link
            v-for="tile in relatedTiles"
            :key="tile.title"
            to="/products"
            class="capability-tile"
          >
            <img
              class="capability-tile__icon"
              :src="tile.icon"
              alt=""
              width="44"
              height="44"
              loading="lazy"
              decoding="async"
            />
            <span class="capability-tile__text">
              <strong>{{ tile.title }}</strong>
              <span>{{ tile.desc }}</span>
            </span>
          </router-link>
        </div>
      </div>
    </div>
  </section>
</template>

<script setup>
import { useRouter } from "vue-router";
import { ArrowRightIcon, CheckIcon } from "tdesign-icons-vue-next";

const router = useRouter();

const capabilities = Object.freeze([
  {
    index: "01",
    title: "弹性计算",
    en: "ELASTIC COMPUTE",
    icon: "/img/illustrations/products/cloud-server.webp",
  },
  {
    index: "02",
    title: "全球部署",
    en: "GLOBAL DEPLOYMENT",
    icon: "/img/illustrations/products/cdn.webp",
  },
  {
    index: "03",
    title: "独享资源",
    en: "DEDICATED RESOURCES",
    icon: "/img/illustrations/products/physical-machine.webp",
  },
  {
    index: "04",
    title: "服务保障",
    en: "SERVICE & SECURITY",
    icon: "/img/illustrations/solutions/security.webp",
  },
]);

const growPoints = Object.freeze([
  "按业务选择 CPU、内存与存储规格",
  "国内节点，承载网站与应用访问",
  "从资源开通到部署，统一服务入口",
]);

const relatedTiles = Object.freeze([
  {
    title: "国内 · 轻量",
    desc: "标准业务主机，适合官网与轻量应用",
    icon: "/img/illustrations/products/cloud-server.webp",
  },
  {
    title: "按需选择",
    desc: "从轻量应用到企业业务",
    icon: "/img/illustrations/products/web-hosting.webp",
  },
  {
    title: "灵活部署",
    desc: "国内、香港及海外资源",
    icon: "/img/illustrations/products/cdn.webp",
  },
  {
    title: "稳定承载",
    desc: "云服务器与独享硬件",
    icon: "/img/illustrations/products/physical-machine.webp",
  },
]);
</script>

<style scoped lang="scss">
@use "@/assets/styles/variables" as *;

.container {
  @include site-container;
}

.capabilities {
  padding: 72px 0;
  background: $bg-color-card;
}

.capabilities__head {
  display: block;
  text-align: center;
}

.capabilities__head-copy {
  max-width: 760px;
  margin: 0 auto;
}

.capabilities__kicker {
  margin: 0 0 12px;
  color: $color-primary;
  font-size: 13px;
  font-weight: 600;
  letter-spacing: 0.08em;
}

.capabilities__title {
  margin: 0;
  color: $text-color-heading;
  font-size: clamp(26px, 2.4vw, 30px);
  font-weight: 700;
  line-height: 1.28;
  letter-spacing: -0.02em;
}

.capabilities__accent {
  color: $color-primary;
}

.capabilities__desc {
  max-width: 640px;
  margin: 12px auto 0;
  color: $text-color-secondary;
  font-size: 14px;
  line-height: 1.85;
}

.capabilities__more {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 6px;
  min-height: 44px;
  margin-top: 8px;
  padding: 0 4px;
  color: $color-primary;
  font-size: 14px;
  font-weight: 600;
  text-decoration: none;
  transition: color 0.22s cubic-bezier(0.22, 1, 0.36, 1);

  &:hover {
    color: $color-primary-hover;
  }

  .t-icon {
    font-size: 14px;
  }
}

.capabilities__grid {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  // 卡片之间只留间距，不画分隔线
  gap: 24px;
  margin-top: 40px;
}

.capability-card {
  position: relative;
  min-height: 170px;
  padding: 22px;
  border: 0;
  border-radius: 0;
  background: $bg-color-card;
  overflow: hidden;
  transition:
    box-shadow 0.24s cubic-bezier(0.22, 1, 0.36, 1),
    transform 0.24s cubic-bezier(0.22, 1, 0.36, 1);

  &:hover {
    box-shadow: 0 18px 36px $color-primary-a12;
    transform: translateY(-4px);

    .capability-card__icon {
      transform: scale(1.08) rotate(-2deg);
    }
  }
}

.capability-card__index {
  display: block;
  color: $color-primary;
  font-size: 20px;
  font-weight: 700;
  line-height: 1;
  letter-spacing: -0.02em;
}

.capability-card__title {
  position: relative;
  z-index: 1;
  margin: 20px 0 4px;
  color: $text-color-heading;
  font-size: 17px;
  font-weight: 600;
  line-height: 1.4;
}

.capability-card__en {
  position: relative;
  z-index: 1;
  margin: 0;
  color: $text-color-placeholder;
  font-size: 11px;
  font-weight: 500;
  letter-spacing: 0.08em;
  line-height: 1.5;
}

.capability-card__icon {
  position: absolute;
  right: 10px;
  bottom: 6px;
  width: 84px;
  height: 84px;
  object-fit: contain;
  opacity: 0.92;
  transition: transform 0.28s cubic-bezier(0.22, 1, 0.36, 1);
}

.capabilities__panel {
  display: grid;
  grid-template-columns: minmax(0, 1fr) minmax(0, 1.05fr);
  gap: 44px;
  margin-top: 24px;
  padding: 32px;
  border: 0;
  border-radius: 0;
  background: transparent;
}

.capabilities__panel-title {
  margin: 0;
  color: $text-color-heading;
  font-size: clamp(24px, 2.4vw, 30px);
  font-weight: 700;
  line-height: 1.3;
  letter-spacing: -0.01em;
}

.capabilities__panel-desc {
  max-width: 480px;
  margin: 14px 0 0;
  color: $text-color-secondary;
  font-size: 14px;
  line-height: 1.85;
}

.capabilities__points {
  display: flex;
  flex-direction: column;
  gap: 10px;
  margin: 22px 0 0;
  padding: 0;
  list-style: none;
}

.capabilities__points li {
  display: flex;
  align-items: center;
  gap: 10px;
  color: $text-color-primary;
  font-size: 13px;
  line-height: 1.6;
}

.capabilities__point-icon {
  display: inline-flex;
  flex: 0 0 auto;
  align-items: center;
  justify-content: center;
  width: 20px;
  height: 20px;
  border-radius: 50%;
  background: rgba(22, 93, 255, 0.12);
  color: $color-primary;
  font-size: 12px;
}

.capabilities__cta {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  min-height: 44px;
  margin-top: 26px;
  padding: 0 24px;
  border: none;
  border-radius: 8px;
  background: $color-primary;
  color: $text-color-inverse;
  font-size: 14px;
  font-weight: 600;
  cursor: pointer;
  box-shadow: 0 12px 24px $color-primary-a24;
  transition:
    background 0.22s cubic-bezier(0.22, 1, 0.36, 1),
    transform 0.22s cubic-bezier(0.22, 1, 0.36, 1);

  &:hover {
    background: $color-primary-hover;
    transform: translateY(-2px);
  }
}

.capabilities__tiles {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 12px;
  align-content: center;
}

.capability-tile {
  display: flex;
  align-items: center;
  gap: 12px;
  min-width: 0;
  padding: 14px;
  border: 0;
  border-radius: 0;
  background: transparent;
  text-decoration: none;
  transition:
    box-shadow 0.22s cubic-bezier(0.22, 1, 0.36, 1),
    transform 0.22s cubic-bezier(0.22, 1, 0.36, 1);

  &:hover {
    box-shadow: 0 12px 24px $color-primary-a10;
    transform: translateY(-2px);
  }
}

.capability-tile__icon {
  flex: 0 0 auto;
  width: 44px;
  height: 44px;
  object-fit: contain;
}

.capability-tile__text {
  display: flex;
  flex-direction: column;
  gap: 3px;
  min-width: 0;

  strong {
    color: $text-color-heading;
    font-size: 14px;
    font-weight: 600;
    line-height: 1.35;
  }

  span {
    color: $text-color-secondary;
    font-size: 12px;
    line-height: 1.5;
  }
}

@media (max-width: $breakpoint-wide) {
  .capabilities__grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 20px;
  }

  .capabilities__panel {
    grid-template-columns: minmax(0, 1fr);
    gap: 28px;
  }
}

@media (max-width: $breakpoint-compact) {
  .capabilities {
    padding: 56px 0 52px;
  }

  .capabilities__title {
    font-size: 24px;
  }

  .capabilities__panel {
    padding: 26px;
  }
}

@media (max-width: $breakpoint-mobile-max) {
  .container {
    width: calc(100% - 24px);
  }

  .capabilities {
    padding: 44px 0 40px;
  }

  .capabilities__head-copy {
    max-width: none;
  }

  .capabilities__title {
    font-size: 22px;
  }

  .capabilities__desc {
    margin-top: 12px;
    font-size: 13px;
    line-height: 1.75;
  }

  .capabilities__grid {
    gap: 12px;
    margin-top: 24px;
  }

  .capability-card {
    min-height: 150px;
    padding: 18px 16px;
    border-radius: 12px;
  }

  .capability-card__index {
    font-size: 22px;
  }

  .capability-card__title {
    margin-top: 20px;
    font-size: 16px;
  }

  .capability-card__en {
    font-size: 10px;
    letter-spacing: 0.04em;
  }

  // 手机上卡片变窄，插图放在右上角，避免压住下方的英文标签
  .capability-card__icon {
    top: 14px;
    right: 8px;
    bottom: auto;
    width: 56px;
    height: 56px;
  }

  .capabilities__panel {
    margin-top: 16px;
    padding: 20px 18px;
    border-radius: 14px;
  }

  .capabilities__panel-title {
    font-size: 22px;
  }

  .capabilities__cta {
    width: 100%;
    justify-content: center;
  }

  .capabilities__tiles {
    grid-template-columns: minmax(0, 1fr);
    gap: 8px;
  }
}
</style>
