---
status: current
updated: 2026-11-22
owner: backend-platform
---

# ADR-0001: 成功响应信封化，错误保留 RFC 9457

**状态**：已采纳
**日期**：2026-11-21

## 背景

项目同时存在两套响应格式的诉求：

1. **统一信封** `{code, message, data}` —— 客户端只需读 `data`，不必按端点猜顶层字段
2. **HTTP 语义** —— 网关、缓存、监控、浏览器拦截器都依赖 HTTP 状态码

历史上 Laravel 用 `{code, message, data}` 且错误也塞进 `code`（HTTP 一律 200）。这导致：
- 网关无法识别失败
- 监控无法统计错误率
- 前端拦截器无法统一处理 401

## 决定

**成功响应信封化，错误保留 HTTP 状态码 + RFC 9457。**

### 成功（HTTP 2xx）

```jsonc
{ "code": 0, "message": "ok", "data": { ... } }
```

### 分页（HTTP 2xx）

```jsonc
{ "code": 0, "message": "ok",
  "data": { "list": [...], "total": 100, "page": 1, "page_size": 15, "total_pages": 7 },
  "links": { "self": "...", "next": "...", "prev": "..." } }
```

### 错误（HTTP 4xx/5xx）

```jsonc
{ "type": "about:blank", "title": "参数校验失败", "status": 422,
  "detail": "...", "errors": [{ "field": "page", "message": "..." }] }
```

## 后果

### 好处

- 客户端读成功结果有统一入口（`data`）
- HTTP 状态码权威不被 body 篡改
- 标准 `problem+json` 有现成库支持
- 网关、监控、浏览器拦截器全部正常工作

### 代价

- 客户端需同时处理两种形状（成功信封 vs 错误 problem+json）
- 与 Laravel 的 `{code,message,data}` 不同，迁移期需两套解析

### 实现要点

- `httpx.WriteJSON` 是**唯一**成功响应出口，自动包信封
- `httpx.Page` 实现 `MarshalJSON` 直接输出完整信封，避免被再包一层产生 `data.data`
- `errs.WriteProblem` 是**唯一**错误出口
- `NoContent`（204）不经过 `WriteJSON`，不会出现「204 却有 body」

## 备选方案

### A. 全部改成 `{code, message, data}`（含错误）

**否决理由**：

- 行业共识（[RFC 9457](https://www.rfc-editor.org/rfc/rfc9457.html)、[powerduck](https://blogs.powerduck.com/rest-api-error-response-rfc-9457)）明确指出：用 body 里的 `code` 表达错误会让 **HTTP 状态码失去权威**，"breaking gateways, caches, and monitors"
- 需要改 179 处后端（108 错误 + 29 分页 + 42 裸响应）、200 处前端解析、全部测试
- 422 的字段级错误（`errors[]`）无处安放，只能拍平成字符串

### B. 完全保持 `{data, meta, links}`（不分信封）

**否决理由**：

- 客户端需按端点猜顶层字段（列表是 `data`，详情是裸对象）
- 项目方要求统一响应结构

### C. problem+json 嵌套进信封的 `data`

理论上可行（单解析器），但会让错误响应也带 `code: 0`，语义混乱。

## 参考

- [RFC 9457 Problem Details](https://www.rfc-editor.org/rfc/rfc9457.html)
- [REST error responses in 2026](https://blogs.powerduck.com/rest-api-error-response-rfc-9457)
- 实现：[`backend/internal/platform/httpx/respond.go`](../../../backend/internal/platform/httpx/respond.go)、[`pagination.go`](../../../backend/internal/platform/httpx/pagination.go)
