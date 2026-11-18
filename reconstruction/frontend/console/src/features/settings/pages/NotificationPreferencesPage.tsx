import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Alert, Button, Card, Checkbox, Spin, Switch, Tag } from '@arco-design/web-react'

import { ApiErrorBanner } from '../components/ApiErrorBanner'
import {
  NOTIFICATION_SCENES,
  getNotificationPreferences,
  updateNotificationPreferences,
} from '../api'
import type { NotificationChannels, NotificationPreferences } from '../api'

/** 编辑态：渠道开关 + 场景开关（场景表保持**稀疏**，与后端语义一致）。 */
interface Draft {
  channels: NotificationChannels
  /** 键不存在 = 沿用渠道默认，语义与后端 `event_toggles` 一致 */
  event_toggles: Record<string, boolean>
}

function draftFrom(prefs: NotificationPreferences): Draft {
  const toggles: Record<string, boolean> = { ...(prefs.event_toggles ?? {}) }
  return { channels: { ...prefs.channels }, event_toggles: toggles }
}

/** 草稿 → 请求体；`event_toggles` 为空时不发该字段（不制造空 map）。 */
function toBody(draft: Draft): NotificationPreferences {
  const body: NotificationPreferences = { channels: draft.channels }
  if (Object.keys(draft.event_toggles).length > 0) {
    body.event_toggles = draft.event_toggles
  }
  return body
}

/** 渠道开关的展示顺序与文案。 */
const CHANNELS: readonly { key: keyof NotificationChannels; label: string; desc: string }[] = [
  {
    key: 'inapp',
    label: '站内消息',
    desc: '在用户中心的消息中心展示，登录后可见。',
  },
  {
    key: 'email',
    label: '邮件',
    desc: '发送到账户绑定邮箱；请确保邮箱已验证。',
  },
  {
    key: 'sms',
    label: '短信',
    desc: '发送到绑定手机号，可能产生运营商费用；重要安全事件建议保留。',
  },
]

/**
 * 通知偏好页。
 *
 * 契约：`GET/PATCH /api/v1/client/auth/me/notification-preferences`。
 *
 * 交互取舍：
 *   - PATCH 提交**整份**偏好（不是增量）。请求体始终带三个渠道，
 *     `event_toggles` 稀疏提交：没被用户动过的场景不写入，
 *     避免把「后端未来新增的场景」误存为「关闭」。
 *   - 草稿用 `useState<Draft | null>` 表达：null = 尚未修改（直接展示服务端值），
 *     非 null = 用户改过。这样不需要 effect 同步、也不会在后台刷新时
 *     冲掉用户正在编辑的内容。
 */
export function NotificationPreferencesPage() {
  const queryClient = useQueryClient()
  const [draft, setDraft] = useState<Draft | null>(null)

  const query = useQuery({
    queryKey: ['console', 'settings', 'notification-preferences'],
    queryFn: getNotificationPreferences,
  })

  const save = useMutation({
    mutationFn: updateNotificationPreferences,
    onSuccess: (data) => {
      // 用响应回填缓存（后端可能规范化了稀疏 map），并退出编辑态
      queryClient.setQueryData(['console', 'settings', 'notification-preferences'], data)
      setDraft(null)
    },
  })

  if (query.isPending) {
    return <Spin tip="加载中…" style={{ display: 'block', margin: '40px auto' }} />
  }

  if (query.isError) {
    return (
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
    )
  }

  const view = draft ?? draftFrom(query.data)

  function patchDraft(next: Draft): void {
    save.reset()
    setDraft(next)
  }

  function toggleChannel(key: keyof NotificationChannels, checked: boolean): void {
    patchDraft({
      ...view,
      channels: { ...view.channels, [key]: checked },
    })
  }

  function toggleScene(key: string, checked: boolean): void {
    patchDraft({
      ...view,
      event_toggles: { ...view.event_toggles, [key]: checked },
    })
  }

  /**
   * 撤销某场景的显式设置，回到「沿用渠道默认」。
   *
   * `event_toggles` 是稀疏表，键不存在 ≠ false。用 Checkbox 的三态表达：
   * 全选（true）/ 未选（false）/ 半选（未设置）。
   */
  function clearScene(key: string): void {
    const nextToggles: Record<string, boolean> = {}
    for (const [k, v] of Object.entries(view.event_toggles)) {
      if (k !== key) nextToggles[k] = v
    }
    patchDraft({ ...view, event_toggles: nextToggles })
  }

  const enabledScenes = NOTIFICATION_SCENES.filter(
    (scene) => view.event_toggles[scene.key] === true,
  ).length
  const inheritedScenes = NOTIFICATION_SCENES.filter(
    (scene) => view.event_toggles[scene.key] === undefined,
  ).length

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <p style={{ margin: 0, color: 'var(--color-text-2)' }}>
        选择接收哪些通知、走哪些渠道。安全类通知（密码、邮箱、手机号变更）建议保持开启。
      </p>

      {save.isError && <ApiErrorBanner error={save.error} />}
      {save.isSuccess && (
        <Alert type="success" showIcon title="通知偏好已保存" style={{ marginBottom: 0 }} />
      )}

      <Card title="接收渠道">
        <div style={{ display: 'flex', flexDirection: 'column' }}>
          {CHANNELS.map((channel, index) => (
            <div
              key={channel.key}
              style={{
                display: 'flex',
                alignItems: 'center',
                justifyContent: 'space-between',
                gap: 16,
                padding: '12px 0',
                borderTop: index === 0 ? 'none' : '1px solid var(--color-border-2)',
              }}
            >
              <div style={{ minWidth: 0 }}>
                <div style={{ fontWeight: 500 }}>{channel.label}</div>
                <div style={{ color: 'var(--color-text-3)', fontSize: 12, marginTop: 2 }}>
                  {channel.desc}
                </div>
              </div>
              <Switch
                checked={view.channels[channel.key]}
                onChange={(checked) => {
                  toggleChannel(channel.key, checked)
                }}
              />
            </div>
          ))}
        </div>
      </Card>

      <Card
        title="按事件设置"
        extra={
          <span style={{ color: 'var(--color-text-3)', fontSize: 12 }}>
            开启 {enabledScenes} · 跟随默认 {inheritedScenes}
          </span>
        }
      >
        <div style={{ display: 'flex', flexDirection: 'column' }}>
          {NOTIFICATION_SCENES.map((scene, index) => {
            const explicit = view.event_toggles[scene.key]
            return (
              <div
                key={scene.key}
                style={{
                  display: 'flex',
                  alignItems: 'center',
                  justifyContent: 'space-between',
                  gap: 16,
                  padding: '12px 0',
                  borderTop: index === 0 ? 'none' : '1px solid var(--color-border-2)',
                }}
              >
                <div style={{ minWidth: 0 }}>
                  <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                    <span style={{ fontWeight: 500 }}>{scene.label}</span>
                    {explicit === undefined && <Tag size="small">跟随默认</Tag>}
                  </div>
                  <div style={{ color: 'var(--color-text-3)', fontSize: 12, marginTop: 2 }}>
                    {scene.description}
                  </div>
                </div>
                <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
                  {explicit !== undefined && (
                    <Button
                      size="mini"
                      type="text"
                      onClick={() => {
                        clearScene(scene.key)
                      }}
                    >
                      恢复默认
                    </Button>
                  )}
                  {/*
                    三态 Checkbox 而不是 Switch：`event_toggles` 稀疏，
                    键不存在表示「沿用渠道默认」，用两态开关会把它误显示为「开启」，
                    并在保存时凭空写入一个 true。鼠标悬停可看说明。
                  */}
                  <Checkbox
                    checked={explicit === true}
                    indeterminate={explicit === undefined}
                    onChange={(checked: boolean) => {
                      toggleScene(scene.key, checked)
                    }}
                  >
                    {explicit === undefined ? '默认' : explicit ? '开启' : '关闭'}
                  </Checkbox>
                </div>
              </div>
            )
          })}
        </div>
        <div style={{ marginTop: 12, color: 'var(--color-text-3)', fontSize: 12 }}>
          「跟随默认」表示未显式设置，由渠道与该场景的默认策略决定；未在本页列出的通知类型
          同样沿用默认，本页不会覆盖它们。
        </div>
      </Card>

      <div style={{ display: 'flex', justifyContent: 'flex-end', gap: 8 }}>
        <Button
          disabled={draft === null || save.isPending}
          onClick={() => {
            save.reset()
            setDraft(null)
          }}
        >
          放弃修改
        </Button>
        <Button
          type="primary"
          loading={save.isPending}
          disabled={draft === null}
          onClick={() => {
            save.mutate(toBody(view))
          }}
        >
          保存设置
        </Button>
      </div>
    </div>
  )
}
