import { toUserMessage } from "./userMessage.ts";

export type UserAction = "login" | "forbidden" | "retry" | "none";

export interface UserActionResolution {
  status: number;
  code?: string;
  message: string;
  action: UserAction;
}

const FALLBACKS: Record<number, string> = {
  400: "请求参数有误，请检查后重试",
  401: "登录状态已过期，请重新登录",
  403: "当前账号无权执行该操作",
  404: "请求的资源不存在或已被删除",
  409: "当前状态不允许执行该操作",
  422: "提交的内容未通过校验，请检查后重试",
  429: "请求过于频繁，请稍后重试",
  500: "服务暂时不可用，请稍后重试",
  501: "该功能尚未接入",
  503: "服务暂时不可用，请稍后重试",
};

function actionOf(status: number): UserAction {
  if (status === 401) return "login";
  if (status === 403) return "forbidden";
  if (status === 429) return "retry";
  return "none";
}

/**
 * 按 HTTP 状态码给出「用户可见文案 + 客户端动作」。
 *
 * 关键约束：
 * - 401 → `login`：调用方负责清 token 并跳登录；
 * - 403 → `forbidden`：**不得清 token**，跨端令牌或权限不足不等于登录失效；
 * - 429 → `retry`：提示限流，不登出；
 * - 未登记状态码回退通用文案，不透出堆栈或英文原文。
 */
export function resolveUserAction(
  status: number,
  detail?: unknown,
  code?: string,
): UserActionResolution {
  const normalized = Number.isFinite(Number(status)) ? Number(status) : 0;
  const fallback = FALLBACKS[normalized] ?? "操作失败，请稍后重试";
  return {
    status: normalized,
    code,
    message: toUserMessage(detail, fallback),
    action: actionOf(normalized),
  };
}