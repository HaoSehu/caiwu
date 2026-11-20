import type { AxiosRequestConfig } from 'axios';

import type { ApiEnvelope } from '@/types/client';
import request from '@/utils/request';

/**
 * 控制台 API 层的公共请求助手。
 *
 * PB-02：原先这些助手与全部 22 个域的接口定义挤在 `api/client.ts` 一个模块里，
 * 结果任何页面 import 它都会把整份端点表与 normalize 逻辑带进首屏入口
 * （实测入口含 75 条 /v2/client/* 端点）。抽到独立模块后，各域子模块只引这里。
 */

export type QueryParams = Record<string, unknown> | undefined;
export type RequestConfig = (AxiosRequestConfig & { silentError?: boolean }) | undefined;
export const SILENT_ERROR_CONFIG: RequestConfig = { silentError: true };

const LONG_RUNNING_REQUEST_TIMEOUT = 45000;
export const LONG_RUNNING_REQUEST_CONFIG: RequestConfig = { timeout: LONG_RUNNING_REQUEST_TIMEOUT };
export const SILENT_LONG_RUNNING_REQUEST_CONFIG: RequestConfig = {
  ...LONG_RUNNING_REQUEST_CONFIG,
  silentError: true,
};

export function getEnvelope<T>(url: string, config?: RequestConfig) {
  return request.get<ApiEnvelope<T>, ApiEnvelope<T>>(url, config);
}

export function postEnvelope<T>(url: string, data?: Record<string, unknown> | FormData, config?: RequestConfig) {
  return request.post<ApiEnvelope<T>, ApiEnvelope<T>>(url, data, config);
}

export function putEnvelope<T>(url: string, data?: Record<string, unknown> | FormData, config?: RequestConfig) {
  return request.put<ApiEnvelope<T>, ApiEnvelope<T>>(url, data, config);
}

export function dataEnvelope<TData, TNextData>(response: ApiEnvelope<TData>, data: TNextData): ApiEnvelope<TNextData> {
  return {
    ...response,
    data,
  };
}

export function toRecord(value: unknown): Record<string, unknown> {
  return value && typeof value === 'object' ? (value as Record<string, unknown>) : {};
}

export { request };
