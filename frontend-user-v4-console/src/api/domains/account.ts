import {
  normalizeContentDetailPayload,
  normalizeContentListPayload,
  withNormalizedData,
} from '@caiwu/shared/content/contentNormalizer';

import type { QueryParams } from '@/api/http';
import { getEnvelope, putEnvelope, request } from '@/api/http';
import type { ContentDetailPayload, ContentListPayload } from '@/types/client';

export default {
  notificationUnreadCount: () => request.get('/v2/client/notifications/unread-count'),
  notificationFeed: (limit = 10) => request.get('/v2/client/notifications/feed', { params: { limit } }),
  notificationList: (params?: QueryParams) => request.get('/v2/client/notifications', { params }),
  markNotificationRead: (id: number | string) =>
    putEnvelope<Record<string, unknown>>(`/v2/client/notifications/${id}/read-state`),
  markAllNotificationsRead: () => request.post('/v2/client/notifications/mark-all-read'),
  helpArticles: (params?: QueryParams) =>
    getEnvelope<Record<string, unknown>>('/v2/client/help-articles', { params }).then((response) =>
      withNormalizedData<ContentListPayload>(response, normalizeContentListPayload),
    ),
  helpDetail: (id: number | string) =>
    getEnvelope<Record<string, unknown>>(`/v2/client/help-articles/${id}`).then((response) =>
      withNormalizedData<ContentDetailPayload>(response, normalizeContentDetailPayload),
    ),
};
