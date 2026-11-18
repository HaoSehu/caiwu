import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Button,
  Empty,
  Input,
  Message,
  Modal,
  Select,
  Space,
  Spin,
  Table,
  Tag,
} from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'

import { ApiErrorBanner } from '@/shared/ui/ApiErrorBanner'
import {
  allowedTransitions,
  assignTicket,
  fetchTickets,
  isStatusFilter,
  isTicketStatus,
  priorityColor,
  priorityLabel,
  statusColor,
  statusLabel,
  transitionTicket,
} from '../api'
import type { StatusFilter, TicketRow, TicketStatus } from '../api'

const Option = Select.Option

/** 后端 parseRequiredID 的规则：正整数，且以字符串传递。 */
function isValidIdString(value: string): boolean {
  return /^[1-9]\d*$/.test(value)
}

/** RFC 3339 → 本地时间。null 表示历史行缺失，展示为「—」而不是伪造一个时间。 */
function formatTime(value: string | null): string {
  if (value === null) {
    return '—'
  }
  const t = new Date(value)
  if (Number.isNaN(t.getTime())) {
    return value
  }
  return t.toLocaleString('zh-CN', { hour12: false })
}

/** 状态过滤器选项（'all' 是前端哨兵，不发后端）。 */
const STATUS_OPTIONS: { label: string; value: StatusFilter }[] = [
  { label: '全部状态', value: 'all' },
  { label: '待处理', value: 'open' },
  { label: '处理中', value: 'in_progress' },
  { label: '已解决', value: 'resolved' },
  { label: '已关闭', value: 'closed' },
]

/**
 * 工单列表（管理端）。
 *
 * 读写分离的理由：列表用 GET（幂等，TanStack Query 可缓存/重取），
 * 指派与状态迁移是写操作，统一交给 useMutation，**不自动重试**（见 main.tsx 的全局配置）。
 */
export function TicketListPage() {
  const queryClient = useQueryClient()

  const [page, setPage] = useState(1)
  const [pageSize, setPageSize] = useState(20)
  const [statusFilter, setStatusFilter] = useState<StatusFilter>('all')

  // 指派弹窗
  const [assignTarget, setAssignTarget] = useState<TicketRow | null>(null)
  const [assigneeInput, setAssigneeInput] = useState('')
  // 状态迁移弹窗
  const [transitionTarget, setTransitionTarget] = useState<TicketRow | null>(null)
  const [targetStatus, setTargetStatus] = useState('')

  const listQuery = useQuery({
    queryKey: ['ticket', 'admin', 'list', page, pageSize, statusFilter],
    queryFn: () =>
      fetchTickets({
        page,
        page_size: pageSize,
        // 'all' 是前端哨兵：只有真选了状态才带参数，否则后端会收到非法值直接 422
        ...(statusFilter === 'all' ? {} : { status: statusFilter }),
      }),
  })

  /** 写操作成功后统一重取列表：状态与负责人都在列表列里，局部改缓存容易与后端漂移。 */
  function refreshList(): void {
    void queryClient.invalidateQueries({ queryKey: ['ticket', 'admin', 'list'] })
  }

  const assignMutation = useMutation({
    mutationFn: (vars: { ticketId: string; assigneeId: string }) =>
      assignTicket(vars.ticketId, vars.assigneeId),
    onSuccess: () => {
      Message.success('已指派')
      setAssignTarget(null)
      setAssigneeInput('')
      refreshList()
    },
  })

  const transitionMutation = useMutation({
    mutationFn: (vars: { ticketId: string; to: TicketStatus }) =>
      transitionTicket(vars.ticketId, vars.to),
    onSuccess: () => {
      Message.success('状态已更新')
      setTransitionTarget(null)
      setTargetStatus('')
      refreshList()
    },
  })

  /** 关闭弹窗时清掉上一次的错误与输入，避免下次打开看到旧报错。 */
  function closeAssignModal(): void {
    setAssignTarget(null)
    setAssigneeInput('')
    assignMutation.reset()
  }

  function closeTransitionModal(): void {
    setTransitionTarget(null)
    setTargetStatus('')
    transitionMutation.reset()
  }

  const columns: TableColumnProps<TicketRow>[] = [
    { title: 'ID', dataIndex: 'id', width: 90 },
    { title: '标题', dataIndex: 'subject', ellipsis: true },
    { title: '用户 ID', dataIndex: 'user_id', width: 110 },
    { title: '部门', dataIndex: 'department', width: 120 },
    {
      title: '优先级',
      dataIndex: 'priority',
      width: 100,
      render: (_: unknown, row: TicketRow) => (
        <Tag color={priorityColor(row.priority)}>{priorityLabel(row.priority)}</Tag>
      ),
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 110,
      render: (_: unknown, row: TicketRow) => (
        <Tag color={statusColor(row.status)}>{statusLabel(row.status)}</Tag>
      ),
    },
    {
      title: '负责人',
      dataIndex: 'assignee_id',
      width: 120,
      // null 表示未指派（后端 formatOptID(nil) → null）；非 null 时后端保证是数字字符串
      render: (_: unknown, row: TicketRow) =>
        row.assignee_id ?? (
          <span style={{ color: 'var(--color-text-3)' }}>未指派</span>
        ),
    },
    {
      title: '创建时间',
      dataIndex: 'created_at',
      width: 180,
      render: (_: unknown, row: TicketRow) => formatTime(row.created_at),
    },
    {
      title: '操作',
      width: 190,
      render: (_: unknown, row: TicketRow) => {
        // closed 是终态：不允许再指派，也没有可迁移的目标状态
        const canAssign = row.status === 'open' || row.status === 'in_progress'
        const targets = allowedTransitions(row.status)
        return (
          <Space size="small">
            <Button
              size="mini"
              type="text"
              disabled={!canAssign}
              onClick={() => {
                assignMutation.reset()
                setAssigneeInput(row.assignee_id ?? '')
                setAssignTarget(row)
              }}
            >
              指派
            </Button>
            <Button
              size="mini"
              type="text"
              disabled={targets.length === 0}
              onClick={() => {
                transitionMutation.reset()
                setTargetStatus('')
                setTransitionTarget(row)
              }}
            >
              状态迁移
            </Button>
          </Space>
        )
      },
    },
  ]

  const assigneeValid = isValidIdString(assigneeInput)
  const transitionOptions =
    transitionTarget === null ? [] : allowedTransitions(transitionTarget.status)

  return (
    <div>
      {/* 筛选区：平铺在表格上方，不加卡片包裹（平实管理端方向） */}
      <Space style={{ marginBottom: 16 }} size="medium">
        <span style={{ color: 'var(--color-text-2)' }}>状态</span>
        <Select
          style={{ width: 160 }}
          value={statusFilter}
          onChange={(value: string) => {
            setStatusFilter(isStatusFilter(value) ? value : 'all')
            // 换筛选条件必须回到第 1 页：否则可能停在一个已不存在的页码上
            setPage(1)
          }}
        >
          {STATUS_OPTIONS.map((opt) => (
            <Option key={opt.value} value={opt.value}>
              {opt.label}
            </Option>
          ))}
        </Select>
        <Button
          onClick={() => {
            void listQuery.refetch()
          }}
          loading={listQuery.isFetching}
        >
          刷新
        </Button>
      </Space>

      {listQuery.isPending && (
        <Spin tip="加载中…" style={{ display: 'block', margin: '80px auto' }} />
      )}

      {!listQuery.isPending && listQuery.isError && (
        <div>
          <ApiErrorBanner error={listQuery.error} />
          <Empty description={listQuery.error instanceof Error ? listQuery.error.message : '加载失败'} />
        </div>
      )}

      {!listQuery.isPending && !listQuery.isError && listQuery.data.data.length === 0 && (
        <Empty description="暂无工单" />
      )}

      {!listQuery.isPending && !listQuery.isError && listQuery.data.data.length > 0 && (
        <Table<TicketRow>
          rowKey="id"
          columns={columns}
          data={listQuery.data.data}
          // 服务端分页：Arco 的 pagination 只负责渲染与回调，不会二次切分 data
          pagination={{
            current: listQuery.data.meta.page,
            pageSize: listQuery.data.meta.page_size,
            total: listQuery.data.meta.total,
            showTotal: true,
            sizeCanChange: true,
            sizeOptions: [20, 50, 100],
            onChange: (nextPage: number, nextPageSize: number) => {
              setPage(nextPage)
              // 每页条数变了必须回第 1 页，否则 (page-1)*page_size 会跳到数据中段
              if (nextPageSize !== pageSize) {
                setPageSize(nextPageSize)
                setPage(1)
              }
            },
          }}
          border={{ wrapper: true, cell: true }}
          scroll={{ x: 1280 }}
        />
      )}

      {/* 指派：assignee_id 是身份域的管理员 ID，前端只做格式校验，是否存在由后端判定 */}
      <Modal
        title="指派工单"
        visible={assignTarget !== null}
        onCancel={closeAssignModal}
        onOk={() => {
          if (assignTarget === null || !assigneeValid) {
            return
          }
          assignMutation.mutate({ ticketId: assignTarget.id, assigneeId: assigneeInput })
        }}
        okText="确认指派"
        cancelText="取消"
        confirmLoading={assignMutation.isPending}
        okButtonProps={{ disabled: !assigneeValid }}
        unmountOnExit
      >
        {assignMutation.isError && <ApiErrorBanner error={assignMutation.error} />}
        <div style={{ marginBottom: 8, color: 'var(--color-text-2)' }}>
          工单 #{assignTarget?.id} {assignTarget?.subject}
        </div>
        <Input
          placeholder="客服（管理员）ID，如 1024"
          value={assigneeInput}
          onChange={(value: string) => {
            setAssigneeInput(value.trim())
          }}
          // exactOptionalPropertyTypes：不合法时只给 error，而不是塞一个 undefined
          {...(assigneeInput !== '' && !assigneeValid ? { status: 'error' as const } : {})}
        />
        <div style={{ marginTop: 6, color: 'var(--color-text-3)', fontSize: 12 }}>
          ID 以字符串传递（后端 uint64 → string），必须是正整数。
          指派到「待处理」工单会同时推进到「处理中」，无需再单独迁移状态。
        </div>
      </Modal>

      {/* 状态迁移：目标状态由后端状态机裁决，这里只列出当前状态可达的边 */}
      <Modal
        title="状态迁移"
        visible={transitionTarget !== null}
        onCancel={closeTransitionModal}
        onOk={() => {
          if (transitionTarget === null || !isTicketStatus(targetStatus)) {
            return
          }
          transitionMutation.mutate({ ticketId: transitionTarget.id, to: targetStatus })
        }}
        okText="确认迁移"
        cancelText="取消"
        confirmLoading={transitionMutation.isPending}
        okButtonProps={{ disabled: !isTicketStatus(targetStatus) }}
        unmountOnExit
      >
        {transitionMutation.isError && <ApiErrorBanner error={transitionMutation.error} />}
        <div style={{ marginBottom: 8, color: 'var(--color-text-2)' }}>
          工单 #{transitionTarget?.id} 当前状态：
          {statusLabel(transitionTarget?.status ?? '')}
        </div>
        <Select
          style={{ width: '100%' }}
          placeholder="选择目标状态"
          // 未选时不传 value（exactOptionalPropertyTypes 不允许 undefined），交给 Select 自己维护占位
          {...(targetStatus === '' ? {} : { value: targetStatus })}
          onChange={(value: string) => {
            setTargetStatus(value)
          }}
        >
          {transitionOptions.map((s) => (
            <Option key={s} value={s}>
              {statusLabel(s)}
            </Option>
          ))}
        </Select>
        <div style={{ marginTop: 6, color: 'var(--color-text-3)', fontSize: 12 }}>
          状态单向不可逆，只能逐级推进或直接关闭。
          选择「已关闭」时，关闭来源由服务端按操作人身份记录（员工 → admin），前端不提交该字段。
        </div>
      </Modal>
    </div>
  )
}
