import { useState } from 'react'
import { Message } from '@arco-design/web-react'
import type { UploadItem, UploadProps } from '@arco-design/web-react/es/Upload'

import { ApiError } from '@/api/client'
import {
  ALLOWED_ATTACHMENT_TYPES,
  MAX_ATTACHMENT_BYTES,
  isTicketAttachment,
  uploadTicketAttachment,
} from '../api'

/** 从受控 fileList 中取出已成功上传的附件 id（保持用户选择顺序）。 */
function attachmentIdsOf(fileList: UploadItem[]): string[] {
  const ids: string[] = []
  for (const item of fileList) {
    if (item.response && isTicketAttachment(item.response)) {
      ids.push(item.response.id)
    }
  }
  return ids
}

export interface AttachmentUpload {
  /** 传给 Arco `<Upload fileList>`（受控） */
  fileList: UploadItem[]
  /** 传给 Arco `<Upload onChange>` */
  setFileList: (list: UploadItem[]) => void
  /** 传给 Arco `<Upload customRequest>` */
  customRequest: NonNullable<UploadProps['customRequest']>
  /** 已成功上传的附件 id，提交时直接带上 */
  attachmentIds: string[]
  /** 正在上传的文件数；>0 时应禁用提交 */
  uploading: number
  /** 清空（回复提交成功后调用） */
  reset: () => void
}

/**
 * 工单附件上传（两段式上传的客户端部分）。
 *
 * 流程（OpenAPI）：`POST /client/tickets/attachments` → 拿 attachment id，
 * 再随建单/回复放到 `attachment_ids`。
 *
 * **为什么 fileList 受控**：附件 id 完全由 `fileList[].response` 推导。
 * 用户删掉一张图，对应的 id 自然从提交体里消失——不需要在 `onRemove` 里
 * 按文件名反查（同名文件会串），也不会出现「图删了、id 还带着」。
 *
 * 校验放在 `customRequest` 里而不是 `beforeUpload`：`beforeUpload` 返回
 * `false` 时 Arco 会静默丢弃文件，用户看不到原因；这里显式 `Message.error`
 * 再 `onError`，列表项以失败态留在页面上，提示与状态一致。
 */
export function useAttachmentUpload(): AttachmentUpload {
  const [fileList, setFileList] = useState<UploadItem[]>([])
  const [uploading, setUploading] = useState(0)

  const customRequest: NonNullable<UploadProps['customRequest']> = (options) => {
    const file = options.file
    if (!ALLOWED_ATTACHMENT_TYPES.includes(file.type)) {
      Message.error('仅支持 jpg / png / webp 图片')
      options.onError({ message: '不支持的图片类型' })
      return
    }
    if (file.size > MAX_ATTACHMENT_BYTES) {
      Message.error('单张图片不能超过 5 MB')
      options.onError({ message: '图片过大' })
      return
    }

    setUploading((n) => n + 1)
    void uploadTicketAttachment(file)
      .then((attachment) => {
        options.onSuccess(attachment)
      })
      .catch((err: unknown) => {
        const msg =
          err instanceof ApiError ? (err.problem.detail ?? err.problem.title) : '上传失败，请重试'
        Message.error(msg)
        // `onError` 的参数类型是 `object | undefined`；把任意异常塞进去会丢类型，
        // 这里只传一个带 message 的普通对象，Arco 只用它标记失败态。
        options.onError({ message: msg })
      })
      .finally(() => {
        setUploading((n) => n - 1)
      })
  }

  return {
    fileList,
    setFileList,
    customRequest,
    attachmentIds: attachmentIdsOf(fileList),
    uploading,
    reset: () => {
      setFileList([])
    },
  }
}
