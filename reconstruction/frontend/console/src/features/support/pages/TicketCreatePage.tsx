import { useMutation } from '@tanstack/react-query'
import { Button, Card, Form, Input, Select, Upload } from '@arco-design/web-react'
import { useNavigate } from 'react-router'

import { ALLOWED_ATTACHMENT_TYPES, MAX_ATTACHMENTS, apiFieldErrors, createTicket } from '../api'
import { TICKET_PRIORITIES } from '../types'
import type { TicketPriority } from '../types'
import { ApiErrorBanner } from '../components/ApiErrorBanner'
import { useAttachmentUpload } from '../hooks/useAttachmentUpload'

const FormItem = Form.Item

/**
 * 受理分类。
 *
 * 取值沿用旧系统 `TicketService::DEPARTMENTS`（sales/support/billing/abuse，
 * 见 MIGRATION-MAP），展示名用「技术支持/销售/财务/投诉」。
 * 不提供自由输入：分类决定工单落到哪个队列，乱写会让工单没人认领。
 */
const CATEGORY_OPTIONS = [
  { label: '技术支持', value: 'support' },
  { label: '销售', value: 'sales' },
  { label: '财务', value: 'billing' },
  { label: '投诉', value: 'abuse' },
]

const PRIORITY_OPTIONS = TICKET_PRIORITIES.map((p) => ({ label: priorityLabel(p), value: p }))

function priorityLabel(p: TicketPriority): string {
  switch (p) {
    case 'low':
      return '低'
    case 'normal':
      return '中'
    case 'high':
      return '高'
    case 'urgent':
      return '紧急'
    default:
      return p
  }
}

/** 表单值。字段名与后端 JSON 同名，避免提交前再做一层映射。 */
interface CreateTicketFormValues {
  subject: string
  category: string
  content: string
  priority: TicketPriority
}

/**
 * 创建工单。
 *
 * 数据口径：`POST /api/v1/client/tickets`，userID 由后端从 JWT 取。
 * 附件走两段式上传（见 `hooks/useAttachmentUpload.ts`），提交时只带 attachment id。
 *
 * 幂等性：创建工单不是资金写操作，OpenAPI 未要求 Idempotency-Key；重复提交由
 * `busy` 禁用按钮兜住（全局 mutation `retry: false`，见 main.tsx）。
 *
 * 后端 handler 可能尚未接线（503）：错误由 `ApiErrorBanner` 展示 title/detail/
 * code/request_id；表单保持可编辑，已上传的附件不丢。
 */
export function TicketCreatePage() {
  const navigate = useNavigate()
  const [form] = Form.useForm<CreateTicketFormValues>()
  const upload = useAttachmentUpload()

  const create = useMutation({
    mutationFn: (values: CreateTicketFormValues) =>
      createTicket({
        subject: values.subject.trim(),
        category: values.category,
        content: values.content.trim(),
        priority: values.priority,
        ...(upload.attachmentIds.length > 0 ? { attachment_ids: upload.attachmentIds } : {}),
      }),
    onSuccess: (ticket) => {
      void navigate(`/tickets/${encodeURIComponent(ticket.id)}`, { replace: true })
    },
    onError: (error) => {
      // 422 的字段级错误回填到对应表单项；通用原因由 ApiErrorBanner 内联展示。
      // 用 setFields 而不是 Message：错误要停在那里让人改，而不是 3 秒后消失。
      const fields = apiFieldErrors(error)
      for (const [field, message] of fields) {
        if (
          field === 'subject' ||
          field === 'category' ||
          field === 'content' ||
          field === 'priority'
        ) {
          form.setFields({ [field]: { error: { message } } })
        }
      }
    },
  })

  const busy = create.isPending || upload.uploading > 0

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16, maxWidth: 820 }}>
      <div style={{ display: 'flex', alignItems: 'center', gap: 12 }}>
        <Button
          onClick={() => {
            void navigate('/tickets')
          }}
        >
          返回列表
        </Button>
        <h2 style={{ margin: 0, fontSize: 16, fontWeight: 500 }}>提交工单</h2>
      </div>

      <Card>
        {create.isError && <ApiErrorBanner error={create.error} />}

        <Form<CreateTicketFormValues>
          form={form}
          layout="vertical"
          initialValues={{ category: 'support', priority: 'normal' }}
          onSubmit={(values) => {
            create.mutate(values)
          }}
        >
          <FormItem
            label="标题"
            field="subject"
            rules={[
              { required: true, message: '请填写标题' },
              { maxLength: 128, message: '标题最多 128 个字符' },
            ]}
          >
            <Input placeholder="一句话说明问题，例如：华东 2 区实例无法 SSH 登录" maxLength={128} />
          </FormItem>

          <div style={{ display: 'flex', gap: 16, flexWrap: 'wrap' }}>
            <FormItem
              label="分类"
              field="category"
              style={{ flex: '1 1 220px' }}
              rules={[{ required: true, message: '请选择分类' }]}
            >
              <Select options={CATEGORY_OPTIONS} placeholder="请选择" />
            </FormItem>
            <FormItem label="优先级" field="priority" style={{ flex: '1 1 220px' }}>
              <Select options={PRIORITY_OPTIONS} />
            </FormItem>
          </div>

          <FormItem
            label="问题描述"
            field="content"
            rules={[
              { required: true, message: '请填写问题描述' },
              { maxLength: 20000, message: '描述最多 20000 个字符' },
            ]}
          >
            <Input.TextArea
              placeholder="请描述现象、发生时间、已尝试的操作。附上截图能更快定位。"
              autoSize={{ minRows: 8, maxRows: 20 }}
              maxLength={20000}
              showWordLimit
            />
          </FormItem>

          <FormItem label={`图片附件（最多 ${String(MAX_ATTACHMENTS)} 张，单张 ≤ 5 MB）`}>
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
            <div style={{ color: 'var(--color-text-3)', fontSize: 12, marginTop: 4 }}>
              选择即开始上传；上传完成前无法提交。删除图片会自动从提交内容中移除。
            </div>
          </FormItem>

          <Button type="primary" htmlType="submit" loading={busy} disabled={busy}>
            {upload.uploading > 0 ? '图片上传中…' : '提交工单'}
          </Button>
        </Form>
      </Card>
    </div>
  )
}
