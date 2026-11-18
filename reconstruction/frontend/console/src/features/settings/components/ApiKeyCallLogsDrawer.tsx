import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Button, Drawer, Empty, Spin, Table, Tag } from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'

import { ApiErrorBanner } from './ApiErrorBanner'
import { listApiKeyCallLogs } from '../api'
import type { ApiCallLog } from '../api'

interface Props {
  /** 非 null 时抽屉打开 */
  apiKeyId: string | null
  onClose: () => void
}

/** HTTP 状态 → 标签颜色（2xx 绿、4xx 橙、5xx 红）。 */
function statusColor(status: number): string {
  if (status >= 500) return 'red'
  if (status >= 400) return 'orange'
  if (status >= 200 && status < 300) return 'green'
  return 'gray'
}

const columns: TableColumnProps<ApiCallLog>[] = [
  { title: '时间', dataIndex: 'created_at', width: 180 },
  { title: '方法', dataIndex: 'method', width: 80 },
  {
    title: '路径',
    dataIndex: 'path',
    render: (_: unknown, row: ApiCallLog) => (
      <code style={{ fontSize: 12, wordBreak: 'break-all' }}>{row.path}</code>
    ),
  },
  {
    title: '状态码',
    dataIndex: 'status',
    width: 90,
    render: (_: unknown, row: ApiCallLog) => (
      <Tag color={statusColor(row.status)}>{row.status}</Tag>
    ),
  },
  {
    title: '耗时',
    dataIndex: 'duration_ms',
    width: 100,
    align: 'right',
    // 缺失时展示 `--`：0ms 与「未记录」是两回事，不用 0 冒充
    render: (_: unknown, row: ApiCallLog) =>
      row.duration_ms === undefined ? '--' : `${row.duration_ms} ms`,
  },
  {
    title: '来源 IP',
    dataIndex: 'ip',
    width: 140,
    render: (_: unknown, row: ApiCallLog) => row.ip ?? '--',
  },
]

/**
 * 单个密钥的调用记录抽屉。
 *
 * 契约：`GET /client/api-keys/{id}/call-logs`，保留 90 天。
 * 记录是审计事实，只读——这里不提供任何写操作。
 */
export function ApiKeyCallLogsDrawer({ apiKeyId, onClose }: Props) {
  const [page, setPage] = useState(1)

  const query = useQuery({
    queryKey: ['console', 'settings', 'api-key-call-logs', apiKeyId, page],
    queryFn: () => listApiKeyCallLogs(apiKeyId ?? '', page),
    // 抽屉关闭时不请求（避免为 null id 发无效请求）
    enabled: apiKeyId !== null,
  })

  function handleClose(): void {
    setPage(1)
    onClose()
  }

  return (
    <Drawer
      title="调用记录"
      visible={apiKeyId !== null}
      width={720}
      footer={null}
      onCancel={handleClose}
      unmountOnExit
    >
      <p style={{ margin: '0 0 12px', color: 'var(--color-text-3)', fontSize: 12 }}>
        记录保留 90 天，每日清理。仅展示通过该密钥发起的开放 API 调用。
      </p>

      {query.isPending ? (
        <Spin tip="加载中…" style={{ display: 'block', margin: '40px auto' }} />
      ) : query.isError ? (
        <div>
          <ApiErrorBanner error={query.error} />
          <Button
            onClick={() => {
              void query.refetch()
            }}
          >
            重试
          </Button>
        </div>
      ) : query.data.data.length === 0 ? (
        <Empty description="暂无调用记录" />
      ) : (
        <Table<ApiCallLog>
          rowKey="id"
          columns={columns}
          data={query.data.data}
          pagination={{
            current: query.data.meta.page,
            pageSize: query.data.meta.page_size,
            total: query.data.meta.total,
            showTotal: true,
            onChange: (p) => {
              setPage(p)
            },
          }}
          border={{ wrapper: true, cell: true }}
          scroll={{ x: 680 }}
        />
      )}
    </Drawer>
  )
}
