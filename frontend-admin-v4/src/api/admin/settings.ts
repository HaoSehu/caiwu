import { request, unwrapData } from '@/utils/request';

import type {
  MessageAudience,
  MessageSceneDetail,
  MessageSceneListResponse,
  NotificationTemplateItem,
  NotificationTemplateTestSendPayload,
  NotificationTemplateTestSendResponse,
  ScheduleOverview,
  SettingItem,
} from './types';

interface NotificationTemplateListResponse {
  list?: NotificationTemplateItem[];
  total?: number;
}

/** Go 的分组视图 → 页面消费的扁平设置项列表。 */
function flattenSettingGroups(raw: unknown): SettingItem[] {
  const groups = unwrapData<Array<Record<string, unknown>>>(raw);
  if (!Array.isArray(groups)) return [];
  const out: SettingItem[] = [];
  for (const g of groups) {
    const groupCode = String(g.group ?? '');
    const items = Array.isArray(g.items) ? (g.items as Record<string, unknown>[]) : [];
    for (const it of items) {
      out.push({
        key: String(it.key ?? ''),
        // 页面的 group 从分组名取；Go 的 Item 本身不带 group。
        group: groupCode,
        label: String(it.label ?? ''),
        value: it.value as string | number | boolean | null,
        is_secret: Boolean(it.secret),
        has_value: Boolean(it.configured),
        // Go 给 value_preview；页面的 masked_value 用它。
        masked_value: (it.value_preview as string | null | undefined) ?? '',
      } as SettingItem);
    }
  }
  return out;
}

export const settingsApi = {
  list: async (params?: Record<string, unknown>) => {
    const items = flattenSettingGroups(await request.get({ url: '/admin/settings', params }));
    return { list: items, total: items.length, page: 1, page_size: items.length } as {
      list: SettingItem[];
      total: number;
      page: number;
      page_size: number;
    };
  },
  notificationTemplates: (params?: { channel?: 'email' | 'sms' }) =>
    request
      .get<NotificationTemplateListResponse>({ url: '/v2/admin/notification-templates', params })
      .then((response) => ({
        ...response,
        list: Array.isArray(response.list) ? response.list : [],
      })),
  testNotificationTemplateSend: (data: NotificationTemplateTestSendPayload) =>
    request.post<NotificationTemplateTestSendResponse>({ url: '/v2/admin/notification-templates/test-send', data }),
  messageScenes: (params: { audience: MessageAudience }) =>
    request.get<MessageSceneListResponse>({ url: '/v2/admin/message-scenes', params }),
  messageSceneDetail: (code: string, params: { audience: MessageAudience }) =>
    request.get<MessageSceneDetail>({ url: `/v2/admin/message-scenes/${encodeURIComponent(code)}`, params }),
  saveMessageScene: (code: string, data: Record<string, unknown>) =>
    request.put<MessageSceneDetail>({ url: `/v2/admin/message-scenes/${encodeURIComponent(code)}`, data }),
  batchMessageScenes: (data: Record<string, unknown>) =>
    request.post<{ updated: number }>({ url: '/v2/admin/message-scenes/batch', data }),
  /** 从当前短信插件的号码认证参数配置拉取内置验证码模板，并写回业务模板正文 */
  pullSmsVerifyCodeTemplates: () =>
    request.post<Record<string, unknown>>({ url: '/v2/admin/notification-templates/sms/verify-code-sync' }),
  // Go 侧是 PUT + {group, values}；旧 /v2 是 POST 平铺键值。
  // 页面调用方传的是 `{ group, values }` 形状时直接透传，否则包成单组。
  save: (data: Record<string, unknown>) => {
    const hasShape = 'group' in data && 'values' in data;
    const body = hasShape ? data : { group: String(data.group ?? 'general'), values: data };
    return request.put({ url: '/admin/settings', data: body });
  },
  // Go 侧读密钥是 PUT（不是 GET），且会返回明文——语义是「主动揭示」，与契约一致。
  revealSecret: async (group: string, key: string) => {
    const raw = unwrapData<Record<string, unknown>>(
      await request.put({ url: `/admin/settings/${encodeURIComponent(group)}/secrets/${encodeURIComponent(key)}` }),
    );
    return { group, key, value: raw?.value };
  },
};

export const schedulesApi = {
  overview: () => request.get<ScheduleOverview>({ url: '/v2/admin/schedules/overview' }),
  queueJobs: (params: { queue: 'pending' | 'failed'; page?: number; page_size?: number }) =>
    request.get<Record<string, unknown>>({ url: '/v2/admin/schedule-queue-jobs', params }),
  deleteQueueJob: (queue: 'pending' | 'failed', jobId: number | string) =>
    request.delete<Record<string, unknown>>({ url: `/v2/admin/schedule-queue-jobs/${queue}/${jobId}` }),
  clearQueueJobs: (queue: 'pending' | 'failed', confirmText: string) =>
    request.delete<Record<string, unknown>>({
      url: `/v2/admin/schedule-queue-jobs/${queue}`,
      data: { confirm_text: confirmText },
    }),
  trigger: (data: { task: string }) =>
    request.post<Record<string, unknown>>({ url: '/v2/admin/schedule-triggers', data }).then((response) => {
      const detail = (response as { detail?: { task?: Record<string, unknown> } }).detail;
      return (detail?.task || response) as Record<string, unknown>;
    }),
};
