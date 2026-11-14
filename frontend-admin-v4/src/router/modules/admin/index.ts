import { IconDashboard } from '@arco-design/web-vue/es/icon';
import { shallowRef } from 'vue';
import type { RouteRecordRaw } from 'vue-router';

import Layout from '@/layouts/index.vue';

import { contentRoutes } from './content';
import { dashboardRoutes } from './dashboard';
import { financeRoutes } from './finance';
import { marketingRoutes } from './marketing';
import { productsRoutes } from './products';
import { smsRoutes } from './sms';
import { systemRoutes } from './system';
import { ticketsRoutes } from './tickets';
import { usersRoutes } from './users';

const adminRoutes: RouteRecordRaw[] = [
  {
    path: '/admin',
    component: Layout,
    redirect: '/admin/dashboard',
    name: 'dashboard',
    meta: {
      title: {
        zh_CN: '仪表盘',
        en_US: 'Dashboard',
      },
      icon: shallowRef(IconDashboard),
      orderNo: 0,
    },
    children: [
      ...dashboardRoutes,
      ...usersRoutes,
      ...financeRoutes,
      ...ticketsRoutes,
      ...productsRoutes,
      ...smsRoutes,
      ...contentRoutes,
      ...marketingRoutes,
      ...systemRoutes,
    ],
  },
];

export default adminRoutes;
