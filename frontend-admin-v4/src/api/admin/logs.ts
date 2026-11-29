import { request } from '@/utils/request';

import type { LogCleanupPayload, LogListParams, PaginatedList } from './types';

type LogChannel = 'activity' | 'runtime' | 'admin-logins' | 'api' | 'sms' | 'email' | 'tasks' | 'gateway';

interface V2LogPage {
  list?: Record<string, unknown>[];
  total?: number;
  page?: number;
  page_size?: number;
  summary?: Record<string, unknown>;
}

function toV2Params(params: LogListParams = {}) {
  const { include_summary = false, ...rest } = params;

  return {
    ...rest,
    include_summary: include_summary ? 1 : 0,
  };
}

function toV2SummaryParams(params: LogListParams = {}) {
  const { page: _page, page_size: _pageSize, include_summary: _includeSummary, ...rest } = params;
  return rest;
}

function listChannel(channel: LogChannel, params: LogListParams): Promise<PaginatedList> {
  return request.get<V2LogPage>({ url: `/admin/logs/${channel}`, params: toV2Params(params) }).then((payload) => ({
    list: (payload.list || []).map(toLegacyLogRow),
    total: Number(payload.total || 0),
    page: Number(payload.page || params.page || 1),
    page_size: Number(payload.page_size || params.page_size || 20),
    summary: payload.summary || {},
  }));
}

function summaryChannel(channel: LogChannel, params: LogListParams): Promise<Record<string, unknown>> {
  return request.get<Record<string, unknown>>({
    url: `/admin/log_summaries/${channel}`,
    params: toV2SummaryParams(params),
  });
}

// Go 契约无单条日志详情端点：返回空对象。
function detailChannel(_channel: LogChannel, _id: number | string): Promise<Record<string, unknown>> {
  return Promise.resolve({});
}

function toLegacyLogRow(row: Record<string, unknown>): Record<string, unknown> {
  const message = String(row.message_excerpt || row.error_excerpt || '');
  const context = String(row.context_excerpt || '');

  return {
    ...row,
    message,
    content: message,
    description: message,
    error_msg: row.error_excerpt || '',
    detail: context,
    context,
  };
}

export const logsApi = {
  sms: (params: LogListParams) => listChannel('sms', params),
  smsSummary: (params: LogListParams) => summaryChannel('sms', params),
  email: (params: LogListParams) => listChannel('email', params),
  emailSummary: (params: LogListParams) => summaryChannel('email', params),
  api: (params: LogListParams) => listChannel('api', params),
  tasks: (params: LogListParams) => listChannel('tasks', params),
  tasksSummary: (params: LogListParams) => summaryChannel('tasks', params),
  runtime: (params: LogListParams) => listChannel('runtime', params),
  runtimeSummary: (params: LogListParams) => summaryChannel('runtime', params),
  activity: (params: LogListParams) => listChannel('activity', params),
  activitySummary: (params: LogListParams) => summaryChannel('activity', params),
  adminLogins: (params: LogListParams) => listChannel('admin-logins', params),
  gateway: (params: LogListParams) => listChannel('gateway', params),
  detail: (channel: LogChannel, id: number | string) => detailChannel(channel, id),
  // Go 契约无清理概览端点：返回空对象。
  cleanupOverview: () => Promise.resolve({} as Record<string, unknown>),
  cleanup: (data: LogCleanupPayload) =>
    request
      .post<{ detail?: { cleanup?: Record<string, unknown> } } | Record<string, unknown>>({
        url: '/admin/log_cleanups',
        data,
      })
      .then((response) => {
        const detail = (response as { detail?: { cleanup?: Record<string, unknown> } }).detail;
        return detail?.cleanup || response;
      }),
};
