import type { ReactNode } from 'react'
import { Image } from '@arco-design/web-react'

import { formatBytes } from '../format'
import type { TicketAttachment } from '../types'

/**
 * 附件列表。
 *
 * 后端返回的是**完整 URL**（`attachment.url`），前端不拼接、不加签名——
 * 签名与有效期是服务端的责任，前端拼出来只会在签名过期时出现「图片 404 但
 * 接口正常」这种难查的现象。
 *
 * 用 Arco `Image` 而不是 `<img>`：它自带预览与加载失败占位，且不会把大图
 * 直接撑破列表行。非图片附件退化成普通下载链接。
 *
 * `items` 显式接受 `undefined`（`exactOptionalPropertyTypes` 下 `items?: T[]`
 * 不接受 `undefined`），调用方可以直接传后端可能缺省的 `attachments` 字段。
 */
export function AttachmentList({ items }: { items: TicketAttachment[] | undefined }): ReactNode {
  if (!items || items.length === 0) return null

  return (
    <div style={{ display: 'flex', flexWrap: 'wrap', gap: 8, marginTop: 8 }}>
      {items.map((item) => {
        const isImage = item.content_type.startsWith('image/')
        return isImage ? (
          <Image
            key={item.id}
            src={item.url}
            alt={item.filename}
            width={96}
            height={96}
            style={{ objectFit: 'cover', border: '1px solid var(--color-border-2)' }}
            preview
          />
        ) : (
          <a key={item.id} href={item.url} target="_blank" rel="noreferrer">
            {item.filename}（{formatBytes(item.size_bytes)}）
          </a>
        )
      })}
    </div>
  )
}
