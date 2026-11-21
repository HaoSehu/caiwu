---
status: current
updated: 2026-11-22
owner: docs-governance
---

# API 契约规范

单一真源：`backend/api/openapi.yaml`（OpenAPI 3.1）。

## 路径结构

```
/api/v1/{scope}/{domain}/{resource}
```

`scope` ∈ `client` / `admin` / `site` / `open`

**禁止**：`/v2/*`（Laravel 遗留）、`/api/client/*`（缺版本）、连字符分隔固定段。

## 响应结构

### 成功

```jsonc
{ "code": 0, "message": "ok", "data": { ... } }
```

### 分页

```jsonc
{ "code": 0, "message": "ok",
  "data": { "list": [...], "total": 100, "page": 1, "page_size": 15, "total_pages": 7 },
  "links": { "self": "...", "next": "...", "prev": "..." } }
```

### 错误

HTTP 4xx/5xx + RFC 9457 `application/problem+json`：

```jsonc
{ "type": "about:blank", "title": "参数校验失败", "status": 422,
  "detail": "...", "errors": [{ "field": "page", "message": "..." }] }
```

**错误不塞进 `code`**：HTTP 状态码才是权威，body 里的 code 会让网关、缓存、监控全部失效。

## 字段变更的四步同步

改任何 API 字段，**四件事同时做**：

1. `backend/api/openapi.yaml`
2. Go DTO：`backend/internal/<domain>/http.go`
3. `npm run gen:api-types` → `shared/types/api/openapi.d.ts`
4. 前端 API 层与读取该字段的组件

遗漏一步 = 运行时字段缺失。

## 命名

| 位置 | 规则 | 例 |
| --- | --- | --- |
| JSON 字段 | `snake_case` | `change_cents` |
| 路径固定段 | 下划线 | `channel_routes` |
| 路径参数 | camelCase 占位符 | `{serviceId}` |
| Go 导出名 | PascalCase | `ServiceLedgerEntry` |
| 前端模型 | camelCase | `changeCents` |

## ID 与金额

| 类型 | 传输 | 前端表示 |
| --- | --- | --- |
| ID | 十进制字符串 `"9007199254740993"` | `string`，**不转 number** |
| 金额 | 整数分 `int64` | `number`（安全整数范围内） |

## 幂等

写操作必须支持 `Idempotency-Key` 请求头。同一 key 的重试必须复用结果，不得重复执行。

## 版本策略

当前所有作用域共用 `v1`。需要独立升版时改动点收敛在：
- `backend/cmd/api/routes.go` 的 `apiPrefix`
- 三端 Vite 代理与 `VITE_API_BASE_URL`
- `api/openapi.yaml` 的 `servers`
