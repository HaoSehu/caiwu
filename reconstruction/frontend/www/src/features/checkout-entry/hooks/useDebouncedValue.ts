import { useEffect, useState } from 'react'

/**
 * 值防抖。
 *
 * 用途：配置项每敲一个字符都会变化，直接把它放进 TanStack Query 的 key
 * 会对匿名询价接口（IP 级限流）连发请求。这里让「真正用于询价的值」
 * 在停止输入 `delayMs` 后才更新。
 *
 * 为什么不用第三方库：只需一个值、一个定时器，引入依赖不值当。
 */
export function useDebouncedValue<T>(value: T, delayMs: number): T {
  const [debounced, setDebounced] = useState(value)

  useEffect(() => {
    const timer = window.setTimeout(() => {
      setDebounced(value)
    }, delayMs)
    return () => {
      window.clearTimeout(timer)
    }
  }, [value, delayMs])

  return debounced
}
