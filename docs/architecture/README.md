# 架构文档

本目录描述系统**长什么样**：分层、数据流、API 契约、表结构、Redis key 与关键决策。

## 本目录职责

为开发提供「改哪里、影响什么」的依据。不描述怎么做（[standards/](../standards/README.md)）或做什么（[planning/](../planning/README.md)）。

## 文件清单与阅读顺序

| 顺序 | 文件 | 内容 |
| --- | --- | --- |
| 1 | [overview.md](overview.md) | 系统架构与分层 |
| 2 | [data-flow.md](data-flow.md) | 一次请求的完整链路 |
| 3 | [module-mapping.md](module-mapping.md) | PHP 模块 → Go 模块映射 |
| 4 | [api-index.md](api-index.md) | API 契约索引 |
| 5 | [database-schema.md](database-schema.md) | MySQL 表结构 |
| 6 | [redis-keys.md](redis-keys.md) | Redis key 设计 |
| 7 | [adr/README.md](adr/README.md) | 架构决策记录 |

## 本目录硬规则

- **改 API 必须同步更新 [api-index.md](api-index.md)**
- **改表必须同步更新 [database-schema.md](database-schema.md)**
- **改 Redis key 必须同步更新 [redis-keys.md](redis-keys.md)**
- 重大技术决策必须写 ADR，不得只留在对话或提交信息里
- 文档描述的是**当前状态**，不是计划状态；计划写进 [planning/](../planning/README.md)

## 任务开始前必读

1. [overview.md](overview.md)
2. 与本任务相关的专项文件（API / DB / Redis）

## 当前系统速览

```
Nginx  →  /api/v1/*  →  Go API (backend/)
       →  /api/v2/*  →  Laravel (old_backend/, 迁移中)
       →  /*         →  Vue 静态资源（三端）
```

| 存放位置 | 内容 |
| --- | --- |
| MySQL 8.0 | 主数据（121 张表，34 个迁移文件） |
| Redis | 缓存、锁、限流 |
| 前端 | 会员控制台 / 管理端 / 官网（共用 `shared/`） |
