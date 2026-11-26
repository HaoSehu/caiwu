import {
  normalizeContentDetailPayload,
  normalizeContentListPayload,
  withNormalizedData,
} from '@caiwu/shared/content/contentNormalizer';

import type { QueryParams } from '@/api/http';
import { getEnvelope, putEnvelope, request } from '@/api/http';
import type { ContentDetailPayload, ContentListPayload } from '@/types/client';

export default {
  notificationUnreadCount: () => request.get('/client/notifications/unread_count'),
  notificationFeed: (limit = 10) => request.get('/client/notifications/feed', { params: { limit } }),
  notificationList: (params?: QueryParams) => request.get('/client/notifications', { params }),
  markNotificationRead: (id: number | string) =>
    putEnvelope<Record<string, unknown>>(`/client/notifications/${id}/read_state`),
  markAllNotificationsRead: () => request.put('/client/notices/read_all'),
  helpArticles: (params?: QueryParams) =>
    getEnvelope<Record<string, unknown>>('/client/help_articles', { params }).then((response) =>
      withNormalizedData<ContentListPayload>(response, normalizeContentListPayload),
    ),
  helpDetail: (id: number | string) =>
    getEnvelope<Record<string, unknown>>(`/client/help_articles/${id}`).then((response) =>
      withNormalizedData<ContentDetailPayload>(response, normalizeContentDetailPayload),
    ),
};
