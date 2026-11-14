<template>
  <div class="website-layout">
    <a class="skip-to-content" href="#main-content">跳到主内容</a>
    <header
      class="site-header"
      :class="{ scrolled: headerScrolled }"
      @keydown.esc="closeMegaMenu"
    >
      <div class="container header-bar">
        <router-link to="/" class="logo" :aria-label="appStore.siteName">
          <img
            :src="logoSrc"
            :alt="appStore.siteName"
            class="logo-image"
            width="148"
            height="32"
            loading="eager"
            decoding="async"
            @error="handleLogoError"
          />
          <span v-if="logoLoadFailed" class="logo-fallback">{{
            appStore.siteName
          }}</span>
        </router-link>

        <nav
          class="main-nav"
          @mouseleave="scheduleCloseMegaMenu()"
          aria-label="主导航"
        >
          <router-link
            v-for="item in navigationItems"
            :key="item.to"
            :to="item.to"
            class="main-nav__link"
            :class="{
              'is-active': isNavActive(item),
              'is-menu-open': item.menuId && activeMenuId === item.menuId,
            }"
            @mouseenter="handleNavHover(item)"
            @focus="item.menuId && canHoverMegaMenu && openMegaMenu(item.menuId)"
            :aria-haspopup="item.menuId ? 'true' : undefined"
            :aria-expanded="
              item.menuId ? activeMenuId === item.menuId : undefined
            "
            :aria-controls="item.menuId ? 'mega-menu' : undefined"
          >
            <span>{{ item.label }}</span>
            <chevron-down-icon v-if="item.menuId" class="main-nav__arrow" />
          </router-link>
        </nav>

        <transition name="mega-menu">
          <div
            v-if="activeMenuId"
            id="mega-menu"
            class="mega-menu"
            @mouseenter="keepMegaMenu()"
            @mouseleave="scheduleCloseMegaMenu()"
          >
            <div class="mega-menu__inner container">
              <template v-if="activeMenuId === 'products'">
                <!-- 参考站结构：左侧一段说明（固定窄列）+ 右侧「tab + 4 列分组」，每列可竖向堆叠多个条目 -->
                <div class="mega-menu__intro">
                  <p class="mega-menu__intro-title">
                    {{ productMegaIntro.title }}
                  </p>
                  <p class="mega-menu__intro-desc">
                    {{ productMegaIntro.desc }}
                  </p>
                </div>
                <div class="mega-menu__panel">
                  <!-- 右侧顶部 tab：云计算 = 机器类产品目录；短信服务 = 独立售卖形态（资源包 + 按量），
                       售卖链路完全不同，混在同一排条目里会让访客以为短信也是配置器产品 -->
                  <div class="mega-tabs" role="group" aria-label="服务大类">
                    <button
                      v-for="tab in PRODUCT_MEGA_TABS"
                      :key="tab.value"
                      type="button"
                      class="mega-tab"
                      :class="{ 'is-active': productMegaTab === tab.value }"
                      :aria-pressed="productMegaTab === tab.value"
                      @click="productMegaTab = tab.value"
                    >
                      {{ tab.label }}
                    </button>
                  </div>

                  <template v-if="productMegaTab === 'sms'">
                    <div
                      v-if="smsMegaColumns.length"
                      class="mega-menu__columns"
                      role="group"
                      aria-label="短信资源包"
                    >
                      <div
                        v-for="item in smsMegaColumns"
                        :key="item.key"
                        class="mega-col"
                      >
                        <router-link :to="item.to" class="mega-item">
                          <span class="mega-item__title">{{ item.title }}</span>
                          <span v-if="item.desc" class="mega-item__desc">{{
                            item.desc
                          }}</span>
                        </router-link>
                      </div>
                    </div>
                    <div v-else class="mega-menu__empty">
                      {{ navSmsLoading ? "加载中…" : "暂无在售短信资源包" }}
                    </div>
                  </template>

                  <div
                    v-else-if="productMegaColumns.length"
                    class="mega-menu__columns"
                    role="group"
                    aria-label="产品类型"
                  >
                    <div
                      v-for="col in productMegaColumns"
                      :key="col.key"
                      class="mega-col"
                    >
                      <button
                        type="button"
                        class="mega-item"
                        @click="openProductType(col.value)"
                      >
                        <span class="mega-item__title">{{ col.title }}</span>
                        <span v-if="col.desc" class="mega-item__desc">{{
                          col.desc
                        }}</span>
                      </button>
                    </div>
                  </div>

                  <div v-else class="mega-menu__empty">
                    {{ navLoading ? "加载中…" : "暂无产品分类" }}
                  </div>
                </div>
              </template>

              <template v-else-if="activeMenuId === 'notices'">
                <div class="mega-menu__intro">
                  <p class="mega-menu__intro-title">公告与平台动态</p>
                  <p class="mega-menu__intro-desc">
                    查看产品动态与平台公告，了解服务能力与联系方式，随时获取支持。
                  </p>
                </div>
                <div
                  v-if="noticeMegaColumns.length"
                  class="mega-menu__columns"
                  role="group"
                  aria-label="最新公告"
                >
                  <div
                    v-for="(col, index) in noticeMegaColumns"
                    :key="`notice-col-${index}`"
                    class="mega-col"
                  >
                    <router-link
                      v-for="item in col"
                      :key="item.id"
                      :to="item.to"
                      :title="item.title"
                      class="mega-item"
                    >
                      <span class="mega-item__title">{{ item.title }}</span>
                      <span v-if="item.desc" class="mega-item__desc">{{
                        item.desc
                      }}</span>
                    </router-link>
                  </div>
                </div>
                <div v-else class="mega-menu__empty">
                  {{ navNoticesLoading ? "加载中…" : "暂无公告" }}
                </div>
              </template>

              <template v-else-if="activeMenuId === 'help'">
                <div class="mega-menu__intro">
                  <p class="mega-menu__intro-title">
                    文档、下载、服务保障与购买指引
                  </p>
                  <p class="mega-menu__intro-desc">
                    提供帮助文档、工具下载与购买指引，配合工单与文档支持，让问题反馈和处理进度更清晰。
                  </p>
                </div>
                <div
                  v-if="helpMegaColumns.length"
                  class="mega-menu__columns"
                  role="group"
                  aria-label="帮助文档"
                >
                  <div
                    v-for="(col, index) in helpMegaColumns"
                    :key="`help-col-${index}`"
                    class="mega-col"
                  >
                    <router-link
                      v-for="item in col"
                      :key="item.id"
                      :to="item.to"
                      :title="item.title"
                      class="mega-item"
                    >
                      <span class="mega-item__title">{{ item.title }}</span>
                      <span v-if="item.desc" class="mega-item__desc">{{
                        item.desc
                      }}</span>
                    </router-link>
                  </div>
                </div>
                <div v-else class="mega-menu__empty">
                  {{ navHelpLoading ? "加载中…" : "暂无文档" }}
                </div>
              </template>

              <template v-else-if="activeMenuId === 'about'">
                <div class="mega-menu__intro">
                  <p class="mega-menu__intro-title">
                    了解平台动态、资质与服务能力
                  </p>
                  <p class="mega-menu__intro-desc">
                    查看产品动态与平台公告，了解服务能力与联系方式，随时获取支持。
                  </p>
                </div>
                <div
                  class="mega-menu__columns"
                  role="group"
                  aria-label="关于与支持"
                >
                  <div
                    v-for="link in aboutQuickLinks"
                    :key="link.to"
                    class="mega-col"
                  >
                    <a
                      v-if="isConsolePath(link.to)"
                      :href="consoleUrl(link.to)"
                      class="mega-item"
                    >
                      <span class="mega-item__title">{{ link.title }}</span>
                      <span v-if="link.desc" class="mega-item__desc">{{
                        link.desc
                      }}</span>
                    </a>
                    <router-link v-else :to="link.to" class="mega-item">
                      <span class="mega-item__title">{{ link.title }}</span>
                      <span v-if="link.desc" class="mega-item__desc">{{
                        link.desc
                      }}</span>
                    </router-link>
                  </div>
                </div>
              </template>
            </div>
          </div>
        </transition>

        <div class="header-actions">
          <div
            v-if="userStore.isLoggedIn"
            ref="userMenuTriggerRef"
            class="user-menu"
          >
            <button
              type="button"
              class="header-user-trigger"
              :class="{ 'is-active': userMenuOpen }"
              aria-label="用户菜单"
              :aria-expanded="userMenuOpen"
              @click="toggleUserMenu"
            >
              <span class="user-avatar-initial">{{ userAvatarInitial }}</span>
              <span class="header-user-name">{{ userDisplayName }}</span>
              <chevron-down-icon class="header-user-arrow" />
            </button>
            <transition name="user-menu-fade">
              <div v-if="userMenuOpen" class="user-menu-panel" role="menu">
                <button
                  type="button"
                  role="menuitem"
                  class="user-menu-item"
                  @click="onUserMenuCommand(consoleUrl('/client/dashboard'))"
                >
                  <desktop-icon />控制台
                </button>
                <button
                  type="button"
                  role="menuitem"
                  class="user-menu-item"
                  @click="onUserMenuCommand(consoleUrl('/client/services'))"
                >
                  <server-icon />我的服务
                </button>
                <div class="user-menu-divider"></div>
                <button
                  type="button"
                  role="menuitem"
                  class="user-menu-item"
                  @click="onUserMenuCommand(consoleUrl('/client/profile'))"
                >
                  <user-icon />个人资料
                </button>
                <button
                  type="button"
                  role="menuitem"
                  class="user-menu-item"
                  @click="onUserMenuCommand(consoleUrl('/client/recharge'))"
                >
                  <wallet-icon />账户充值
                </button>
                <div class="user-menu-divider"></div>
                <button
                  type="button"
                  role="menuitem"
                  class="user-menu-item is-danger"
                  @click="onUserMenuCommand('logout')"
                >
                  <close-circle-icon />退出登录
                </button>
              </div>
            </transition>
          </div>
          <template v-if="!userStore.isLoggedIn">
            <a :href="consoleUrl('/client/login')" class="header-link">登录</a>
            <a :href="consoleUrl('/client/register')" class="header-register"
              >免费注册</a
            >
          </template>
        </div>

        <div
          v-if="userStore.isLoggedIn"
          ref="mobileUserMenuTriggerRef"
          class="mobile-user-menu"
        >
          <button
            type="button"
            class="mobile-user-icon is-avatar"
            aria-label="用户菜单"
            :aria-expanded="mobileUserMenuOpen"
            @click="toggleMobileUserMenu"
          >
            <span class="user-avatar-initial">{{ userAvatarInitial }}</span>
          </button>
          <transition name="user-menu-fade">
            <div v-if="mobileUserMenuOpen" class="user-menu-panel" role="menu">
              <button
                type="button"
                role="menuitem"
                class="user-menu-item"
                @click="onUserMenuCommand(consoleUrl('/client/dashboard'))"
              >
                <desktop-icon />控制台
              </button>
              <button
                type="button"
                role="menuitem"
                class="user-menu-item"
                @click="onUserMenuCommand(consoleUrl('/client/services'))"
              >
                <server-icon />我的服务
              </button>
              <div class="user-menu-divider"></div>
              <button
                type="button"
                role="menuitem"
                class="user-menu-item"
                @click="onUserMenuCommand(consoleUrl('/client/profile'))"
              >
                <user-icon />个人资料
              </button>
              <button
                type="button"
                role="menuitem"
                class="user-menu-item"
                @click="onUserMenuCommand(consoleUrl('/client/recharge'))"
              >
                <wallet-icon />账户充值
              </button>
              <div class="user-menu-divider"></div>
              <button
                type="button"
                role="menuitem"
                class="user-menu-item is-danger"
                @click="onUserMenuCommand('logout')"
              >
                <close-circle-icon />退出登录
              </button>
            </div>
          </transition>
        </div>
        <a v-else :href="consoleUrl('/client/login')" class="mobile-user-icon">
          <user-icon size="20px" />
        </a>
        <button
          ref="mobileMenuToggleRef"
          type="button"
          class="mobile-menu-toggle"
          :class="{ 'is-open': mobileNavVisible }"
          :aria-label="mobileNavVisible ? '关闭菜单' : '打开菜单'"
          :aria-expanded="mobileNavVisible"
          aria-controls="mobile-menu-panel"
          @click="mobileNavVisible = !mobileNavVisible"
        >
          <span class="hamburger">
            <span class="hamburger-line" />
            <span class="hamburger-line" />
            <span class="hamburger-line" />
          </span>
        </button>
      </div>
    </header>

    <transition name="mobile-menu-mask">
      <div
        v-if="isMobile && mobileNavVisible"
        class="mobile-menu-mask"
        aria-hidden="true"
        @click="mobileNavVisible = false"
      />
    </transition>

    <transition name="mobile-menu-panel">
      <div
        v-if="isMobile && mobileNavVisible"
        id="mobile-menu-panel"
        class="mobile-menu-panel"
        role="dialog"
        aria-modal="true"
        aria-label="移动端菜单"
        @keydown.esc="closeMobileMenu"
      >
        <div class="mobile-menu-two-col">
          <div class="mobile-menu-col mobile-menu-col--left">
            <template
              v-for="item in navigationItems"
              :key="`mobile-${item.to}`"
            >
              <button
                v-if="item.menuId"
                type="button"
                class="mobile-first-level-item"
                :class="{ active: mobileActiveFirstLevel === item.menuId }"
                @click="mobileActiveFirstLevel = item.menuId"
              >
                <span class="mobile-first-level-label">{{ item.label }}</span>
              </button>
              <router-link
                v-else
                :to="item.to"
                class="mobile-first-level-item"
                :class="{ active: isMobileMenuNavActive(item) }"
                @click="mobileNavVisible = false"
              >
                <span class="mobile-first-level-label">{{ item.label }}</span>
              </router-link>
            </template>
            <div class="mobile-left-bottom">
              <template v-if="userStore.isLoggedIn">
                <a
                  :href="consoleUrl('/client/dashboard')"
                  class="mobile-left-login-btn"
                  >控制台</a
                >
              </template>
              <template v-else>
                <a
                  :href="consoleUrl('/client/login')"
                  class="mobile-left-login-btn"
                  >登录 / 注册</a
                >
              </template>
            </div>
          </div>

          <div class="mobile-menu-col mobile-menu-col--right">
            <template v-if="mobileActiveFirstLevel === 'products'">
              <template v-if="navProductTypes.length">
                <div class="mobile-menu-section-label">产品目录</div>
                <div
                  v-for="type in navProductTypes"
                  :key="`m-type-${type.value}`"
                  class="mobile-second-group"
                >
                  <button
                    type="button"
                    class="mobile-second-level-item"
                    @click="openProductType(type.value)"
                  >
                    <span class="mobile-second-level-label">{{
                      type.label
                    }}</span>
                    <span class="mobile-second-level-right">
                      <span class="mobile-second-level-count"
                        >{{ type.product_count }} 款</span
                      >
                      <svg
                        class="mobile-second-level-arrow is-nav"
                        viewBox="0 0 10 6"
                        fill="none"
                        width="10"
                        height="6"
                        aria-hidden="true"
                      >
                        <path
                          d="M1 1l4 4 4-4"
                          stroke="currentColor"
                          stroke-width="1.5"
                          stroke-linecap="round"
                          stroke-linejoin="round"
                        />
                      </svg>
                    </span>
                  </button>
                </div>
              </template>
              <div v-else-if="navLoading" class="mobile-menu-loading">
                加载中…
              </div>
              <div v-else class="mobile-menu-empty">暂无产品分类</div>
            </template>

            <template v-else-if="mobileActiveFirstLevel === 'notices'">
              <template v-if="navNoticesCategories.length">
                <div
                  v-for="cat in navNoticesCategories"
                  :key="`m-ncat-${cat.label}`"
                  class="mobile-second-group"
                >
                  <button
                    type="button"
                    class="mobile-second-level-item"
                    :class="{ active: navNoticesActiveCategory === cat.label }"
                    @click="navNoticesActivateCategory(cat.label)"
                  >
                    <span class="mobile-second-level-label">{{
                      cat.label
                    }}</span>
                    <span class="mobile-second-level-right">
                      <svg
                        class="mobile-second-level-arrow"
                        :class="{
                          expanded: navNoticesActiveCategory === cat.label,
                        }"
                        viewBox="0 0 10 6"
                        fill="none"
                        width="10"
                        height="6"
                        aria-hidden="true"
                      >
                        <path
                          d="M1 1l4 4 4-4"
                          stroke="currentColor"
                          stroke-width="1.5"
                          stroke-linecap="round"
                          stroke-linejoin="round"
                        />
                      </svg>
                    </span>
                  </button>
                  <div
                    v-if="
                      navNoticesActiveCategory === cat.label &&
                      navNoticesFiltered.length
                    "
                    class="mobile-third-level-list"
                  >
                    <router-link
                      v-for="item in navNoticesFiltered"
                      :key="`m-ni-${item.id}`"
                      :to="`/notices/${item.id}`"
                      class="mobile-third-level-item"
                      @click="closeMobileMenu()"
                    >
                      {{ item.title }}
                    </router-link>
                  </div>
                </div>
                <router-link
                  to="/notices"
                  class="mobile-view-all"
                  @click="closeMobileMenu()"
                  >查看全部公告 →</router-link
                >
              </template>
              <div v-else-if="navNoticesLoading" class="mobile-menu-loading">
                加载中…
              </div>
              <div v-else class="mobile-menu-empty">暂无公告</div>
            </template>

            <template v-else-if="mobileActiveFirstLevel === 'help'">
              <template v-if="navHelpCategories.length">
                <div
                  v-for="cat in navHelpCategories"
                  :key="`m-hcat-${cat.label}`"
                  class="mobile-second-group"
                >
                  <button
                    type="button"
                    class="mobile-second-level-item"
                    :class="{ active: navHelpActiveCategory === cat.label }"
                    @click="navHelpActivateCategory(cat.label)"
                  >
                    <span class="mobile-second-level-label">{{
                      cat.label
                    }}</span>
                    <span class="mobile-second-level-right">
                      <svg
                        class="mobile-second-level-arrow"
                        :class="{
                          expanded: navHelpActiveCategory === cat.label,
                        }"
                        viewBox="0 0 10 6"
                        fill="none"
                        width="10"
                        height="6"
                        aria-hidden="true"
                      >
                        <path
                          d="M1 1l4 4 4-4"
                          stroke="currentColor"
                          stroke-width="1.5"
                          stroke-linecap="round"
                          stroke-linejoin="round"
                        />
                      </svg>
                    </span>
                  </button>
                  <div
                    v-if="
                      navHelpActiveCategory === cat.label &&
                      navHelpFiltered.length
                    "
                    class="mobile-third-level-list"
                  >
                    <router-link
                      v-for="item in navHelpFiltered"
                      :key="`m-hi-${item.id}`"
                      :to="`/help/${item.id}`"
                      class="mobile-third-level-item"
                      @click="closeMobileMenu()"
                    >
                      {{ item.title }}
                    </router-link>
                  </div>
                </div>
                <router-link
                  to="/help"
                  class="mobile-view-all"
                  @click="closeMobileMenu()"
                  >查看全部文档 →</router-link
                >
              </template>
              <div v-else-if="navHelpLoading" class="mobile-menu-loading">
                加载中…
              </div>
              <div v-else class="mobile-menu-empty">暂无文档</div>
            </template>

            <template v-else-if="mobileActiveFirstLevel === 'about'">
              <template
                v-for="link in aboutQuickLinks"
                :key="`m-about-${link.to}`"
              >
                <a
                  v-if="isConsolePath(link.to)"
                  :href="consoleUrl(link.to)"
                  class="mobile-third-level-item mobile-third-level-item--link"
                >
                  {{ link.title }}
                </a>
                <router-link
                  v-else
                  :to="link.to"
                  class="mobile-third-level-item mobile-third-level-item--link"
                  @click="closeMobileMenu()"
                >
                  {{ link.title }}
                </router-link>
              </template>
            </template>
          </div>
        </div>
      </div>
    </transition>

    <!-- tabindex="-1" 让 main 可被脚本聚焦：路由切换后把焦点移入主内容，读屏与键盘用户不必从头重走导航 -->
    <main id="main-content" class="site-main" tabindex="-1">
      <router-view v-slot="{ Component }">
        <transition name="page-fade" mode="out-in">
          <component :is="Component" />
        </transition>
      </router-view>
    </main>

    <WebsiteFooter />
  </div>
</template>

<script setup>
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import {
  ChevronDownIcon,
  CloseCircleIcon,
  DesktopIcon,
  ServerIcon,
  UserIcon,
  WalletIcon,
} from "tdesign-icons-vue-next";
import { useAppStore } from "@/app/stores/app";
import { useUserStore } from "@/app/stores/user";
import { buildConsoleUrl, isConsolePath } from "@/utils/consoleUrl";
import {
  buildWebsiteProductGroupPath,
  buildWebsiteSmsPackagePath,
} from "@/utils/productRoute";
import WebsiteFooter from "./components/WebsiteFooter.vue";
import { useUserMenu } from "./composables/useUserMenu";
import { useMegaMenu } from "./composables/useMegaMenu";
import { useMobileNav } from "./composables/useMobileNav";
import { useHeaderScroll } from "./composables/useHeaderScroll";
import {
  navigationItems,
  aboutQuickLinks,
} from "./navigationData";
import { useNavProductMenu } from "./useNavProductMenu";
import { useNavContentMenu } from "./useNavContentMenu";
import { useNavSmsMenu } from "./useNavSmsMenu";

const route = useRoute();
const router = useRouter();
const appStore = useAppStore();
const userStore = useUserStore();

// 登录态恢复放到 onMounted，避免 setup 顶层产生路由跳转副作用
// 跨端口登录传递仍走 query _token（与控制台 v4-console 约定保持一致），收到后立即持久化并从 URL 剥离
onMounted(() => {
  // 仅在本地已有 token 时才拉取用户信息，避免未登录时触发 401
  userStore.fetchUserInfo().catch(() => {});
});

const navProductMenu = useNavProductMenu();
const {
  productTypes: navProductTypes,
  getGroupsForType: navGetGroupsForType,
  loading: navLoading,
  loadGroupsForType: navLoadGroupsForType,
  init: navProductInit,
} = navProductMenu;
const navNoticesMenu = useNavContentMenu("notice");
const {
  items: navNoticesItems,
  loading: navNoticesLoading,
  categories: navNoticesCategories,
  activeCategory: navNoticesActiveCategory,
  filteredItems: navNoticesFiltered,
  activateCategory: navNoticesActivateCategory,
} = navNoticesMenu;
const navHelpMenu = useNavContentMenu("help");
const {
  items: navHelpItems,
  loading: navHelpLoading,
  categories: navHelpCategories,
  activeCategory: navHelpActiveCategory,
  filteredItems: navHelpFiltered,
  activateCategory: navHelpActivateCategory,
} = navHelpMenu;

// 「产品」下拉的短信 tab：公开货架，切到该 tab 才拉一次
const navSmsMenu = useNavSmsMenu();
const {
  items: navSmsItems,
  loading: navSmsLoading,
  init: navSmsInit,
} = navSmsMenu;

// 按行优先填满 4 列：条目少时（比如帮助只有 4 篇）也能一行铺满，
// 不会出现「只有前两列有内容、右边空一大片」的失衡。
const MEGA_MAX_ITEMS = 8;
const MEGA_MAX_COLUMNS = 4;

// 「产品」下拉右侧顶部的 tab：云计算（机器类产品目录）与短信服务（资源包 + 按量）。
// 左侧说明文案跟随 tab 切换，避免出现「标题写着云服务器、下面列的却是短信资源包」的错位。
const PRODUCT_MEGA_TABS = [
  {
    value: "cloud",
    label: "云计算",
    title: "量身定制场景化的服务器租用方案",
    desc: "主流服务器配置，可根据客户行业和业务特点、需求及预算，个性化选择云服务器、游戏云、云电脑与裸金属产品。",
  },
  {
    value: "sms",
    label: "短信服务",
    title: "按条计费的短信发送能力",
    desc: "购买资源包后即可通过控制台或开放 API 发送业务短信，先扣资源包，不足部分按量从余额扣费。",
  },
];

const productMegaTab = ref(PRODUCT_MEGA_TABS[0].value);
const productMegaIntro = computed(
  () =>
    PRODUCT_MEGA_TABS.find((tab) => tab.value === productMegaTab.value) ||
    PRODUCT_MEGA_TABS[0],
);

const productMegaColumns = computed(() =>
  navProductTypes.value.map((type) => ({
    key: type.value,
    value: type.value,
    title: type.label,
    desc: [
      type.product_count ? `${type.product_count} 款在售` : "",
      type.group_count ? `${type.group_count} 个规格分组` : "",
    ]
      .filter(Boolean)
      .join(" · "),
  })),
);

// 短信 tab 的条目：一个资源包一行，路径统一为 /products/sms/{code}
const smsMegaColumns = computed(() =>
  navSmsItems.value.map((sku) => ({
    key: sku.code,
    to: buildWebsiteSmsPackagePath(sku.code),
    title: sku.name || `${sku.count} 条短信包`,
    desc: [
      sku.count ? `${sku.count.toLocaleString()} 条` : "",
      sku.valid_days ? `有效期 ${sku.valid_days} 天` : "",
      sku.price ? `¥${sku.price}` : "",
    ]
      .filter(Boolean)
      .join(" · "),
  })),
);

// 只在「产品」下拉且停在短信 tab 时才拉货架：tab 选择会跨次打开保留，
// 因此不能只看 tab 变化，菜单被重新打开时也要补一次初始化。

function distributeMegaColumns(entries) {
  const limited = entries.slice(0, MEGA_MAX_ITEMS);
  const columnCount = Math.min(MEGA_MAX_COLUMNS, limited.length);
  if (!columnCount) return [];
  const columns = Array.from({ length: columnCount }, () => []);
  limited.forEach((entry, index) => {
    columns[index % columnCount].push(entry);
  });
  return columns;
}

const noticeMegaColumns = computed(() =>
  distributeMegaColumns(
    navNoticesItems.value.map((item) => ({
      id: item.id,
      to: `/notices/${item.id}`,
      title: item.title,
      desc: item.summary || formatDate(item.publish_at),
    })),
  ),
);

const helpMegaColumns = computed(() =>
  distributeMegaColumns(
    navHelpItems.value.map((item) => ({
      id: item.id,
      to: `/help/${item.id}`,
      title: item.title,
      desc: item.summary || formatDate(item.publish_at),
    })),
  ),
);

const logoLoadFailed = ref(false);

// mega menu 依赖 hover/focus 悬停语义，仅在具备鼠标悬停能力的设备启用：
// 触屏设备（hover: none）tap 一级导航会同时触发 mouseenter/focus 与路由跳转，
// 弹层与跳转叠加行为混乱，此时直接跳转列表页（993~1180 平板区间同样受益）
const canHoverMegaMenu =
  typeof window === "undefined"
    ? false
    : Boolean(
        window.matchMedia?.("(hover: hover) and (pointer: fine)")?.matches,
      );

// 用户菜单：桌面下拉 + 移动端用户入口
const {
  userAvatarInitial,
  userDisplayName,
  userMenuOpen,
  mobileUserMenuOpen,
  userMenuTriggerRef,
  mobileUserMenuTriggerRef,
  toggleUserMenu,
  toggleMobileUserMenu,
  onUserMenuCommand,
  closeUserMenusOnOutside,
  closeUserMenusOnEscape,
} = useUserMenu(userStore);

// mega menu：只负责开合与计时，弹层内容仍由两个 nav menu 提供
const {
  activeMenuId,
  openMegaMenu,
  closeMegaMenu,
  handleNavHover,
  keepMegaMenu,
  scheduleCloseMegaMenu,
  clearMegaMenuTimers,
} = useMegaMenu({
  canHoverMegaMenu,
  initProducts: navProductInit,
  initNotices: navNoticesMenu.init,
  initHelp: navHelpMenu.init,
});

// 短信 tab 的货架按需加载：openMegaMenu 只认 products/notices/help 三个菜单，
// 短信数据挂在产品菜单内部，故在这里跟 tab 与菜单开合一起判断。
watch(
  [activeMenuId, productMegaTab],
  ([menuId, tab]) => {
    if (menuId === "products" && tab === "sms") {
      navSmsInit();
    }
  },
  { immediate: true },
);

// 移动端抽屉：可见性、二级展开态、焦点陷阱与滚动锁
const {
  mobileNavVisible,
  mobileActiveFirstLevel,
  mobileExpandedType,
  mobileMenuToggleRef,
  closeMobileMenu,
  isMobileMenuNavActive,
  handleMobileMenuKeydown,
} = useMobileNav({
  initProducts: navProductInit,
  initNotices: navNoticesMenu.init,
  initHelp: navHelpMenu.init,
  isNavItemActive: isNavActive,
});

// 头部滚动状态与响应式断点
const { isMobile, headerScrolled, handleScroll, handleResize, disposeHeaderScroll } =
  useHeaderScroll({ closeMobileMenu, closeMegaMenu });

function resolveGroupPath(group) {
  return buildWebsiteProductGroupPath({
    // 类型段只输出业务英文代号（cloud_server 等），不再回退旧代号
    typeId: group.product_type,
    groupId: group.id,
  });
}

// 产品导航只列到「产品类型」：点进去自动落到该类型的第一个地区配置页
// （地区/可用区在配置页里选，不在导航里逐条铺开）
async function openProductType(typeValue) {
  const value = String(typeValue || "");
  if (!value) return;

  await navLoadGroupsForType(value);
  const groups = navGetGroupsForType(value);
  const target = groups.length ? resolveGroupPath(groups[0]) : "/products";

  closeMobileMenu();
  closeMegaMenu();
  await router.push(target);
}

function formatDate(value) {
  if (!value) return "";
  const str = String(value);
  return str.slice(0, 10);
}

// 优先使用站点品牌配置的 logo（管理端可上传），失败时模板回退到文字标识
const logoSrc = computed(() => appStore.siteLogo);

function consoleUrl(path) {
  return buildConsoleUrl(path);
}

function isNavActive(item) {
  if (item.menuId === "products" && route.meta?.seoLanding) {
    return true;
  }
  return item.match.includes(route.name);
}

function handleLogoError() {
  logoLoadFailed.value = true;
}

watch(
  () => route.path,
  () => {
    closeMobileMenu();
    activeMenuId.value = null;
    mobileExpandedType.value = "";
    // 仅路径切换时转移焦点；改 query（分页/筛选）不动焦点，避免打断当前操作。
    // 带 hash 的跳转交给浏览器定位锚点，不抢焦点。
    if (route.hash) return;
    nextTick(() => {
      document.getElementById("main-content")?.focus({ preventScroll: true });
    });
  },
);

onMounted(() => {
  handleScroll();
  handleResize();
  window.addEventListener("scroll", handleScroll, { passive: true });
  window.addEventListener("resize", handleResize, { passive: true });
  document.addEventListener("pointerdown", closeUserMenusOnOutside);
  document.addEventListener("keydown", closeUserMenusOnEscape);
  document.addEventListener("keydown", handleMobileMenuKeydown);
});

onBeforeUnmount(() => {
  window.removeEventListener("scroll", handleScroll);
  window.removeEventListener("resize", handleResize);
  document.removeEventListener("pointerdown", closeUserMenusOnOutside);
  document.removeEventListener("keydown", closeUserMenusOnEscape);
  document.removeEventListener("keydown", handleMobileMenuKeydown);
  disposeHeaderScroll();
  document.body.style.overflow = "";
  clearMegaMenuTimers();
});
</script>

<style scoped lang="scss" src="./WebsiteLayout.scss">
</style>
