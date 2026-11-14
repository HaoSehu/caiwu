import {
  normalizeContentDetailPayload,
  normalizeContentListPayload,
  normalizeContentOverviewPayload,
  withNormalizedData,
} from '@caiwu/shared/content/contentNormalizer';

import type { QueryParams } from '@/api/http';
import { getEnvelope, putEnvelope, request } from '@/api/http';
import type {
  ContentDetailPayload,
  ContentListPayload,
  ContentOverviewPayload,
  ContentUnreadCountPayload,
} from '@/types/client';

export default {
  contentOverview: () =>
    getEnvelope<Record<string, unknown>>('/v2/client/content/overview').then((response) =>
      withNormalizedData<ContentOverviewPayload>(response, normalizeContentOverviewPayload),
    ),
  notices: (params?: QueryParams) =>
    getEnvelope<Record<string, unknown>>('/v2/client/notices', { params }).then((response) =>
      withNormalizedData<ContentListPayload>(response, normalizeContentListPayload),
    ),
  noticeDetail: (id: number | string) =>
    getEnvelope<Record<string, unknown>>(`/v2/client/notices/${id}`).then((response) =>
      withNormalizedData<ContentDetailPayload>(response, normalizeContentDetailPayload),
    ),
  noticeUnreadCount: () => getEnvelope<ContentUnreadCountPayload>('/v2/client/notices/unread-count'),
  markNoticeRead: (id: number | string) => putEnvelope<Record<string, unknown>>(`/v2/client/notices/${id}/read-state`),
  markAllNoticesRead: () => request.post('/v2/client/notices/mark-all-read'),

  // 站内信（铃铛：公告 + 个性化通知聚合）
};
