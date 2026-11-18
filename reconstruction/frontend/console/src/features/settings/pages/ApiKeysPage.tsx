import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Button,
  Card,
  Empty,
  Message,
  Popconfirm,
  Spin,
  Table,
  Tag,
} from '@arco-design/web-react'
import type { TableColumnProps } from '@arco-design/web-react'

import { ApiErrorBanner } from '../components/ApiErrorBanner'
import { CreateApiKeyModal } from '../components/CreateApiKeyModal'
import { EditApiKeyModal } from '../components/EditApiKeyModal'
import { ApiSecretModal } from '../components/ApiSecretModal'
import { ApiKeyCallLogsDrawer } from '../components/ApiKeyCallLogsDrawer'
import {
  API_KEY_SCOPES,
  deleteApiKey,
  listApiKeys,
  setApiKeyEnabled,
} from '../api'
import type { ApiKeyCreated, ApiKeyRecord, ApiKeyScope } from '../api'

/** scope → 展示文案（未知 scope 原样展示，不猜测）。 */
const SCOPE_LABELS = new Map<string, string>(
  API_KEY_SCOPES.map((scope) => [scope.value, scope.label]),
)

function scopeLabel(scope: ApiKeyScope): string {
  return SCOPE_LABELS.get(scope) ?? scope
}

/**
 * 密钥状态。
 *
 * 后端只有 `enabled` 布尔 + 可选 `expires_at`，**没有** status 字段，
 * 因此「已过期」是推导出来的：已过期的密钥即使 `enabled=true` 也不会通过鉴权。
 */
type KeyStatus = 'active' | 'disabled' | 'expired'

function resolveStatus(key: ApiKeyRecord): KeyStatus {
  if (!key.enabled) return 'disabled'
  if (key.expires_at) {
    const expiresAt = Date.parse(key.expires_at)
    // 解析失败（脏数据/缺时区）时不下「已过期」结论，按启用展示
    if (!Number.isNaN(expiresAt) && expiresAt <= Date.now()) return 'expired'
  }
  return 'active'
}

const STATUS_TAG: Record<KeyStatus, { color: string; label: string }> = {
  active: { color: 'green', label: '启用中' },
  disabled: { color: 'orange', label: '已禁用' },
  expired: { color: 'red', label: '已过期' },
}

/**
 * 操作列与行无关：每一行都要按状态渲染不同按钮。
 * 因此列定义放在组件内（依赖行状态），而不是模块级常量。
 */
function buildColumns(actions: {
  onEdit: (row: ApiKeyRecord) => void
  onToggle: (row: ApiKeyRecord) => void
  onDelete: (row: ApiKeyRecord) => void
  onViewLogs: (row: ApiKeyRecord) => void
  pendingId: string | null
}): TableColumnProps<ApiKeyRecord>[] {
  return [
    {
      title: '名称',
      dataIndex: 'name',
      width: 200,
      render: (_: unknown, row: ApiKeyRecord) => (
        <div>
          <div style={{ fontWeight: 500 }}>{row.name}</div>
          <div style={{ color: 'var(--color-text-3)', fontSize: 12, marginTop: 2 }}>
            {row.last_used_at ? `最近调用 ${row.last_used_at}` : '尚未调用'}
          </div>
        </div>
      ),
    },
    {
      title: 'API ID',
      dataIndex: 'api_id',
      width: 220,
      render: (_: unknown, row: ApiKeyRecord) => (
        <code style={{ fontSize: 12, wordBreak: 'break-all' }}>{row.api_id ?? '--'}</code>
      ),
    },
    {
      title: '权限',
      dataIndex: 'scopes',
      render: (_: unknown, row: ApiKeyRecord) => (
        <div style={{ display: 'flex', flexWrap: 'wrap', gap: 4 }}>
          {row.scopes.length === 0 ? (
            <Tag color="gray">无权限</Tag>
          ) : (
            row.scopes.map((scope) => (
              <Tag key={scope} color="arcoblue">
                {scopeLabel(scope)}
              </Tag>
            ))
          )}
        </div>
      ),
    },
    {
      title: 'IP 白名单',
      dataIndex: 'ip_allowlist',
      width: 130,
      render: (_: unknown, row: ApiKeyRecord) =>
        row.ip_allowlist && row.ip_allowlist.length > 0 ? (
          <span>{row.ip_allowlist.length} 条</span>
        ) : (
          <span style={{ color: 'var(--color-text-3)' }}>不限制</span>
        ),
    },
    {
      title: '状态',
      dataIndex: 'enabled',
      width: 100,
      render: (_: unknown, row: ApiKeyRecord) => {
        const status = resolveStatus(row)
        const tag = STATUS_TAG[status]
        return <Tag color={tag.color}>{tag.label}</Tag>
      },
    },
    { title: '创建时间', dataIndex: 'created_at', width: 180 },
    {
      title: '操作',
      width: 260,
      render: (_: unknown, row: ApiKeyRecord) => {
        const pending = actions.pendingId === row.id
        const status = resolveStatus(row)
        return (
          <div style={{ display: 'flex', flexWrap: 'wrap', gap: 4 }}>
            <Button
              size="small"
              type="text"
              onClick={() => {
                actions.onViewLogs(row)
              }}
            >
              调用记录
            </Button>
            <Button
              size="small"
              type="text"
              disabled={pending}
              onClick={() => {
                actions.onEdit(row)
              }}
            >
              修改
            </Button>
            <Button
              size="small"
              type="text"
              loading={pending}
              disabled={status === 'expired'}
              onClick={() => {
                actions.onToggle(row)
              }}
            >
              {row.enabled ? '禁用' : '启用'}
            </Button>
            <Popconfirm
              title="删除后不可恢复，调用方将立即失效。确认删除？"
              okText="删除"
              cancelText="取消"
              okButtonProps={{ status: 'danger' }}
              onOk={() => {
                actions.onDelete(row)
              }}
            >
              <Button size="small" type="text" status="danger">
                删除
              </Button>
            </Popconfirm>
          </div>
        )
      },
    },
  ]
}

/**
 * API 密钥管理页。
 *
 * 契约：`/api/v1/client/api-keys*`（列表/创建/修改/删除/启停/调用记录）。
 *
 * 关键约束：**明文 secret 只在创建响应出现一次**。所以：
 *   - 创建成功后立刻关掉创建弹窗、打开一次性的 ApiSecretModal
 *   - 列表永远不提供「查看密钥」入口（后端也没有该字段）
 */
export function ApiKeysPage() {
  const queryClient = useQueryClient()
  const [page, setPage] = useState(1)
  const [createOpen, setCreateOpen] = useState(false)
  const [created, setCreated] = useState<ApiKeyCreated | null>(null)
  const [pendingId, setPendingId] = useState<string | null>(null)
  const [logKeyId, setLogKeyId] = useState<string | null>(null)
  const [editing, setEditing] = useState<ApiKeyRecord | null>(null)

  const listQuery = useQuery({
    queryKey: ['console', 'settings', 'api-keys', page],
    queryFn: () => listApiKeys(page),
  })

  /** 所有写操作后都失效列表；分页保持不变（删除最后一页唯一项时由后端返回空页，不自动回退）。 */
  function invalidate(): Promise<void> {
    return queryClient.invalidateQueries({ queryKey: ['console', 'settings', 'api-keys'] })
  }

  const toggle = useMutation({
    mutationFn: (row: ApiKeyRecord) => setApiKeyEnabled(row.id, !row.enabled),
    onMutate: (row) => {
      setPendingId(row.id)
    },
    onSuccess: () => {
      void invalidate()
    },
    // 错误由下方的 ApiErrorBanner 统一展示，不弹 toast（避免同一条错误出现两次）
    onSettled: () => {
      setPendingId(null)
    },
  })

  const remove = useMutation({
    mutationFn: (row: ApiKeyRecord) => deleteApiKey(row.id),
    onMutate: (row) => {
      setPendingId(row.id)
    },
    onSuccess: () => {
      Message.success('已删除')
      void invalidate()
    },
    onSettled: () => {
      setPendingId(null)
    },
  })

  const columns = buildColumns({
    pendingId,
    onEdit: (row) => {
      setEditing(row)
    },
    onToggle: (row) => {
      toggle.mutate(row)
    },
    onDelete: (row) => {
      remove.mutate(row)
    },
    onViewLogs: (row) => {
      setLogKeyId(row.id)
    },
  })

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div
        style={{
          display: 'flex',
          alignItems: 'flex-start',
          justifyContent: 'space-between',
          gap: 16,
          flexWrap: 'wrap',
        }}
      >
        <p style={{ margin: 0, color: 'var(--color-text-2)', maxWidth: 720 }}>
          用于第三方程序调用本平台开放 API。API ID 可公开；API Secret 只在创建时显示一次，
          请创建后立即妥善保存。密钥等同于账户凭据，请遵循最小权限原则。
        </p>
        <Button
          type="primary"
          onClick={() => {
            setCreateOpen(true)
          }}
        >
          创建密钥
        </Button>
      </div>

      {toggle.isError && <ApiErrorBanner error={toggle.error} />}
      {remove.isError && <ApiErrorBanner error={remove.error} />}

      {listQuery.isPending ? (
        <Spin tip="加载中…" style={{ display: 'block', margin: '40px auto' }} />
      ) : listQuery.isError ? (
        <div>
          <ApiErrorBanner error={listQuery.error} />
          <Button
            onClick={() => {
              void listQuery.refetch()
            }}
          >
            重试
          </Button>
        </div>
      ) : listQuery.data.data.length === 0 ? (
        <Card>
          <Empty description={page === 1 ? '尚未创建 API 密钥' : '本页没有数据，可能已被删除'} />
          {page === 1 && (
            <div style={{ textAlign: 'center', marginTop: 16 }}>
              <Button
                type="primary"
                onClick={() => {
                  setCreateOpen(true)
                }}
              >
                创建第一个密钥
              </Button>
            </div>
          )}
        </Card>
      ) : (
        <Card>
          <Table<ApiKeyRecord>
            rowKey="id"
            columns={columns}
            data={listQuery.data.data}
            pagination={{
              current: listQuery.data.meta.page,
              pageSize: listQuery.data.meta.page_size,
              total: listQuery.data.meta.total,
              showTotal: true,
              onChange: (p) => {
                setPage(p)
              },
            }}
            border={{ wrapper: true, cell: true }}
            scroll={{ x: 1200 }}
          />
        </Card>
      )}

      <CreateApiKeyModal
        open={createOpen}
        onCancel={() => {
          setCreateOpen(false)
        }}
        onCreated={(result) => {
          setCreateOpen(false)
          setCreated(result)
          void invalidate()
        }}
      />

      <ApiSecretModal
        created={created}
        onClose={() => {
          setCreated(null)
        }}
      />

      <EditApiKeyModal
        apiKey={editing}
        onCancel={() => {
          setEditing(null)
        }}
        onSaved={() => {
          Message.success('已保存')
          setEditing(null)
        }}
      />

      <ApiKeyCallLogsDrawer
        apiKeyId={logKeyId}
        onClose={() => {
          setLogKeyId(null)
        }}
      />
    </div>
  )
}
