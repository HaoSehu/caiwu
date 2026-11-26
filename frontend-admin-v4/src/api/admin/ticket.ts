import { request, unwrapData } from '@/utils/request';

import type { TicketAdminUser, TicketAttachment, TicketDetail, TicketListParams, TicketRecord } from './types';

interface TicketV2AdminUsersPayload {
  list?: TicketAdminUser[];
}

interface TicketV2UploadPayload {
  attachment?: TicketAttachment;
}

/**
 * Go 工单状态（字符串）→ 前端共享状态码（数字）。
 *
 * 共享 `TICKET_STATUS_MAP` 的键是数字（0 开启 / 1 客户回复 / 2 员工回复 / 3 已关闭），
 * 而 Go 的 `ticketDTO.status` 是字符串 `open/in_progress/resolved/closed`。
 * 不做这层映射，列表与详情的状态列会一律显示「未知」，按状态筛选也永远筛不到。
 *
 * 映射口径（Go 的 4 态更接近工单生命周期，共享映射更接近「谁在等谁」）：
 *   open        → 0 开启（尚无员工接手）
 *   in_progress → 1 客户回复（员工已接手、等客户）—— 语义最接近的非关闭态
 *   resolved    → 2 员工回复（已解决、等关闭）
 *   closed      → 3 已关闭
 * 该映射是有损的（Go 的 in_progress 与前端「客户回复」并非同一概念），
 * 之所以仍然这么做：在未改共享映射的前提下，它能让状态可读且筛选可用；
 * 彻底对齐应改为前端直接消费字符串枚举，那是一次跨三端的改动。
 */
const TICKET_STATUS_FROM_GO: Record<string, number> = {
  open: 0,
  in_progress: 1,
  resolved: 2,
  closed: 3,
};

/** 反向：前端数字状态码 → Go 的筛选参数值。 */
const TICKET_STATUS_TO_GO: Record<string, string> = {
  '0': 'open',
  '1': 'in_progress',
  '2': 'resolved',
  '3': 'closed',
};

/**
 * Go 优先级（字符串）→ 前端数字码。
 *
 * 共享优先级映射同样以数字 1..4 为键，而 Go 输出 `low/normal/high/urgent`。
 * 不映射会让优先级列整列显示 `--`。
 */
const TICKET_PRIORITY_FROM_GO: Record<string, number> = {
  low: 1,
  normal: 2,
  high: 3,
  urgent: 4,
};

/** 反向：前端数字优先级 → Go 的筛选参数值。 */
const TICKET_PRIORITY_TO_GO: Record<string, string> = {
  '1': 'low',
  '2': 'normal',
  '3': 'high',
  '4': 'urgent',
};

/** 把工单记录里的字符串状态/优先级换成前端数字码。 */
function normalizeTicketEnums<T extends { status?: string | number; priority?: string | number }>(row: T): T {
  const out: Record<string, unknown> = { ...row };
  const status = out.status;
  if (typeof status === 'string') {
    const mapped = TICKET_STATUS_FROM_GO[status];
    if (mapped !== undefined) out.status = mapped;
  }
  const priority = out.priority;
  if (typeof priority === 'string') {
    const mapped = TICKET_PRIORITY_FROM_GO[priority];
    if (mapped !== undefined) out.priority = mapped;
  }
  return out as T;
}

/**
 * 取工单详情。
 *
 * Go 侧 `GET /admin/tickets/{id}` 的响应**内嵌了 replies**（`ticketDetailDTO`），
 * 一次请求即可拿全；旧 /v2 需要再打一次 `/replies` 分页接口。少一次往返，
 * 也避免了「详情与回复来自两个时刻」的不一致。
 */
async function fetchTicketDetail(id: number | string): Promise<TicketDetail> {
  const raw = await request.get({ url: `/admin/tickets/${id}` });
  const ticket = unwrapData<TicketDetail>(raw) || ({} as TicketDetail);
  return normalizeTicketEnums({ ...ticket, replies: ticket.replies || [] });
}

export const ticketsApi = {
  list: async (params: TicketListParams) => {
    // 状态/优先级筛选要把前端的数字码翻译成 Go 的字符串值；
    // 否则后端按未知枚举解析，筛不到任何数据。
    const wireParams = { ...params } as Record<string, unknown>;
    if (wireParams.status !== undefined && wireParams.status !== '') {
      const mapped = TICKET_STATUS_TO_GO[String(wireParams.status)];
      if (mapped) wireParams.status = mapped;
    }
    if (wireParams.priority !== undefined && wireParams.priority !== '') {
      const mapped = TICKET_PRIORITY_TO_GO[String(wireParams.priority)];
      if (mapped) wireParams.priority = mapped;
    }
    const page = unwrapData<{ list?: TicketRecord[]; total?: number; page?: number; page_size?: number }>(
      await request.get({ url: '/admin/tickets', params: wireParams }),
    );
    return { ...page, list: (page?.list || []).map(normalizeTicketEnums) };
  },
  summary: async () => unwrapData<Record<string, unknown>>(await request.get({ url: '/admin/tickets/summary' })),
  detail: (id: number | string) => fetchTicketDetail(id),
  // Go 侧无 admin-users 端点（旧 /v2 用它列出可指派的管理员），暂时保留。
  adminUsers: () => request.get<TicketV2AdminUsersPayload>({ url: '/v2/admin/tickets/admin-users' }),
  // 路径改名：/closures → /close。
  close: (id: number | string) => request.post({ url: `/admin/tickets/${id}/close` }),
  // 指派：旧 PUT /assignment → Go POST /assign，且字段是 `assignee_id`。
  assign: (id: number | string, data: { assignee_id?: number | string | null }) =>
    request.post({ url: `/admin/tickets/${id}/assign`, data }),
  // 回复：Go 的 `attachments` 是对象数组（`{name,url,size_bytes}`），
  // 而页面给的是已上传附件的路径字符串数组，这里做一次转换。
  reply: (id: number | string, data: { content?: string; attachments?: string[]; quote_reply_id?: number | string }) =>
    request.post({
      url: `/admin/tickets/${id}/replies`,
      data: {
        content: data.content ?? '',
        attachments: (data.attachments ?? []).map((path) => ({
          name: path.split('/').pop() || path,
          url: path,
          size_bytes: 0,
        })),
        quote_reply_id: data.quote_reply_id ?? null,
      },
    }),
  // Go 侧无回复撤回端点，暂时保留 /v2。
  recall: (id: number | string, replyId: number | string) =>
    request.post({ url: `/v2/admin/tickets/${id}/replies/${replyId}/recalls` }),
  // Go 侧无图片上传端点，暂时保留 /v2。
  uploadImage: (data: FormData) =>
    request
      .post<TicketV2UploadPayload>({
        url: '/v2/admin/tickets/upload-images',
        data,
        headers: { 'Content-Type': 'multipart/form-data' },
      })
      .then((response) => response.attachment || {}),
};
