import { request } from '@/utils/request';

import type { DashboardStats, MonthlyRevenue } from './types';

/**
 * 脱下 Go 的 `{code, message, data}` 信封。
 *
 * 管理端 `request` 返回的是**响应体**，而旧 Laravel `/v2` 的响应体就是业务
 * payload 本身（没有信封），所以历史上各 API 层都是直接当数据用。切到 Go 后
 * 如果不解包，`stats.today` 之类的取值全是 undefined——页面会静默渲染成
 * 一片 0，看起来像「今天真的没有收入」，而不是报错。
 */
function unwrap<T>(raw: unknown): T {
  if (raw && typeof raw === 'object' && 'code' in raw && 'data' in raw) {
    return ((raw as { data?: unknown }).data || {}) as T;
  }
  return (raw || {}) as T;
}

// 经营看板已切 Go（后端 internal/platform/dashboardview）。
// 金额字段一律**整数分**（`*_cents`），展示层用 formatMetricCents 按元格式化。
export const dashboardApi = {
  stats: async () => unwrap<DashboardStats>(await request.get({ url: '/admin/dashboard/stats' })),
  monthlyRevenue: async () => unwrap<MonthlyRevenue>(await request.get({ url: '/admin/dashboard/monthly_revenue' })),
};
