<template>
  <section class="global-network">
    <div class="container global-network__inner">
      <div class="global-network__head">
        <p class="global-network__kicker">立足国内 · 连接业务</p>
        <h2 class="global-network__title">
          全球云计算资源<br />
          <span class="global-network__accent">BGP 链路</span>
        </h2>
        <p class="global-network__desc">
          多地资源与优质网络接入，贴近用户访问路径，优化业务体验。
        </p>
      </div>

      <div class="global-network__body">
        <div
          class="global-network__tabs"
          role="tablist"
          aria-label="资源区域"
          @keydown="onTabKeydown"
        >
          <button
            v-for="region in regions"
            :id="`region-tab-${region.key}`"
            :key="region.key"
            type="button"
            role="tab"
            class="global-network__tab"
            :class="{ 'is-active': region.key === activeRegionKey }"
            :aria-selected="region.key === activeRegionKey"
            :aria-controls="regionPanelId"
            :tabindex="isTabFocusable(region) ? 0 : -1"
            @click="activateRegion(region.key)"
          >
            {{ region.label }}
          </button>
        </div>

        <ol class="global-network__flow" aria-label="业务接入流程">
          <li class="global-network__flow-item">
            <span class="global-network__flow-icon"
              ><internet-filled-icon
            /></span>
            业务访问
          </li>
          <li class="global-network__flow-sep" aria-hidden="true">
            <chevron-right-icon />
          </li>
          <li class="global-network__flow-item">
            <span class="global-network__flow-icon"
              ><location-filled-icon
            /></span>
            区域接入
          </li>
          <li class="global-network__flow-sep" aria-hidden="true">
            <chevron-right-icon />
          </li>
          <li class="global-network__flow-item">
            <span class="global-network__flow-icon"
              ><cloud-filled-icon
            /></span>
            云上部署
          </li>
        </ol>

        <button
          type="button"
          class="global-network__cta"
          @click="router.push('/products')"
        >
          {{ activeRegion.cta }}
          <arrow-right-icon />
        </button>
      </div>

      <div
        :id="regionPanelId"
        class="global-network__panel"
        role="tabpanel"
        :aria-labelledby="activeTabElementId"
      >
        <div class="globe-panel">
          <div ref="globeStageRef" class="globe is-globe">
            <div class="globe__glow" aria-hidden="true"></div>
            <WorldGlobe3D
              v-if="globeMounted"
              :markers="mapMarkers"
              :focus="globeFocus"
              :aria-label="`3D 点阵地球：${activeRegion.label}`"
              @ready="globeReady = true"
              @fail="globeFailed = true"
            />
            <div
              v-if="globeMounted && !globeReady && !globeFailed"
              class="globe__loading"
              aria-hidden="true"
            >
              <span class="globe__spinner"></span>
            </div>
            <p v-if="globeFailed" class="globe__error" role="status">
              地球加载失败，请刷新重试
            </p>
          </div>
        </div>
      </div>
    </div>
  </section>
</template>

<script setup>
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import { useRouter } from "vue-router";
import {
  ArrowRightIcon,
  ChevronRightIcon,
  CloudFilledIcon,
  InternetFilledIcon,
  LocationFilledIcon,
} from "tdesign-icons-vue-next";
import WorldGlobe3D from "./WorldGlobe3D.vue";

const props = defineProps({
  rootGroups: {
    type: Array,
    default: () => [],
  },
});

const router = useRouter();
const regionPanelId = "global-network-region-panel";
const activeRegionKey = ref("");
// 本地 GLB + 原生 WebGL（约 800KB），滚到附近再挂载，避免首屏承担 3D 开销
const globeStageRef = ref(null);
const globeMounted = ref(false);
const globeReady = ref(false);
const globeFailed = ref(false);
let stageObserver = null;

const rawRegions = [
  {
    key: "cn",
    label: "中国大陆",
    lat: 34.5,
    lon: 109.5,
    cta: "选择国内云服务器",
  },
  {
    key: "us",
    label: "美国",
    lat: 39,
    lon: -98,
    cta: "选择美国云服务器",
  },
  {
    key: "hk",
    label: "香港",
    lat: 22.3,
    lon: 114.2,
    cta: "选择香港云服务器",
  },
];

const regions = Object.freeze(rawRegions.map((region) => Object.freeze(region)));

const DEFAULT_REGION = Object.freeze({
  key: "",
  label: "全球节点",
  cta: "选择云服务器",
});

// 地区坐标按在售地区名映射（非实时地理编码）；后端目录增减地区时标点跟着变
const REGION_COORDINATES = Object.freeze({
  襄阳: { lat: 32.009, lon: 112.122, area: "cn" },
  内蒙古电信: { lat: 40.8426, lon: 111.7492, area: "cn" },
  西安高防: { lat: 34.3416, lon: 108.9398, area: "cn" },
  十堰高宽: { lat: 32.6292, lon: 110.798, area: "cn" },
  美国: { lat: 37.0902, lon: -95.7129, area: "us" },
  香港: { lat: 22.3193, lon: 114.1694, area: "hk" },
});
const FALLBACK_REGION_NAMES = Object.freeze(Object.keys(REGION_COORDINATES));

const activeRegion = computed(
  () =>
    regions.find((region) => region.key === activeRegionKey.value) ||
    DEFAULT_REGION,
);
// 初始「全球节点」不在 tab 列表里，若不兜底则三个 tab 全是 tabindex="-1"，
// 键盘用户用 Tab 永远进不了 tablist（WCAG 2.1.1）；无选中时让首个 tab 承担入口。
const isTabFocusable = (region) =>
  activeRegionKey.value
    ? region.key === activeRegionKey.value
    : region.key === regions[0]?.key;
// 无选中时 tabpanel 仍需要一个可读名称，指向首个 tab（而不是留空 aria-labelledby）
const activeTabElementId = computed(() =>
  activeRegionKey.value
    ? `region-tab-${activeRegionKey.value}`
    : regions[0]
      ? `region-tab-${regions[0].key}`
      : undefined,
);

const markerCatalog = computed(() => {
  const names = props.rootGroups
    .map((group) => String(group?.name || "").trim())
    .filter((name) => REGION_COORDINATES[name]);
  const source = names.length ? [...new Set(names)] : FALLBACK_REGION_NAMES;
  return source.map((name) => ({ name, ...REGION_COORDINATES[name] }));
});

const mapMarkers = computed(() =>
  activeRegionKey.value
    ? markerCatalog.value.filter(
        (marker) => marker.area === activeRegionKey.value,
      )
    : markerCatalog.value,
);
const globeFocus = computed(() =>
  activeRegionKey.value
    ? { lat: activeRegion.value.lat, lon: activeRegion.value.lon }
    : null,
);

function activateRegion(key) {
  if (key === activeRegionKey.value) {
    activeRegionKey.value = "";
    return;
  }
  activeRegionKey.value = key;
  document
    .getElementById(`region-tab-${key}`)
    ?.focus({ preventScroll: true });
}

function onTabKeydown(event) {
  const keys = ["ArrowLeft", "ArrowRight", "Home", "End"];
  if (!keys.includes(event.key)) return;
  event.preventDefault();

  const currentIndex = regions.findIndex(
    (item) => item.key === activeRegionKey.value,
  );
  const activeIndex = currentIndex >= 0 ? currentIndex : 0;
  let nextIndex;

  if (event.key === "Home") {
    nextIndex = 0;
  } else if (event.key === "End") {
    nextIndex = regions.length - 1;
  } else if (event.key === "ArrowRight") {
    nextIndex = (activeIndex + 1) % regions.length;
  } else {
    nextIndex = (activeIndex - 1 + regions.length) % regions.length;
  }

  const next = regions[nextIndex];
  if (next) activateRegion(next.key);
}

onMounted(() => {
  if (typeof IntersectionObserver !== "function" || !globeStageRef.value) {
    globeMounted.value = true;
    return;
  }
  stageObserver = new IntersectionObserver(
    (entries) => {
      if (!entries[0]?.isIntersecting) return;
      globeMounted.value = true;
      stageObserver?.disconnect();
      stageObserver = null;
    },
    { rootMargin: "240px" },
  );
  stageObserver.observe(globeStageRef.value);
});

onBeforeUnmount(() => {
  stageObserver?.disconnect();
  stageObserver = null;
});
</script>

<style scoped lang="scss">
@use "@/assets/styles/variables" as *;

.container {
  @include site-container;
}

.global-network {
  position: relative;
  overflow: hidden;
  padding: 72px 0;
  border-top: 0;
  background: $bg-color-card;
}

.global-network__inner {
  display: grid;
  grid-template-columns: minmax(0, 0.9fr) minmax(0, 1.1fr);
  grid-template-rows: auto auto;
  grid-template-areas:
    "head panel"
    "body panel";
  column-gap: 48px;
  align-items: start;
}

.global-network__head {
  grid-area: head;
  min-width: 0;
}

.global-network__body {
  grid-area: body;
  min-width: 0;
}

.global-network__kicker {
  margin: 0 0 14px;
  color: $color-primary;
  font-size: 13px;
  font-weight: 600;
  letter-spacing: 0.08em;
}

.global-network__title {
  margin: 0;
  color: $text-color-heading;
  font-size: clamp(26px, 2.4vw, 30px);
  font-weight: 700;
  line-height: 1.28;
  letter-spacing: -0.02em;
}

.global-network__accent {
  color: $color-primary;
}

.global-network__desc {
  max-width: 460px;
  margin: 18px 0 0;
  color: $text-color-secondary;
  font-size: 14px;
  line-height: 1.85;
}

.global-network__tabs {
  display: flex;
  gap: 0 30px;
  margin-top: 28px;
  border-bottom: 1px solid rgba(15, 23, 42, 0.08);
}

.global-network__tab {
  position: relative;
  padding: 8px 2px 14px;
  border: none;
  background: transparent;
  color: $text-color-secondary;
  font-size: 15px;
  font-weight: 500;
  cursor: pointer;
  transition: color 0.22s cubic-bezier(0.22, 1, 0.36, 1);

  &::after {
    content: "";
    position: absolute;
    left: 50%;
    bottom: -1px;
    width: 0;
    height: 2px;
    background: $color-primary;
    transform: translateX(-50%);
    transition: width 0.28s cubic-bezier(0.22, 1, 0.36, 1);
  }

  &:hover {
    color: $color-primary;
  }

  &.is-active {
    color: $color-primary;
    font-weight: 600;

    &::after {
      width: 100%;
    }
  }
}

.global-network__flow {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  margin: 22px 0 0;
  padding: 0;
  list-style: none;
}

.global-network__flow-item {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  color: $text-color-primary;
  font-size: 13px;
  font-weight: 500;
}

.global-network__flow-icon {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  color: $color-primary;
  font-size: 18px;
}

.global-network__flow-sep {
  display: inline-flex;
  color: $text-color-disabled;
  font-size: 12px;
}

.global-network__cta {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  min-height: 44px;
  margin-top: 28px;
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
    transform 0.22s cubic-bezier(0.22, 1, 0.36, 1),
    box-shadow 0.22s cubic-bezier(0.22, 1, 0.36, 1);

  &:hover {
    background: $color-primary-hover;
    box-shadow: 0 16px 30px $color-primary-a30;
    transform: translateY(-2px);
  }

  &:active {
    transform: translateY(0);
  }

  .t-icon {
    font-size: 14px;
  }
}

.global-network__panel {
  grid-area: panel;
  align-self: center;
  min-width: 0;
}

.globe-panel {
  position: relative;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 12px;
  width: min(100%, 600px);
  padding: 0 0 8px;
}

.globe__error {
  position: absolute;
  inset: 0;
  z-index: 2;
  display: flex;
  align-items: center;
  justify-content: center;
  margin: 0;
  color: $text-color-secondary;
  font-size: 13px;
}

.globe {
  position: relative;
  width: min(100%, 520px);
  aspect-ratio: 1;
  overflow: hidden;
}

.globe__glow {
  position: absolute;
  inset: 6%;
  border-radius: 50%;
  background: radial-gradient(
    circle,
    rgba(22, 93, 255, 0.16),
    rgba(22, 93, 255, 0.05) 55%,
    transparent 72%
  );
  filter: blur(22px);
}

.globe::before {
  content: "";
  position: absolute;
  inset: 5%;
  z-index: 2;
  border-radius: 50%;
  background:
    radial-gradient(
      circle at 32% 24%,
      rgba(255, 255, 255, 0.75) 0%,
      rgba(255, 255, 255, 0.18) 34%,
      transparent 46%
    ),
    radial-gradient(
      circle at 70% 80%,
      rgba(22, 93, 255, 0.16) 0%,
      transparent 58%
    );
  mix-blend-mode: soft-light;
  opacity: 0;
  transition: opacity 0.9s ease;
  pointer-events: none;
}

.globe.is-globe::before {
  opacity: 1;
}

.globe::after {
  content: "";
  position: absolute;
  right: 20%;
  bottom: 1%;
  left: 20%;
  height: 6%;
  z-index: 0;
  border-radius: 50%;
  background: radial-gradient(
    ellipse,
    rgba(15, 23, 42, 0.18),
    transparent 70%
  );
  filter: blur(9px);
  opacity: 0;
  transition: opacity 0.9s ease;
  pointer-events: none;
}

.globe.is-globe::after {
  opacity: 1;
}

.globe__loading {
  position: absolute;
  inset: 0;
  z-index: 2;
  display: flex;
  align-items: center;
  justify-content: center;
  pointer-events: none;
}

.globe__spinner {
  width: 28px;
  height: 28px;
  border: 2px solid rgba(22, 93, 255, 0.18);
  border-top-color: $color-primary;
  border-radius: 50%;
  animation: globe-spin 0.9s linear infinite;
}

@keyframes globe-spin {
  to {
    transform: rotate(360deg);
  }
}

@media (max-width: $breakpoint-wide) {
  .global-network__inner {
    grid-template-columns: minmax(0, 1fr);
    grid-template-rows: auto;
    grid-template-areas:
      "head"
      "body"
      "panel";
    row-gap: 8px;
  }

  .global-network__panel {
    justify-self: center;
    align-self: start;
    width: 100%;
    margin-top: 24px;
  }

  .globe-panel {
    width: min(100%, 560px);
  }

  .globe {
    width: min(100%, 460px);
  }
}

@media (max-width: $breakpoint-compact) {
  .global-network {
    padding: 56px 0 52px;
  }

  .global-network__title {
    font-size: 26px;
  }

  .global-network__tabs {
    gap: 0 22px;
    overflow-x: auto;
    scrollbar-width: none;

    &::-webkit-scrollbar {
      display: none;
    }
  }

  .global-network__tab {
    flex: 0 0 auto;
    white-space: nowrap;
  }

  .globe-panel {
    gap: 10px;
    padding: 0 0 4px;
  }
}

@media (max-width: $breakpoint-mobile-max) {
  .container {
    width: calc(100% - 24px);
  }

  .global-network {
    padding: 44px 0 40px;
  }

  // 手机端：文字在上、地球在下作为主体
  .global-network__inner {
    grid-template-columns: minmax(0, 1fr);
    grid-template-rows: auto;
    grid-template-areas:
      "head"
      "panel"
      "body";
    row-gap: 12px;
    align-items: start;
  }

  .global-network__panel {
    justify-self: center;
    align-self: start;
    width: min(100%, 260px);
    margin-top: 0;
  }

  .globe-panel {
    width: 100%;
    padding: 0;
  }

  .globe {
    width: 100%;
  }

  .global-network__head {
    text-align: center;
  }

  .global-network__desc {
    max-width: 320px;
    margin: 12px auto 0;
  }

  .global-network__tabs {
    justify-content: center;
    margin-top: 24px;
  }

  .global-network__flow {
    justify-content: center;
    margin-top: 18px;
  }

  .global-network__title {
    font-size: 24px;
  }

  .global-network__desc {
    font-size: 13px;
    line-height: 1.75;
  }

  .global-network__tabs {
    margin-top: 20px;
  }

  .global-network__tab {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    min-width: 44px;
    min-height: 44px;
    padding: 0 2px;
    font-size: 14px;
  }

  .global-network__flow {
    gap: 6px;
  }

  .global-network__cta {
    width: 100%;
    justify-content: center;
  }
}

@media (max-width: 360px) {
  .global-network__panel {
    width: min(100%, 250px);
  }
}
</style>
