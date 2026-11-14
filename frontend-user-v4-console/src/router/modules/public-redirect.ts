import { defineComponent, h } from 'vue';
import type { RouteRecordRaw } from 'vue-router';

import { resolvePublicSiteOrigin } from '@/utils/publicSite';

function openPublicSitePath(path: string) {
  const base = resolvePublicSiteOrigin();
  if (!base) {
    return;
  }
  window.location.assign(`${base}${path}`);
}

const routeTitle = (value: string) => value;

const EmptyComponent = defineComponent({
  name: 'EmptyRedirect',
  render: () => h('div'),
});

function redirectToPublicSite(path: string, titleText: string): RouteRecordRaw {
  return {
    path,
    beforeEnter: (to) => {
      openPublicSitePath(to.fullPath);
      return false;
    },
    component: EmptyComponent,
    meta: { title: routeTitle(titleText), robots: 'noindex,nofollow' },
  };
}

export default [
  redirectToPublicSite('/products', '产品与服务'),
  redirectToPublicSite('/products/:pathMatch(.*)*', '产品与服务'),
  redirectToPublicSite('/about', '关于我们'),
  redirectToPublicSite('/terms', '服务条款'),
  redirectToPublicSite('/privacy', '隐私政策'),
  redirectToPublicSite('/notices', '官方公告'),
  redirectToPublicSite('/notices/:pathMatch(.*)*', '官方公告'),
  redirectToPublicSite('/help', '帮助中心'),
  redirectToPublicSite('/help/:pathMatch(.*)*', '帮助中心'),
] satisfies RouteRecordRaw[];
