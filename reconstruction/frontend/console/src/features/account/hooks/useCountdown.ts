import { useEffect, useState } from 'react'

/**
 * 验证码重发倒计时。
 *
 * 只用整数秒，不存截止时刻：`Date.now()` 在渲染期读取会破坏组件纯度，
 * 而倒计时本身不需要精确到毫秒（限流窗口由后端裁决，前端只是防连点）。
 *
 * 用法：
 * ```tsx
 * const { remaining, start } = useCountdown(60)
 * // 发送成功后 start()，按钮 disabled={remaining > 0}
 * ```
 *
 * 每次 `remaining` 变化注册一个 1 秒定时器并在清理时撤销，
 * 因此组件卸载后不会再 setState（不会出现卸载后更新状态的告警）。
 */
export function useCountdown(seconds = 60): {
  remaining: number
  start: () => void
} {
  const [remaining, setRemaining] = useState(0)

  useEffect(() => {
    if (remaining <= 0) return
    const timer = globalThis.setTimeout(() => {
      setRemaining((prev) => (prev > 0 ? prev - 1 : 0))
    }, 1000)
    return () => {
      globalThis.clearTimeout(timer)
    }
  }, [remaining])

  return {
    remaining,
    start: () => {
      setRemaining(seconds)
    },
  }
}
