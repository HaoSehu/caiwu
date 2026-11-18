import { Alert, Button, Card, Form, Input } from '@arco-design/web-react'
import { useMutation } from '@tanstack/react-query'
import { useLocation, useNavigate } from 'react-router'

import { postJSON } from '@/api/client'
import { ApiError } from '@/api/problem'
import { useAuth } from '@/shared/auth/useAuth'

/**
 * 用户中心登录页（`POST /api/v1/client/auth/login`）。
 *
 * 契约以 `internal/identity/http.go` 的 `tokenResponse` 为准：
 *   - 只有 access_token / token_type / expires_in（**秒**）
 *   - **没有** permissions / expires_at：client 令牌签发时 scopes 为空，
 *     权限码来源尚未落到登录响应里，因此 `setSession` 的第三个参数传空数组，
 *     不猜、不从 token 里解出未验证的内容。
 *
 * 视觉与管理端登录页保持一致：白卡 + 平实表单，无渐变、浮卡、发光。
 */

interface LoginResponse {
  access_token: string
  token_type: string
  /** access token 有效期（秒） */
  expires_in: number
}

/** 登录来源页：由 RequireAuth 以 `state.from` 传入。 */
function safeRedirectTarget(state: unknown): string {
  if (typeof state !== 'object' || state === null) return '/account'
  const from = (state as { from?: unknown }).from
  // 只接受站内绝对路径：`//evil.com` 是协议相对 URL，会被浏览器当成外站；
  // 回到 /login 则会在登录成功后再次看到登录页，等于自锁，也一并排除。
  if (
    typeof from !== 'string' ||
    !from.startsWith('/') ||
    from.startsWith('//') ||
    from === '/login'
  ) {
    return '/account'
  }
  return from
}

/**
 * 登录失败提示。
 *
 * **不区分「账号不存在」与「密码错误」**：后端已把两者（以及存储值损坏）统一成
 * 401 + 固定 detail「账号或口令错误」以防账号枚举。前端若按错误码分支、或在账号
 * 字段上回填「该账号不存在」，都把后端的防枚举努力抵消掉了。这里只按状态区分
 * 「限流 / 服务不可用 / 凭证问题」三类，且凭证问题一律用后端下发的同一段 detail。
 */
function LoginErrorAlert({ error }: { error: unknown }) {
  if (!(error instanceof ApiError)) {
    return (
      <Alert
        type="error"
        showIcon
        title="登录失败"
        content="网络或服务异常，请稍后重试。"
        style={{ marginBottom: 12 }}
      />
    )
  }

  // 5xx：按钮再点也没用，明确告诉用户「不是账号密码填错了」
  if (error.httpStatus >= 500) {
    return (
      <Alert
        type="warning"
        showIcon
        title="服务暂时不可用"
        content={`登录服务当前异常（HTTP ${error.httpStatus}），这不代表你的账号有问题，请稍后重试。`}
        style={{ marginBottom: 12 }}
      />
    )
  }

  if (error.httpStatus === 429) {
    return (
      <Alert
        type="warning"
        showIcon
        title="操作过于频繁"
        content="登录尝试触发了限流。请稍后再试，连续点击只会延长等待时间。"
        style={{ marginBottom: 12 }}
      />
    )
  }

  // 凭据错误、字段校验（422）等：只展示后端给的 title + detail，不追加任何推断
  return (
    <Alert
      type="error"
      showIcon
      title={error.problem.title}
      content={
        <>
          <div>{error.message}</div>
          {error.problem.request_id && (
            <div style={{ marginTop: 4, color: 'var(--color-text-3)', fontSize: 12 }}>
              request_id: {error.problem.request_id}
            </div>
          )}
        </>
      }
      style={{ marginBottom: 12 }}
    />
  )
}

export function LoginPage() {
  const navigate = useNavigate()
  const location = useLocation()
  const setSession = useAuth((s) => s.setSession)
  const [form] = Form.useForm()

  const login = useMutation({
    mutationFn: (values: { account: string; password: string }) =>
      postJSON<LoginResponse>('/api/v1/client/auth/login', values),
    onSuccess: (data) => {
      // 接口给的是相对秒数，换算成绝对时刻存入 store：刷新页面后按本机时钟判断
      // 是否过期即可，不需要再解析 token 载荷（前端不验签，解出来的内容也不可信）。
      setSession(data.access_token, Date.now() + data.expires_in * 1000, [])
      void navigate(safeRedirectTarget(location.state), { replace: true })
    },
    // 错误由 mutation.error 承载并在下方内联渲染；不用 toast，避免一闪而过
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
      <Card style={{ width: 380 }} title="用户中心">
        {login.isError && <LoginErrorAlert error={login.error} />}
        <Form
          form={form}
          layout="vertical"
          onSubmit={(values: { account: string; password: string }) => {
            login.mutate(values)
          }}
        >
          <Form.Item
            label="账号"
            field="account"
            rules={[{ required: true, message: '请输入账号' }]}
          >
            <Input placeholder="手机号 / 邮箱 / 用户名" autoComplete="username" />
          </Form.Item>
          <Form.Item
            label="密码"
            field="password"
            rules={[{ required: true, message: '请输入密码' }]}
          >
            <Input.Password placeholder="密码" autoComplete="current-password" />
          </Form.Item>
          <Button type="primary" htmlType="submit" long loading={login.isPending}>
            登录
          </Button>
        </Form>
      </Card>
    </div>
  )
}
