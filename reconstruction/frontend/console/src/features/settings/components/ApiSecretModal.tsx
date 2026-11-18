import { useState } from 'react'
import type { CSSProperties } from 'react'
import { Alert, Button, Checkbox, Modal } from '@arco-design/web-react'

import type { ApiKeyCreated } from '../api'

interface Props {
  /** 非 null 时展示；父级只在创建成功后传入 */
  created: ApiKeyCreated | null
  onClose: () => void
}

/** 复制到剪贴板；失败时返回 false（调用方展示降级提示，不静默吞掉）。 */
async function copyText(text: string): Promise<boolean> {
  try {
    await navigator.clipboard.writeText(text)
    return true
  } catch {
    return false
  }
}

/**
 * 一次性明文密钥弹窗。
 *
 * 契约：`api_secret` **只在创建响应中出现一次**，关闭后无法再次获取。
 * 因此这里：
 *   - 无取消按钮、`closable/maskClosable/escToExit` 全部关闭
 *   - 必须勾选「我已保存」才能关闭（`footer=null` + 自定义按钮）
 *   - 若浏览器不支持剪贴板 API，明确提示「请手动选中复制」，而不是假装复制成功
 */
export function ApiSecretModal({ created, onClose }: Props) {
  const [confirmed, setConfirmed] = useState(false)
  const [copied, setCopied] = useState<'api_id' | 'api_secret' | 'failed' | null>(null)

  function handleCopy(which: 'api_id' | 'api_secret', value: string | undefined): void {
    if (!value) return
    void copyText(value).then((ok) => {
      setCopied(ok ? which : 'failed')
    })
  }

  function handleClose(): void {
    setConfirmed(false)
    setCopied(null)
    onClose()
  }

  if (!created) return null

  return (
    <Modal
      title="请立即保存密钥"
      visible
      closable={false}
      maskClosable={false}
      escToExit={false}
      footer={null}
      autoFocus={false}
    >
      <Alert
        type="warning"
        showIcon
        title="密钥只显示这一次"
        content="关闭本窗口后无法再次查看。请现在复制并妥善保存；如已丢失，只能删除后重新创建。"
        style={{ marginBottom: 16 }}
      />

      <dl style={{ margin: 0, display: 'flex', flexDirection: 'column', gap: 12 }}>
        <div>
          <dt style={{ color: 'var(--color-text-3)', fontSize: 12, marginBottom: 4 }}>API ID</dt>
          <dd style={{ margin: 0, display: 'flex', alignItems: 'center', gap: 8 }}>
            <code style={codeStyle}>{created.api_id ?? '--'}</code>
            <Button
              size="small"
              disabled={!created.api_id}
              onClick={() => {
                handleCopy('api_id', created.api_id)
              }}
            >
              复制
            </Button>
          </dd>
          <div style={{ marginTop: 4, color: 'var(--color-text-3)', fontSize: 12 }}>
            API ID 可公开，用于标识调用方。
          </div>
        </div>

        <div>
          <dt style={{ color: 'var(--color-text-3)', fontSize: 12, marginBottom: 4 }}>API Secret</dt>
          <dd style={{ margin: 0, display: 'flex', alignItems: 'center', gap: 8 }}>
            <code style={{ ...codeStyle, wordBreak: 'break-all' }}>{created.api_secret}</code>
            <Button
              size="small"
              onClick={() => {
                handleCopy('api_secret', created.api_secret)
              }}
            >
              复制
            </Button>
          </dd>
          <div style={{ marginTop: 4, color: 'var(--color-text-3)', fontSize: 12 }}>
            用于计算请求签名，等同于密码，不要提交到代码仓库或公开渠道。
          </div>
        </div>
      </dl>

      {copied === 'failed' && (
        <Alert
          type="error"
          showIcon
          title="复制失败"
          content="当前浏览器不允许自动写入剪贴板，请手动选中上面的内容复制。"
          style={{ marginTop: 12, marginBottom: 0 }}
        />
      )}
      {copied !== null && copied !== 'failed' && (
        <div style={{ marginTop: 12, color: 'var(--color-text-3)', fontSize: 12 }}>
          已复制到剪贴板。
        </div>
      )}

      <div style={{ marginTop: 16 }}>
        <Checkbox
          checked={confirmed}
          onChange={(checked: boolean) => {
            setConfirmed(checked)
          }}
        >
          我已保存该密钥，并理解关闭后无法再次查看
        </Checkbox>
      </div>

      <div style={{ display: 'flex', justifyContent: 'flex-end', marginTop: 16 }}>
        <Button type="primary" disabled={!confirmed} onClick={handleClose}>
          我已保存
        </Button>
      </div>
    </Modal>
  )
}

const codeStyle: CSSProperties = {
  flex: 1,
  minWidth: 0,
  padding: '6px 8px',
  background: 'var(--color-fill-2)',
  border: '1px solid var(--color-border-2)',
  borderRadius: 2,
  fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Consolas, monospace',
  fontSize: 12,
}
