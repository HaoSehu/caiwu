import type { Component } from 'vue';
import { defineAsyncComponent, shallowRef } from 'vue';
import type { RouteRecordRaw } from 'vue-router';

import Layout from '@/layouts/index.vue';

// 路由标题统一为纯中文文案（不再走 i18n 多语言对象）；保留 title() 作为声明式包装，避免改写 40 处调用点。
const title = (value: string) => value;

/**
 * PB-01：侧栏图标改为按需异步加载。
 *
 * 路由表是入口模块的静态依赖，原先在这里 `import { DashboardIcon, ... } from 'tdesign-icons-vue-next'`
 * 会把 13 个图标的 SVG 路径数据（每个都是一份带 mask/rect 的完整 path）全部打进首屏入口。
 * 改成 name → () => import() 的形式后，图标各自成为独立小 chunk，首次渲染侧栏时才拉取。
 *
 * 图标名与 tdesign-icons-vue-next 的具名导出一一对应。
 */
const ICON_LOADERS: Record<string, () => Promise<Component>> = {
  CatalogIcon: () => import('tdesign-icons-vue-next/esm/components/catalog.js').then((m) => m.default as Component),
  ChatIcon: () => import('tdesign-icons-vue-next/esm/components/chat.js').then((m) => m.default as Component),
  CouponIcon: () => import('tdesign-icons-vue-next/esm/components/coupon.js').then((m) => m.default as Component),
  DashboardIcon: () => import('tdesign-icons-vue-next/esm/components/dashboard.js').then((m) => m.default as Component),
  FileIcon: () => import('tdesign-icons-vue-next/esm/components/file.js').then((m) => m.default as Component),
  GiftIcon: () => import('tdesign-icons-vue-next/esm/components/gift.js').then((m) => m.default as Component),
  HelpCircleIcon: () =>
    import('tdesign-icons-vue-next/esm/components/help-circle.js').then((m) => m.default as Component),
  KeyIcon: () => import('tdesign-icons-vue-next/esm/components/key.js').then((m) => m.default as Component),
  NotificationIcon: () =>
    import('tdesign-icons-vue-next/esm/components/notification.js').then((m) => m.default as Component),
  ServerIcon: () => import('tdesign-icons-vue-next/esm/components/server.js').then((m) => m.default as Component),
  ServiceIcon: () => import('tdesign-icons-vue-next/esm/components/service.js').then((m) => m.default as Component),
  UserCircleIcon: () =>
    import('tdesign-icons-vue-next/esm/components/user-circle.js').then((m) => m.default as Component),
  UserSafetyIcon: () =>
    import('tdesign-icons-vue-next/esm/components/user-safety.js').then((m) => m.default as Component),
  WalletIcon: () => import('tdesign-icons-vue-next/esm/components/wallet.js').then((m) => m.default as Component),
};

const iconCache = new Map<string, Component>();

const icon = (name: keyof typeof ICON_LOADERS) => {
  const cached = iconCache.get(name);
  if (cached) return shallowRef(cached);
  const component = defineAsyncComponent(ICON_LOADERS[name]);
  iconCache.set(name, component);
  return shallowRef(component);
};

export default [
  {
    path: '/',
    redirect: '/client/dashboard',
  },
  {
    path: '/client/login',
    name: 'ClientLogin',
    component: () => import('@/pages/client-auth/login.vue'),
    meta: { title: title('用户登录'), guest: true, robots: 'noindex,nofollow' },
  },
  {
    path: '/client/login-as',
    name: 'ClientLoginAs',
    component: () => import('@/pages/client-auth/login-as.vue'),
    meta: { title: title('代登录'), guest: true, robots: 'noindex,nofollow' },
  },
  {
    path: '/client/register',
    name: 'ClientRegister',
    component: () => import('@/pages/client-auth/register.vue'),
    meta: { title: title('用户注册'), guest: true, robots: 'noindex,nofollow' },
  },
  {
    path: '/client/forgot-password',
    name: 'ClientForgotPassword',
    component: () => import('@/pages/client-auth/forgot-password.vue'),
    meta: { title: title('找回密码'), guest: true, robots: 'noindex,nofollow' },
  },
  {
    path: '/client',
    component: Layout,
    redirect: '/client/dashboard',
    meta: {
      title: title('用户控制台'),
      requireAuth: true,
      role: 'client',
      robots: 'noindex,nofollow',
    },
    children: [
      {
        path: '/client/overview',
        redirect: '/client/dashboard',
        // single: 侧边栏直接渲染为一级菜单项，省掉“首页 > 控制台”的二次点击
        meta: { title: title('首页'), icon: icon('DashboardIcon'), requireAuth: true, orderNo: 10, single: true },
        children: [
          {
            path: '/client/dashboard',
            name: 'ClientDashboard',
            component: () => import('@/pages/client/dashboard/index.vue'),
            meta: {
              title: title('控制台'),
              icon: icon('DashboardIcon'),
              requireAuth: true,
              robots: 'noindex,nofollow',
              orderNo: 10,
            },
          },
        ],
      },
      {
        path: '/client/products',
        redirect: '/client/services',
        meta: { title: title('产品与服务'), icon: icon('ServerIcon'), requireAuth: true, orderNo: 20 },
        children: [
          {
            path: '/client/services',
            name: 'ClientServices',
            component: () => import('@/pages/client/services/index.vue'),
            meta: { title: title('我的服务'), icon: icon('ServerIcon'), requireAuth: true, orderNo: 10 },
          },
          {
            path: '/client/catalog',
            name: 'ClientCatalog',
            component: () => import('@/pages/client/catalog/index.vue'),
            // S-14：侧栏不再保留这个「点进去只有一张说明卡、再点一次才跳官网」的死入口。
            // 路由本身保留（订单/账单/服务页的空态按钮、order-create 的 activeMenu 都还指向它），
            // 改为进入即交给 public-redirect 的 /products（那个路由的 beforeEnter 会整页跳官网），
            // 少一次无意义的中转点击。
            beforeEnter: () => ({ path: '/products' }),
            meta: { title: title('产品目录'), icon: icon('CatalogIcon'), requireAuth: true, orderNo: 20, hidden: true },
          },
        ],
      },
      {
        path: '/client/sms-group',
        redirect: '/client/sms',
        meta: { title: title('短信服务'), icon: icon('ChatIcon'), requireAuth: true, orderNo: 25 },
        children: [
          {
            path: '/client/sms',
            name: 'ClientSms',
            component: () => import('@/pages/client/sms/index.vue'),
            meta: { title: title('短信概览'), icon: icon('ChatIcon'), requireAuth: true, orderNo: 10 },
          },
          {
            path: '/client/sms/packages',
            name: 'ClientSmsPackages',
            component: () => import('@/pages/client/sms/packages.vue'),
            meta: { title: title('资源包'), icon: icon('ChatIcon'), requireAuth: true, orderNo: 20 },
          },
          {
            path: '/client/sms/messages',
            name: 'ClientSmsMessages',
            component: () => import('@/pages/client/sms/messages.vue'),
            meta: { title: title('发送记录'), icon: icon('ChatIcon'), requireAuth: true, orderNo: 30 },
          },
          {
            path: '/client/sms/signatures',
            name: 'ClientSmsSignatures',
            component: () => import('@/pages/client/sms/signatures.vue'),
            meta: { title: title('短信签名'), icon: icon('ChatIcon'), requireAuth: true, orderNo: 40 },
          },
          {
            path: '/client/sms/send',
            name: 'ClientSmsSend',
            component: () => import('@/pages/client/sms/send.vue'),
            meta: { title: title('在线发送'), icon: icon('ChatIcon'), requireAuth: true, orderNo: 60 },
          },
          {
            path: '/client/sms/templates',
            name: 'ClientSmsTemplates',
            component: () => import('@/pages/client/sms/sms-templates.vue'),
            meta: { title: title('模板管理'), icon: icon('ChatIcon'), requireAuth: true, orderNo: 50 },
          },
          {
            path: '/client/sms/settings',
            name: 'ClientSmsSettings',
            component: () => import('@/pages/client/sms/settings.vue'),
            meta: { title: title('短信设置'), icon: icon('ChatIcon'), requireAuth: true, orderNo: 70 },
          },
        ],
      },
      {
        // 签名申请改成独立页（列表页只放表格与搜索），隐藏路由 + activeMenu 指回签名管理。
        path: 'sms/signatures/create',
        name: 'ClientSmsSignatureCreate',
        component: () => import('@/pages/client/sms/signature-form.vue'),
        meta: {
          title: title('新增短信签名'),
          requireAuth: true,
          hidden: true,
          activeMenu: '/client/sms/signatures',
        },
      },
      {
        path: 'sms/signatures/:id/edit',
        name: 'ClientSmsSignatureEdit',
        component: () => import('@/pages/client/sms/signature-form.vue'),
        meta: {
          title: title('编辑短信签名'),
          requireAuth: true,
          hidden: true,
          activeMenu: '/client/sms/signatures',
        },
      },
      {
        // 模板申请同签名：列表页只放表格，申请走独立页
        path: 'sms/templates/create',
        name: 'ClientSmsTemplateCreate',
        component: () => import('@/pages/client/sms/sms-template-form.vue'),
        meta: {
          title: title('新增短信模板'),
          requireAuth: true,
          hidden: true,
          activeMenu: '/client/sms/templates',
        },
      },
      {
        path: 'sms/templates/:id/edit',
        name: 'ClientSmsTemplateEdit',
        component: () => import('@/pages/client/sms/sms-template-form.vue'),
        meta: {
          title: title('编辑短信模板'),
          requireAuth: true,
          hidden: true,
          activeMenu: '/client/sms/templates',
        },
      },
      {
        path: '/client/trade',
        redirect: '/client/orders',
        meta: { title: title('交易记录'), icon: icon('FileIcon'), requireAuth: true, orderNo: 30 },
        children: [
          {
            path: '/client/orders',
            name: 'ClientOrders',
            component: () => import('@/pages/client/orders/index.vue'),
            meta: { title: title('订单记录'), icon: icon('FileIcon'), requireAuth: true, orderNo: 10 },
          },
          {
            path: '/client/invoices',
            name: 'ClientInvoices',
            component: () => import('@/pages/client/invoices/index.vue'),
            meta: { title: title('账单记录'), icon: icon('FileIcon'), requireAuth: true, orderNo: 20 },
          },
        ],
      },
      {
        path: '/client/wallet',
        redirect: '/client/recharge',
        meta: { title: title('钱包与充值'), icon: icon('WalletIcon'), requireAuth: true, orderNo: 40 },
        children: [
          {
            path: '/client/recharge',
            name: 'ClientRecharge',
            component: () => import('@/pages/client/recharge/index.vue'),
            meta: {
              title: title('账户充值'),
              icon: icon('WalletIcon'),
              requireAuth: true,
              orderNo: 10,
              keepAlive: false,
            },
          },
          {
            path: '/client/payments',
            name: 'ClientPayments',
            component: () => import('@/pages/client/payments/index.vue'),
            meta: { title: title('充值记录'), icon: icon('WalletIcon'), requireAuth: true, orderNo: 20 },
          },
        ],
      },
      {
        path: '/client/promo',
        redirect: '/client/coupons',
        meta: { title: title('优惠与活动'), icon: icon('CouponIcon'), requireAuth: true, orderNo: 50 },
        children: [
          {
            path: '/client/coupons',
            name: 'ClientCoupons',
            component: () => import('@/pages/client/coupons/index.vue'),
            meta: { title: title('优惠券中心'), icon: icon('CouponIcon'), requireAuth: true, orderNo: 10 },
          },
          {
            path: '/client/referral',
            name: 'ClientReferral',
            component: () => import('@/pages/client/referral/index.vue'),
            meta: { title: title('推广大使'), icon: icon('GiftIcon'), requireAuth: true, orderNo: 20 },
          },
        ],
      },
      {
        path: '/client/support',
        redirect: '/client/tickets',
        meta: { title: title('帮助与支持'), icon: icon('ServiceIcon'), requireAuth: true, orderNo: 90 },
        children: [
          {
            path: '/client/tickets',
            name: 'ClientTickets',
            component: () => import('@/pages/client/tickets/index.vue'),
            meta: { title: title('工单支持'), icon: icon('ServiceIcon'), requireAuth: true, orderNo: 10 },
          },
          {
            path: '/client/notices',
            name: 'ClientNotices',
            component: () => import('@/pages/client/notices/index.vue'),
            meta: { title: title('系统公告'), icon: icon('NotificationIcon'), requireAuth: true, orderNo: 20 },
          },
          {
            path: '/client/help',
            name: 'ClientHelp',
            component: () => import('@/pages/client/help/index.vue'),
            meta: { title: title('帮助中心'), icon: icon('HelpCircleIcon'), requireAuth: true, orderNo: 30 },
          },
        ],
      },
      {
        path: '/client/account',
        redirect: '/client/verification',
        meta: { title: title('账户设置'), icon: icon('UserCircleIcon'), requireAuth: true, orderNo: 100 },
        children: [
          {
            path: '/client/verification',
            name: 'ClientVerification',
            component: () => import('@/pages/client/verification/index.vue'),
            meta: { title: title('实名认证'), icon: icon('UserSafetyIcon'), requireAuth: true, orderNo: 10 },
          },
          {
            path: '/client/profile',
            name: 'ClientProfile',
            component: () => import('@/pages/client/profile/index.vue'),
            meta: { title: title('个人资料'), icon: icon('UserCircleIcon'), requireAuth: true, orderNo: 20 },
          },
          {
            path: '/client/account/api-keys',
            name: 'ClientApiKeys',
            component: () => import('@/pages/client/api-keys/index.vue'),
            meta: { title: title('API 密钥'), icon: icon('KeyIcon'), requireAuth: true, orderNo: 30 },
          },
        ],
      },
      {
        // 接入文档挂在密钥页的「接入文档」入口，不进导航：隐藏路由 + activeMenu 指回密钥页。
        path: 'api-docs',
        name: 'ClientApiDocs',
        component: () => import('@/pages/client/api-docs/index.vue'),
        meta: {
          title: title('开放 API 接入文档'),
          requireAuth: true,
          hidden: true,
          activeMenu: '/client/account/api-keys',
        },
      },
      {
        path: 'order/create',
        name: 'ClientOrderCreate',
        component: () => import('@/pages/client/order-create/index.vue'),
        meta: { title: title('确认购买'), requireAuth: true, hidden: true, activeMenu: '/client/catalog' },
      },
      {
        path: 'checkout-resume',
        name: 'ClientCheckoutResume',
        component: () => import('@/pages/client/checkout-resume/index.vue'),
        meta: { title: title('创建账单中'), requireAuth: true, hidden: true, activeMenu: '/client/invoices' },
      },
      {
        path: 'services/:id',
        name: 'ClientServiceDetail',
        component: () => import('@/pages/client/service-console/entry.vue'),
        meta: {
          title: title('实例控制台'),
          requireAuth: true,
          hidden: true,
          activeMenu: '/client/services',
          keepAlive: false,
        },
      },
      {
        path: 'services/:id/compute',
        name: 'ClientComputeConsole',
        component: () => import('@/pages/client/service-console/compute/index.vue'),
        meta: {
          title: title('云服务器控制台'),
          requireAuth: true,
          hidden: true,
          activeMenu: '/client/services',
          keepAlive: false,
        },
      },
      {
        path: 'services/:id/port-mapping',
        name: 'ClientNatConsole',
        component: () => import('@/pages/client/service-console/nat/index.vue'),
        meta: {
          title: title('端口映射控制台'),
          requireAuth: true,
          hidden: true,
          activeMenu: '/client/services',
          keepAlive: false,
        },
      },
      {
        path: 'invoices/:id/pay',
        name: 'ClientInvoicePay',
        component: () => import('@/pages/client/invoice-detail/index.vue'),
        meta: {
          title: title('账单支付'),
          requireAuth: true,
          hidden: true,
          activeMenu: '/client/invoices',
          keepAlive: false,
        },
      },
      {
        path: 'invoices/:id',
        name: 'ClientInvoiceDetail',
        component: () => import('@/pages/client/invoice-detail-view/index.vue'),
        meta: { title: title('账单详情'), requireAuth: true, hidden: true, activeMenu: '/client/invoices' },
      },
      {
        path: 'orders/:id',
        name: 'ClientOrderDetail',
        component: () => import('@/pages/client/order-detail/index.vue'),
        meta: { title: title('订单详情'), requireAuth: true, hidden: true, activeMenu: '/client/orders' },
      },
      {
        path: 'payments/:id',
        name: 'ClientPaymentDetail',
        component: () => import('@/pages/client/payment-detail/index.vue'),
        meta: { title: title('充值详情'), requireAuth: true, hidden: true, activeMenu: '/client/payments' },
      },
      {
        path: 'balance-logs',
        name: 'ClientBalanceLogsDeprecated',
        redirect: '/client/invoices',
        meta: { title: title('余额流水'), requireAuth: true, hidden: true },
      },
      {
        path: 'tickets/:id',
        name: 'ClientTicketDetail',
        component: () => import('@/pages/client/ticket-detail/index.vue'),
        meta: { title: title('工单详情'), requireAuth: true, hidden: true, activeMenu: '/client/tickets' },
      },
      {
        // 历史入口 /client/ticket-conversations/:id 与 /client/tickets/:id 指向同一详情页，
        // 保留单一路由并把旧地址永久重定向，避免「同一功能两个 URL」造成埋点/分享链接分裂。
        path: 'ticket-conversations/:id',
        name: 'ClientTicketConversation',
        redirect: (to) => ({ path: `/client/tickets/${String(to.params.id ?? '')}` }),
        meta: { title: title('工单交流'), requireAuth: true, hidden: true, activeMenu: '/client/tickets' },
      },
      {
        path: 'notices/:id',
        name: 'ClientNoticeDetail',
        component: () => import('@/pages/client/notice-detail/index.vue'),
        meta: { title: title('公告详情'), requireAuth: true, hidden: true, activeMenu: '/client/notices' },
      },
      {
        path: 'help/:id',
        name: 'ClientHelpDetail',
        component: () => import('@/pages/client/help-detail/index.vue'),
        meta: { title: title('帮助详情'), requireAuth: true, hidden: true, activeMenu: '/client/help' },
      },
    ],
  },
] satisfies RouteRecordRaw[];
