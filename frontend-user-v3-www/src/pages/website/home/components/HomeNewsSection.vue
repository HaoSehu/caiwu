<template>
  <section class="news-section">
    <div class="container">
      <header class="news-section__head">
        <div class="news-section__head-copy">
          <p class="news-section__kicker">NEWS</p>
          <h2 class="news-section__title">资讯动态</h2>
          <p class="news-section__desc">行业动态、活动公告与产品发布。</p>
        </div>
        <router-link to="/notices" class="news-section__more">
          查看全部
          <chevron-right-icon />
        </router-link>
      </header>

      <div v-if="featuredNotice || newsListEntries.length" class="news-board">
        <button
          v-if="featuredNotice"
          type="button"
          class="news-feature"
          @click="openNotice(featuredNotice)"
        >
          <div class="news-feature__copy">
            <div class="news-feature__meta">
              <span class="news-feature__tag">公告</span>
              <time class="news-feature__date-text">{{
                formatNoticeDate(
                  featuredNotice.publish_at || featuredNotice.updated_at,
                )
              }}</time>
            </div>
            <strong class="news-feature__title">{{
              featuredNotice.title
            }}</strong>
            <p class="news-feature__summary">
              {{
                featuredNotice.summary ||
                featuredNotice.excerpt ||
                "点击查看完整内容。"
              }}
            </p>
            <span class="news-feature__cta">
              阅读全文
              <chevron-right-icon />
            </span>
          </div>

          <div
            class="news-feature__media"
            :class="{ 'has-cover': featuredNotice.cover_image }"
          >
            <img
              v-if="featuredNotice.cover_image"
              class="news-feature__cover-img"
              :src="featuredNotice.cover_image"
              :alt="featuredNotice.title"
              width="640"
              height="200"
              loading="lazy"
              decoding="async"
            />
            <img
              v-else
              class="news-feature__illustration"
              src="/img/illustrations/news/updates.webp"
              alt=""
              width="420"
              height="420"
              loading="lazy"
              decoding="async"
            />
          </div>
        </button>

        <div class="news-list">
          <div class="news-list__head">
            <strong>最新公告</strong>
            <span>{{ newsListEntries.length }} 条</span>
          </div>
          <button
            v-for="item in newsListEntries"
            :key="`list-${item.id}`"
            type="button"
            class="news-list__item"
            @click="openNotice(item)"
          >
            <time class="news-list__date">{{
              formatNoticeDate(item.publish_at || item.updated_at)
            }}</time>
            <span class="news-list__title">{{ item.title }}</span>
            <chevron-right-icon class="news-list__arrow" aria-hidden="true" />
          </button>
        </div>
      </div>

      <div
        v-if="!featuredNotice && !newsListEntries.length"
        class="news-section__empty"
      >
        暂无动态，您可以
        <router-link to="/notices" class="news-section__more"
          >查看全部公告</router-link
        >
      </div>

      <div v-if="promoEntries.length" class="news-promos">
        <button
          v-for="(promo, promoIndex) in promoEntries"
          :key="`promo-${promo.id}`"
          type="button"
          class="news-promo"
          @click="openNotice(promo)"
        >
          <span class="news-promo__media">
            <img
              :src="promoImage(promoIndex)"
              alt=""
              width="56"
              height="56"
              loading="lazy"
              decoding="async"
            />
          </span>
          <img
            class="news-promo__art"
            :src="promoImage(promoIndex)"
            alt=""
            aria-hidden="true"
            width="96"
            height="96"
            loading="lazy"
            decoding="async"
          />
          <span class="news-promo__body">
            <span class="news-promo__badge">推荐</span>
            <strong class="news-promo__title">{{ promo.title }}</strong>
            <p class="news-promo__desc">
              {{ promo.summary || promo.excerpt || "点击查看详细内容。" }}
            </p>
          </span>
          <chevron-right-icon class="news-promo__arrow" aria-hidden="true" />
        </button>
      </div>
    </div>
  </section>
</template>

<script setup>
import { computed } from "vue";
import { useRouter } from "vue-router";
import { ChevronRightIcon } from "tdesign-icons-vue-next";

const props = defineProps({
  notices: {
    type: Array,
    default: () => [],
  },
});

const router = useRouter();

const featuredNotice = computed(() => {
  return (
    props.notices.find((n) => n.is_pinned === 1) || props.notices[0] || null
  );
});

const PROMO_IMAGES = Object.freeze([
  "/img/illustrations/products/cloud-server.webp",
  "/img/illustrations/products/web-hosting.webp",
  "/img/illustrations/news/announcement.webp",
  "/img/illustrations/products/cdn.webp",
]);

function promoImage(index) {
  return PROMO_IMAGES[index % PROMO_IMAGES.length];
}

const promoEntries = computed(() => {
  const featuredId = featuredNotice.value?.id;
  return props.notices
    .filter(
      (n) =>
        n.is_recommended === 1 &&
        n.is_pinned !== 1 &&
        // 排除焦点大卡，避免同一条公告在焦点区与推荐横条重复展示
        n.id !== featuredId,
    )
    .slice(0, 4);
});

const newsListEntries = computed(() => {
  const usedIds = new Set([
    featuredNotice.value?.id,
    ...promoEntries.value.map((n) => n.id),
  ]);
  return props.notices
    .filter((n) => !usedIds.has(n.id))
    .sort((a, b) => {
      const da = a.publish_at || a.updated_at || "";
      const db = b.publish_at || b.updated_at || "";
      return da < db ? 1 : da > db ? -1 : 0; // Descending order for news list
    })
    .slice(0, 6);
});

function formatNoticeDate(value) {
  if (!value) return "--";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) {
    return String(value).split(" ")[0] || String(value);
  }
  const pad = (number) => String(number).padStart(2, "0");
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}`;
}

function openNotice(item) {
  if (!item?.id) {
    router.push("/notices");
    return;
  }
  router.push(`/notices/${item.id}`);
}
</script>

<style scoped lang="scss">
@use "@/assets/styles/variables" as *;

.container {
  @include site-container;
}

.news-section {
  position: relative;
  padding: 72px 0 48px;
  background: $bg-color-card;
}

.news-section__head {
  display: flex;
  align-items: flex-end;
  justify-content: space-between;
  gap: 24px;
  margin-bottom: 28px;
}

.news-section__head-copy {
  max-width: 640px;
}

.news-section__kicker {
  margin: 0 0 8px;
  color: $color-primary;
  font-size: 12px;
  font-weight: 600;
  letter-spacing: 0.12em;
}

.news-section__title {
  margin: 0;
  color: $text-color-heading;
  font-size: 28px;
  font-weight: 700;
  line-height: 1.3;
  letter-spacing: -0.01em;
}

.news-section__desc {
  margin: 8px 0 0;
  color: $text-color-secondary;
  font-size: 14px;
  line-height: 1.8;
}

.news-section__more {
  display: inline-flex;
  flex: 0 0 auto;
  align-items: center;
  gap: 4px;
  min-height: 44px;
  color: $color-primary;
  font-size: 13px;
  font-weight: 600;
  text-decoration: none;
}

.news-section__more .t-icon {
  font-size: 12px;
}

.news-section__empty {
  padding: 40px 0;
  color: $text-color-secondary;
  font-size: 13px;
  text-align: center;
}

.news-board {
  display: grid;
  grid-template-columns: minmax(0, 1.1fr) minmax(0, 0.9fr);
  gap: 20px;
  align-items: stretch;
  margin-bottom: 20px;
}

.news-feature {
  display: grid;
  grid-template-columns: minmax(0, 1fr) 44%;
  min-height: 300px;
  padding: 0;
  border: 0;
  border-radius: 12px;
  background: $bg-color-card;
  text-align: left;
  cursor: pointer;
  overflow: hidden;
  appearance: none;
  transition:
    border-color 0.22s cubic-bezier(0.22, 1, 0.36, 1),
    box-shadow 0.22s cubic-bezier(0.22, 1, 0.36, 1);
}

.news-feature:hover {
  box-shadow: 0 12px 28px rgba(15, 23, 42, 0.07);
}

.news-feature__copy {
  display: flex;
  flex-direction: column;
  justify-content: center;
  gap: 12px;
  min-width: 0;
  padding: 28px;
}

.news-feature__meta {
  display: flex;
  align-items: center;
  gap: 10px;
}

.news-feature__tag {
  padding: 2px 8px;
  border: 1px solid $color-primary-border;
  border-radius: 4px;
  color: $color-primary;
  font-size: 11px;
  font-weight: 600;
  line-height: 1.6;
}

.news-feature__date-text {
  color: $text-color-placeholder;
  font-size: 12px;
  font-variant-numeric: tabular-nums;
}

.news-feature__title {
  display: -webkit-box;
  overflow: hidden;
  color: $text-color-heading;
  font-size: 20px;
  font-weight: 600;
  line-height: 1.45;
  -webkit-box-orient: vertical;
  -webkit-line-clamp: 3;
  line-clamp: 3;
}

.news-feature__summary {
  display: -webkit-box;
  margin: 0;
  overflow: hidden;
  color: $text-color-secondary;
  font-size: 13px;
  line-height: 1.8;
  -webkit-box-orient: vertical;
  -webkit-line-clamp: 3;
  line-clamp: 3;
}

.news-feature__cta {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  color: $color-primary;
  font-size: 12px;
  font-weight: 600;
}

.news-feature__cta .t-icon {
  font-size: 11px;
}

.news-feature__media {
  position: relative;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 20px;
  border-left: 1px solid $border-color;
  background: linear-gradient(180deg, #f8fbff 0%, #eef5ff 100%);
  overflow: hidden;
}

.news-feature__media.has-cover {
  padding: 0;
  background: $bg-color-muted;
}

.news-feature__illustration {
  width: min(100%, 260px);
  height: auto;
  object-fit: contain;
}

.news-feature__cover-img {
  position: absolute;
  inset: 0;
  width: 100%;
  height: 100%;
  object-fit: cover;
}

.news-list {
  display: flex;
  flex-direction: column;
  min-width: 0;
  padding: 8px 20px;
  border: 0;
  border-radius: 12px;
  background: $bg-color-card;
}

.news-list__head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding: 12px 0;
  border-bottom: 1px solid $border-color;
}

.news-list__head strong {
  color: $text-color-heading;
  font-size: 14px;
  font-weight: 600;
}

.news-list__head span {
  color: $text-color-placeholder;
  font-size: 12px;
}

.news-list__item {
  display: grid;
  grid-template-columns: 88px minmax(0, 1fr) 16px;
  align-items: center;
  gap: 12px;
  min-height: 52px;
  padding: 12px 0;
  border: none;
  border-bottom: 1px solid $divider-color;
  background: transparent;
  text-align: left;
  cursor: pointer;
}

.news-list__item:last-child {
  border-bottom: none;
}

// 行分隔线只由条目自身 border-bottom 绘制，抵消全局 -list 的 border-top，保持 1px
.news-list__item + .news-list__item {
  border-top: 0;
}

.news-list__item:hover .news-list__title {
  color: $color-primary;
}

.news-list__date {
  color: $text-color-placeholder;
  font-size: 12px;
  font-variant-numeric: tabular-nums;
}

.news-list__title {
  overflow: hidden;
  color: $text-color-primary;
  font-size: 13px;
  line-height: 1.6;
  text-overflow: ellipsis;
  white-space: nowrap;
  transition: color 0.18s ease;
}

.news-list__arrow {
  color: $text-color-disabled;
  font-size: 12px;
}

.news-promos {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(240px, 1fr));
  gap: 12px;
}

.news-promo {
  position: relative;
  display: flex;
  align-items: flex-start;
  gap: 12px;
  padding: 18px;
  border: 0;
  border-radius: 12px;
  background: $color-primary-soft;
  text-align: left;
  cursor: pointer;
  appearance: none;
  overflow: hidden;
  transition:
    border-color 0.22s cubic-bezier(0.22, 1, 0.36, 1),
    box-shadow 0.22s cubic-bezier(0.22, 1, 0.36, 1);
}

// 只有一条推荐时卡片会铺满整行，用更大的 3D 图补足右侧空间
.news-promo:only-child {
  padding-right: 150px;
}

.news-promo:only-child .news-promo__media {
  display: none;
}

.news-promo__art {
  display: none;
}

.news-promo:only-child .news-promo__art {
  position: absolute;
  top: 50%;
  right: 56px;
  display: block;
  width: 96px;
  height: 96px;
  object-fit: contain;
  opacity: 0.55;
  transform: translateY(-50%);
  pointer-events: none;
}

.news-promo:hover {
  box-shadow: 0 10px 24px rgba(15, 23, 42, 0.06);
}

.news-promo__media {
  display: flex;
  flex: 0 0 auto;
  align-items: center;
  justify-content: center;
  width: 56px;
  height: 56px;
}

.news-promo__media img {
  width: 46px;
  height: 46px;
  object-fit: contain;
}

.news-promo__body {
  flex: 1;
  min-width: 0;
}

.news-promo__badge {
  display: block;
  margin-bottom: 3px;
  color: $color-primary;
  font-size: 10px;
  font-weight: 600;
  letter-spacing: 0.06em;
}

.news-promo__title {
  display: -webkit-box;
  overflow: hidden;
  color: $text-color-heading;
  font-size: 14px;
  font-weight: 600;
  line-height: 1.45;
  -webkit-box-orient: vertical;
  -webkit-line-clamp: 2;
  line-clamp: 2;
}

.news-promo__desc {
  display: -webkit-box;
  margin: 4px 0 0;
  overflow: hidden;
  color: $text-color-secondary;
  font-size: 12px;
  line-height: 1.6;
  -webkit-box-orient: vertical;
  -webkit-line-clamp: 2;
  line-clamp: 2;
}

.news-promo__arrow {
  flex: 0 0 auto;
  margin-top: 4px;
  color: $text-color-placeholder;
  font-size: 12px;
}

@media (max-width: $breakpoint-wide) {
  .news-board {
    grid-template-columns: minmax(0, 1fr);
  }

}

@media (max-width: $breakpoint-nav) {
  .news-section {
    padding: 48px 0 36px;
  }

  .news-section__head {
    align-items: flex-start;
    flex-direction: column;
    gap: 10px;
  }
}

@media (max-width: $breakpoint-compact) {
  .news-section__title {
    font-size: 22px;
  }

  .news-feature {
    grid-template-columns: minmax(0, 1fr);
  }

  .news-feature__media {
    min-height: 220px;
    border-top: 0;
    border-left: none;
  }

  .news-promos {
    grid-template-columns: minmax(0, 1fr);
  }
}

@media (max-width: $breakpoint-mobile-max) {
  .container {
    width: calc(100% - 24px);
  }

  .news-section {
    padding: 40px 0 32px;
  }

  .news-section__head {
    margin-bottom: 20px;
  }

  .news-section__title {
    font-size: 22px;
  }

  .news-section__desc {
    font-size: 13px;
    line-height: 1.7;
  }

  .news-board {
    gap: 12px;
    margin-bottom: 12px;
  }

  .news-feature__copy {
    padding: 20px;
  }

  .news-feature__title {
    font-size: 18px;
  }

  .news-feature__media {
    min-height: 0;
    padding: 16px;
  }

  .news-feature__illustration {
    width: min(100%, 200px);
  }

  .news-list {
    padding: 6px 16px;
  }

  .news-list__item {
    grid-template-columns: 78px minmax(0, 1fr) 14px;
    min-height: 48px;
  }

  .news-list__title {
    display: -webkit-box;
    overflow: hidden;
    -webkit-box-orient: vertical;
    -webkit-line-clamp: 2;
    line-clamp: 2;
    white-space: normal;
  }

  .news-promo {
    padding: 16px;
  }

  .news-promo:only-child {
    padding-right: 16px;
  }

  .news-promo:only-child .news-promo__media {
    display: flex;
  }

  .news-promo:only-child .news-promo__art {
    display: none;
  }
}
</style>
