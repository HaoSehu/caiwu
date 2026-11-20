# caiwu 项目文档

PHP(Laravel) → Go 迁移中的财务与云服务业务平台。本目录是**唯一**的项目文档入口。

## 目录结构

```
docs/
├── standards/     开发规范（写代码前必读）
├── planning/      任务规划与进度
├── deployment/    部署、发布、回滚
└── architecture/  架构、API、数据模型、ADR
```

## 阅读顺序

| 场景 | 先读 |
| --- | --- |
| 接手项目 | [architecture/overview.md](architecture/overview.md) → [planning/roadmap.md](planning/roadmap.md) |
| 开始一个任务 | [standards/README.md](standards/README.md) → [planning/README.md](planning/README.md) |
| 改 API | [standards/api-contract.md](standards/api-contract.md) → [architecture/api-index.md](architecture/api-index.md) |
| 改数据库 | [standards/database.md](standards/database.md) → [architecture/database-schema.md](architecture/database-schema.md) |
| 上线 | [deployment/README.md](deployment/README.md) |

## 本目录硬规则

- **任何任务开始前**必须读 [standards/README.md](standards/README.md) 与 [planning/README.md](planning/README.md)
- 涉及 API / DB / Redis / 部署变更时，必须同步更新 `architecture/` 或 `deployment/` 对应文件
- 任务完成后必须更新 `planning/tasks/` 下对应文件的状态
- **不得删除 docs/ 下任何文件**，除非明确要求

## 每个目录的职责

| 目录 | 职责 |
| --- | --- |
| [standards/](standards/README.md) | 怎么写代码：分层、命名、错误、测试、安全 |
| [planning/](planning/README.md) | 做什么、做到哪：阶段、任务、验收标准、风险 |
| [deployment/](deployment/README.md) | 怎么上：环境、Nginx、回滚、监控 |
| [architecture/](architecture/README.md) | 系统长什么样：架构、数据流、API、表结构、ADR |
