import { defineStore } from 'pinia';
import type { RouteRecordRaw } from 'vue-router';

import router, { fixedRouterList, homepageRouterList } from '@/router';
import { store } from '@/store';
import { useUserStore } from '@/store/modules/user';
import type { MenuRoute } from '@/types/interface';

function toMenuRoutes(routes: RouteRecordRaw[] = []): MenuRoute[] {
  return routes.map((route) => ({
    path: route.path,
    title: route.meta?.title as MenuRoute['title'],
    name: typeof route.name === 'string' ? route.name : String(route.name || ''),
    icon: route.meta?.icon as MenuRoute['icon'],
    redirect: typeof route.redirect === 'string' ? route.redirect : undefined,
    children: toMenuRoutes(route.children || []),
    meta: route.meta || {},
  }));
}

/**
 * 后端菜单键与前端路由名的对应关系。
 *
 * 后端下发的是稳定业务键（dashboard/services/...），前端路由名是 ClientXxx；
 * 映射集中在这里，新增页面时两边同步登记，不在页面里各自判断。
 * 注意与后端 CustomerMenuProfile 的默认键清单保持一致：漏登记等于菜单静默消失。
 */
const MENU_KEY_BY_ROUTE_NAME: Record<string, string> = {
  ClientDashboard: 'dashboard',
  ClientServices: 'services',
  ClientCatalog: 'services',
  ClientSms: 'sms',
  ClientSmsPackages: 'sms',
  ClientSmsMessages: 'sms',
  ClientSmsSignatures: 'sms',
  ClientSmsSend: 'sms',
  ClientSmsSettings: 'sms',
  ClientOrders: 'orders',
  ClientInvoices: 'invoices',
  ClientRecharge: 'recharges',
  ClientPayments: 'payments',
  ClientCoupons: 'coupons',
  ClientReferral: 'referral',
  ClientTickets: 'tickets',
  ClientNotices: 'notices',
  ClientHelp: 'help',
  ClientVerification: 'profile',
  ClientProfile: 'profile',
  ClientApiKeys: 'api-keys',
  ClientApiDocs: 'api-docs',
};

function menuKeyOf(routeName: string): string {
  return MENU_KEY_BY_ROUTE_NAME[routeName] || '';
}

export const usePermissionStore = defineStore('permission', {
  state: () => ({
    whiteListRouters: ['/client/login', '/client/register', '/client/forgot-password', '/client/login-as'],
    routers: [] as RouteRecordRaw[],
    removeRoutes: [] as (() => void)[],
    asyncRoutes: [] as RouteRecordRaw[],
    routesBuilt: false,
  }),
  actions: {
    async initRoutes() {
      const clientRoute = ([...homepageRouterList, ...fixedRouterList, ...this.asyncRoutes] as RouteRecordRaw[]).find(
        (route: RouteRecordRaw) => route.path === '/client',
      );
      const children = toMenuRoutes(clientRoute?.children || []);
      // 菜单裁剪：后端下发 menu_keys（客户类型维度），前端按 key 过滤静态路由。
      // 未下发时保持全量，避免登录信息未就绪时菜单闪空。
      const menuKeys = useUserStore().userInfo?.menu_keys;
      this.routers =
        Array.isArray(menuKeys) && menuKeys.length > 0
          ? children.filter((item: MenuRoute) => {
              const key = menuKeyOf(String(item.name || '').trim());
              // 无法映射到业务键的路由（详情页、控制台子页）不参与裁剪，始终保留
              return key === '' || menuKeys.includes(key);
            })
          : children;
    },
    async buildAsyncRoutes() {
      try {
        this.asyncRoutes = [];
        this.routesBuilt = true;
        await this.initRoutes();
        return this.asyncRoutes;
      } catch (error) {
        // 不用 new Error(msg, { cause })：Error 的 cause 选项要 ES2022 运行时（Chrome 93 / Safari 15.4），
        // 超出仓库声明的浏览器基线。改成挂属性语义等价；一旦把 tsconfig 的 lib 按基线降到 ES2020，
        // 原写法就是这里的 tsc 挡点（TS2554），这样写才编得过。
        const wrapped = new Error("Can't build routes") as Error & { cause?: unknown };
        wrapped.cause = error;
        throw wrapped;
      }
    },
    async restoreRoutes() {
      this.asyncRoutes.forEach((item: RouteRecordRaw) => {
        if (item.name) {
          router.removeRoute(item.name);
        }
      });
      this.asyncRoutes = [];
      this.routesBuilt = false;
    },
  },
});

export function getPermissionStore() {
  return usePermissionStore(store);
}
