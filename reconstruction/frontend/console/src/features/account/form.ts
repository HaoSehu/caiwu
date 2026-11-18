import type { FormItemProps } from '@arco-design/web-react'

import { apiFieldErrors } from './api'

/**
 * 把 422 的字段级错误转成可直接展开到 `<Form.Item>` 的属性。
 *
 * 为什么需要这一层：tsconfig 开了 `exactOptionalPropertyTypes`，
 * 直接写 `validateStatus={err ? 'error' : undefined}` 会报类型错误
 * （`undefined` 不能赋给可选属性）；而始终传 `validateStatus="error"`
 * 又会让没错误的表单项也标红。
 *
 * 返回**空对象**表示「该字段没有服务端错误」，展开后不改变表单项外观：
 * ```tsx
 * <Form.Item {...serverFieldProps(errors, 'phone')} />
 * ```
 */
export function serverFieldProps(
  errors: ReadonlyMap<string, string>,
  field: string,
): Pick<FormItemProps, 'validateStatus' | 'help'> {
  const message = errors.get(field)
  return message === undefined ? {} : { validateStatus: 'error', help: message }
}

/**
 * 从 mutation 的错误中解析字段级错误（非错误态返回空 Map）。
 *
 * 与 `apiFieldErrors` 的区别只在参数形态：这里收 `{ isError, error }`，
 * 便于在组件里一行拿到结果。
 */
export function fieldErrorsOf(state: {
  isError: boolean
  error: unknown
}): ReadonlyMap<string, string> {
  return state.isError ? apiFieldErrors(state.error) : new Map<string, string>()
}
