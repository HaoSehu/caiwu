import { useState } from 'react'
import { useMutation } from '@tanstack/react-query'
import { Alert, Button, Checkbox, Input, Modal } from '@arco-design/web-react'

import { ApiErrorBanner } from './ApiErrorBanner'
import { API_KEY_SCOPES, createApiKey, parseIpAllowlist } from '../api'
import type { ApiKeyCreated, ApiKeyScope, CreateApiKeyBody } from '../api'

interface Props {
  open: boolean
  onCancel: () => void
  /** 创建成功：把一次性明文密钥交给父级展示（本弹窗立即关闭） */
  onCreated: (created: ApiKeyCreated) => void
}

/**
 * 创建 API 密钥。
 *
 * 明文 `api_secret` 只在本接口返回一次，因此创建成功后**必须**交给
 * 一次性弹窗展示；这里不缓存、不 toast 展示（toast 会消失且不可复制）。
 */
export function CreateApiKeyModal({ open, onCancel, onCreated }: Props) {
  const [name, setName] = useState('')
  const [scopes, setScopes] = useState<ApiKeyScope[]>([])
  const [ipText, setIpText] = useState('')

  const create = useMutation({
    mutationFn: (body: CreateApiKeyBody) => createApiKey(body),
    onSuccess: (created) => {
      // 先清空本地表单，避免下次打开残留上一次的输入
      setName('')
      setScopes([])
      setIpText('')
      onCreated(created)
    },
  })

  const nameTrimmed = name.trim()
  const canSubmit = nameTrimmed.length > 0 && scopes.length > 0 && !create.isPending

  function handleCancel(): void {
    if (create.isPending) return
    create.reset()
    onCancel()
  }

  function handleSubmit(): void {
    if (!canSubmit) return
    const allowlist = parseIpAllowlist(ipText)
    const body: CreateApiKeyBody = { name: nameTrimmed, scopes }
    // 空白名单不发送：契约里空数组与「不限制」在展示上等价，
    // 但少发一个字段能避免后端把 [] 存成「显式拒绝所有 IP」。
    if (allowlist.length > 0) body.ip_allowlist = allowlist
    create.mutate(body)
  }

  return (
    <Modal
      title="创建 API 密钥"
      visible={open}
      onCancel={handleCancel}
      footer={null}
      closable={!create.isPending}
      maskClosable={!create.isPending}
      escToExit={!create.isPending}
      autoFocus={false}
    >
      {create.isError && <ApiErrorBanner error={create.error} />}

      <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
        <div>
          <div style={{ marginBottom: 6 }}>名称</div>
          <Input
            value={name}
            maxLength={64}
            showWordLimit
            placeholder="例如：财务对账脚本"
            onChange={setName}
          />
          <div style={{ marginTop: 4, color: 'var(--color-text-3)', fontSize: 12 }}>
            仅用于区分用途，不影响权限。
          </div>
        </div>

        <div>
          <div style={{ marginBottom: 6 }}>权限范围</div>
          <Checkbox.Group
            value={scopes}
            onChange={(values) => {
              // Checkbox.Group 的 value 是 (string|number)[]
              setScopes(values.filter((v): v is ApiKeyScope => typeof v === 'string'))
            }}
          >
            <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
              {API_KEY_SCOPES.map((scope) => (
                <Checkbox key={scope.value} value={scope.value}>
                  <span style={{ fontWeight: 500 }}>{scope.label}</span>
                  <span style={{ marginLeft: 8, color: 'var(--color-text-3)', fontSize: 12 }}>
                    {scope.description}
                  </span>
                </Checkbox>
              ))}
            </div>
          </Checkbox.Group>
          <div style={{ marginTop: 4, color: 'var(--color-text-3)', fontSize: 12 }}>
            至少选择一项。遵循最小权限：只读脚本不要勾选写权限。
          </div>
        </div>

        <div>
          <div style={{ marginBottom: 6 }}>IP 白名单（可选）</div>
          <Input.TextArea
            value={ipText}
            autoSize={{ minRows: 2, maxRows: 4 }}
            placeholder={'每行一个 IP 或 CIDR，如 203.0.113.10、10.0.0.0/8；留空表示不限制'}
            onChange={setIpText}
          />
          <div style={{ marginTop: 4, color: 'var(--color-text-3)', fontSize: 12 }}>
            最多 20 条，格式由服务端校验；留空表示不限制来源 IP。
          </div>
        </div>

        {!canSubmit && !create.isPending && (
          <Alert
            type="info"
            content="填写名称并至少选择一项权限后即可创建。"
            style={{ marginBottom: 0 }}
          />
        )}
      </div>

      <div style={{ display: 'flex', justifyContent: 'flex-end', gap: 8, marginTop: 20 }}>
        <Button disabled={create.isPending} onClick={handleCancel}>
          取消
        </Button>
        <Button type="primary" loading={create.isPending} disabled={!canSubmit} onClick={handleSubmit}>
          创建
        </Button>
      </div>
    </Modal>
  )
}
