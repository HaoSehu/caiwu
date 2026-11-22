# 开发规范

写代码前必读。本目录定义「怎么做」，不定义「做什么」（那是 [planning/](../planning/README.md)）。

## 本目录职责

统一 Go、Vue、API、数据库、Redis、Nginx、安全、Git、代码审查与 AI 协作的实践标准，并提供**提交前自检清单**。

## 文件清单与阅读顺序

| 顺序 | 文件 | 何时读 |
| --- | --- | --- |
| 1 | [go.md](go.md) | 写任何 Go 代码 |
| 2 | [vue.md](vue.md) | 写任何前端代码 |
| 3 | [api-contract.md](api-contract.md) | 改接口或字段 |
| 4 | [database.md](database.md) | 改表、写查询 |
| 5 | [redis.md](redis.md) | 用缓存 |
| 6 | [nginx.md](nginx.md) | 改网关、代理 |
| 7 | [security.md](security.md) | 涉及凭据、权限、用户输入 |
| 8 | [git.md](git.md) | 提交、分支、PR |
| 9 | [code-review.md](code-review.md) | 提交 PR、审查代码 |
| 10 | [ai-collaboration.md](ai-collaboration.md) | 用 MCP / Skills 时 |

## 本目录硬规则

- 规范与即时指令冲突时，**以即时指令为准**，但必须指出冲突并建议更新本文档
- 新增规范必须同步更新本 README 的清单
- 不得写与代码实际状态不符的规范（如项目未用 vue-query 就不得要求用）

## 任务开始前必读

1. [standards/README.md](README.md)（本文件，含下方自检清单）
2. [planning/README.md](../planning/README.md)（当前阶段与任务）

---

# 提交前自检清单

逐项确认，并在回复中输出「规范自检」小节说明每一项的状态。

## Go

- [ ] `npm run build:api` 通过
- [ ] `npm run test:api` 通过
- [ ] 没有 `_` 吞掉 error
- [ ] 新代码有测试（成功路径 + 参数校验 + 错误路径）
- [ ] 生成物（`internal/gen/`、`db/gen/`）未手改
- [ ] 若改了 SQL：`sqlc generate` 后无多余 diff

## 前端

- [ ] `npm run typecheck:frontends` 通过
- [ ] `npm run lint:frontends` 通过
- [ ] 若改 API 调用：`npm run gen:api-types` 已重新生成
- [ ] ID 保持字符串、金额保持整数分

## 契约与数据

- [ ] 若改 API：`openapi.yaml` + Go DTO + `openapi.d.ts` + 前端 API 层**四者同步**
- [ ] 若改表：有新的迁移文件，未修改已应用的迁移
- [ ] 若改 Redis key：[architecture/redis-keys.md](../architecture/redis-keys.md) 已更新

## 文档

- [ ] `docs/architecture/api-index.md` 已更新（若改 API）
- [ ] `docs/architecture/database-schema.md` 已更新（若改表）
- [ ] `docs/planning/tasks/` 对应任务状态已更新
- [ ] 未删除 docs/ 下任何文件

## 审查

详见 [code-review.md](code-review.md)。审查者的可执行规则在仓库根 `.github/REVIEW.md`。

- [ ] 审查报告有顶层结论（问题数或「无问题」），没有未解决的 Important 项
- [ ] 讨论串已解决或已说明理由（分支保护「Require conversation resolution」会校验）
- [ ] 触碰 CODEOWNERS 高危路径（资金 / 鉴权 / 迁移 / CI）时，已取得**人工**批准
- [ ] 首轮之后只审新增 diff；三轮后仍有关键问题则重评方案，不继续打补丁
