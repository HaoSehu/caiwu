import { useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Button, Card, Form, Input, Space } from '@arco-design/web-react'

import { ApiErrorBanner } from '../components/ApiErrorBanner'
import {
  PROFILE_QUERY_KEY,
  getProfile,
  updateProfile,
} from '../api'
import type { ClientProfile, UpdateProfileBody } from '../api'
import { fieldErrorsOf, serverFieldProps } from '../form'

const FormItem = Form.Item

/** 资料表单字段（提交时按「非空才提交」裁剪，见 `toBody`）。 */
interface ProfileFormValues {
  display_name: string
  company: string
  timezone: string
}

const EMPTY_FORM: ProfileFormValues = { display_name: '', company: '', timezone: '' }

/**
 * 表单值 → PATCH 请求体。
 *
 * PATCH 语义：**字段缺席 = 不修改**，空串 = 清空。因此这里只收录非空字段，
 * 用户没填的项不会被误当成「清空」。想把已有值清空需要专门入口
 * （明确的「移除」按钮），当前没有该需求，等有交互设计再加。
 */
function toBody(values: ProfileFormValues): UpdateProfileBody {
  const body: UpdateProfileBody = {}
  const name = values.display_name.trim()
  const company = values.company.trim()
  const timezone = values.timezone.trim()
  if (name !== '') body.display_name = name
  if (company !== '') body.company = company
  if (timezone !== '') body.timezone = timezone
  return body
}

/**
 * 资料编辑页。
 *
 * 契约：`PATCH /api/v1/client/auth/me`。
 *
 * **为什么不直接把查询结果灌进表单**：`GET /client/auth/me` 不返回
 * `company` / `timezone`（它们只出现在 PATCH 请求体里），因此表单只能
 * 可靠回填 `display_name`。其余两项留空并说明「填写后才会保存」，
 * 而不是伪造一个看起来像当前值的占位——那会让用户误以为可以「只改一项」。
 *
 * 「载入当前资料」是显式动作：用户点了才发请求，不在渲染期偷偷请求，
 * 也不会在后台刷新时冲掉正在编辑的内容。
 */
export function ProfileEditPage() {
  const queryClient = useQueryClient()
  const [form] = Form.useForm<ProfileFormValues>()
  const [saved, setSaved] = useState(false)

  const save = useMutation({
    mutationFn: (body: UpdateProfileBody) => updateProfile(body),
    onSuccess: (profile: ClientProfile) => {
      setSaved(true)
      // 用响应回填缓存：资料概览与编辑页共用同一查询键，两处同时更新
      queryClient.setQueryData(PROFILE_QUERY_KEY, profile)
    },
  })

  const load = useMutation({
    mutationFn: () => getProfile(),
    onSuccess: (profile: ClientProfile) => {
      save.reset()
      setSaved(false)
      form.setFieldsValue({
        display_name: profile.display_name ?? '',
        // 接口不返回这两项，这里明确清空而不是保留浏览器上次的输入
        company: '',
        timezone: '',
      })
      queryClient.setQueryData(PROFILE_QUERY_KEY, profile)
    },
  })

  // 422 的字段级错误回填到对应表单项；整体原因由 ApiErrorBanner 展示。
  const fieldErrors = fieldErrorsOf(save)

  return (
    <Card title="资料编辑" style={{ maxWidth: 640 }}>
      {save.isError && <ApiErrorBanner error={save.error} />}
      {load.isError && <ApiErrorBanner error={load.error} />}
      {saved && (
        <div style={{ marginBottom: 12, color: 'var(--color-success-6)', fontSize: 13 }}>
          资料已保存。
        </div>
      )}
      <Form<ProfileFormValues>
        form={form}
        layout="vertical"
        initialValues={EMPTY_FORM}
        onSubmit={(values) => {
          setSaved(false)
          save.mutate(toBody(values))
        }}
      >
        <FormItem
          label="显示名称"
          field="display_name"
          rules={[
            { maxLength: 64, message: '显示名称最多 64 个字符' },
            {
              validator: (value: string | undefined, callback: (error?: string) => void) => {
                if (value !== undefined && value !== '' && value.trim() === '') {
                  callback('显示名称不能只有空白字符')
                  return
                }
                callback()
              },
            },
          ]}
          {...serverFieldProps(fieldErrors, 'display_name')}
          extra="展示在用户中心；留空表示不修改该项。"
        >
          <Input placeholder="不超过 64 个字符" allowClear />
        </FormItem>

        <FormItem
          label="公司名称"
          field="company"
          rules={[{ maxLength: 128, message: '公司名称最多 128 个字符' }]}
          {...serverFieldProps(fieldErrors, 'company')}
          extra="接口不返回当前值，因此这里始终从空开始；留空表示不修改。"
        >
          <Input placeholder="选填" allowClear />
        </FormItem>

        <FormItem
          label="时区"
          field="timezone"
          rules={[{ maxLength: 64, message: '时区最多 64 个字符' }]}
          {...serverFieldProps(fieldErrors, 'timezone')}
          extra="IANA 时区名，如 Asia/Shanghai；影响通知与时间展示。留空表示不修改。"
        >
          <Input placeholder="如 Asia/Shanghai" allowClear />
        </FormItem>

        <Space>
          <Button type="primary" htmlType="submit" loading={save.isPending}>
            保存
          </Button>
          <Button
            onClick={() => {
              form.resetFields()
              save.reset()
              setSaved(false)
            }}
          >
            重置
          </Button>
          <Button
            type="text"
            loading={load.isPending}
            onClick={() => {
              load.mutate()
            }}
          >
            载入当前资料
          </Button>
        </Space>
      </Form>
    </Card>
  )
}
