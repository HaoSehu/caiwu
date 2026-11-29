import { request } from '@/utils/request';

import type { PagedListParams } from './types';

export interface ServiceListParams extends PagedListParams {
  status?: string | number;
}

export interface ServiceRecord {
  id: number | string;
  service_id?: number | string;
  name?: string;
  domain?: string;
  custom_hostname?: string;
  product_id?: number | string;
  product_display_name?: string;
  product?: Record<string, unknown> | null;
  user?: Record<string, unknown> | null;
  invoice?: Record<string, unknown> | null;
  upstream_host_id?: number | string;
  upstream_host_id_text?: string;
  host_ips?: string[];
  host_username?: string;
  connection?: Record<string, unknown> | null;
  status?: number | string;
  amount?: number | string;
  billing_cycle?: string;
  expires_at?: string | null;
  created_at?: string | null;
  [key: string]: unknown;
}

export interface CustomHostnamePayload {
  items: Array<{
    service_id: number;
    hostname: string;
  }>;
}

export const serviceApi = {
  // Go 契约无管理端服务列表端点：返回空页。
  list: (_params: ServiceListParams) => Promise.resolve({ list: [], total: 0, page: 1, page_size: 20 }),
  batchUpdateCustomHostnames: (data: CustomHostnamePayload) =>
    request.post<{ message?: string }>({
      url: '/admin/services/custom_hostnames/batch',
      data,
    }),
};
