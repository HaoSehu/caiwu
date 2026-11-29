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
    getEnvelope<V2TicketDetailPayload>(`/client/tickets/${id}`),
    getEnvelope<V2TicketRepliesPayload>(`/client/tickets/${id}/replies`, {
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
  tickets: (params?: QueryParams) => getEnvelope<PagedList<TicketRecord>>('/client/tickets', { params }),
  // Go 契约无「工单服务选项」端点：返回空信封，页面按无选项降级。
  ticketServiceOptions: (_params?: QueryParams) =>
    Promise.resolve({ code: 0, message: 'ok', data: [] as TicketServiceOption[] }),
  ticketDetail: (id: number | string) => v2TicketDetail(id),
  createTicket: (data: Record<string, unknown>) => request.post('/client/tickets', data),
  replyTicket: (id: number | string, data: Record<string, unknown>) =>
    request.post(`/client/tickets/${id}/replies`, data),
  // Go 契约无「撤回工单回复」端点：显式拒绝，不静默打旧后端。
  recallTicketReply: (_id: number | string, _replyId: number | string) =>
    Promise.reject(new Error('撤回工单回复尚未接入 Go 后端')),
  closeTicket: (id: number | string) => request.post(`/client/tickets/${id}/close`),
  uploadTicketImage: (data: FormData) =>
    postEnvelope<TicketImageUploadPayload>('/client/tickets/attachments', data, {
      headers: { 'Content-Type': 'multipart/form-data' },
    }),
};
