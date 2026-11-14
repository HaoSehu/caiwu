<template>
  <section ref="heroSectionRef" class="hero-section">
    <div class="hero-visual">
      <div class="hero-bg" aria-hidden="true">
      <div class="hero-bg__cloud hero-bg__cloud--a"></div>
      <div class="hero-bg__cloud hero-bg__cloud--b"></div>
      <div class="hero-bg__cloud hero-bg__cloud--c"></div>

      <div class="hero-bg__video-wrap">
        <video
          v-if="heroVideoEnabled"
          ref="videoARef"
          class="hero-bg__video"
          :class="{
            'hero-bg__video--active': activeVideoSlot === 'a' && videoReady,
            'hero-bg__video--instant': instantVideoReveal,
          }"
          :src="videoSrcA"
          :poster="activePosterSrc"
          autoplay
          muted
          loop
          playsinline
          :preload="videoSrcA && activeVideoSlot === 'a' ? 'auto' : 'none'"
          @loadeddata="onVideoALoadedData"
          @canplay="onVideoACanPlay"
          @loadedmetadata="onVideoMetadata($event, 'a')"
          @playing="onVideoPlaying('a')"
          @pause="onVideoPaused('a')"
        ></video>
        <video
          v-if="heroVideoEnabled"
          ref="videoBRef"
          class="hero-bg__video"
          :class="{
            'hero-bg__video--active': activeVideoSlot === 'b' && videoReady,
            'hero-bg__video--instant': instantVideoReveal,
          }"
          :src="videoSrcB"
          :poster="activePosterSrc"
          autoplay
          muted
          loop
          playsinline
          :preload="videoSrcB && activeVideoSlot === 'b' ? 'auto' : 'none'"
          @loadeddata="onVideoBLoadedData"
          @canplay="onVideoBCanPlay"
          @loadedmetadata="onVideoMetadata($event, 'b')"
          @playing="onVideoPlaying('b')"
          @pause="onVideoPaused('b')"
        ></video>
        <div class="hero-bg__video-overlay"></div>
      </div>
    </div>

    <div
      class="container hero-stage hero-stage--no-rail"
      @touchstart="handleTouchStart"
      @touchend="handleTouchEnd"
    >
      <!-- 左侧入口列已移除，保留空占位维持原有栅格留白（不引入可聚焦/可读内容） -->
      <aside class="hero-rail" aria-hidden="true"></aside>

      <div
        class="hero-body"
        :class="{ 'hero-body--instant': instantBodyReveal }"
      >
        <div class="hero-body__copy" aria-live="polite" aria-atomic="true">
          <h1 :key="activeSlide.key" class="hero-title">
            {{ activeSlide.title }}
          </h1>
          <p :key="`hero-desc-${activeSlide.key}`" class="hero-desc">
            {{ activeSlide.desc }}
          </p>
        </div>
        <div class="hero-actions">
          <button
            type="button"
            class="hero-cta hero-cta--primary"
            @click="router.push(activeSlide.primaryPath)"
          >
            {{ activeSlide.primaryText }}
          </button>
          <button
            type="button"
            class="hero-cta hero-cta--secondary"
            @click="router.push(activeSlide.secondaryPath)"
          >
            {{ activeSlide.secondaryText }}
          </button>
        </div>
      </div>

      <!-- 去掉 tablist 后需有 role 承载 aria-label，group 只表达"一组控件"，不暗示 tab/tabpanel 关系 -->
      <div class="hero-dots" role="group" aria-label="轮播指示">
        <button
          v-for="(slide, index) in heroSlides"
          :key="`dot-${slide.key}`"
          type="button"
          class="hero-dots__item"
          :class="{ 'is-active': index === activeIndex }"
          :aria-label="`切换到 ${slide.railTitle}`"
          :aria-current="index === activeIndex ? 'true' : undefined"
          @click="activateSlide(index)"
        ></button>
      </div>

      <div class="hero-mobile-nav" role="group" aria-label="轮播控制">
        <div class="hero-mobile-nav__dots">
          <button
            v-for="(slide, index) in heroSlides"
            :key="`m-dot-${slide.key}`"
            type="button"
            class="hero-mobile-nav__dot"
            :class="{ 'is-active': index === activeIndex }"
            :aria-label="`切换到 ${slide.railTitle}`"
            :aria-current="index === activeIndex ? 'true' : undefined"
            @click="activateSlide(index)"
          ></button>
        </div>
      </div>
    </div>
    </div>

    <div class="container">
      <div class="hero-feature-strip">
        <template v-for="feature in heroFeatures" :key="feature.key">
          <!-- 有落地页时渲染为原生 button：键盘可聚焦，Enter/Space 直接跳转 -->
          <button
            v-if="feature.path"
            type="button"
            class="hero-feature hero-feature--link"
            @click="router.push(feature.path)"
          >
            <span class="hero-feature__kicker">{{ feature.kicker }}</span>
            <strong class="hero-feature__title">{{ feature.title }}</strong>
            <!-- button 内只允许 phrasing content，这里用 span 承载原 p 的样式，渲染等价 -->
            <span class="hero-feature__desc">{{ feature.desc }}</span>
          </button>
          <!-- 无落地页时保持纯展示的 article，不暴露可点击/可聚焦语义 -->
          <article v-else class="hero-feature">
            <span class="hero-feature__kicker">{{ feature.kicker }}</span>
            <strong class="hero-feature__title">{{ feature.title }}</strong>
            <p class="hero-feature__desc">{{ feature.desc }}</p>
          </article>
        </template>
      </div>
    </div>
  </section>
</template>

<script setup>
import {
  computed,
  nextTick,
  onBeforeUnmount,
  onMounted,
  ref,
  shallowRef,
  watch,
} from "vue";
import { useRouter } from "vue-router";
import { resolveApiAssetUrl } from "@/utils/apiAssetUrl";

const props = defineProps({
  hero: {
    type: Object,
    default: () => ({}),
  },
});

const router = useRouter();
const heroSectionRef = ref(null);
const apiBaseUrl = String(import.meta.env.VITE_API_BASE_URL || "");
const videoARef = ref(null);
const videoBRef = ref(null);
const videoReady = ref(false);
// 首次显示视频时跳过 0.8s 淡入，避免 LCP 首帧再叠加过渡延迟
const instantVideoReveal = ref(true);
// 首帧渲染禁用 hero 标题/描述的入场动画（LCP 文字立即绘制），首帧完成后恢复轮播切换淡入
const instantBodyReveal = ref(true);
const heroVideoEnabled = ref(false);
const activeVideoSlot = ref("a");
const videoSlotA = ref("");
const videoSlotB = ref("");
const videoDurations = new Map();
const activeIndex = ref(0);
const heroSlides = shallowRef(Object.freeze([]));
const heroFeatures = shallowRef(Object.freeze([]));

function resolvedVideoSrc(url) {
  return resolveApiAssetUrl(url, apiBaseUrl);
}

// 与管理端 HomeHeroService::defaultSlides() 保持一致，后端不可用时仍保留兜底
function freezeConfigList(list) {
  return Object.freeze(list.map((item) => Object.freeze({ ...item })));
}

function freezeNormalizedList(list, normalizer) {
  return Object.freeze(
    list.map((item, index) => Object.freeze(normalizer(item, index))),
  );
}

const DEFAULT_SLIDES = freezeConfigList([
  {
    key: "refresh",
    railTitle: "官网换新",
    title: "官网焕新 · 云上新体验",
    desc: "产品目录、购买支付、自动开通、账单结算与服务支持统一打通；首页即是控制台入口，让资源采购和后续管理始终在同一条链路里完成。",
    primaryText: "立即体验",
    primaryPath: "/products",
    secondaryText: "查看详情",
    secondaryPath: "/about",
    shape: "computer",
    video: "",
    ribbon: "",
    ribbonType: "new",
  },
  {
    key: "global",
    railTitle: "全球互联",
    title: "多地节点 · 全球低延迟互联",
    desc: "覆盖香港、美国与国内多地优质节点，三网 CN2 / BGP 线路优化回国；跨区域组网、跨境业务秒级响应，适合建站、代理、跨境电商与出海 SaaS。",
    primaryText: "选购节点",
    primaryPath: "/products",
    secondaryText: "查看线路",
    secondaryPath: "/help",
    shape: "connection",
    video: "",
    ribbon: "",
    ribbonType: "new",
  },
  {
    key: "security",
    railTitle: "安全防护",
    title: "企业级安全 · 稳定可靠交付",
    desc: "T3+ 数据中心 + BGP 多线接入 + 100G 抗 DDoS 防护；实名认证、权限分级与操作留痕保障账户安全，长期业务和合规场景稳定承载。",
    primaryText: "查看防护",
    primaryPath: "/products",
    secondaryText: "在线咨询",
    secondaryPath: "/help",
    shape: "security",
    video: "",
    ribbon: "",
    ribbonType: "new",
  },
  {
    key: "value",
    railTitle: "实惠专区",
    title: "低门槛套餐 · 直享实惠价",
    desc: "新客首单 2 核 2G 云服务器 39 元/年起，轻量云电脑按月订阅即开即用；优惠券、折扣券灵活叠加，配置随业务弹性升级，先用后付更省心。",
    primaryText: "立即抢购",
    primaryPath: "/products",
    secondaryText: "查看优惠",
    secondaryPath: "/products",
    shape: "value",
    video: "",
    ribbon: "",
    ribbonType: "warm",
  },
  {
    key: "support",
    railTitle: "企业客服",
    title: "企业客服 · 一对一专属服务",
    desc: "7×24 小时工单、官方QQ群与一对一商务对接，覆盖选型、部署、迁移、运维与结算；支持对公结算、批量采购、子账号协作与统一对账。",
    primaryText: "联系客服",
    primaryPath: "/help",
    secondaryText: "企业采购",
    secondaryPath: "/about",
    shape: "support",
    video: "",
    ribbon: "",
    ribbonType: "new",
  },
]);

const DEFAULT_FEATURES = freezeConfigList([
  {
    key: "dynamic",
    kicker: "产品动态",
    title: "香港 CN2 精品线路 上线",
    desc: "三网 CN2 GIA 优化回国，跨境业务低时延稳定承载。",
    path: "/products",
  },
  {
    key: "activity",
    kicker: "活动内容",
    title: "新客首单 39 元/年",
    desc: "2H2G 云服务器覆盖建站、代理、轻量业务全场景。",
    path: "/notices",
  },
  {
    key: "enterprise",
    kicker: "企业专区",
    title: "IDC 企业采购通道",
    desc: "统一账单、多子账号协作与对公结算能力同步上线。",
    path: "/about",
  },
  {
    key: "cloud-desktop",
    kicker: "轻量产品",
    title: "西安云电脑 即开即用",
    desc: "西安节点低延迟，支持远程办公、外包协作、教学实训。",
    path: "/products",
  },
  {
    key: "new",
    kicker: "新开产品",
    title: "十堰高防独立服务器",
    desc: "100G 抗 DDoS + BGP 多线，面向长期稳定业务承载。",
    path: "/products",
  },
]);

const ALLOWED_SHAPES = new Set([
  "computer",
  "connection",
  "security",
  "value",
  "support",
]);
const ALLOWED_RIBBON_TYPES = new Set(["hot", "warm", "new"]);

function pickString(value, fallback = "") {
  if (value === undefined || value === null) return fallback;
  const text = String(value);
  return text.trim() === "" ? fallback : text;
}

function normalizeSlide(raw, index = 0) {
  const source = raw && typeof raw === "object" ? raw : {};
  const shape = pickString(source.shape, "computer");
  const ribbonType = pickString(source.ribbon_type ?? source.ribbonType, "new");

  return {
    key: pickString(source.key, `slide-${index}`),
    railTitle: pickString(source.rail_title ?? source.railTitle, "未命名"),
    title: pickString(source.title, ""),
    desc: pickString(source.desc, ""),
    primaryText: pickString(
      source.primary_text ?? source.primaryText,
      "了解更多",
    ),
    primaryPath: pickString(
      source.primary_path ?? source.primaryPath,
      "/products",
    ),
    secondaryText: pickString(
      source.secondary_text ?? source.secondaryText,
      "查看详情",
    ),
    secondaryPath: pickString(
      source.secondary_path ?? source.secondaryPath,
      "/about",
    ),
    shape: ALLOWED_SHAPES.has(shape) ? shape : "computer",
    video: pickString(source.video, ""),
    // 视频首帧静态封面：管理端可配置，前端据此为 <video> 补 poster，
    // 使 LCP 锚定在快速绘制的占位图上，而非等视频下载+解码。
    poster: pickString(
      source.video_poster ?? source.videoPoster ?? source.poster,
      "",
    ),
    ribbon: pickString(source.ribbon, ""),
    ribbonType: ALLOWED_RIBBON_TYPES.has(ribbonType) ? ribbonType : "new",
  };
}

function normalizeFeature(raw, index = 0) {
  const source = raw && typeof raw === "object" ? raw : {};
  return {
    key: pickString(source.key, `feature-${index}`),
    kicker: pickString(source.kicker, ""),
    title: pickString(source.title, ""),
    desc: pickString(source.desc, ""),
    path: pickString(source.path, ""),
  };
}

const EMPTY_SLIDES = Object.freeze([]);
const EMPTY_FEATURES = Object.freeze([]);
const EMPTY_HERO = Object.freeze({
  slides: EMPTY_SLIDES,
  features: EMPTY_FEATURES,
});

const hero = computed(() =>
  props.hero && typeof props.hero === "object" ? props.hero : EMPTY_HERO,
);

function hasHeroField(data, key) {
  return Boolean(
    data &&
    typeof data === "object" &&
    Object.prototype.hasOwnProperty.call(data, key),
  );
}

function normalizeHeroSlides(data) {
  const slides = Array.isArray(data?.slides) ? data.slides : [];
  if (hasHeroField(data, "slides")) {
    return freezeNormalizedList(slides, normalizeSlide);
  }

  return freezeNormalizedList(DEFAULT_SLIDES, normalizeSlide);
}

function normalizeHeroFeatures(data) {
  const features = Array.isArray(data?.features) ? data.features : [];
  if (hasHeroField(data, "features")) {
    return freezeNormalizedList(features, normalizeFeature);
  }

  return freezeNormalizedList(DEFAULT_FEATURES, normalizeFeature);
}

// hero 是 computed，父组件传入新 hero 对象时引用即变化，无需 deep 遍历
watch(
  hero,
  (value) => {
    const nextSlides = normalizeHeroSlides(value);
    const nextFeatures = normalizeHeroFeatures(value);

    heroSlides.value = nextSlides;
    heroFeatures.value = nextFeatures;

    if (activeIndex.value >= nextSlides.length) {
      activeIndex.value = 0;
    }
  },
  { immediate: true },
);

const activeSlide = computed(
  () =>
    heroSlides.value[activeIndex.value] ||
    heroSlides.value[0] ||
    DEFAULT_SLIDES[0],
);

// 当前 slide 的视频首帧封面：为空时不设 poster，由 video 默认行为兜底
const activePoster = computed(() => String(activeSlide.value?.poster || ""));
const activePosterSrc = computed(() => resolvedVideoSrc(activePoster.value));
const videoSrcA = computed(() => resolvedVideoSrc(videoSlotA.value));
const videoSrcB = computed(() => resolvedVideoSrc(videoSlotB.value));

const MIN_ROTATION_INTERVAL = 6000;
const MAX_ROTATION_INTERVAL = 15000;
// 系统级「减弱动态效果」下自动轮播不启动，避免弱动效用户被 6~15s 强制换页
const reducedMotionQuery =
  typeof window !== "undefined" && typeof window.matchMedia === "function"
    ? window.matchMedia("(prefers-reduced-motion: reduce)")
    : null;
const prefersReducedMotion = ref(Boolean(reducedMotionQuery?.matches));

function syncReducedMotion(event) {
  prefersReducedMotion.value = Boolean(event.matches);
  // 系统偏好中途变化后重新评估当前是否应继续自动切换
  if (prefersReducedMotion.value) {
    stopRotation();
  } else {
    startRotation();
  }
}

if (reducedMotionQuery) {
  if (typeof reducedMotionQuery.addEventListener === "function") {
    reducedMotionQuery.addEventListener("change", syncReducedMotion);
  } else if (typeof reducedMotionQuery.addListener === "function") {
    // 旧 Safari 只实现 addListener
    reducedMotionQuery.addListener(syncReducedMotion);
  }
}
const PLAYBACK_RETRY_DELAY = 400;
const MAX_PLAYBACK_RETRIES = 3;
const HERO_VIDEO_IDLE_TIMEOUT = 1200;
// 慢首包时 load() 会中止在途请求重启下载，节流避免多次中止-重拉循环
const FORCED_LOAD_THROTTLE_MS = 1500;
const SLOW_CONNECTION_TYPES = new Set(["slow-2g", "2g"]);
const SWIPE_THRESHOLD = 50;
let rotationTimer = null;
let heroVisibilityObserver = null;
// 离屏时禁止视频自动恢复播放，避免首屏视频滚出视口后继续解码耗 CPU；
// 有 IntersectionObserver 时先按离屏处理，由观察回调立即校准真实可见性
let heroInView = typeof IntersectionObserver !== "function";
let playbackRetryTimer = null;
let videoEnableTimer = null;
let videoEnableIdleId = null;
let playbackRetryCount = 0;
let lastForcedLoadAt = 0;
let isUnmounting = false;
let touchStartX = 0;

function getNavigatorConnection() {
  if (typeof navigator === "undefined") return null;
  return (
    navigator.connection ||
    navigator.mozConnection ||
    navigator.webkitConnection ||
    null
  );
}

function clearVideoSlots() {
  videoSlotA.value = "";
  videoSlotB.value = "";
  activeVideoSlot.value = "a";
  videoReady.value = false;
}

function shouldEnableHeroVideo() {
  if (typeof window === "undefined") return false;
  // 移动端同样播放背景视频；仅对省流量与减弱动效场景禁用
  if (window.matchMedia?.("(prefers-reduced-motion: reduce)").matches) {
    return false;
  }

  const connection = getNavigatorConnection();
  if (connection?.saveData) {
    return false;
  }

  return !SLOW_CONNECTION_TYPES.has(connection?.effectiveType);
}

function clearVideoEnableSchedule() {
  if (videoEnableTimer) {
    window.clearTimeout(videoEnableTimer);
    videoEnableTimer = null;
  }

  if (
    videoEnableIdleId !== null &&
    typeof window !== "undefined" &&
    typeof window.cancelIdleCallback === "function"
  ) {
    window.cancelIdleCallback(videoEnableIdleId);
    videoEnableIdleId = null;
  }
}

function disableHeroVideo() {
  clearVideoEnableSchedule();
  heroVideoEnabled.value = false;
  resetPlaybackRetry();
  stopPlaybackRetry();
  pauseAllVideos();
  clearVideoSlots();
}

function enableHeroVideo() {
  if (!shouldEnableHeroVideo()) {
    disableHeroVideo();
    return;
  }

  heroVideoEnabled.value = true;
  switchToSlide(activeIndex.value);
}

function scheduleHeroVideoEnable() {
  if (!shouldEnableHeroVideo()) {
    disableHeroVideo();
    return;
  }

  clearVideoEnableSchedule();

  const activate = () => {
    videoEnableTimer = null;
    videoEnableIdleId = null;
    if (!isUnmounting) {
      enableHeroVideo();
    }
  };

  if (
    typeof window !== "undefined" &&
    typeof window.requestIdleCallback === "function"
  ) {
    videoEnableIdleId = window.requestIdleCallback(activate, {
      timeout: HERO_VIDEO_IDLE_TIMEOUT,
    });
    return;
  }

  videoEnableTimer = window.setTimeout(activate, HERO_VIDEO_IDLE_TIMEOUT);
}

function getRotationInterval() {
  const src = activeSlide.value.video;
  if (!src) return MIN_ROTATION_INTERVAL;
  const duration = videoDurations.get(src);
  if (duration && duration > 0) {
    return Math.min(
      MAX_ROTATION_INTERVAL,
      Math.max(MIN_ROTATION_INTERVAL, duration * 1000),
    );
  }
  return MIN_ROTATION_INTERVAL;
}

function stopRotation() {
  if (rotationTimer) {
    clearTimeout(rotationTimer);
    rotationTimer = null;
  }
}

function stopPlaybackRetry() {
  if (playbackRetryTimer) {
    clearTimeout(playbackRetryTimer);
    playbackRetryTimer = null;
  }
}

function resetPlaybackRetry() {
  playbackRetryCount = 0;
  stopPlaybackRetry();
}

function isDocumentVisible() {
  return (
    typeof document === "undefined" || document.visibilityState !== "hidden"
  );
}

function getVideoElement(slot = activeVideoSlot.value) {
  return slot === "a" ? videoARef.value : videoBRef.value;
}

function prepareVideoElement(videoEl) {
  if (!videoEl) return;
  videoEl.muted = true;
  videoEl.loop = true;
  videoEl.playsInline = true;
  videoEl.setAttribute("playsinline", "");
}

function pauseVideo(videoEl) {
  if (videoEl && !videoEl.paused) {
    videoEl.pause();
  }
}

function pauseInactiveVideo() {
  const inactiveSlot = activeVideoSlot.value === "a" ? "b" : "a";
  pauseVideo(getVideoElement(inactiveSlot));
}

function pauseAllVideos() {
  pauseVideo(videoARef.value);
  pauseVideo(videoBRef.value);
}

function ensureActiveVideoPlayback() {
  if (isUnmounting || !heroInView) return;
  if (!isDocumentVisible()) return;
  // 无视频 slide：暂停后不自动恢复，避免隐藏视频后台播放
  if (!activeSlide.value?.video) return;

  const videoEl = getVideoElement();
  if (!videoEl) return;

  prepareVideoElement(videoEl);
  pauseInactiveVideo();

  if (!videoEl.currentSrc && !videoEl.src) return;

  if (videoEl.readyState === 0) {
    const now = Date.now();
    if (now - lastForcedLoadAt >= FORCED_LOAD_THROTTLE_MS) {
      lastForcedLoadAt = now;
      videoEl.load?.();
    }
    return;
  }

  const playResult = videoEl.play?.();
  if (playResult && typeof playResult.catch === "function") {
    playResult.catch(() => {
      if (!isDocumentVisible() || playbackRetryCount >= MAX_PLAYBACK_RETRIES)
        return;
      playbackRetryCount += 1;
      queueActiveVideoPlayback(PLAYBACK_RETRY_DELAY);
    });
  }
}

function queueActiveVideoPlayback(delay = 0) {
  if (isUnmounting) return;
  stopPlaybackRetry();

  const run = () => {
    playbackRetryTimer = null;
    nextTick(() => {
      ensureActiveVideoPlayback();
    });
  };

  if (delay > 0) {
    playbackRetryTimer = setTimeout(run, delay);
  } else {
    run();
  }
}

function startRotation() {
  stopRotation();
  // 减弱动效用户不自动换页
  if (prefersReducedMotion.value) return;
  rotationTimer = setTimeout(() => {
    const count = heroSlides.value.length || 1;
    const nextIndex = (activeIndex.value + 1) % count;
    switchToSlide(nextIndex, true);
  }, getRotationInterval());
}

function handleTouchStart(event) {
  if (!event.touches || event.touches.length !== 1) return;
  touchStartX = event.touches[0].clientX;
}

function handleTouchEnd(event) {
  if (!event.changedTouches || event.changedTouches.length !== 1) return;
  const deltaX = event.changedTouches[0].clientX - touchStartX;
  if (Math.abs(deltaX) < SWIPE_THRESHOLD) return;
  stopRotation();
  const count = heroSlides.value.length || 1;
  if (deltaX < 0) {
    activeIndex.value = (activeIndex.value + 1) % count;
  } else {
    activeIndex.value = (activeIndex.value - 1 + count) % count;
  }
  switchToSlide(activeIndex.value);
  startRotation();
}

function switchToSlide(index, auto = false) {
  if (index === activeIndex.value && auto) return;
  activeIndex.value = index;
  const slide = heroSlides.value[index];
  const videoSrc = slide?.video || "";
  if (!heroVideoEnabled.value) {
    clearVideoSlots();
    pauseAllVideos();
    if (auto) startRotation();
    return;
  }

  // 无视频 slide：仅隐藏并暂停，保留 A/B 槽的已下载缓冲（src 不清空），
  // 避免回切同一视频时中止在途下载并从头重拉
  if (!videoSrc) {
    resetPlaybackRetry();
    videoReady.value = false;
    pauseAllVideos();
    if (auto) startRotation();
    return;
  }

  // 优化：检查当前活跃 slot 是否已加载该视频，避免重复加载
  const currentSlotSrc =
    activeVideoSlot.value === "a" ? videoSlotA.value : videoSlotB.value;
  if (currentSlotSrc === videoSrc) {
    // 当前 slot 已是目标视频，直接显示
    videoReady.value = true;
    queueActiveVideoPlayback();
    if (auto) startRotation();
    return;
  }

  // 优化：检查另一个 slot 是否已缓存该视频
  const otherSlot = activeVideoSlot.value === "a" ? "b" : "a";
  const otherSlotSrc = otherSlot === "a" ? videoSlotA.value : videoSlotB.value;
  if (otherSlotSrc === videoSrc) {
    // 另一个 slot 已缓存该视频，直接切换
    resetPlaybackRetry();
    activeVideoSlot.value = otherSlot;
    videoReady.value = true;
    queueActiveVideoPlayback();
    if (auto) startRotation();
    return;
  }

  // 需要加载新视频，使用非活跃 slot
  const nextSlot = otherSlot;
  if (nextSlot === "a") {
    videoSlotA.value = videoSrc;
  } else {
    videoSlotB.value = videoSrc;
  }
  // 新视频不受旧节流时间戳约束，立即允许 load()
  lastForcedLoadAt = 0;
  resetPlaybackRetry();
  videoReady.value = false;
  activeVideoSlot.value = nextSlot;
  queueActiveVideoPlayback();
  if (auto) startRotation();
}

function activateSlide(index) {
  stopRotation();
  switchToSlide(index);
  startRotation();
}

function onVideoACanPlay() {
  markVideoReady("a");
}

function onVideoBCanPlay() {
  markVideoReady("b");
}

function onVideoALoadedData() {
  markVideoReady("a");
}

function onVideoBLoadedData() {
  markVideoReady("b");
}

function markVideoReady(slot) {
  if (activeVideoSlot.value !== slot) return;
  // 无视频 slide 期间加载完成不得显示，等回切后再由 switchToSlide 置位
  if (!activeSlide.value?.video) return;
  videoReady.value = true;
  // 首次渲染帧保留 --instant（无过渡立即显示），渲染完成后关闭，轮播切换恢复淡入
  if (instantVideoReveal.value) {
    nextTick(() => {
      instantVideoReveal.value = false;
    });
  }
  queueActiveVideoPlayback();
}

function onVideoPlaying(slot) {
  if (activeVideoSlot.value === slot) {
    resetPlaybackRetry();
  }
}

function onVideoPaused(slot) {
  if (
    heroInView &&
    !isUnmounting &&
    activeVideoSlot.value === slot &&
    isDocumentVisible()
  ) {
    queueActiveVideoPlayback(PLAYBACK_RETRY_DELAY);
  }
}

function onVideoMetadata(event, slot) {
  const videoEl = event.target;
  const slotSrc = slot === "a" ? videoSlotA.value : videoSlotB.value;
  const src = slotSrc || (videoEl?.src || "").split("#")[0];
  const duration = videoEl?.duration;
  if (src && duration && Number.isFinite(duration) && duration > 0) {
    videoDurations.set(src, duration);
  }
}

watch(activeSlide, (slide) => {
  if (!heroVideoEnabled.value) return;
  if (!slide?.video) return;
  const currentSlotSrc =
    activeVideoSlot.value === "a" ? videoSlotA.value : videoSlotB.value;
  if (currentSlotSrc === slide.video) {
    queueActiveVideoPlayback();
    return;
  }
  switchToSlide(activeIndex.value);
});

function handleVisibilityChange() {
  if (typeof document === "undefined") return;
  if (document.visibilityState === "hidden") {
    stopRotation();
    stopPlaybackRetry();
    pauseAllVideos();
  } else {
    startRotation();
    if (heroVideoEnabled.value) {
      queueActiveVideoPlayback();
    } else {
      scheduleHeroVideoEnable();
    }
  }
}

onMounted(() => {
  startRotation();
  // 首帧渲染完成后关闭 instantBodyReveal，让后续轮播切换恢复 hero-body-rise 淡入动画
  if (instantBodyReveal.value) {
    nextTick(() => {
      instantBodyReveal.value = false;
    });
  }
  // 首屏视频是 LCP 元素：不等 idle 回调，立即启动加载，避免把 ~1.2s 的空等计入 LCP。
  // 慢网络/减弱动效场景由 shouldEnableHeroVideo() 在内部拦截。
  enableHeroVideo();
  if (typeof document !== "undefined") {
    document.addEventListener("visibilitychange", handleVisibilityChange);
  }

  // 滚出视口暂停轮播，进入视口恢复，避免离屏空转开销
  if (typeof window !== "undefined" && "IntersectionObserver" in window) {
    heroVisibilityObserver = new IntersectionObserver(
      (entries) => {
        if (entries[0]?.isIntersecting) {
          heroInView = true;
          startRotation();
          if (heroVideoEnabled.value) queueActiveVideoPlayback();
        } else {
          heroInView = false;
          stopRotation();
          stopPlaybackRetry();
          pauseAllVideos();
        }
      },
      { threshold: 0 },
    );
    if (heroSectionRef.value) {
      heroVisibilityObserver.observe(heroSectionRef.value);
    }
  }
});

onBeforeUnmount(() => {
  isUnmounting = true;
  clearVideoEnableSchedule();
  stopRotation();
  stopPlaybackRetry();
  pauseAllVideos();
  if (reducedMotionQuery) {
    if (typeof reducedMotionQuery.removeEventListener === "function") {
      reducedMotionQuery.removeEventListener("change", syncReducedMotion);
    } else if (typeof reducedMotionQuery.removeListener === "function") {
      reducedMotionQuery.removeListener(syncReducedMotion);
    }
  }
  if (heroVisibilityObserver) {
    heroVisibilityObserver.disconnect();
    heroVisibilityObserver = null;
  }
  if (typeof document !== "undefined") {
    document.removeEventListener("visibilitychange", handleVisibilityChange);
  }
});
</script>

<style scoped lang="scss">
.container {
  // 与 WebsiteLayout 布局壳的 .container 对齐（1200px），保证首页各 section 左右边缘一致
  @include site-container;
}

@media (max-width: $breakpoint-nav) {
  .container {
    width: calc(100% - 48px);
  }
}

@media (max-width: $breakpoint-compact) {
  .container {
    width: calc(100% - 24px);
  }
}

.hero-section {
  position: relative;
  padding: 28px 0 44px;
  background: $bg-color-card;
  isolation: isolate;
}

.hero-visual {
  position: relative;
  overflow: hidden;
}

// 视频只铺满舞台区域，底边在播放指示器下方一点点后淡出
.hero-visual::after {
  content: "";
  position: absolute;
  left: 0;
  right: 0;
  bottom: 0;
  height: 64px;
  background: linear-gradient(
    180deg,
    rgba(255, 255, 255, 0) 0%,
    rgba(255, 255, 255, 0.72) 60%,
    $bg-color-card 100%
  );
  pointer-events: none;
  z-index: 1;
}

.hero-bg {
  position: absolute;
  inset: 0;
  overflow: hidden;
  pointer-events: none;
  z-index: 0;
}

.hero-bg__video-wrap {
  position: absolute;
  inset: 0;
  z-index: 0;
}

.hero-bg__video {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
  object-fit: cover;
  opacity: 0;
  transition: opacity 0.8s cubic-bezier(0.4, 0, 0.2, 1);
}

@media (min-width: $breakpoint-narrow) {
  .hero-bg__video--active {
    will-change: opacity;
  }
}

.hero-bg__video--active {
  opacity: 1;
}

.hero-bg__video--instant {
  transition: none;
}

.hero-bg__video-overlay {
  position: absolute;
  inset: 0;
  background: linear-gradient(
    135deg,
    rgba(255, 255, 255, 0.68) 0%,
    rgba(255, 255, 255, 0.38) 52%,
    rgba(255, 255, 255, 0.18) 100%
  );
}

.hero-bg__cloud {
  position: absolute;
  z-index: 1;
  border-radius: 50%;
  // blur(60px) 每帧栅格化成本高且与视频 screen 混合，降为静态柔和雾效果
  filter: blur(36px);
  opacity: 0.46;
}

.hero-bg__cloud--a {
  top: -140px;
  left: -180px;
  width: 640px;
  height: 640px;
  background: radial-gradient(
    circle,
    rgba(255, 255, 255, 0.86),
    rgba(255, 255, 255, 0) 68%
  );
}

.hero-bg__cloud--b {
  top: 28%;
  left: 38%;
  width: 520px;
  height: 520px;
  background: radial-gradient(
    circle,
    rgba(236, 240, 245, 0.92),
    rgba(236, 240, 245, 0) 70%
  );
  opacity: 0.28;
}

.hero-bg__cloud--c {
  bottom: -260px;
  right: -220px;
  width: 780px;
  height: 780px;
  background: radial-gradient(
    circle,
    rgba(221, 227, 234, 0.72),
    rgba(221, 227, 234, 0) 68%
  );
  opacity: 0.24;
}

.hero-stage {
  position: relative;
  z-index: 2;
  display: grid;
  grid-template-columns: 220px minmax(0, 1fr) minmax(340px, 420px);
  column-gap: clamp(28px, 3.2vw, 48px);
  row-gap: 20px;
  align-items: center;
  padding: 40px 0 10px;
  min-height: 380px;
}

// 左侧入口列已下线，只剩空的 aria-hidden 占位。
// 桌面端若继续保留 220px 轨道，首屏左侧会空出 220px 空白，因此在无 rail 时收掉第一列。
.hero-stage--no-rail {
  grid-template-columns: minmax(0, 1fr) minmax(340px, 420px);
}

// 桌面端文案居左：空占位列退到第二列，只作为右侧视觉留白
.hero-stage--no-rail .hero-body {
  grid-column: 1;
  grid-row: 1;
}

.hero-stage--no-rail .hero-rail {
  grid-column: 2;
  grid-row: 1;
}

// 入口列空占位：不绘制内容，仅占住原列宽
.hero-rail {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding-top: 18px;
}

.hero-dots {
  grid-column: 1 / -1;
  display: flex;
  justify-content: center;
  align-items: center;
  gap: 10px;
  margin: 0;
  padding: 4px 0 0;
}

.hero-dots__item {
  position: relative;
  width: 28px;
  height: 20px;
  padding: 0;
  border: none;
  border-radius: 999px;
  background: transparent;
  cursor: pointer;
}

// 视觉条与命中区分离：细条居中绘制，可点击区域整体 44px 高
.hero-dots__item::before {
  content: "";
  position: absolute;
  left: 0;
  right: 0;
  top: 50%;
  height: 3px;
  transform: translateY(-50%);
  border-radius: 999px;
  background: rgba(44, 54, 84, 0.45);
  transition:
    background 0.28s cubic-bezier(0.22, 1, 0.36, 1),
    transform 0.18s cubic-bezier(0.22, 1, 0.36, 1);
}

.hero-dots__item::after {
  content: "";
  position: absolute;
  inset: -12px 0;
}

.hero-dots__item:hover::before {
  background: rgba(44, 54, 84, 0.6);
}

.hero-dots__item:focus-visible {
  outline: none;
  box-shadow: 0 0 0 3px $color-primary-a22;
}

.hero-dots__item.is-active::before {
  background: $color-primary;
}

.hero-dots__item.is-active:hover::before {
  background: $color-primary-hover;
}

.hero-body {
  position: relative;
  display: flex;
  flex-direction: column;
  justify-content: center;
  min-width: 0;
  padding: 8px 0 0;
}

// 标题/描述播报容器：仅承载 aria-live，不改变原有排版
.hero-body__copy {
  display: flex;
  flex-direction: column;
  min-width: 0;
}

.hero-title {
  margin: 0;
  color: $text-color-heading;
  font-size: clamp(34px, 4.2vw, 52px);
  font-weight: 700;
  line-height: 1.14;
  letter-spacing: -0.02em;
  text-wrap: pretty;
  animation: hero-body-rise 0.42s cubic-bezier(0.22, 1, 0.36, 1);
}

.hero-desc {
  max-width: 540px;
  margin: 24px 0 0;
  color: rgba(31, 42, 77, 0.78);
  font-size: 15px;
  line-height: 1.7;
  text-wrap: pretty;
  animation: hero-body-rise 0.42s cubic-bezier(0.22, 1, 0.36, 1);
}

.hero-actions {
  display: flex;
  align-items: center;
  gap: 10px;
  margin-top: 32px;
  width: fit-content;
}

.hero-cta {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-width: 132px;
  height: 44px;
  padding: 0 18px;
  border: none;
  border-radius: $btn-border-radius;
  font-size: 14px;
  font-weight: 600;
  cursor: pointer;
  transition:
    transform 0.22s cubic-bezier(0.22, 1, 0.36, 1),
    box-shadow 0.22s cubic-bezier(0.22, 1, 0.36, 1),
    background 0.22s cubic-bezier(0.22, 1, 0.36, 1),
    border-color 0.22s cubic-bezier(0.22, 1, 0.36, 1);
}

.hero-cta:focus-visible {
  outline: none;
  box-shadow:
    0 14px 30px $color-primary-a34,
    0 0 0 3px rgba(22, 93, 255, 0.32);
}

.hero-cta:active {
  transform: translateY(0) scale(0.98);
}

.hero-cta--primary {
  background: $color-primary;
  color: $text-color-inverse;
  box-shadow: 0 14px 30px $color-primary-a34;
}

.hero-cta--primary:hover {
  transform: translateY(-2px);
  background: $color-primary-hover;
  box-shadow: 0 20px 40px rgba(22, 93, 255, 0.45);
}

.hero-cta--secondary {
  background: $bg-color-card;
  color: $color-primary;
  box-shadow: 0 10px 24px $color-primary-a12;
  border: 1px solid $color-primary-a24;
}

.hero-cta--secondary:hover {
  transform: translateY(-2px);
  background: $bg-color-hover;
  border-color: rgba(22, 93, 255, 0.44);
  box-shadow: 0 16px 30px $color-primary-a22;
}

.hero-mobile-nav {
  display: none;
}

@keyframes hero-body-rise {
  0% {
    opacity: 0;
    transform: translate3d(0, 14px, 0);
  }

  100% {
    opacity: 1;
    transform: translate3d(0, 0, 0);
  }
}

.hero-feature-strip {
  position: relative;
  z-index: 2;
  display: grid;
  grid-template-columns: repeat(5, minmax(0, 1fr));
  margin-top: 32px;
  // 去掉 backdrop-filter：位于实时视频上方时每帧全量重采样，改为近不透明底
  background: rgba(255, 255, 255, 0.94);
  border: 1px solid $color-primary-a10;
  border-radius: 12px;
  box-shadow: 0 12px 30px $color-primary-a08;
}

.hero-feature {
  position: relative;
  padding: 20px 22px;
  border-left: 1px solid $color-primary-a08;
  cursor: pointer;
  transition:
    background 0.24s cubic-bezier(0.22, 1, 0.36, 1),
    color 0.24s cubic-bezier(0.22, 1, 0.36, 1);
}

// 有落地页时渲染为原生 button：复位 UA 默认样式，保持与原 article 完全一致的视觉
.hero-feature--link {
  display: flex;
  flex-direction: column;
  justify-content: flex-start;
  width: 100%;
  margin: 0;
  border: 0;
  border-left: 1px solid $color-primary-a08;
  border-radius: 0;
  background: transparent;
  color: inherit;
  font: inherit;
  text-align: left;
  cursor: pointer;
}

// 无落地页的 feature 只是展示卡片，不应出现"可点击"的手型光标
.hero-feature:not(.hero-feature--link) {
  cursor: default;
}

.hero-feature::before {
  content: "";
  position: absolute;
  left: 22px;
  right: 22px;
  bottom: 6px;
  height: 2px;
  border-radius: 999px;
  background: linear-gradient(
    90deg,
    rgba(22, 93, 255, 0.6),
    rgba(122, 155, 255, 0)
  );
  transform: scaleX(0);
  transform-origin: left center;
  transition: transform 0.28s cubic-bezier(0.22, 1, 0.36, 1);
}

.hero-feature:first-child {
  border-left: none;
}

.hero-feature:hover {
  background: rgba(255, 255, 255, 0.82);
}

.hero-feature:hover .hero-feature__title {
  color: $color-primary;
}

.hero-feature:hover::before {
  transform: scaleX(1);
}

.hero-feature:focus-visible {
  outline: none;
  background: rgba(255, 255, 255, 0.86);
  box-shadow: inset 0 0 0 2px $color-primary-a34;
}

.hero-feature__kicker {
  display: block;
  // 0.62 透明度混白后 4.21:1 不达 AA，加深到 0.8（>4.5:1）
  color: rgba(31, 42, 77, 0.8);
  font-size: 12px;
  font-weight: 500;
  letter-spacing: 0.04em;
}

.hero-feature__title {
  display: block;
  margin-top: 8px;
  color: $text-color-heading;
  font-size: 15px;
  font-weight: 600;
  line-height: 1.45;
}

.hero-feature__desc {
  margin: 8px 0 0;
  color: rgba(31, 42, 77, 0.78);
  font-size: 12px;
  line-height: 1.7;
  display: -webkit-box;
  overflow: hidden;
  -webkit-box-orient: vertical;
  -webkit-line-clamp: 2;
}

@media (max-width: $breakpoint-wide) {
  .hero-stage {
    grid-template-columns: 220px minmax(0, 1fr);
    grid-template-rows: auto auto auto;
    column-gap: clamp(20px, 3vw, 36px);
    row-gap: 16px;
    padding: 28px 0 10px;
    min-height: 0;
    align-items: start;
  }

  // 无入口列时同样收掉首列（本断点规则晚于基础 .hero-stage--no-rail，需就地覆盖）
  .hero-stage--no-rail {
    grid-template-columns: minmax(0, 1fr);
  }

  // 单列堆叠时取消桌面端的列定位，回到文档流自动排列
  .hero-stage--no-rail .hero-body,
  .hero-stage--no-rail .hero-rail {
    grid-column: auto;
    grid-row: auto;
  }

  .hero-rail {
    padding-top: 8px;
  }

  .hero-desc {
    margin-top: 18px;
  }

  .hero-actions {
    margin-top: 26px;
  }

  .hero-feature-strip {
    grid-template-columns: repeat(3, minmax(0, 1fr));
    margin-top: 24px;
  }

  .hero-feature:nth-child(4),
  .hero-feature:nth-child(5) {
    border-left: none;
    border-top: 1px solid $color-primary-a08;
  }

  .hero-feature:nth-child(5) {
    border-left: 1px solid $color-primary-a08;
  }
}

@media (max-width: $breakpoint-nav) {
  .hero-section {
    padding: 20px 0 28px;
  }

  .hero-stage {
    grid-template-columns: 1fr;
    gap: 18px;
    padding: 12px 0 4px;
    min-height: 0;
    align-items: start;
  }

  // 入口列已无内容，但仍在首屏顶部保留一行空白，避免内容整体上移
  .hero-rail {
    min-height: 44px;
    padding: 0 0 2px;
  }

  .hero-dots {
    display: none;
  }

  // hero-dots 在此断点起被隐藏，改由移动控制条接管轮播指示
  .hero-mobile-nav {
    display: flex;
    align-items: center;
    justify-content: center;
    gap: 14px;
    padding: 6px 0 0;
  }

  .hero-mobile-nav__dots {
    display: flex;
    flex-wrap: wrap;
    justify-content: center;
    align-items: center;
    gap: 2px;
    // 圆点撑到 44px 后，轮播项多时（如 8 项）单行会超出 375 视口宽度；
    // 容器可换行，避免末尾圆点被裁掉后无法点击
    max-width: 100%;
  }

  .hero-mobile-nav__dot {
    position: relative;
    width: 24px;
    height: 24px;
    padding: 0;
    border: none;
    border-radius: 999px;
    background: transparent;
    cursor: pointer;
  }

  // 视觉圆点与命中区分离，命中区整体 24px 高、相邻圆点共 22px 宽
  .hero-mobile-nav__dot::before {
    content: "";
    position: absolute;
    left: 50%;
    top: 50%;
    width: 6px;
    height: 6px;
    transform: translate(-50%, -50%);
    border-radius: 999px;
    background: rgba(44, 54, 84, 0.45);
    transition: background 0.22s ease;
  }

  .hero-mobile-nav__dot.is-active::before {
    width: 24px;
    background: $color-primary;
  }

  .hero-body {
    grid-column: 1;
    grid-row: auto;
    padding-top: 0;
  }

  .hero-desc {
    margin-top: 16px;
  }

  .hero-actions {
    margin-top: 22px;
  }

  .hero-feature-strip {
    grid-template-columns: repeat(2, minmax(0, 1fr));
    margin-top: 22px;
  }

  .hero-feature {
    padding: 16px 18px;
    border-left: none !important;
    border-top: 1px solid $color-primary-a08;
  }

  .hero-feature:nth-child(-n + 2) {
    border-top: none;
  }

  .hero-feature:nth-child(odd) {
    border-right: 1px solid $color-primary-a08;
  }

  .hero-feature:last-child:nth-child(odd) {
    grid-column: 1 / -1;
    border-right: none;
  }
}

@media (max-width: $breakpoint-compact) {
  .hero-section {
    padding: 16px 0 24px;
  }

  .hero-title {
    font-size: clamp(24px, 7vw, 32px);
  }

  .hero-desc {
    font-size: 14px;
    line-height: 1.8;
    margin-top: 14px;
  }

  .hero-actions {
    flex-wrap: nowrap;
    gap: 8px;
    margin-top: 18px;
  }

  .hero-cta {
    flex: 0 0 auto;
    width: auto;
    min-width: 114px;
    height: 38px;
    padding: 0 14px;
    font-size: 13px;
    border-radius: $btn-border-radius;
  }

  .hero-cta--primary {
    box-shadow: 0 8px 20px $color-primary-a22;
  }

  .hero-cta--secondary {
    box-shadow: 0 6px 16px $color-primary-a08;
  }

  .hero-feature-strip {
    grid-template-columns: 1fr;
    margin-top: 18px;
    border-radius: 12px;
  }

  .hero-feature {
    padding: 16px 18px;
    border: none !important;
    border-top: 1px solid $color-primary-a08 !important;
  }

  .hero-feature:first-child {
    border-top: none !important;
  }

  .hero-feature:last-child:nth-child(odd) {
    grid-column: auto;
  }

  .hero-feature__kicker {
    font-size: 12px;
  }

  .hero-feature__title {
    margin-top: 6px;
    font-size: 14px;
  }

  .hero-feature__desc {
    margin-top: 6px;
    font-size: 13px;
  }
}

@media (max-width: $breakpoint-tiny) {
  .hero-title {
    font-size: clamp(22px, 7.5vw, 28px);
    line-height: 1.22;
  }

  .hero-desc {
    margin-top: 12px;
  }

  .hero-cta {
    height: 36px;
    min-width: 108px;
    padding: 0 10px;
    font-size: 13px;
  }
}

// 手机形态（≤767.98px）：容器留白与触控热区按单手操作口径收口。
// 断点比 compact（640）宽，覆盖 360~767 全部手机竖屏；桌面与平板规则零改动。
@media (max-width: $breakpoint-mobile-max) {
  .container {
    width: calc(100% - 24px);
  }

  .hero-section {
    padding: 16px 0 24px;
  }

  // CTA 是手机端首屏主要可点区域，热区统一到 44px
  .hero-cta {
    height: 44px;
  }

  // 轮播圆点：视觉尺寸不变，按钮本体撑到 44×44 满足触控热区
  .hero-mobile-nav {
    gap: 4px;
  }

  .hero-mobile-nav__dot {
    width: 44px;
    height: 44px;
  }

  .hero-feature-strip {
    grid-template-columns: repeat(6, minmax(0, 1fr));
    margin-top: 16px;
    border-radius: 12px;
    border-left: 0 !important;
    border-right: 0 !important;
    border-bottom: 0 !important;
  }

  // 资讯条两侧贴屏，只保留上下留白
  .hero-section > .container {
    width: 100%;
    padding-right: 0;
    padding-left: 0;
  }

  // 手机端改为「上 2（活动内容、新开产品）下 3（其余三项）」，并统一压缩行高
  .hero-feature {
    grid-column: span 2;
    order: 2;
    min-height: 0;
    padding: 8px 12px;
    border: 0 !important;
    border-radius: 0;
  }

  .hero-feature:nth-child(2),
  .hero-feature:last-child:nth-child(odd) {
    grid-column: span 3;
    order: 1;
    border-top: 0 !important;
    background: linear-gradient(
      180deg,
      rgba(22, 93, 255, 0.055),
      rgba(22, 93, 255, 0.012)
    );
  }

  .hero-feature:hover {
    background: rgba(22, 93, 255, 0.07);
  }

  .hero-feature:nth-child(1),
  .hero-feature:nth-child(3),
  .hero-feature:nth-child(4) {
    border-top: 1px solid $color-primary-a08 !important;
  }

  .hero-feature:nth-child(3),
  .hero-feature:nth-child(4),
  .hero-feature:last-child:nth-child(odd) {
    border-left: 1px solid $color-primary-a08 !important;
  }

  .hero-feature__kicker {
    font-size: 10px;
  }

  .hero-feature__title {
    margin-top: 3px;
    font-size: 12px;
    line-height: 1.35;
  }

  .hero-feature__desc {
    margin-top: 3px;
    font-size: 11px;
    line-height: 1.5;
  }
}

@media (prefers-reduced-motion: reduce) {
  .hero-title,
  .hero-desc {
    animation: none !important;
  }

  .hero-dots__item,
  .hero-cta,
  .hero-feature,
  .hero-feature::before {
    transition-duration: 0.01ms !important;
    animation-duration: 0.01ms !important;
  }

  .hero-cta:hover,
  .hero-cta:active {
    transform: none !important;
  }
}

// 首帧渲染（LCP）禁用 hero 标题/描述的入场动画：instantBodyReveal 初始为 true，
// onMounted + nextTick 后置 false，此后轮播切换恢复 hero-body-rise 淡入。
.hero-body--instant {
  .hero-title,
  .hero-desc {
    animation: none;
  }
}

/* ---------- 平面化（2026-11-10）：去掉 3D 背景与入口占位列，改为白底文字首屏 ---------- */
.hero-section {
  // 视频是首屏背景，顶部不能留白；底部留出资讯条与区块间距
  padding: 0 0 40px;
  background: var(--td-bg-color-container, #fff);
  border-bottom: 0;
}

.hero-section::after,
.hero-rail {
  display: none;
}

.hero-stage {
  grid-template-columns: minmax(0, 1fr);
  min-height: 0;
  padding: 40px 0 10px;
}

.hero-body {
  max-width: 820px;
}

/* ---------- 手机端视觉平衡 ---------- */
@media (max-width: $breakpoint-mobile-max) {
  // 视频区上下留白对称，底边收在轮播点下方约 8px
  .hero-stage {
    padding-top: 32px;
    padding-bottom: 8px;
  }

  .hero-section {
    padding-bottom: 32px;
  }

  // 视频与资讯条之间留出呼吸
  .hero-feature-strip {
    margin-top: 20px;
  }

  .hero-feature {
    padding: 10px 12px;
  }

  // 贴屏后左右两端的文字与屏幕边缘保持 16px
  .hero-feature:nth-child(1),
  .hero-feature:nth-child(2) {
    padding-left: 16px;
  }

  .hero-feature:nth-child(4),
  .hero-feature:last-child:nth-child(odd) {
    padding-right: 16px;
  }

  // 内部线改中性发丝线，避免蓝色线条压过文字
  .hero-feature:nth-child(1),
  .hero-feature:nth-child(3),
  .hero-feature:nth-child(4) {
    border-top-color: rgba(15, 23, 42, 0.08) !important;
  }

  .hero-feature:nth-child(3),
  .hero-feature:nth-child(4),
  .hero-feature:last-child:nth-child(odd) {
    border-left-color: rgba(15, 23, 42, 0.08) !important;
  }

  // 上排高亮再收一档，避免与下排对比过强
  .hero-feature:nth-child(2),
  .hero-feature:last-child:nth-child(odd) {
    background: linear-gradient(
      180deg,
      rgba(22, 93, 255, 0.045),
      rgba(22, 93, 255, 0.008)
    );
  }
}
</style>
