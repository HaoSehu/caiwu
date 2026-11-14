<template>
  <!-- data-mobile-view：手机端主容器形态标记（card），桌面端不渲染。
       首页在手机上由左侧入口列 + 右侧内容的三栏舞台改为纵向卡片流，故取 card。 -->
  <div class="home-page" :data-mobile-view="isPhone ? 'card' : undefined">
    <HomeHeroCarousel v-if="homeHeroReady" :hero="homeHero || {}" />
    <HomeSectionSkeleton v-else type="hero" />

    <div v-if="homeRequestFailed" class="home-error-bar" role="alert">
      <span class="home-error-bar__text">页面数据加载失败，请检查网络连接</span>
      <button
        type="button"
        class="home-error-bar__retry"
        :disabled="loading"
        @click="retryLoad"
      >
        {{ loading ? "重新加载中…" : "重新加载" }}
      </button>
    </div>

    <HomeProductTabs
      v-if="productContentReady"
      :loading="loading"
      :product-types="productTypes"
      :root-groups="rootGroups"
      :group-catalog-map="groupCatalogMap"
    />
    <HomeSectionSkeleton v-else type="products" />

    <HomeGlobalNetwork :root-groups="rootGroups" />
    <HomeEnterpriseCapabilities />

    <template v-if="homeContentReady && mountDeferredSections">
      <HomeSolutionSection />
      <HomePartnerSection />
      <HomeNewsSection :notices="notices" />
      <HomeRegisterBar />
    </template>
    <div v-else ref="deferredSkeletonRef">
      <HomeSectionSkeleton type="solutions" />
      <HomeSectionSkeleton type="partner" />
      <HomeSectionSkeleton type="news" />
      <HomeSectionSkeleton type="register" />
    </div>
  </div>
</template>

<script setup lang="ts">
import {
  computed,
  defineAsyncComponent,
  onBeforeUnmount,
  onMounted,
  ref,
  shallowRef,
} from "vue";
import siteApi from "@/api/site";
import { useAppStore } from "@/app/stores/app";
import { usePhoneBreakpoint } from "@/composables/useMobileBreakpoint";
import HomeHeroCarousel from "@/pages/website/home/components/HomeHeroCarousel.vue";
import HomeProductTabs from "@/pages/website/home/components/HomeProductTabs.vue";
import HomeSectionSkeleton from "@/pages/website/home/components/HomeSectionSkeleton.vue";

// 首屏以下的静态区块改异步加载：降低首屏 JS 与初始 canvas 绘制开销
const HomeGlobalNetwork = defineAsyncComponent(
  () => import("@/pages/website/home/components/HomeGlobalNetwork.vue"),
);
const HomeEnterpriseCapabilities = defineAsyncComponent(
  () => import("@/pages/website/home/components/HomeEnterpriseCapabilities.vue"),
);

const HomeSolutionSection = defineAsyncComponent(
  () => import("@/pages/website/home/components/HomeSolutionSection.vue"),
);
const HomePartnerSection = defineAsyncComponent(
  () => import("@/pages/website/home/components/HomePartnerSection.vue"),
);
const HomeNewsSection = defineAsyncComponent(
  () => import("@/pages/website/home/components/HomeNewsSection.vue"),
);
const HomeRegisterBar = defineAsyncComponent(
  () => import("@/pages/website/home/components/HomeRegisterBar.vue"),
);

interface ProductTypeItem {
  id?: number;
  value?: string;
  label?: string;
  product_count?: number;
}

const appStore = useAppStore();
// 手机形态标记：与 $breakpoint-mobile-max 同口径（平板竖屏仍按桌面形态）
const { isMobile: isPhone } = usePhoneBreakpoint();
const loading = ref(true);
const homeLoaded = ref(false);
const homeLoadSucceeded = ref(false);
const homeRequestFailed = ref(false);
const mountDeferredSections = ref(false);
const deferredSkeletonRef = ref<HTMLElement | null>(null);
let deferredObserver: IntersectionObserver | null = null;
const homeHero = shallowRef<Record<string, unknown> | null>(null);
const notices = shallowRef<any[]>([]);
const rootGroups = shallowRef<any[]>([]);
const groupCatalogMap = shallowRef<Record<string, unknown>>({});
const productTypes = shallowRef<ProductTypeItem[]>([]);
// 请求序号：首屏加载与「重新加载」连点会并发打同一个 /v2/site/home，
// 只允许最后一次请求写回页面状态与全局站点配置，避免旧响应覆盖新数据（docs/FRONTEND.md 竞态要求）
let homeLoadToken = 0;
const homeContentReady = computed(() => homeLoaded.value);
// 请求完成即视为就绪：空数据/请求失败时由子组件各自的兜底接管，
// 避免整页永久骨架屏（HomeHeroCarousel 有 DEFAULT_SLIDES，HomeProductTabs 有空态）
const homeHeroReady = computed(() => homeLoaded.value);
const productContentReady = computed(() => homeLoaded.value);

function deriveProductTypesFromGroups(groups: any[]) {
  const map = new Map<string, ProductTypeItem>();

  groups.forEach((group, index) => {
    const value = String(group?.first_product_group_code || "");
    if (!value) {
      return;
    }

    const current = map.get(value) || {
      id: Number(group?.product_type_id || index + 1),
      value,
      label: String(group?.first_product_group_name || `产品分类 ${index + 1}`),
      product_count: 0,
    };

    current.product_count =
      Number(current.product_count || 0) + Number(group?.product_count || 0);
    map.set(value, current);
  });

  return Array.from(map.values());
}

function resolveHome() {
  // 优先消费 index.html 预热期 fetch 的 /v2/site/home 响应（window.__HOME_FETCH__），
  // 复用正常化管线；预热失败/无预热则回退常规 axios 请求。
  const prefetchPromise = (window as any).__HOME_FETCH__;
  if (!prefetchPromise) {
    return siteApi.home();
  }

  (window as any).__HOME_FETCH__ = undefined;
  return prefetchPromise.then((raw: any) => {
    if (raw && raw.code === 0 && raw.data && typeof raw.data === "object") {
      return siteApi.homeFromRaw(raw);
    }
    return siteApi.home();
  });
}

async function loadHomePage() {
  const token = ++homeLoadToken;
  loading.value = true;
  homeLoaded.value = false;
  homeLoadSucceeded.value = false;
  homeRequestFailed.value = false;

  const homeRes = await resolveHome().catch(() => undefined);
  // 已被更新的请求接管：丢弃本次结果，防止旧响应回写 notices/hero/siteConfig
  if (token !== homeLoadToken) {
    return;
  }
  if (homeRes?.data) {
    homeLoadSucceeded.value = true;
    const data = homeRes.data || {};
    notices.value = Array.isArray(data.notices) ? data.notices : [];
    rootGroups.value = Array.isArray(data.root_groups) ? data.root_groups : [];
    groupCatalogMap.value =
      data.group_catalog_map && typeof data.group_catalog_map === "object"
        ? data.group_catalog_map
        : {};

    // 从 home 响应中提取 hero 数据
    homeHero.value = data.hero || {};

    if (data.site_config) {
      appStore.hydrateSiteConfig(data.site_config);
    }
  } else {
    homeRequestFailed.value = true;
  }

  // 产品分类由 home 响应的 root_groups 推导，避免额外一次 /v2/site/product-types 请求
  productTypes.value = deriveProductTypesFromGroups(rootGroups.value);

  homeLoaded.value = true;
  loading.value = false;
}

function setupDeferredObserver() {
  if (typeof window !== "undefined" && "IntersectionObserver" in window) {
    deferredObserver = new IntersectionObserver(
      (entries) => {
        if (entries[0]?.isIntersecting) {
          mountDeferredSections.value = true;
          if (deferredObserver) {
            deferredObserver.disconnect();
            deferredObserver = null;
          }
        }
      },
      { rootMargin: "200px" },
    );

    // 骨架屏 ref 就绪后开始观察
    if (deferredSkeletonRef.value) {
      deferredObserver.observe(deferredSkeletonRef.value);
    } else {
      // ref 尚未挂载（数据就绪时骨架不会渲染），直接挂载
      mountDeferredSections.value = true;
    }
  } else {
    // 不支持 IntersectionObserver 的旧浏览器直接挂载
    mountDeferredSections.value = true;
  }
}

async function retryLoad() {
  homeRequestFailed.value = false;
  await loadHomePage();
  // 重试成功后延迟区可能尚未挂载，重建观察器；失败则骨架仍在，滚动后挂载兜底区块
  if (homeLoaded.value && !mountDeferredSections.value) {
    setupDeferredObserver();
  }
}

onMounted(async () => {
  await loadHomePage();

  // 无论请求成败都建立延迟区观察：成功时滚动挂载延迟区块，
  // 失败时骨架仍渲染，滚动进入后再挂载静态兜底区块，避免整页卡在骨架
  setupDeferredObserver();
});

onBeforeUnmount(() => {
  // 卸载后到达的响应不再写状态
  homeLoadToken += 1;
  if (deferredObserver) {
    deferredObserver.disconnect();
    deferredObserver = null;
  }
});
</script>

<style scoped lang="scss">
.home-error-bar {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 16px;
  max-width: 1200px;
  margin: 24px auto 0;
  padding: 12px 20px;
  border: 1px solid $color-danger-border;
  border-radius: 8px;
  background: $color-danger-soft;

  &__text {
    color: $color-warning-text;
    font-size: 14px;
  }

  &__retry {
    padding: 6px 16px;
    border: 1px solid $color-danger;
    border-radius: 6px;
    background: $bg-color-card;
    color: $color-danger;
    font-size: 14px;
    cursor: pointer;

    &:hover {
      background: $color-danger-soft;
    }

    // 重试期间禁用，避免连点重复打 /v2/site/home
    &:disabled {
      opacity: 0.7;
      cursor: not-allowed;
    }
  }
}

// 手机形态（≤767.98px）：首页各 section 的容器留白与卡片圆角统一收窄。
// 各 section 组件自带 scoped 样式，这里只处理 .home-page 自身能控的间距。
@media (max-width: $breakpoint-mobile-max) {
  .home-page {
    // 首页在手机上改为纵向卡片流，容器由各 section 的 .container 各自提供。
    // 不能在这里写 overflow-x: hidden：那会把真实的横向溢出裁掉而不产生
    // document 级 scrollWidth，移动端 e2e 的无溢出断言将永远通过。溢出必须在源头修。
    min-width: 0;
  }

  .home-error-bar {
    flex-direction: column;
    align-items: stretch;
    gap: 10px;
    margin: 12px 12px 0;
    padding: 12px 14px;
    border-radius: 12px;
  }

  .home-error-bar__text {
    font-size: 13px;
    line-height: 1.6;
  }

  .home-error-bar__retry {
    min-height: 44px;
  }
}
</style>
