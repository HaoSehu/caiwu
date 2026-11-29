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
      .get<NotificationTemplateListResponse>({ url: '/admin/notification/templates', params })
      .then((response) => ({
        ...response,
        list: Array.isArray(response.list) ? response.list : [],
      })),
  // Go 契约无通知模板测试发送端点：显式拒绝。
  testNotificationTemplateSend: (_data: NotificationTemplateTestSendPayload) =>
    Promise.reject<NotificationTemplateTestSendResponse>(new Error('Go 未提供通知模板测试发送端点')),
  messageScenes: (params: { audience: MessageAudience }) =>
    request.get<MessageSceneListResponse>({ url: '/admin/message_scenes', params }),
  // Go 契约无消息场景详情/保存/批量端点：显式拒绝或空结果。
  messageSceneDetail: (_code: string, _params: { audience: MessageAudience }) =>
    Promise.reject<MessageSceneDetail>(new Error('Go 未提供消息场景详情端点')),
  saveMessageScene: (_code: string, _data: Record<string, unknown>) =>
    Promise.reject<MessageSceneDetail>(new Error('Go 未提供消息场景保存端点')),
  batchMessageScenes: (_data: Record<string, unknown>) => Promise.resolve({ updated: 0 }),
  /** 从当前短信插件的号码认证参数配置拉取内置验证码模板，并写回业务模板正文 */
  // Go 契约无验证码模板同步端点：显式拒绝。
  pullSmsVerifyCodeTemplates: () =>
    Promise.reject<Record<string, unknown>>(new Error('Go 未提供短信验证码模板同步端点')),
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
  // Go 契约无调度概览端点：返回空对象。
  overview: () => Promise.resolve({} as ScheduleOverview),
  queueJobs: (params: { queue: 'pending' | 'failed'; page?: number; page_size?: number }) =>
    request.get<Record<string, unknown>>({ url: '/admin/schedule_queue_jobs', params }),
  // Go 契约无队列任务删除/清理端点：显式拒绝。
  deleteQueueJob: (_queue: 'pending' | 'failed', _jobId: number | string) =>
    Promise.reject<Record<string, unknown>>(new Error('Go 未提供调度队列任务删除端点')),
  clearQueueJobs: (_queue: 'pending' | 'failed', _confirmText: string) =>
    Promise.reject<Record<string, unknown>>(new Error('Go 未提供调度队列清理端点')),
  // Go 触发需要具体 schedule id（POST /admin/schedules/{id}/trigger），旧接口只传 task：无对应。
  trigger: (_data: { task: string }) =>
    Promise.reject<Record<string, unknown>>(new Error('Go 未提供按任务名触发的调度端点')),
};
