import {
  IconComputer,
  IconDashboard,
  IconDesktop,
  IconFile,
  IconGift,
  IconHistory,
  IconLayers,
  IconSettings,
  IconUserGroup,
} from '@arco-design/web-vue/es/icon';
import { cloneDeep } from 'lodash-es';
import { defineStore } from 'pinia';
import { shallowRef } from 'vue';
import type { RouteRecordRaw } from 'vue-router';

import { hasPermissionInList } from '@/constants/permissions';
import type { LocalizedTitle } from '@/locales';
import { homepageRouterList } from '@/router';
import { store } from '@/store';
import type { MenuRoute } from '@/types/interface';

interface MenuRouteConfig {
  path: string;
  title?: LocalizedTitle;
  orderNo?: number;
  showWhenHidden?: boolean;
}

type MenuNodeConfig = string | MenuRouteConfig | MenuGroupConfig;

interface MenuGroupConfig {
  path: string;
  title: LocalizedTitle;
  icon?: ReturnType<typeof shallowRef>;
  orderNo?: number;
  children: MenuNodeConfig[];
}

const ADMIN_MENU_GROUPS: MenuGroupConfig[] = [
  {
    path: '/admin/menu/data-dashboard',
    title: { zh_CN: '数据看板', en_US: 'Data Dashboard' },
    icon: shallowRef(IconDashboard),
    orderNo: 0,
    children: [
      {
        path: '/admin/menu/data-dashboard/data-overview',
        title: { zh_CN: '数据概览', en_US: 'Data Overview' },
        children: [
          '/admin/dashboard',
          {
            path: '/admin/finance/new-customers',
            title: { zh_CN: '新客户日报', en_US: 'New Customer Daily' },
            showWhenHidden: true,
          },
        ],
      },
    ],
  },
  {
    path: '/admin/menu/product-config',
    title: { zh_CN: '产品配置', en_US: 'Product Configuration' },
    icon: shallowRef(IconLayers),
    orderNo: 10,
    children: [
      {
        // 「云计算管理」即原「商品管理」：云服务器 / 流量包 / 规格 / CPU 机型。
        path: '/admin/menu/product-config/cloud-computing',
        title: { zh_CN: '云计算管理', en_US: 'Cloud Computing Management' },
        children: ['/admin/products', '/admin/products/traffic-packages', '/admin/specs', '/admin/cpu-models'],
      },
      {
        // 短信既是可售资源包又带审核/监控/通道/全局设置，作为「产品配置」下的二级目录。
        path: '/admin/menu/product-config/sms-service',
        title: { zh_CN: '短信服务', en_US: 'SMS Service' },
        children: [
          '/admin/sms/accounts',
          '/admin/sms/signatures',
          '/admin/sms/signature-blacklists',
          '/admin/sms/templates',
          '/admin/sms/monitor',
          '/admin/sms/channels',
          '/admin/sms/settings',
        ],
      },
      {
        path: '/admin/menu/product-config/upstream-supply',
        title: { zh_CN: '上游供应', en_US: 'Upstream Supply' },
        children: ['/admin/products/suppliers'],
      },
    ],
  },
  {
    path: '/admin/menu/user-management',
    title: { zh_CN: '用户管理', en_US: 'User Management' },
    icon: shallowRef(IconUserGroup),
    orderNo: 20,
    children: [
      {
        path: '/admin/menu/user-management/user-accounts',
        title: { zh_CN: '用户与实名', en_US: 'Users & Verification' },
        children: ['/admin/users', '/admin/users/verification', '/admin/users/verification/manage'],
      },
      {
        path: '/admin/menu/user-management/membership',
        title: { zh_CN: '会员体系', en_US: 'Membership' },
        children: ['/admin/member-levels'],
      },
    ],
  },
  {
    path: '/admin/menu/service-tickets',
    title: { zh_CN: '服务与工单', en_US: 'Services & Tickets' },
    icon: shallowRef(IconComputer),
    orderNo: 30,
    children: [
      {
        path: '/admin/menu/service-tickets/service-management',
        title: { zh_CN: '服务管理', en_US: 'Service Management' },
        children: [{ path: '/admin/services', title: { zh_CN: '服务实例', en_US: 'Service Instances' } }],
      },
      {
        path: '/admin/menu/service-tickets/ticket-management',
        title: { zh_CN: '工单管理', en_US: 'Ticket Management' },
        children: ['/admin/tickets'],
      },
    ],
  },
  {
    path: '/admin/menu/finance',
    title: { zh_CN: '财务管理', en_US: 'Finance Management' },
    icon: shallowRef(IconFile),
    orderNo: 40,
    children: [
      {
        path: '/admin/menu/finance/order-management',
        title: { zh_CN: '订单管理', en_US: 'Order Management' },
        children: [
          '/admin/finance/orders',
          '/admin/finance/orders/normal',
          '/admin/finance/orders/renewals',
          '/admin/finance/orders/upgrades',
        ],
      },
      {
        path: '/admin/menu/finance/accounting-management',
        title: { zh_CN: '账务管理', en_US: 'Accounting Management' },
        children: [
          '/admin/finance/invoices',
          { path: '/admin/finance/recharges', title: { zh_CN: '充值记录', en_US: 'Recharge Records' } },
        ],
      },
    ],
  },
  {
    path: '/admin/menu/marketing-promotion',
    title: { zh_CN: '营销推广', en_US: 'Marketing Promotion' },
    icon: shallowRef(IconGift),
    orderNo: 50,
    children: [
      {
        path: '/admin/menu/marketing-promotion/product-marketing',
        title: { zh_CN: '商品营销', en_US: 'Product Marketing' },
        children: ['/admin/coupons', '/admin/coupon-campaigns', '/admin/marketing-groups'],
      },
      {
        path: '/admin/menu/marketing-promotion/referral-distribution',
        title: { zh_CN: '推广分销', en_US: 'Referral & Distribution' },
        children: [
          '/admin/referral',
          '/admin/referral/rewards',
          '/admin/referral/withdrawals',
          '/admin/referral-settings',
          '/admin/promotion-ambassadors',
        ],
      },
    ],
  },
  {
    path: '/admin/menu/site-content',
    title: { zh_CN: '站点内容', en_US: 'Site Content' },
    icon: shallowRef(IconDesktop),
    orderNo: 60,
    children: [
      {
        path: '/admin/menu/site-content/site-config',
        title: { zh_CN: '站点配置', en_US: 'Site Configuration' },
        children: [
          { path: '/admin/site-info', title: { zh_CN: '站点设置', en_US: 'Site Settings' } },
          { path: '/admin/site-hero', title: { zh_CN: '首页 Banner', en_US: 'Home Banner' } },
        ],
      },
      {
        path: '/admin/menu/site-content/content-management',
        title: { zh_CN: '内容管理', en_US: 'Content Management' },
        children: ['/admin/content/notices', '/admin/content/help', '/admin/content/media-library'],
      },
    ],
  },
  {
    path: '/admin/menu/system-settings',
    title: { zh_CN: '系统设置', en_US: 'System Settings' },
    icon: shallowRef(IconSettings),
    orderNo: 70,
    children: [
      {
        path: '/admin/menu/system-settings/notification-templates',
        title: { zh_CN: '通知模板', en_US: 'Notification Templates' },
        children: ['/admin/notifications'],
      },
      {
        path: '/admin/menu/system-settings/integration-plugins',
        title: { zh_CN: '集成插件', en_US: 'Integration Plugins' },
        children: [
          '/admin/integration-plugins/captcha',
          '/admin/integration-plugins/verification',
          '/admin/integration-plugins/payment',
          '/admin/integration-plugins/mail',
          '/admin/integration-plugins/sms',
          '/admin/integration-plugins/upstream',
          '/admin/integration-plugins/addons',
        ],
      },
      {
        path: '/admin/menu/system-settings/permissions',
        title: { zh_CN: '权限管理', en_US: 'Permission Management' },
        children: ['/admin/system/staff', '/admin/system/roles'],
      },
      {
        path: '/admin/menu/system-settings/maintenance',
        title: { zh_CN: '系统维护', en_US: 'System Maintenance' },
        children: ['/admin/automation', '/admin/account-policy', '/admin/system/database'],
      },
    ],
  },
  {
    path: '/admin/menu/log-center',
    title: { zh_CN: '日志中心', en_US: 'Log Center' },
    icon: shallowRef(IconHistory),
    orderNo: 80,
    children: [
      {
        path: '/admin/menu/log-center/runtime-access',
        title: { zh_CN: '运行与访问', en_US: 'Runtime & Access' },
        children: [
          '/admin/logs/runtime',
          '/admin/logs/activity',
          '/admin/logs/api',
          '/admin/logs/admin-logins',
          '/admin/logs/gateway',
        ],
      },
      {
        path: '/admin/menu/log-center/notification-logs',
        title: { zh_CN: '通知日志', en_US: 'Notification Logs' },
        children: ['/admin/logs/sms', '/admin/logs/email'],
      },
      {
        path: '/admin/menu/log-center/task-maintenance',
        title: { zh_CN: '任务与维护', en_US: 'Tasks & Maintenance' },
        children: ['/admin/logs/tasks', '/admin/logs/schedules', '/admin/logs/cleanup', '/admin/log-archive'],
      },
    ],
  },
];

export const usePermissionStore = defineStore('permission', {
  state: () => ({
    whiteListRouters: ['/admin/login'] as string[],
    // 按权限过滤后的菜单树（Layout 侧栏 / 头部消费）。
    // 注意：管理端路由全部在 router/index.ts 静态注册，本 store 不注册也不撤销路由；
    // 页面级鉴权由 permission.ts 的守卫按 meta.permission 逐次校验。
    routers: [] as MenuRoute[],
    // 菜单是否已按当前权限构建完成；用于避免每次导航都重复拉取用户信息
    menuBuilt: false,
  }),
  getters: {
    // 已按权限过滤的菜单树上第一个可访问页面，供登录后跳转兜底
    firstAccessibleAdminPath(): string {
      const group = this.routers.find(
        (route) =>
          String(route.path).startsWith('/admin/menu/') &&
          typeof route.redirect === 'string' &&
          route.redirect.startsWith('/'),
      );
      return (group?.redirect as string) || '/admin/dashboard';
    },
  },
  actions: {
    /** 依据权限过滤并构建菜单树（路由本身静态注册，与权限过滤无关）。 */
    buildMenus(permissions: string[] = []) {
      this.routers = buildGroupedMenuRouters(cloneDeep(homepageRouterList), permissions) as unknown as MenuRoute[];
    },
    /** 登录/刷新后拿到用户信息时调用；构建失败复位标记以便下次重试，避免永久停留在空菜单。 */
    async setupMenus(permissions: string[] = []) {
      try {
        this.buildMenus(permissions);
        this.menuBuilt = true;
      } catch (error) {
        this.menuBuilt = false;
        // 不用 new Error(msg, { cause })：Error 的 cause 选项要 ES2022 运行时（Chrome 93 / Safari 15.4），
        // 超出仓库声明的浏览器基线。改成挂属性语义等价；一旦把 tsconfig 的 lib 按基线降到 ES2020，
        // 原写法就是这里的 tsc 挡点（TS2554），这样写才编得过。
        const wrapped = new Error("Can't build menus") as Error & { cause?: unknown };
        wrapped.cause = error;
        throw wrapped;
      }
    },
    /** 清理菜单与标记（登出、或落地登录页时调用）。路由为静态注册，此处无需也无法撤销。 */
    resetMenus() {
      this.routers = [];
      this.menuBuilt = false;
    },
  },
});

export function getPermissionStore() {
  return usePermissionStore(store);
}

function buildGroupedMenuRouters(routes: RouteRecordRaw[], permissions: string[]) {
  return routes.flatMap((route) => {
    if (route.path !== '/admin') return route;

    const children = Array.isArray(route.children) ? route.children : [];
    const routeMap = buildAdminRouteMap(children);
    return ADMIN_MENU_GROUPS.map((group, index) => buildMenuGroup(group, routeMap, permissions, index)).filter(
      (group): group is RouteRecordRaw => Boolean(group?.children?.length),
    );
  });
}

function buildAdminRouteMap(adminChildren: RouteRecordRaw[]) {
  const routeMap = new Map<string, RouteRecordRaw>();
  adminChildren.forEach((child) => {
    const fullPath = resolveAdminChildPath(child.path);
    routeMap.set(fullPath, {
      ...child,
      path: fullPath,
    });
  });

  return routeMap;
}

function buildMenuGroup(
  group: MenuGroupConfig,
  routeMap: Map<string, RouteRecordRaw>,
  permissions: string[],
  siblingIndex: number,
): RouteRecordRaw | null {
  const groupChildren = group.children
    .map((child, index) => buildMenuNode(child, routeMap, permissions, index))
    .filter((item): item is RouteRecordRaw => Boolean(item));
  const redirect = findFirstMenuLeafPath(groupChildren);

  if (!redirect) {
    return null;
  }

  return {
    path: group.path,
    redirect,
    meta: {
      title: group.title,
      ...(group.icon ? { icon: group.icon } : {}),
      orderNo: group.orderNo ?? siblingIndex,
    },
    children: groupChildren,
  };
}

function buildMenuNode(
  node: MenuNodeConfig,
  routeMap: Map<string, RouteRecordRaw>,
  permissions: string[],
  siblingIndex: number,
): RouteRecordRaw | null {
  const config = normalizeMenuNode(node);

  if (isMenuGroupConfig(config)) {
    return buildMenuGroup(config, routeMap, permissions, siblingIndex);
  }

  const route = routeMap.get(config.path);
  if (!route || !canAccessMenuRoute(route, permissions)) {
    return null;
  }

  return applyMenuRouteOverrides(route, config, siblingIndex);
}

function normalizeMenuNode(child: MenuNodeConfig): MenuRouteConfig | MenuGroupConfig {
  return typeof child === 'string' ? { path: child } : child;
}

function isMenuGroupConfig(config: MenuRouteConfig | MenuGroupConfig): config is MenuGroupConfig {
  return Array.isArray((config as MenuGroupConfig).children);
}

function applyMenuRouteOverrides(route: RouteRecordRaw, config: MenuRouteConfig, siblingIndex: number): RouteRecordRaw {
  return {
    ...route,
    meta: {
      ...route.meta,
      ...(config.title ? { title: config.title } : {}),
      ...(config.showWhenHidden ? { hidden: false } : {}),
      orderNo: config.orderNo ?? siblingIndex,
    },
  };
}

function findFirstMenuLeafPath(routes: RouteRecordRaw[]): string | undefined {
  for (const route of routes) {
    if (Array.isArray(route.children) && route.children.length > 0) {
      const childPath = findFirstMenuLeafPath(route.children);
      if (childPath) return childPath;
      continue;
    }

    return String(route.path);
  }

  return undefined;
}

function resolveAdminChildPath(path: RouteRecordRaw['path']) {
  const rawPath = String(path);
  if (rawPath.startsWith('/')) return rawPath;
  return `/admin/${rawPath}`.replace(/\/+/g, '/');
}

function canAccessMenuRoute(route: RouteRecordRaw, permissions: string[]) {
  const permission = route.meta?.permission;
  // 未声明权限的路由视为公开；meta.permission 的类型已在 RouteMeta 中收窄为 AdminPermissionCode
  if (!permission) return true;

  return hasPermissionInList(permissions, String(permission));
}
