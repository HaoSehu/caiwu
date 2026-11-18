import { useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Button, Checkbox, Input, Modal } from '@arco-design/web-react'

import { ApiErrorBanner } from './ApiErrorBanner'
import { API_KEY_SCOPES, parseIpAllowlist, updateApiKey } from '../api'
import type { ApiKeyRecord, ApiKeyScope, UpdateApiKeyBody } from '../api'

interface Props {
  /** 非 null 时打开 */
  apiKey: ApiKeyRecord | null
  onCancel: () => void
  onSaved: () => void
}

/**
 * 修改密钥（名称 / 权限 / IP 白名单）。
 *
 * 只发送**用户实际改动过**的字段：PATCH 是部分更新，把未改动的字段一并回传
 * 会制造无意义的并发冲突（另一个标签页刚改过的值可能被旧值覆盖）。
 *
 * 明文 secret 不可修改，也不回显——契约里就没有这个字段。
 *
 * 实现说明：外层只做「是否展示」的判断；真正的表单在 `EditApiKeyForm` 里，
 * 由父级用 `key={apiKey.id}` 挂载——换一行时整棵表单重建，
 * 初值直接来自 props，不需要 effect 里 setState（那会触发级联渲染）。
 */
export function EditApiKeyModal({ apiKey, onCancel, onSaved }: Props) {
  if (!apiKey) return null
  return <EditApiKeyForm key={apiKey.id} apiKey={apiKey} onCancel={onCancel} onSaved={onSaved} />
}

function EditApiKeyForm({
  apiKey,
  onCancel,
  onSaved,
}: {
  apiKey: ApiKeyRecord
  onCancel: () => void
  onSaved: () => void
}) {
  const queryClient = useQueryClient()
  const [name, setName] = useState(apiKey.name)
  const [scopes, setScopes] = useState<ApiKeyScope[]>([...apiKey.scopes])
  const [ipText, setIpText] = useState((apiKey.ip_allowlist ?? []).join('\n'))

  const update = useMutation({
    mutationFn: (body: UpdateApiKeyBody) => updateApiKey(apiKey.id, body),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ['console', 'settings', 'api-keys'] })
      onSaved()
    },
  })

  const nameTrimmed = name.trim()
  const nameChanged = nameTrimmed !== apiKey.name
  const scopesChanged =
    scopes.length !== apiKey.scopes.length || scopes.some((s) => !apiKey.scopes.includes(s))
  const allowlistChanged =
    parseIpAllowlist(ipText).join('\n') !== (apiKey.ip_allowlist ?? []).join('\n')
  const dirty = nameChanged || scopesChanged || allowlistChanged
  const canSubmit = dirty && nameTrimmed.length > 0 && scopes.length > 0 && !update.isPending

  function handleSubmit(): void {
    if (!canSubmit) return
    const body: UpdateApiKeyBody = {}
    if (nameChanged) body.name = nameTrimmed
    if (scopesChanged) body.scopes = scopes
    if (allowlistChanged) body.ip_allowlist = parseIpAllowlist(ipText)
    update.mutate(body)
  }

  return (
    <Modal
      title={`修改密钥 · ${apiKey.name}`}
      visible
      onCancel={onCancel}
      footer={null}
      closable={!update.isPending}
      maskClosable={!update.isPending}
      escToExit={!update.isPending}
      autoFocus={false}
    >
      {update.isError && <ApiErrorBanner error={update.error} />}

      <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
        <div>
          <div style={{ marginBottom: 6 }}>名称</div>
          <Input value={name} maxLength={64} showWordLimit onChange={setName} />
        </div>

        <div>
          <div style={{ marginBottom: 6 }}>权限范围</div>
          <Checkbox.Group
            value={scopes}
            onChange={(values) => {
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
        </div>

        <div>
          <div style={{ marginBottom: 6 }}>IP 白名单</div>
          <Input.TextArea
            value={ipText}
            autoSize={{ minRows: 2, maxRows: 4 }}
            placeholder="每行一个 IP 或 CIDR；留空表示不限制"
            onChange={setIpText}
          />
        </div>

        <div style={{ color: 'var(--color-text-3)', fontSize: 12 }}>
          权限与白名单的变更在下一次调用时生效。降低权限可能立即中断正在运行的脚本。
        </div>
      </div>

      <div
        style={{
          display: 'flex',
          justifyContent: 'space-between',
          alignItems: 'center',
          marginTop: 20,
        }}
      >
        <span style={{ color: 'var(--color-text-3)', fontSize: 12 }}>
          {dirty ? '有未保存的修改' : '未做修改'}
        </span>
        <div style={{ display: 'flex', gap: 8 }}>
          <Button disabled={update.isPending} onClick={onCancel}>
            取消
          </Button>
          <Button
            type="primary"
            loading={update.isPending}
            disabled={!canSubmit}
            onClick={handleSubmit}
          >
            保存
          </Button>
        </div>
      </div>
    </Modal>
  )
}
