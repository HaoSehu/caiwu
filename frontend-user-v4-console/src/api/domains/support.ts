import type { QueryParams } from '@/api/http';
import { dataEnvelope, getEnvelope, postEnvelope, request } from '@/api/http';
import type {
  PagedList,
  TicketImageUploadPayload,
  TicketRecord,
  TicketReplyRecord,
  TicketServiceOption,
} from '@/types/client';

interface V2TicketDetailPayload {
  ticket?: TicketRecord | null;
}

type V2TicketRepliesPayload = PagedList<TicketReplyRecord>;

function v2TicketDetail(id: number | string) {
  return Promise.all([
    getEnvelope<V2TicketDetailPayload>(`/v2/client/tickets/${id}`),
    getEnvelope<V2TicketRepliesPayload>(`/v2/client/tickets/${id}/replies`, {
      params: { page: 1, page_size: 100 },
    }),
  ]).then(([detailResponse, repliesResponse]) => {
    const ticket = (detailResponse.data?.ticket || {}) as TicketRecord;

    return dataEnvelope(detailResponse, {
      ...ticket,
      replies: repliesResponse.data?.list || [],
    });
  });
}

export default {
  tickets: (params?: QueryParams) => getEnvelope<PagedList<TicketRecord>>('/v2/client/tickets', { params }),
  ticketServiceOptions: (params?: QueryParams) =>
    getEnvelope<TicketServiceOption[]>('/v2/client/tickets/service-options', { params }),
  ticketDetail: (id: number | string) => v2TicketDetail(id),
  createTicket: (data: Record<string, unknown>) => request.post('/v2/client/tickets', data),
  replyTicket: (id: number | string, data: Record<string, unknown>) =>
    request.post(`/v2/client/tickets/${id}/replies`, data),
  recallTicketReply: (id: number | string, replyId: number | string) =>
    postEnvelope<Record<string, unknown>>(`/v2/client/tickets/${id}/replies/${replyId}/recalls`),
  closeTicket: (id: number | string) => request.post(`/v2/client/tickets/${id}/closures`),
  uploadTicketImage: (data: FormData) =>
    postEnvelope<TicketImageUploadPayload>('/v2/client/tickets/upload-images', data, {
      headers: { 'Content-Type': 'multipart/form-data' },
    }),
};
