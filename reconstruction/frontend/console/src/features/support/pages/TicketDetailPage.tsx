import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Button,
  Card,
  Comment,
  Descriptions,
  Divider,
  Empty,
  Form,
  Input,
  Message,
  Popconfirm,
  Result,
  Spin,
  Upload,
} from '@arco-design/web-react'
import { useNavigate, useParams } from 'react-router'

import {
  ALLOWED_ATTACHMENT_TYPES,
  MAX_ATTACHMENTS,
  apiFieldErrors,
  closeTicket,
  createTicketReply,
  getTicket,
  listTicketReplies,
  reopenTicket,
} from '../api'
import { formatTicketTime } from '../format'
import type { Ticket, TicketReply } from '../types'
import { ApiErrorBanner } from '../components/ApiErrorBanner'
import { AttachmentList } from '../components/AttachmentList'
import { QueryErrorState } from '../components/QueryErrorState'
import { TicketPriorityTag, TicketStatusTag, authorLabel } from '../components/TicketBadges'
import { useAttachmentUpload } from '../hooks/useAttachmentUpload'

interface ReplyFormValues {
  content: string
}

/**
 * 单条回复。
 *
 * **不展示内部回复**：`TicketReply.internal` 是员工内部的备注，客户视角不应出现。
 * 后端理应在客户端接口过滤，但前端也再挡一次——漏一次就会把内部沟通内容
 * 直接暴露给客户，这是不可逆的信息泄漏。
 *
 * `recalled_at` 非空表示作者已撤回：正文不再展示，只留一条「已撤回」痕迹，
 * 这样对话的时间顺序不会因为一条回复凭空消失而错乱。
 */
function ReplyItem({ reply }: { reply: TicketReply }) {
  const recalled = Boolean(reply.recalled_at)
  const isClient = reply.author_type === 'client'

  return (
    <Comment
      author={authorLabel(reply.author_type, reply.author_name)}
      datetime={formatTicketTime(reply.created_at)}
      avatar={
        <span
          style={{
            display: 'inline-flex',
            alignItems: 'center',
            justifyContent: 'center',
            width: 32,
            height: 32,
            borderRadius: '50%',
            background: isClient ? 'var(--color-primary-light-1)' : 'var(--color-fill-2)',
            color: 'var(--color-text-2)',
            fontSize: 12,
          }}
        >
          {isClient ? '我' : '客'}
        </span>
      }
      content={
        recalled ? (
          <span style={{ color: 'var(--color-text-3)' }}>该回复已撤回</span>
        ) : (
          <>
            {/* 保留换行：工单正文里的步骤/日志分行是可读性的一部分 */}
            <div style={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>{reply.content}</div>
            <AttachmentList items={reply.attachments} />
          </>
        )
      }
    />
  )
}

/**
 * 工单详情与回复。
 *
 * 数据：详情 `GET /client/tickets/{id}` + 回复 `GET /client/tickets/{id}/replies`。
 * 两者独立查询（互不依赖，并行更快）；详情成功后才启用回复查询——工单不存在时
 * 没必要再多打一个必然 404 的请求。
 *
 * 回复成功后**同时失效**详情与列表：详情里的 `status` 会被后端改回 `open`、
 * `reply_count`/`last_reply_at` 也会变；列表页的排序同样依赖这些字段。
 *
 * 关闭/重开：关闭后不能回复（后端对已关闭工单返回 409 `TKT_STATUS_INVALID`），
 * 因此输入区在关闭态换成「重开」按钮与说明，而不是给一个点了必失败的输入框。
 *
 * 后端 handler 可能尚未接线（503）：走 `QueryErrorState`，不会白屏。
 */
export function TicketDetailPage() {
  const params = useParams()
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const ticketId = params.id ?? ''

  const [form] = Form.useForm<ReplyFormValues>()
  const upload = useAttachmentUpload()

  const detail = useQuery({
    queryKey: ['console', 'support', 'ticket', ticketId],
    queryFn: () => getTicket(ticketId),
    enabled: ticketId !== '',
  })

  const replies = useQuery({
    queryKey: ['console', 'support', 'ticket', ticketId, 'replies'],
    queryFn: () => listTicketReplies(ticketId, 1),
    enabled: ticketId !== '' && detail.isSuccess,
  })

  const invalidateTicket = () => {
    void queryClient.invalidateQueries({ queryKey: ['console', 'support', 'ticket', ticketId] })
    void queryClient.invalidateQueries({ queryKey: ['console', 'support', 'tickets'] })
  }

  const reply = useMutation({
    mutationFn: (values: ReplyFormValues) =>
      createTicketReply(ticketId, {
        content: values.content.trim(),
        ...(upload.attachmentIds.length > 0 ? { attachment_ids: upload.attachmentIds } : {}),
      }),
    onSuccess: () => {
      form.resetFields()
      upload.reset()
      invalidateTicket()
    },
    onError: (error) => {
      const fields = apiFieldErrors(error)
      for (const [field, message] of fields) {
        if (field === 'content') {
          form.setFields({ content: { error: { message } } })
        }
      }
    },
  })

  const changeStatus = useMutation({
    mutationFn: (action: 'close' | 'reopen') =>
      action === 'close' ? closeTicket(ticketId) : reopenTicket(ticketId),
    onSuccess: (_data, action) => {
      Message.success(action === 'close' ? '工单已关闭' : '工单已重开')
      invalidateTicket()
    },
    // 失败（如 409 状态已变）由下方 ApiErrorBanner 展示；错误要留在页面上
  })

  const backToList = (
    <Button
      onClick={() => {
        void navigate('/tickets')
      }}
    >
      返回工单列表
    </Button>
  )

  if (ticketId === '') {
    return (
      <div>
        <Result
          status="404"
          title="链接缺少工单 ID"
          subTitle="请从工单列表进入详情。"
          extra={backToList}
        />
      </div>
    )
  }

  if (detail.isPending) {
    return <Spin tip="加载中…" style={{ display: 'block', margin: '80px auto' }} />
  }

  if (detail.isError) {
    return (
      <QueryErrorState
        error={detail.error}
        onRetry={() => {
          void detail.refetch()
        }}
        fallbackText="工单加载失败"
        extra={backToList}
      />
    )
  }

  const ticket: Ticket = detail.data
  const isClosed = ticket.status === 'closed'
  /** 正文可能缺省（列表视图不带 content）；统一成字符串再判断，避免 || 的空串陷阱 */
  const contentText = ticket.content ?? ''

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div style={{ display: 'flex', alignItems: 'center', gap: 12, flexWrap: 'wrap' }}>
        {backToList}
        <h2 style={{ margin: 0, fontSize: 16, fontWeight: 500 }}>
          {ticket.subject || '（无标题）'}
        </h2>
        <TicketStatusTag status={ticket.status} />
        <div style={{ flex: 1 }} />
        {isClosed ? (
          <Button
            loading={changeStatus.isPending}
            onClick={() => {
              changeStatus.mutate('reopen')
            }}
          >
            重开工单
          </Button>
        ) : (
          <Popconfirm
            title="关闭后将无法继续回复，确认关闭？"
            okText="确认关闭"
            cancelText="取消"
            onOk={() => {
              changeStatus.mutate('close')
            }}
          >
            <Button status="danger" loading={changeStatus.isPending}>
              关闭工单
            </Button>
          </Popconfirm>
        )}
      </div>

      {changeStatus.isError && <ApiErrorBanner error={changeStatus.error} />}

      <Card>
        <Descriptions
          column={2}
          colon="："
          data={[
            { label: '工单号', value: ticket.ticket_no || `#${ticket.id}` },
            { label: '分类', value: ticket.category ?? '—' },
            {
              label: '优先级',
              value: <TicketPriorityTag priority={ticket.priority} />,
            },
            { label: '创建时间', value: formatTicketTime(ticket.created_at) },
            { label: '最后回复', value: formatTicketTime(ticket.last_reply_at) },
            {
              label: '关联服务',
              value: ticket.service_id ?? '—',
            },
          ]}
        />

        <Divider />

        <div style={{ whiteSpace: 'pre-wrap', wordBreak: 'break-word' }}>
          {/* 空串与缺省都按「无描述」展示：两者对读者没有区别 */}
          {contentText === '' ? (
            <span style={{ color: 'var(--color-text-3)' }}>（无描述）</span>
          ) : (
            contentText
          )}
        </div>
        <AttachmentList items={ticket.attachments} />
      </Card>

      <Card title="沟通记录">
        {replies.isPending ? (
          <Spin tip="加载中…" style={{ display: 'block', margin: '24px auto' }} />
        ) : replies.isError ? (
          <QueryErrorState
            error={replies.error}
            onRetry={() => {
              void replies.refetch()
            }}
            fallbackText="回复加载失败"
          />
        ) : replies.data.data.length === 0 ? (
          <Empty description="还没有回复" style={{ margin: '24px 0' }} />
        ) : (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
            {/* 只渲染外部可见回复；internal 为员工内部备注，客户视角绝不展示 */}
            {replies.data.data
              .filter((r) => !r.internal)
              .map((r) => (
                <ReplyItem key={r.id} reply={r} />
              ))}
          </div>
        )}
      </Card>

      <Card title={isClosed ? '工单已关闭' : '回复'}>
        {isClosed ? (
          <div style={{ color: 'var(--color-text-2)' }}>
            工单已关闭，无法继续回复。如需补充信息，请点击上方「重开工单」后再回复。
          </div>
        ) : (
          <>
            {reply.isError && <ApiErrorBanner error={reply.error} />}
            <Form<ReplyFormValues>
              form={form}
              layout="vertical"
              onSubmit={(values) => {
                reply.mutate(values)
              }}
            >
              <Form.Item
                field="content"
                rules={[
                  { required: true, message: '请填写回复内容' },
                  { maxLength: 20000, message: '回复最多 20000 个字符' },
                ]}
              >
                <Input.TextArea
                  placeholder="补充说明、提供日志或截图…"
                  autoSize={{ minRows: 4, maxRows: 12 }}
                  maxLength={20000}
                  showWordLimit
                />
              </Form.Item>

              <Upload
                listType="picture-card"
                accept={ALLOWED_ATTACHMENT_TYPES.join(',')}
                limit={MAX_ATTACHMENTS}
                customRequest={upload.customRequest}
                fileList={upload.fileList}
                onChange={(list) => {
                  upload.setFileList(list)
                }}
              />

              <div style={{ marginTop: 12 }}>
                <Button
                  type="primary"
                  htmlType="submit"
                  loading={reply.isPending || upload.uploading > 0}
                  disabled={reply.isPending || upload.uploading > 0}
                >
                  {upload.uploading > 0 ? '图片上传中…' : '发送回复'}
                </Button>
              </div>
            </Form>
          </>
        )}
      </Card>
    </div>
  )
}
