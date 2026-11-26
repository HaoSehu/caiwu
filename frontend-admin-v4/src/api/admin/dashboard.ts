import { request, unwrapData } from '@/utils/request';

import type { DashboardStats, MonthlyRevenue } from './types';

// 经营看板已切 Go（后端 internal/platform/dashboardview）。
// 金额字段一律**整数分**（`*_cents`），展示层用 formatMetricCents 按元格式化。
export const dashboardApi = {
  stats: async () => unwrapData<DashboardStats>(await request.get({ url: '/admin/dashboard/stats' })),
  monthlyRevenue: async () =>
    unwrapData<MonthlyRevenue>(await request.get({ url: '/admin/dashboard/monthly_revenue' })),
};
