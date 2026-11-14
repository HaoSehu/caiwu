import { defineStore } from 'pinia';

import { store } from '@/store';
import type { TRouterInfo, TTabRouterType } from '@/types/interface';

const homeRoute: Array<TRouterInfo> = [
  {
    path: '/client/dashboard',
    routeIdx: 0,
    title: '控制台',
    name: 'ClientDashboard',
    isHome: true,
  },
];

const state = {
  tabRouterList: homeRoute,
  isRefreshing: false,
};

// 不需要做多标签tabs页缓存的列表 值为每个页面对应的name 如 DashboardDetail
// const ignoreCacheRoutes = ['DashboardDetail'];
const ignoreCacheRoutes = ['login'];

/**
 * L-10 / PR-01：页签数量硬上限。
 * keep-alive 的 :max="10" 只按「最近使用」淘汰，但页签本身无上限时，
 * 未关闭的页面实例会一直留在内存里（每页可能带 1s 倒计时、实名轮询、支付宝轮询、
 * matchMedia 监听），长时间使用后会持续累积。这里在新增页签时淘汰最久未用且非首页、
 * 非当前路由的一个页签，让页签数量与 keep-alive 容量都保持有界。
 */
export const MAX_TAB_COUNT = 20;

export const useTabsRouterStore = defineStore('tabsRouter', {
  state: () => state,
  getters: {
    tabRouters: (state: TTabRouterType) => state.tabRouterList,
    refreshing: (state: TTabRouterType) => state.isRefreshing,
  },
  actions: {
    // 处理刷新
    toggleTabRouterAlive(routeIdx: number) {
      this.isRefreshing = !this.isRefreshing;
      this.tabRouters[routeIdx].isAlive = !this.tabRouters[routeIdx].isAlive;
    },
    // 处理新增
    appendTabRouterList(newRoute: TRouterInfo) {
      // 不要将判断条件newRoute.meta.keepAlive !== false修改为newRoute.meta.keepAlive，starter默认开启保活，所以meta.keepAlive未定义时也需要进行保活，只有显式说明false才禁用保活。
      const needAlive = !ignoreCacheRoutes.includes(newRoute.name as string) && newRoute.meta?.keepAlive !== false;
      const existed = this.tabRouters.find((route: TRouterInfo) => route.path === newRoute.path);
      if (existed) {
        // L-03：同一 path 再次进入时刷新 query/title，而不是直接 return。
        // 否则「先按待支付筛选、切走、再切回」会沿用上一次的 query——标签栏与地址栏不一致，
        // 切标签时 LayoutContent 又按标签上存的 query 回推路由，等于把用户刚设的筛选丢掉。
        existed.query = newRoute.query;
        existed.title = newRoute.title;
        if (newRoute.meta) existed.meta = newRoute.meta;
        return;
      }
      let nextList = this.tabRouterList.concat({ ...newRoute, isAlive: needAlive });
      if (nextList.length > MAX_TAB_COUNT) {
        // 从最旧的一端开始找可淘汰项：跳过首页与本条新页签
        const evictIdx = nextList.findIndex((route: TRouterInfo) => !route.isHome && route.path !== newRoute.path);
        if (evictIdx >= 0) {
          nextList = nextList.slice(0, evictIdx).concat(nextList.slice(evictIdx + 1));
        }
      }
      this.tabRouterList = nextList;
    },
    // 处理关闭当前
    subtractCurrentTabRouter(newRoute: TRouterInfo) {
      const { routeIdx } = newRoute;
      this.tabRouterList = this.tabRouterList.slice(0, routeIdx).concat(this.tabRouterList.slice(routeIdx + 1));
    },
    // 处理关闭右侧
    subtractTabRouterBehind(newRoute: TRouterInfo) {
      const { routeIdx } = newRoute;
      const homeIdx: number = this.tabRouters.findIndex((route: TRouterInfo) => route.isHome);
      let tabRouterList: Array<TRouterInfo> = this.tabRouterList.slice(0, routeIdx + 1);
      if (routeIdx < homeIdx) {
        tabRouterList = tabRouterList.concat(homeRoute);
      }
      this.tabRouterList = tabRouterList;
    },
    // 处理关闭左侧
    subtractTabRouterAhead(newRoute: TRouterInfo) {
      const { routeIdx } = newRoute;
      const homeIdx: number = this.tabRouters.findIndex((route: TRouterInfo) => route.isHome);
      let tabRouterList: Array<TRouterInfo> = this.tabRouterList.slice(routeIdx);
      if (routeIdx > homeIdx) {
        tabRouterList = homeRoute.concat(tabRouterList);
      }
      this.tabRouterList = tabRouterList;
    },
    // 处理关闭其他
    subtractTabRouterOther(newRoute: TRouterInfo) {
      const { routeIdx } = newRoute;
      const homeIdx: number = this.tabRouters.findIndex((route: TRouterInfo) => route.isHome);
      this.tabRouterList = routeIdx === homeIdx ? homeRoute : homeRoute.concat([this.tabRouterList?.[routeIdx]]);
    },
    removeTabRouterList() {
      this.tabRouterList = [];
    },
    initTabRouterList(newRoutes: TRouterInfo[]) {
      newRoutes?.forEach((route: TRouterInfo) => this.appendTabRouterList(route));
    },
  },
  persist: true,
});

export function getTabsRouterStore() {
  return useTabsRouterStore(store);
}
