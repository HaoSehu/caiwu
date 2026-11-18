import { useState } from 'react'
import { useMutation } from '@tanstack/react-query'
import { Button, Form, Input } from '@arco-design/web-react'
import { useNavigate } from 'react-router'

import { useAuth } from '@/shared/auth/useAuth'

import { ApiErrorBanner } from './ApiErrorBanner'
import { changePassword } from '../api'
import type { ChangePasswordBody } from '../api'
import { fieldErrorsOf, serverFieldProps } from '../form'

const FormItem = Form.Item

/** 改密码表单字段。 */
interface PasswordFormValues {
  current_password: string
  new_password: string
  confirm_password: string
}

/**
 * 修改密码。
 *
 * 契约：`PUT /api/v1/client/auth/me/password`（整体替换，非部分更新）。
 *
 * **成功后必须重新登录**：后端会吊销该用户的全部会话（access + refresh），
 * 包括发起本次请求的这台设备。因此这里先清本地会话再跳登录页——
 * 否则页面会停在一个「看起来已登录、实际每次请求都 401」的状态。
 *
 * 确认密码只在前端校验，不发给后端（后端契约只有 `current_password`
 * 与 `new_password` 两个字段）。
 */
export function ChangePasswordForm() {
  const navigate = useNavigate()
  const clearSession = useAuth((s) => s.clear)
  const [form] = Form.useForm<PasswordFormValues>()
  const [done, setDone] = useState(false)

  const save = useMutation({
    mutationFn: (body: ChangePasswordBody) => changePassword(body),
    onSuccess: () => {
      // 这里**不立刻** clearSession：清空 token 会让 RequireAuth 在下一帧
      // 把页面重定向到 /login，用户根本看不到「为什么被踢出去」。
      // 后端已吊销全部会话，本地 token 实际已失效（后续 401 会自动清理），
      // 由用户在下面的成功页显式点「去登录」完成收尾。
      setDone(true)
    },
  })

  const fieldErrors = fieldErrorsOf(save)

  if (done) {
    return (
      <div>
        <div style={{ color: 'var(--color-success-6)', marginBottom: 12 }}>
          密码已修改，全部会话已吊销。请使用新密码重新登录。
        </div>
        <Button
          type="primary"
          onClick={() => {
            // 用户已读完提示，此时才清本地会话并跳登录：
            // 先清再跳，避免 RequireAuth 与 navigate 竞争导致落点不确定
            clearSession()
            void navigate('/login', { replace: true })
          }}
        >
          去登录
        </Button>
      </div>
    )
  }

  return (
    <div style={{ maxWidth: 480 }}>
      {save.isError && <ApiErrorBanner error={save.error} />}
      <Form<PasswordFormValues>
        form={form}
        layout="vertical"
        onSubmit={(values) => {
          save.mutate({
            current_password: values.current_password,
            new_password: values.new_password,
          })
        }}
      >
        <FormItem
          label="当前密码"
          field="current_password"
          rules={[{ required: true, message: '请输入当前密码' }]}
          {...serverFieldProps(fieldErrors, 'current_password')}
        >
          <Input.Password placeholder="当前登录密码" autoComplete="current-password" />
        </FormItem>
        <FormItem
          label="新密码"
          field="new_password"
          rules={[
            { required: true, message: '请输入新密码' },
            { minLength: 8, message: '新密码至少 8 位' },
            { maxLength: 128, message: '新密码最多 128 位' },
            {
              validator: (value: string | undefined, callback: (error?: string) => void) => {
                if (value !== undefined && value !== '' && value === form.getFieldValue('current_password')) {
                  callback('新密码不能与当前密码相同')
                  return
                }
                callback()
              },
            },
          ]}
          {...serverFieldProps(fieldErrors, 'new_password')}
          extra="建议使用字母、数字与符号组合；修改后所有设备需重新登录。"
        >
          <Input.Password placeholder="至少 8 位" autoComplete="new-password" />
        </FormItem>
        <FormItem
          label="确认新密码"
          field="confirm_password"
          rules={[
            { required: true, message: '请再次输入新密码' },
            {
              validator: (value: string | undefined, callback: (error?: string) => void) => {
                if (value !== undefined && value !== form.getFieldValue('new_password')) {
                  callback('两次输入的新密码不一致')
                  return
                }
                callback()
              },
            },
          ]}
        >
          <Input.Password placeholder="再次输入新密码" autoComplete="new-password" />
        </FormItem>
        <Button type="primary" htmlType="submit" loading={save.isPending}>
          修改密码
        </Button>
      </Form>
    </div>
  )
}
