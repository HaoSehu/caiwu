import { useEffect, useState } from 'react'
import { keepPreviousData, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Button,
  Checkbox,
  Empty,
  Form,
  Input,
  InputNumber,
  Message,
  Modal,
  Popconfirm,
  Select,
  Space,
  Spin,
  Switch,
  Table,
  Tag,
} from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'

import { ApiErrorBanner } from '@/shared/ui/ApiErrorBanner'
import {
  LIST_PAGE_SIZE,
  listAdminArticles,
  publishArticle,
  updateArticle,
} from '../api'
import type {
  AdminArticleSummary,
  ArticleKind,
  ArticleStatus,
  ArticleWriteBody,
} from '../api'

const FormItem = Form.Item
const Option = Select.Option

/** 类型的中文名（列表与编辑下拉共用，避免两处文案漂移）。 */
const KIND_LABEL: Record<ArticleKind, string> = {
  notice: '公告',
  help: '帮助',
}

/** 状态的中文名与标签色（Arco 的语义色，不做自定义发光/渐变）。 */
const STATUS_META: Record<ArticleStatus, { label: string; color: string }> = {
  draft: { label: '草稿', color: 'gray' },
  published: { label: '已发布', color: 'green' },
  offline: { label: '已下线', color: 'red' },
}

const KIND_OPTIONS = [
  { label: KIND_LABEL.notice, value: 'notice' },
  { label: KIND_LABEL.help, value: 'help' },
]

const STATUS_OPTIONS = [
  { label: STATUS_META.draft.label, value: 'draft' },
  { label: STATUS_META.published.label, value: 'published' },
  { label: STATUS_META.offline.label, value: 'offline' },
]

/** 编辑表单的字段集合（与后端全量替换契约一致）。 */
interface ArticleFormValues {
  title: string
  slug: string
  kind: ArticleKind
  summary: string
  content: string
  keywords: string
  cover_image: string
  is_pinned: boolean
  is_recommended: boolean
  sort_order: number
  publish_at: string
  require_reread_at: string
  operator: string
  remark: string
}

// ── 类型守卫：Arco 的 onChange 形参是 any，不允许直接断言 ──────────────

function isArticleKind(value: unknown): value is ArticleKind {
  return value === 'notice' || value === 'help'
}

function isArticleStatus(value: unknown): value is ArticleStatus {
  return value === 'draft' || value === 'published' || value === 'offline'
}

/**
 * 时间展示。
 *
 * 后端一律 UTC（RFC 3339），这里**只做排版不做时区换算**：换算会让人拿页面上
 * 的时间去和审计日志里的 UTC 时间对比时对不上，排查客诉时反而多一层心智负担。
 */
function formatInstant(value: string | null): string {
  if (value === null) return '—'
  return value.replace('T', ' ').replace('Z', ' UTC')
}

function emptyToNull(value: string): string | null {
  const trimmed = value.trim()
  return trimmed === '' ? null : trimmed
}

/** 列表行 → 编辑表单初值（只填列表接口确实返回的字段）。 */
function initialValuesFor(row: AdminArticleSummary): Partial<ArticleFormValues> {
  return {
    title: row.title,
    slug: row.slug,
    kind: row.kind,
    summary: row.summary ?? '',
    // 列表接口不返回正文与关键词（见 api.ts 的说明），这两项必须由运营重新填写
    content: '',
    keywords: '',
    cover_image: row.cover_image ?? '',
    is_pinned: row.is_pinned,
    is_recommended: row.is_recommended,
    sort_order: row.sort_order,
    publish_at: row.publish_at ?? '',
    require_reread_at: '',
    operator: row.operator ?? '',
    remark: row.remark ?? '',
  }
}

/**
 * 表单值 → 写请求体。
 *
 * 每个字段都显式发送：后端 PATCH 是**全量替换**，省略的可选标量会落成 NULL。
 * category_id 取自列表行原值（本页不提供改分类，但全量替换必须把它带回去，
 * 否则保存一次就会把文章从分类里摘掉）。
 */
function toWriteBody(row: AdminArticleSummary, values: ArticleFormValues): ArticleWriteBody {
  return {
    kind: values.kind,
    category_id: row.category_id,
    title: values.title.trim(),
    slug: values.slug.trim(),
    summary: emptyToNull(values.summary),
    content: values.content,
    keywords: emptyToNull(values.keywords),
    cover_image: emptyToNull(values.cover_image),
    is_pinned: values.is_pinned,
    is_recommended: values.is_recommended,
    sort_order: values.sort_order,
    publish_at: emptyToNull(values.publish_at),
    require_reread_at: emptyToNull(values.require_reread_at),
    operator: emptyToNull(values.operator),
    remark: emptyToNull(values.remark),
  }
}

/** RFC 3339 的宽松形状校验（真正的合法性由服务端判定，这里只挡明显笔误）。 */
function isRfc3339(value: string): boolean {
  return /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$/.test(value)
}

/**
 * 文章列表（管理端，含草稿与已软删）。
 *
 * 与公开站点列表的差别：这里默认把草稿、已下线一起列出来——`/site/articles`
 * 只返回 published 且已到发布时间的内容，管理端看不到草稿就等于「写完就找不到了」。
 *
 * 两个刻意的限制（都源于当前后端契约，不是页面偷懒）：
 *   1. 列表接口不返回正文 / keywords / require_reread_at，而 PATCH 是全量替换。
 *      因此编辑抽屉要求运营显式重填正文，并在顶部提示会覆盖这三项；正文为空
 *      时禁止保存，避免「点一下保存把正文清空」这种不可自证的事故。
 *   2. 发布不是幂等操作（每次发布刷新 publish_at），所以草稿/已下线才显示按钮，
 *      已发布行不提供「再发布一次」。
 */
export function ArticleListPage() {
  const queryClient = useQueryClient()
  const [form] = Form.useForm<ArticleFormValues>()

  const [page, setPage] = useState(1)
  const [kind, setKind] = useState<ArticleKind | undefined>(undefined)
  const [status, setStatus] = useState<ArticleStatus | undefined>(undefined)
  const [keyword, setKeyword] = useState('')
  const [keywordDraft, setKeywordDraft] = useState('')
  const [includeDeleted, setIncludeDeleted] = useState(false)
  const [editing, setEditing] = useState<AdminArticleSummary | null>(null)

  const articles = useQuery({
    queryKey: ['content', 'articles', page, kind, status, keyword, includeDeleted],
    queryFn: () =>
      listAdminArticles({
        page,
        pageSize: LIST_PAGE_SIZE,
        kind,
        status,
        keyword,
        includeDeleted,
      }),
    // 翻页/改筛选时保留上一页数据，避免表格整块闪成加载态
    placeholderData: keepPreviousData,
  })

  const publishMutation = useMutation({
    mutationFn: (id: string) => publishArticle(id),
    onSuccess: () => {
      Message.success('已发布')
      void queryClient.invalidateQueries({ queryKey: ['content', 'articles'] })
    },
  })

  const updateMutation = useMutation({
    mutationFn: (vars: { id: string; body: ArticleWriteBody }) =>
      updateArticle(vars.id, vars.body),
    onSuccess: () => {
      Message.success('已保存')
      setEditing(null)
      void queryClient.invalidateQueries({ queryKey: ['content', 'articles'] })
    },
  })

  // 打开编辑抽屉时用行数据回填；关闭时清空，避免下一条文章看到上一条的残值
  useEffect(() => {
    form.resetFields()
    if (editing !== null) {
      form.setFieldsValue(initialValuesFor(editing))
    }
  }, [editing, form])

  const openEdit = (row: AdminArticleSummary) => {
    updateMutation.reset()
    setEditing(row)
  }

  const submitEdit = () => {
    if (editing === null) return
    updateMutation.reset()
    void form
      .validate()
      .then((values) => {
        updateMutation.mutate({ id: editing.id, body: toWriteBody(editing, values) })
      })
      .catch(() => {
        // 校验失败时 Arco 已在字段下方展示具体原因，这里无需再弹提示
      })
  }

  const resetFilters = () => {
    setKind(undefined)
    setStatus(undefined)
    setKeyword('')
    setKeywordDraft('')
    setIncludeDeleted(false)
    setPage(1)
  }

  const columns: TableColumnProps<AdminArticleSummary>[] = [
    { title: 'ID', dataIndex: 'id', width: 90 },
    {
      title: '标题',
      dataIndex: 'title',
      render: (_: unknown, row: AdminArticleSummary) => (
        <Space size={6}>
          <span>{row.title}</span>
          {row.deleted_at !== null && <Tag color="gray">已删除</Tag>}
        </Space>
      ),
    },
    {
      title: 'slug',
      dataIndex: 'slug',
      width: 220,
      render: (_: unknown, row: AdminArticleSummary) => (
        <span style={{ color: 'var(--color-text-3)' }}>{row.slug}</span>
      ),
    },
    {
      title: '类型',
      dataIndex: 'kind',
      width: 90,
      render: (_: unknown, row: AdminArticleSummary) => (
        <Tag color={row.kind === 'notice' ? 'arcoblue' : 'cyan'}>{KIND_LABEL[row.kind]}</Tag>
      ),
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 100,
      render: (_: unknown, row: AdminArticleSummary) => {
        const meta = STATUS_META[row.status]
        return <Tag color={meta.color}>{meta.label}</Tag>
      },
    },
    {
      title: '置顶',
      dataIndex: 'is_pinned',
      width: 80,
      render: (_: unknown, row: AdminArticleSummary) =>
        row.is_pinned ? <Tag color="orange">置顶</Tag> : <span style={{ color: 'var(--color-text-4)' }}>—</span>,
    },
    {
      title: '发布时间',
      dataIndex: 'publish_at',
      width: 190,
      render: (_: unknown, row: AdminArticleSummary) => formatInstant(row.publish_at),
    },
    {
      title: '操作',
      width: 150,
      render: (_: unknown, row: AdminArticleSummary) => {
        const deleted = row.deleted_at !== null
        // 已发布行不提供再次发布：状态机拒绝同状态转换，且重复发布会刷新 publish_at
        const canPublish = !deleted && (row.status === 'draft' || row.status === 'offline')
        return (
          <Space size={4}>
            <Popconfirm
              title={`确认发布「${row.title}」？发布后站点立即可见（定时发布时间已过时）。`}
              disabled={!canPublish}
              onOk={() => {
                publishMutation.mutate(row.id)
              }}
            >
              <Button
                type="text"
                size="mini"
                disabled={!canPublish}
                loading={publishMutation.isPending && publishMutation.variables === row.id}
              >
                发布
              </Button>
            </Popconfirm>
            <Button
              type="text"
              size="mini"
              disabled={deleted}
              onClick={() => {
                openEdit(row)
              }}
            >
              编辑
            </Button>
          </Space>
        )
      },
    },
  ]

  const renderBody = () => {
    if (articles.isPending) {
      return <Spin tip="加载中…" style={{ display: 'block', margin: '80px auto' }} />
    }
    if (articles.isError) {
      return (
        <>
          <ApiErrorBanner error={articles.error} />
          <Empty description="文章列表加载失败" />
        </>
      )
    }
    return (
      <Table<AdminArticleSummary>
        rowKey="id"
        columns={columns}
        data={articles.data.data}
        loading={articles.isFetching}
        noDataElement={<Empty description="暂无文章" />}
        pagination={{
          current: page,
          pageSize: LIST_PAGE_SIZE,
          total: articles.data.meta.total,
          showTotal: true,
          onChange: (nextPage: number) => {
            setPage(nextPage)
          },
        }}
        border={{ wrapper: true, cell: true }}
        scroll={{ x: 1100 }}
      />
    )
  }

  return (
    <div>
      {/* 平实管理端：工具栏就是一行表单控件，不套浮卡、不加渐变头 */}
      <Space wrap size={8} style={{ marginBottom: 12 }}>
        <Select
          placeholder="全部类型"
          allowClear
          style={{ width: 130 }}
          value={kind ?? ''}
          onChange={(value: unknown) => {
            setKind(isArticleKind(value) ? value : undefined)
            setPage(1)
          }}
        >
          {KIND_OPTIONS.map((item) => (
            <Option key={item.value} value={item.value}>
              {item.label}
            </Option>
          ))}
        </Select>

        <Select
          placeholder="全部状态"
          allowClear
          style={{ width: 130 }}
          value={status ?? ''}
          onChange={(value: unknown) => {
            setStatus(isArticleStatus(value) ? value : undefined)
            setPage(1)
          }}
        >
          {STATUS_OPTIONS.map((item) => (
            <Option key={item.value} value={item.value}>
              {item.label}
            </Option>
          ))}
        </Select>

        <Input.Search
          placeholder="标题 / slug 搜索"
          style={{ width: 240 }}
          value={keywordDraft}
          maxLength={100}
          onChange={(value: string) => {
            setKeywordDraft(value)
          }}
          onSearch={(value: string) => {
            setKeyword(value.trim())
            setPage(1)
          }}
        />

        <Checkbox
          checked={includeDeleted}
          onChange={(checked: boolean) => {
            setIncludeDeleted(checked)
            setPage(1)
          }}
        >
          含已删除
        </Checkbox>

        <Button
          onClick={() => {
            resetFilters()
          }}
        >
          重置
        </Button>
      </Space>

      {publishMutation.isError && <ApiErrorBanner error={publishMutation.error} />}

      {renderBody()}

      <Modal
        title={editing === null ? '编辑文章' : `编辑文章：${editing.title}`}
        visible={editing !== null}
        onCancel={() => {
          setEditing(null)
        }}
        onOk={() => {
          submitEdit()
        }}
        confirmLoading={updateMutation.isPending}
        okText="保存"
        cancelText="取消"
        style={{ width: 720 }}
        unmountOnExit
      >
        {updateMutation.isError && <ApiErrorBanner error={updateMutation.error} />}

        {/* 全量替换的可见风险：列表接口拿不到这三项，保存会用表单值覆盖 */}
        <div
          style={{
            marginBottom: 12,
            padding: '8px 12px',
            background: 'var(--color-warning-light-1)',
            border: '1px solid var(--color-warning-light-3)',
            borderRadius: 2,
            color: 'var(--color-text-2)',
            fontSize: 12,
            lineHeight: 1.6,
          }}
        >
          保存是整篇替换：正文、关键词、强制复读时间不会从列表接口回显，
          留空保存会清除这三项。请在正文框里粘贴完整正文后再保存。
        </div>

        <Form form={form} layout="vertical">
          <FormItem
            label="标题"
            field="title"
            rules={[
              { required: true, message: '标题不能为空' },
              { maxLength: 200, message: '标题最长 200 个字符' },
            ]}
          >
            <Input placeholder="文章标题" />
          </FormItem>

          <FormItem
            label="slug"
            field="slug"
            extra="只允许小写字母、数字与连字符；全局唯一（已删文章仍占用其 slug）"
            rules={[
              { required: true, message: 'slug 不能为空' },
              { match: /^[a-z0-9]+(-[a-z0-9]+)*$/, message: '只允许小写字母、数字与连字符' },
              { maxLength: 220, message: 'slug 最长 220 个字符' },
            ]}
          >
            <Input placeholder="example-article-slug" />
          </FormItem>

          <FormItem label="类型" field="kind" rules={[{ required: true, message: '请选择类型' }]}>
            <Select placeholder="公告 / 帮助">
              {KIND_OPTIONS.map((item) => (
                <Option key={item.value} value={item.value}>
                  {item.label}
                </Option>
              ))}
            </Select>
          </FormItem>

          <FormItem
            label="摘要"
            field="summary"
            rules={[{ maxLength: 500, message: '摘要最长 500 个字符' }]}
          >
            <Input.TextArea placeholder="列表与分享卡片展示的摘要" autoSize={{ minRows: 2, maxRows: 3 }} />
          </FormItem>

          <FormItem
            label="正文"
            field="content"
            extra="必填：列表接口不返回正文，留空会清空线上内容"
            rules={[{ required: true, message: '保存是整篇替换，正文不能为空' }]}
          >
            <Input.TextArea placeholder="粘贴完整正文" autoSize={{ minRows: 8, maxRows: 18 }} />
          </FormItem>

          <FormItem label="关键词" field="keywords">
            <Input placeholder="逗号分隔；留空会清除" maxLength={255} />
          </FormItem>

          <FormItem label="封面图" field="cover_image" extra="必须是站内可访问的图片地址；留空会清除">
            <Input placeholder="https://…" />
          </FormItem>

          <Space size={24} wrap style={{ marginBottom: 12 }}>
            <FormItem label="置顶" field="is_pinned" triggerPropName="checked" style={{ marginBottom: 0 }}>
              <Switch />
            </FormItem>
            <FormItem
              label="推荐"
              field="is_recommended"
              triggerPropName="checked"
              style={{ marginBottom: 0 }}
            >
              <Switch />
            </FormItem>
            <FormItem label="排序值" field="sort_order" style={{ marginBottom: 0 }}>
              <InputNumber placeholder="越小越靠前" precision={0} style={{ width: 140 }} />
            </FormItem>
          </Space>

          <FormItem
            label="定时发布时间"
            field="publish_at"
            extra="RFC 3339（UTC），如 2026-01-01T00:00:00Z；留空表示不设时间、发布即可见"
            rules={[
              {
                validator: (value: unknown, callback: (error?: string) => void) => {
                  const text = typeof value === 'string' ? value.trim() : ''
                  if (text !== '' && !isRfc3339(text)) {
                    callback('格式必须为 RFC 3339，如 2026-01-01T00:00:00Z')
                    return
                  }
                  callback()
                },
              },
            ]}
          >
            <Input placeholder="2026-01-01T00:00:00Z" />
          </FormItem>

          <FormItem
            label="强制复读时间"
            field="require_reread_at"
            extra="RFC 3339（UTC）；留空会清除已有的复读要求"
            rules={[
              {
                validator: (value: unknown, callback: (error?: string) => void) => {
                  const text = typeof value === 'string' ? value.trim() : ''
                  if (text !== '' && !isRfc3339(text)) {
                    callback('格式必须为 RFC 3339，如 2026-01-01T00:00:00Z')
                    return
                  }
                  callback()
                },
              },
            ]}
          >
            <Input placeholder="2026-01-01T00:00:00Z" />
          </FormItem>

          <FormItem label="操作人" field="operator" rules={[{ maxLength: 50, message: '最长 50 个字符' }]}>
            <Input placeholder="展示给用户的署名，可留空" />
          </FormItem>

          <FormItem label="备注" field="remark" rules={[{ maxLength: 255, message: '最长 255 个字符' }]}>
            <Input placeholder="仅内部可见" />
          </FormItem>
        </Form>
      </Modal>
    </div>
  )
}
