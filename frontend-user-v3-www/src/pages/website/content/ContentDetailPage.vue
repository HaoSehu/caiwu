<template>
  <!-- data-mobile-view：手机端主容器形态标记（detail），桌面端不渲染 -->
  <div
    class="content-reader-page"
    :data-mobile-view="isPhone ? 'detail' : undefined"
  >
    <nav class="reader-breadcrumb" aria-label="面包屑">
      <router-link class="reader-breadcrumb__link" :to="backToListRoute">
        {{ config.pageTitle }}
      </router-link>
      <ArrowRightIcon class="reader-breadcrumb__icon" aria-hidden="true" />
      <router-link
        v-if="currentCategoryId"
        class="reader-breadcrumb__link"
        :to="categoryListRoute"
      >
        {{ currentCategoryName }}
      </router-link>
      <span v-else class="reader-breadcrumb__text">{{
        currentCategoryName
      }}</span>
      <ArrowRightIcon class="reader-breadcrumb__icon" aria-hidden="true" />
      <span class="reader-breadcrumb__current" aria-current="page">
        {{ currentArticle?.title || config.detailTitle }}
      </span>
    </nav>

    <t-loading :loading="loading">
      <div class="reader-layout">
        <section class="reader-main">
          <article id="article-top" class="reader-article">
            <header class="reader-article__header">
              <h1>{{ currentArticle?.title || config.detailTitle }}</h1>
              <div v-if="currentArticle" class="reader-meta">
                <span>发布人：{{ currentPublisher }}</span>
                <span>{{ timeLabel }}：{{ currentPublishTime }}</span>
                <span>阅读量：{{ currentArticle.view_count || 0 }}</span>
              </div>
            </header>

            <template v-if="currentArticle">
              <t-divider />

              <div
                ref="contentRef"
                class="reader-content"
                v-html="articleContentHtml"
              />
            </template>

            <div v-else-if="!loading && loadFailed" class="reader-failed">
              <p class="reader-failed__text">内容加载失败，请检查网络连接</p>
              <div class="reader-failed__actions">
                <t-button theme="primary" @click="retryLoadArticle"
                  >重新加载</t-button
                >
                <t-button @click="router.push(backToListRoute)">{{
                  config.pageTitle
                }}</t-button>
              </div>
            </div>

            <!-- role=status：异步加载完成后空态才出现，读屏需被告知结果 -->
            <t-empty
              v-else-if="!loading"
              role="status"
              aria-live="polite"
              :title="config.emptyText"
              class="reader-empty"
            />
          </article>
        </section>

        <aside class="reader-sidebar">
          <section class="sidebar-card">
            <div class="sidebar-card__title">{{ config.categoryTitle }}</div>
            <div class="category-list">
              <button
                v-for="item in categories"
                :key="item.id"
                type="button"
                class="category-item"
                :class="{ 'is-active': currentCategoryId === item.id }"
                :aria-current="currentCategoryId === item.id ? 'page' : undefined"
                :aria-label="`${item.name}，共 ${item.articles_count || 0} 篇`"
                @click="goCategoryList(item.id)"
              >
                <span class="category-item__name">{{ item.name }}</span>
                <span class="category-item__count">{{
                  item.articles_count || 0
                }}</span>
              </button>
            </div>
          </section>

          <section v-if="tocItems.length > 1" class="sidebar-card">
            <div class="sidebar-card__title">目录结构</div>
            <div class="toc-list">
              <button
                v-for="item in tocItems"
                :key="item.id"
                type="button"
                class="toc-item"
                :class="[`level-${item.level}`]"
                :aria-label="`跳转到 ${item.label}`"
                @click="scrollToAnchor(item.id)"
              >
                {{ item.label }}
              </button>
            </div>
          </section>
        </aside>
      </div>
    </t-loading>
  </div>
</template>

<script setup>
import { computed, nextTick, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { ArrowRightIcon } from "tdesign-icons-vue-next";
import siteApi from "@/api/site";
import { renderMarkdown } from "@/utils/markdown";
import { rewriteApiAssetUrlsInHtml } from "@/utils/apiAssetUrl";
import { applyDetailPageMeta, buildDetailCanonical } from "@/composables/usePageMeta";
import { usePhoneBreakpoint } from "@/composables/useMobileBreakpoint";
import { useAppStore } from "@/app/stores/app";
import { getContentConfig } from "./contentConfig";

// ---- 模块级分类缓存 ----
const overviewCache = new Map();
const OVERVIEW_CACHE_TTL = 5 * 60 * 1000; // 5 分钟

function getCachedOverview(cacheKey) {
  const entry = overviewCache.get(cacheKey);
  if (entry && Date.now() - entry.ts < OVERVIEW_CACHE_TTL) {
    return entry.data;
  }
  overviewCache.delete(cacheKey);
  return null;
}

function setCachedOverview(cacheKey, data) {
  overviewCache.set(cacheKey, { data, ts: Date.now() });
}

// ---- 工具函数 ----

function sanitizeMarkdownSource(content) {
  if (!content) return "";
  return String(content)
    .replace(/\*\*\s*(<[^>]+>)/g, "$1")
    .replace(/(<\/[^>]+>)\s*\*\*/g, "$1");
}

const props = defineProps({
  contentType: {
    type: String,
    required: true,
  },
  scope: {
    type: String,
    default: "client",
  },
});

const route = useRoute();
const router = useRouter();
// 手机形态标记：与 $breakpoint-mobile-max 同口径，平板竖屏仍按桌面形态
const { isMobile: isPhone } = usePhoneBreakpoint();
const apiBaseUrl = String(import.meta.env.VITE_API_BASE_URL || "");
const api = computed(() => siteApi);
const config = computed(() => getContentConfig(props.contentType, props.scope));
const appStore = useAppStore();
const publicSiteUrl = String(
  import.meta.env.VITE_PUBLIC_SITE_URL || "https://www.coyjs.cn",
).replace(/\/+$/, "");

// 文章加载后同步 title/description/canonical 与 Article/BreadcrumbList JSON-LD，
// 避免动态详情页沿用静态 meta 或缺失 description/canonical（SEO）。
// 通用逻辑已抽到 @/composables/usePageMeta，商品详情页共用同一实现。
function applyArticleMeta(article) {
  if (!article) {
    return;
  }
  const canonical = buildDetailCanonical(
    publicSiteUrl,
    `${config.value.routeBasePath}/${article.id}`,
  );

  applyDetailPageMeta({
    title: article.title,
    description: article.excerpt || article.summary || article.subtitle,
    canonical,
    siteName: appStore.siteName || "",
    listName: config.value.pageTitle || "内容",
    listUrl: `${publicSiteUrl}${config.value.routeBasePath}`,
    structuredType: "Article",
    publishedAt: article.publish_at || article.created_at,
    updatedAt: article.updated_at,
  });
}

const loading = ref(false);
const loadFailed = ref(false);
const categories = ref([]);
const currentArticle = ref(null);
const currentCategoryId = ref(null);
const tocItems = ref([{ id: "article-top", label: "全文", level: 1 }]);
const contentRef = ref(null);

// 详情请求序号：快速切换 /help/:id 时丢弃过期响应，避免旧文章覆盖新文章
let articleLoadToken = 0;

const backToListRoute = computed(() => {
  const query = {};
  if (route.query.category) query.category = route.query.category;
  if (route.query.keyword) query.keyword = route.query.keyword;
  if (route.query.page) query.page = route.query.page;
  return {
    path: config.value.routeBasePath,
    query: Object.keys(query).length ? query : undefined,
  };
});

const categoryListRoute = computed(() => {
  if (!currentCategoryId.value) return backToListRoute.value;
  return {
    path: config.value.routeBasePath,
    query: { category: currentCategoryId.value },
  };
});

const timeLabel = computed(() =>
  props.contentType === "help" ? "更新时间" : "发布时间",
);

const currentCategoryName = computed(() => {
  const matched = categories.value.find(
    (item) => item.id === currentCategoryId.value,
  );
  return matched?.name || currentArticle.value?.category_name || "未分类";
});

const currentPublisher = computed(
  () =>
    currentArticle.value?.creator?.nickname ||
    currentArticle.value?.creator?.username ||
    currentArticle.value?.operator ||
    "官方客服",
);

const currentPublishTime = computed(
  () =>
    currentArticle.value?.updated_at ||
    currentArticle.value?.last_published_at ||
    currentArticle.value?.publish_at ||
    currentArticle.value?.created_at ||
    "--",
);

const articleContentHtml = computed(() => {
  const source = sanitizeMarkdownSource(currentArticle.value?.content || "");
  const rendered = renderMarkdown(source, {
    imageAltFallback:
      currentArticle.value?.title || config.value.detailTitle || "相关配图",
  });
  // 宽表要横向滚动，必须是「外层容器滚动 + 内层 table 保持 table 布局」；
  // 直接给 table 加 overflow 不生效，加 display:block 又会破坏列宽算法。
  return rewriteApiAssetUrlsInHtml(rendered, apiBaseUrl).replace(
    /<table[\s\S]*?<\/table>/g,
    (table) => `<div class="reader-table-wrap">${table}</div>`,
  );
});

async function loadOverview() {
  const cacheKey = config.value.overviewCategoryKey;
  const cached = getCachedOverview(cacheKey);
  if (cached) {
    categories.value = cached;
    return;
  }
  try {
    const res = await api.value.contentOverview();
    const data = res.data?.[cacheKey] || [];
    categories.value = data;
    setCachedOverview(cacheKey, data);
  } catch {
    // 分类拉取失败保留空态，错误提示由 HTTP 拦截器统一处理
  }
}

async function loadArticleDetail(articleId) {
  const token = ++articleLoadToken;
  try {
    const res = await api.value[config.value.apiDetailMethod](articleId);
    // 已被更新的请求取代：不写状态，新请求会接管
    if (token !== articleLoadToken) {
      return;
    }
    currentArticle.value = res.data || null;
    currentCategoryId.value = Number(res.data?.category_id || 0) || null;
    loadFailed.value = false;
    applyArticleMeta(res.data);
  } catch {
    // 请求失败：仅当仍是当前请求时清空，避免残留上一篇文章；
    // 失败态与空态分离，允许用户重试
    if (token === articleLoadToken) {
      currentArticle.value = null;
      currentCategoryId.value = null;
      loadFailed.value = true;
    }
  }
}

function retryLoadArticle() {
  loadFailed.value = false;
  syncPage();
}

async function syncPage() {
  loading.value = true;
  loadFailed.value = false;
  // 请求前清空旧文章，避免快速切换时旧文章短暂残留
  currentArticle.value = null;
  currentCategoryId.value = null;

  try {
    await Promise.all([loadOverview(), loadArticleDetail(route.params.id)]);
  } finally {
    loading.value = false;
  }
}

// 返回列表时保留用户此前的搜索词与页码，避免点击分类后上下文全部丢失
function goCategoryList(categoryId) {
  // 页码在换分类后不再有效，只带搜索词
  const keyword = String(route.query.keyword || "").trim();

  router.push({
    path: config.value.routeBasePath,
    query: {
      category: categoryId,
      ...(keyword ? { keyword } : {}),
    },
  });
}

function scrollToAnchor(anchorId) {
  if (typeof document === "undefined") {
    return;
  }

  // 目录点击后需要减掉吸顶头部高度，否则目标标题会被盖住；
  // 偏移量由 .reader-content 里的 scroll-margin-top 承担（样式侧统一维护）。
  document.getElementById(anchorId)?.scrollIntoView({
    behavior: "smooth",
    block: "start",
  });
}

function buildToc() {
  const container = contentRef.value;

  if (!container) {
    tocItems.value = [{ id: "article-top", label: "全文", level: 1 }];
    return;
  }

  const headings = [...container.querySelectorAll("h1, h2, h3, h4")];
  const items = [{ id: "article-top", label: "全文", level: 1 }];

  headings.forEach((heading, index) => {
    const text = heading.textContent?.trim();

    if (!text) {
      return;
    }

    const id = `${props.contentType}-heading-${currentArticle.value?.id || "current"}-${index + 1}`;
    heading.id = id;
    items.push({
      id,
      label: text,
      level: Number.parseInt(heading.tagName.slice(1), 10) || 2,
    });
  });

  tocItems.value = items;
}

watch(
  () => route.params.id,
  () => {
    syncPage();
  },
  { immediate: true },
);

watch(
  () => articleContentHtml.value,
  async () => {
    await nextTick();
    buildToc();
  },
);
</script>

<style scoped lang="scss">
.content-reader-page {
  display: flex;
  flex-direction: column;
  gap: 16px;
  // 补齐站点统一容器：此前根节点无宽度约束，正文在宽屏上贴边
  @include site-container;
  padding: 24px 0 56px;
}

.reader-breadcrumb {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  color: $text-color-placeholder;
  font-size: 13px;
  line-height: 1.5;

  .reader-breadcrumb__icon {
    color: $text-color-disabled;
    font-size: 12px;
  }
}

.reader-breadcrumb__link {
  color: $text-color-secondary;
  text-decoration: none;

  &:hover {
    color: $color-primary;
  }
}

.reader-breadcrumb__text {
  color: $text-color-secondary;
}

.reader-breadcrumb__current {
  color: $text-color-primary;
}

.reader-layout {
  display: grid;
  grid-template-columns: minmax(0, 1fr) 320px;
  // 桌面双栏用一条竖线分隔正文与侧栏
  gap: 0;
  align-items: start;
}

.reader-main {
  min-width: 0;
}

.reader-article,
.sidebar-card {
  border: 0;
  background: transparent;
  box-shadow: none;
}

.reader-article {
  padding: 0 24px 28px 0;
}

.reader-article__header h1 {
  color: $text-color-primary;
  font-size: 24px;
  font-weight: 700;
  line-height: 1.35;
}

.reader-meta {
  display: flex;
  flex-wrap: wrap;
  gap: 12px 24px;
  margin-top: 18px;
  padding: 12px 14px;
  border: 1px solid $color-primary-border;
  background: $color-primary-soft;
  color: $text-color-secondary;
  font-size: 13px;

  span {
    color: $text-color-primary;
    font-weight: 500;
  }
}

.reader-content {
  color: $text-color-primary;
  font-size: 15px;
  line-height: 1.8;
  word-break: break-word;

  // 正文标题四档必须给出字号差：此前四档共用一组声明、都没有 font-size，
  // 渲染后 h1~h4 会退回浏览器默认以外的同号，读者无法从视觉上判断层级。
  :deep(h1),
  :deep(h2),
  :deep(h3),
  :deep(h4) {
    margin: 26px 0 12px;
    color: $text-color-primary;
    font-weight: 700;
    line-height: 1.45;
    // 目录锚点跳转需避开吸顶头部（$navbar-height 64px）
    scroll-margin-top: calc($navbar-height + 24px);
  }

  :deep(h1) {
    font-size: 28px;
  }

  :deep(h2) {
    font-size: 24px;
  }

  :deep(h3) {
    font-size: 20px;
  }

  :deep(h4) {
    font-size: 16px;
  }

  :deep(p) {
    margin-bottom: 16px;
  }

  :deep(ul),
  :deep(ol) {
    margin: 0 0 16px;
    padding-left: 22px;
  }

  :deep(li) {
    margin-bottom: 8px;
  }

  :deep(a) {
    color: $color-primary;
  }

  :deep(pre) {
    margin-bottom: 16px;
    padding: 16px;
    overflow-x: auto;
    background: $bg-color-soft;
    color: $text-color-primary;
  }

  :deep(code) {
    padding: 2px 6px;
    background: $bg-color-soft;
    color: $color-primary;
  }

  :deep(blockquote) {
    margin: 0 0 16px;
    padding: 12px 16px;
    border-left: 4px solid $color-primary-border;
    background: $bg-color-soft;
    color: $text-color-secondary;
  }

  // 正文表格可能超宽：滚动容器必须包在表格外，不能给 table 自己 display:block
  // （那会让列宽算法失效，各列退化成内容宽度、表头与数据对不齐）
  :deep(.reader-table-wrap) {
    margin-bottom: 16px;
    overflow-x: auto;
  }

  :deep(table) {
    width: 100%;
    border-collapse: collapse;
  }

  :deep(th),
  :deep(td) {
    padding: 10px 12px;
    border: 1px solid $divider-color;
    text-align: left;
  }

  :deep(th) {
    background: $bg-color-soft;
  }

  :deep(img) {
    max-width: 100%;
    height: auto;
    // 懒加载且无 width/height 时给占位高度与底色，减小加载完成后的高度跳变（CLS）。
    // 根治需后端在正文响应中补充图片宽高。
    min-height: 120px;
    background: $bg-color-soft;
    border-radius: 6px;
  }
}

.reader-empty {
  border: 0;
  background: transparent;
  padding: 48px 0;
}

.reader-failed {
  border: 0;
  background: transparent;
  padding: 48px 0;
  text-align: center;
}

.reader-failed__text {
  margin: 0 0 16px;
  color: $text-color-secondary;
  font-size: 14px;
}

.reader-failed__actions {
  display: flex;
  gap: 12px;
  justify-content: center;
}

.reader-sidebar {
  display: grid;
  gap: 16px;
}

.sidebar-card {
  padding: 0 0 0 24px;
  border-left: 1px solid var(--www-hairline, #e5e6eb);
}

.sidebar-card__title {
  padding-bottom: 12px;
  border-bottom: 1px solid $divider-color;
  color: $text-color-primary;
  font-size: 16px;
  font-weight: 600;
}

.category-list,
.toc-list {
  display: grid;
  gap: 8px;
  margin-top: 16px;
}

.category-item,
.toc-item {
  width: 100%;
  border: 1px solid transparent;
  background: transparent;
  text-align: left;
  cursor: pointer;
  transition:
    color $motion-fast ease,
    border-color $motion-fast ease,
    background-color $motion-fast ease;
}

.category-item {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  padding: 12px;
  color: $text-color-secondary;

  &:hover,
  &.is-active {
    border-color: $color-primary-border;
    background: $color-primary-soft;
    color: $color-primary;
  }
}

.category-item__name {
  min-width: 0;
  flex: 1;
}

.category-item__count {
  padding: 1px 8px;
  background: $bg-color-card;
  color: $text-color-placeholder;
  font-size: 12px;
}

.toc-item {
  padding: 8px 0;
  color: $text-color-secondary;
  font-size: 13px;
  line-height: 1.6;

  &:hover {
    color: $color-primary;
  }

  &.level-3 {
    padding-left: 12px;
  }

  &.level-4 {
    padding-left: 24px;
  }
}

@media (max-width: 1200px) {
  .reader-layout {
    grid-template-columns: 1fr;
  }
}

// 小屏容器留白与列表页、首页保持一致：48px 侧边距在 390 视口只剩 342px 可读宽度
@media (max-width: $breakpoint-compact) {
  .content-reader-page {
    width: calc(100% - 24px);
    padding: 16px 0 40px;
  }
}

@media (max-width: $breakpoint-mobile-max) {
  .content-reader-page {
    padding: 12px 0 32px;
    gap: 12px;
  }

  .reader-breadcrumb {
    gap: 6px;
    font-size: 12px;
    // 面包屑最后一段是当前标题，长标题必须可换行，不能把整行撑出容器
    word-break: break-word;
  }

  .reader-article {
    padding: 0 0 22px;
    border-radius: 0;
  }

  .sidebar-card {
    border-left: 0;
    border-top: 1px solid var(--www-hairline, #e5e6eb);
    border-radius: 0;
    padding: 16px 0 0;
  }

  .reader-article__header h1 {
    font-size: 22px;
  }

  // 发布人 / 时间 / 阅读量：手机端由横排换行改为纵向三行，避免每条都被截断
  .reader-meta {
    flex-direction: column;
    gap: 6px;
    margin-top: 14px;
    padding: 12px;
  }

  .reader-content {
    font-size: 14px;

    :deep(h1) {
      font-size: 22px;
    }

    :deep(h2) {
      font-size: 19px;
    }

    :deep(h3) {
      font-size: 17px;
    }

    // 长链接与英文串在 375 视口会把正文撑出卡片
    :deep(a) {
      word-break: break-word;
    }

    :deep(pre) {
      padding: 12px;
      font-size: 13px;
    }

    :deep(th),
    :deep(td) {
      padding: 8px 10px;
      font-size: 13px;
    }
  }

  .reader-failed,
  .reader-empty {
    border-radius: 12px;
    padding: 36px 16px;
  }

  .reader-failed__actions {
    flex-direction: column;
    align-items: stretch;
  }

  // 分类与目录项是文字按钮，手机端补齐 44px 热区（视觉靠内边距撑开）
  .category-item {
    min-height: 44px;
  }

  .toc-item {
    min-height: 44px;
    padding: 10px 0;
  }
}

// ---- 打印样式 ----
@media print {
  .reader-breadcrumb,
  .reader-sidebar {
    display: none !important;
  }

  .reader-layout {
    display: block;
  }

  .reader-article {
    border: none;
    box-shadow: none;
    padding: 0;
  }

  .reader-content {
    font-size: 12pt;
    line-height: 1.8;
    color: #000;

    :deep(a) {
      color: #000;
      text-decoration: underline;
    }
  }
}
</style>
