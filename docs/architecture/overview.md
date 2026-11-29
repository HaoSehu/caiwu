---
status: current
updated: 2026-11-22
owner: backend-platform
---

# 系统架构

## 总览

```
                        ┌─────────────┐
   浏览器 / App  ──────→ │   Nginx     │
                        └──────┬──────┘
                               │
        ┌──────────────────────┼──────────────────────┐
        │                      │                      │
   /api/v1/*             /api/v2/*                 /*
        │                      │                      │
   ┌────▼────┐          ┌──────▼─────┐        ┌──────▼──────┐
   │ Go API  │          │  Laravel   │        │ Vue 静态资源 │
   │ backend/│          │ old_backend│        │ (三端)       │
   └────┬────┘          └──────┬─────┘        └─────────────┘
        │                      │
        └──────────┬───────────┘
                   │
          ┌────────┴────────┐
          │                 │
     ┌────▼────┐      ┌─────▼─────┐
     │ MySQL 8 │      │  Redis    │
     └─────────┘      └───────────┘
```

## Go 后端分层

```
cmd/api/              进程入口 + 依赖注入 + 路由表
  routes.go           apiRoutes 表（61 条）
  main.go             chi 路由树 + 中间件

cmd/adapter/          域间桥接 + 持久化
  billing_balance.go  billing ↔ finance 的余额桥接
  finance_*_repo.go   sqlc 查询 → 域仓储接口

internal/<domain>/    领域层（10 个域）
  model.go            数据结构与不变量
  <use-case>.go       用例服务
  http.go             传输层

internal/platform/    平台能力（16 个包）
  authz / errs / httpx / outbox / ratelimit / obs ...

db/migrations/        33 个迁移（唯一 schema 真源）
db/queries/           sqlc 查询声明
db/gen/               生成物（禁手改）
```

## 域划分

| 域 | 职责 |
| --- | --- |
| `identity` | 用户、认证、资料、实名 |
| `finance` | 余额、流水、资金批次、退款、对账 |
| `billing` | 账单、订单、支付、退款流程 |
| `catalog` | 产品、服务实例 |
| `content` | 文章、分类、媒体 |
| `notification` | 模板、投递、公告已读 |
| `ticket` | 工单 |
| `serviceconsole` | 控制台菜单 |
| `upstream` | 上游供应商 |
| `provisioning` | 开通（**无 HTTP 层**） |

## 域隔离

**硬规则**：`internal/billing` 与 `internal/finance` **不互相 import**。

跨域通过 `cmd/adapter/` 桥接——只有装配层能同时看到两边。这保证了：
- 账务逻辑只在 `finance`，不会被 `billing` 重写一遍
- 依赖方向单向，不会成环

## 前端架构

```
shared/               三端共用
  runtime/http/       axios 封装 + Go API 守卫
  types/api/          生成的 OpenAPI 类型
  user-v3/            官网组件

frontend-user-v4-console/   会员控制台
frontend-admin-v4/          管理端
frontend-user-v3-www/       官网

每个前端：
  src/api/domains/    端点定义
  src/domains/        领域逻辑
  src/pages/          页面
```

## 数据存储

| 存储 | 用途 |
| --- | --- |
| MySQL 8.0 | 主数据（121 张表） |
| Redis 7.x | 缓存、锁、限流 |

详见 [database-schema.md](database-schema.md) 与 [redis-keys.md](redis-keys.md)。
