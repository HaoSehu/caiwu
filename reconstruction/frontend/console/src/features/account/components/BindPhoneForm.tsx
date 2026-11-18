import { useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Button, Form, Input, Space } from '@arco-design/web-react'

import { ApiErrorBanner } from './ApiErrorBanner'
import { useCountdown } from '../hooks/useCountdown'
import {
  PROFILE_QUERY_KEY,
  changePhone,
  sendBindPhoneCode,
} from '../api'
import type { ChangePhoneBody } from '../api'
import { fieldErrorsOf, serverFieldProps } from '../form'

const FormItem = Form.Item

/** 大陆手机号（与后端 OpenAPI 的 `^1[3-9][0-9]{9}$` 保持一致）。 */
const PHONE_PATTERN = /^1[3-9]\d{9}$/

interface PhoneFormValues {
  phone: string
  code: string
  password: string
}

/**
 * 换绑手机。
 *
 * 契约：`PATCH /api/v1/client/auth/me/phone`（需新号码验证码 + 当前密码）。
 *
 * 验证码必须用 `purpose=bind_phone` 发送：后端按「手机号 + 用途」限流，
 * 用途不匹配时换绑校验会失败。倒计时只用于防连点，真正的限流在后端。
 *
 * 成功后资料缓存失效——首页显示的脱敏手机号必须立刻变成新号码，
 * 不能等下一次整页刷新。
 */
export function BindPhoneForm() {
  const queryClient = useQueryClient()
  const [form] = Form.useForm<PhoneFormValues>()
  const [done, setDone] = useState(false)
  const sendCountdown = useCountdown(60)

  const send = useMutation({
    mutationFn: (phone: string) => sendBindPhoneCode(phone),
    onSuccess: () => {
      sendCountdown.start()
    },
  })

  const save = useMutation({
    mutationFn: (body: ChangePhoneBody) => changePhone(body),
    onSuccess: () => {
      setDone(true)
      form.resetFields()
      void queryClient.invalidateQueries({ queryKey: PROFILE_QUERY_KEY })
    },
  })

  const fieldErrors = fieldErrorsOf(save)

  function requestCode(): void {
    const phone = form.getFieldValue('phone').trim()
    if (!PHONE_PATTERN.test(phone)) {
      form.setFields({ phone: { error: { message: '请输入有效的 11 位手机号' } } })
      return
    }
    send.mutate(phone)
  }

  return (
    <div style={{ maxWidth: 480 }}>
      {(send.isError || save.isError) && (
        <ApiErrorBanner error={save.isError ? save.error : send.error} />
      )}
      {done && (
        <div style={{ marginBottom: 12, color: 'var(--color-success-6)' }}>
          手机号已换绑，之后登录与通知将使用新号码。
        </div>
      )}
      <Form<PhoneFormValues>
        form={form}
        layout="vertical"
        onSubmit={(values) => {
          setDone(false)
          save.mutate({
            phone: values.phone.trim(),
            code: values.code.trim(),
            password: values.password,
          })
        }}
      >
        <FormItem
          label="新手机号"
          field="phone"
          rules={[
            { required: true, message: '请输入新手机号' },
            { match: PHONE_PATTERN, message: '手机号格式不正确' },
          ]}
          {...serverFieldProps(fieldErrors, 'phone')}
        >
          <Input placeholder="11 位手机号" allowClear />
        </FormItem>
        <FormItem
          label="短信验证码"
          field="code"
          rules={[
            { required: true, message: '请输入短信验证码' },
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
