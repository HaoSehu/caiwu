import { useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Button, Form, Input, Space } from '@arco-design/web-react'

import { ApiErrorBanner } from './ApiErrorBanner'
import { useCountdown } from '../hooks/useCountdown'
import {
  PROFILE_QUERY_KEY,
  changeEmail,
  sendBindEmailCode,
} from '../api'
import type { ChangeEmailBody } from '../api'
import { fieldErrorsOf, serverFieldProps } from '../form'

const FormItem = Form.Item

/**
 * 邮箱格式的**宽松**校验。
 *
 * 后端用 OpenAPI 的 `format: email` 做最终裁决，前端只拦明显错误
 * （缺 @、缺域名、含空格），不试图复刻完整 RFC 5322——
 * 前端写得越严，越容易把后端能接受的地址错误地拒掉。
 */
const EMAIL_HINT_PATTERN = /^[^\s@]+@[^\s@]+\.[^\s@]+$/

interface EmailFormValues {
  email: string
  code: string
  password: string
}

/**
 * 换绑邮箱。
 *
 * 契约：`PATCH /api/v1/client/auth/me/email`（需新邮箱验证码 + 当前密码）。
 *
 * 验证码用 `purpose=bind_email` 发送（用途不匹配会导致换绑失败）。
 * 成功后失效资料缓存，让首页的「绑定邮箱」立即反映新值。
 */
export function BindEmailForm() {
  const queryClient = useQueryClient()
  const [form] = Form.useForm<EmailFormValues>()
  const [done, setDone] = useState(false)
  const sendCountdown = useCountdown(60)

  const send = useMutation({
    mutationFn: (email: string) => sendBindEmailCode(email),
    onSuccess: () => {
      sendCountdown.start()
    },
  })

  const save = useMutation({
    mutationFn: (body: ChangeEmailBody) => changeEmail(body),
    onSuccess: () => {
      setDone(true)
      form.resetFields()
      void queryClient.invalidateQueries({ queryKey: PROFILE_QUERY_KEY })
    },
  })

  const fieldErrors = fieldErrorsOf(save)

  function requestCode(): void {
    const email = form.getFieldValue('email').trim()
    if (!EMAIL_HINT_PATTERN.test(email)) {
      form.setFields({ email: { error: { message: '请输入有效的邮箱地址' } } })
      return
    }
    send.mutate(email)
  }

  return (
    <div style={{ maxWidth: 480 }}>
      {(send.isError || save.isError) && (
        <ApiErrorBanner error={save.isError ? save.error : send.error} />
      )}
      {done && (
        <div style={{ marginBottom: 12, color: 'var(--color-success-6)' }}>
          邮箱已换绑，之后登录与通知将使用新邮箱。
        </div>
      )}
      <Form<EmailFormValues>
        form={form}
        layout="vertical"
        onSubmit={(values) => {
          setDone(false)
          save.mutate({
            email: values.email.trim(),
            code: values.code.trim(),
            password: values.password,
          })
        }}
      >
        <FormItem
          label="新邮箱"
          field="email"
          rules={[
            { required: true, message: '请输入新邮箱' },
            { match: EMAIL_HINT_PATTERN, message: '邮箱格式不正确' },
          ]}
          {...serverFieldProps(fieldErrors, 'email')}
        >
          <Input placeholder="name@example.com" allowClear />
        </FormItem>
        <FormItem
          label="邮件验证码"
          field="code"
          rules={[
            { required: true, message: '请输入邮件验证码' },
            { match: /^\d{4,8}$/, message: '验证码为 4~8 位数字' },
          ]}
          {...serverFieldProps(fieldErrors, 'code')}
        >
          <Space>
            <Input placeholder="收到的验证码" style={{ width: 180 }} allowClear />
            <Button
              loading={send.isPending}
              disabled={sendCountdown.remaining > 0}
              onClick={requestCode}
            >
              {sendCountdown.remaining > 0
                ? `${String(sendCountdown.remaining)} 秒后重发`
                : '获取验证码'}
            </Button>
          </Space>
        </FormItem>
        <FormItem
          label="当前密码"
          field="password"
          rules={[{ required: true, message: '请输入当前登录密码' }]}
          {...serverFieldProps(fieldErrors, 'password')}
          extra="换绑属于安全操作，需验证当前密码并记录安全审计。"
        >
          <Input.Password placeholder="当前登录密码" autoComplete="current-password" />
        </FormItem>
        <Button type="primary" htmlType="submit" loading={save.isPending}>
          确认换绑
        </Button>
      </Form>
    </div>
  )
}
