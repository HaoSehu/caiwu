import { Button, Card, Form, Input } from '@arco-design/web-react'
import { useNavigate } from 'react-router'
import { useMutation } from '@tanstack/react-query'

import { postJSON } from '@/api/client'
import { ApiError } from '@/api/problem'
import { useAuth } from '@/shared/auth/useAuth'
import { ApiErrorBanner } from '@/shared/ui/ApiErrorBanner'

/**
 * 登录响应，字段与 `internal/identity/http.go` 的 `adminLoginResponse` 逐字一致。
 *
 * 三个容易踩的点：
 *   1. 请求体是 `{username, password}`（后端 `adminLoginRequest` 的 json tag），
 *      且 `httpx.DecodeJSON` 开了 `DisallowUnknownFields`——多发一个字段就是 422。
 *   2. `expires_in` 是**相对秒数**，不是绝对时刻；`setSession` 要的是 epoch 毫秒。
 *      这里用客户端时钟换算，代价是客户端时钟漂移会影响本地过期判断；但
 *      真正的有效期由服务端裁决（过期即 401），本地值只用于展示与恢复。
 *   3. 权限列表字段名是 `scopes`（角色权限码并集），**不是** `permissions`。
 *      读错字段会让 `can()` 恒为 false，且不会报错。
 */
interface LoginResponse {
  /** MFA 两步登录（C-IDN-006）本批次未接入，后端恒为 false */
  mfa_required: boolean
  access_token: string
  token_type: string
  /** access token 有效期（秒） */
  expires_in: number
  admin: { id: string; username: string; display_name: string }
  roles: string[]
  scopes: string[]
}

interface LoginFormValues {
  username: string
  password: string
}

const FormItem = Form.Item

/**
 * 管理端登录页。
 *
 * 与旧系统的差异（破坏性重构，不复刻旧 UI）：
 *   - 不再用「验证码 + 账号密码」双字段堆叠；先账号密码，风险时后端要求二次验证
 *   - 错误按 RFC 9457 problem+json 解析，展示 `detail` 而非裸错误码
 */
export function LoginPage() {
  const navigate = useNavigate()
  const setSession = useAuth((s) => s.setSession)
  const [form] = Form.useForm()

  const login = useMutation({
    // 把「MFA 未接入」的判断放在 mutationFn 里而不是 onSuccess 里抛：
    // mutationFn 抛出的错误会走统一的 isError 渲染路径，行为与网络/401 错误一致。
    mutationFn: async (values: LoginFormValues) => {
      const data = await postJSON<LoginResponse>('/api/v1/admin/auth/login', values)
      // mfa_required 目前恒为 false；若后端先一步启用了 MFA，响应里没有可用
      // access_token。此时**不能**把空 token 写进会话（会表现为「已登录但所有
      // 请求 401」），而是如实提示流程未接入。
      if (data.mfa_required || !data.access_token) {
        throw new ApiError(
          {
            type: 'about:blank',
            title: '需要二次验证',
            status: 200,
            detail: '该账号已启用 MFA，两步登录尚未接入本管理端，请联系管理员在后台关闭或稍后重试。',
          },
          200,
        )
      }
      return data
    },
    onSuccess: (data) => {
      // expires_in 是秒，setSession 要 epoch 毫秒
      setSession(data.access_token, Date.now() + data.expires_in * 1000, data.scopes)
      void navigate('/', { replace: true })
    },
    // 错误展示交给 ApiErrorBanner：它会把 ack_pending / 并发冲突这类
    // 「需要人去做一件事」的码渲染成行动指引，而不是一闪而过的 toast。
    // （Arco 的 Message 在测试/无焦点环境下可能不渲染，内联渲染更可靠。）
    onError: () => {
      /* 状态由 mutation.error 承载，见下方渲染 */
    },
  })

  return (
    <div
      style={{
        minHeight: '100vh',
        display: 'grid',
        placeItems: 'center',
        background: 'var(--color-fill-1)',
      }}
    >
      <Card style={{ width: 380 }} title="财务管理后台">
        {login.isError && <ApiErrorBanner error={login.error} />}
        <Form
          form={form}
          layout="vertical"
          onSubmit={(values: LoginFormValues) => {
            login.mutate(values)
          }}
        >
          <FormItem
            label="账号"
            field="username"
            rules={[{ required: true, message: '请输入账号' }]}
          >
            <Input placeholder="管理员账号" autoComplete="username" />
          </FormItem>
          <FormItem
            label="密码"
            field="password"
            rules={[{ required: true, message: '请输入密码' }]}
          >
            <Input.Password placeholder="密码" autoComplete="current-password" />
          </FormItem>
          <Button type="primary" htmlType="submit" long loading={login.isPending}>
            登录
          </Button>
        </Form>
      </Card>
    </div>
  )
}
