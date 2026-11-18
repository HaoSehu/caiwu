import { useState } from 'react'
import { useMutation, useQuery, useQueryClient, keepPreviousData } from '@tanstack/react-query'
import {
  Button,
  Empty,
  Form,
  Input,
  InputNumber,
  Message,
  Modal,
  Select,
  Spin,
  Table,
  Tag,
} from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'

import { ApiErrorBanner } from '@/shared/ui/ApiErrorBanner'
import type { SupplierRow, SupplierStatus } from '../api'
import { createSupplier, listSuppliers, setSupplierStatus } from '../api'

const FormItem = Form.Item
const TextArea = Input.TextArea

/** 新建表单的字段集合（与后端 createSupplierRequest 对齐）。 */
interface CreateFormValues {
  name: string
  code: string
  contact_name: string
  contact_phone: string
  contact_email: string
  website: string
  status: SupplierStatus
  sort_order: number
  notes: string
}

/** 启停请求参数。 */
interface StatusVars {
  id: string
  status: SupplierStatus
}

/**
 * 用类型守卫解析 Select 抛回来的值。
 *
 * Arco 的 onChange 签名是 `(value: any, ...)`；直接把它断言成 SupplierStatus
 * 等于信任一个未校验的输入。这里做一次显式收窄，未知值一律视为「不筛选」。
 */
function toFilterStatus(value: unknown): SupplierStatus | null {
  return value === 0 || value === '0' ? 0 : value === 1 || value === '1' ? 1 : null
}

/**
 * 供应商列表。
 *
 * 补的是旧系统缺失的管理入口：编码冲突（409 + problem+json）必须把 detail 展示给
 * 运营——「改个字段重试」与「换编码」是两种完全不同的处置，只说「操作失败」
 * 会让人反复提交同一个冲突编码。
 */
export function SupplierListPage() {
  const queryClient = useQueryClient()
  const [createForm] = Form.useForm<CreateFormValues>()

  const [page, setPage] = useState(1)
  const [pageSize, setPageSize] = useState(20)
  const [keywordInput, setKeywordInput] = useState('')
  // 已提交的关键字与输入框分离：逐字符发请求既浪费又会因乱序响应闪回旧结果
  const [keyword, setKeyword] = useState('')
  const [status, setStatus] = useState<SupplierStatus | null>(null)
  const [createVisible, setCreateVisible] = useState(false)

  const list = useQuery({
    // 筛选条件与页码都在 key 里：切换任一项都会重新取数（并保留上一页数据避免闪白）
    queryKey: ['upstream', 'suppliers', page, pageSize, keyword, status],
    queryFn: () => listSuppliers(page, pageSize, { keyword, status }),
    placeholderData: keepPreviousData,
  })

  const invalidate = () =>
    queryClient.invalidateQueries({ queryKey: ['upstream', 'suppliers'] })

  const setStatusMutation = useMutation({
    mutationFn: (vars: StatusVars) => setSupplierStatus(vars.id, vars.status),
    onSuccess: (updated) => {
      Message.success(updated.status === 1 ? `已启用「${updated.name}」` : `已停用「${updated.name}」`)
      // 以服务端返回的资源为准，重新拉列表：并发场景下别人可能刚改过其它行
      void invalidate()
    },
  })

  const createMutation = useMutation({
    mutationFn: createSupplier,
    onSuccess: (created) => {
      Message.success(`已新建供应商「${created.name}」`)
      setCreateVisible(false)
      createForm.resetFields()
      void invalidate()
    },
  })

  /** 切换筛选条件时必须回到第 1 页：否则会停在旧结果的第 N 页上显示空列表。 */
  const applyFilter = (nextKeyword: string, nextStatus: SupplierStatus | null) => {
    setKeyword(nextKeyword)
    setStatus(nextStatus)
    setPage(1)
  }

  const columns: TableColumnProps<SupplierRow>[] = [
    { title: 'ID', dataIndex: 'id', width: 90 },
    { title: '名称', dataIndex: 'name', minWidth: 160 },
    { title: '编码', dataIndex: 'code', width: 160 },
    {
      title: '联系人',
      dataIndex: 'contact_name',
      width: 120,
      render: (_: unknown, row: SupplierRow) => row.contact_name ?? '—',
    },
    {
      title: '电话',
      dataIndex: 'contact_phone',
      width: 150,
      render: (_: unknown, row: SupplierRow) => row.contact_phone ?? '—',
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 100,
      render: (_: unknown, row: SupplierRow) =>
        row.status === 1 ? <Tag color="green">启用</Tag> : <Tag color="gray">停用</Tag>,
    },
    { title: '排序', dataIndex: 'sort_order', width: 90, align: 'right' },
    {
      title: '操作',
      dataIndex: 'id',
      width: 110,
      render: (_: unknown, row: SupplierRow) => {
        const target: SupplierStatus = row.status === 1 ? 0 : 1
        // 只给被点的那一行显示 loading：用 variables 判断，避免整表按钮一起转
        const pending = setStatusMutation.isPending && setStatusMutation.variables.id === row.id
        return (
          <Button
            size="small"
            type={target === 1 ? 'primary' : 'secondary'}
            loading={pending}
            onClick={() => {
              setStatusMutation.mutate({ id: row.id, status: target })
            }}
          >
            {target === 1 ? '启用' : '停用'}
          </Button>
        )
      },
    },
  ]

  const rows = list.data?.data ?? []
  const total = list.data?.meta.total ?? 0

  const createError = createMutation.isError ? createMutation.error : null

  return (
    <div>
      <div
        style={{
          display: 'flex',
          gap: 12,
          alignItems: 'center',
          marginBottom: 12,
          flexWrap: 'wrap',
        }}
      >
        <Input.Search
          allowClear
          placeholder="搜索名称 / 编码 / 联系人"
          value={keywordInput}
          style={{ width: 280 }}
          onChange={(value) => {
            setKeywordInput(value)
            // 清空输入即恢复全量，不需要再点一次搜索
            if (value === '') applyFilter('', status)
          }}
          onSearch={(value) => {
            applyFilter(value.trim(), status)
          }}
        />
        <Select
          placeholder="全部状态"
          allowClear
          style={{ width: 140 }}
          // 用条件展开而不是 value={undefined}：exactOptionalPropertyTypes 下
          // 「传 undefined」与「不传」是两回事，Arco 的 value 也不接受 undefined
          {...(status === null ? {} : { value: String(status) })}
          options={[
            { label: '启用', value: '1' },
            { label: '停用', value: '0' },
          ]}
          onChange={(value: unknown) => {
            applyFilter(keyword, toFilterStatus(value))
          }}
        />
        <Button
          type="primary"
          onClick={() => {
            setCreateVisible(true)
          }}
        >
          新建供应商
        </Button>
      </div>

      {/* 列表错误与写操作错误分开渲染：写失败时列表往往还在，不能把整页替换成错误页 */}
      {list.isError && <ApiErrorBanner error={list.error} />}
      {setStatusMutation.isError && <ApiErrorBanner error={setStatusMutation.error} />}

      {list.isPending ? (
        <Spin tip="加载中…" style={{ display: 'block', margin: '80px auto' }} />
      ) : (
        <Table<SupplierRow>
          rowKey="id"
          columns={columns}
          data={rows}
          loading={list.isFetching}
          border={{ wrapper: true, cell: true }}
          noDataElement={
            <Empty description={list.isError ? '加载失败，请稍后重试' : '暂无供应商'} />
          }
          pagination={{
            // 页码以本地 state 为准，不用 meta.page：翻页期间 placeholderData
            // 还是上一页的响应，读 meta 会让分页器跳回旧页（看起来像没点动）
            current: page,
            pageSize,
            total,
            showTotal: true,
            showJumper: true,
            sizeCanChange: true,
            sizeOptions: [20, 50, 100],
            onChange: (nextPage, nextPageSize) => {
              setPage(nextPage)
              setPageSize(nextPageSize)
            },
          }}
          scroll={{ x: 1100 }}
        />
      )}

      <Modal
        title="新建供应商"
        visible={createVisible}
        confirmLoading={createMutation.isPending}
        onCancel={() => {
          setCreateVisible(false)
        }}
        afterClose={() => {
          // 关闭后清掉上一次的错误与表单：下次打开不该看到别人的失败记录
          createMutation.reset()
          createForm.resetFields()
        }}
        onOk={() => {
          void createForm
            .validate()
            .then((values) => createMutation.mutateAsync(toCreateInput(values)))
            .catch(() => {
              // 校验失败或请求失败：前者由表单就地提示，后者由 ApiErrorBanner 呈现
            })
        }}
      >
        {createError !== null && <ApiErrorBanner error={createError} />}
        <Form<CreateFormValues>
          form={createForm}
          layout="vertical"
          initialValues={{ status: 1, sort_order: 0 }}
        >
          <FormItem
            label="名称"
            field="name"
            rules={[{ required: true, message: '请输入供应商名称' }]}
          >
            <Input placeholder="如：某某云" maxLength={120} />
          </FormItem>
          <FormItem
            label="编码"
            field="code"
            extra="上游标识的稳定键，创建后不宜更换；只允许字母、数字与 . _ -"
            rules={[
              { required: true, message: '请输入编码' },
              {
                match: /^[A-Za-z0-9._-]+$/,
                message: '只允许字母、数字与 . _ -',
              },
            ]}
          >
            <Input placeholder="如：mcloud" maxLength={50} />
          </FormItem>
          <FormItem label="联系人" field="contact_name">
            <Input maxLength={60} />
          </FormItem>
          <FormItem label="电话" field="contact_phone">
            <Input placeholder="数字、+ - 空格与括号" maxLength={30} />
          </FormItem>
          <FormItem label="邮箱" field="contact_email">
            <Input maxLength={100} />
          </FormItem>
          <FormItem label="网站" field="website">
            <Input placeholder="https://" maxLength={255} />
          </FormItem>
          <FormItem label="状态" field="status">
            <Select
              options={[
                { label: '启用', value: 1 },
                { label: '停用', value: 0 },
              ]}
            />
          </FormItem>
          <FormItem label="排序" field="sort_order">
            <InputNumber min={0} max={999999} precision={0} />
          </FormItem>
          <FormItem label="备注" field="notes">
            <TextArea rows={3} maxLength={4000} />
          </FormItem>
        </Form>
      </Modal>
    </div>
  )
}

/**
 * 表单值 → 请求体。
 *
 * 空字符串必须**丢弃**而不是原样提交：后端的可选文本字段用指针表达「未提供」，
 * 传空串会命中「不能为空」校验（例如 contact_phone），把一次正常的新建变成 422。
 */
function toCreateInput(values: CreateFormValues) {
  const optional = (v: string) => {
    const trimmed = v.trim()
    return trimmed === '' ? null : trimmed
  }
  const contactName = optional(values.contact_name)
  const contactPhone = optional(values.contact_phone)
  const contactEmail = optional(values.contact_email)
  const website = optional(values.website)
  const notes = optional(values.notes)

  return {
    name: values.name.trim(),
    code: values.code.trim(),
    status: values.status,
    sort_order: Number.isFinite(values.sort_order) ? values.sort_order : 0,
    // exactOptionalPropertyTypes：可选字段只能「不给」或给 string，不能给 undefined
    ...(contactName === null ? {} : { contact_name: contactName }),
    ...(contactPhone === null ? {} : { contact_phone: contactPhone }),
    ...(contactEmail === null ? {} : { contact_email: contactEmail }),
    ...(website === null ? {} : { website }),
    ...(notes === null ? {} : { notes }),
  }
}
